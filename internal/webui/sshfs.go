package webui

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Fixed SSHFS target binaries and polling knobs, as variables for tests.
var (
	sshfsBinary       = "/ffp/bin/sshfs"
	fusermountBinary  = "/ffp/bin/fusermount"
	sshfsPollAttempts = 40
	sshfsPollInterval = 250 * time.Millisecond
)

var (
	sshfsRemotePattern = regexp.MustCompile(`^(?:([A-Za-z0-9_][A-Za-z0-9._-]{0,63})@)?(\[[0-9A-Fa-f:.]+\]|[A-Za-z0-9][A-Za-z0-9.-]{0,252}):(/.*)$`)
	sshfsOptionPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*(?:=[A-Za-z0-9_.:@/+-]{1,256})?$`)
)

var sshfsReservedOptions = map[string]bool{
	"identityfile": true, "batchmode": true, "connecttimeout": true,
	"idmap": true, "reconnect": true, "compression": true, "port": true,
	"ssh_command": true,
}

var sshfsExecOptions = map[string]bool{
	"proxycommand": true, "localcommand": true,
	"knownhostscommand": true, "permitlocalcommand": true,
}

func hasSSHFSControlChars(value string) bool {
	for _, ch := range value {
		if ch < 32 || ch == 127 {
			return true
		}
	}
	return false
}

// validateSSHFSremote mirrors Python validate_sshfs_remote.
func validateSSHFSremote(raw any) (string, error) {
	value, ok := raw.(string)
	if !ok || value == "" || len(value) > 2048 || value != strings.TrimSpace(value) {
		return "", fmt.Errorf("SSHFS remote must be [user@]host:/absolute/path")
	}
	if hasSSHFSControlChars(value) {
		return "", fmt.Errorf("SSHFS remote cannot contain control characters")
	}
	match := sshfsRemotePattern.FindStringSubmatch(value)
	if match == nil {
		return "", fmt.Errorf("SSHFS remote must be [user@]host:/absolute/path")
	}
	host := match[2]
	if strings.HasPrefix(host, "[") {
		inner := host[1 : len(host)-1]
		ip := net.ParseIP(inner)
		if ip == nil {
			return "", fmt.Errorf("Invalid bracketed IPv6 address")
		}
		if !strings.Contains(inner, ":") {
			return "", fmt.Errorf("Bracketed SSHFS addresses must be IPv6")
		}
	} else {
		hostname := strings.TrimSuffix(host, ".")
		if hostname == "" {
			return "", fmt.Errorf("Invalid SSHFS host or SSH alias")
		}
		for _, label := range strings.Split(hostname, ".") {
			if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
				return "", fmt.Errorf("Invalid SSHFS host or SSH alias")
			}
		}
	}
	return value, nil
}

// validateSSHFSmountOptions mirrors Python validate_sshfs_mount_options.
func validateSSHFSmountOptions(raw any) ([]string, error) {
	if raw == nil {
		return []string{}, nil
	}
	value, ok := raw.(string)
	if ok && value == "" {
		return []string{}, nil
	}
	if !ok || len(value) > 1024 || hasSSHFSControlChars(value) {
		return nil, fmt.Errorf("Mount options must be a comma-separated list of short option tokens")
	}
	options := []string{}
	for _, item := range strings.Split(value, ",") {
		item = strings.TrimSpace(item)
		if item == "" || !sshfsOptionPattern.MatchString(item) {
			return nil, fmt.Errorf("Invalid SSHFS mount option token")
		}
		options = append(options, item)
	}
	for _, item := range options {
		key := strings.ToLower(strings.SplitN(item, "=", 2)[0])
		if sshfsReservedOptions[key] {
			return nil, fmt.Errorf("Use the dedicated control for SSHFS option %s", key)
		}
		if sshfsExecOptions[key] {
			return nil, fmt.Errorf("Command-executing SSH option is not accepted: %s", key)
		}
	}
	return options, nil
}

// validateSSHFSidentityPath mirrors Python validate_sshfs_identity_path.
func validateSSHFSidentityPath(raw any) (string, error) {
	if raw == nil {
		return "", nil
	}
	value, ok := raw.(string)
	if ok && value == "" {
		return "", nil
	}
	if !ok || len(value) > 1024 || strings.ContainsRune(value, '\x00') {
		return "", fmt.Errorf("Invalid SSH private key path")
	}
	clean := filepath.Clean(value)
	if clean != value || !strings.HasPrefix(clean, "/ffp/home/") ||
		strings.ContainsAny(clean, ", \t\r\n") {
		return "", fmt.Errorf("SSH key must be below /ffp/home/<user>/.ssh")
	}
	rel := strings.Split(strings.TrimPrefix(clean, "/ffp/"), "/")
	if len(rel) < 4 || rel[0] != "home" || !allowedName(rel[1]) || rel[2] != ".ssh" {
		return "", fmt.Errorf("SSH key must be below /ffp/home/<user>/.ssh")
	}
	realRoot, err := filepath.EvalSymlinks(ffpRoot)
	if err != nil {
		realRoot = filepath.Clean(ffpRoot)
	}
	current := realRoot
	var fi os.FileInfo
	for idx, part := range rel {
		if part == "" || part == "." || part == ".." {
			return "", fmt.Errorf("Invalid SSH key path component")
		}
		current = filepath.Join(current, part)
		fi, err = os.Lstat(current)
		if err != nil {
			return "", fmt.Errorf("SSH private key file does not exist")
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("Symlinked SSH key paths are not allowed")
		}
		if idx < len(rel)-1 && !fi.IsDir() {
			return "", fmt.Errorf("SSH private key parent is not a directory")
		}
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0077 != 0 {
		return "", fmt.Errorf("SSH private key must be a regular file with no group/world permissions")
	}
	f, err := os.Open(current)
	if err != nil {
		return "", fmt.Errorf("SSH private key is not readable by the WebUI")
	}
	f.Close()
	return clean, nil
}

type sshfsMount struct {
	Source     string `json:"source"`
	Mountpoint string `json:"mountpoint"`
	Manageable bool   `json:"manageable"`
	Filesystem string `json:"filesystem"`
}

// parseSSHFSmounts mirrors Python parse_sshfs_mounts.
func parseSSHFSmounts(text string) []sshfsMount {
	root, err := filepath.EvalSymlinks(ffpRoot)
	if err != nil {
		root = filepath.Clean(ffpRoot)
	}
	homeRoot := filepath.Join(root, "home")
	result := []sshfsMount{}
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 || !strings.HasPrefix(strings.ToLower(fields[2]), "fuse.sshfs") {
			continue
		}
		source := decodeMountField(fields[0])
		mountpoint := filepath.Clean(decodeMountField(fields[1]))
		display := mountpoint
		if mountpoint == root {
			display = "/ffp"
		} else if strings.HasPrefix(mountpoint, root+"/") {
			display = "/ffp/" + strings.TrimPrefix(mountpoint, root+"/")
		}
		result = append(result, sshfsMount{
			Source: source, Mountpoint: display,
			Manageable: strings.HasPrefix(mountpoint, homeRoot+"/"),
			Filesystem: fields[2],
		})
	}
	return result
}

func readSSHFSmounts() []sshfsMount {
	data, err := os.ReadFile(procMountsPath)
	if err != nil {
		return []sshfsMount{}
	}
	return parseSSHFSmounts(string(data))
}

// ffpHomeMountCandidate mirrors Python ffp_home_mount_candidate.
func ffpHomeMountCandidate(raw any) (clean, candidate string, err error) {
	value, ok := raw.(string)
	if !ok || !strings.HasPrefix(value, "/ffp/home/") {
		return "", "", fmt.Errorf("SSHFS mountpoints must be below /ffp/home")
	}
	clean = filepath.Clean(value)
	if clean != value || clean == "/ffp/home" {
		return "", "", fmt.Errorf("Use a normalized mountpoint below /ffp/home")
	}
	root, evalErr := filepath.EvalSymlinks(ffpRoot)
	if evalErr != nil {
		root = filepath.Clean(ffpRoot)
	}
	homeRoot := filepath.Join(root, "home")
	candidate = filepath.Clean(filepath.Join(root, strings.TrimPrefix(clean, "/ffp/")))
	if !strings.HasPrefix(candidate, homeRoot+"/") {
		return "", "", fmt.Errorf("SSHFS mountpoint must be below /ffp/home")
	}
	return clean, candidate, nil
}

func (a *App) sshfsMountpoint(raw any, mounts []sshfsMount) (string, string, error) {
	clean, candidate, err := ffpHomeMountCandidate(raw)
	if err != nil {
		return "", "", err
	}
	root, evalErr := filepath.EvalSymlinks(ffpRoot)
	if evalErr != nil {
		root = filepath.Clean(ffpRoot)
	}
	homeRoot := filepath.Join(root, "home")
	for _, mount := range mounts {
		if !mount.Manageable {
			continue
		}
		_, mountedPath, err := ffpHomeMountCandidate(mount.Mountpoint)
		if err != nil {
			continue
		}
		if candidate == mountedPath || strings.HasPrefix(candidate, mountedPath+"/") ||
			strings.HasPrefix(mountedPath, candidate+"/") {
			return "", "", fmt.Errorf("Mountpoint overlaps an existing SSHFS mount")
		}
	}
	if candidate == homeRoot || !strings.HasPrefix(candidate, homeRoot+"/") {
		return "", "", fmt.Errorf("Mountpoint must be below /ffp/home")
	}
	for _, part := range strings.Split(strings.ToLower(candidate), "/") {
		if part == ".ssh" {
			return "", "", fmt.Errorf("SSHFS mountpoints cannot be inside an SSH identity directory")
		}
	}
	path, err := a.secureLogicalPath(clean, false)
	if err != nil {
		if os.IsNotExist(err) {
			return "", "", fmt.Errorf("Mountpoint must be an existing accessible directory")
		}
		return "", "", err
	}
	if path != candidate {
		return "", "", fmt.Errorf("Mountpoint did not resolve to the expected FFP home path")
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return "", "", fmt.Errorf("Mountpoint is unavailable")
	}
	contents, err := os.ReadDir(path)
	if err != nil {
		return "", "", fmt.Errorf("Mountpoint is unavailable")
	}
	if !fi.IsDir() {
		return "", "", fmt.Errorf("Mountpoint must be an existing directory")
	}
	if len(contents) > 0 {
		return "", "", fmt.Errorf("Mountpoint must be empty so existing files are not hidden")
	}
	return clean, path, nil
}

func sshfsMountVisible(mountpoint string) bool {
	for _, mount := range readSSHFSmounts() {
		if mount.Mountpoint == mountpoint {
			return true
		}
	}
	return false
}

func (a *App) handleSSHFSmount(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readReqJSON(w, r, 8192)
	if !ok {
		return
	}
	remote, err := validateSSHFSremote(req["remote"])
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	mountpoint, hostPath, err := a.sshfsMountpoint(req["mountpoint"], readSSHFSmounts())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !regularExecutable(sshfsBinary) {
		writeError(w, http.StatusServiceUnavailable, "Target SSHFS binary is unavailable")
		return
	}
	if fi, err := os.Stat(sshConfigPath); err != nil || !fi.Mode().IsRegular() {
		writeError(w, http.StatusServiceUnavailable, "Verified FFP SSH client configuration is unavailable")
		return
	}
	var port *int64
	if rawPort, present := req["port"]; present && rawPort != nil && rawPort != "" {
		value, valid := pyInt(rawPort)
		if !valid || value < 1 || value > 65535 {
			writeError(w, http.StatusBadRequest, "SSH port must be a number from 1 to 65535")
			return
		}
		port = &value
	}
	reconnect := false
	if raw, present := req["reconnect"]; present {
		value, isBool := raw.(bool)
		if !isBool {
			writeError(w, http.StatusBadRequest, "Invalid SSHFS option")
			return
		}
		reconnect = value
	}
	compression := false
	if raw, present := req["compression"]; present {
		value, isBool := raw.(bool)
		if !isBool {
			writeError(w, http.StatusBadRequest, "Invalid SSHFS option")
			return
		}
		compression = value
	}
	idmap := "none"
	if raw, present := req["idmap"]; present {
		value, isString := raw.(string)
		if !isString || (value != "none" && value != "user") {
			writeError(w, http.StatusBadRequest, "Invalid SSHFS option")
			return
		}
		idmap = value
	}
	identityFile, err := validateSSHFSidentityPath(req["identity_file"])
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	mountOptions, err := validateSSHFSmountOptions(req["mount_options"])
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	phrase := "MOUNT " + remote + " -> " + mountpoint
	if port != nil {
		phrase += "\nPort " + strconv.FormatInt(*port, 10)
	} else {
		phrase += "\nPort default"
	}
	phrase += "\nIdmap " + idmap
	phrase += "\nReconnect " + yesNo(reconnect)
	phrase += "\nCompression " + yesNo(compression)
	if identityFile != "" {
		phrase += "\nIdentityFile " + identityFile
	}
	if len(mountOptions) > 0 {
		phrase += "\nOptions " + strings.Join(mountOptions, ",")
	}
	if !confirmEquals(req, phrase) {
		writeError(w, http.StatusBadRequest, "Exact SSHFS mount confirmation required")
		return
	}
	argv := []string{sshfsBinary, remote, hostPath, "-F", sshConfigPath,
		"-o", "BatchMode=yes", "-o", "ConnectTimeout=15"}
	if identityFile != "" {
		argv = append(argv, "-o", "IdentityFile="+identityFile)
	}
	if port != nil {
		argv = append(argv, "-p", strconv.FormatInt(*port, 10))
	}
	if compression {
		argv = append(argv, "-C")
	}
	if reconnect {
		argv = append(argv, "-o", "reconnect")
	}
	if idmap == "user" {
		argv = append(argv, "-o", "idmap=user")
	}
	for _, option := range mountOptions {
		argv = append(argv, "-o", option)
	}
	timeout := a.operationTimeout()
	if timeout > 180*time.Second {
		timeout = 180 * time.Second
	}
	job, err := a.jobs.start("sshfs mount "+mountpoint, func() (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Env = fixedEnv()
		cmd.Stdin = nil
		cmd.Stdout = nil
		cmd.Stderr = nil
		runErr := cmd.Run()
		if ctx.Err() == context.DeadlineExceeded {
			if sshfsMountVisible(mountpoint) {
				return "SSHFS mount is visible after command timeout; inspect current mount state.", nil
			}
			return "", fmt.Errorf("SSHFS command timed out; check the remote, SSH key and known_hosts setup.")
		}
		if runErr != nil {
			if sshfsMountVisible(mountpoint) {
				return "SSHFS mount is visible although the launcher returned an error; inspect current mount state.", nil
			}
			return "", fmt.Errorf("SSHFS mount failed; check the remote path, SSH key and known_hosts setup.")
		}
		for i := 0; i < sshfsPollAttempts; i++ {
			if sshfsMountVisible(mountpoint) {
				return "SSHFS mounted at " + mountpoint, nil
			}
			time.Sleep(sshfsPollInterval)
		}
		return "", fmt.Errorf("SSHFS command returned but the mount is not visible; inspect before retrying.")
	})
	if err != nil {
		writeError(w, http.StatusConflict, "another administrative job is running")
		return
	}
	a.audit(r, "sshfs_mount", mountpoint, "started")
	writeJSON(w, http.StatusAccepted, job)
}

func yesNo(value bool) string {
	if value {
		return "yes"
	}
	return "no"
}

func (a *App) handleSSHFSunmount(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readReqJSON(w, r, 4096)
	if !ok {
		return
	}
	clean, candidate, err := ffpHomeMountCandidate(req["mountpoint"])
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	found := false
	for _, mount := range readSSHFSmounts() {
		if mount.Manageable && mount.Mountpoint == clean {
			found = true
			break
		}
	}
	if !found {
		writeError(w, http.StatusNotFound, "No managed SSHFS mount exists at that path")
		return
	}
	if !confirmEquals(req, "UNMOUNT "+clean) {
		writeError(w, http.StatusBadRequest, "Exact SSHFS unmount confirmation required")
		return
	}
	if !regularExecutable(fusermountBinary) {
		writeError(w, http.StatusServiceUnavailable, "Target fusermount binary is unavailable")
		return
	}
	job, err := a.jobs.start("sshfs unmount "+clean, func() (string, error) {
		if _, err := runFixed([]string{fusermountBinary, "-u", candidate}, 60*time.Second); err != nil {
			if !sshfsMountVisible(clean) {
				return "SSHFS mount is no longer present; inspect current mount state.", nil
			}
			return "", fmt.Errorf("fusermount failed; the mount is still present.")
		}
		for i := 0; i < sshfsPollAttempts; i++ {
			if !sshfsMountVisible(clean) {
				return "SSHFS unmounted from " + clean, nil
			}
			time.Sleep(sshfsPollInterval)
		}
		return "", fmt.Errorf("fusermount returned but the mount is still visible.")
	})
	if err != nil {
		writeError(w, http.StatusConflict, "another administrative job is running")
		return
	}
	a.audit(r, "sshfs_unmount", clean, "started")
	writeJSON(w, http.StatusAccepted, job)
}

func (a *App) handleSSHFSfiles(w http.ResponseWriter, r *http.Request) {
	mountpoint := queryOne(r, "mountpoint", "")
	raw := mountpoint
	if values, present := r.URL.Query()["path"]; present && len(values) > 0 {
		raw = values[0]
	}
	if a.cfg.DemoMode {
		writeError(w, http.StatusNotFound, "No active SSHFS mount is available in demo mode")
		return
	}
	active := false
	for _, mount := range readSSHFSmounts() {
		if mount.Manageable && mount.Mountpoint == mountpoint {
			active = true
			break
		}
	}
	if !active || !(raw == mountpoint || strings.HasPrefix(raw, strings.TrimSuffix(mountpoint, "/")+"/")) {
		writeError(w, http.StatusNotFound, "SSHFS mount is no longer active or path is outside the mount")
		return
	}
	base, err := a.secureLogicalPath(mountpoint, false)
	if err != nil {
		writeError(w, http.StatusBadRequest, "SSHFS directory is unavailable")
		return
	}
	path, err := a.secureLogicalPath(raw, false)
	if err != nil {
		writeError(w, http.StatusBadRequest, "SSHFS directory is unavailable")
		return
	}
	if path != base && !strings.HasPrefix(path, strings.TrimSuffix(base, "/")+"/") {
		writeError(w, http.StatusBadRequest, "Path is outside the selected SSHFS mount")
		return
	}
	fi, err := os.Stat(path)
	if err != nil || !fi.IsDir() {
		if err == nil {
			writeError(w, http.StatusNotFound, "SSHFS directory not found")
		} else {
			writeError(w, http.StatusBadRequest, "SSHFS directory is unavailable")
		}
		return
	}
	names, err := os.ReadDir(path)
	if err != nil {
		writeError(w, http.StatusBadRequest, "SSHFS directory is unavailable")
		return
	}
	logical := filepath.Clean(raw)
	entries := []map[string]any{}
	for _, entry := range names {
		name := entry.Name()
		if strings.HasPrefix(name, ".ffp-webui-upload-") || strings.HasPrefix(name, ".ffp-webui-sshd-check-") {
			continue
		}
		child := filepath.Join(path, name)
		logicalChild := filepath.Join(logical, name)
		if isSensitivePath(logicalChild) || isSensitivePath(child) || a.isStatePath(child) {
			continue
		}
		st, err := os.Lstat(child)
		if err != nil {
			continue
		}
		symlink := st.Mode()&os.ModeSymlink != 0
		entries = append(entries, map[string]any{
			"name": name, "path": logicalChild,
			"directory": st.IsDir() && !symlink,
			"regular":   st.Mode().IsRegular() && !symlink,
			"symlink":   symlink, "size": st.Size(),
			"modified": st.ModTime().UTC().Format("2006-01-02T15:04:05.999999Z"),
			"mode":     fileModeString(st.Mode()), "editable": false,
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		di, dj := entries[i]["directory"].(bool), entries[j]["directory"].(bool)
		if di != dj {
			return di
		}
		return strings.ToLower(entries[i]["name"].(string)) < strings.ToLower(entries[j]["name"].(string))
	})
	parent := ""
	if logical != mountpoint {
		parent = filepath.Dir(logical)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"mountpoint": mountpoint, "path": logical, "parent": parent, "entries": entries,
	})
}
