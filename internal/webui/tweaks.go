package webui

import (
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

// Fixed Tweaks and /proc paths, as variables for tests.
var (
	tweaksEnvFile = "/tmp/.Tweaks/env"
	procRoot      = "/proc"
	procNetFiles  = []struct {
		Path     string
		Protocol string
		IPv6     bool
	}{
		{"/proc/net/tcp", "TCP", false},
		{"/proc/net/tcp6", "TCP6", true},
		{"/proc/net/udp", "UDP", false},
		{"/proc/net/udp6", "UDP6", true},
	}
)

type tweaksCronPaths struct {
	Root     string
	ConfDir  string
	Config   string
	CronDir  string
	CronFile string
	Init     string
}

var tweaksEnvPattern = regexp.MustCompile(`^\s*(?:export\s+)?(TWEAKS_CONFDIR|TWEAKS_CONFFILE)\s*=\s*(.*?)\s*;?\s*(?:#.*)?$`)

// tweaksCronPathsData mirrors Python tweaks_cron_paths: paths are discovered
// from the bounded Tweaks runtime environment and must stay inside the
// discovered root without symlinks.
func tweaksCronPathsData() (*tweaksCronPaths, error) {
	envInfo, err := os.Lstat(tweaksEnvFile)
	if err != nil {
		return nil, err
	}
	if !envInfo.Mode().IsRegular() || envInfo.Mode()&os.ModeSymlink != 0 || envInfo.Size() > 65536 {
		return nil, fmt.Errorf("Tweaks runtime environment is not a bounded regular file")
	}
	data, err := os.ReadFile(tweaksEnvFile)
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("Tweaks runtime environment is not valid UTF-8")
	}
	values := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		match := tweaksEnvPattern.FindStringSubmatch(strings.TrimRight(line, "\r"))
		if match == nil {
			continue
		}
		value := strings.TrimSpace(match[2])
		if len(value) >= 2 && value[0] == value[len(value)-1] && (value[0] == '"' || value[0] == '\'') {
			value = value[1 : len(value)-1]
		}
		if strings.Contains(value, "$") && match[1] == "TWEAKS_CONFFILE" {
			value = strings.ReplaceAll(value, "${TWEAKS_CONFDIR}", values["TWEAKS_CONFDIR"])
			value = strings.ReplaceAll(value, "$TWEAKS_CONFDIR", values["TWEAKS_CONFDIR"])
		}
		if value == "" || strings.ContainsAny(value, "\x00\n\r`;|&") {
			continue
		}
		values[match[1]] = value
	}
	confDir := strings.TrimRight(values["TWEAKS_CONFDIR"], "/")
	confFile := values["TWEAKS_CONFFILE"]
	if !strings.HasPrefix(confDir, "/") || !strings.HasPrefix(confFile, "/") {
		return nil, fmt.Errorf("Tweaks environment does not define literal TWEAKS_CONFDIR and TWEAKS_CONFFILE paths")
	}
	for _, part := range strings.Split(confDir, "/") {
		if part == ".." {
			return nil, fmt.Errorf("Tweaks paths may not contain parent-directory components")
		}
	}
	for _, part := range strings.Split(confFile, "/") {
		if part == ".." {
			return nil, fmt.Errorf("Tweaks paths may not contain parent-directory components")
		}
	}
	confDirInfo, err := os.Lstat(confDir)
	if err != nil {
		return nil, err
	}
	if !confDirInfo.IsDir() || confDirInfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("Tweaks configuration root is not a real directory")
	}
	root, err := filepath.EvalSymlinks(confDir)
	if err != nil {
		return nil, err
	}
	confPath, err := filepath.EvalSymlinks(confFile)
	if err != nil {
		// Python realpath does not require existence; the lstat below
		// reports a missing config file.
		confPath = filepath.Clean(confFile)
		if parent, parentErr := filepath.EvalSymlinks(filepath.Dir(confFile)); parentErr == nil {
			confPath = filepath.Join(parent, filepath.Base(confFile))
		}
	}
	if confPath != root && !strings.HasPrefix(confPath, root+"/") {
		return nil, fmt.Errorf("Tweaks config file is outside its discovered root")
	}
	confInfo, err := os.Lstat(confFile)
	if err != nil {
		return nil, err
	}
	if !confInfo.Mode().IsRegular() || confInfo.Mode()&os.ModeSymlink != 0 || confInfo.Size() > 1048576 {
		return nil, fmt.Errorf("Tweaks config file is not a bounded regular file")
	}
	cronDir := filepath.Join(confDir, "cron.d")
	cronFile := filepath.Join(cronDir, "Tweaks")
	initScript := filepath.Join(confDir, "init.d", "Tweaks")
	for _, check := range []struct {
		path string
		kind string
	}{{cronDir, "dir"}, {cronFile, "file"}, {initScript, "file"}} {
		fi, err := os.Lstat(check.path)
		if err != nil {
			if check.path == cronDir || check.path == cronFile {
				continue
			}
			return nil, fmt.Errorf("Tweaks cron file or init script is missing")
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("Tweaks cron paths may not be symlinks")
		}
		if check.kind == "dir" && !fi.IsDir() {
			return nil, fmt.Errorf("Tweaks cron.d is not a directory")
		}
		if check.kind == "file" && !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("Tweaks cron target is not a regular file")
		}
		real, err := filepath.EvalSymlinks(check.path)
		if err != nil {
			return nil, err
		}
		if real != root && !strings.HasPrefix(real, root+"/") {
			return nil, fmt.Errorf("Tweaks cron path escaped its discovered root")
		}
	}
	if !regularExecutable(initScript) {
		return nil, fmt.Errorf("Tweaks init script is not executable")
	}
	return &tweaksCronPaths{
		Root: root, ConfDir: confDir, Config: confFile,
		CronDir: cronDir, CronFile: cronFile, Init: initScript,
	}, nil
}

var crondEnablePattern = regexp.MustCompile(`(?m)^\s*crond_Enable\s*=\s*([01])\s*(?:#.*)?$`)

func (a *App) handleTweaksCronGet(w http.ResponseWriter, r *http.Request) {
	if a.cfg.DemoMode {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false, "entries": "", "enabled": false,
			"note": "Demo režim nečte ani neupravuje konfiguraci Tweaks.",
		})
		return
	}
	unavailable := func(err error) {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false, "entries": "", "enabled": false,
			"note": "Tweaks cron není bezpečně dostupný: " + truncateChars(err.Error(), 300),
		})
	}
	paths, err := tweaksCronPathsData()
	if err != nil {
		unavailable(err)
		return
	}
	configData, err := readFileLimited(paths.Config, 1048577)
	if err != nil {
		unavailable(err)
		return
	}
	config := string(configData)
	if utf8.RuneCountInString(config) > 1048576 {
		unavailable(fmt.Errorf("Tweaks config file exceeds 1 MiB"))
		return
	}
	match := crondEnablePattern.FindStringSubmatch(config)
	if match == nil {
		unavailable(fmt.Errorf("crond_Enable parameter was not found in Tweaks config"))
		return
	}
	entries := ""
	cronData, err := readFileLimited(paths.CronFile, 65537)
	if err != nil {
		if !os.IsNotExist(err) {
			unavailable(err)
			return
		}
	} else {
		if len(cronData) > 65536 {
			unavailable(fmt.Errorf("Tweaks cron file exceeds 64 KiB"))
			return
		}
		if !utf8.Valid(cronData) {
			unavailable(fmt.Errorf("Tweaks cron file is not valid UTF-8"))
			return
		}
		entries = string(cronData)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"available": true, "enabled": match[1] == "1", "entries": entries,
		"config_path": paths.Config, "cron_path": paths.CronFile,
		"note": "Používá Tweaks cron.d/Tweaks a crond_Enable; uložené příkazy se spouštějí jako root.",
	})
}

func (a *App) handleTweaksCronPost(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readReqJSON(w, r, 73728)
	if !ok {
		return
	}
	entries, entriesPresent, entriesIsString := reqStringField(req, "entries")
	if !entriesPresent {
		entries, entriesIsString = "", true
	}
	if !entriesIsString || len(entries) > 65536 || strings.ContainsAny(entries, "\x00\r") {
		writeError(w, http.StatusBadRequest, "Cron text musí být nejvýše 64 KiB a bez NUL/CR znaků")
		return
	}
	enabled, enabledIsBool := req["enabled"].(bool)
	if !enabledIsBool {
		writeError(w, http.StatusBadRequest, "enabled must be boolean")
		return
	}
	lines := []string{}
	if entries != "" {
		lines = strings.Split(strings.TrimSuffix(entries, "\n"), "\n")
	}
	if len(lines) > 256 {
		writeError(w, http.StatusRequestEntityTooLarge, "Cron plán smí mít nejvýše 256 řádků po 4096 znacích")
		return
	}
	for _, line := range lines {
		if utf8.RuneCountInString(line) > 4096 {
			writeError(w, http.StatusRequestEntityTooLarge, "Cron plán smí mít nejvýše 256 řádků po 4096 znacích")
			return
		}
	}
	for _, line := range lines {
		stripped := strings.TrimSpace(line)
		if stripped == "" || strings.HasPrefix(stripped, "#") {
			continue
		}
		fields := strings.Fields(stripped)
		if strings.HasPrefix(stripped, "@") {
			allowed := map[string]bool{
				"@yearly": true, "@annually": true, "@monthly": true, "@weekly": true,
				"@daily": true, "@midnight": true, "@hourly": true,
				"@reboot": true, "@shutdown": true,
			}
			if len(fields) < 2 || !allowed[fields[0]] {
				writeError(w, http.StatusBadRequest, "Neplatná nebo nepodporovaná zkratka cron řádku")
				return
			}
		} else if len(fields) < 6 {
			writeError(w, http.StatusBadRequest, "Běžný cron řádek musí obsahovat pět časových polí a příkaz")
			return
		}
	}
	if !confirmEquals(req, "APPLY TWEAKS CRON") {
		writeError(w, http.StatusBadRequest, "Explicitní potvrzení APPLY TWEAKS CRON je povinné")
		return
	}
	paths, err := tweaksCronPathsData()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable,
			"Tweaks cron není dostupný: "+truncateChars(err.Error(), 300))
		return
	}
	lineCount := len(lines)
	job, err := a.jobs.start("apply Tweaks cron settings", func() (string, error) {
		current, err := tweaksCronPathsData()
		if err != nil {
			return "", err
		}
		if *current != *paths {
			return "", fmt.Errorf("Tweaks paths changed while the request was queued")
		}
		oldConfig, err := readFileLimited(paths.Config, 1048577)
		if err != nil {
			return "", err
		}
		if len(oldConfig) > 1048576 {
			return "", fmt.Errorf("Tweaks config file exceeds 1 MiB")
		}
		configLines := strings.Split(strings.ReplaceAll(string(oldConfig), "\r\n", "\n"), "\n")
		// Python splitlines drops the final empty piece.
		if len(configLines) > 0 && configLines[len(configLines)-1] == "" {
			configLines = configLines[:len(configLines)-1]
		}
		resultLines := []string{}
		replaced := false
		enableLine := "crond_Enable = 0"
		if enabled {
			enableLine = "crond_Enable = 1"
		}
		for _, line := range configLines {
			if crondEnableAssignPattern.MatchString(line) {
				if !replaced {
					resultLines = append(resultLines, enableLine)
					replaced = true
				}
			} else {
				resultLines = append(resultLines, line)
			}
		}
		if !replaced {
			resultLines = append(resultLines, enableLine)
		}
		newConfig := strings.TrimRight(strings.Join(resultLines, "\n"), "\n") + "\n"
		cronMode := os.FileMode(0644)
		cronUID, cronGID, cronHasOwner := 0, 0, false
		if cronInfo, err := os.Lstat(paths.CronFile); err == nil {
			if !cronInfo.Mode().IsRegular() || cronInfo.Mode()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("Tweaks cron file changed type")
			}
			oldCron, err := readFileLimited(paths.CronFile, 65537)
			if err != nil {
				return "", err
			}
			if len(oldCron) > 65536 {
				return "", fmt.Errorf("Tweaks cron file exceeds 64 KiB")
			}
			cronMode = cronInfo.Mode().Perm()
			if stat, ok := cronInfo.Sys().(*syscall.Stat_t); ok {
				cronUID, cronGID, cronHasOwner = int(stat.Uid), int(stat.Gid), true
			}
			if _, err := a.backupFile(paths.CronFile, "tweaks-cron"); err != nil {
				return "", err
			}
		}
		if _, err := a.backupFile(paths.Config, "tweaks-config"); err != nil {
			return "", err
		}
		if fi, err := os.Stat(paths.CronDir); err != nil || !fi.IsDir() {
			if err := os.Mkdir(paths.CronDir, 0755); err != nil {
				return "", err
			}
		}
		cronData := strings.TrimRight(entries, "\n")
		if strings.TrimSpace(entries) != "" {
			cronData += "\n"
		}
		configInfo, err := os.Stat(paths.Config)
		if err != nil {
			return "", err
		}
		configUID, configGID, configHasOwner := 0, 0, false
		if stat, ok := configInfo.Sys().(*syscall.Stat_t); ok {
			configUID, configGID, configHasOwner = int(stat.Uid), int(stat.Gid), true
		}
		if err := atomicWriteOwner(paths.Config, []byte(newConfig), configInfo.Mode().Perm(), configUID, configGID, configHasOwner); err != nil {
			return "", err
		}
		if err := atomicWriteOwner(paths.CronFile, []byte(cronData), cronMode, cronUID, cronGID, cronHasOwner); err != nil {
			return "", err
		}
		envMap := map[string]string{}
		for _, kv := range fixedEnv() {
			key, value, _ := strings.Cut(kv, "=")
			envMap[key] = value
		}
		envMap["TWEAKS_CONFDIR"] = paths.ConfDir
		envMap["TWEAKS_CONFFILE"] = paths.Config
		env := make([]string, 0, len(envMap))
		for key, value := range envMap {
			env = append(env, key+"="+value)
		}
		output, err := runCaptureLimitedEnv(
			[]string{paths.Init, "command", "crond", "Apply"},
			60*time.Second, 65536, env, false)
		if err != nil {
			return "", fmt.Errorf("Settings were saved, but Tweaks cron activation failed: %s",
				truncateChars(err.Error(), 600))
		}
		enabledText := "False"
		if enabled {
			enabledText = "True"
		}
		return fmt.Sprintf("Tweaks cron saved and activated; enabled=%s, lines=%d.\n%s",
			enabledText, lineCount, lastChars(string(output), 4000)), nil
	})
	if err != nil {
		writeError(w, http.StatusConflict, "another administrative job is running")
		return
	}
	a.audit(r, "tweaks_cron_apply", paths.CronFile, "started")
	writeJSON(w, http.StatusAccepted, job)
}

var crondEnableAssignPattern = regexp.MustCompile(`^\s*crond_Enable\s*=`)

func decodeProcEndpoint(value string, ipv6 bool) string {
	addressHex, portHex, found := strings.Cut(value, ":")
	if !found {
		return ""
	}
	raw, err := hex.DecodeString(addressHex)
	if err != nil {
		return ""
	}
	if ipv6 {
		if len(raw) != 16 {
			return ""
		}
		reversed := make([]byte, 0, 16)
		for i := 0; i < 16; i += 4 {
			for j := 3; j >= 0; j-- {
				reversed = append(reversed, raw[i+j])
			}
		}
		raw = reversed
	} else {
		if len(raw) != 4 {
			return ""
		}
		for i, j := 0, 3; i < j; i, j = i+1, j-1 {
			raw[i], raw[j] = raw[j], raw[i]
		}
	}
	port, err := strconv.ParseInt(portHex, 16, 64)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%s:%d", net.IP(raw).String(), port)
}

func (a *App) handleTweaksGet(w http.ResponseWriter, r *http.Request) {
	if a.cfg.DemoMode {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false, "ips": []any{}, "sockets": []any{}, "processes": []any{},
			"note": "Demo mode does not inspect host processes or network sockets.",
		})
		return
	}
	stateNames := map[string]string{
		"01": "ESTABLISHED", "02": "SYN_SENT", "03": "SYN_RECV", "04": "FIN_WAIT1",
		"05": "FIN_WAIT2", "06": "TIME_WAIT", "07": "CLOSE", "08": "CLOSE_WAIT",
		"09": "LAST_ACK", "0A": "LISTEN", "0B": "CLOSING",
	}
	sockets := []map[string]any{}
	for _, file := range procNetFiles {
		data, err := os.ReadFile(file.Path)
		if err != nil {
			continue
		}
		lines := strings.Split(string(data), "\n")
		if len(lines) > 0 {
			lines = lines[1:]
		}
		for _, line := range lines {
			fields := strings.Fields(line)
			if len(fields) < 4 {
				continue
			}
			local := decodeProcEndpoint(fields[1], file.IPv6)
			remote := decodeProcEndpoint(fields[2], file.IPv6)
			if local == "" {
				continue
			}
			state := "UDP"
			if strings.HasPrefix(file.Protocol, "TCP") {
				code := strings.ToUpper(fields[3])
				if name, present := stateNames[code]; present {
					state = name
				} else {
					state = code
				}
			}
			sockets = append(sockets, map[string]any{
				"protocol": file.Protocol, "local": local, "remote": remote, "state": state,
			})
			if len(sockets) >= 500 {
				break
			}
		}
	}
	sort.SliceStable(sockets, func(i, j int) bool {
		if sockets[i]["protocol"] != sockets[j]["protocol"] {
			return sockets[i]["protocol"].(string) < sockets[j]["protocol"].(string)
		}
		listenI := sockets[i]["state"] == "LISTEN"
		listenJ := sockets[j]["state"] == "LISTEN"
		if listenI != listenJ {
			return listenI
		}
		return sockets[i]["local"].(string) < sockets[j]["local"].(string)
	})
	processes := []map[string]any{}
	if entries, err := os.ReadDir(procRoot); err == nil {
		for _, entry := range entries {
			pidText := entry.Name()
			pid, err := strconv.Atoi(pidText)
			if err != nil || strconv.Itoa(pid) != pidText {
				continue
			}
			data, err := os.ReadFile(filepath.Join(procRoot, pidText, "status"))
			if err != nil {
				continue
			}
			name, state, uid := "", "", ""
			rssKB := 0
			for _, line := range strings.Split(string(data), "\n") {
				key, value, found := strings.Cut(line, ":")
				if !found {
					continue
				}
				switch key {
				case "Name":
					name = truncateChars(strings.TrimSpace(value), 120)
				case "State":
					state = truncateChars(strings.TrimSpace(value), 80)
				case "Uid":
					if fields := strings.Fields(value); len(fields) > 0 {
						uid = fields[0]
					}
				case "VmRSS":
					if fields := strings.Fields(value); len(fields) > 0 {
						rssKB, _ = strconv.Atoi(fields[0])
					}
				}
			}
			if name != "" {
				processes = append(processes, map[string]any{
					"pid": pid, "name": name, "state": state, "uid": uid, "rss_kb": rssKB,
				})
			}
		}
	}
	sort.SliceStable(processes, func(i, j int) bool {
		if processes[i]["rss_kb"] != processes[j]["rss_kb"] {
			return processes[i]["rss_kb"].(int) > processes[j]["rss_kb"].(int)
		}
		return processes[i]["pid"].(int) < processes[j]["pid"].(int)
	})
	socketCount := len(sockets)
	if len(sockets) > 200 {
		sockets = sockets[:200]
	}
	processCount := len(processes)
	if len(processes) > 100 {
		processes = processes[:100]
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"available": true, "ips": localIPAddresses(),
		"sockets": sockets, "socket_count": socketCount,
		"processes": processes, "process_count": processCount,
		"note": "Read-only snapshot from /proc. Process command-line arguments are intentionally omitted.",
	})
}
