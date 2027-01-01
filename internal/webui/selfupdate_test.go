package webui

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func selfUpdateReleaseFixture(version string, content []byte) map[string]any {
	tag := "v" + version
	filename := "ffp-webui-" + version + "-python3.13-static-UNVERIFIED.txz"
	digest := sha256.Sum256(content)
	return map[string]any{
		"tag_name":     tag,
		"draft":        false,
		"prerelease":   false,
		"html_url":     "https://github.com/PhateValleyman/ffp-webui/releases/tag/" + tag,
		"published_at": "2026-10-25T00:00:00Z",
		"body":         "Release notes",
		"assets": []any{map[string]any{
			"name":                 filename,
			"state":                "uploaded",
			"digest":               "sha256:" + hex.EncodeToString(digest[:]),
			"size":                 json.Number(fmt.Sprint(len(content))),
			"browser_download_url": "https://github.com/PhateValleyman/ffp-webui/releases/download/" + tag + "/" + filename,
		}},
	}
}

func TestParseSelfUpdateRelease(t *testing.T) {
	content := []byte("package")
	record, err := parseSelfUpdateRelease(selfUpdateReleaseFixture("1.10.0", content), "1.9.9", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if record["newer"] != true || record["version"] != "1.10.0" ||
		record["asset_name"] != "ffp-webui-1.10.0-python3.13-static-UNVERIFIED.txz" {
		t.Fatalf("record %v", record)
	}
	record, err = parseSelfUpdateRelease(selfUpdateReleaseFixture("1.9.9", content), "1.10.0", 1<<20)
	if err != nil || record["newer"] != false {
		t.Fatalf("older record %v err %v", record, err)
	}

	reject := func(name string, mutate func(map[string]any)) {
		document := selfUpdateReleaseFixture("1.10.0", content)
		mutate(document)
		if _, err := parseSelfUpdateRelease(document, "1.9.9", 1<<20); err == nil {
			t.Fatalf("%s must be rejected", name)
		}
	}
	reject("prerelease", func(d map[string]any) { d["prerelease"] = true })
	reject("draft", func(d map[string]any) { d["draft"] = true })
	reject("missing draft flag", func(d map[string]any) { delete(d, "draft") })
	reject("rc tag", func(d map[string]any) { d["tag_name"] = "v1.10.0-rc.1" })
	reject("no digest", func(d map[string]any) {
		d["assets"].([]any)[0].(map[string]any)["digest"] = nil
	})
	reject("wrong asset url", func(d map[string]any) {
		d["assets"].([]any)[0].(map[string]any)["browser_download_url"] = "https://example.org/package.txz"
	})
	reject("wrong asset name", func(d map[string]any) {
		d["assets"].([]any)[0].(map[string]any)["name"] = "another-project.txz"
	})
	reject("asset not uploaded", func(d map[string]any) {
		d["assets"].([]any)[0].(map[string]any)["state"] = "new"
	})
	reject("float size", func(d map[string]any) {
		d["assets"].([]any)[0].(map[string]any)["size"] = json.Number("7.5")
	})
	reject("oversize", func(d map[string]any) {
		d["assets"].([]any)[0].(map[string]any)["size"] = json.Number("999999999")
	})
}

func selfUpdateFakeResponse(status int, body []byte, headers map[string]string) *http.Response {
	header := http.Header{}
	for key, value := range headers {
		header.Set(key, value)
	}
	return &http.Response{
		StatusCode:    status,
		Header:        header,
		Body:          io.NopCloser(strings.NewReader(string(body))),
		ContentLength: int64(len(body)),
	}
}

func TestSelfUpdateDownloadVerified(t *testing.T) {
	content := []byte("package")
	digest := sha256.Sum256(content)
	asset := map[string]any{
		"asset_url":  "https://github.com/PhateValleyman/ffp-webui/releases/download/v1.10.0/package.txz",
		"asset_name": "package.txz",
		"sha256":     hex.EncodeToString(digest[:]),
		"size":       int64(len(content)),
	}
	previous := selfUpdateOpenerOverride
	t.Cleanup(func() { selfUpdateOpenerOverride = previous })

	root := t.TempDir()
	destination := filepath.Join(root, "packages", "package.txz")
	selfUpdateOpenerOverride = func(rawURL string, allowed map[string]bool, headers map[string]string, timeout time.Duration) (*http.Response, error) {
		if _, err := selfUpdateValidatedURL(rawURL, allowed); err != nil {
			return nil, err
		}
		return selfUpdateFakeResponse(200, content, nil), nil
	}
	got, err := selfUpdateDownloadVerified(asset, destination, 1024)
	if err != nil || got != destination {
		t.Fatalf("download %q err %v", got, err)
	}
	info, err := os.Stat(destination)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("staged mode %v err %v", info, err)
	}
	// Existing matching file is reused without another download.
	selfUpdateOpenerOverride = func(string, map[string]bool, map[string]string, time.Duration) (*http.Response, error) {
		return nil, fmt.Errorf("must not download again")
	}
	if _, err := selfUpdateDownloadVerified(asset, destination, 1024); err != nil {
		t.Fatalf("reuse staged: %v", err)
	}
	// Existing different file is an error, never overwritten.
	if err := os.WriteFile(destination, []byte("tampered"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := selfUpdateDownloadVerified(asset, destination, 1024); err == nil {
		t.Fatal("tampered staged file must be rejected")
	}
}

func TestSelfUpdateDownloadRejectsBadDigestAndRedirect(t *testing.T) {
	previous := selfUpdateOpenerOverride
	t.Cleanup(func() { selfUpdateOpenerOverride = previous })
	expected := sha256.Sum256([]byte("expected"))
	asset := map[string]any{
		"asset_url": "https://github.com/PhateValleyman/ffp-webui/releases/download/v1.10.0/package.txz",
		"sha256":    hex.EncodeToString(expected[:]),
		"size":      int64(5),
	}
	root := t.TempDir()
	destination := filepath.Join(root, "packages", "package.txz")

	selfUpdateOpenerOverride = func(string, map[string]bool, map[string]string, time.Duration) (*http.Response, error) {
		return selfUpdateFakeResponse(200, []byte("wrong"), nil), nil
	}
	if _, err := selfUpdateDownloadVerified(asset, destination, 1024); err == nil {
		t.Fatal("bad digest must be rejected")
	}
	if entries, _ := os.ReadDir(filepath.Dir(destination)); len(entries) != 0 {
		t.Fatalf("partial files left behind: %v", entries)
	}

	selfUpdateOpenerOverride = func(string, map[string]bool, map[string]string, time.Duration) (*http.Response, error) {
		return selfUpdateFakeResponse(302, nil, map[string]string{"Location": "https://example.org/evil.txz"}), nil
	}
	if _, err := selfUpdateDownloadVerified(asset, destination, 1024); err == nil ||
		!strings.Contains(err.Error(), "allowed HTTPS hosts") {
		t.Fatalf("forbidden redirect err %v", err)
	}
	if entries, _ := os.ReadDir(filepath.Dir(destination)); len(entries) != 0 {
		t.Fatalf("partial files left behind: %v", entries)
	}

	// A redirect inside the allowed hosts is followed.
	content := []byte("expected")
	asset["size"] = int64(len(content))
	calls := 0
	selfUpdateOpenerOverride = func(rawURL string, allowed map[string]bool, headers map[string]string, timeout time.Duration) (*http.Response, error) {
		calls++
		if calls == 1 {
			return selfUpdateFakeResponse(302, nil, map[string]string{
				"Location": "https://release-assets.githubusercontent.com/github-production-release-asset/1/package.txz?sig=x",
			}), nil
		}
		return selfUpdateFakeResponse(200, content, nil), nil
	}
	if _, err := selfUpdateDownloadVerified(asset, destination, 1024); err != nil {
		t.Fatalf("allowed redirect: %v", err)
	}
}

func TestSelfUpdateCheckNowStates(t *testing.T) {
	content := []byte("package")
	root := t.TempDir()
	updater := newSelfUpdater("1.9.9", root, 1<<20, selfUpdateAutoSeconds)
	updater.fetch = func() (map[string]any, error) {
		return selfUpdateReleaseFixture("1.10.0", content), nil
	}
	updater.download = func(asset map[string]any, destination string, maxBytes int64) (string, error) {
		if err := os.MkdirAll(filepath.Dir(destination), 0700); err != nil {
			return "", err
		}
		if err := os.WriteFile(destination, content, 0600); err != nil {
			return "", err
		}
		return destination, nil
	}
	status := updater.checkNow()
	if status["state"] != "available" || status["latest_version"] != "1.10.0" ||
		status["asset_name"] != "ffp-webui-1.10.0-python3.13-static-UNVERIFIED.txz" ||
		status["staged_path"] == "" || status["sha256"] == "" {
		t.Fatalf("available status %v", status)
	}
	target, err := updater.verifiedInstallTarget()
	if err != nil || target["asset_name"] != status["asset_name"] {
		t.Fatalf("verified target %v err %v", target, err)
	}
	// Tampering with the staged file invalidates the target.
	if err := os.WriteFile(target["path"], []byte("changed package"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := updater.verifiedInstallTarget(); err == nil {
		t.Fatal("changed staged file must be rejected")
	}

	// Current version: no staging fields.
	updater2 := newSelfUpdater("1.10.0", t.TempDir(), 1<<20, selfUpdateAutoSeconds)
	updater2.fetch = func() (map[string]any, error) {
		return selfUpdateReleaseFixture("1.10.0", content), nil
	}
	updater2.download = func(map[string]any, string, int64) (string, error) {
		return "", fmt.Errorf("must not stage a current release")
	}
	status = updater2.checkNow()
	if status["state"] != "current" || status["asset_name"] != "" || status["staged_path"] != "" {
		t.Fatalf("current status %v", status)
	}

	// Fetch failure keeps previous fields and records the error.
	updater2.fetch = func() (map[string]any, error) { return nil, fmt.Errorf("offline") }
	status = updater2.checkNow()
	if status["state"] != "error" || status["error"] != "offline" || status["latest_version"] != "1.10.0" {
		t.Fatalf("error status %v", status)
	}
}

func TestSelfUpdateStalePartialCleanup(t *testing.T) {
	root := t.TempDir()
	packages := filepath.Join(root, "packages")
	if err := os.MkdirAll(packages, 0700); err != nil {
		t.Fatal(err)
	}
	generated := filepath.Join(packages,
		"ffp-webui-1.2.3-python3.13-static-UNVERIFIED.txz.part-"+strings.Repeat("a", 32))
	unrelated := filepath.Join(packages, "other-package.txz.part-"+strings.Repeat("b", 32))
	for _, path := range []string{generated, unrelated} {
		if err := os.WriteFile(path, []byte("temporary"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	newSelfUpdater("1.2.3", root, 1<<20, selfUpdateAutoSeconds)
	if _, err := os.Stat(generated); !os.IsNotExist(err) {
		t.Fatal("generated partial must be removed at startup")
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatal("unrelated partial must be kept")
	}
}

func TestSelfUpdatePublicIPAndURLValidation(t *testing.T) {
	for _, raw := range []string{"8.8.8.8", "140.82.121.6", "2606:4700:4700::1111"} {
		if !selfUpdatePublicIP(net.ParseIP(raw)) {
			t.Fatalf("%s should be public", raw)
		}
	}
	for _, raw := range []string{
		"127.0.0.1", "10.0.0.1", "192.168.1.20", "172.16.0.1", "169.254.1.1",
		"100.64.0.1", "192.0.2.1", "198.51.100.1", "203.0.113.1", "240.0.0.1",
		"0.0.0.0", "224.0.0.1", "::1", "fe80::1", "fd00::1", "ff02::1",
	} {
		if selfUpdatePublicIP(net.ParseIP(raw)) {
			t.Fatalf("%s must not be public", raw)
		}
	}
	if _, err := selfUpdateValidatedURL("https://api.github.com/repos/x",
		map[string]bool{"api.github.com": true}); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{
		"http://api.github.com/repos/x",
		"https://api.github.com:8443/repos/x",
		"https://user@api.github.com/repos/x",
		"https://evil.example/repos/x",
		"https://api.github.com/repos/x#fragment",
	} {
		if _, err := selfUpdateValidatedURL(raw, map[string]bool{"api.github.com": true}); err == nil {
			t.Fatalf("%s must be rejected", raw)
		}
	}
}

func TestSelfUpdateHandlersDemoAndLive(t *testing.T) {
	demoApp, err := New(testConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	code, body, _ := doTestRequest(t, demoApp, "GET", "/api/self-update", nil)
	if code != 200 || body["state"] != "demo" || body["automatic_check"] != false ||
		body["current_version"] != WebUIVersion || body["interval_hours"] != float64(24) {
		t.Fatalf("demo self-update %d %v", code, body)
	}
	for _, path := range []string{"/api/self-update/check", "/api/self-update/install"} {
		code, _, _ = doTestRequest(t, demoApp, "POST", path, map[string]any{})
		if code != http.StatusLocked {
			t.Fatalf("demo POST %s status %d, want 423", path, code)
		}
	}

	cfg := liveTestConfig(t)
	app := newLiveTestApp(t, cfg)
	code, body, _ = doTestRequest(t, app, "GET", "/api/self-update", nil)
	if code != 200 || body["state"] != "waiting" || body["automatic_check"] != true {
		t.Fatalf("live waiting %d %v", code, body)
	}
	// Install without a verified target conflicts; extra keys are rejected.
	code, _, _ = doTestRequest(t, app, "POST", "/api/self-update/install",
		map[string]any{"confirm": "UPGRADE whatever.txz"})
	if code != http.StatusConflict {
		t.Fatalf("install without target status %d, want 409", code)
	}
	code, _, _ = doTestRequest(t, app, "POST", "/api/self-update/install",
		map[string]any{"confirm": "x", "extra": true})
	if code != http.StatusBadRequest {
		t.Fatalf("install extra key status %d, want 400", code)
	}
}

func TestSelfUpdateCheckJobAndInstall(t *testing.T) {
	content := []byte("verified package")
	cfg := liveTestConfig(t)
	app := newLiveTestApp(t, cfg)
	updater := app.selfUpdater()
	// Current version is WebUIVersion (2.1.0); offer 2.1.1.
	updater.fetch = func() (map[string]any, error) {
		return selfUpdateReleaseFixture("2.1.1", content), nil
	}
	updater.download = func(asset map[string]any, destination string, maxBytes int64) (string, error) {
		if err := os.MkdirAll(filepath.Dir(destination), 0700); err != nil {
			return "", err
		}
		if err := os.WriteFile(destination, content, 0600); err != nil {
			return "", err
		}
		return destination, nil
	}
	code, body, _ := doTestRequest(t, app, "POST", "/api/self-update/check", map[string]any{})
	if code != http.StatusAccepted || body["kind"] != "check FFP-WebUI GitHub release" {
		t.Fatalf("check job %d %v", code, body)
	}
	jobID, _ := body["id"].(string)
	deadline := time.Now().Add(5 * time.Second)
	for {
		job, ok := app.jobs.get(jobID)
		if ok && job.State == "completed" {
			if !strings.Contains(job.Output, `"state":"available"`) {
				t.Fatalf("check job output %q", job.Output)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("check job did not complete: %+v", job)
		}
		time.Sleep(5 * time.Millisecond)
	}
	code, body, _ = doTestRequest(t, app, "GET", "/api/self-update", nil)
	assetName, _ := body["asset_name"].(string)
	if code != 200 || body["state"] != "available" || assetName == "" {
		t.Fatalf("available %d %v", code, body)
	}

	// Wrong confirmation is rejected before funpkg is even looked up.
	previousLookup, previousRun := selfUpdateFunpkgLookup, selfUpdateRunFixed
	t.Cleanup(func() { selfUpdateFunpkgLookup, selfUpdateRunFixed = previousLookup, previousRun })
	var commands [][]string
	selfUpdateFunpkgLookup = func(name string) string { return "/ffp/bin/funpkg" }
	selfUpdateRunFixed = func(argv []string, timeout time.Duration) (string, error) {
		commands = append(commands, append([]string{}, argv...))
		if len(argv) == 3 && argv[1] == "-q" {
			return "ffp-webui-2.0.0-python3.13-static-UNVERIFIED\n" +
				strings.TrimSuffix(assetName, ".txz") + "\n", nil
		}
		return "installed", nil
	}
	code, _, _ = doTestRequest(t, app, "POST", "/api/self-update/install",
		map[string]any{"confirm": "UPGRADE wrong.txz"})
	if code != http.StatusBadRequest || len(commands) != 0 {
		t.Fatalf("wrong confirm %d commands %v", code, commands)
	}
	code, body, _ = doTestRequest(t, app, "POST", "/api/self-update/install",
		map[string]any{"confirm": "UPGRADE " + assetName})
	if code != http.StatusAccepted || body["kind"] != "funpkg -i verified "+assetName {
		t.Fatalf("install job %d %v", code, body)
	}
	installID, _ := body["id"].(string)
	deadline = time.Now().Add(5 * time.Second)
	for {
		job, ok := app.jobs.get(installID)
		if ok && job.State == "completed" {
			break
		}
		if ok && job.State == "failed" {
			t.Fatalf("install job failed: %+v", job)
		}
		if time.Now().After(deadline) {
			t.Fatalf("install job did not complete: %+v", job)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(commands) != 2 || commands[0][1] != "-i" || commands[1][1] != "-q" {
		t.Fatalf("funpkg commands %v", commands)
	}
}

func TestSelfUpdateAutomaticCheckOnlyInLiveMode(t *testing.T) {
	content := []byte("package")
	var fetches atomic.Int32
	previousFetch := selfUpdateFetcherOverride
	previousAuto := selfUpdateAutoCheckEnabled
	t.Cleanup(func() {
		selfUpdateFetcherOverride = previousFetch
		selfUpdateAutoCheckEnabled = previousAuto
	})
	selfUpdateFetcherOverride = func() (map[string]any, error) {
		fetches.Add(1)
		return selfUpdateReleaseFixture(WebUIVersion, content), nil
	}
	selfUpdateAutoCheckEnabled = true

	// Demo: no automatic check.
	demoApp, err := New(testConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	_ = demoApp
	time.Sleep(50 * time.Millisecond)
	if fetches.Load() != 0 {
		t.Fatal("demo mode must not contact GitHub")
	}

	// Live: startup check runs without any request.
	app, err := New(liveTestConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer app.selfUpdater().close()
	deadline := time.Now().Add(5 * time.Second)
	for fetches.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("automatic startup check did not run")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
