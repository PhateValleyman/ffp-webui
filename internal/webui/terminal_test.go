package webui

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTerminalShlexQuoteAndSSHPathValidation(t *testing.T) {
	cases := map[string]string{
		"/sdcard":        "/sdcard",
		"/sdcard/My Dir": "'/sdcard/My Dir'",
		"a'b":            `'a'"'"'b'`,
		"hello%sworld":   "hello%sworld",
		"":               "''",
		"/sdcard/$x":     "'/sdcard/$x'",
		".":              ".",
		"user@host":      "user@host",
	}
	for input, want := range cases {
		if got := terminalShlexQuote(input); got != want {
			t.Errorf("terminalShlexQuote(%q) = %q, want %q", input, got, want)
		}
	}
	for _, value := range []any{".", "/srv/data", "relative/dir", "/"} {
		if _, err := validateSSHRemotePath(value); err != nil {
			t.Errorf("ssh path %v rejected: %v", value, err)
		}
	}
	for _, value := range []any{"", "../etc", "/srv/../etc", "/srv//x", "/srv/\x00", 42, nil} {
		if _, err := validateSSHRemotePath(value); err == nil {
			t.Errorf("ssh path %v accepted", value)
		}
	}
}

func TestTerminalParseSSHFSmounts(t *testing.T) {
	text := "user@host:/srv /ffp/home/mnt fuse.sshfs rw,nosuid 0 0\n" +
		"other@host:/data /mnt/other fuse.sshfs rw 0 0\n" +
		"/dev/sda1 /ffp ext4 rw 0 0\n"
	mounts := terminalParseSSHFSmounts(text, "/ffp")
	if len(mounts) != 2 {
		t.Fatalf("mounts %v", mounts)
	}
	if mounts[0].mountpoint != "/ffp/home/mnt" || !mounts[0].manageable || mounts[0].source != "user@host:/srv" {
		t.Fatalf("managed mount %+v", mounts[0])
	}
	if mounts[1].manageable {
		t.Fatalf("unmanaged mount marked manageable: %+v", mounts[1])
	}
}

func pollTerminalRead(t *testing.T, app *App, sid string, offset int64, want string) (map[string]any, string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	accumulated := ""
	for time.Now().Before(deadline) {
		rec := doRequest(t, app, "GET", fmt.Sprintf("/api/terminal/read?id=%s&offset=%d", sid, offset), nil, "")
		if rec.Code != 200 {
			t.Fatalf("terminal read %d %s", rec.Code, rec.Body.String())
		}
		body := decodeBody(t, rec)
		accumulated += body["data"].(string)
		offset = int64(body["offset"].(float64))
		if strings.Contains(accumulated, want) {
			return body, accumulated
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("terminal output never contained %q; got %q", want, accumulated)
	return nil, ""
}

func TestTerminalLocalSessionLifecycle(t *testing.T) {
	app, root := liveTestApp(t)
	old := terminalCommandPath
	terminalCommandPath = func(name string) string {
		if name == "bash" || name == "sh" {
			return "/bin/sh"
		}
		return ""
	}
	t.Cleanup(func() { terminalCommandPath = old })

	rec := postJSON(t, app, "/api/terminal/start", map[string]any{"kind": "local", "cwd": root})
	if rec.Code != 201 {
		t.Fatalf("start %d %s", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec)
	sid := body["id"].(string)
	if !terminalIDPattern.MatchString(sid) || body["kind"] != "local" || body["serial"] != nil {
		t.Fatalf("start body %v", body)
	}
	context := body["context"].(map[string]any)
	if context["source"] != "nas" || context["cwd"] != root {
		t.Fatalf("context %v", context)
	}
	defer postJSON(t, app, "/api/terminal/close", map[string]any{"id": sid})

	rec = postJSON(t, app, "/api/terminal/input", map[string]any{"id": sid, "data": "echo hello-terminal\n"})
	if rec.Code != 200 {
		t.Fatalf("input %d %s", rec.Code, rec.Body.String())
	}
	readBody, _ := pollTerminalRead(t, app, sid, 0, "hello-terminal")
	if readBody["running"] != true || readBody["kind"] != "local" {
		t.Fatalf("read body %v", readBody)
	}
	readContext := readBody["context"].(map[string]any)
	if readContext["cwd"] != root {
		t.Fatalf("tracked cwd %v, want %s", readContext["cwd"], root)
	}

	// Invalid offset and unknown session are 400.
	rec = doRequest(t, app, "GET", "/api/terminal/read?id="+sid+"&offset=-1", nil, "")
	if rec.Code != 400 {
		t.Fatalf("negative offset %d", rec.Code)
	}
	rec = postJSON(t, app, "/api/terminal/input", map[string]any{"id": strings.Repeat("a", 32), "data": "x"})
	if rec.Code != 400 {
		t.Fatalf("unknown session input %d", rec.Code)
	}
	// Oversized input is a 400 ValueError, not a 409.
	rec = postJSON(t, app, "/api/terminal/input", map[string]any{"id": sid, "data": strings.Repeat("x", 4097)})
	if rec.Code != 400 {
		t.Fatalf("oversized input %d %s", rec.Code, rec.Body.String())
	}

	rec = postJSON(t, app, "/api/terminal/close", map[string]any{"id": "not-an-id"})
	if rec.Code != 400 {
		t.Fatalf("close invalid id %d", rec.Code)
	}
	rec = postJSON(t, app, "/api/terminal/close", map[string]any{"id": sid})
	body = decodeBody(t, rec)
	if body["closed"] != true {
		t.Fatalf("close body %v", body)
	}
	rec = postJSON(t, app, "/api/terminal/close", map[string]any{"id": sid})
	if decodeBody(t, rec)["closed"] != false {
		t.Fatalf("second close %s", rec.Body.String())
	}
}

func TestTerminalStartValidationAndDemo(t *testing.T) {
	app, root := liveTestApp(t)
	rec := postJSON(t, app, "/api/terminal/start", map[string]any{"kind": "bogus"})
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "local, adb, or ssh") {
		t.Fatalf("bogus kind %d %s", rec.Code, rec.Body.String())
	}
	rec = postJSON(t, app, "/api/terminal/start", map[string]any{"kind": "local", "cwd": filepath.Join(root, "missing")})
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "Invalid NAS terminal working directory") {
		t.Fatalf("missing cwd %d %s", rec.Code, rec.Body.String())
	}
	rec = postJSON(t, app, "/api/terminal/start", map[string]any{"kind": "adb", "serial": "bad serial"})
	if rec.Code != 400 {
		t.Fatalf("bad serial %d", rec.Code)
	}
	rec = postJSON(t, app, "/api/terminal/start", map[string]any{"kind": "ssh", "target": "-oProxyCommand=id", "cwd": "."})
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "SSH target") {
		t.Fatalf("bad ssh target %d %s", rec.Code, rec.Body.String())
	}
	rec = postJSON(t, app, "/api/terminal/start", map[string]any{"kind": "ssh", "target": "user@host", "cwd": "../etc"})
	if rec.Code != 400 {
		t.Fatalf("bad ssh cwd %d %s", rec.Code, rec.Body.String())
	}
	rec = postJSON(t, app, "/api/terminal/start", map[string]any{"kind": "ssh", "remote": "missing-remote", "cwd": "/"})
	// Without a registered rclone bridge this is the Python ValueError
	// 400; with the bridge but no rclone binary it is the 503 runtime
	// failure, exactly like the Python backend.
	if !(rec.Code == 400 && strings.Contains(rec.Body.String(), "rclone remote was not found")) &&
		!(rec.Code == 503 && strings.Contains(rec.Body.String(), "Could not prepare SSH session")) {
		t.Fatalf("missing sftp remote %d %s", rec.Code, rec.Body.String())
	}

	demo := demoTestApp(t)
	rec = postJSON(t, demo, "/api/terminal/start", map[string]any{"kind": "local"})
	if rec.Code != 423 || !strings.Contains(rec.Body.String(), "Demo mode is read-only") {
		t.Fatalf("demo start %d %s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, demo, "GET", "/api/terminal/read?id=x&offset=0", nil, "")
	if rec.Code != 423 || !strings.Contains(rec.Body.String(), "Terminal sessions are disabled in demo mode") {
		t.Fatalf("demo read %d %s", rec.Code, rec.Body.String())
	}
}

func TestTerminalAdbSession(t *testing.T) {
	fake := installFakeAdb(t)
	app, _ := liveTestApp(t)
	rec := postJSON(t, app, "/api/terminal/start", map[string]any{
		"kind": "adb", "serial": fake.serial, "cwd": "/sdcard/Download"})
	if rec.Code != 201 {
		t.Fatalf("adb start %d %s", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec)
	sid := body["id"].(string)
	defer postJSON(t, app, "/api/terminal/close", map[string]any{"id": sid})
	if body["serial"] != fake.serial {
		t.Fatalf("serial %v", body)
	}
	_, output := pollTerminalRead(t, app, sid, 0, "adb-shell:cd /sdcard/Download && exec ${SHELL:-/system/bin/sh} -i")
	_ = output
	rec = postJSON(t, app, "/api/terminal/input", map[string]any{"id": sid, "data": "ls\n"})
	if rec.Code != 200 {
		t.Fatalf("adb input %d", rec.Code)
	}
	pollTerminalRead(t, app, sid, 0, "got:ls")
	// Offline device cannot start a session.
	rec = postJSON(t, app, "/api/terminal/start", map[string]any{"kind": "adb", "serial": fake.offlineID})
	if rec.Code != 400 {
		t.Fatalf("offline adb terminal %d %s", rec.Code, rec.Body.String())
	}
}

// fakeSshBinary records argv and behaves like an interactive shell.
func fakeSshBinary(t *testing.T) (string, string) {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is required for the fake ssh")
	}
	dir := t.TempDir()
	logPath := filepath.Join(dir, "ssh.log")
	binary := filepath.Join(dir, "ssh")
	script := fmt.Sprintf(`#!%s
import json, sys
with open(%q, 'a') as handle:
    handle.write(json.dumps(sys.argv[1:]) + '\n')
print('ssh-ready', flush=True)
line = sys.stdin.readline()
print('got:' + line.strip(), flush=True)
`, python, logPath)
	if err := os.WriteFile(binary, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	return binary, logPath
}

func sshArgvLog(t *testing.T, logPath string) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(logPath)
		if err == nil && len(data) > 0 {
			var argv []string
			if err := json.Unmarshal([]byte(strings.TrimSpace(string(data))), &argv); err == nil {
				return argv
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("fake ssh was never invoked")
	return nil
}

func TestTerminalSSHManualAndSFTPRemote(t *testing.T) {
	app, root := liveTestApp(t)
	sshBinary, logPath := fakeSshBinary(t)
	oldLookup := terminalCommandPath
	terminalCommandPath = func(name string) string {
		if name == "ssh" {
			return sshBinary
		}
		return ""
	}
	oldConfig := terminalSSHConfigPath
	terminalSSHConfigPath = filepath.Join(root, "no-ssh-config")
	t.Cleanup(func() { terminalCommandPath = oldLookup; terminalSSHConfigPath = oldConfig })

	rec := postJSON(t, app, "/api/terminal/start", map[string]any{
		"kind": "ssh", "target": "user@example.invalid", "cwd": "/srv/data"})
	if rec.Code != 201 {
		t.Fatalf("ssh start %d %s", rec.Code, rec.Body.String())
	}
	sid := decodeBody(t, rec)["id"].(string)
	defer postJSON(t, app, "/api/terminal/close", map[string]any{"id": sid})
	argv := sshArgvLog(t, logPath)
	want := []string{"-tt", "-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=30",
		"user@example.invalid", "cd /srv/data && exec sh -i"}
	if strings.Join(argv, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("ssh argv %v, want %v", argv, want)
	}

	// SFTP remote through the rclone provider interface.
	keyPath := filepath.Join(root, "deploy_key")
	if err := os.WriteFile(keyPath, []byte("key"), 0600); err != nil {
		t.Fatal(err)
	}
	app.state = map[string]any{"rclone": fakeSftpProvider{connection: SFTPConnection{
		Target: "deploy@nas.invalid", Port: 2222, KeyFile: keyPath, Root: "/srv/root",
	}}}
	if err := os.Remove(logPath); err != nil {
		t.Fatal(err)
	}
	rec = postJSON(t, app, "/api/terminal/start", map[string]any{
		"kind": "ssh", "remote": "backup", "cwd": "/docs"})
	if rec.Code != 201 {
		t.Fatalf("sftp start %d %s", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec)
	sid = body["id"].(string)
	defer postJSON(t, app, "/api/terminal/close", map[string]any{"id": sid})
	context := body["context"].(map[string]any)
	if context["source"] != "sftp" || context["remote"] != "backup" || context["cwd"] != "/docs" {
		t.Fatalf("sftp context %v", context)
	}
	argv = sshArgvLog(t, logPath)
	want = []string{"-tt", "-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=30",
		"-p", "2222", "-i", keyPath, "deploy@nas.invalid", "cd /srv/root/docs && exec sh -i"}
	if strings.Join(argv, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("sftp ssh argv %v, want %v", argv, want)
	}

	// SSHFS panel source that is not a managed mount is rejected.
	rec = postJSON(t, app, "/api/terminal/start", map[string]any{
		"kind": "ssh", "target": "user@host", "cwd": "/srv",
		"panel_source": "sshfs", "mountpoint": root, "panel_path": root})
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "not an active managed mount") {
		t.Fatalf("sshfs unmanaged %d %s", rec.Code, rec.Body.String())
	}
}

type fakeSftpProvider struct{ connection SFTPConnection }

func (f fakeSftpProvider) SFTPConnection(name string) (SFTPConnection, error) {
	if name != "backup" {
		return SFTPConnection{}, valueInputErrorf("Configured rclone remote was not found")
	}
	return f.connection, nil
}

func TestTerminalManagerLimitsPruneAndTruncation(t *testing.T) {
	manager := newTerminalManager()
	env := []string{"PATH=/bin:/usr/bin", "TERM=xterm"}
	var sids []string
	for i := 0; i < terminalMaxSessions; i++ {
		sid, err := manager.start([]string{"/bin/sh", "-c", "sleep 30"}, env, "/", "local", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		sids = append(sids, sid)
	}
	if _, err := manager.start([]string{"/bin/sh", "-c", "sleep 30"}, env, "/", "local", nil, nil); err == nil ||
		!strings.Contains(err.Error(), "At most six") {
		t.Fatalf("seventh session error %v", err)
	}
	manager.closeAll()
	if len(manager.sessions) != 0 {
		t.Fatal("closeAll left sessions")
	}

	// Exited sessions are pruned after the exited idle limit.
	sid, err := manager.start([]string{"/bin/sh", "-c", "true"}, env, "/", "local", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	session := manager.sessions[sid]
	deadline := time.Now().Add(5 * time.Second)
	for session.running() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if session.running() {
		t.Fatal("short session still running")
	}
	if err := session.write("x\n"); err == nil || !strings.Contains(err.Error(), "has exited") {
		t.Fatalf("write to exited session %v", err)
	}
	session.mu.Lock()
	session.lastSeen = time.Now().Add(-121 * time.Second)
	session.mu.Unlock()
	if _, err := manager.get(sid); err == nil {
		t.Fatal("exited idle session was not pruned")
	}

	// Output buffer keeps only the last 256 KiB with a moving base offset.
	sid, err = manager.start(
		[]string{"/bin/sh", "-c", "head -c 300000 /dev/zero | tr '\\0' 'x'; sleep 30"},
		env, "/", "local", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.close(sid)
	session = manager.sessions[sid]
	deadline = time.Now().Add(10 * time.Second)
	var result map[string]any
	for time.Now().Before(deadline) {
		result, err = session.read(0)
		if err != nil {
			t.Fatal(err)
		}
		if result["offset"].(int64) >= 300000 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if result["base_offset"].(int64) <= 0 {
		t.Fatalf("base_offset did not advance: %v", result["base_offset"])
	}
	if got := len(result["data"].(string)); got != terminalMaxOutput {
		t.Fatalf("buffered data %d bytes, want %d", got, terminalMaxOutput)
	}
	// Reading from a stale offset clamps to base_offset.
	clamped, err := session.read(0)
	if err != nil {
		t.Fatal(err)
	}
	if clamped["offset"].(int64)-int64(len(clamped["data"].(string))) != clamped["base_offset"].(int64) {
		t.Fatal("stale offset was not clamped to base_offset")
	}
}
