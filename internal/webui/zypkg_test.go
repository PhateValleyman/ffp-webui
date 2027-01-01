package webui

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestZypkgDemoAndValidation(t *testing.T) {
	app, _, _, _ := areaTestApp(t, true)
	rec := doReq(t, app, "GET", "/api/zypkg?view=all", nil, "")
	obj := areaDecodeBody(t, rec)
	if rec.Code != 200 || obj["available"] != false || obj["demo"] != true ||
		obj["command"] != "zy-pkgs query all" {
		t.Fatalf("demo zypkg: %d %v", rec.Code, obj)
	}
	rec = doReq(t, app, "GET", "/api/zypkg?view=package&name="+url.QueryEscape("MyPkg"), nil, "")
	obj = areaDecodeBody(t, rec)
	if obj["command"] != `zy-pkgs query "MyPkg"` {
		t.Fatalf("package command: %v", obj)
	}
	for _, target := range []string{
		"/api/zypkg",
		"/api/zypkg?view=bogus",
		"/api/zypkg?view=all&name=x",
		"/api/zypkg?view=package",
		"/api/zypkg?view=package&name=" + url.QueryEscape(`x";reboot`),
		"/api/zypkg?view=group&name=" + url.QueryEscape("-bad"),
		"/api/zypkg?view=all&extra=1",
	} {
		rec = doReq(t, app, "GET", target, nil, "")
		if rec.Code != 400 {
			t.Fatalf("%s: expected 400, got %d", target, rec.Code)
		}
	}
	// Mutations are locked in demo by dispatch.
	rec = doJSON(t, app, "POST", "/api/zypkg/action", map[string]any{
		"action": "install", "name": "Pkg", "version": "1.0", "confirm": "INSTALL Pkg 1.0",
	})
	if rec.Code != 423 {
		t.Fatalf("demo zypkg action: %d", rec.Code)
	}
	rec = doJSON(t, app, "POST", "/api/zypkg/update-list", map[string]any{
		"confirm": "UPDATE ZYPKG LISTS",
	})
	if rec.Code != 423 {
		t.Fatalf("demo zypkg update-list: %d", rec.Code)
	}
}

func TestZypkgQueryLive(t *testing.T) {
	app, _, _, _ := areaTestApp(t, false)
	logPath := filepath.Join(t.TempDir(), "zysh.log")
	fake := fakeBinary(t, "echo \"$@\" >> "+logPath+"\necho zypkg-output")
	overrideCommand(t, &zyshCommand, fake)
	for view, command := range map[string]string{
		"all":       "zy-pkgs query all",
		"newver":    "zy-pkgs query newver",
		"status":    "zy-pkgs query status",
		"built-in":  "zy-pkgs query built-in",
		"freespace": "zy-pkgs query freespace",
		"progress":  "zy-pkgs update-list showProgress",
	} {
		rec := doReq(t, app, "GET", "/api/zypkg?view="+view, nil, "")
		obj := areaDecodeBody(t, rec)
		if rec.Code != 200 || obj["available"] != true || obj["command"] != command ||
			obj["output"] != "zypkg-output" || obj["error"] != "" {
			t.Fatalf("view %s: %d %v", view, rec.Code, obj)
		}
	}
	logged, _ := os.ReadFile(logPath)
	if !strings.Contains(string(logged), "-e zy-pkgs query all") {
		t.Fatalf("zysh argv: %q", logged)
	}
	// Unavailable zysh is a 200 with available=false, like Python.
	overrideCommand(t, &zyshCommand, "")
	rec := doReq(t, app, "GET", "/api/zypkg?view=all", nil, "")
	obj := areaDecodeBody(t, rec)
	if rec.Code != 200 || obj["available"] != false || obj["error"] == "" {
		t.Fatalf("zypkg unavailable: %d %v", rec.Code, obj)
	}
}

func TestZypkgActions(t *testing.T) {
	app, _, _, _ := areaTestApp(t, false)
	logPath := filepath.Join(t.TempDir(), "zysh.log")
	fake := fakeBinary(t, "echo \"$@\" >> "+logPath+"\necho action-output")
	overrideCommand(t, &zyshCommand, fake)

	cases := []struct {
		payload map[string]any
		kind    string
		command string
	}{
		{map[string]any{"action": "install", "name": "Pkg", "version": "1.0", "confirm": "INSTALL Pkg 1.0"},
			"zy-pkgs install Pkg", `zy-pkgs install "Pkg" 1.0`},
		{map[string]any{"action": "uninstall", "name": "Pkg", "version": "1.0", "confirm": "UNINSTALL Pkg 1.0"},
			"zy-pkgs uninstall Pkg", `zy-pkgs uninstall "Pkg" "1.0"`},
		{map[string]any{"action": "update", "name": "Pkg", "version": "", "confirm": "UPDATE Pkg"},
			"zy-pkgs update Pkg", `zy-pkgs update "Pkg"`},
		{map[string]any{"action": "enable", "name": "Pkg", "version": "", "confirm": "ENABLE Pkg"},
			"zy-pkgs enable Pkg", `zy-pkgs enable "Pkg"`},
		{map[string]any{"action": "disable", "name": "Pkg", "version": "", "confirm": "DISABLE Pkg"},
			"zy-pkgs disable Pkg", `zy-pkgs disable "Pkg"`},
	}
	for _, tc := range cases {
		rec := doJSON(t, app, "POST", "/api/zypkg/action", tc.payload)
		if rec.Code != 202 {
			t.Fatalf("action %v: %d %s", tc.payload["action"], rec.Code, rec.Body.String())
		}
		job := areaDecodeBody(t, rec)
		if job["kind"] != tc.kind {
			t.Fatalf("kind: %v", job)
		}
		done := areaWaitJob(t, app, job["id"].(string))
		if done["state"] != "completed" || done["output"] != "action-output" {
			t.Fatalf("job: %v", done)
		}
		logged, _ := os.ReadFile(logPath)
		if !strings.Contains(string(logged), "-e "+tc.command) {
			t.Fatalf("zysh command %q not in log %q", tc.command, logged)
		}
	}
	// Validation failures.
	for name, payload := range map[string]map[string]any{
		"missing key":   {"action": "install", "name": "Pkg", "confirm": "INSTALL Pkg 1.0"},
		"extra key":     {"action": "install", "name": "Pkg", "version": "1.0", "confirm": "INSTALL Pkg 1.0", "x": 1},
		"bad name":      {"action": "install", "name": `Pkg";x`, "version": "1.0", "confirm": "x"},
		"no version":    {"action": "install", "name": "Pkg", "version": "", "confirm": "INSTALL Pkg "},
		"version given": {"action": "enable", "name": "Pkg", "version": "1.0", "confirm": "ENABLE Pkg"},
		"bad action":    {"action": "dance", "name": "Pkg", "version": "", "confirm": "DANCE Pkg"},
		"wrong confirm": {"action": "install", "name": "Pkg", "version": "1.0", "confirm": "yes"},
	} {
		rec := doJSON(t, app, "POST", "/api/zypkg/action", payload)
		if rec.Code != 400 {
			t.Fatalf("%s: expected 400, got %d", name, rec.Code)
		}
	}
	rec := doJSON(t, app, "POST", "/api/zypkg/update-list", map[string]any{
		"confirm": "UPDATE ZYPKG LISTS",
	})
	if rec.Code != 202 {
		t.Fatalf("update-list: %d %s", rec.Code, rec.Body.String())
	}
	done := areaWaitJob(t, app, areaDecodeBody(t, rec)["id"].(string))
	if done["state"] != "completed" {
		t.Fatalf("update-list job: %v", done)
	}
	logged, _ := os.ReadFile(logPath)
	if !strings.Contains(string(logged), "-e zy-pkgs update-list start") {
		t.Fatalf("update-list command: %q", logged)
	}
	rec = doJSON(t, app, "POST", "/api/zypkg/update-list", map[string]any{"confirm": "no"})
	if rec.Code != 400 {
		t.Fatalf("update-list confirm: %d", rec.Code)
	}
}
