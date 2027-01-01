package webui

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// areaTestApp builds a live (or demo) app rooted in temp dirs.
func areaTestApp(t *testing.T, demo bool) (*App, string, string, string) {
	t.Helper()
	root := t.TempDir()
	pkgRoot := t.TempDir()
	state := filepath.Join(t.TempDir(), "state")
	cfg := Config{
		ListenAddr: "127.0.0.1:8888", DemoMode: demo,
		AllowedRoots: []string{root}, PackageRoots: []string{pkgRoot},
		StateDir: state, MaxUploadBytes: 1 << 20, MaxPackageBytes: 2 << 20,
		OperationTimeoutSecond: 30,
	}
	app, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return app, root, pkgRoot, state
}

func doReq(t *testing.T, app *App, method, target string, body []byte, contentType string) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req := httptest.NewRequest(method, "http://127.0.0.1:8888"+target, reader)
	req.Host = "127.0.0.1:8888"
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, req)
	return rec
}

func doJSON(t *testing.T, app *App, method, target string, payload map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return doReq(t, app, method, target, data, "application/json")
}

func areaDecodeBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &obj); err != nil {
		t.Fatalf("invalid JSON %q: %v", rec.Body.String(), err)
	}
	return obj
}

func areaWaitJob(t *testing.T, app *App, id string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		rec := doReq(t, app, "GET", "/api/jobs/"+id, nil, "")
		if rec.Code != 200 {
			t.Fatalf("job get status %d: %s", rec.Code, rec.Body.String())
		}
		job := areaDecodeBody(t, rec)
		if job["state"] != "running" {
			return job
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("job did not finish")
	return nil
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

// fakeBinary writes an executable script and returns its path.
func fakeBinary(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-bin")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestFilesDemoShapes(t *testing.T) {
	app, _, _, _ := areaTestApp(t, true)
	rec := doReq(t, app, "GET", "/api/files?path="+url.QueryEscape("/"), nil, "")
	if rec.Code != 200 {
		t.Fatalf("demo list status %d", rec.Code)
	}
	obj := areaDecodeBody(t, rec)
	if obj["path"] != "/" || obj["parent"] != "" || obj["demo"] != true {
		t.Fatalf("unexpected demo list: %v", obj)
	}
	entries := obj["entries"].([]any)
	if len(entries) != 7 {
		t.Fatalf("expected 7 demo entries, got %d", len(entries))
	}
	first := entries[0].(map[string]any)
	if _, hasRegular := first["regular"]; hasRegular {
		t.Fatal("demo entries must not carry the regular field")
	}
	rec = doReq(t, app, "GET", "/api/files?path="+url.QueryEscape("/ffp"), nil, "")
	entries = areaDecodeBody(t, rec)["entries"].([]any)
	if len(entries) != 5 {
		t.Fatalf("expected 5 demo /ffp entries, got %d", len(entries))
	}
	for _, target := range []string{
		"/api/files/read?path=/ffp/etc/profile",
		"/api/files/download?path=/ffp/x",
		"/api/files/preview?path=/ffp/x.png",
		"/api/files/archive?path=/ffp",
	} {
		rec = doReq(t, app, "GET", target, nil, "")
		if rec.Code != 423 {
			t.Fatalf("%s: expected 423, got %d", target, rec.Code)
		}
	}
	rec = doJSON(t, app, "POST", "/api/files/archive-selection", map[string]any{"paths": []string{"/ffp/etc"}})
	if rec.Code != 423 || !strings.Contains(rec.Body.String(), "does not archive") {
		t.Fatalf("demo archive-selection: %d %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, app, "POST", "/api/files/save", map[string]any{"path": "/ffp/x.txt", "content": "x", "confirm": "SAVE x.txt"})
	if rec.Code != 423 || !strings.Contains(rec.Body.String(), "Demo mode is read-only") {
		t.Fatalf("demo save: %d %s", rec.Code, rec.Body.String())
	}
}

func TestFilesListLive(t *testing.T) {
	app, root, _, _ := areaTestApp(t, false)
	writeFile(t, filepath.Join(root, "b.txt"), "hello")
	writeFile(t, filepath.Join(root, "sub", "a.conf"), "x=1")
	writeFile(t, filepath.Join(root, ".env"), "SECRET=1")
	writeFile(t, filepath.Join(root, "id_rsa"), "key")
	if err := os.Symlink(filepath.Join(root, "b.txt"), filepath.Join(root, "link.txt")); err != nil {
		t.Fatal(err)
	}
	rec := doReq(t, app, "GET", "/api/files?path="+url.QueryEscape(root), nil, "")
	if rec.Code != 200 {
		t.Fatalf("list status %d: %s", rec.Code, rec.Body.String())
	}
	obj := areaDecodeBody(t, rec)
	if obj["path"] != root || obj["parent"] != filepath.Dir(root) {
		t.Fatalf("unexpected path/parent: %v", obj)
	}
	entries := obj["entries"].([]any)
	names := []string{}
	byName := map[string]map[string]any{}
	for _, item := range entries {
		entry := item.(map[string]any)
		names = append(names, entry["name"].(string))
		byName[entry["name"].(string)] = entry
	}
	if strings.Join(names, ",") != "sub,b.txt,link.txt" {
		t.Fatalf("unexpected entries %v (sensitive must be hidden, dirs first)", names)
	}
	if byName["b.txt"]["editable"] != true || byName["b.txt"]["regular"] != true {
		t.Fatalf("b.txt flags: %v", byName["b.txt"])
	}
	if byName["link.txt"]["symlink"] != true || byName["link.txt"]["editable"] != false {
		t.Fatalf("link flags: %v", byName["link.txt"])
	}
	if byName["sub"]["directory"] != true || !strings.HasPrefix(byName["sub"]["mode"].(string), "drwx") {
		t.Fatalf("sub entry: %v", byName["sub"])
	}
	// Listing a file is a 404, an unavailable path a 400.
	rec = doReq(t, app, "GET", "/api/files?path="+url.QueryEscape(filepath.Join(root, "b.txt")), nil, "")
	if rec.Code != 404 {
		t.Fatalf("list file: expected 404, got %d", rec.Code)
	}
	rec = doReq(t, app, "GET", "/api/files?path="+url.QueryEscape(filepath.Join(root, "missing")), nil, "")
	if rec.Code != 400 {
		t.Fatalf("list missing: expected 400, got %d", rec.Code)
	}
}

func TestSecurePathTraversalSymlinkStateSensitive(t *testing.T) {
	app, root, _, state := areaTestApp(t, false)
	writeFile(t, filepath.Join(root, "ok.txt"), "ok")
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "secret.txt"), "secret")
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "ok.txt"), filepath.Join(root, "link.txt")); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{
		filepath.Join(root, "..", "outside"),
		filepath.Join(root, "escape", "secret.txt"),
		filepath.Join(root, "link.txt"),
		filepath.Join(root, ".env"),
		filepath.Join(root, ".ssh", "id_rsa"),
		"relative/path",
		"",
	} {
		if _, _, err := app.securePath(raw, false); err == nil {
			t.Fatalf("securePath(%q) must fail", raw)
		}
	}
	// State directory inside the allowed root stays private.
	app.cfg.StateDir = filepath.Join(root, "state")
	writeFile(t, filepath.Join(root, "state", "audit.log"), "x")
	if _, _, err := app.securePath(filepath.Join(root, "state", "audit.log"), false); err == nil {
		t.Fatal("state path must be rejected")
	}
	if !app.containsStatePath(root) {
		t.Fatal("root contains the state directory")
	}
	_ = state
	// Missing final component is allowed only when requested.
	if _, _, err := app.securePath(filepath.Join(root, "new.txt"), true); err != nil {
		t.Fatalf("allowMissing: %v", err)
	}
	if _, _, err := app.securePath(filepath.Join(root, "escape", "new.txt"), true); err == nil {
		t.Fatal("missing file below a symlink must be rejected")
	}
}

func TestSecurePathFfpAlias(t *testing.T) {
	real := t.TempDir()
	writeFile(t, filepath.Join(real, "etc", "profile"), "export X=1")
	aliasParent := t.TempDir()
	alias := filepath.Join(aliasParent, "ffp")
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	oldRoot := ffpRoot
	ffpRoot = alias
	defer func() { ffpRoot = oldRoot }()

	app, _, _, _ := areaTestApp(t, false)
	app.cfg.AllowedRoots = []string{"/"}
	got, boundary, err := app.securePath(filepath.Join(alias, "etc", "profile"), false)
	if err != nil {
		t.Fatalf("ffp alias path: %v", err)
	}
	if got != filepath.Join(real, "etc", "profile") || boundary != real {
		t.Fatalf("alias resolved to %q boundary %q", got, boundary)
	}
	if got, _, err := app.securePath(alias, false); err != nil || got != real {
		t.Fatalf("ffp root: %q %v", got, err)
	}
	if got, _, err := app.securePath("/", false); err != nil || got != "/" {
		t.Fatalf("filesystem root: %q %v", got, err)
	}
	// A symlink below the alias is still rejected.
	if err := os.Symlink(filepath.Join(real, "etc"), filepath.Join(real, "etclink")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := app.securePath(filepath.Join(alias, "etclink", "profile"), false); err == nil {
		t.Fatal("symlink below /ffp alias must be rejected")
	}
}

func TestFileReadSaveRoundtrip(t *testing.T) {
	app, root, _, state := areaTestApp(t, false)
	target := filepath.Join(root, "note.txt")
	writeFile(t, target, "old\n")
	rec := doReq(t, app, "GET", "/api/files/read?path="+url.QueryEscape(target), nil, "")
	obj := areaDecodeBody(t, rec)
	if rec.Code != 200 || obj["content"] != "old\n" || obj["path"] != target {
		t.Fatalf("read: %d %v", rec.Code, obj)
	}
	rec = doJSON(t, app, "POST", "/api/files/save", map[string]any{
		"path": target, "content": "new\n", "confirm": "SAVE wrong.txt",
	})
	if rec.Code != 400 {
		t.Fatalf("save wrong confirm: %d", rec.Code)
	}
	rec = doJSON(t, app, "POST", "/api/files/save", map[string]any{
		"path": target, "content": "new\n", "confirm": "SAVE note.txt",
	})
	obj = areaDecodeBody(t, rec)
	if rec.Code != 200 || obj["ok"] != "true" || obj["backup"] != "created" || obj["created"] != false {
		t.Fatalf("save: %d %v", rec.Code, obj)
	}
	data, _ := os.ReadFile(target)
	if string(data) != "new\n" {
		t.Fatalf("saved content %q", data)
	}
	backups, _ := os.ReadDir(filepath.Join(state, "backups"))
	if len(backups) != 1 {
		t.Fatalf("expected one backup, got %d", len(backups))
	}
	// Binary and non-text files are not editable.
	writeFile(t, filepath.Join(root, "bin.txt"), "a\x00b")
	rec = doReq(t, app, "GET", "/api/files/read?path="+url.QueryEscape(filepath.Join(root, "bin.txt")), nil, "")
	if rec.Code != 415 {
		t.Fatalf("binary read: %d", rec.Code)
	}
	writeFile(t, filepath.Join(root, "data.bin"), "x")
	rec = doReq(t, app, "GET", "/api/files/read?path="+url.QueryEscape(filepath.Join(root, "data.bin")), nil, "")
	if rec.Code != 415 {
		t.Fatalf("non-text read: %d", rec.Code)
	}
}

func TestFileProfileCreate(t *testing.T) {
	app, root, _, _ := areaTestApp(t, false)
	oldRoot, oldHome, oldProfileDir := ffpRoot, rootHomePath, profileDirPath
	ffpRoot = root
	rootHomePath = filepath.Join(root, "home", "root")
	profileDirPath = filepath.Join(root, "etc", "profile.d")
	defer func() { ffpRoot, rootHomePath, profileDirPath = oldRoot, oldHome, oldProfileDir }()
	if err := os.MkdirAll(rootHomePath, 0755); err != nil {
		t.Fatal(err)
	}
	profile := filepath.Join(rootHomePath, ".profile")
	rec := doReq(t, app, "GET", "/api/files/read?path="+url.QueryEscape(profile), nil, "")
	obj := areaDecodeBody(t, rec)
	if rec.Code != 200 || obj["exists"] != false || obj["content"] != "" {
		t.Fatalf("missing profile read: %d %v", rec.Code, obj)
	}
	rec = doJSON(t, app, "POST", "/api/files/save", map[string]any{
		"path": profile, "content": "export A=1\n", "confirm": "SAVE .profile",
	})
	obj = areaDecodeBody(t, rec)
	if rec.Code != 200 || obj["created"] != true || obj["backup"] != "not needed" {
		t.Fatalf("profile create: %d %v", rec.Code, obj)
	}
	fi, err := os.Stat(profile)
	if err != nil || fi.Mode().Perm() != 0644 {
		t.Fatalf("profile mode: %v %v", fi, err)
	}
	// A missing non-profile file cannot be created through save.
	rec = doJSON(t, app, "POST", "/api/files/save", map[string]any{
		"path": filepath.Join(root, "nope.txt"), "content": "x", "confirm": "SAVE nope.txt",
	})
	if rec.Code != 502 {
		t.Fatalf("missing non-profile save: expected 502 like Python, got %d", rec.Code)
	}
}

func TestFileUploadOctetStream(t *testing.T) {
	app, root, _, _ := areaTestApp(t, false)
	target := "/api/files/upload?path=" + url.QueryEscape(root) + "&name=up.bin"
	rec := doReq(t, app, "POST", target, []byte("payload"), "application/octet-stream")
	obj := areaDecodeBody(t, rec)
	if rec.Code != 201 || obj["size"] != float64(7) || obj["ok"] != "true" {
		t.Fatalf("upload: %d %v", rec.Code, obj)
	}
	data, _ := os.ReadFile(filepath.Join(root, "up.bin"))
	if string(data) != "payload" {
		t.Fatalf("uploaded %q", data)
	}
	rec = doReq(t, app, "POST", target, []byte("again"), "application/octet-stream")
	if rec.Code != 409 {
		t.Fatalf("upload overwrite: expected 409, got %d", rec.Code)
	}
	rec = doReq(t, app, "POST", "/api/files/upload?path="+url.QueryEscape(root)+"&name=two.bin",
		[]byte("x"), "multipart/form-data; boundary=x")
	if rec.Code != 400 {
		t.Fatalf("multipart upload must be rejected: %d", rec.Code)
	}
	rec = doReq(t, app, "POST", "/api/files/upload?path="+url.QueryEscape(root)+"&name=pkg.txz",
		[]byte("x"), "application/octet-stream")
	if rec.Code != 400 {
		t.Fatalf("package upload via files: %d", rec.Code)
	}
	rec = doReq(t, app, "POST", target+"&extra=1", []byte("x"), "application/octet-stream")
	if rec.Code != 400 {
		t.Fatalf("extra query value: %d", rec.Code)
	}
	rec = doReq(t, app, "POST", "/api/files/upload?path="+url.QueryEscape(root)+"&name=empty.bin",
		[]byte{}, "application/octet-stream")
	if rec.Code != 400 {
		t.Fatalf("empty upload: %d", rec.Code)
	}
}

func TestFileDownloadAndPreviewRange(t *testing.T) {
	app, root, _, _ := areaTestApp(t, false)
	img := filepath.Join(root, "pic.png")
	writeFile(t, img, "0123456789")
	rec := doReq(t, app, "GET", "/api/files/download?path="+url.QueryEscape(img), nil, "")
	if rec.Code != 200 || rec.Body.String() != "0123456789" ||
		!strings.Contains(rec.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("download: %d %q", rec.Code, rec.Body.String())
	}
	req := httptest.NewRequest("GET", "http://127.0.0.1:8888/api/files/preview?path="+url.QueryEscape(img), nil)
	req.Host = "127.0.0.1:8888"
	req.Header.Set("Range", "bytes=2-5")
	rec = httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, req)
	if rec.Code != 206 || rec.Body.String() != "2345" ||
		rec.Header().Get("Content-Range") != "bytes 2-5/10" ||
		rec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("preview range: %d %q %v", rec.Code, rec.Body.String(), rec.Header())
	}
	req.Header.Set("Range", "bytes=-3")
	rec = httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, req)
	if rec.Code != 206 || rec.Body.String() != "789" {
		t.Fatalf("preview suffix range: %d %q", rec.Code, rec.Body.String())
	}
	req.Header.Set("Range", "bytes=99-100")
	rec = httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, req)
	if rec.Code != 416 || rec.Header().Get("Content-Range") != "bytes */10" {
		t.Fatalf("preview bad range: %d", rec.Code)
	}
	rec = doReq(t, app, "HEAD", "/api/files/preview?path="+url.QueryEscape(img), nil, "")
	if rec.Code != 200 || rec.Body.Len() != 0 || rec.Header().Get("Content-Length") != "10" {
		t.Fatalf("preview HEAD: %d len=%d", rec.Code, rec.Body.Len())
	}
	writeFile(t, filepath.Join(root, "sound.ogg"), "ogg")
	rec = doReq(t, app, "GET", "/api/files/preview?path="+url.QueryEscape(filepath.Join(root, "sound.ogg")), nil, "")
	if rec.Code != 415 {
		t.Fatalf("ogg preview must match Python mimetypes rejection: %d", rec.Code)
	}
	writeFile(t, filepath.Join(root, "note.txt"), "x")
	rec = doReq(t, app, "GET", "/api/files/preview?path="+url.QueryEscape(filepath.Join(root, "note.txt")), nil, "")
	if rec.Code != 415 {
		t.Fatalf("text preview: %d", rec.Code)
	}
}

func tarNames(t *testing.T, data []byte) []string {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	reader := tar.NewReader(gz)
	names := []string{}
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, header.Name)
	}
	return names
}

func TestFileArchiveAndSelection(t *testing.T) {
	app, root, _, _ := areaTestApp(t, false)
	writeFile(t, filepath.Join(root, "dir", "a.txt"), "a")
	writeFile(t, filepath.Join(root, "dir", "sub", "b.txt"), "b")
	writeFile(t, filepath.Join(root, "dir", ".env"), "secret")
	if err := os.Symlink(filepath.Join(root, "dir", "a.txt"), filepath.Join(root, "dir", "link.txt")); err != nil {
		t.Fatal(err)
	}
	rec := doReq(t, app, "GET", "/api/files/archive?path="+url.QueryEscape(filepath.Join(root, "dir")), nil, "")
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/gzip" {
		t.Fatalf("archive: %d", rec.Code)
	}
	names := tarNames(t, rec.Body.Bytes())
	joined := strings.Join(names, ",")
	if !strings.Contains(joined, "dir/a.txt") || !strings.Contains(joined, "dir/sub/b.txt") ||
		strings.Contains(joined, ".env") || strings.Contains(joined, "link.txt") {
		t.Fatalf("archive entries: %v", names)
	}
	rec = doReq(t, app, "HEAD", "/api/files/archive?path="+url.QueryEscape(filepath.Join(root, "dir")), nil, "")
	if rec.Code != 200 || rec.Body.Len() != 0 {
		t.Fatalf("archive HEAD: %d", rec.Code)
	}
	rec = doReq(t, app, "GET", "/api/files/archive?path="+url.QueryEscape("/"), nil, "")
	if rec.Code != 400 {
		t.Fatalf("archive root: %d", rec.Code)
	}
	rec = doJSON(t, app, "POST", "/api/files/archive-selection", map[string]any{
		"paths": []string{filepath.Join(root, "dir", "a.txt"), filepath.Join(root, "dir", "sub")},
	})
	if rec.Code != 200 {
		t.Fatalf("selection: %d %s", rec.Code, rec.Body.String())
	}
	names = tarNames(t, rec.Body.Bytes())
	joined = strings.Join(names, ",")
	if !strings.Contains(joined, "001-a.txt") || !strings.Contains(joined, "002-sub/b.txt") {
		t.Fatalf("selection entries: %v", names)
	}
	rec = doJSON(t, app, "POST", "/api/files/archive-selection", map[string]any{
		"paths": []string{"/ffp"},
	})
	if rec.Code != 403 {
		t.Fatalf("selection root: %d", rec.Code)
	}
	rec = doJSON(t, app, "POST", "/api/files/archive-selection", map[string]any{
		"paths": []string{filepath.Join(root, "dir", "a.txt"), filepath.Join(root, "dir", "a.txt")},
	})
	if rec.Code != 400 {
		t.Fatalf("selection duplicate: %d", rec.Code)
	}
}

func makeZip(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	for name, content := range entries {
		w, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestFileArchiveUpload(t *testing.T) {
	app, root, _, _ := areaTestApp(t, false)
	dest := filepath.Join(root, "dest")
	if err := os.MkdirAll(dest, 0755); err != nil {
		t.Fatal(err)
	}
	archive := makeZip(t, map[string]string{"x/a.txt": "hello", "b.txt": "world"})
	target := "/api/files/archive-upload?path=" + url.QueryEscape(dest) + "&name=pack.zip"
	rec := doReq(t, app, "POST", target, archive, "application/octet-stream")
	obj := areaDecodeBody(t, rec)
	if rec.Code != 201 || obj["ok"] != true {
		t.Fatalf("archive upload: %d %v", rec.Code, obj)
	}
	extracted := obj["extracted"].(map[string]any)
	if extracted["files"] != float64(2) || extracted["bytes"] != float64(10) {
		t.Fatalf("extracted: %v", extracted)
	}
	data, _ := os.ReadFile(filepath.Join(dest, "x", "a.txt"))
	if string(data) != "hello" {
		t.Fatalf("extracted content %q", data)
	}
	// Traversal member is rejected and rolled back.
	evil := makeZip(t, map[string]string{"good.txt": "g", "../evil.txt": "e"})
	rec = doReq(t, app, "POST", target, evil, "application/octet-stream")
	if rec.Code != 400 {
		t.Fatalf("traversal archive: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dest, "good.txt")); !os.IsNotExist(err) {
		t.Fatal("rollback must remove files created before the failure")
	}
	if _, err := os.Stat(filepath.Join(root, "evil.txt")); !os.IsNotExist(err) {
		t.Fatal("traversal file must not exist")
	}
	// Overwrite is a conflict and also rolls back.
	clash := makeZip(t, map[string]string{"new.txt": "n", "b.txt": "clash"})
	rec = doReq(t, app, "POST", target, clash, "application/octet-stream")
	if rec.Code != 409 {
		t.Fatalf("overwrite archive: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dest, "new.txt")); !os.IsNotExist(err) {
		t.Fatal("conflict rollback failed")
	}
	// Unsupported archive name.
	rec = doReq(t, app, "POST", "/api/files/archive-upload?path="+url.QueryEscape(dest)+"&name=pack.rar",
		archive, "application/octet-stream")
	if rec.Code != 400 {
		t.Fatalf("rar archive: %d", rec.Code)
	}
}

func TestArchiveSafePartsAndTarSymlink(t *testing.T) {
	for _, name := range []string{"../x", "/abs", "a/../../b", `a\b`, "C:/x", strings.Repeat("a", 256)} {
		if _, err := safeArchiveParts(name); err == nil {
			t.Fatalf("safeArchiveParts(%q) must fail", name)
		}
	}
	parts, err := safeArchiveParts("./a//b.txt")
	if err != nil || strings.Join(parts, "/") != "a/b.txt" {
		t.Fatalf("parts: %v %v", parts, err)
	}
	// Tar with a symlink member is rejected.
	app, root, _, _ := areaTestApp(t, false)
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd", Mode: 0777})
	_ = tw.Close()
	_ = gz.Close()
	archivePath := filepath.Join(root, "link.tar.gz")
	if err := os.WriteFile(archivePath, buf.Bytes(), 0644); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(root, "out")
	if err := os.MkdirAll(dest, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := app.extractArchiveSafe(archivePath, dest); err == nil {
		t.Fatal("symlink tar member must be rejected")
	}
}

func TestFileCreateRenameChmodDelete(t *testing.T) {
	app, root, _, state := areaTestApp(t, false)
	rec := doJSON(t, app, "POST", "/api/files/create", map[string]any{
		"path": root, "name": "made.txt", "kind": "file",
	})
	if rec.Code != 201 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, app, "POST", "/api/files/create", map[string]any{
		"path": root, "name": "made.txt", "kind": "file",
	})
	if rec.Code != 409 {
		t.Fatalf("create existing: %d", rec.Code)
	}
	made := filepath.Join(root, "made.txt")
	rec = doJSON(t, app, "POST", "/api/files/rename", map[string]any{
		"path": made, "name": "renamed.txt", "confirm": "RENAME " + made + " -> renamed.txt",
	})
	if rec.Code != 200 {
		t.Fatalf("rename: %d %s", rec.Code, rec.Body.String())
	}
	renamed := filepath.Join(root, "renamed.txt")
	rec = doJSON(t, app, "POST", "/api/files/chmod", map[string]any{
		"path": renamed, "mode": "640", "confirm": "CHMOD " + renamed + " 640",
	})
	obj := areaDecodeBody(t, rec)
	if rec.Code != 200 || obj["mode"] != "0640" {
		t.Fatalf("chmod: %d %v", rec.Code, obj)
	}
	if fi, _ := os.Stat(renamed); fi.Mode().Perm() != 0640 {
		t.Fatalf("chmod mode %v", fi.Mode())
	}
	rec = doJSON(t, app, "POST", "/api/files/chmod", map[string]any{
		"path": renamed, "mode": "4755", "confirm": "CHMOD " + renamed + " 4755",
	})
	if rec.Code != 400 {
		t.Fatalf("setuid chmod: %d", rec.Code)
	}
	rec = doJSON(t, app, "POST", "/api/files/delete", map[string]any{
		"path": renamed, "confirm": "DELETE renamed.txt",
	})
	obj = areaDecodeBody(t, rec)
	if rec.Code != 200 || obj["ok"] != true || obj["backup"] != "created" {
		t.Fatalf("delete: %d %v", rec.Code, obj)
	}
	// Directory delete backs up a tarball first. Mount table fixture: empty.
	oldMounts := procMountsPath
	mounts := filepath.Join(t.TempDir(), "mounts")
	writeFile(t, mounts, "proc /proc proc rw 0 0\n")
	procMountsPath = mounts
	defer func() { procMountsPath = oldMounts }()
	writeFile(t, filepath.Join(root, "tree", "leaf.txt"), "leaf")
	tree := filepath.Join(root, "tree")
	rec = doJSON(t, app, "POST", "/api/files/delete", map[string]any{
		"path": tree, "confirm": "DELETE tree",
	})
	if rec.Code != 400 {
		t.Fatalf("dir delete needs recursive phrase: %d", rec.Code)
	}
	rec = doJSON(t, app, "POST", "/api/files/delete", map[string]any{
		"path": tree, "confirm": "DELETE RECURSIVELY tree",
	})
	obj = areaDecodeBody(t, rec)
	if rec.Code != 200 || !strings.HasSuffix(obj["backup"].(string), ".tar.gz") {
		t.Fatalf("dir delete: %d %v", rec.Code, obj)
	}
	if _, err := os.Stat(filepath.Join(state, "backups", obj["backup"].(string))); err != nil {
		t.Fatalf("dir backup missing: %v", err)
	}
	if _, err := os.Stat(tree); !os.IsNotExist(err) {
		t.Fatal("tree must be deleted")
	}
}

func TestFileRunScriptJob(t *testing.T) {
	app, root, _, _ := areaTestApp(t, false)
	logPath := filepath.Join(t.TempDir(), "sh.log")
	fake := fakeBinary(t, "echo \"args:$@\" >> "+logPath+"\necho script-output")
	old := shCommand
	shCommand = func(name string) string { return fake }
	defer func() { shCommand = old }()
	script := filepath.Join(root, "job.sh")
	writeFile(t, script, "echo hi\n")
	rec := doJSON(t, app, "POST", "/api/files/run", map[string]any{
		"path": script, "confirm": "RUN " + script,
	})
	if rec.Code != 202 {
		t.Fatalf("run: %d %s", rec.Code, rec.Body.String())
	}
	job := areaDecodeBody(t, rec)
	if job["kind"] != "run script "+script || job["state"] != "running" {
		t.Fatalf("job shape: %v", job)
	}
	if _, hasEnded := job["ended_at"]; hasEnded {
		t.Fatal("running job must not carry ended_at")
	}
	done := areaWaitJob(t, app, job["id"].(string))
	if done["state"] != "completed" || done["output"] != "script-output" {
		t.Fatalf("finished job: %v", done)
	}
	logged, _ := os.ReadFile(logPath)
	if !strings.Contains(string(logged), "args:"+script) {
		t.Fatalf("shell argv: %q", logged)
	}
	rec = doJSON(t, app, "POST", "/api/files/run", map[string]any{
		"path": script, "confirm": "RUN wrong",
	})
	if rec.Code != 400 {
		t.Fatalf("run wrong confirm: %d", rec.Code)
	}
}

func TestFileSaveSSHDValidation(t *testing.T) {
	app, root, _, _ := areaTestApp(t, false)
	config := filepath.Join(root, "etc", "ssh", "sshd_config")
	writeFile(t, config, "Port 22\n")
	fake := fakeBinary(t, "grep -q BAD \"$3\" && { echo 'bad config' >&2; exit 1; }\nexit 0")
	oldConfig, oldBinary := sshdConfigPath, sshdBinaryPath
	sshdConfigPath, sshdBinaryPath = config, fake
	t.Cleanup(func() { sshdConfigPath, sshdBinaryPath = oldConfig, oldBinary })

	rec := doJSON(t, app, "POST", "/api/files/save", map[string]any{
		"path": config, "content": "BAD directive\n", "confirm": "SAVE sshd_config",
	})
	if rec.Code != 422 {
		t.Fatalf("sshd rejected save: %d %s", rec.Code, rec.Body.String())
	}
	data, _ := os.ReadFile(config)
	if string(data) != "Port 22\n" {
		t.Fatalf("config must be unchanged, got %q", data)
	}
	rec = doJSON(t, app, "POST", "/api/files/save", map[string]any{
		"path": config, "content": "Port 2222\n", "confirm": "SAVE sshd_config",
	})
	if rec.Code != 200 {
		t.Fatalf("sshd accepted save: %d %s", rec.Code, rec.Body.String())
	}
	// Managed SSH config cannot be renamed or deleted.
	rec = doJSON(t, app, "POST", "/api/files/delete", map[string]any{
		"path": config, "confirm": "DELETE sshd_config",
	})
	if rec.Code != 403 {
		t.Fatalf("sshd delete: %d", rec.Code)
	}
}
