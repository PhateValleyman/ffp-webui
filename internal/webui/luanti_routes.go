package webui

// Luanti HTTP handlers, mirroring the Python handler methods and dispatch:
// same routes, JSON limits, confirmation phrases, audit actions and error
// status mapping.

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
)

func (a *App) luantiRoutes() []route {
	return []route{
		{Method: "GET", Path: "/api/luanti", Handler: a.handleLuantiSnapshot},
		{Method: "GET", Path: "/api/luanti/log", Handler: a.handleLuantiLog},
		{Method: "GET", Path: "/api/luanti/readme", Handler: a.handleLuantiReadme},
		{Method: "GET", Path: "/api/luanti/players", Handler: a.handleLuantiPlayers},
		{Method: "GET", Path: "/api/luanti/backup", Handler: a.handleLuantiBackupDownload},
		{Method: "GET", Path: "/api/luanti/backups", Handler: a.handleLuantiBackups},
		{Method: "POST", Path: "/api/luanti/paths", Handler: a.handleLuantiPathsSave},
		{Method: "POST", Path: "/api/luanti/config", Handler: a.handleLuantiConfigSave},
		{Method: "POST", Path: "/api/luanti/action", Handler: a.handleLuantiAction},
		{Method: "POST", Path: "/api/luanti/world", Handler: a.handleLuantiWorldAction},
		{Method: "POST", Path: "/api/luanti/mod", Handler: a.handleLuantiModAction},
		{Method: "POST", Path: "/api/luanti/player", Handler: a.handleLuantiPlayerAction},
		{Method: "POST", Path: "/api/luanti/permissions", Handler: a.handleLuantiPrepareOwner},
		{Method: "POST", Path: "/api/luanti/item/upload", Handler: a.handleLuantiItemUpload},
		{Method: "POST", Path: "/api/luanti/item/backup", Handler: a.handleLuantiItemBackup},
		{Method: "POST", Path: "/api/luanti/item/delete", Handler: a.handleLuantiItemDelete},
	}
}

// luantiManager returns the shared manager, created lazily like the Python
// Backend constructor but through the per-area state slot.
func (a *App) luantiManager() *luantiManager {
	return a.getState("luanti", func() any {
		manager := newLuantiManager(a.cfg.StateDir, luantiPreferencesPath, a.cfg.DemoMode)
		manager.backupFn = func(path, label string) error {
			// Mirror Python Backend.backup(): size limit is a ValueError.
			fi, err := os.Lstat(path)
			if err != nil {
				return luantiOSError(err)
			}
			if !fi.Mode().IsRegular() || fi.Size() > a.cfg.MaxPackageBytes {
				return lValue("backup source is not a permitted regular file")
			}
			if _, err := a.backupFile(path, label); err != nil {
				return luantiOSError(err)
			}
			return nil
		}
		return manager
	}).(*luantiManager)
}

// luantiWriteError mirrors Python _luanti_error(). Oversized bodies raise
// OverflowError in Python, which falls through to the generic 500.
func luantiWriteError(w http.ResponseWriter, err error) {
	var le *luantiErr
	if errors.As(err, &le) {
		writeError(w, le.status, truncateRunes(le.msg, 500))
		return
	}
	writeError(w, http.StatusInternalServerError, "Luanti operation failed safely")
}

func luantiReadJSON(w http.ResponseWriter, r *http.Request, limit int64) (map[string]any, bool) {
	data, err := readJSONMap(r, limit)
	if err != nil {
		if errors.Is(err, errTooLarge) {
			luantiWriteError(w, err)
		} else {
			writeError(w, http.StatusBadRequest, truncateRunes(err.Error(), 500))
		}
		return nil, false
	}
	return data, true
}

// pyStr formats a JSON value the way Python %s would in confirm phrases.
func pyStr(value any) string {
	switch v := value.(type) {
	case nil:
		return "None"
	case bool:
		if v {
			return "True"
		}
		return "False"
	case string:
		return v
	default:
		return fmt.Sprintf("%v", v)
	}
}

func (a *App) handleLuantiSnapshot(w http.ResponseWriter, r *http.Request) {
	snapshot, err := a.luantiManager().snapshot()
	if err != nil {
		luantiWriteError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, snapshot)
}

func (a *App) handleLuantiLog(w http.ResponseWriter, r *http.Request) {
	data := []byte(a.luantiManager().logTail())
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (a *App) handleLuantiReadme(w http.ResponseWriter, r *http.Request) {
	result, err := a.luantiManager().readReadme(queryOne(r, "kind", ""), queryOne(r, "name", ""))
	if err != nil {
		luantiWriteError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (a *App) handleLuantiPlayers(w http.ResponseWriter, r *http.Request) {
	if a.cfg.DemoMode {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false, "demo": true, "backend": "", "players": []any{},
			"note": "Ukázkový režim nečte ani nemění databázi hráčů.",
		})
		return
	}
	result, err := a.luantiManager().playerList()
	if err != nil {
		luantiWriteError(w, err)
		return
	}
	result["demo"] = false
	writeJSON(w, http.StatusOK, result)
}

func (a *App) handleLuantiBackupDownload(w http.ResponseWriter, r *http.Request) {
	name := queryOne(r, "name", "")
	path, err := a.luantiManager().backupPath(name)
	if err != nil {
		luantiWriteError(w, err)
		return
	}
	fi, err := os.Stat(path)
	if err != nil {
		luantiWriteError(w, luantiOSError(err))
		return
	}
	f, err := os.Open(path)
	if err != nil {
		luantiWriteError(w, luantiOSError(err))
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, f)
}

func (a *App) handleLuantiBackups(w http.ResponseWriter, r *http.Request) {
	backups, err := a.luantiManager().listBackups()
	if err != nil {
		luantiWriteError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"backups": backups, "demo": a.cfg.DemoMode})
}

func (a *App) handleLuantiPathsSave(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	manager := a.luantiManager()
	data, ok := luantiReadJSON(w, r, 16384)
	if !ok {
		a.audit(r, "luanti-paths-save", "paths", "failed")
		return
	}
	if manager.isRunning() {
		writeError(w, http.StatusConflict, "Stop the Luanti server before changing paths")
		return
	}
	paths, isMap := data["paths"].(map[string]any)
	if !isMap || len(paths) == 0 {
		writeError(w, http.StatusBadRequest, "Path-only settings must contain Luanti paths, without account or world selection")
		return
	}
	for key := range paths {
		found := false
		for _, field := range luantiPathFields {
			if key == field {
				found = true
			}
		}
		if !found {
			writeError(w, http.StatusBadRequest, "Path-only settings must contain Luanti paths, without account or world selection")
			return
		}
	}
	result, err := manager.updatePathsOnly(paths)
	if err != nil {
		a.audit(r, "luanti-paths-save", "paths", "failed")
		luantiWriteError(w, err)
		return
	}
	a.audit(r, "luanti-paths-save", "paths", "success")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "paths": result})
}

func (a *App) handleLuantiConfigSave(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	manager := a.luantiManager()
	data, ok := luantiReadJSON(w, r, 3<<20)
	if !ok {
		return
	}
	if manager.isRunning() {
		writeError(w, http.StatusConflict, "Stop the Luanti server before changing paths or configuration")
		return
	}
	if paths, present := data["paths"]; present && luantiTruthy(paths) {
		pathsMap, isMap := paths.(map[string]any)
		if !isMap {
			luantiWriteError(w, lValue("Path settings object is required"))
			return
		}
		if _, err := manager.updatePaths(pathsMap); err != nil {
			luantiWriteError(w, err)
			return
		}
	}
	result, err := manager.saveConfig(data["content"], data["port"], data["bind_address"])
	if err != nil {
		luantiWriteError(w, err)
		return
	}
	a.audit(r, "luanti-config-save", result["path"].(string), "success")
	manager.mu.Lock()
	paths := manager.prefs.toMap()
	manager.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": result, "paths": paths})
}

func (a *App) handleLuantiAction(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	manager := a.luantiManager()
	data, ok := luantiReadJSON(w, r, 16384)
	if !ok {
		a.audit(r, "luanti-action", "server", "failed")
		return
	}
	action, _ := data["action"].(string)
	phrases := map[string]string{
		"start":   "START LUANTI",
		"stop":    "STOP LUANTI",
		"restart": "RESTART LUANTI",
	}
	phrase, known := phrases[action]
	if !known || data["confirm"] != phrase {
		writeError(w, http.StatusBadRequest, "An exact Luanti server confirmation is required")
		return
	}
	var result map[string]any
	var err error
	switch action {
	case "start":
		result, err = manager.start()
	case "stop":
		result, err = manager.stop()
	case "restart":
		result, err = manager.restart()
	}
	if err != nil {
		a.audit(r, "luanti-action", "server", "failed")
		luantiWriteError(w, err)
		return
	}
	a.audit(r, "luanti-"+action, "server", "success")
	status, err := manager.status()
	if err != nil {
		luantiWriteError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": result, "status": status})
}

func (a *App) handleLuantiWorldAction(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	manager := a.luantiManager()
	data, ok := luantiReadJSON(w, r, 16384)
	if !ok {
		a.audit(r, "luanti-world-action", "world", "failed")
		return
	}
	action, _ := data["action"].(string)
	var result map[string]any
	var err error
	switch action {
	case "create":
		result, err = manager.createWorld(data["name"], data["gameid"])
	case "select":
		if manager.isRunning() {
			writeError(w, http.StatusConflict, "Stop the Luanti server before changing its selected world")
			return
		}
		name := data["name"]
		if name == nil {
			if _, present := data["name"]; !present {
				name = ""
			}
		}
		if luantiTruthy(name) {
			nameStr, _ := name.(string)
			manager.mu.Lock()
			_, err = manager.itemPathLocked("worlds", nameStr, true)
			manager.mu.Unlock()
			if err != nil {
				break
			}
		}
		if _, err = manager.updatePaths(map[string]any{"selected_world": name}); err == nil {
			result = map[string]any{"selected_world": name}
		}
	case "game":
		result, err = manager.setWorldGame(data["world"], data["gameid"])
	case "prepare-owner":
		result, err = manager.prepareSelectedWorld()
	default:
		writeError(w, http.StatusBadRequest, "Unknown Luanti world action")
		return
	}
	if err != nil {
		a.audit(r, "luanti-world-action", "world", "failed")
		luantiWriteError(w, err)
		return
	}
	target := "selection"
	if value, ok := result["name"].(string); ok && value != "" {
		target = value
	} else if value, ok := result["world"].(string); ok && value != "" {
		target = value
	}
	a.audit(r, "luanti-world-"+action, target, "success")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": result})
}

func (a *App) handleLuantiModAction(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	data, ok := luantiReadJSON(w, r, 16384)
	if !ok {
		a.audit(r, "luanti-mod-toggle", "mod", "failed")
		return
	}
	result, err := a.luantiManager().toggleMod(data["name"], data["enabled"])
	if err != nil {
		a.audit(r, "luanti-mod-toggle", "mod", "failed")
		luantiWriteError(w, err)
		return
	}
	a.audit(r, "luanti-mod-toggle", result["name"].(string), "success")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": result})
}

func (a *App) handleLuantiPlayerAction(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	data, ok := luantiReadJSON(w, r, 16384)
	if !ok {
		a.audit(r, "luanti-player-action", "player", "failed")
		return
	}
	action, _ := data["action"].(string)
	name := data["name"]
	var result map[string]any
	var err error
	switch action {
	case "add":
		if data["confirm"] != "CREATE PLAYER "+pyStr(name)+" WITHOUT PASSWORD" {
			writeError(w, http.StatusBadRequest, "Confirm that the new account will have no password")
			return
		}
		result, err = a.luantiManager().playerAdd(name)
	case "delete":
		if data["confirm"] != "DELETE PLAYER "+pyStr(name) {
			writeError(w, http.StatusBadRequest, "An exact player deletion confirmation is required")
			return
		}
		result, err = a.luantiManager().playerDelete(name)
	default:
		writeError(w, http.StatusBadRequest, "Unknown Luanti player action")
		return
	}
	if err != nil {
		a.audit(r, "luanti-player-action", "player", "failed")
		luantiWriteError(w, err)
		return
	}
	a.audit(r, "luanti-player-"+action, pyStr(name), "success")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": result})
}

func (a *App) handleLuantiPrepareOwner(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	manager := a.luantiManager()
	data, ok := luantiReadJSON(w, r, 16384)
	if !ok {
		return
	}
	manager.mu.Lock()
	selected := manager.prefs.SelectedWorld
	manager.mu.Unlock()
	if data["confirm"] != "PREPARE WORLD OWNER "+selected {
		writeError(w, http.StatusBadRequest, "An exact ownership-change confirmation is required")
		return
	}
	result, err := manager.prepareSelectedWorld()
	if err != nil {
		luantiWriteError(w, err)
		return
	}
	a.audit(r, "luanti-world-owner", selected, "success")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": result})
}

func (a *App) handleLuantiItemUpload(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	manager := a.luantiManager()
	category := queryOne(r, "kind", "")
	name := queryOne(r, "name", "")
	uploadDir := filepath.Join(manager.luantiState(), "uploads")
	archivePath := filepath.Join(uploadDir, randomID()+randomID()[:8]+".upload")
	defer os.Remove(archivePath)
	if err := os.MkdirAll(uploadDir, 0700); err != nil {
		a.audit(r, "luanti-import", category+"/"+name, "failed")
		luantiWriteError(w, luantiOSError(err))
		return
	}
	limit := a.cfg.MaxUploadBytes
	if limit > luantiMaxArchiveBytes {
		limit = luantiMaxArchiveBytes
	}
	if _, err := a.streamUpload(r, archivePath, limit); err != nil {
		a.audit(r, "luanti-import", category+"/"+name, "failed")
		switch {
		case errors.Is(err, errTooLarge):
			luantiWriteError(w, err)
		case err.Error() == "Upload body must use application/octet-stream" ||
			err.Error() == "Content-Length is required" ||
			err.Error() == "empty uploads are not accepted" ||
			err.Error() == "incomplete upload body":
			luantiWriteError(w, lValue("%s", err.Error()))
		default:
			luantiWriteError(w, luantiOSError(err))
		}
		return
	}
	result, err := manager.importArchive(category, name, archivePath)
	if err != nil {
		a.audit(r, "luanti-import", category+"/"+name, "failed")
		luantiWriteError(w, err)
		return
	}
	a.audit(r, "luanti-import", category+"/"+name, "success")
	writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "result": result})
}

func (a *App) handleLuantiItemBackup(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	data, ok := luantiReadJSON(w, r, 16384)
	if !ok {
		return
	}
	result, err := a.luantiManager().backupItem(data["kind"], data["name"])
	if err != nil {
		luantiWriteError(w, err)
		return
	}
	a.audit(r, "luanti-backup", pyStr(data["kind"])+"/"+pyStr(data["name"]), "success")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": result})
}

func (a *App) handleLuantiItemDelete(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	data, ok := luantiReadJSON(w, r, 16384)
	if !ok {
		return
	}
	category, name := data["kind"], data["name"]
	if data["confirm"] != "DELETE "+pyStr(category)+" "+pyStr(name) {
		writeError(w, http.StatusBadRequest, "An exact Luanti deletion confirmation is required")
		return
	}
	result, err := a.luantiManager().deleteItem(category, name)
	if err != nil {
		luantiWriteError(w, err)
		return
	}
	a.audit(r, "luanti-delete", pyStr(category)+"/"+pyStr(name), "success")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": result})
}
