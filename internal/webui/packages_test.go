package webui

import (
	"crypto/md5"
	"encoding/hex"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func overrideCommand(t *testing.T, target *func(string) string, path string) {
	t.Helper()
	old := *target
	*target = func(name string) string { return path }
	t.Cleanup(func() { *target = old })
}

func TestPackagesDemoShapes(t *testing.T) {
	app, _, _, _ := areaTestApp(t, true)
	rec := doReq(t, app, "GET", "/api/packages", nil, "")
	obj := areaDecodeBody(t, rec)
	if rec.Code != 200 || obj["inventory_status"] != "demo" || obj["manager"] != "funpkg (unverified)" {
		t.Fatalf("demo packages: %d %v", rec.Code, obj)
	}
	rec = doReq(t, app, "GET", "/api/packages/catalog", nil, "")
	obj = areaDecodeBody(t, rec)
	if rec.Code != 200 || obj["available"] != false {
		t.Fatalf("demo catalog: %d %v", rec.Code, obj)
	}
	rec = doReq(t, app, "GET", "/api/packages/detail?name=bash-5.2", nil, "")
	if rec.Code != 423 {
		t.Fatalf("demo detail: %d", rec.Code)
	}
	for _, target := range []string{
		"/api/packages/catalog/update", "/api/packages/catalog/action", "/api/packages/uninstall",
	} {
		rec = doJSON(t, app, "POST", target, map[string]any{"confirm": "x"})
		if rec.Code != 423 {
			t.Fatalf("demo %s: expected 423, got %d", target, rec.Code)
		}
	}
	rec = doReq(t, app, "POST", "/api/packages/upload?name=x.txz", []byte("x"), "application/octet-stream")
	if rec.Code != 423 {
		t.Fatalf("demo package upload: %d", rec.Code)
	}
}

func TestPackagesInventoryLive(t *testing.T) {
	app, _, pkgRoot, state := areaTestApp(t, false)
	fake := fakeBinary(t, "if [ \"$1\" = \"-q\" ]; then printf 'bash-5.2\\nfunpkg-0.6.3\\n'; exit 0; fi\necho unexpected >&2; exit 1")
	overrideCommand(t, &funpkgCommand, fake)
	writeFile(t, filepath.Join(pkgRoot, "bash-5.2.txz"), "archive-bytes")
	if err := os.MkdirAll(filepath.Join(state, "packages"), 0755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(state, "packages", "staged.tgz"), "staged")
	writeFile(t, filepath.Join(pkgRoot, "notes.txt"), "ignored")
	rec := doReq(t, app, "GET", "/api/packages", nil, "")
	obj := areaDecodeBody(t, rec)
	if rec.Code != 200 || obj["inventory_status"] != "ok" || obj["manager"] != fake {
		t.Fatalf("inventory: %d %v", rec.Code, obj)
	}
	installed := obj["installed"].([]any)
	if len(installed) != 2 || installed[0] != "bash-5.2" {
		t.Fatalf("installed: %v", installed)
	}
	archives := obj["archives"].([]any)
	if len(archives) != 2 {
		t.Fatalf("archives: %v", archives)
	}
	byName := map[string]map[string]any{}
	for _, item := range archives {
		entry := item.(map[string]any)
		byName[entry["name"].(string)] = entry
	}
	if byName["bash-5.2.txz"]["source"] != "NAS package store" ||
		len(byName["bash-5.2.txz"]["sha256"].(string)) != 64 {
		t.Fatalf("archive entry: %v", byName["bash-5.2.txz"])
	}
	if byName["staged.tgz"]["source"] != "staging WebUI" {
		t.Fatalf("staged entry: %v", byName["staged.tgz"])
	}
	// Missing funpkg is reported, not fatal.
	overrideCommand(t, &funpkgCommand, "")
	rec = doReq(t, app, "GET", "/api/packages", nil, "")
	obj = areaDecodeBody(t, rec)
	if obj["inventory_status"] != "error" || obj["manager"] != "unavailable" {
		t.Fatalf("inventory without funpkg: %v", obj)
	}
}

func TestPackageUploadAndAction(t *testing.T) {
	app, _, pkgRoot, _ := areaTestApp(t, false)
	logPath := filepath.Join(t.TempDir(), "funpkg.log")
	fake := fakeBinary(t, "echo \"$@\" >> "+logPath+"\necho funpkg-output")
	overrideCommand(t, &funpkgCommand, fake)

	rec := doReq(t, app, "POST", "/api/packages/upload?name=tool-1.0.txz",
		[]byte("package-bytes"), "application/octet-stream")
	obj := areaDecodeBody(t, rec)
	if rec.Code != 201 || obj["source"] != "staging WebUI" || obj["size"] != float64(13) {
		t.Fatalf("package upload: %d %v", rec.Code, obj)
	}
	archivePath := obj["path"].(string)
	digest := obj["sha256"].(string)
	rec = doReq(t, app, "POST", "/api/packages/upload?name=tool-1.0.txz",
		[]byte("again"), "application/octet-stream")
	if rec.Code != 409 {
		t.Fatalf("package upload overwrite: %d", rec.Code)
	}
	rec = doReq(t, app, "POST", "/api/packages/upload?name=tool.zip",
		[]byte("x"), "application/octet-stream")
	if rec.Code != 400 {
		t.Fatalf("package upload bad ext: %d", rec.Code)
	}
	// SHA mismatch blocks funpkg.
	rec = doJSON(t, app, "POST", "/api/packages/action", map[string]any{
		"action": "install", "path": archivePath,
		"sha256": strings.Repeat("0", 64), "confirm": "INSTALL tool-1.0.txz",
	})
	if rec.Code != 422 {
		t.Fatalf("action sha mismatch: %d", rec.Code)
	}
	for action, flag := range map[string]string{
		"install": "-i", "reinstall": "-I", "upgrade": "-u", "remove": "-r",
	} {
		rec = doJSON(t, app, "POST", "/api/packages/action", map[string]any{
			"action": action, "path": archivePath, "sha256": digest,
			"confirm": strings.ToUpper(action) + " tool-1.0.txz",
		})
		if rec.Code != 202 {
			t.Fatalf("action %s: %d %s", action, rec.Code, rec.Body.String())
		}
		job := areaDecodeBody(t, rec)
		if job["kind"] != "funpkg "+flag+" tool-1.0.txz" {
			t.Fatalf("action %s kind: %v", action, job)
		}
		done := areaWaitJob(t, app, job["id"].(string))
		if done["state"] != "completed" || done["output"] != "funpkg-output" {
			t.Fatalf("action %s job: %v", action, done)
		}
	}
	logged, _ := os.ReadFile(logPath)
	for _, flag := range []string{"-i ", "-I ", "-u ", "-r "} {
		if !strings.Contains(string(logged), flag+archivePath) {
			t.Fatalf("funpkg log missing %q: %q", flag, logged)
		}
	}
	// Backup copies the archive into state backups.
	rec = doJSON(t, app, "POST", "/api/packages/action", map[string]any{
		"action": "backup", "path": archivePath, "sha256": digest,
		"confirm": "BACKUP tool-1.0.txz",
	})
	obj = areaDecodeBody(t, rec)
	if rec.Code != 200 || obj["sha256"] != digest {
		t.Fatalf("backup action: %d %v", rec.Code, obj)
	}
	if _, err := os.Stat(obj["backup"].(string)); err != nil {
		t.Fatalf("backup file: %v", err)
	}
	// Unknown action keeps the Python message (which omits upgrade).
	rec = doJSON(t, app, "POST", "/api/packages/action", map[string]any{
		"action": "dance", "path": archivePath, "sha256": digest,
		"confirm": "DANCE tool-1.0.txz",
	})
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "install, reinstall, remove, backup") {
		t.Fatalf("unknown action: %d %s", rec.Code, rec.Body.String())
	}
	// Package outside the configured roots is rejected.
	outside := filepath.Join(t.TempDir(), "x.txz")
	writeFile(t, outside, "x")
	rec = doJSON(t, app, "POST", "/api/packages/action", map[string]any{
		"action": "install", "path": outside, "sha256": digest, "confirm": "INSTALL x.txz",
	})
	if rec.Code != 400 {
		t.Fatalf("outside package: %d", rec.Code)
	}
	_ = pkgRoot
}

func TestPackageFetchValidation(t *testing.T) {
	app, _, _, _ := areaTestApp(t, false)
	goodSHA := strings.Repeat("a", 64)
	for name, payload := range map[string]map[string]any{
		"http":     {"url": "http://example.com/x.txz", "sha256": goodSHA},
		"bad sha":  {"url": "https://example.com/x.txz", "sha256": "xyz"},
		"bad name": {"url": "https://example.com/x.zip", "sha256": goodSHA},
		"port":     {"url": "https://example.com:8443/x.txz", "sha256": goodSHA},
		"creds":    {"url": "https://user@example.com/x.txz", "sha256": goodSHA},
		"fragment": {"url": "https://example.com/x.txz#frag", "sha256": goodSHA},
	} {
		rec := doJSON(t, app, "POST", "/api/packages/fetch", payload)
		if rec.Code != 400 {
			t.Fatalf("fetch %s: expected 400, got %d %s", name, rec.Code, rec.Body.String())
		}
	}
	// Private destinations fail safely like Python (502, generic message).
	rec := doJSON(t, app, "POST", "/api/packages/fetch", map[string]any{
		"url": "https://127.0.0.1/x.txz", "sha256": goodSHA,
	})
	if rec.Code != 502 {
		t.Fatalf("fetch private: expected 502, got %d", rec.Code)
	}
	if publicIP(nil) {
		t.Fatal("nil IP must not be public")
	}
}

func fakeSlacker(t *testing.T) string {
	t.Helper()
	return fakeBinary(t, `
if [ "$1" = "-a" ]; then
  printf 'I bash 5.2 5.2 site:packages/bash-5.2.txz\n'
  printf 'i nano - 7.2 site:packages/nano-7.2.txz\n'
  printf 'u curl 7.0 8.0 site:packages/curl-8.0.txz\n'
  printf 'i nano - 7.2 site:packages/nano-7.2.txz\n'
  exit 0
fi
if [ "$1" = "-r" ]; then
  printf 'o oldpkg oldpkg-1.0 - -\n'
  exit 0
fi
if [ "$1" = "-U" ]; then echo lists-updated; exit 0; fi
echo unexpected >&2; exit 1`)
}

func TestPackageCatalog(t *testing.T) {
	app, _, _, _ := areaTestApp(t, false)
	overrideCommand(t, &slackerCommand, fakeSlacker(t))
	cache := t.TempDir()
	oldCache := slackerCacheDir
	slackerCacheDir = cache
	t.Cleanup(func() { slackerCacheDir = oldCache })
	writeFile(t, filepath.Join(cache, "available"), "index")
	rec := doReq(t, app, "GET", "/api/packages/catalog", nil, "")
	obj := areaDecodeBody(t, rec)
	if rec.Code != 200 || obj["available"] != true || obj["updated"] == "" {
		t.Fatalf("catalog: %d %v", rec.Code, obj)
	}
	rows := obj["rows"].([]any)
	if len(rows) != 4 {
		t.Fatalf("expected 4 deduped rows incl. removed, got %v", rows)
	}
	last := rows[3].(map[string]any)
	if last["status"] != "o" || last["name"] != "oldpkg" || last["available"] != "" {
		t.Fatalf("removed row: %v", last)
	}
	// Catalog update runs slacker -U as a job.
	rec = doJSON(t, app, "POST", "/api/packages/catalog/update", map[string]any{
		"confirm": "UPDATE FFP PACKAGE LISTS",
	})
	if rec.Code != 202 {
		t.Fatalf("catalog update: %d %s", rec.Code, rec.Body.String())
	}
	done := areaWaitJob(t, app, areaDecodeBody(t, rec)["id"].(string))
	if done["state"] != "completed" || done["output"] != "lists-updated" {
		t.Fatalf("catalog update job: %v", done)
	}
	rec = doJSON(t, app, "POST", "/api/packages/catalog/update", map[string]any{"confirm": "no"})
	if rec.Code != 400 {
		t.Fatalf("catalog update confirm: %d", rec.Code)
	}
	// Missing slacker reports unavailable with 200, like Python.
	overrideCommand(t, &slackerCommand, "")
	rec = doReq(t, app, "GET", "/api/packages/catalog", nil, "")
	obj = areaDecodeBody(t, rec)
	if rec.Code != 200 || obj["available"] != false {
		t.Fatalf("catalog without slacker: %d %v", rec.Code, obj)
	}
}

func TestPackageCatalogActionLocalRepo(t *testing.T) {
	app, _, _, _ := areaTestApp(t, false)
	overrideCommand(t, &slackerCommand, fakeSlacker(t))
	logPath := filepath.Join(t.TempDir(), "funpkg.log")
	fake := fakeBinary(t, "echo \"$@\" >> "+logPath+"\necho installed-ok")
	overrideCommand(t, &funpkgCommand, fake)

	repo := t.TempDir()
	archiveBytes := []byte("nano-archive")
	writeFile(t, filepath.Join(repo, "packages", "nano-7.2.txz"), string(archiveBytes))
	cache := t.TempDir()
	oldCache, oldSites := slackerCacheDir, slackerSitesFile
	slackerCacheDir = cache
	sites := filepath.Join(t.TempDir(), "sites")
	writeFile(t, sites, "# comment\nsite "+repo+"\n")
	slackerSitesFile = sites
	t.Cleanup(func() { slackerCacheDir, slackerSitesFile = oldCache, oldSites })
	sum := md5.Sum(archiveBytes)
	writeFile(t, filepath.Join(cache, "site", "CHECKSUMS.md5"),
		hex.EncodeToString(sum[:])+"  ./packages/nano-7.2.txz\n")

	rec := doJSON(t, app, "POST", "/api/packages/catalog/action", map[string]any{
		"action": "install", "name": "nano", "installed": "-",
		"available": "7.2", "location": "site:packages/nano-7.2.txz",
		"confirm": "INSTALL nano 7.2",
	})
	if rec.Code != 202 {
		t.Fatalf("catalog install: %d %s", rec.Code, rec.Body.String())
	}
	done := areaWaitJob(t, app, areaDecodeBody(t, rec)["id"].(string))
	if done["state"] != "completed" || done["output"] != "installed-ok" {
		t.Fatalf("catalog install job: %v", done)
	}
	cached := filepath.Join(cache, "site", "packages", "nano-7.2.txz")
	if _, err := os.Stat(cached); err != nil {
		t.Fatalf("cached archive: %v", err)
	}
	logged, _ := os.ReadFile(logPath)
	if !strings.Contains(string(logged), "-i "+cached) {
		t.Fatalf("funpkg argv: %q", logged)
	}
	// Status mismatch: nano is installable, not upgradable.
	rec = doJSON(t, app, "POST", "/api/packages/catalog/action", map[string]any{
		"action": "upgrade", "name": "nano", "installed": "-",
		"available": "7.2", "location": "site:packages/nano-7.2.txz",
		"confirm": "UPGRADE nano 7.2",
	})
	if rec.Code != 409 {
		t.Fatalf("catalog status mismatch: %d", rec.Code)
	}
	// Remove uses the installed name from the report.
	rec = doJSON(t, app, "POST", "/api/packages/catalog/action", map[string]any{
		"action": "remove", "name": "bash", "installed": "5.2",
		"available": "5.2", "location": "site:packages/bash-5.2.txz",
		"confirm": "REMOVE 5.2",
	})
	if rec.Code != 202 {
		t.Fatalf("catalog remove: %d %s", rec.Code, rec.Body.String())
	}
	done = areaWaitJob(t, app, areaDecodeBody(t, rec)["id"].(string))
	if done["state"] != "completed" {
		t.Fatalf("catalog remove job: %v", done)
	}
	logged, _ = os.ReadFile(logPath)
	if !strings.Contains(string(logged), "-r 5.2") {
		t.Fatalf("funpkg remove argv: %q", logged)
	}
}

func TestPackageDetailAndUninstall(t *testing.T) {
	app, _, _, _ := areaTestApp(t, false)
	logPath := filepath.Join(t.TempDir(), "funpkg.log")
	fake := fakeBinary(t, `
if [ "$1" = "-q" ]; then printf 'bash-5.2\nghost-1.0\n'; exit 0; fi
echo "$@" >> `+logPath+`
echo removed-ok`)
	overrideCommand(t, &funpkgCommand, fake)
	db := t.TempDir()
	oldDB := packageDBDir
	packageDBDir = db
	t.Cleanup(func() { packageDBDir = oldDB })
	writeFile(t, filepath.Join(db, "bash-5.2"), "ffp/bin/bash\nffp/etc/bashrc\n")

	rec := doReq(t, app, "GET", "/api/packages/detail?name="+url.QueryEscape("bash-5.2"), nil, "")
	obj := areaDecodeBody(t, rec)
	if rec.Code != 200 || obj["available"] != true || obj["file_count"] != float64(2) {
		t.Fatalf("detail: %d %v", rec.Code, obj)
	}
	rec = doReq(t, app, "GET", "/api/packages/detail?name="+url.QueryEscape("ghost-1.0"), nil, "")
	obj = areaDecodeBody(t, rec)
	if rec.Code != 200 || obj["available"] != false {
		t.Fatalf("detail missing manifest: %d %v", rec.Code, obj)
	}
	rec = doReq(t, app, "GET", "/api/packages/detail?name="+url.QueryEscape("nope-1.0"), nil, "")
	if rec.Code != 404 {
		t.Fatalf("detail not installed: %d", rec.Code)
	}
	rec = doJSON(t, app, "POST", "/api/packages/uninstall", map[string]any{
		"name": "bash-5.2", "confirm": "REMOVE bash-5.2",
	})
	if rec.Code != 202 {
		t.Fatalf("uninstall: %d %s", rec.Code, rec.Body.String())
	}
	job := areaDecodeBody(t, rec)
	if job["kind"] != "funpkg -r bash-5.2" {
		t.Fatalf("uninstall kind: %v", job)
	}
	done := areaWaitJob(t, app, job["id"].(string))
	if done["state"] != "completed" || done["output"] != "removed-ok" {
		t.Fatalf("uninstall job: %v", done)
	}
	rec = doJSON(t, app, "POST", "/api/packages/uninstall", map[string]any{
		"name": "nope-1.0", "confirm": "REMOVE nope-1.0",
	})
	if rec.Code != 404 {
		t.Fatalf("uninstall missing: %d", rec.Code)
	}
}

func TestJobShapesAndErrors(t *testing.T) {
	app, _, _, _ := areaTestApp(t, false)
	rec := doReq(t, app, "GET", "/api/jobs/not-hex!", nil, "")
	if rec.Code != 400 {
		t.Fatalf("invalid job id: %d", rec.Code)
	}
	rec = doReq(t, app, "GET", "/api/jobs/abcdef0123", nil, "")
	if rec.Code != 404 {
		t.Fatalf("missing job: %d", rec.Code)
	}
	// A failing job carries error only, truncated like Python.
	job, err := app.jobs.start("failing", func() (string, error) {
		return "partial output", errString(strings.Repeat("e", 2000))
	})
	if err != nil {
		t.Fatal(err)
	}
	done := areaWaitJob(t, app, job.ID)
	if done["state"] != "failed" || len(done["error"].(string)) != 1200 {
		t.Fatalf("failed job: %v", done)
	}
	if _, hasOutput := done["output"]; hasOutput {
		t.Fatal("failed job must not carry output")
	}
	if done["ended_at"] == nil || done["started_at"] == nil {
		t.Fatalf("job timestamps: %v", done)
	}
	// Only one administrative job at a time.
	release := make(chan struct{})
	running, err := app.jobs.start("blocking", func() (string, error) {
		<-release
		return "done", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.jobs.start("second", func() (string, error) { return "", nil }); err == nil ||
		!strings.Contains(err.Error(), "another administrative job") {
		t.Fatalf("concurrent job must fail: %v", err)
	}
	close(release)
	done = areaWaitJob(t, app, running.ID)
	if done["state"] != "completed" || done["output"] != "done" {
		t.Fatalf("blocking job: %v", done)
	}
}

type errString string

func (e errString) Error() string { return string(e) }
