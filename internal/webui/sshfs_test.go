package webui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSSHFSValidators(t *testing.T) {
	validRemotes := []string{
		"user@host.example:/data", "host:/", "[2001:db8::1]:/srv",
		"alias:/home/user",
	}
	for _, remote := range validRemotes {
		if _, err := validateSSHFSremote(remote); err != nil {
			t.Errorf("remote %q rejected: %v", remote, err)
		}
	}
	invalidRemotes := []string{
		"", "host:relative", "user@host", "-oProxyCommand=x:/data",
		"host:/data ", "ho st:/data", "[127.0.0.1]:/data",
		"user@@host:/data",
	}
	for _, remote := range invalidRemotes {
		if _, err := validateSSHFSremote(remote); err == nil {
			t.Errorf("remote %q accepted", remote)
		}
	}
	if options, err := validateSSHFSmountOptions("allow_other, cache=yes"); err != nil || len(options) != 2 {
		t.Errorf("options = %v, %v", options, err)
	}
	for _, raw := range []string{
		"ProxyCommand=touch", "identityfile=/x", "port=22", "bad option",
		"allow_other,,cache=yes", "ssh_command=evil",
	} {
		if _, err := validateSSHFSmountOptions(raw); err == nil {
			t.Errorf("options %q accepted", raw)
		}
	}
	if _, err := validateSSHFSidentityPath("/etc/passwd"); err == nil {
		t.Errorf("identity outside /ffp/home accepted")
	}
	if _, err := validateSSHFSidentityPath("/ffp/home/user/.ssh/../.ssh/key"); err == nil {
		t.Errorf("non-normalized identity accepted")
	}
}

func TestParseSSHFSmounts(t *testing.T) {
	ffp := filepath.Join(t.TempDir(), "ffp")
	if err := os.MkdirAll(filepath.Join(ffp, "home"), 0755); err != nil {
		t.Fatal(err)
	}
	sysSwap(t, &ffpRoot, ffp)
	text := "user@host:/data " + filepath.Join(ffp, "home/user/my\\040mount") + " fuse.sshfs rw 0 0\n" +
		"/dev/sda1 /mnt fuse.sshfs rw 0 0\n" +
		"tmpfs /tmp tmpfs rw 0 0\n"
	mounts := parseSSHFSmounts(text)
	if len(mounts) != 2 {
		t.Fatalf("mounts = %+v", mounts)
	}
	if mounts[0].Mountpoint != "/ffp/home/user/my mount" || !mounts[0].Manageable {
		t.Errorf("mount[0] = %+v", mounts[0])
	}
	if mounts[1].Manageable {
		t.Errorf("mount outside home must not be manageable: %+v", mounts[1])
	}
}

// sshfsFixture builds a logical /ffp tree with an empty mountpoint, an SSH
// identity and fake sshfs/fusermount binaries maintaining a mounts fixture.
func sshfsFixture(t *testing.T) (app *App, ffp, mountsPath, argvLog string) {
	t.Helper()
	dir := t.TempDir()
	ffp = filepath.Join(dir, "ffp")
	mountpoint := filepath.Join(ffp, "home/user/mnt")
	sshDir := filepath.Join(ffp, "home/user/.ssh")
	for _, sub := range []string{mountpoint, sshDir, filepath.Join(ffp, "etc/ssh"), filepath.Join(ffp, "bin")} {
		if err := os.MkdirAll(sub, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(sshDir, "id_test"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ffp, "etc/ssh/ssh_config"), []byte("Host *\n"), 0644); err != nil {
		t.Fatal(err)
	}
	mountsPath = filepath.Join(dir, "mounts")
	if err := os.WriteFile(mountsPath, nil, 0644); err != nil {
		t.Fatal(err)
	}
	argvLog = filepath.Join(dir, "argv.log")
	sshfs := sysWriteFake(t, filepath.Join(ffp, "bin/sshfs"),
		"#!/bin/sh\necho \"sshfs $*\" >> "+argvLog+"\n"+
			"echo \"user@host.example:/data "+mountpoint+" fuse.sshfs rw 0 0\" >> "+mountsPath+"\n")
	fusermount := sysWriteFake(t, filepath.Join(ffp, "bin/fusermount"),
		"#!/bin/sh\necho \"fusermount $*\" >> "+argvLog+"\n: > "+mountsPath+"\n")
	sysSwap(t, &ffpRoot, ffp)
	sysSwap(t, &procMountsPath, mountsPath)
	sysSwap(t, &sshfsBinary, sshfs)
	sysSwap(t, &fusermountBinary, fusermount)
	sysSwap(t, &sshConfigPath, filepath.Join(ffp, "etc/ssh/ssh_config"))
	return sysTestApp(t, false), ffp, mountsPath, argvLog
}

func TestSSHFSmountFilesUnmount(t *testing.T) {
	app, ffp, _, argvLog := sshfsFixture(t)
	confirm := "MOUNT user@host.example:/data -> /ffp/home/user/mnt\n" +
		"Port 2222\nIdmap user\nReconnect yes\nCompression no\n" +
		"IdentityFile /ffp/home/user/.ssh/id_test\nOptions allow_other,cache=yes"
	body := `{"remote":"user@host.example:/data","mountpoint":"/ffp/home/user/mnt",` +
		`"port":"2222","idmap":"user","reconnect":true,"compression":false,` +
		`"identity_file":"/ffp/home/user/.ssh/id_test","mount_options":"allow_other,cache=yes",` +
		`"confirm":` + jsonString(confirm) + `}`
	rec := sysRequest(t, app, "POST", "/api/sshfs/mount", body)
	if rec.Code != 202 {
		t.Fatalf("mount = %d %s", rec.Code, rec.Body.String())
	}
	job := sysWaitJob(t, app, rec)
	if job.State != "completed" || !strings.Contains(job.Output, "SSHFS mounted") {
		t.Errorf("mount job = %+v", job)
	}
	argv, _ := os.ReadFile(argvLog)
	for _, want := range []string{
		"BatchMode=yes", "ConnectTimeout=15",
		"IdentityFile=/ffp/home/user/.ssh/id_test", "-p 2222",
		"reconnect", "idmap=user", "allow_other",
	} {
		if !strings.Contains(string(argv), want) {
			t.Errorf("sshfs argv missing %q: %s", want, argv)
		}
	}
	// Listing through the active mount.
	if err := os.WriteFile(filepath.Join(ffp, "home/user/mnt/readme.txt"), []byte("hi"), 0644); err != nil {
		t.Fatal(err)
	}
	rec = sysRequest(t, app, "GET",
		"/api/sshfs/files?mountpoint=/ffp/home/user/mnt&path=/ffp/home/user/mnt", "")
	if rec.Code != 200 {
		t.Fatalf("sshfs files = %d %s", rec.Code, rec.Body.String())
	}
	entries := sysDecodeMap(t, rec)["entries"].([]any)
	if len(entries) != 1 || entries[0].(map[string]any)["name"] != "readme.txt" {
		t.Errorf("entries = %v", entries)
	}
	// Overlapping and non-empty mountpoints are refused.
	rec = sysRequest(t, app, "POST", "/api/sshfs/mount",
		`{"remote":"host:/data","mountpoint":"/ffp/home/user/mnt/sub","confirm":"x"}`)
	if rec.Code != 400 {
		t.Errorf("overlap mount = %d, want 400 (%s)", rec.Code, rec.Body.String())
	}
	// Unmount.
	rec = sysRequest(t, app, "POST", "/api/sshfs/unmount",
		`{"mountpoint":"/ffp/home/user/mnt","confirm":"UNMOUNT /ffp/home/user/mnt"}`)
	if rec.Code != 202 {
		t.Fatalf("unmount = %d %s", rec.Code, rec.Body.String())
	}
	job = sysWaitJob(t, app, rec)
	if job.State != "completed" {
		t.Errorf("unmount job = %+v", job)
	}
	rec = sysRequest(t, app, "POST", "/api/sshfs/unmount",
		`{"mountpoint":"/ffp/home/user/mnt","confirm":"UNMOUNT /ffp/home/user/mnt"}`)
	if rec.Code != 404 {
		t.Errorf("unmount missing = %d, want 404", rec.Code)
	}
}

func TestSSHFSmountValidationErrors(t *testing.T) {
	app, ffp, _, _ := sshfsFixture(t)
	if err := os.WriteFile(filepath.Join(ffp, "home/user/mnt/keep.txt"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	rec := sysRequest(t, app, "POST", "/api/sshfs/mount",
		`{"remote":"host:/data","mountpoint":"/ffp/home/user/mnt","confirm":"x"}`)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "empty") {
		t.Errorf("non-empty mountpoint = %d %s", rec.Code, rec.Body.String())
	}
	rec = sysRequest(t, app, "POST", "/api/sshfs/mount",
		`{"remote":"host:relative","mountpoint":"/ffp/home/user/other","confirm":"x"}`)
	if rec.Code != 400 {
		t.Errorf("bad remote = %d", rec.Code)
	}
	rec = sysRequest(t, app, "POST", "/api/sshfs/mount",
		`{"remote":"host:/data","mountpoint":"/etc/mnt","confirm":"x"}`)
	if rec.Code != 400 {
		t.Errorf("mountpoint outside home = %d", rec.Code)
	}
}

func jsonString(value string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	return `"` + replacer.Replace(value) + `"`
}

func TestSSHInfoAndValidate(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "sshd_config")
	if err := os.WriteFile(config, []byte(
		"# comment\nPort 2222\nPermitRootLogin prohibit-password # inline\n"+
			"PasswordAuthentication no\nHostKey /ffp/etc/ssh/ssh_host_rsa_key\n"), 0644); err != nil {
		t.Fatal(err)
	}
	clientConfig := filepath.Join(dir, "ssh_config")
	if err := os.WriteFile(clientConfig, []byte("Host *\n"), 0644); err != nil {
		t.Fatal(err)
	}
	sshd := sysWriteFake(t, filepath.Join(dir, "sshd"),
		"#!/bin/sh\ngrep -q '^Port ' \"$3\" || { echo 'bad config' >&2; exit 1; }\n")
	ssh := sysWriteFake(t, filepath.Join(dir, "ssh"), "#!/bin/sh\n")
	sysSwap(t, &sshdConfigPath, config)
	sysSwap(t, &sshConfigPath, clientConfig)
	sysSwap(t, &sshdBinaryPath, sshd)
	sysSwap(t, &sshdServicePath, sysWriteFake(t, filepath.Join(dir, "sshd.sh"), "#!/bin/sh\n"))
	sysSwap(t, &sshfsBinary, sysWriteFake(t, filepath.Join(dir, "sshfs"), "#!/bin/sh\n"))
	sysSwap(t, &fusermountBinary, filepath.Join(dir, "missing-fusermount"))
	sysSwap(t, &procMountsPath, filepath.Join(dir, "mounts"))
	sysSwap(t, &commandLookup, func(name string) string {
		if name == "ssh" {
			return ssh
		}
		return ""
	})
	app := sysTestApp(t, false)
	rec := sysRequest(t, app, "GET", "/api/ssh", "")
	if rec.Code != 200 {
		t.Fatalf("ssh info = %d %s", rec.Code, rec.Body.String())
	}
	data := sysDecodeMap(t, rec)
	if data["ssh_available"] != true || data["sshd_available"] != true ||
		data["fusermount_available"] != false || data["config_path"] != config {
		t.Errorf("ssh info = %v", data)
	}
	settings := data["sshd_settings"].([]any)
	if len(settings) != 3 {
		t.Errorf("settings = %v, want Port/PermitRootLogin/PasswordAuthentication", settings)
	}
	rec = sysRequest(t, app, "POST", "/api/ssh/validate", `{}`)
	if rec.Code != 200 || sysDecodeMap(t, rec)["valid"] != true {
		t.Errorf("validate ok = %d %s", rec.Code, rec.Body.String())
	}
	if err := os.WriteFile(config, []byte("BogusDirective yes\n"), 0644); err != nil {
		t.Fatal(err)
	}
	rec = sysRequest(t, app, "POST", "/api/ssh/validate", `{}`)
	if rec.Code != 422 {
		t.Errorf("validate bad = %d, want 422 (%s)", rec.Code, rec.Body.String())
	}
	if err := os.WriteFile(config, []byte("Port 22\n"), 0644); err != nil {
		t.Fatal(err)
	}
	sysSwap(t, &sshdBinaryPath, filepath.Join(dir, "missing-sshd"))
	rec = sysRequest(t, app, "POST", "/api/ssh/validate", `{}`)
	if rec.Code != 503 {
		t.Errorf("validate without sshd = %d, want 503", rec.Code)
	}
	sysSwap(t, &sshdConfigPath, filepath.Join(dir, "missing_config"))
	rec = sysRequest(t, app, "POST", "/api/ssh/validate", `{}`)
	if rec.Code != 422 {
		t.Errorf("validate missing config = %d, want 422", rec.Code)
	}
}
