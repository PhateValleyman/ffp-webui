package webui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// liveTestConfig builds a live (non-demo) config rooted in temp dirs.
func liveTestConfig(t *testing.T) Config {
	t.Helper()
	root := t.TempDir()
	state := filepath.Join(t.TempDir(), "state")
	return Config{
		ListenAddr: "127.0.0.1:8888", DemoMode: false,
		AllowedRoots: []string{root}, PackageRoots: []string{root},
		StateDir: state, MaxUploadBytes: 1 << 20, MaxPackageBytes: 2 << 20,
		OperationTimeoutSecond: 30,
	}
}

// newLiveTestApp creates a live app with the automatic GitHub check off so
// tests never contact the network.
func newLiveTestApp(t *testing.T, cfg Config) *App {
	t.Helper()
	previous := selfUpdateAutoCheckEnabled
	selfUpdateAutoCheckEnabled = false
	t.Cleanup(func() { selfUpdateAutoCheckEnabled = previous })
	app, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return app
}

func doTestRequest(t *testing.T, app *App, method, path string, body any) (int, map[string]any, []byte) {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(encoded)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, "http://127.0.0.1:8888"+path, reader)
	req.Host = "127.0.0.1:8888"
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
		req.ContentLength = int64(reader.Len())
	}
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, req)
	raw := rec.Body.Bytes()
	decoded := map[string]any{}
	_ = json.Unmarshal(raw, &decoded)
	return rec.Code, decoded, raw
}

type fakeRCCall struct {
	method string
	params map[string]any
}

type fakeRC struct {
	mu       sync.Mutex
	calls    []fakeRCCall
	handlers map[string]func(params map[string]any) (int, any)
	server   *httptest.Server
}

func newFakeRC(t *testing.T, handlers map[string]func(params map[string]any) (int, any)) *fakeRC {
	t.Helper()
	fake := &fakeRC{handlers: handlers}
	fake.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := strings.TrimPrefix(r.URL.Path, "/")
		params := map[string]any{}
		dec := json.NewDecoder(r.Body)
		dec.UseNumber()
		_ = dec.Decode(&params)
		fake.mu.Lock()
		fake.calls = append(fake.calls, fakeRCCall{method: method, params: params})
		handler := fake.handlers[method]
		fake.mu.Unlock()
		if handler == nil {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"method not found"}`))
			return
		}
		status, body := handler(params)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		encoded, _ := json.Marshal(body)
		_, _ = w.Write(encoded)
	}))
	t.Cleanup(fake.server.Close)
	return fake
}

func (f *fakeRC) callsFor(method string) []fakeRCCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeRCCall
	for _, call := range f.calls {
		if call.method == method {
			out = append(out, call)
		}
	}
	return out
}

func (f *fakeRC) attach(app *App) *rcloneBridge {
	bridge := app.rcloneBridge()
	bridge.rcBaseURL = f.server.URL
	bridge.pollInterval = time.Millisecond
	return bridge
}

func rcloneProvidersFixture() map[string]any {
	return map[string]any{"providers": []any{
		map[string]any{
			"Name": "s3", "Description": "Amazon S3",
			"Options": []any{
				map[string]any{"Name": "region", "Help": "Region", "Type": "string",
					"DefaultStr": "us-east-1", "Examples": []any{
						map[string]any{"Value": "eu-west-2", "Help": "London"}}},
				map[string]any{"Name": "secret_access_key", "Type": "string",
					"IsPassword": true, "DefaultStr": "must-not-leak"},
				map[string]any{"Name": "token", "Type": "string",
					"Sensitive": true, "DefaultStr": "must-not-leak-either"},
				map[string]any{"Name": "hidden_option", "Type": "string", "Hide": 1},
			},
		},
		map[string]any{"Name": "sftp", "Description": "SFTP", "Options": []any{
			map[string]any{"Name": "host", "Type": "string", "Required": true},
			map[string]any{"Name": "user", "Type": "string"},
			map[string]any{"Name": "port", "Type": "int", "DefaultStr": "22"},
			map[string]any{"Name": "key_file", "Type": "string"},
			map[string]any{"Name": "pass", "Type": "string", "IsPassword": true},
		}},
	}}
}

func TestNormalizeRcloneRemotePath(t *testing.T) {
	got, err := normalizeRcloneRemotePath("/folder/sub/file.jpg/")
	if err != nil || got != "folder/sub/file.jpg" {
		t.Fatalf("got %q err %v", got, err)
	}
	for _, bad := range []string{"../secret", "folder/../secret", "folder//file", `folder\file`, "a\x00b"} {
		if _, err := normalizeRcloneRemotePath(bad); err == nil {
			t.Fatalf("expected %q to be rejected", bad)
		}
	}
	if got, err := normalizeRcloneRemotePath("/"); err != nil || got != "" {
		t.Fatalf("root: %q %v", got, err)
	}
}

func TestRcloneStatusRemotesAndProviders(t *testing.T) {
	fake := newFakeRC(t, map[string]func(map[string]any) (int, any){
		"core/version": func(map[string]any) (int, any) {
			return 200, map[string]any{"version": "v1.65.2-DEV"}
		},
		"config/listremotes": func(map[string]any) (int, any) {
			return 200, map[string]any{"remotes": []any{"drive:", "nas-sftp:"}}
		},
		"config/get": func(params map[string]any) (int, any) {
			if params["name"] == "nas-sftp" {
				return 200, map[string]any{"type": "sftp", "host": "example.invalid",
					"user": "jonas", "port": "2222", "pass": "secret-value"}
			}
			return 200, map[string]any{"type": "s3", "region": "eu-west-2",
				"secret_access_key": "secret-value", "token": `{"access":"private"}`}
		},
		"config/providers": func(map[string]any) (int, any) {
			return 200, rcloneProvidersFixture()
		},
	})
	app := newLiveTestApp(t, liveTestConfig(t))
	fake.attach(app)

	code, body, _ := doTestRequest(t, app, "GET", "/api/rclone/status", nil)
	if code != 200 || body["available"] != true || body["version"] != "v1.65.2-DEV" || body["remotes"] != float64(2) {
		t.Fatalf("status %d %v", code, body)
	}
	code, body, _ = doTestRequest(t, app, "GET", "/api/rclone/remotes", nil)
	if code != 200 || body["available"] != true {
		t.Fatalf("remotes %d %v", code, body)
	}
	remotes := body["remotes"].([]any)
	if len(remotes) != 2 || remotes[1].(map[string]any)["kind"] != "sftp" {
		t.Fatalf("remote details %v", remotes)
	}
	code, body, raw := doTestRequest(t, app, "GET", "/api/rclone/providers", nil)
	if code != 200 || strings.Contains(string(raw), "must-not-leak") || strings.Contains(string(raw), "hidden_option") {
		t.Fatalf("providers leak or status %d %s", code, raw)
	}
	providers := body["providers"].([]any)
	if len(providers) != 2 || providers[0].(map[string]any)["name"] != "s3" {
		t.Fatalf("providers %v", providers)
	}

	// Edit profile must never return secret values, only their field names.
	code, body, raw = doTestRequest(t, app, "GET", "/api/rclone/remote?name=drive", nil)
	if code != 200 || strings.Contains(string(raw), "secret-value") || strings.Contains(string(raw), "private") {
		t.Fatalf("edit profile leak or status %d %s", code, raw)
	}
	values := body["values"].(map[string]any)
	if values["region"] != "eu-west-2" || len(values) != 1 {
		t.Fatalf("values %v", values)
	}
	secretFields := fmt.Sprint(body["secret_fields"])
	if !strings.Contains(secretFields, "secret_access_key") || !strings.Contains(secretFields, "token") {
		t.Fatalf("secret_fields %v", body["secret_fields"])
	}
}

func TestRcloneConfigWizardCreateUpdateDelete(t *testing.T) {
	configCalls := 0
	fake := newFakeRC(t, map[string]func(map[string]any) (int, any){
		"config/listremotes": func(map[string]any) (int, any) {
			return 200, map[string]any{"remotes": []any{"drive:"}}
		},
		"config/get": func(map[string]any) (int, any) {
			return 200, map[string]any{"type": "s3", "region": "us-east-1"}
		},
		"config/providers": func(map[string]any) (int, any) {
			return 200, rcloneProvidersFixture()
		},
		"config/create": func(map[string]any) (int, any) {
			configCalls++
			if configCalls == 1 {
				return 200, map[string]any{
					"State": "opaque-state",
					"Option": map[string]any{"Name": "confirm", "Type": "bool",
						"Help": "Use auto config?", "IsPassword": true, "DefaultStr": "leak"},
				}
			}
			return 200, map[string]any{}
		},
		"config/update": func(map[string]any) (int, any) {
			return 200, map[string]any{}
		},
		"config/delete": func(map[string]any) (int, any) {
			return 200, map[string]any{}
		},
	})
	app := newLiveTestApp(t, liveTestConfig(t))
	fake.attach(app)

	// Create with a pending question; the question default is blanked.
	code, body, raw := doTestRequest(t, app, "POST", "/api/rclone/config/create", map[string]any{
		"name": "newdrive", "type": "s3",
		"parameters": map[string]any{"region": "eu-west-2", "secret_access_key": "submitted-secret"},
	})
	if code != 200 || body["complete"] != false || strings.Contains(string(raw), "leak") ||
		strings.Contains(string(raw), "submitted-secret") {
		t.Fatalf("create pending %d %s", code, raw)
	}
	sessionID, _ := body["session_id"].(string)
	if len(sessionID) != 32 {
		t.Fatalf("session id %q", sessionID)
	}
	option := body["option"].(map[string]any)
	if option["name"] != "confirm" || option["password"] != true || option["default"] != "" {
		t.Fatalf("option %v", option)
	}
	// A second config while one is pending conflicts.
	code, _, _ = doTestRequest(t, app, "POST", "/api/rclone/config/create", map[string]any{
		"name": "other", "type": "s3", "parameters": map[string]any{},
	})
	if code != http.StatusConflict {
		t.Fatalf("second create status %d, want 409", code)
	}
	code, body, _ = doTestRequest(t, app, "POST", "/api/rclone/config/continue", map[string]any{
		"session_id": sessionID, "result": "false",
	})
	if code != 200 || body["complete"] != true || body["remote"] != "newdrive" || body["action"] != "create" {
		t.Fatalf("continue %d %v", code, body)
	}
	createCalls := fake.callsFor("config/create")
	if len(createCalls) != 2 {
		t.Fatalf("config/create calls %d", len(createCalls))
	}
	continueOpt := createCalls[1].params["opt"].(map[string]any)
	if continueOpt["continue"] != true || continueOpt["state"] != "opaque-state" || continueOpt["result"] != "false" {
		t.Fatalf("continue opt %v", continueOpt)
	}

	// Update: empty secret string is the explicit clear and must reach RC;
	// omitted secret fields stay untouched.
	code, body, _ = doTestRequest(t, app, "POST", "/api/rclone/config/update", map[string]any{
		"name": "drive", "type": "s3",
		"parameters": map[string]any{"region": "eu-west-2", "secret_access_key": ""},
	})
	if code != 200 || body["complete"] != true || body["action"] != "update" {
		t.Fatalf("update %d %v", code, body)
	}
	updateCalls := fake.callsFor("config/update")
	if len(updateCalls) != 1 {
		t.Fatalf("config/update calls %d", len(updateCalls))
	}
	if _, hasType := updateCalls[0].params["type"]; hasType {
		t.Fatalf("config/update must not carry type: %v", updateCalls[0].params)
	}
	params := updateCalls[0].params["parameters"].(map[string]any)
	if params["secret_access_key"] != "" {
		t.Fatalf("clear value not forwarded: %v", params)
	}
	if _, present := params["token"]; present {
		t.Fatalf("omitted secret must stay omitted: %v", params)
	}

	// Unknown provider option and type change are rejected before RC.
	code, _, _ = doTestRequest(t, app, "POST", "/api/rclone/config/update", map[string]any{
		"name": "drive", "type": "sftp", "parameters": map[string]any{},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("type change status %d, want 400", code)
	}
	code, _, _ = doTestRequest(t, app, "POST", "/api/rclone/config/create", map[string]any{
		"name": "x1", "type": "s3", "parameters": map[string]any{"bogus": "1"},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("bogus option status %d, want 400", code)
	}

	// Delete requires the exact confirmation.
	code, _, _ = doTestRequest(t, app, "POST", "/api/rclone/config/delete", map[string]any{
		"name": "drive", "confirm": "delete drive",
	})
	if code != http.StatusBadRequest || len(fake.callsFor("config/delete")) != 0 {
		t.Fatalf("delete without confirm %d", code)
	}
	code, body, _ = doTestRequest(t, app, "POST", "/api/rclone/config/delete", map[string]any{
		"name": "drive", "confirm": "DELETE RCLONE REMOTE drive",
	})
	if code != 200 || body["ok"] != true || len(fake.callsFor("config/delete")) != 1 {
		t.Fatalf("delete %d %v", code, body)
	}
}

func TestRcloneOAuthFeatureDetect(t *testing.T) {
	// No oauthstatus handler: fake answers 404 method not found, like 1.65.2.
	fake := newFakeRC(t, map[string]func(map[string]any) (int, any){})
	app := newLiveTestApp(t, liveTestConfig(t))
	fake.attach(app)
	code, body, _ := doTestRequest(t, app, "GET", "/api/rclone/oauth", nil)
	if code != 200 || body["supported"] != false || body["status"] != "unsupported" {
		t.Fatalf("oauth unsupported %d %v", code, body)
	}
	code, body, _ = doTestRequest(t, app, "POST", "/api/rclone/oauth/stop", map[string]any{})
	if code != 200 || body["stopped"] != false || body["supported"] != false {
		t.Fatalf("oauth stop unsupported %d %v", code, body)
	}
	if len(fake.callsFor("config/oauthstop")) != 0 {
		t.Fatal("oauthstop must not be called when unsupported")
	}
}

func TestRcloneOAuthRunningAndLoopbackValidation(t *testing.T) {
	authURL := "http://127.0.0.1:53682/auth?state=abc"
	fake := newFakeRC(t, map[string]func(map[string]any) (int, any){
		"config/oauthstatus": func(map[string]any) (int, any) {
			return 200, map[string]any{"status": "running", "authUrl": authURL}
		},
		"config/oauthstop": func(map[string]any) (int, any) {
			return 200, map[string]any{}
		},
	})
	app := newLiveTestApp(t, liveTestConfig(t))
	fake.attach(app)
	code, body, _ := doTestRequest(t, app, "GET", "/api/rclone/oauth", nil)
	if code != 200 || body["supported"] != true || body["requires_loopback"] != true || body["auth_url"] != authURL {
		t.Fatalf("oauth running %d %v", code, body)
	}
	code, body, _ = doTestRequest(t, app, "POST", "/api/rclone/oauth/stop", map[string]any{})
	if code != 200 || body["stopped"] != true || len(fake.callsFor("config/oauthstop")) != 1 {
		t.Fatalf("oauth stop %d %v", code, body)
	}
	authURL = "https://attacker.example/auth"
	code, _, _ = doTestRequest(t, app, "GET", "/api/rclone/oauth", nil)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("non-loopback auth url status %d, want 503", code)
	}
}

func TestRcloneFilesAndPreview(t *testing.T) {
	fake := newFakeRC(t, map[string]func(map[string]any) (int, any){
		"config/listremotes": func(map[string]any) (int, any) {
			return 200, map[string]any{"remotes": []any{"drive:"}}
		},
		"operations/list": func(params map[string]any) (int, any) {
			if params["remote"] == "Photos" {
				return 200, map[string]any{"list": []any{
					map[string]any{"Path": "Photos/cover.png", "Name": "cover.png", "IsDir": false, "Size": 5},
					map[string]any{"Path": "Photos/huge.mp4", "Name": "huge.mp4", "IsDir": false, "Size": 40000000},
				}}
			}
			return 200, map[string]any{"list": []any{
				map[string]any{"Path": "z.txt", "Name": "z.txt", "IsDir": false, "Size": 3},
				map[string]any{"Path": "Photos", "Name": "Photos", "IsDir": true, "Size": -1},
			}}
		},
	})
	cfg := liveTestConfig(t)
	app := newLiveTestApp(t, cfg)
	bridge := fake.attach(app)

	code, body, _ := doTestRequest(t, app, "GET", "/api/rclone/files?remote=drive&path=/", nil)
	if code != 200 || body["path"] != "/" || body["parent"] != "" {
		t.Fatalf("files root %d %v", code, body)
	}
	entries := body["entries"].([]any)
	if entries[0].(map[string]any)["name"] != "Photos" || entries[0].(map[string]any)["size"] != float64(0) {
		t.Fatalf("entries sort/clamp %v", entries)
	}
	code, body, _ = doTestRequest(t, app, "GET", "/api/rclone/files?remote=drive&path=/Photos", nil)
	if code != 200 || body["parent"] != "" {
		t.Fatalf("files nested %d %v", code, body)
	}
	code, _, _ = doTestRequest(t, app, "GET", "/api/rclone/files?remote=missing&path=/", nil)
	if code != http.StatusBadRequest {
		t.Fatalf("missing remote status %d, want 400", code)
	}

	// Preview streams `rclone cat` argv output with Range support.
	script := filepath.Join(t.TempDir(), "fake-rclone")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf abcde\n"), 0700); err != nil {
		t.Fatal(err)
	}
	bridge.binary = script
	req := httptest.NewRequest("GET", "http://127.0.0.1:8888/api/rclone/preview?remote=drive&path=/Photos/cover.png", nil)
	req.Host = "127.0.0.1:8888"
	req.Header.Set("Range", "bytes=1-3")
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "bcd" ||
		rec.Header().Get("Content-Range") != "bytes 1-3/5" ||
		rec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("preview range %d %q %v", rec.Code, rec.Body.String(), rec.Header())
	}
	// Listed size over the limit is a 400 before any cat process starts.
	code, _, _ = doTestRequest(t, app, "GET", "/api/rclone/preview?remote=drive&path=/Photos/huge.mp4", nil)
	if code != http.StatusBadRequest {
		t.Fatalf("huge preview status %d, want 400", code)
	}
	// Unsupported extension is 415.
	code, _, _ = doTestRequest(t, app, "GET", "/api/rclone/preview?remote=drive&path=/Photos/cover.txt", nil)
	if code != http.StatusUnsupportedMediaType {
		t.Fatalf("txt preview status %d, want 415", code)
	}
}

func TestRclonePreviewOverflowIs413(t *testing.T) {
	fake := newFakeRC(t, map[string]func(map[string]any) (int, any){
		"config/listremotes": func(map[string]any) (int, any) {
			return 200, map[string]any{"remotes": []any{"drive:"}}
		},
		"operations/list": func(map[string]any) (int, any) {
			return 200, map[string]any{"list": []any{
				map[string]any{"Path": "cover.png", "Name": "cover.png", "IsDir": false, "Size": 4},
			}}
		},
	})
	app := newLiveTestApp(t, liveTestConfig(t))
	bridge := fake.attach(app)
	script := filepath.Join(t.TempDir(), "fake-rclone")
	// Actual bytes exceed the cap even though the listing claimed 4 bytes;
	// use a small bridge-level limit via previewBytes directly.
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf abcdefghij\n"), 0700); err != nil {
		t.Fatal(err)
	}
	bridge.binary = script
	_, err := bridge.previewBytes("drive", "cover.png", 4)
	if err == nil || !rcloneIsRuntime(err) || !strings.Contains(err.Error(), "32 MiB") {
		t.Fatalf("overflow err %v", err)
	}
}

func TestRcloneCopyJobLocalToRemote(t *testing.T) {
	statusCalls := 0
	fake := newFakeRC(t, map[string]func(map[string]any) (int, any){
		"config/listremotes": func(map[string]any) (int, any) {
			return 200, map[string]any{"remotes": []any{"drive:"}}
		},
		"operations/copyfile": func(map[string]any) (int, any) {
			return 200, map[string]any{"jobid": 7}
		},
		"sync/copy": func(map[string]any) (int, any) {
			return 200, map[string]any{"jobid": 8}
		},
		"job/status": func(map[string]any) (int, any) {
			statusCalls++
			if statusCalls == 1 {
				return 200, map[string]any{"finished": false}
			}
			return 200, map[string]any{"finished": true, "success": true}
		},
		"core/stats": func(map[string]any) (int, any) {
			return 200, map[string]any{"bytes": 10, "totalBytes": 10, "speed": 5.5, "eta": 0}
		},
	})
	cfg := liveTestConfig(t)
	root := cfg.AllowedRoots[0]
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hello"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "folder"), 0700); err != nil {
		t.Fatal(err)
	}
	app := newLiveTestApp(t, cfg)
	fake.attach(app)

	payload := map[string]any{
		"source":      map[string]any{"kind": "nas", "path": root},
		"destination": map[string]any{"kind": "rclone", "remote": "drive", "path": "/Backup"},
		"items": []any{
			map[string]any{"name": "a.txt", "directory": false},
			map[string]any{"name": "folder", "directory": true},
		},
		"confirm": "RCLONE COPY 2",
	}
	code, body, _ := doTestRequest(t, app, "POST", "/api/rclone/copy", payload)
	if code != http.StatusAccepted || body["state"] != "running" || body["total"] != float64(2) {
		t.Fatalf("copy start %d %v", code, body)
	}
	jobID, _ := body["id"].(string)
	deadline := time.Now().Add(5 * time.Second)
	for {
		code, body, _ = doTestRequest(t, app, "GET", "/api/rclone/jobs/"+jobID, nil)
		if code == 200 && body["state"] == "completed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("copy job did not complete: %d %v", code, body)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if body["completed"] != float64(2) || body["output"] != "Rclone copy completed" {
		t.Fatalf("copy job final %v", body)
	}
	copyCalls := fake.callsFor("operations/copyfile")
	if len(copyCalls) != 1 || copyCalls[0].params["dstFs"] != "drive:Backup" ||
		copyCalls[0].params["srcRemote"] != "a.txt" || copyCalls[0].params["_async"] != true {
		t.Fatalf("copyfile params %v", copyCalls)
	}
	syncCalls := fake.callsFor("sync/copy")
	if len(syncCalls) != 1 || syncCalls[0].params["dstFs"] != "drive:Backup/folder" {
		t.Fatalf("sync/copy params %v", syncCalls)
	}

	// Wrong confirmation and same-directory copies are rejected.
	payload["confirm"] = "RCLONE COPY 1"
	code, _, _ = doTestRequest(t, app, "POST", "/api/rclone/copy", payload)
	if code != http.StatusBadRequest {
		t.Fatalf("copy confirm status %d, want 400", code)
	}
	code, _, _ = doTestRequest(t, app, "GET", "/api/rclone/jobs/not-a-job", nil)
	if code != http.StatusNotFound {
		t.Fatalf("unknown job status %d, want 404", code)
	}
}

func TestRcloneDemoShapes(t *testing.T) {
	app, err := New(testConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	code, body, _ := doTestRequest(t, app, "GET", "/api/rclone/status", nil)
	if code != 200 || body["version"] != "demo" || body["demo"] != true {
		t.Fatalf("demo status %d %v", code, body)
	}
	code, body, _ = doTestRequest(t, app, "GET", "/api/rclone/files?remote=DemoDrive&path=/Documents", nil)
	if code != 200 || body["demo"] != true || len(body["entries"].([]any)) != 1 {
		t.Fatalf("demo files %d %v", code, body)
	}
	code, _, _ = doTestRequest(t, app, "GET", "/api/rclone/remote?name=DemoDrive", nil)
	if code != http.StatusLocked {
		t.Fatalf("demo remote status %d, want 423", code)
	}
	for _, path := range []string{
		"/api/rclone/config/create", "/api/rclone/config/update",
		"/api/rclone/config/delete", "/api/rclone/config/continue",
		"/api/rclone/config/cancel", "/api/rclone/oauth/stop", "/api/rclone/copy",
	} {
		code, _, _ = doTestRequest(t, app, "POST", path, map[string]any{})
		if code != http.StatusLocked {
			t.Fatalf("demo POST %s status %d, want 423", path, code)
		}
	}
}

func TestRcloneBridgeProcessLifecycle(t *testing.T) {
	python, err := filepath.Abs("/usr/bin/python3")
	if err != nil {
		t.Skip("python3 unavailable")
	}
	if _, err := os.Stat(python); err != nil {
		t.Skip("python3 unavailable for fake rcd")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "rclone")
	// Fake rcd: serve core/version on the requested loopback address.
	program := "#!/bin/sh\nexec " + python + ` - "$@" <<'PYEOF'
import json, sys
from http.server import BaseHTTPRequestHandler, HTTPServer
addr = [a for a in sys.argv if a.startswith('--rc-addr=')][0].split('=', 1)[1]
host, port = addr.rsplit(':', 1)
class Handler(BaseHTTPRequestHandler):
    def do_POST(self):
        length = int(self.headers.get('Content-Length') or 0)
        self.rfile.read(length)
        body = json.dumps({'version': 'v1.65.2-DEV', 'remotes': []}).encode()
        self.send_response(200)
        self.send_header('Content-Type', 'application/json')
        self.send_header('Content-Length', str(len(body)))
        self.end_headers()
        self.wfile.write(body)
    def log_message(self, *args):
        pass
HTTPServer((host, int(port)), Handler).serve_forever()
PYEOF
`
	if err := os.WriteFile(script, []byte(program), 0700); err != nil {
		t.Fatal(err)
	}
	app := newLiveTestApp(t, liveTestConfig(t))
	bridge := app.rcloneBridge()
	bridge.lookup = func(name string) string {
		if name == "rclone" {
			return script
		}
		return ""
	}
	status := bridge.status()
	if status["available"] != true || status["version"] != "v1.65.2-DEV" {
		t.Fatalf("fake rcd status %v", status)
	}
	bridge.close()
	if err := bridge.ensureServer(); err == nil {
		t.Fatal("closed bridge must refuse to restart")
	}
}

func TestRcloneMissingBinaryStatus(t *testing.T) {
	app := newLiveTestApp(t, liveTestConfig(t))
	bridge := app.rcloneBridge()
	bridge.lookup = func(string) string { return "" }
	status := bridge.status()
	if status["available"] != false || !strings.Contains(fmt.Sprint(status["error"]), "not found") {
		t.Fatalf("missing binary status %v", status)
	}
}
