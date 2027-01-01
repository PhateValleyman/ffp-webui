package webui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// sysTestApp builds an App on loopback with the production filesystem root
// so logical /ffp paths resolve through the swapped ffpRoot fixture.
func sysTestApp(t *testing.T, demo bool) *App {
	t.Helper()
	cfg := Config{
		ListenAddr: "127.0.0.1:8888", DemoMode: demo,
		AllowedRoots: []string{"/"}, PackageRoots: []string{t.TempDir()},
		StateDir:       filepath.Join(t.TempDir(), "state"),
		MaxUploadBytes: 1 << 20, MaxPackageBytes: 2 << 20,
		OperationTimeoutSecond: 30,
	}
	app, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return app
}

func sysSwap[T any](t *testing.T, target *T, value T) {
	t.Helper()
	old := *target
	*target = value
	t.Cleanup(func() { *target = old })
}

func sysRequest(t *testing.T, app *App, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *strings.Reader
	if body != "" {
		reader = strings.NewReader(body)
	} else {
		reader = strings.NewReader("")
	}
	req := httptest.NewRequest(method, "http://127.0.0.1:8888"+path, reader)
	req.Host = "127.0.0.1:8888"
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, req)
	return rec
}

func sysDecodeMap(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("invalid JSON %q: %v", rec.Body.String(), err)
	}
	return out
}

func sysWriteFake(t *testing.T, path, script string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	return path
}

func sysWaitJob(t *testing.T, app *App, rec *httptest.ResponseRecorder) Job {
	t.Helper()
	job := sysDecodeMap(t, rec)
	id, _ := job["id"].(string)
	if id == "" {
		t.Fatalf("job response has no id: %s", rec.Body.String())
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		current, ok := app.jobs.get(id)
		if ok && current.State != "running" {
			return current
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("job %s did not finish", id)
	return Job{}
}

func TestSystemDemoShapesAndReadOnlyPosts(t *testing.T) {
	app := sysTestApp(t, true)
	gets := []struct {
		path  string
		check func(map[string]any) bool
	}{
		{"/api/system", func(m map[string]any) bool { return m["demo"] == true && m["hostname"] == "NSA320 (demo)" }},
		{"/api/env", func(m map[string]any) bool { return len(m["entries"].([]any)) == 0 }},
		{"/api/env/login", func(m map[string]any) bool { return m["available"] == false }},
		{"/api/env/profiles", func(m map[string]any) bool { return len(m["files"].([]any)) == 4 }},
		{"/api/ssh", func(m map[string]any) bool { return m["demo"] == true && len(m["sshfs_mounts"].([]any)) == 0 }},
		{"/api/users", func(m map[string]any) bool { return m["demo"] == true && len(m["users"].([]any)) == 0 }},
		{"/api/cron", func(m map[string]any) bool { return m["available"] == false }},
		{"/api/tweaks", func(m map[string]any) bool { return m["available"] == false }},
		{"/api/tweaks/cron", func(m map[string]any) bool { return m["available"] == false && m["entries"] == "" }},
	}
	for _, tc := range gets {
		rec := sysRequest(t, app, "GET", tc.path, "")
		if rec.Code != 200 || !tc.check(sysDecodeMap(t, rec)) {
			t.Errorf("GET %s = %d %s", tc.path, rec.Code, rec.Body.String())
		}
	}
	rec := sysRequest(t, app, "GET", "/api/services", "")
	var services []map[string]any
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &services) != nil || len(services) != 2 {
		t.Errorf("GET /api/services demo = %d %s", rec.Code, rec.Body.String())
	}
	rec = sysRequest(t, app, "GET", "/api/sshfs/files?mountpoint=/ffp/home/x", "")
	if rec.Code != 404 {
		t.Errorf("demo sshfs files = %d, want 404", rec.Code)
	}
	posts := []string{
		"/api/services/action", "/api/services/manage", "/api/env",
		"/api/ssh/validate", "/api/sshfs/mount", "/api/sshfs/unmount",
		"/api/users/add", "/api/users/edit", "/api/users/delete",
		"/api/users/password", "/api/users/action", "/api/users/env",
		"/api/cron", "/api/tweaks/cron", "/api/power",
	}
	for _, path := range posts {
		rec := sysRequest(t, app, "POST", path, `{}`)
		if rec.Code != 423 {
			t.Errorf("demo POST %s = %d, want 423 (%s)", path, rec.Code, rec.Body.String())
		}
	}
}

func TestSystemLive501Contracts(t *testing.T) {
	app := sysTestApp(t, false)
	rec := sysRequest(t, app, "POST", "/api/cron", `{}`)
	if rec.Code != 501 || !strings.Contains(rec.Body.String(), "Cron changes are disabled") {
		t.Errorf("POST /api/cron = %d %s", rec.Code, rec.Body.String())
	}
	rec = sysRequest(t, app, "POST", "/api/users/env", `{}`)
	if rec.Code != 501 || !strings.Contains(rec.Body.String(), "Per-user environment persistence") {
		t.Errorf("POST /api/users/env = %d %s", rec.Code, rec.Body.String())
	}
}

func TestSystemInfoLiveFixtures(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	sysSwap(t, &procVersion, write("version", "Linux version 2.6.31.8\n"))
	sysSwap(t, &procCPUInfo, write("cpuinfo", "Processor\t: Feroceon 88FR131\n"))
	sysSwap(t, &procUptime, write("uptime", "93723.5 100.0\n"))
	sysSwap(t, &procMeminfo, write("meminfo", "MemTotal: 515828 kB\nMemFree: 12345 kB\nCustom: 7 kB\n"))
	sysSwap(t, &procIfInet6, write("if_inet6",
		"20010db8000000000000000000000001 02 40 00 80 eth0\n"+
			"00000000000000000000000000000001 01 80 10 80 lo\n"))
	sysSwap(t, &systemDisks, []string{dir})
	app := sysTestApp(t, false)
	rec := sysRequest(t, app, "GET", "/api/system", "")
	if rec.Code != 200 {
		t.Fatalf("system = %d %s", rec.Code, rec.Body.String())
	}
	data := sysDecodeMap(t, rec)
	if data["kernel"] != "Linux version 2.6.31.8" || data["arch"] != "Feroceon 88FR131" {
		t.Errorf("kernel/arch = %v/%v", data["kernel"], data["arch"])
	}
	if data["uptime"] != "02 days 02:02:03" {
		t.Errorf("uptime = %v, want Python %%d-days format", data["uptime"])
	}
	memory := data["memory"].(map[string]any)
	if memory["MemTotal"] != "515828 kB" || memory["Custom"] != "7 kB" {
		t.Errorf("memory = %v", memory)
	}
	storage := data["storage"].([]any)
	if len(storage) != 1 || storage[0].(map[string]any)["path"] != dir {
		t.Errorf("storage = %v", storage)
	}
	foundV6 := false
	for _, ip := range data["ips"].([]any) {
		if ip == "2001:db8::1" {
			foundV6 = true
		}
		if ip == "::1" {
			t.Errorf("loopback IPv6 leaked into ips")
		}
	}
	if !foundV6 {
		t.Errorf("ips = %v, want fixture IPv6", data["ips"])
	}
}

func TestServicesLiveActionAndManage(t *testing.T) {
	startDir := filepath.Join(t.TempDir(), "start")
	if err := os.MkdirAll(startDir, 0755); err != nil {
		t.Fatal(err)
	}
	sysSwap(t, &ffpStartDir, startDir)
	sysWriteFake(t, filepath.Join(startDir, "sshd.sh"), "#!/bin/sh\necho \"sshd $1\"\n")
	if err := os.WriteFile(filepath.Join(startDir, "lighttpd.sh"), []byte("#!/bin/sh\n"), 0644); err != nil {
		t.Fatal(err)
	}
	sysWriteFake(t, filepath.Join(startDir, "ffp-webui.sh"), "#!/bin/sh\n")
	if err := os.Symlink(filepath.Join(startDir, "sshd.sh"), filepath.Join(startDir, "link.sh")); err != nil {
		t.Fatal(err)
	}
	ps := sysWriteFake(t, filepath.Join(t.TempDir(), "ps"), "#!/bin/sh\necho ' 123 root /ffp/sbin/sshd -D'\n")
	sysSwap(t, &commandLookup, func(name string) string {
		if name == "ps" {
			return ps
		}
		return ""
	})
	app := sysTestApp(t, false)
	rec := sysRequest(t, app, "GET", "/api/services", "")
	var services []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &services); err != nil || len(services) != 2 {
		t.Fatalf("services = %d %s", rec.Code, rec.Body.String())
	}
	byName := map[string]map[string]any{}
	for _, service := range services {
		byName[service["name"].(string)] = service
	}
	if byName["sshd.sh"]["status"] != "running" || byName["lighttpd.sh"]["status"] != "disabled" {
		t.Errorf("statuses = %v", byName)
	}
	// kill maps to stop with a STOP confirmation phrase.
	rec = sysRequest(t, app, "POST", "/api/services/action",
		`{"name":"sshd.sh","action":"kill","confirm":"KILL sshd.sh"}`)
	if rec.Code != 400 {
		t.Errorf("kill wrong confirm = %d", rec.Code)
	}
	rec = sysRequest(t, app, "POST", "/api/services/action",
		`{"name":"sshd.sh","action":"kill","confirm":"STOP sshd.sh"}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "sshd stop") {
		t.Errorf("kill = %d %s", rec.Code, rec.Body.String())
	}
	rec = sysRequest(t, app, "POST", "/api/services/action",
		`{"name":"ffp-webui.sh","action":"start","confirm":"START ffp-webui.sh"}`)
	if rec.Code != 400 {
		t.Errorf("protected service = %d", rec.Code)
	}
	rec = sysRequest(t, app, "POST", "/api/services/action",
		`{"name":"lighttpd.sh","action":"autostart-on"}`)
	if rec.Code != 200 {
		t.Fatalf("autostart-on = %d %s", rec.Code, rec.Body.String())
	}
	if fi, _ := os.Stat(filepath.Join(startDir, "lighttpd.sh")); fi.Mode().Perm()&0111 == 0 {
		t.Errorf("autostart-on did not set exec bits: %v", fi.Mode())
	}
	// Manage: create disabled, save, delete with backups.
	rec = sysRequest(t, app, "POST", "/api/services/manage",
		`{"action":"create","name":"mine.sh","content":"#!/bin/sh\necho hi\n","enabled":false,"confirm":"CREATE SERVICE mine.sh"}`)
	if rec.Code != 200 {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	if fi, _ := os.Stat(filepath.Join(startDir, "mine.sh")); fi.Mode().Perm()&0111 != 0 {
		t.Errorf("disabled service has exec bits: %v", fi.Mode())
	}
	rec = sysRequest(t, app, "POST", "/api/services/manage",
		`{"action":"create","name":"mine.sh","content":"x","confirm":"CREATE SERVICE mine.sh"}`)
	if rec.Code != 409 {
		t.Errorf("create existing = %d, want 409", rec.Code)
	}
	rec = sysRequest(t, app, "POST", "/api/services/manage",
		`{"action":"save","name":"mine.sh","content":"#!/bin/sh\necho bye\n","enabled":true,"confirm":"SAVE SERVICE mine.sh"}`)
	if rec.Code != 200 {
		t.Fatalf("save = %d %s", rec.Code, rec.Body.String())
	}
	if fi, _ := os.Stat(filepath.Join(startDir, "mine.sh")); fi.Mode().Perm()&0111 == 0 {
		t.Errorf("enabled service lacks exec bits: %v", fi.Mode())
	}
	rec = sysRequest(t, app, "POST", "/api/services/manage",
		`{"action":"delete","name":"mine.sh","confirm":"DELETE SERVICE mine.sh"}`)
	if rec.Code != 200 {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Lstat(filepath.Join(startDir, "mine.sh")); !os.IsNotExist(err) {
		t.Errorf("service file still exists after delete")
	}
	backups, _ := os.ReadDir(filepath.Join(app.cfg.StateDir, "backups"))
	if len(backups) < 2 {
		t.Errorf("expected save+delete backups, got %d", len(backups))
	}
}

func TestEnvLiveLifecycle(t *testing.T) {
	envPath := filepath.Join(t.TempDir(), "etc", "environment")
	sysSwap(t, &envFilePath, envPath)
	app := sysTestApp(t, false)
	rec := sysRequest(t, app, "POST", "/api/env", `{"action":"backup"}`)
	if rec.Code != 400 {
		t.Errorf("backup missing = %d, want 400", rec.Code)
	}
	rec = sysRequest(t, app, "POST", "/api/env", `{"action":"set","key":"PATH","value":"/x"}`)
	if rec.Code != 400 {
		t.Errorf("set disallowed key = %d", rec.Code)
	}
	rec = sysRequest(t, app, "POST", "/api/env", `{"action":"set","key":"FFP_MODE","value":"test"}`)
	if rec.Code != 200 {
		t.Fatalf("set = %d %s", rec.Code, rec.Body.String())
	}
	rec = sysRequest(t, app, "GET", "/api/env", "")
	data := sysDecodeMap(t, rec)
	entry := data["entries"].([]any)[0].(map[string]any)
	if entry["key"] != "FFP_MODE" || entry["masked"] != true {
		t.Errorf("masked entry = %v", entry)
	}
	if _, leaked := entry["value"]; leaked {
		t.Errorf("masked entry leaked value")
	}
	rec = sysRequest(t, app, "GET", "/api/env?reveal=1", "")
	entry = sysDecodeMap(t, rec)["entries"].([]any)[0].(map[string]any)
	if entry["value"] != "test" || entry["masked"] != false {
		t.Errorf("revealed entry = %v", entry)
	}
	rec = sysRequest(t, app, "POST", "/api/env", `{"action":"backup"}`)
	if rec.Code != 200 || sysDecodeMap(t, rec)["backup"] == "" {
		t.Errorf("backup = %d %s", rec.Code, rec.Body.String())
	}
	rec = sysRequest(t, app, "POST", "/api/env",
		`{"action":"delete","key":"FFP_MODE","confirm":"DELETE FFP_MODE"}`)
	if rec.Code != 200 {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
	if content, _ := os.ReadFile(envPath); strings.Contains(string(content), "FFP_MODE") {
		t.Errorf("env file still contains deleted key: %q", content)
	}
}

func TestEnvLoginAndProfilesLive(t *testing.T) {
	dir := t.TempDir()
	bash := sysWriteFake(t, filepath.Join(dir, "bash"), "#!/bin/sh\nexec /bin/sh -c \"$3\"\n")
	python := sysWriteFake(t, filepath.Join(dir, "python"),
		"#!/bin/sh\nprintf 'FFP_A=1\\0MY_TOKEN=fixture\\0PATH=/ffp/bin\\0'\n")
	sysSwap(t, &envLoginBash, bash)
	sysSwap(t, &envLoginPy, python)
	app := sysTestApp(t, false)
	rec := sysRequest(t, app, "GET", "/api/env/login", "")
	data := sysDecodeMap(t, rec)
	if data["available"] != true {
		t.Fatalf("env login = %s", rec.Body.String())
	}
	for _, raw := range data["entries"].([]any) {
		entry := raw.(map[string]any)
		if entry["key"] == "MY_TOKEN" {
			if entry["masked"] != true {
				t.Errorf("token entry not masked: %v", entry)
			}
			if _, leaked := entry["value"]; leaked {
				t.Errorf("token value leaked")
			}
		}
	}
	sysSwap(t, &envLoginBash, filepath.Join(dir, "missing-bash"))
	rec = sysRequest(t, app, "GET", "/api/env/login", "")
	if sysDecodeMap(t, rec)["available"] != false {
		t.Errorf("env login missing bash should be unavailable: %s", rec.Body.String())
	}

	// Profiles through the logical /ffp alias into a fixture root.
	ffp := filepath.Join(dir, "ffp")
	for _, sub := range []string{"home/root", "etc/profile.d"} {
		if err := os.MkdirAll(filepath.Join(ffp, sub), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(ffp, "home/root/.profile"), []byte("export A=1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ffp, "etc/profile.d/extra.sh"), []byte("# x\n"), 0644); err != nil {
		t.Fatal(err)
	}
	sysSwap(t, &ffpRoot, ffp)
	sysSwap(t, &rootHomePath, "/ffp/home/root")
	sysSwap(t, &profileDirPath, "/ffp/etc/profile.d")
	rec = sysRequest(t, app, "GET", "/api/env/profiles", "")
	data = sysDecodeMap(t, rec)
	files := data["files"].([]any)
	if len(files) != 5 {
		t.Fatalf("profiles = %s", rec.Body.String())
	}
	byPath := map[string]map[string]any{}
	for _, raw := range files {
		item := raw.(map[string]any)
		byPath[item["path"].(string)] = item
	}
	if byPath["/ffp/home/root/.profile"]["status"] != "ready" ||
		byPath["/ffp/home/root/.profile"]["editable"] != true {
		t.Errorf(".profile = %v", byPath["/ffp/home/root/.profile"])
	}
	if byPath["/ffp/home/root/.bashrc"]["status"] != "missing" ||
		byPath["/ffp/home/root/.bashrc"]["editable"] != true {
		t.Errorf(".bashrc = %v", byPath["/ffp/home/root/.bashrc"])
	}
	if byPath["/ffp/etc/profile.d/extra.sh"]["status"] != "ready" {
		t.Errorf("extra.sh = %v", byPath["/ffp/etc/profile.d/extra.sh"])
	}
}

func TestCronGetAndPowerLive(t *testing.T) {
	dir := t.TempDir()
	crontab := sysWriteFake(t, filepath.Join(dir, "crontab"),
		"#!/bin/sh\nprintf '# comment\\n0 3 * * * /ffp/bin/backup\\n\\n@daily /ffp/bin/clean\\n'\n")
	sysSwap(t, &commandLookup, func(name string) string {
		if name == "crontab" {
			return crontab
		}
		return ""
	})
	app := sysTestApp(t, false)
	rec := sysRequest(t, app, "GET", "/api/cron", "")
	data := sysDecodeMap(t, rec)
	if data["available"] != true || data["entries"] != float64(2) {
		t.Errorf("cron = %s", rec.Body.String())
	}
	sysSwap(t, &commandLookup, func(string) string { return "" })
	rec = sysRequest(t, app, "GET", "/api/cron", "")
	if sysDecodeMap(t, rec)["available"] != false {
		t.Errorf("cron without crontab = %s", rec.Body.String())
	}

	marker := filepath.Join(dir, "rebooted")
	reboot := sysWriteFake(t, filepath.Join(dir, "reboot"), "#!/bin/sh\ntouch "+marker+"\n")
	sysSwap(t, &rebootBinary, reboot)
	sysSwap(t, &poweroffBinary, filepath.Join(dir, "missing-poweroff"))
	sysSwap(t, &powerDelay, time.Duration(0))
	rec = sysRequest(t, app, "POST", "/api/power", `{"action":"restart","confirm":"REBOOT"}`)
	if rec.Code != 400 {
		t.Errorf("power wrong confirm = %d", rec.Code)
	}
	rec = sysRequest(t, app, "POST", "/api/power", `{"action":"shutdown","confirm":"SHUTDOWN NSA320"}`)
	if rec.Code != 503 {
		t.Errorf("power missing binary = %d, want 503", rec.Code)
	}
	rec = sysRequest(t, app, "POST", "/api/power", `{"action":"restart","confirm":"REBOOT NSA320"}`)
	if rec.Code != 202 {
		t.Fatalf("power = %d %s", rec.Code, rec.Body.String())
	}
	// The power response is the Python ok/message shape, not the job;
	// wait for the fake binary's marker instead.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Errorf("fake reboot did not run")
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
}
