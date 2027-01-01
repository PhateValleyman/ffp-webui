package webui

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// zyshCommand resolves the ZyXEL shell; tests replace it with a fake.
// Commands passed to zysh -e come only from the fixed whitelist below,
// mirroring the Python zypkg handlers.
var zyshCommand = commandPath

var (
	zypkgNamePattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)
	zypkgVersionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)
	zypkgGroupPattern   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,31}$`)
)

func zypkgCLI(command string, timeout time.Duration) (string, error) {
	zysh := zyshCommand("zysh")
	if zysh == "" {
		return "", fmt.Errorf("zysh is unavailable; Zypkg cannot be queried")
	}
	return runFixed([]string{zysh, "-e", command}, timeout)
}

// handleZypkgQuery mirrors Python zypkg_query().
func (a *App) handleZypkgQuery(w http.ResponseWriter, r *http.Request) {
	params := r.URL.Query()
	viewValues, hasView := params["view"]
	extra := false
	for key := range params {
		if key != "view" && key != "name" && key != "group" {
			extra = true
		}
	}
	if !hasView || len(viewValues) != 1 || extra {
		writeError(w, http.StatusBadRequest, "Provide one supported Zypkg query view")
		return
	}
	view := viewValues[0]
	commands := map[string]string{
		"all":       "zy-pkgs query all",
		"newver":    "zy-pkgs query newver",
		"status":    "zy-pkgs query status",
		"built-in":  "zy-pkgs query built-in",
		"freespace": "zy-pkgs query freespace",
		"progress":  "zy-pkgs update-list showProgress",
	}
	var command string
	if view == "package" || view == "group" {
		field := "name"
		pattern := zypkgNamePattern
		if view == "group" {
			field = "group"
			pattern = zypkgGroupPattern
		}
		values := params[field]
		remaining := 0
		for key := range params {
			if key != "view" && key != field {
				remaining++
			}
		}
		if remaining != 0 || len(values) != 1 {
			writeError(w, http.StatusBadRequest, "Provide exactly one Zypkg package or group name")
			return
		}
		if !pattern.MatchString(values[0]) {
			writeError(w, http.StatusBadRequest, "Invalid Zypkg package or group name")
			return
		}
		if view == "package" {
			command = fmt.Sprintf("zy-pkgs query %q", values[0])
		} else {
			command = fmt.Sprintf("zy-pkgs query group %q", values[0])
		}
	} else {
		if len(params) != 1 {
			writeError(w, http.StatusBadRequest, "Unsupported Zypkg query view")
			return
		}
		fixed, ok := commands[view]
		if !ok {
			writeError(w, http.StatusBadRequest, "Unsupported Zypkg query view")
			return
		}
		command = fixed
	}
	if a.cfg.DemoMode {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false, "demo": true, "view": view,
			"command": command, "output": "",
			"error": "Demo mode does not query NAS packages.",
		})
		return
	}
	output, err := zypkgCLI(command, 45*time.Second)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false, "demo": false, "view": view,
			"command": command, "output": "", "error": truncateChars(err.Error(), 500),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"available": true, "demo": false, "view": view,
		"command": command, "output": output, "error": "",
	})
}

// handleZypkgAction mirrors Python zypkg_action().
// requireLive is applied by the route wrapper, like the Python dispatch.
func (a *App) handleZypkgAction(w http.ResponseWriter, r *http.Request) {
	req, ok := readReqJSON(w, r, 4096)
	if !ok {
		return
	}
	if !exactKeys(req, "action", "name", "version", "confirm") {
		writeError(w, http.StatusBadRequest, "Zypkg action requires action, name, version, and confirm")
		return
	}
	action := reqString(req, "action", "")
	name, nameOK := strField(req, "name")
	version, versionOK := strField(req, "version")
	if !nameOK || !zypkgNamePattern.MatchString(name) {
		writeError(w, http.StatusBadRequest, "Invalid Zypkg package name")
		return
	}
	if !versionOK {
		writeError(w, http.StatusBadRequest, "Invalid Zypkg package version")
		return
	}
	var expected, command string
	switch action {
	case "install", "uninstall":
		if !zypkgVersionPattern.MatchString(version) {
			writeError(w, http.StatusBadRequest, "Install and uninstall require a safe package version")
			return
		}
		expected = fmt.Sprintf("%s %s %s", strings.ToUpper(action), name, version)
		if action == "install" {
			command = fmt.Sprintf("zy-pkgs install %q %s", name, version)
		} else {
			command = fmt.Sprintf("zy-pkgs uninstall %q %q", name, version)
		}
	case "update", "enable", "disable":
		if version != "" {
			writeError(w, http.StatusBadRequest, "This Zypkg action does not accept a package version")
			return
		}
		expected = fmt.Sprintf("%s %s", strings.ToUpper(action), name)
		command = fmt.Sprintf("zy-pkgs %s %q", action, name)
	default:
		writeError(w, http.StatusBadRequest, "Unsupported Zypkg action")
		return
	}
	if reqString(req, "confirm", "") != expected {
		writeError(w, http.StatusBadRequest, "Exact Zypkg action confirmation required")
		return
	}
	job, err := a.jobs.start("zy-pkgs "+action+" "+name, func() (string, error) {
		return zypkgCLI(command, a.operationTimeout())
	})
	if err != nil {
		writeError(w, http.StatusConflict, truncateChars(err.Error(), 300))
		return
	}
	a.audit(r, "zypkg_"+action, name, "started")
	writeJSON(w, http.StatusAccepted, job)
}

// handleZypkgUpdateList mirrors Python zypkg_update_list().
// requireLive is applied by the route wrapper, like the Python dispatch.
func (a *App) handleZypkgUpdateList(w http.ResponseWriter, r *http.Request) {
	req, ok := readReqJSON(w, r, 4096)
	if !ok {
		return
	}
	if !exactKeys(req, "confirm") || reqString(req, "confirm", "") != "UPDATE ZYPKG LISTS" {
		writeError(w, http.StatusBadRequest, "Exact Zypkg list-update confirmation required")
		return
	}
	job, err := a.jobs.start("zy-pkgs update-list start", func() (string, error) {
		return zypkgCLI("zy-pkgs update-list start", a.operationTimeout())
	})
	if err != nil {
		writeError(w, http.StatusConflict, truncateChars(err.Error(), 300))
		return
	}
	a.audit(r, "zypkg_update_list", "repository indexes", "started")
	writeJSON(w, http.StatusAccepted, job)
}

func exactKeys(obj map[string]any, keys ...string) bool {
	if len(obj) != len(keys) {
		return false
	}
	for _, key := range keys {
		if _, ok := obj[key]; !ok {
			return false
		}
	}
	return true
}

// requireLiveHandler wraps a handler with the demo-mode lock, mirroring
// the Python dispatch applying require_live before these routes.
func (a *App) requireLiveHandler(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.requireLive(w) {
			return
		}
		next(w, r)
	}
}
