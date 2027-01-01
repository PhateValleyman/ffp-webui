package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Fixed target paths and binaries. They are variables so tests can point
// them at fixtures and fake binaries under t.TempDir without touching the
// production defaults, which mirror the Python backend constants.
var (
	ffpStartDir   = "/ffp/start"
	envFilePath   = "/ffp/etc/ffp-webui/environment"
	shBinary      = "/bin/sh"
	envLoginBash  = "/ffp/bin/bash"
	envLoginPy    = "/ffp/opt/python-3.13-static/bin/python3.13"
	procVersion   = "/proc/version"
	procCPUInfo   = "/proc/cpuinfo"
	procUptime    = "/proc/uptime"
	procMeminfo   = "/proc/meminfo"
	procIfInet6   = "/proc/net/if_inet6"
	systemDisks   = []string{"/", "/ffp"}
	commandLookup = commandPath
)

var envKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)

// reqString returns a string field, its presence and whether the type is
// usable. Python dict.get defaults are applied by callers.
func reqStringField(obj map[string]any, key string) (value string, present, isString bool) {
	raw, present := obj[key]
	if !present {
		return "", false, false
	}
	value, isString = raw.(string)
	return value, true, isString
}

func confirmEquals(obj map[string]any, phrase string) bool {
	value, ok := obj["confirm"].(string)
	return ok && value == phrase
}

// pyInt mirrors Python int(value) for JSON values: integral and fractional
// numbers (truncated), decimal strings, but never booleans.
func pyInt(raw any) (int64, bool) {
	switch v := raw.(type) {
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return n, true
		}
		if f, err := v.Float64(); err == nil {
			return int64(f), true
		}
		return 0, false
	case string:
		text := strings.TrimSpace(v)
		if text == "" {
			return 0, false
		}
		n, err := strconv.ParseInt(text, 10, 64)
		return n, err == nil
	default:
		return 0, false
	}
}

func regularExecutable(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0111 != 0
}

func regularFile(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.Mode().IsRegular()
}

// secureLogicalPath adapts the shared securePath (which mirrors Python
// Backend.secure_path, including the /ffp symlink alias) to a single value.
func (a *App) secureLogicalPath(raw string, allowMissingFinal bool) (string, error) {
	// Logical /ffp paths (SSHFS mountpoints, root profiles) resolve through
	// the physical ffpRoot; in production both are "/ffp" and securePath
	// preserves the symlink alias itself.
	if ffpRoot != "/ffp" && (raw == "/ffp" || strings.HasPrefix(raw, "/ffp/")) {
		raw = filepath.Join(ffpRoot, strings.TrimPrefix(strings.TrimPrefix(raw, "/ffp"), "/"))
	}
	path, _, err := a.securePath(raw, allowMissingFinal)
	return path, err
}

// runCaptureLimitedEnv is runCaptureLimited with a caller-supplied
// environment, mirroring Python run_capture_limited(env=...).
func runCaptureLimitedEnv(argv []string, timeout time.Duration, limit int, env []string, discardStderr bool) ([]byte, error) {
	if len(argv) == 0 {
		return nil, fmt.Errorf("empty command")
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = env
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}
	var out bytes.Buffer
	cmd.Stdout = &limitedWriter{buf: &out, limit: limit}
	if discardStderr {
		cmd.Stderr = io.Discard
	} else {
		cmd.Stderr = cmd.Stdout
	}
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		return nil, fmt.Errorf("command timed out")
	}
	if out.Len() > limit {
		return nil, fmt.Errorf("command output exceeded the configured limit")
	}
	if err != nil {
		return nil, fmt.Errorf("command failed: %s", lastChars(string(out.Bytes()), 1200))
	}
	return out.Bytes(), nil
}

// localIPAddresses mirrors Python local_ip_addresses(): interface IPv4
// addresses first, then IPv6 from /proc/net/if_inet6, never DNS.
func localIPAddresses() []string {
	addresses := []string{}
	seen := map[string]bool{}
	if ifaces, err := net.Interfaces(); err == nil {
		for _, iface := range ifaces {
			addrs, err := iface.Addrs()
			if err != nil {
				continue
			}
			for _, addr := range addrs {
				var ip net.IP
				switch v := addr.(type) {
				case *net.IPNet:
					ip = v.IP
				case *net.IPAddr:
					ip = v.IP
				}
				if ip == nil || ip.To4() == nil {
					continue
				}
				value := ip.String()
				if value == "0.0.0.0" || value == "127.0.0.1" || seen[value] {
					continue
				}
				seen[value] = true
				addresses = append(addresses, value)
			}
		}
	}
	if data, err := os.ReadFile(procIfInet6); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 6 || len(fields[0]) != 32 {
				continue
			}
			raw := make([]byte, 16)
			ok := true
			for i := 0; i < 16; i++ {
				n, err := strconv.ParseUint(fields[0][i*2:i*2+2], 16, 8)
				if err != nil {
					ok = false
					break
				}
				raw[i] = byte(n)
			}
			if !ok {
				continue
			}
			ip := net.IP(raw)
			value := ip.String()
			if ip.IsLoopback() || ip.IsUnspecified() || seen[value] {
				continue
			}
			seen[value] = true
			addresses = append(addresses, value)
		}
	}
	return addresses
}

func (a *App) handleSystem(w http.ResponseWriter, r *http.Request) {
	if a.cfg.DemoMode {
		writeJSON(w, http.StatusOK, map[string]any{
			"hostname": "NSA320 (demo)", "kernel": "not verified",
			"arch": "ARMv5TE profile (not verified)", "uptime": "demo",
			"memory":  map[string]string{"total": "not verified", "free": "—"},
			"storage": []map[string]string{{"path": "/ffp", "total": "—", "used": "—", "free": "—"}},
			"ips":     []string{"192.168.1.20 (requested, unverified)"}, "demo": true,
		})
		return
	}
	data := map[string]any{
		"hostname": "", "kernel": "", "arch": "", "uptime": "",
		"memory": map[string]string{}, "storage": []map[string]string{},
		"ips": []string{}, "demo": false,
	}
	if hostname, err := os.Hostname(); err == nil {
		data["hostname"] = hostname
	}
	if b, err := os.ReadFile(procVersion); err == nil {
		data["kernel"] = strings.TrimSpace(string(b))
	}
	if b, err := os.ReadFile(procCPUInfo); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			lower := strings.ToLower(line)
			if strings.Contains(line, ":") && (strings.HasPrefix(lower, "model name") ||
				strings.HasPrefix(lower, "processor") || strings.HasPrefix(lower, "cpu architecture")) {
				data["arch"] = strings.TrimSpace(strings.SplitN(line, ":", 2)[1])
				break
			}
		}
	}
	if b, err := os.ReadFile(procUptime); err == nil {
		fields := strings.Fields(string(b))
		if len(fields) > 0 {
			if seconds, err := strconv.ParseFloat(fields[0], 64); err == nil {
				// Python formats gmtime(seconds) with %d days, so the day
				// field is the calendar day of the epoch plus uptime.
				t := time.Unix(int64(seconds), 0).UTC()
				data["uptime"] = fmt.Sprintf("%02d days %02d:%02d:%02d", t.Day(), t.Hour(), t.Minute(), t.Second())
			}
		}
	}
	if b, err := os.ReadFile(procMeminfo); err == nil {
		memory := data["memory"].(map[string]string)
		for _, line := range strings.Split(string(b), "\n") {
			bits := strings.Fields(line)
			if len(bits) >= 3 && strings.HasSuffix(bits[0], ":") {
				memory[strings.TrimSuffix(bits[0], ":")] = bits[1] + " " + bits[2]
			}
		}
	}
	data["ips"] = localIPAddresses()
	storage := []map[string]string{}
	for _, disk := range systemDisks {
		var st syscall.Statfs_t
		if err := syscall.Statfs(disk, &st); err != nil {
			continue
		}
		total := st.Blocks * uint64(st.Bsize)
		free := st.Bavail * uint64(st.Bsize)
		storage = append(storage, map[string]string{
			"path": disk, "total": strconv.FormatUint(total, 10),
			"used": strconv.FormatUint(total-free, 10), "free": strconv.FormatUint(free, 10),
		})
	}
	data["storage"] = storage
	writeJSON(w, http.StatusOK, data)
}

func (a *App) handleServices(w http.ResponseWriter, r *http.Request) {
	if a.cfg.DemoMode {
		writeJSON(w, http.StatusOK, []map[string]any{
			{"name": "sshd.sh", "enabled": true, "status": "unknown (demo)", "script": "/ffp/start/sshd.sh"},
			{"name": "lighttpd.sh", "enabled": false, "status": "unknown (demo)", "script": "/ffp/start/lighttpd.sh"},
		})
		return
	}
	out := ""
	if ps := commandLookup("ps"); ps != "" {
		if text, err := runFixed([]string{ps}, 3*time.Second); err == nil {
			out = strings.ToLower(text)
		}
	}
	result := []map[string]any{}
	entries, err := os.ReadDir(ffpStartDir)
	if err != nil {
		writeJSON(w, http.StatusOK, result)
		return
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	for _, name := range names {
		if !strings.HasSuffix(name, ".sh") || name == "ffp-webui.sh" || !allowedName(name) {
			continue
		}
		path := filepath.Join(ffpStartDir, name)
		fi, err := os.Lstat(path)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		enabled := fi.Mode().Perm()&0111 != 0
		base := strings.ToLower(strings.TrimSuffix(name, ".sh"))
		running := strings.Contains(out, "/"+base) || strings.Contains(out, " "+base+" ")
		status := "disabled"
		if running {
			status = "running"
		} else if enabled {
			status = "not detected"
		}
		result = append(result, map[string]any{
			"name": name, "enabled": enabled, "status": status, "script": path,
		})
	}
	writeJSON(w, http.StatusOK, result)
}

func (a *App) handleServiceAction(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readReqJSON(w, r, 4096)
	if !ok {
		return
	}
	name, _, nameIsString := reqStringField(req, "name")
	action, _, _ := reqStringField(req, "action")
	if !nameIsString || !allowedName(name) || !strings.HasSuffix(name, ".sh") || name == "ffp-webui.sh" {
		writeError(w, http.StatusBadRequest, "Invalid or protected service script")
		return
	}
	path := filepath.Join(ffpStartDir, name)
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		writeError(w, http.StatusNotFound, "Service script not found")
		return
	}
	confirmAction := action
	if action == "kill" {
		confirmAction = "stop"
	}
	switch action {
	case "start", "stop", "kill", "restart":
		phrase := strings.ToUpper(action) + " " + name
		if action == "kill" {
			phrase = "STOP " + name
		}
		if !confirmEquals(req, phrase) {
			writeError(w, http.StatusBadRequest, "Exact service confirmation required")
			return
		}
		output, err := runFixed([]string{shBinary, path, confirmAction}, a.operationTimeout())
		if err != nil {
			a.audit(r, "service_"+confirmAction, name, "failed")
			writeError(w, http.StatusBadGateway, "Service script failed")
			return
		}
		a.audit(r, "service_"+confirmAction, name, "ok")
		writeJSON(w, http.StatusOK, map[string]string{"ok": "true", "output": output})
	case "autostart-on", "autostart-off":
		mode := fi.Mode().Perm()
		if action == "autostart-on" {
			mode |= 0111
		} else {
			mode &^= 0111
		}
		if err := os.Chmod(path, mode); err != nil {
			writeError(w, http.StatusInternalServerError, "Request failed safely")
			return
		}
		a.audit(r, action, name, "ok")
		writeJSON(w, http.StatusOK, map[string]string{"ok": "true"})
	default:
		writeError(w, http.StatusBadRequest, "Allowed actions: start, stop, kill, restart, autostart-on/off")
	}
}

func (a *App) handleServiceManage(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readReqJSON(w, r, 73728)
	if !ok {
		return
	}
	action, _, _ := reqStringField(req, "action")
	name, _, nameIsString := reqStringField(req, "name")
	if action != "create" && action != "save" && action != "delete" {
		writeError(w, http.StatusBadRequest, "Allowed service changes: create, save, delete")
		return
	}
	if !nameIsString || !allowedName(name) || !strings.HasSuffix(name, ".sh") || name == "ffp-webui.sh" {
		writeError(w, http.StatusBadRequest, "Service names must be non-protected *.sh basenames")
		return
	}
	rootInfo, err := os.Lstat(ffpStartDir)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "/ffp/start is unavailable")
		return
	}
	if !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 {
		writeError(w, http.StatusServiceUnavailable, "/ffp/start is not a regular directory")
		return
	}
	path := filepath.Join(ffpStartDir, name)
	_, lexErr := os.Lstat(path)
	exists := lexErr == nil
	if action == "create" && exists {
		writeError(w, http.StatusConflict, "A service with this name already exists")
		return
	}
	var oldInfo os.FileInfo
	if action == "save" || action == "delete" {
		fi, err := os.Lstat(path)
		if err != nil {
			writeError(w, http.StatusNotFound, "Service script not found")
			return
		}
		if !fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0 {
			writeError(w, http.StatusBadRequest, "Only an existing regular service script can be edited or deleted")
			return
		}
		oldInfo = fi
	}
	phrase := map[string]string{
		"create": "CREATE SERVICE ", "save": "SAVE SERVICE ", "delete": "DELETE SERVICE ",
	}[action] + name
	if !confirmEquals(req, phrase) {
		writeError(w, http.StatusBadRequest, "Exact service-file confirmation required")
		return
	}
	if action == "delete" {
		if _, err := a.backupFile(path, "service-deleted"); err != nil {
			writeError(w, http.StatusBadGateway, "Service script could not be backed up and deleted: "+truncateChars(err.Error(), 300))
			return
		}
		if err := os.Remove(path); err != nil {
			writeError(w, http.StatusBadGateway, "Service script could not be backed up and deleted: "+truncateChars(err.Error(), 300))
			return
		}
		a.audit(r, "service_delete", path, "ok")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": name})
		return
	}
	content, contentPresent, contentIsString := reqStringField(req, "content")
	if !contentPresent {
		content, contentIsString = "", true
	}
	if !contentIsString || len(content) > 65536 || strings.ContainsRune(content, '\x00') {
		writeError(w, http.StatusBadRequest, "Service script must be UTF-8 text no longer than 64 KiB and contain no NUL bytes")
		return
	}
	enabled := true
	if raw, present := req["enabled"]; present {
		value, isBool := raw.(bool)
		if !isBool {
			writeError(w, http.StatusBadRequest, "enabled must be boolean")
			return
		}
		enabled = value
	}
	mode := os.FileMode(0755)
	if action == "save" {
		if _, err := a.backupFile(path, "service-edited"); err != nil {
			writeError(w, http.StatusBadGateway, "Service script could not be saved: "+truncateChars(err.Error(), 300))
			return
		}
		mode = oldInfo.Mode().Perm()
	}
	if enabled {
		mode |= 0111
	} else {
		mode &^= 0111
	}
	uid, gid, hasOwner := 0, 0, false
	if action == "save" {
		if stat, ok := oldInfo.Sys().(*syscall.Stat_t); ok {
			uid, gid, hasOwner = int(stat.Uid), int(stat.Gid), true
		}
	}
	if err := atomicWriteOwner(path, []byte(content), mode, uid, gid, hasOwner); err != nil {
		writeError(w, http.StatusBadGateway, "Service script could not be saved: "+truncateChars(err.Error(), 300))
		return
	}
	a.audit(r, "service_"+action, path, "ok")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "path": path, "enabled": enabled,
		"note": "Saved only; the script was not executed.",
	})
}

func limitedText(b []byte) string {
	const max = 12 << 10
	if len(b) > max {
		b = b[len(b)-max:]
	}
	return strings.TrimSpace(string(b))
}

// envValues mirrors Python env_values(): any read failure yields no values.
func envValues() map[string]string {
	values := map[string]string{}
	data, err := os.ReadFile(envFilePath)
	if err != nil {
		return values
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" || strings.HasPrefix(line, "#") || !strings.Contains(line, "=") {
			continue
		}
		key, value, _ := strings.Cut(line, "=")
		if envKeyAllowed(key) {
			values[key] = value
		}
	}
	return values
}

func (a *App) handleEnvGet(w http.ResponseWriter, r *http.Request) {
	if a.cfg.DemoMode {
		writeJSON(w, http.StatusOK, map[string]any{
			"scope": "Demo mode; target environment is not read.", "entries": []any{},
		})
		return
	}
	values := envValues()
	reveal := queryOne(r, "reveal", "") == "1"
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	entries := []map[string]any{}
	for _, key := range keys {
		entry := map[string]any{"key": key, "masked": !reveal}
		if reveal {
			entry["value"] = values[key]
		}
		entries = append(entries, entry)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"scope":   "FFP WebUI and its child processes only; not global system environment",
		"entries": entries,
	})
}

func envShlexQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
}

var envSecretKeyPattern = regexp.MustCompile(`(?i)(PASS|SECRET|TOKEN|KEY|CREDENTIAL|COOKIE|AUTH)`)

func (a *App) handleEnvLoginGet(w http.ResponseWriter, r *http.Request) {
	if a.cfg.DemoMode {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false, "entries": []any{},
			"note": "Demo režim nespouští root login shell.",
		})
		return
	}
	if !regularExecutable(envLoginBash) || !regularExecutable(envLoginPy) {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false, "entries": []any{},
			"note": "Ověřený /ffp/bin/bash nebo /ffp/opt/python-3.13-static/bin/python3.13 není dostupný.",
		})
		return
	}
	envMap := map[string]string{}
	for _, kv := range fixedEnv() {
		key, value, _ := strings.Cut(kv, "=")
		envMap[key] = value
	}
	envMap["USER"] = "root"
	envMap["LOGNAME"] = "root"
	envMap["SHELL"] = envLoginBash
	envMap["PWD"] = rootHomePath
	env := make([]string, 0, len(envMap))
	for key, value := range envMap {
		env = append(env, key+"="+value)
	}
	collector := `import os,sys;sys.stdout.buffer.write(b'\0'.join(k.encode('utf-8','surrogateescape')+b'='+v.encode('utf-8','surrogateescape') for k,v in os.environ.items())+b'\0')`
	command := "exec " + envShlexQuote(envLoginPy) + " -c " + envShlexQuote(collector)
	raw, err := runCaptureLimitedEnv([]string{envLoginBash, "-l", "-c", command}, 8*time.Second, 1<<20, env, true)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false, "entries": []any{},
			"note": "Root login shell se nedokončil: " + truncateChars(err.Error(), 300),
		})
		return
	}
	values := map[string]string{}
	for _, item := range bytes.Split(raw, []byte{0}) {
		key, value, found := bytes.Cut(item, []byte("="))
		if !found {
			continue
		}
		name := string(key)
		if envKeyPattern.MatchString(name) {
			values[name] = string(value)
		}
	}
	reveal := queryOne(r, "reveal", "") == "1"
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	entries := []map[string]any{}
	for _, key := range keys {
		sensitive := envSecretKeyPattern.MatchString(key)
		entry := map[string]any{"key": key, "masked": sensitive && !reveal}
		if !sensitive || reveal {
			entry["value"] = values[key]
		}
		entries = append(entries, entry)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"available": true, "entries": entries,
		"scope": "Výstup /ffp/bin/bash -l po načtení root login profilu; profily se spustí jako při přihlášení.",
		"note":  "Login shell dostane limit 8 sekund a nejvýše 1 MiB výstupu. Citlivé názvy proměnných jsou ve výchozím stavu skryté.",
	})
}

func (a *App) environmentProfileParentExists(path string) bool {
	parent, err := a.secureLogicalPath(filepath.Dir(path), false)
	if err != nil {
		return false
	}
	fi, err := os.Stat(parent)
	return err == nil && fi.IsDir()
}

func (a *App) handleEnvProfiles(w http.ResponseWriter, r *http.Request) {
	if a.cfg.DemoMode {
		entries := []map[string]any{}
		for _, path := range profileFixedPaths() {
			entries = append(entries, map[string]any{
				"path": path, "exists": false, "editable": false, "status": "demo",
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"home": rootHomePath, "files": entries,
			"note": "Demo mode does not read target profile files.",
		})
		return
	}
	describe := func(path string, mayCreate bool) map[string]any {
		item := map[string]any{"path": path, "exists": false, "editable": false, "status": "missing"}
		resolved, err := a.secureLogicalPath(path, true)
		if err == nil {
			var fi os.FileInfo
			fi, err = os.Lstat(resolved)
			if err == nil {
				if fi.Mode().IsRegular() && fi.Mode()&os.ModeSymlink == 0 {
					item["exists"] = true
					item["editable"] = isTextEditablePath(path)
					item["status"] = "ready"
					item["size"] = fi.Size()
					item["mode"] = fileModeString(fi.Mode())
				} else {
					item["exists"] = true
					item["status"] = "not a regular file"
				}
				return item
			}
		}
		if os.IsNotExist(err) {
			editable := mayCreate && a.environmentProfileParentExists(path)
			item["editable"] = editable
			if mayCreate && !editable {
				item["status"] = "parent directory unavailable"
			}
		} else {
			item["status"] = "unavailable or symlinked"
		}
		return item
	}
	entries := []map[string]any{}
	for _, path := range profileFixedPaths() {
		entries = append(entries, describe(path, true))
	}
	if dir, err := a.secureLogicalPath(profileDirPath, false); err == nil {
		if names, err := os.ReadDir(dir); err == nil {
			sorted := make([]string, 0, len(names))
			for _, entry := range names {
				sorted = append(sorted, entry.Name())
			}
			sort.Strings(sorted)
			for _, name := range sorted {
				if strings.HasSuffix(name, ".sh") && allowedName(name) {
					entries = append(entries, describe(profileDirPath+"/"+name, false))
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"home": rootHomePath, "files": entries,
		"note": "Raw shell text is shown on edit; scripts are not evaluated to extract variables.",
	})
}

func (a *App) handleEnvPost(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readReqJSON(w, r, 16384)
	if !ok {
		return
	}
	action, _, _ := reqStringField(req, "action")
	key, _, keyIsString := reqStringField(req, "key")
	value, valuePresent, valueIsString := reqStringField(req, "value")
	if !valuePresent {
		value, valueIsString = "", true
	}
	if action == "backup" {
		if _, err := os.Lstat(envFilePath); os.IsNotExist(err) {
			writeError(w, http.StatusBadRequest, "Environment file does not exist to back up")
			return
		}
		backup, err := a.backupFile(envFilePath, "environment")
		if err != nil {
			// Python maps IOError to 502 and other backup refusals to 400.
			if errors.Is(err, os.ErrNotExist) {
				writeError(w, http.StatusBadRequest, "Environment file does not exist to back up")
			} else if fi, statErr := os.Lstat(envFilePath); statErr == nil &&
				(!fi.Mode().IsRegular() || fi.Size() > a.cfg.MaxPackageBytes) {
				writeError(w, http.StatusBadRequest, "backup source is not a permitted regular file")
			} else {
				writeError(w, http.StatusBadGateway, "Environment backup failed")
			}
			return
		}
		a.audit(r, "env_backup", "environment", "ok")
		writeJSON(w, http.StatusOK, map[string]string{"backup": backup})
		return
	}
	if !keyIsString || !envKeyAllowed(key) {
		writeError(w, http.StatusBadRequest, "Only FFP_* and LANG/LC_ALL/TZ keys are allowed")
		return
	}
	if !valueIsString || len(value) > 4096 || strings.ContainsAny(value, "\r\n\x00") {
		writeError(w, http.StatusBadRequest, "Value is too long or contains forbidden characters")
		return
	}
	values := envValues()
	switch action {
	case "delete":
		if !confirmEquals(req, "DELETE "+key) {
			writeError(w, http.StatusBadRequest, "Exact DELETE confirmation required")
			return
		}
		delete(values, key)
	case "set":
		values[key] = value
	default:
		writeError(w, http.StatusBadRequest, "Allowed actions are set, delete, and backup")
		return
	}
	if _, err := os.Stat(envFilePath); err == nil {
		if _, err := a.backupFile(envFilePath, "environment"); err != nil {
			writeError(w, http.StatusBadGateway, "Backup failed; environment was not changed")
			return
		}
	}
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var content strings.Builder
	for _, k := range keys {
		if !envKeyAllowed(k) || strings.ContainsAny(values[k], "\r\n\x00") {
			writeError(w, http.StatusBadRequest, "Invalid environment entry")
			return
		}
		content.WriteString(k + "=" + values[k] + "\n")
	}
	if err := os.MkdirAll(filepath.Dir(envFilePath), 0700); err != nil {
		writeError(w, http.StatusInternalServerError, "Request failed safely")
		return
	}
	if err := atomicWrite(envFilePath, []byte(content.String()), 0600); err != nil {
		writeError(w, http.StatusInternalServerError, "Request failed safely")
		return
	}
	a.audit(r, "env_"+action, key, "ok")
	writeJSON(w, http.StatusOK, map[string]string{
		"ok": "true", "reload": "Restart WebUI to load the new value.",
	})
}
