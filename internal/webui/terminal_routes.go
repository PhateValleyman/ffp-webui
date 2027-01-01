package webui

// PTY terminal routes mirroring the Python dispatch table and
// terminal_start/read/input/close (ffp-webui lines 1603-1614 and
// 4555-4698). Demo handling follows the dispatch: start/input/close go
// through requireLive, read answers its own demo 423.

import (
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

func (a *App) terminalRoutes() []route {
	return []route{
		{Method: "POST", Path: "/api/terminal/start", Handler: a.handleTerminalStart},
		{Method: "GET", Path: "/api/terminal/read", Handler: a.handleTerminalRead},
		{Method: "POST", Path: "/api/terminal/input", Handler: a.handleTerminalInput},
		{Method: "POST", Path: "/api/terminal/close", Handler: a.handleTerminalClose},
	}
}

// readJSONBody mirrors the Python dispatch error mapping for read_json:
// ValueError -> 400, OverflowError -> 413.
func readJSONBody(w http.ResponseWriter, r *http.Request, limit int64) (map[string]any, bool) {
	req, err := readJSONMap(r, limit)
	if err != nil {
		if errors.Is(err, errTooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
		} else {
			writeError(w, http.StatusBadRequest, err.Error())
		}
		return nil, false
	}
	return req, true
}

// reqValue returns req[key] or the Python-style default when absent.
func reqValue(req map[string]any, key string, fallback any) any {
	if v, ok := req[key]; ok {
		return v
	}
	return fallback
}

func (a *App) handleTerminalStart(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readJSONBody(w, r, 8192)
	if !ok {
		return
	}
	kind, _ := reqValue(req, "kind", "local").(string)
	var serial any
	context := map[string]any{}
	envMap := map[string]string{}
	for _, kv := range fixedEnv() {
		if k, v, found := strings.Cut(kv, "="); found {
			envMap[k] = v
		}
	}
	envMap["TERM"] = "xterm"
	envMap["PS1"] = "ffp-webui$ "
	home := envMap["HOME"]
	cwd := home
	if fi, err := os.Stat(home); err != nil || !fi.IsDir() {
		cwd = "/"
	}
	var argv []string
	switch kind {
	case "local":
		logical, isString := reqValue(req, "cwd", cwd).(string)
		if !isString {
			writeError(w, http.StatusBadRequest, "Invalid NAS terminal working directory: path must be a string")
			return
		}
		logical = path.Clean(logical)
		resolved, _, err := a.securePath(logical, false)
		if err != nil {
			writeError(w, http.StatusBadRequest, "Invalid NAS terminal working directory: "+firstRunes(errorText(err), 300))
			return
		}
		if fi, err := os.Stat(resolved); err != nil || !fi.IsDir() {
			writeError(w, http.StatusBadRequest, "NAS terminal working directory must exist")
			return
		}
		cwd = resolved
		context = map[string]any{"source": "nas", "cwd": logical}
		shell := terminalCommandPath("bash")
		if shell == "" {
			shell = terminalCommandPath("sh")
		}
		if shell == "" {
			writeError(w, http.StatusServiceUnavailable, "No interactive shell was found on the NAS")
			return
		}
		argv = []string{shell, "-i"}
	case "adb":
		serialValue, err := validateAdbSerial(req["serial"])
		if err != nil {
			writeError(w, http.StatusBadRequest, errorText(err))
			return
		}
		remoteCwd, err := validateAdbRemotePath(reqValue(req, "cwd", "/sdcard"))
		if err != nil {
			writeError(w, http.StatusBadRequest, errorText(err))
			return
		}
		adb, err := a.adbRequireDevice(serialValue)
		if err != nil {
			if errors.Is(err, errValueInput) {
				writeError(w, http.StatusBadRequest, errorText(err))
			} else {
				writeError(w, http.StatusServiceUnavailable, errorText(err))
			}
			return
		}
		serial = serialValue
		remoteCommand := "cd " + terminalShlexQuote(remoteCwd) + " && exec ${SHELL:-/system/bin/sh} -i"
		argv = []string{adb, "-s", serialValue, "shell", "-t", remoteCommand}
		context = map[string]any{"source": "adb", "serial": serialValue, "cwd": remoteCwd}
	case "ssh":
		var err error
		argv, context, err = a.prepareSSHTerminal(req, home)
		if err != nil {
			switch {
			case errors.Is(err, errSSHClientMissing):
				writeError(w, http.StatusServiceUnavailable, "SSH client is unavailable")
			case errors.Is(err, errValueInput):
				writeError(w, http.StatusBadRequest, errorText(err))
			default:
				writeError(w, http.StatusServiceUnavailable, "Could not prepare SSH session: "+firstRunes(errorText(err), 300))
			}
			return
		}
	default:
		writeError(w, http.StatusBadRequest, "Terminal kind must be local, adb, or ssh")
		return
	}
	env := make([]string, 0, len(envMap))
	for k, v := range envMap {
		env = append(env, k+"="+v)
	}
	sid, err := a.terminalMgr().start(argv, env, cwd, kind, serial, context)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "Could not start PTY session: "+firstRunes(err.Error(), 300))
		return
	}
	a.audit(r, "terminal_start", kind, "ok")
	writeJSON(w, http.StatusCreated, map[string]any{
		"id": sid, "kind": kind, "serial": serial, "context": context, "offset": 0,
	})
}

var (
	sshRemoteNamePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)
	sshTargetPattern     = regexp.MustCompile(`^(?:[A-Za-z0-9]|\[)[A-Za-z0-9_.:@\-\[\]]{0,254}$`)
	errSSHClientMissing  = errors.New("SSH client is unavailable")
)

// prepareSSHTerminal mirrors the kind == 'ssh' branch of Python
// terminal_start, including the SFTP-remote and SSHFS panel variants.
func (a *App) prepareSSHTerminal(req map[string]any, home string) ([]string, map[string]any, error) {
	remoteRaw := reqValue(req, "remote", "")
	targetRaw := reqValue(req, "target", "")
	remoteCwdRaw := reqValue(req, "cwd", ".")
	remote, remoteIsString := remoteRaw.(string)
	if remoteRaw != nil && !(remoteIsString && remote == "") {
		if !remoteIsString || !sshRemoteNamePattern.MatchString(remote) {
			return nil, nil, valueInputErrorf("Invalid SFTP remote name")
		}
		connection, err := a.sftpConnection(remote)
		if err != nil {
			return nil, nil, err
		}
		panelPath, err := validateSSHRemotePath(remoteCwdRaw)
		if err != nil {
			return nil, nil, err
		}
		relative := strings.TrimPrefix(panelPath, "/")
		var remoteCwd string
		switch {
		case connection.Root != "" && relative != "":
			remoteCwd = path.Clean(path.Join(connection.Root, relative))
		case connection.Root != "":
			remoteCwd = connection.Root
		case relative != "":
			remoteCwd = path.Clean(relative)
		default:
			remoteCwd = "."
		}
		context := map[string]any{"source": "sftp", "remote": remote, "cwd": panelPath}
		return a.sshTerminalArgv(connection.Target, connection.Port, connection.KeyFile, home, remoteCwd, context)
	}
	target, targetIsString := targetRaw.(string)
	if !targetIsString {
		// Python re.fullmatch on a non-string raises TypeError, which the
		// generic except maps to 503.
		return nil, nil, errors.New("expected string or bytes-like object")
	}
	if !sshTargetPattern.MatchString(target) {
		return nil, nil, valueInputErrorf("SSH target must be a host, user@host, or configured alias")
	}
	remoteCwd, err := validateSSHRemotePath(remoteCwdRaw)
	if err != nil {
		return nil, nil, err
	}
	context := map[string]any{"source": "ssh", "target": target, "cwd": remoteCwd}
	if panelSource, _ := req["panel_source"].(string); panelSource == "sshfs" {
		mountpointRaw, _ := reqValue(req, "mountpoint", "").(string)
		panelPathRaw, _ := reqValue(req, "panel_path", "").(string)
		mountpoint, _, err := a.securePath(mountpointRaw, false)
		if err != nil {
			return nil, nil, classifySecurePathError(err)
		}
		panelPath, _, err := a.securePath(panelPathRaw, false)
		if err != nil {
			return nil, nil, classifySecurePathError(err)
		}
		logicalMount := path.Clean(mountpointRaw)
		logicalPanel := path.Clean(panelPathRaw)
		managed := false
		for _, item := range terminalReadSSHFSmounts() {
			if item.manageable && path.Clean(item.mountpoint) == logicalMount {
				managed = true
				break
			}
		}
		if !managed || !isDirPath(mountpoint) ||
			!(logicalPanel == logicalMount || strings.HasPrefix(logicalPanel, strings.TrimSuffix(logicalMount, "/")+"/")) ||
			!isDirPath(panelPath) {
			return nil, nil, valueInputErrorf("SSHFS source is not an active managed mount directory")
		}
		context = map[string]any{
			"source": "sshfs", "target": target, "cwd": remoteCwd,
			"mountpoint": logicalMount, "path": logicalPanel,
		}
	}
	return a.sshTerminalArgv(target, 0, "", home, remoteCwd, context)
}

// classifySecurePathError mirrors Python: secure_path ValueError -> 400,
// OSError (missing component) -> generic 503 in the SSH branch.
func classifySecurePathError(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return valueInputErrorf("%s", err.Error())
}

func isDirPath(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

func (a *App) sshTerminalArgv(target string, port int, identityFile, home, remoteCwd string, context map[string]any) ([]string, map[string]any, error) {
	ssh := terminalCommandPath("ssh")
	if ssh == "" {
		return nil, nil, errSSHClientMissing
	}
	argv := []string{ssh, "-tt", "-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=30"}
	if fi, err := os.Stat(terminalSSHConfigPath); err == nil && fi.Mode().IsRegular() {
		argv = append(argv, "-F", terminalSSHConfigPath)
	}
	if port != 0 {
		argv = append(argv, "-p", strconv.Itoa(port))
	}
	if identityFile != "" {
		keyPath := identityFile
		if strings.HasPrefix(keyPath, "~/") {
			keyPath = filepath.Join(home, keyPath[2:])
		} else if !filepath.IsAbs(keyPath) {
			keyPath = filepath.Join(home, keyPath)
		}
		resolved, _, err := a.securePath(keyPath, false)
		if err != nil {
			return nil, nil, classifySecurePathError(err)
		}
		fi, err := os.Lstat(resolved)
		if err != nil {
			return nil, nil, err
		}
		if !fi.Mode().IsRegular() {
			return nil, nil, valueInputErrorf("Configured SSH identity is not a regular file")
		}
		argv = append(argv, "-i", resolved)
	}
	argv = append(argv, target, "cd "+terminalShlexQuote(remoteCwd)+" && exec sh -i")
	return argv, context, nil
}

func (a *App) handleTerminalRead(w http.ResponseWriter, r *http.Request) {
	if a.cfg.DemoMode {
		writeError(w, http.StatusLocked, "Terminal sessions are disabled in demo mode")
		return
	}
	sid := queryOne(r, "id", "")
	offset, err := parseTerminalOffset(queryOne(r, "offset", "0"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid terminal offset")
		return
	}
	session, err := a.terminalMgr().get(sid)
	if err != nil {
		writeError(w, http.StatusBadRequest, errorText(err))
		return
	}
	result, err := session.read(offset)
	if err != nil {
		writeError(w, http.StatusInternalServerError, firstRunes(err.Error(), 300))
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// parseTerminalOffset mirrors Python offset_text.isdigit() plus int(),
// clamping absurd magnitudes instead of overflowing.
func parseTerminalOffset(text string) (int64, error) {
	if text == "" {
		return 0, errors.New("invalid terminal offset")
	}
	for _, c := range text {
		if c < '0' || c > '9' {
			return 0, errors.New("invalid terminal offset")
		}
	}
	if len(text) > 18 {
		return int64(^uint64(0) >> 1), nil
	}
	return strconv.ParseInt(text, 10, 64)
}

func (a *App) handleTerminalInput(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readJSONBody(w, r, 8192)
	if !ok {
		return
	}
	sid, sidIsString := reqValue(req, "id", "").(string)
	if !sidIsString {
		writeError(w, http.StatusConflict, "unhashable terminal session id")
		return
	}
	session, err := a.terminalMgr().get(sid)
	if err != nil {
		writeError(w, http.StatusBadRequest, errorText(err))
		return
	}
	data, dataIsString := reqValue(req, "data", "").(string)
	if !dataIsString {
		writeError(w, http.StatusBadRequest, "Terminal input must be up to 4096 characters and contain no NUL")
		return
	}
	if err := session.write(data); err != nil {
		if errors.Is(err, errValueInput) {
			writeError(w, http.StatusBadRequest, errorText(err))
		} else {
			writeError(w, http.StatusConflict, firstRunes(err.Error(), 300))
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

var terminalIDPattern = regexp.MustCompile(`^[a-f0-9]{32}$`)

func (a *App) handleTerminalClose(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readJSONBody(w, r, 4096)
	if !ok {
		return
	}
	sid, _ := reqValue(req, "id", "").(string)
	if !terminalIDPattern.MatchString(sid) {
		writeError(w, http.StatusBadRequest, "Invalid terminal session ID")
		return
	}
	closed := a.terminalMgr().close(sid)
	result := "already-closed"
	if closed {
		result = "ok"
	}
	a.audit(r, "terminal_close", sid[:8], result)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "closed": closed})
}
