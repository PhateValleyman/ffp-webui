package webui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTweaksGetSnapshot(t *testing.T) {
	dir := t.TempDir()
	proc := filepath.Join(dir, "proc")
	for pid, status := range map[string]string{
		"123": "Name:\tsshd\nState:\tS (sleeping)\nUid:\t0\t0\t0\t0\nVmRSS:\t2048 kB\n",
		"45":  "Name:\tbigd\nState:\tR (running)\nUid:\t1001\t1001\t1001\t1001\nVmRSS:\t8192 kB\n",
	} {
		if err := os.MkdirAll(filepath.Join(proc, pid), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(proc, pid, "status"), []byte(status), 0644); err != nil {
			t.Fatal(err)
		}
	}
	tcp := filepath.Join(dir, "tcp")
	// 0100007F:1F90 is 127.0.0.1:8080, state 0A is LISTEN.
	if err := os.WriteFile(tcp, []byte(
		"  sl  local_address rem_address   st\n"+
			"   0: 0100007F:1F90 00000000:0000 0A 00000000:00000000\n"+
			"   1: 1401A8C0:0050 0201A8C0:C350 01 00000000:00000000\n"), 0644); err != nil {
		t.Fatal(err)
	}
	udp := filepath.Join(dir, "udp")
	if err := os.WriteFile(udp, []byte(
		"  sl  local_address rem_address   st\n"+
			"   0: 00000000:0035 00000000:0000 07 00000000:00000000\n"), 0644); err != nil {
		t.Fatal(err)
	}
	sysSwap(t, &procRoot, proc)
	sysSwap(t, &procNetFiles, []struct {
		Path     string
		Protocol string
		IPv6     bool
	}{{tcp, "TCP", false}, {udp, "UDP", false}})
	sysSwap(t, &procIfInet6, filepath.Join(dir, "missing-if-inet6"))
	app := sysTestApp(t, false)
	rec := sysRequest(t, app, "GET", "/api/tweaks", "")
	if rec.Code != 200 {
		t.Fatalf("tweaks = %d %s", rec.Code, rec.Body.String())
	}
	data := sysDecodeMap(t, rec)
	sockets := data["sockets"].([]any)
	if len(sockets) != 3 || data["socket_count"] != float64(3) {
		t.Fatalf("sockets = %v", sockets)
	}
	first := sockets[0].(map[string]any)
	if first["protocol"] != "TCP" || first["local"] != "127.0.0.1:8080" || first["state"] != "LISTEN" {
		t.Errorf("first socket = %v, want LISTEN first", first)
	}
	processes := data["processes"].([]any)
	if len(processes) != 2 || processes[0].(map[string]any)["name"] != "bigd" {
		t.Errorf("processes = %v, want largest RSS first", processes)
	}
}

// tweaksFixture builds a Tweaks config tree with a fake init script.
func tweaksFixture(t *testing.T) (app *App, confDir, initLog string) {
	t.Helper()
	dir := t.TempDir()
	confDir = filepath.Join(dir, "conf")
	if err := os.MkdirAll(filepath.Join(confDir, "init.d"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(confDir, "tweaks.conf"),
		[]byte("# tweaks\ncrond_Enable = 0\nother = keep\n"), 0644); err != nil {
		t.Fatal(err)
	}
	initLog = filepath.Join(dir, "init.log")
	sysWriteFake(t, filepath.Join(confDir, "init.d/Tweaks"),
		"#!/bin/sh\necho \"$* confdir=$TWEAKS_CONFDIR conffile=$TWEAKS_CONFFILE\" >> "+initLog+"\necho activated\n")
	envFile := filepath.Join(dir, "env")
	if err := os.WriteFile(envFile, []byte(
		"export TWEAKS_CONFDIR="+confDir+"\n"+
			"TWEAKS_CONFFILE=${TWEAKS_CONFDIR}/tweaks.conf\n"), 0644); err != nil {
		t.Fatal(err)
	}
	sysSwap(t, &tweaksEnvFile, envFile)
	return sysTestApp(t, false), confDir, initLog
}

func TestTweaksCronGetPost(t *testing.T) {
	app, confDir, initLog := tweaksFixture(t)
	rec := sysRequest(t, app, "GET", "/api/tweaks/cron", "")
	data := sysDecodeMap(t, rec)
	if data["available"] != true || data["enabled"] != false || data["entries"] != "" {
		t.Fatalf("tweaks cron get = %s", rec.Body.String())
	}
	if data["cron_path"] != filepath.Join(confDir, "cron.d/Tweaks") {
		t.Errorf("cron_path = %v", data["cron_path"])
	}
	// Validation failures.
	for name, body := range map[string]string{
		"bad line":    `{"entries":"0 3 * *\n","enabled":true,"confirm":"APPLY TWEAKS CRON"}`,
		"bad @":       `{"entries":"@sometimes /bin/true\n","enabled":true,"confirm":"APPLY TWEAKS CRON"}`,
		"bad confirm": `{"entries":"","enabled":true,"confirm":"APPLY"}`,
		"bad enabled": `{"entries":"","enabled":"yes","confirm":"APPLY TWEAKS CRON"}`,
	} {
		rec := sysRequest(t, app, "POST", "/api/tweaks/cron", body)
		if rec.Code != 400 {
			t.Errorf("%s = %d, want 400 (%s)", name, rec.Code, rec.Body.String())
		}
	}
	rec = sysRequest(t, app, "POST", "/api/tweaks/cron",
		`{"entries":"0 3 * * * /ffp/bin/backup\n@daily /ffp/bin/clean\n","enabled":true,"confirm":"APPLY TWEAKS CRON"}`)
	if rec.Code != 202 {
		t.Fatalf("tweaks cron post = %d %s", rec.Code, rec.Body.String())
	}
	job := sysWaitJob(t, app, rec)
	if job.State != "completed" || !strings.Contains(job.Output, "enabled=True, lines=2") {
		t.Errorf("tweaks job = %+v", job)
	}
	config, _ := os.ReadFile(filepath.Join(confDir, "tweaks.conf"))
	if !strings.Contains(string(config), "crond_Enable = 1") ||
		!strings.Contains(string(config), "other = keep") {
		t.Errorf("config after apply:\n%s", config)
	}
	cron, _ := os.ReadFile(filepath.Join(confDir, "cron.d/Tweaks"))
	if string(cron) != "0 3 * * * /ffp/bin/backup\n@daily /ffp/bin/clean\n" {
		t.Errorf("cron file = %q", cron)
	}
	log, _ := os.ReadFile(initLog)
	if !strings.Contains(string(log), "command crond Apply") ||
		!strings.Contains(string(log), "confdir="+confDir) {
		t.Errorf("init log = %s", log)
	}
	backups, _ := os.ReadDir(filepath.Join(app.cfg.StateDir, "backups"))
	if len(backups) < 1 {
		t.Errorf("expected tweaks config backup")
	}
	rec = sysRequest(t, app, "GET", "/api/tweaks/cron", "")
	data = sysDecodeMap(t, rec)
	if data["enabled"] != true || !strings.Contains(data["entries"].(string), "@daily") {
		t.Errorf("tweaks cron after apply = %s", rec.Body.String())
	}
}

func TestTweaksCronUnavailable(t *testing.T) {
	sysSwap(t, &tweaksEnvFile, filepath.Join(t.TempDir(), "missing-env"))
	app := sysTestApp(t, false)
	rec := sysRequest(t, app, "GET", "/api/tweaks/cron", "")
	if rec.Code != 200 || sysDecodeMap(t, rec)["available"] != false {
		t.Errorf("unavailable get = %d %s", rec.Code, rec.Body.String())
	}
	rec = sysRequest(t, app, "POST", "/api/tweaks/cron",
		`{"entries":"","enabled":false,"confirm":"APPLY TWEAKS CRON"}`)
	if rec.Code != 503 {
		t.Errorf("unavailable post = %d, want 503", rec.Code)
	}
}
