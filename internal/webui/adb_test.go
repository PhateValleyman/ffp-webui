package webui

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeAdb installs a Python fake adb in a temp dir. It logs every argv
// as JSON lines, serves a fixed device list, answers pm/shell queries
// and implements pull/push against a device filesystem rooted in the
// temp dir, so handlers run end to end without a real device.
type fakeAdb struct {
	dir       string
	deviceFs  string
	logPath   string
	binary    string
	serial    string
	offlineID string
}

func installFakeAdb(t *testing.T) *fakeAdb {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is required for the fake adb")
	}
	dir := t.TempDir()
	fake := &fakeAdb{
		dir: dir, deviceFs: filepath.Join(dir, "device"),
		logPath: filepath.Join(dir, "argv.log"), serial: "ZX1A2B3C", offlineID: "OFFLINE1",
	}
	for _, sub := range []string{"sdcard/Download", "sdcard/backup", "data/app/com.example.app-1", "data/app/org.test.split"} {
		if err := os.MkdirAll(filepath.Join(fake.deviceFs, sub), 0755); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		"sdcard/note.txt":                     "hello android\n",
		"sdcard/run.sh":                       "echo script\n",
		"sdcard/photo.png":                    "PNGDATA0123456789",
		"sdcard/song.ogg":                     "OGGDATA",
		"sdcard/Download/readme.md":           "# readme\n",
		"data/app/com.example.app-1/base.apk": "APK-BASE",
		"data/app/org.test.split/base.apk":    "APK-SPLIT-BASE",
		"data/app/org.test.split/split.apk":   "APK-SPLIT-PART",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(fake.deviceFs, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	script := fmt.Sprintf(`#!%s
import json, os, shlex, shutil, struct, sys, zlib
LOG = %q
ROOT = %q
argv = sys.argv[1:]
with open(LOG, 'a') as handle:
    handle.write(json.dumps(argv) + '\n')

def png(width, height):
    def chunk(kind, data):
        body = kind + data
        return struct.pack('>I', len(data)) + body + struct.pack('>I', zlib.crc32(body) & 0xffffffff)
    header = struct.pack('>IIBBBBB', width, height, 8, 2, 0, 0, 0)
    raw = (b'\x00' + b'\x00\x00\x00' * width) * height
    return b'\x89PNG\r\n\x1a\n' + chunk(b'IHDR', header) + chunk(b'IDAT', zlib.compress(raw)) + chunk(b'IEND', b'')

def device_path(remote):
    return os.path.join(ROOT, remote.lstrip('/'))

if argv == ['devices', '-l']:
    print('List of devices attached')
    print('ZX1A2B3C device product:test model:Test_Device device:test')
    print('192.168.1.12:5555 device product:test model:Pixel device:panther')
    print('OFFLINE1 offline transport_id:3')
elif argv and argv[0] == 'pair':
    code = sys.stdin.readline().strip()
    with open(LOG, 'a') as handle:
        handle.write(json.dumps({'pair_stdin': code}) + '\n')
    print('Successfully paired to ' + argv[1])
elif argv and argv[0] == 'connect':
    if 'bad' in argv[1]:
        print('failed to connect to ' + argv[1])
    else:
        print('connected to ' + argv[1])
elif argv and argv[0] == 'disconnect':
    print('disconnected ' + argv[1])
elif argv == ['kill-server']:
    pass
elif argv == ['start-server']:
    print('* daemon started successfully')
elif len(argv) >= 3 and argv[0] == '-s':
    serial, rest = argv[1], argv[2:]
    if rest[:2] == ['exec-out', 'screencap']:
        mode_file = os.path.join(ROOT, 'screen.mode')
        mode = open(mode_file).read().strip() if os.path.exists(mode_file) else 'ok'
        if mode == 'invalid':
            sys.stdout.buffer.write(b'not a png at all, really not a png')
        elif mode == 'huge':
            sys.stdout.buffer.write(png(20000, 10))
        else:
            sys.stdout.buffer.write(png(320, 240))
    elif rest and rest[0] == 'shell' and len(rest) >= 3 and rest[1] == '-t':
        print('adb-shell:' + rest[2], flush=True)
        line = sys.stdin.readline()
        print('got:' + line.strip(), flush=True)
    elif rest and rest[0] == 'shell':
        command = rest[1]
        if command == 'pm list packages -f':
            print('package:/data/app/com.example.app-1/base.apk=com.example.app')
            print('package:/system/app/Settings.apk=com.android.settings')
            print('package:/data/app/org.test.split/base.apk=org.test.split')
        elif command == 'pm list packages -s':
            print('package:com.android.settings')
        elif command == 'pm list packages -3':
            print('package:com.example.app')
            print('package:org.test.split')
        elif command == 'pm list packages -d':
            print('package:org.test.split')
        elif command == 'pm list packages -e':
            print('package:com.example.app')
            print('package:com.android.settings')
        elif command == 'pm help':
            print('pm clear [--user USER_ID] [--cache-only] PACKAGE')
        elif command == 'pm path com.example.app':
            print('package:/data/app/com.example.app-1/base.apk')
        elif command == 'pm path org.test.split':
            print('package:/data/app/org.test.split/base.apk')
            print('package:/data/app/org.test.split/split.apk')
        elif command.startswith('ls -1Ap '):
            target = device_path(shlex.split(command)[-1])
            for name in sorted(os.listdir(target)):
                suffix = '/' if os.path.isdir(os.path.join(target, name)) else ''
                print(name + suffix)
        elif command.startswith('test -f '):
            parts = shlex.split(command)
            target = device_path(parts[2])
            if os.path.isfile(target):
                print(os.path.getsize(target))
            else:
                sys.exit(1)
        elif command.startswith('pm clear') and 'org.test.split' in command:
            print('Failure [DELETE_FAILED_INTERNAL_ERROR]')
        elif command.startswith('sh '):
            print('script ran')
        elif command.startswith('am start'):
            print('Starting: Intent')
        else:
            print('Success')
    elif rest and rest[0] == 'pull':
        source, local = device_path(rest[1]), rest[2]
        if os.path.isdir(source):
            shutil.copytree(source, local)
        else:
            shutil.copyfile(source, local)
        print(rest[1] + ': 1 file pulled')
    elif rest and rest[0] == 'push':
        local, target = rest[1], device_path(rest[2])
        os.makedirs(os.path.dirname(target), exist_ok=True)
        if os.path.isdir(local):
            if os.path.exists(target):
                shutil.rmtree(target)
            shutil.copytree(local, target)
        else:
            shutil.copyfile(local, target)
        print(local + ': 1 file pushed')
    elif rest and rest[0] in ('install', 'uninstall', 'reboot'):
        print('Success')
    else:
        print('Success')
else:
    print('Success')
`, python, fake.logPath, fake.deviceFs)
	fake.binary = filepath.Join(dir, "adb")
	if err := os.WriteFile(fake.binary, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	old := adbCommandPath
	adbCommandPath = func() string { return fake.binary }
	t.Cleanup(func() { adbCommandPath = old })
	return fake
}

func (f *fakeAdb) argvLog(t *testing.T) [][]string {
	t.Helper()
	data, err := os.ReadFile(f.logPath)
	if err != nil {
		return nil
	}
	var out [][]string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" || strings.Contains(line, "pair_stdin") {
			continue
		}
		var argv []string
		if err := json.Unmarshal([]byte(line), &argv); err != nil {
			t.Fatalf("bad argv log line %q: %v", line, err)
		}
		out = append(out, argv)
	}
	return out
}

func (f *fakeAdb) sawArgv(t *testing.T, want []string) bool {
	t.Helper()
	for _, argv := range f.argvLog(t) {
		if strings.Join(argv, "\x00") == strings.Join(want, "\x00") {
			return true
		}
	}
	return false
}

func liveTestApp(t *testing.T) (*App, string) {
	t.Helper()
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	cfg := Config{
		ListenAddr: "127.0.0.1:8888", DemoMode: false,
		AllowedRoots: []string{root}, PackageRoots: []string{root},
		StateDir:       filepath.Join(t.TempDir(), "state"),
		MaxUploadBytes: 1 << 20, MaxPackageBytes: 2 << 20,
		OperationTimeoutSecond: 30,
	}
	app, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return app, root
}

func demoTestApp(t *testing.T) *App {
	t.Helper()
	app, err := New(testConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	return app
}

func doRequest(t *testing.T, app *App, method, target string, body []byte, contentType string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	} else {
		reader = bytes.NewReader(nil)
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

func postJSON(t *testing.T, app *App, target string, payload any) *httptest.ResponseRecorder {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return doRequest(t, app, "POST", target, data, "application/json")
}

func decodeBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response is not JSON (%d): %s", rec.Code, rec.Body.String())
	}
	return body
}

func waitJob(t *testing.T, app *App, id string) Job {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		job, ok := app.jobs.get(id)
		if ok && job.State != "running" {
			return job
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("job %s did not finish", id)
	return Job{}
}

func TestAdbValidation(t *testing.T) {
	if _, err := validateAdbEndpoint("192.168.1.50:5555"); err != nil {
		t.Fatal(err)
	}
	if _, err := validateAdbEndpoint("[::1]:5555"); err != nil {
		t.Fatal(err)
	}
	for _, value := range []any{"192.168.1.1:0", "192.168.1.1:65536", "host", "host:5;id", " host:5555", 42, nil} {
		if _, err := validateAdbEndpoint(value); err == nil {
			t.Errorf("endpoint %v accepted", value)
		}
	}
	for _, value := range []any{"", "serial with spaces", "abc;id", strings.Repeat("x", 129), nil} {
		if _, err := validateAdbSerial(value); err == nil {
			t.Errorf("serial %v accepted", value)
		}
	}
	if _, err := validateAdbPackage("com.example.app"); err != nil {
		t.Fatal(err)
	}
	for _, value := range []any{"nodots", "com..app", "com.example-app", "", nil} {
		if _, err := validateAdbPackage(value); err == nil {
			t.Errorf("package %v accepted", value)
		}
	}
	if _, err := validateAdbRemotePath("/sdcard/Download"); err != nil {
		t.Fatal(err)
	}
	for _, value := range []any{"relative", "/sdcard/../system", "/sdcard/./x", "/sdcard//x", "/sdcard/\x00", "/sdcard/", nil} {
		if _, err := validateAdbRemotePath(value); err == nil {
			t.Errorf("remote path %v accepted", value)
		}
	}
	req := map[string]any{"ok": json.Number("16383"), "float": json.Number("1.5"), "text": "3", "neg": json.Number("-1")}
	if _, err := validateAdbScreenCoordinate(req, "ok"); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"float", "text", "neg", "missing"} {
		if _, err := validateAdbScreenCoordinate(req, key); err == nil {
			t.Errorf("coordinate %s accepted", key)
		}
	}
}

func TestAdbStatusAndDemo(t *testing.T) {
	fake := installFakeAdb(t)
	app, _ := liveTestApp(t)
	rec := doRequest(t, app, "GET", "/api/adb", nil, "")
	body := decodeBody(t, rec)
	if rec.Code != 200 || body["available"] != true || body["binary"] != fake.binary {
		t.Fatalf("status %d %v", rec.Code, body)
	}
	devices := body["devices"].([]any)
	if len(devices) != 3 {
		t.Fatalf("devices %v", devices)
	}
	demo := demoTestApp(t)
	rec = doRequest(t, demo, "GET", "/api/adb", nil, "")
	body = decodeBody(t, rec)
	if body["available"] != false || body["demo"] != true || body["error"] != "ADB is disabled in demo mode" {
		t.Fatalf("demo status %v", body)
	}
	rec = doRequest(t, demo, "GET", "/api/adb/apps?serial="+fake.serial, nil, "")
	body = decodeBody(t, rec)
	if body["available"] != false || body["cache_only_supported"] != false {
		t.Fatalf("demo apps %v", body)
	}
	// GET files has no demo branch in Python; the missing binary fails it.
	rec = doRequest(t, demo, "GET", "/api/adb/files?serial="+fake.serial+"&path=/sdcard", nil, "")
	if rec.Code != 502 || !strings.Contains(rec.Body.String(), "adb client binary is unavailable") {
		t.Fatalf("demo files %d %s", rec.Code, rec.Body.String())
	}
	// archive-selection carries its own demo message (no requireLive).
	rec = postJSON(t, demo, "/api/adb/archive-selection", map[string]any{"serial": fake.serial, "paths": []string{"/sdcard/note.txt"}})
	if rec.Code != 423 || !strings.Contains(rec.Body.String(), "Demo mode does not access Android devices") {
		t.Fatalf("demo archive-selection %d %s", rec.Code, rec.Body.String())
	}
	// Other POSTs go through requireLive.
	rec = postJSON(t, demo, "/api/adb/connect", map[string]any{"endpoint": "192.168.1.12:5555"})
	if rec.Code != 423 || !strings.Contains(rec.Body.String(), "Demo mode is read-only") {
		t.Fatalf("demo connect %d %s", rec.Code, rec.Body.String())
	}
}

func TestAdbScreenCaptureAndInput(t *testing.T) {
	fake := installFakeAdb(t)
	app, _ := liveTestApp(t)
	rec := doRequest(t, app, "GET", "/api/adb/screen?serial="+fake.serial, nil, "")
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/png" ||
		!bytes.HasPrefix(rec.Body.Bytes(), []byte("\x89PNG")) {
		t.Fatalf("capture %d %s", rec.Code, rec.Body.String()[:80])
	}
	if !fake.sawArgv(t, []string{"-s", fake.serial, "exec-out", "screencap", "-p"}) {
		t.Fatalf("screencap argv not seen: %v", fake.argvLog(t))
	}
	if err := os.WriteFile(filepath.Join(fake.deviceFs, "screen.mode"), []byte("invalid"), 0644); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, "GET", "/api/adb/screen?serial="+fake.serial, nil, "")
	if rec.Code != 502 || !strings.Contains(rec.Body.String(), "invalid PNG") {
		t.Fatalf("invalid png %d %s", rec.Code, rec.Body.String())
	}
	if err := os.WriteFile(filepath.Join(fake.deviceFs, "screen.mode"), []byte("huge"), 0644); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, "GET", "/api/adb/screen?serial="+fake.serial, nil, "")
	if rec.Code != 502 || !strings.Contains(rec.Body.String(), "dimensions exceed") {
		t.Fatalf("huge png %d %s", rec.Code, rec.Body.String())
	}
	// Parallel capture is rejected with 429.
	lock := app.adbScreenLock()
	lock.Lock()
	rec = doRequest(t, app, "GET", "/api/adb/screen?serial="+fake.serial, nil, "")
	lock.Unlock()
	if rec.Code != 429 {
		t.Fatalf("parallel capture %d", rec.Code)
	}
	// Unknown / offline devices are a 400 like Python ValueError.
	rec = doRequest(t, app, "GET", "/api/adb/screen?serial="+fake.offlineID, nil, "")
	if rec.Code != 400 {
		t.Fatalf("offline capture %d %s", rec.Code, rec.Body.String())
	}

	inputs := []struct {
		payload map[string]any
		command string
	}{
		{map[string]any{"serial": fake.serial, "action": "tap", "x": 321, "y": 654}, "input tap 321 654"},
		{map[string]any{"serial": fake.serial, "action": "swipe", "x1": 1, "y1": 2, "x2": 300, "y2": 400, "duration_ms": 700}, "input swipe 1 2 300 400 700"},
		{map[string]any{"serial": fake.serial, "action": "key", "key": "lock"}, "input keyevent KEYCODE_POWER"},
		{map[string]any{"serial": fake.serial, "action": "text", "text": "hello world; echo nope"}, "input text 'hello%sworld;%secho%snope'"},
	}
	for _, tc := range inputs {
		rec = postJSON(t, app, "/api/adb/screen/input", tc.payload)
		if rec.Code != 200 {
			t.Fatalf("input %v -> %d %s", tc.payload, rec.Code, rec.Body.String())
		}
		if !fake.sawArgv(t, []string{"-s", fake.serial, "shell", tc.command}) {
			t.Fatalf("command %q not seen in %v", tc.command, fake.argvLog(t))
		}
	}
	for _, payload := range []map[string]any{
		{"serial": fake.serial, "action": "tap", "x": "1; reboot", "y": 2},
		{"serial": fake.serial, "action": "tap", "x": 1.5, "y": 2},
		{"serial": fake.serial, "action": "swipe", "x1": 0, "y1": 0, "x2": 1, "y2": 1, "duration_ms": 2000},
		{"serial": fake.serial, "action": "key", "key": "KEYCODE_POWER"},
		{"serial": fake.serial, "action": "text", "text": "reserved %s sequence"},
		{"serial": fake.serial, "action": "text", "text": "line\nfeed"},
		{"serial": fake.serial, "action": "bogus"},
	} {
		rec = postJSON(t, app, "/api/adb/screen/input", payload)
		if rec.Code != 400 {
			t.Fatalf("invalid input %v -> %d %s", payload, rec.Code, rec.Body.String())
		}
	}
}

func TestAdbAppsInventoryAndActions(t *testing.T) {
	fake := installFakeAdb(t)
	app, _ := liveTestApp(t)
	rec := doRequest(t, app, "GET", "/api/adb/apps?serial="+fake.serial, nil, "")
	body := decodeBody(t, rec)
	if rec.Code != 200 || body["cache_only_supported"] != true {
		t.Fatalf("apps %d %v", rec.Code, body)
	}
	apps := body["apps"].([]any)
	if len(apps) != 3 {
		t.Fatalf("apps %v", apps)
	}
	byPackage := map[string]map[string]any{}
	for _, item := range apps {
		entry := item.(map[string]any)
		byPackage[entry["package"].(string)] = entry
	}
	if byPackage["com.android.settings"]["type"] != "system" ||
		byPackage["com.example.app"]["type"] != "user" ||
		byPackage["org.test.split"]["state"] != "disabled" ||
		byPackage["com.example.app"]["apk_path"] != "/data/app/com.example.app-1/base.apk" {
		t.Fatalf("inventory %v", byPackage)
	}

	// Missing confirmation is rejected before any device operation.
	rec = postJSON(t, app, "/api/adb/apps/action", map[string]any{
		"serial": fake.serial, "package": "com.example.app", "action": "stop", "confirm": ""})
	if rec.Code != 400 {
		t.Fatalf("unconfirmed action %d %s", rec.Code, rec.Body.String())
	}
	// Unknown package is 404.
	rec = postJSON(t, app, "/api/adb/apps/action", map[string]any{
		"serial": fake.serial, "package": "com.missing.app", "action": "stop", "confirm": "STOP APP com.missing.app"})
	if rec.Code != 404 {
		t.Fatalf("missing package %d %s", rec.Code, rec.Body.String())
	}
	// System uninstall is scoped to user 0; user uninstall uses adb uninstall.
	rec = postJSON(t, app, "/api/adb/apps/action", map[string]any{
		"serial": fake.serial, "package": "com.android.settings", "action": "uninstall",
		"confirm": "UNINSTALL APP com.android.settings"})
	if rec.Code != 202 {
		t.Fatalf("system uninstall %d %s", rec.Code, rec.Body.String())
	}
	job := waitJob(t, app, decodeBody(t, rec)["id"].(string))
	if job.State != "completed" || !strings.Contains(job.Output, "removed only for Android user 0") {
		t.Fatalf("system uninstall job %+v", job)
	}
	if !fake.sawArgv(t, []string{"-s", fake.serial, "shell", "pm uninstall --user 0 com.android.settings"}) {
		t.Fatalf("system uninstall argv missing: %v", fake.argvLog(t))
	}
	rec = postJSON(t, app, "/api/adb/apps/action", map[string]any{
		"serial": fake.serial, "package": "com.example.app", "action": "clear-cache",
		"confirm": "CLEAR APP CACHE com.example.app"})
	if rec.Code != 202 {
		t.Fatalf("clear-cache %d %s", rec.Code, rec.Body.String())
	}
	waitJob(t, app, decodeBody(t, rec)["id"].(string))
	if !fake.sawArgv(t, []string{"-s", fake.serial, "shell", "pm clear --cache-only com.example.app"}) {
		t.Fatalf("clear-cache argv missing: %v", fake.argvLog(t))
	}
	// A Failure report from pm fails the job.
	rec = postJSON(t, app, "/api/adb/apps/action", map[string]any{
		"serial": fake.serial, "package": "org.test.split", "action": "clear-data",
		"confirm": "CLEAR APP DATA org.test.split"})
	job = waitJob(t, app, decodeBody(t, rec)["id"].(string))
	if job.State != "failed" || !strings.Contains(job.Error, "Failure") {
		t.Fatalf("clear-data job %+v", job)
	}
}

func TestAdbInstallAndApkDownload(t *testing.T) {
	fake := installFakeAdb(t)
	app, _ := liveTestApp(t)
	query := url.Values{
		"serial": {fake.serial}, "filename": {"app.apk"},
		"confirm": {"INSTALL APK app.apk ON " + fake.serial},
	}
	rec := doRequest(t, app, "POST", "/api/adb/apps/install?"+query.Encode(), []byte("APKBYTES"), "application/octet-stream")
	if rec.Code != 202 {
		t.Fatalf("install %d %s", rec.Code, rec.Body.String())
	}
	job := waitJob(t, app, decodeBody(t, rec)["id"].(string))
	if job.State != "completed" {
		t.Fatalf("install job %+v", job)
	}
	foundInstall := false
	for _, argv := range fake.argvLog(t) {
		if len(argv) == 5 && argv[2] == "install" && argv[3] == "-r" {
			foundInstall = true
		}
	}
	if !foundInstall {
		t.Fatalf("install argv missing: %v", fake.argvLog(t))
	}
	query.Set("filename", "app.zip")
	rec = doRequest(t, app, "POST", "/api/adb/apps/install?"+query.Encode(), []byte("ZIP"), "application/octet-stream")
	if rec.Code != 400 {
		t.Fatalf("zip install %d", rec.Code)
	}

	rec = doRequest(t, app, "GET", "/api/adb/apps/apk?serial="+fake.serial+"&package=com.example.app", nil, "")
	if rec.Code != 200 || rec.Body.String() != "APK-BASE" ||
		!strings.Contains(rec.Header().Get("Content-Disposition"), "com.example.app.apk") {
		t.Fatalf("apk download %d %q", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, "GET", "/api/adb/apps/apk?serial="+fake.serial+"&package=org.test.split", nil, "")
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/zip" {
		t.Fatalf("split apk %d", rec.Code)
	}
	archive, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil || len(archive.File) != 2 || archive.File[0].Name != "000-base.apk" || archive.File[1].Name != "001-split.apk" {
		t.Fatalf("split zip %v %v", archive, err)
	}
}

func TestAdbConnectDisconnectServerRebootOpenWebUI(t *testing.T) {
	fake := installFakeAdb(t)
	app, _ := liveTestApp(t)
	rec := postJSON(t, app, "/api/adb/connect", map[string]any{
		"endpoint": "192.168.1.12:5555", "pair_endpoint": "192.168.1.12:37123", "pairing_code": "123456"})
	if rec.Code != 200 {
		t.Fatalf("connect %d %s", rec.Code, rec.Body.String())
	}
	if !fake.sawArgv(t, []string{"pair", "192.168.1.12:37123"}) ||
		!fake.sawArgv(t, []string{"connect", "192.168.1.12:5555"}) {
		t.Fatalf("pair/connect argv missing: %v", fake.argvLog(t))
	}
	logData, _ := os.ReadFile(fake.logPath)
	if !strings.Contains(string(logData), `"pair_stdin": "123456"`) {
		t.Fatalf("pairing code did not travel via stdin: %s", logData)
	}
	for _, argv := range fake.argvLog(t) {
		if strings.Contains(strings.Join(argv, " "), "123456") {
			t.Fatalf("pairing code leaked into argv: %v", argv)
		}
	}
	rec = postJSON(t, app, "/api/adb/connect", map[string]any{"endpoint": "bad-host:5555"})
	if rec.Code != 502 {
		t.Fatalf("failed connect %d %s", rec.Code, rec.Body.String())
	}
	rec = postJSON(t, app, "/api/adb/connect", map[string]any{"endpoint": "host;id"})
	if rec.Code != 400 {
		t.Fatalf("invalid endpoint %d", rec.Code)
	}

	rec = postJSON(t, app, "/api/adb/disconnect", map[string]any{"serial": "192.168.1.12:5555"})
	if rec.Code != 200 || !fake.sawArgv(t, []string{"disconnect", "192.168.1.12:5555"}) {
		t.Fatalf("disconnect %d %s", rec.Code, rec.Body.String())
	}
	rec = postJSON(t, app, "/api/adb/disconnect", map[string]any{"serial": "UNKNOWN1"})
	if rec.Code != 404 {
		t.Fatalf("disconnect unknown %d", rec.Code)
	}

	rec = postJSON(t, app, "/api/adb/server", map[string]any{"action": "restart", "confirm": "RESTART ADB SERVER"})
	if rec.Code != 200 || !fake.sawArgv(t, []string{"kill-server"}) || !fake.sawArgv(t, []string{"start-server"}) {
		t.Fatalf("server restart %d %s", rec.Code, rec.Body.String())
	}
	rec = postJSON(t, app, "/api/adb/server", map[string]any{"action": "restart", "confirm": ""})
	if rec.Code != 400 {
		t.Fatalf("server restart unconfirmed %d", rec.Code)
	}

	for _, mode := range []string{"system", "recovery", "bootloader", "fastboot"} {
		rec = postJSON(t, app, "/api/adb/reboot", map[string]any{
			"serial": fake.serial, "mode": mode,
			"confirm": "REBOOT " + strings.ToUpper(mode) + " " + fake.serial})
		if rec.Code != 202 {
			t.Fatalf("reboot %s %d %s", mode, rec.Code, rec.Body.String())
		}
		job := waitJob(t, app, decodeBody(t, rec)["id"].(string))
		if job.State != "completed" || !strings.Contains(job.Output, "ADB reboot requested: "+mode) {
			t.Fatalf("reboot job %+v", job)
		}
		want := []string{"-s", fake.serial, "reboot"}
		if mode != "system" {
			want = append(want, mode)
		}
		if !fake.sawArgv(t, want) {
			t.Fatalf("reboot argv %v missing", want)
		}
	}
	rec = postJSON(t, app, "/api/adb/reboot", map[string]any{
		"serial": fake.serial, "mode": "shell", "confirm": "REBOOT SHELL " + fake.serial})
	if rec.Code != 400 {
		t.Fatalf("reboot invalid mode %d", rec.Code)
	}

	rec = postJSON(t, app, "/api/adb/open-webui", map[string]any{"serial": fake.serial})
	if rec.Code != 202 {
		t.Fatalf("open-webui %d %s", rec.Code, rec.Body.String())
	}
	waitJob(t, app, decodeBody(t, rec)["id"].(string))
	if !fake.sawArgv(t, []string{"-s", fake.serial, "shell",
		"am start -a android.intent.action.VIEW -d http://192.168.1.20:8888"}) {
		t.Fatalf("open-webui argv missing: %v", fake.argvLog(t))
	}
}

func TestAdbFilesReadSaveDownloadPreviewScript(t *testing.T) {
	fake := installFakeAdb(t)
	app, _ := liveTestApp(t)
	rec := doRequest(t, app, "GET", "/api/adb/files?serial="+fake.serial+"&path=/sdcard", nil, "")
	body := decodeBody(t, rec)
	if rec.Code != 200 {
		t.Fatalf("files %d %s", rec.Code, rec.Body.String())
	}
	entries := body["entries"].([]any)
	if len(entries) == 0 || entries[0].(map[string]any)["name"] != "backup" ||
		entries[0].(map[string]any)["directory"] != true {
		t.Fatalf("entries %v", entries)
	}
	foundText := false
	for _, item := range entries {
		entry := item.(map[string]any)
		if entry["name"] == "note.txt" && entry["text"] == true {
			foundText = true
		}
	}
	if !foundText {
		t.Fatalf("note.txt text flag missing: %v", entries)
	}

	rec = doRequest(t, app, "GET", "/api/adb/file?serial="+fake.serial+"&path=/sdcard/note.txt", nil, "")
	body = decodeBody(t, rec)
	if body["content"] != "hello android\n" {
		t.Fatalf("file read %v", body)
	}
	rec = doRequest(t, app, "GET", "/api/adb/file?serial="+fake.serial+"&path=/sdcard/photo.png", nil, "")
	if rec.Code != 415 {
		t.Fatalf("binary read %d", rec.Code)
	}
	rec = postJSON(t, app, "/api/adb/save", map[string]any{
		"serial": fake.serial, "path": "/sdcard/note.txt",
		"content": "edited\n", "confirm": "SAVE /sdcard/note.txt"})
	if rec.Code != 200 {
		t.Fatalf("save %d %s", rec.Code, rec.Body.String())
	}
	data, _ := os.ReadFile(filepath.Join(fake.deviceFs, "sdcard/note.txt"))
	if string(data) != "edited\n" {
		t.Fatalf("saved content %q", data)
	}
	rec = postJSON(t, app, "/api/adb/save", map[string]any{
		"serial": fake.serial, "path": "/sdcard/note.txt", "content": "x", "confirm": ""})
	if rec.Code != 400 {
		t.Fatalf("save unconfirmed %d", rec.Code)
	}

	rec = doRequest(t, app, "GET", "/api/adb/download?serial="+fake.serial+"&path=/sdcard/note.txt", nil, "")
	if rec.Code != 200 || rec.Body.String() != "edited\n" {
		t.Fatalf("download %d %q", rec.Code, rec.Body.String())
	}

	req := httptest.NewRequest("GET", "http://127.0.0.1:8888/api/adb/preview?serial="+fake.serial+"&path=/sdcard/photo.png", nil)
	req.Host = "127.0.0.1:8888"
	req.Header.Set("Range", "bytes=3-6")
	previewRec := httptest.NewRecorder()
	app.Handler().ServeHTTP(previewRec, req)
	if previewRec.Code != 206 || previewRec.Body.String() != "DATA" ||
		previewRec.Header().Get("Content-Range") != "bytes 3-6/17" {
		t.Fatalf("preview range %d %q %v", previewRec.Code, previewRec.Body.String(), previewRec.Header())
	}
	rec = doRequest(t, app, "GET", "/api/adb/preview?serial="+fake.serial+"&path=/sdcard/song.ogg", nil, "")
	if rec.Code != 415 {
		t.Fatalf("ogg preview %d %s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, "GET", "/api/adb/preview?serial="+fake.serial+"&path=/sdcard/note.txt", nil, "")
	if rec.Code != 415 {
		t.Fatalf("text preview %d", rec.Code)
	}

	rec = postJSON(t, app, "/api/adb/run-script", map[string]any{
		"serial": fake.serial, "path": "/sdcard/run.sh",
		"confirm": "RUN ANDROID SCRIPT " + fake.serial + ":/sdcard/run.sh"})
	if rec.Code != 202 {
		t.Fatalf("run-script %d %s", rec.Code, rec.Body.String())
	}
	job := waitJob(t, app, decodeBody(t, rec)["id"].(string))
	if job.State != "completed" || !strings.Contains(job.Output, "script ran") {
		t.Fatalf("script job %+v", job)
	}
	rec = postJSON(t, app, "/api/adb/run-script", map[string]any{
		"serial": fake.serial, "path": "/sdcard/note.txt",
		"confirm": "RUN ANDROID SCRIPT " + fake.serial + ":/sdcard/note.txt"})
	if rec.Code != 415 {
		t.Fatalf("run non-script %d", rec.Code)
	}
}

func TestAdbUploadArchiveSelectionArchiveUploadCopy(t *testing.T) {
	fake := installFakeAdb(t)
	app, _ := liveTestApp(t)

	query := url.Values{
		"serial": {fake.serial}, "path": {"/sdcard/Download"},
		"filename": {"upload.txt"}, "confirm": {"UPLOAD /sdcard/Download/upload.txt"},
	}
	rec := doRequest(t, app, "POST", "/api/adb/upload?"+query.Encode(), []byte("uploaded"), "application/octet-stream")
	if rec.Code != 200 {
		t.Fatalf("upload %d %s", rec.Code, rec.Body.String())
	}
	data, _ := os.ReadFile(filepath.Join(fake.deviceFs, "sdcard/Download/upload.txt"))
	if string(data) != "uploaded" {
		t.Fatalf("uploaded content %q", data)
	}

	rec = postJSON(t, app, "/api/adb/archive-selection", map[string]any{
		"serial": fake.serial, "paths": []string{"/sdcard/note.txt", "/sdcard/Download"}})
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/zip" {
		t.Fatalf("archive-selection %d %s", rec.Code, rec.Body.String())
	}
	archive, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, file := range archive.File {
		names[file.Name] = true
	}
	if !names["note.txt"] || !names["Download/readme.md"] {
		t.Fatalf("selection zip names %v", names)
	}
	rec = postJSON(t, app, "/api/adb/archive-selection", map[string]any{
		"serial": fake.serial, "paths": []string{"/sdcard/note.txt", "/sdcard/Download/readme.md"}})
	if rec.Code != 400 {
		t.Fatalf("mixed-dir selection %d", rec.Code)
	}

	// Archive upload: build a zip with a file and a directory.
	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	entry, _ := writer.Create("hello.txt")
	entry.Write([]byte("from archive"))
	entry, _ = writer.Create("sub/inner.txt")
	entry.Write([]byte("inner"))
	writer.Close()
	query = url.Values{
		"serial": {fake.serial}, "path": {"/sdcard/backup"},
		"name": {"bundle.zip"}, "confirm": {"UPLOAD ARCHIVE bundle.zip TO /sdcard/backup"},
	}
	rec = doRequest(t, app, "POST", "/api/adb/archive-upload?"+query.Encode(), buf.Bytes(), "application/octet-stream")
	if rec.Code != 202 {
		t.Fatalf("archive-upload %d %s", rec.Code, rec.Body.String())
	}
	job := waitJob(t, app, decodeBody(t, rec)["id"].(string))
	if job.State != "completed" || !strings.Contains(job.Output, "Uploaded 2 archive entries") {
		t.Fatalf("archive-upload job %+v", job)
	}
	data, _ = os.ReadFile(filepath.Join(fake.deviceFs, "sdcard/backup/hello.txt"))
	if string(data) != "from archive" {
		t.Fatalf("archive hello %q", data)
	}
	data, _ = os.ReadFile(filepath.Join(fake.deviceFs, "sdcard/backup/sub/inner.txt"))
	if string(data) != "inner" {
		t.Fatalf("archive inner %q", data)
	}

	// Traversal inside an archive is rejected and nothing is pushed.
	buf.Reset()
	writer = zip.NewWriter(&buf)
	entry, _ = writer.Create("../escape.txt")
	entry.Write([]byte("escape"))
	writer.Close()
	rec = doRequest(t, app, "POST", "/api/adb/archive-upload?"+query.Encode(), buf.Bytes(), "application/octet-stream")
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "traversal") {
		t.Fatalf("traversal archive %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(fake.deviceFs, "sdcard/escape.txt")); !os.IsNotExist(err) {
		t.Fatal("traversal file was pushed")
	}

	// XZ archives are a documented Go stdlib limitation.
	query.Set("name", "bundle.txz")
	query.Set("confirm", "UPLOAD ARCHIVE bundle.txz TO /sdcard/backup")
	xzMagic := append([]byte{0xfd, '7', 'z', 'X', 'Z', 0x00}, []byte("rest")...)
	rec = doRequest(t, app, "POST", "/api/adb/archive-upload?"+query.Encode(), xzMagic, "application/octet-stream")
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "XZ-compressed") {
		t.Fatalf("xz archive %d %s", rec.Code, rec.Body.String())
	}

	rec = postJSON(t, app, "/api/adb/copy", map[string]any{
		"serial": fake.serial, "source": "/sdcard/note.txt",
		"destination": "/sdcard/backup/note-copy.txt",
		"confirm":     "COPY /sdcard/note.txt -> /sdcard/backup/note-copy.txt"})
	if rec.Code != 202 {
		t.Fatalf("copy %d %s", rec.Code, rec.Body.String())
	}
	job = waitJob(t, app, decodeBody(t, rec)["id"].(string))
	if job.State != "completed" || !strings.Contains(job.Output, "Copied") {
		t.Fatalf("copy job %+v", job)
	}
	if _, err := os.Stat(filepath.Join(fake.deviceFs, "sdcard/backup/note-copy.txt")); err != nil {
		t.Fatal(err)
	}
	rec = postJSON(t, app, "/api/adb/copy", map[string]any{
		"serial": fake.serial, "source": "/sdcard/note.txt",
		"destination": "/sdcard/note.txt", "confirm": "COPY /sdcard/note.txt -> /sdcard/note.txt"})
	if rec.Code != 400 {
		t.Fatalf("identical copy %d", rec.Code)
	}
	rec = postJSON(t, app, "/api/adb/copy", map[string]any{
		"serial": fake.serial, "source": "/sdcard/note.txt",
		"destination": "/sdcard/backup/x.txt", "confirm": ""})
	if rec.Code != 400 {
		t.Fatalf("unconfirmed copy %d", rec.Code)
	}
}

func TestAdbPullLimitAndMissingBinary(t *testing.T) {
	fake := installFakeAdb(t)
	app, _ := liveTestApp(t)
	app.cfg.MaxUploadBytes = 4
	rec := doRequest(t, app, "GET", "/api/adb/download?serial="+fake.serial+"&path=/sdcard/note.txt", nil, "")
	if rec.Code != 413 {
		t.Fatalf("oversized download %d %s", rec.Code, rec.Body.String())
	}

	old := adbCommandPath
	adbCommandPath = func() string { return "" }
	defer func() { adbCommandPath = old }()
	app2, _ := liveTestApp(t)
	rec = doRequest(t, app2, "GET", "/api/adb", nil, "")
	body := decodeBody(t, rec)
	if body["available"] != false || !strings.Contains(body["error"].(string), "not found") {
		t.Fatalf("missing binary status %v", body)
	}
	rec = postJSON(t, app2, "/api/adb/connect", map[string]any{"endpoint": "192.168.1.12:5555"})
	if rec.Code != 503 {
		t.Fatalf("missing binary connect %d %s", rec.Code, rec.Body.String())
	}
	// Terminal ADB start maps the missing binary to 503 as well.
	rec = postJSON(t, app2, "/api/terminal/start", map[string]any{"kind": "adb", "serial": fake.serial})
	if rec.Code != 503 {
		t.Fatalf("missing binary terminal %d %s", rec.Code, rec.Body.String())
	}
}
