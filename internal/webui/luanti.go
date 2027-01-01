package webui

// Luanti server management, ported from ffp_webui_luanti.py (LuantiManager)
// and the Luanti handler methods. Behaviour, response shapes, limits and
// error messages mirror the Python backend; divergences are documented in
// the area report and, for SQLite, in luanti_auth.go.

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
)

// Overridable locations so tests can run entirely inside t.TempDir.
var (
	luantiPreferencesPath = "/ffp/etc/ffp-webui/luanti.json"
	luantiPasswdPath      = "/etc/passwd"
	luantiGroupPath       = "/etc/group"
	luantiProcRoot        = "/proc"
	luantiStartWait       = 250 * time.Millisecond
)

const (
	luantiPathDefaultsVersion = 3
	luantiMaxConfigBytes      = 2 << 20
	luantiMaxArchiveBytes     = 512 << 20
	luantiMaxArchiveFiles     = 5000
	luantiMaxArchiveMember    = 256 << 20
	luantiSecretMask          = "********"
)

var (
	luantiNameRe      = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	luantiPlayerRe    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,20}$`)
	luantiConfKeyRe   = regexp.MustCompile(`^[A-Za-z0-9_.]+$`)
	luantiSecretKeyRe = regexp.MustCompile(`(?i)(?:password|passwd|secret|token|api[_-]?key|private[_-]?key)`)
	luantiAccountRe   = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)
	luantiConfLineRe  = regexp.MustCompile(`^(\s*)([A-Za-z0-9_]+)(\s*=\s*)(.*?)(\s*)$`)
	luantiConfOldRe   = regexp.MustCompile(`^\s*([A-Za-z0-9_]+)\s*=\s*(.*?)\s*$`)
	luantiDriveRe     = regexp.MustCompile(`^[A-Za-z]:`)
)

var luantiPathFields = []string{
	"binary_path", "config_path", "games_path", "worlds_path",
	"mods_path", "skins_path", "user_path",
}

var luantiCategoryFields = map[string]string{
	"games":    "games_path",
	"worlds":   "worlds_path",
	"mods":     "mods_path",
	"skins":    "skins_path",
	"userdata": "user_path",
}

// Legacy auto-defaults migrated to the screenshot defaults when the stored
// path_defaults_version is older than the current one.
var luantiLegacyDefaults = map[string][]string{
	"binary_path": {"/ffp/bin/luantiserver", "/ffp/bin/minetestserver", "/ffp/bin/luanti", "/ffp/bin/minetest"},
	"config_path": {"/ffp/etc/minetest.conf", "/ffp/etc/luanti/minetest.conf", "/ffp/share/minetest/minetest.conf"},
	"games_path":  {"/ffp/share/luanti/games", "/ffp/share/minetest/games", "/ffp/games"},
	"worlds_path": {"/ffp/var/luanti/worlds", "/ffp/var/minetest/worlds", "/ffp/worlds"},
	"mods_path":   {"/ffp/share/luanti/mods", "/ffp/share/minetest/mods", "/ffp/mods"},
	"skins_path":  {"/ffp/share/luanti/skins", "/ffp/share/minetest/skins", "/ffp/skins"},
	"user_path":   {"/ffp/home/root/.minetest/data", "/ffp/var/luanti/user", "/ffp/var/minetest/user"},
}

// luantiErr carries the HTTP status the Python _luanti_error mapping would
// produce for the equivalent exception type.
type luantiErr struct {
	status int
	msg    string
}

func (e *luantiErr) Error() string { return e.msg }

func lValue(format string, args ...any) error {
	return &luantiErr{status: 400, msg: fmt.Sprintf(format, args...)}
}

func lNotFound(format string, args ...any) error {
	return &luantiErr{status: 404, msg: fmt.Sprintf(format, args...)}
}

func lExists(format string, args ...any) error {
	return &luantiErr{status: 409, msg: fmt.Sprintf(format, args...)}
}

func lRuntime(format string, args ...any) error {
	return &luantiErr{status: 409, msg: fmt.Sprintf(format, args...)}
}

// luantiOSError mirrors the OSError branches of Python _luanti_error:
// FileNotFoundError 404, FileExistsError 409, PermissionError 409, any
// other OSError 500 with a fixed prefix.
func luantiOSError(err error) error {
	if err == nil {
		return nil
	}
	var le *luantiErr
	if errors.As(err, &le) {
		return le
	}
	switch {
	case os.IsNotExist(err):
		return &luantiErr{status: 404, msg: err.Error()}
	case os.IsExist(err), os.IsPermission(err):
		return &luantiErr{status: 409, msg: err.Error()}
	default:
		return &luantiErr{status: 500, msg: "Luanti filesystem operation failed: " + truncateRunes(err.Error(), 450)}
	}
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

func luantiValidName(v any) bool {
	s, ok := v.(string)
	return ok && luantiNameRe.MatchString(s) && s != "." && s != ".." && !strings.Contains(s, "..")
}

// luantiValidPort mirrors Python valid_port(): whole numbers and digit
// strings are accepted, decimal values, booleans and other types rejected.
// A JSON number with an integral value (30000.0) is accepted like the
// Python float branch; 30000.5 is not.
func luantiValidPort(v any) (int, error) {
	const msg = "Port must be a whole number between 1 and 65535"
	var port int64
	switch value := v.(type) {
	case json.Number:
		if n, err := value.Int64(); err == nil {
			port = n
		} else if f, ferr := value.Float64(); ferr == nil && f == float64(int64(f)) {
			port = int64(f)
		} else {
			return 0, lValue(msg)
		}
	case string:
		text := strings.TrimSpace(value)
		if text == "" {
			return 0, lValue(msg)
		}
		for _, r := range text {
			if r < '0' || r > '9' {
				return 0, lValue(msg)
			}
		}
		n, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return 0, lValue(msg)
		}
		port = n
	case int:
		port = int64(value)
	case int64:
		port = value
	default:
		return 0, lValue(msg)
	}
	if port < 1 || port > 65535 {
		return 0, lValue(msg)
	}
	return int(port), nil
}

func luantiValidBind(v any) (string, error) {
	s, ok := v.(string)
	if !ok || len(s) > 255 || strings.ContainsAny(s, "\x00\r\n ") {
		return "", lValue("Bind address must be an IP address or empty for all interfaces")
	}
	if s != "" && net.ParseIP(s) == nil {
		return "", lValue("Bind address must be an IPv4/IPv6 address or empty")
	}
	return s, nil
}

func luantiParseConf(text string) map[string]string {
	values := map[string]string{}
	for _, line := range strings.Split(text, "\n") {
		stripped := strings.TrimSpace(line)
		if stripped == "" || strings.HasPrefix(stripped, "#") || !strings.Contains(stripped, "=") {
			continue
		}
		key, value, _ := strings.Cut(stripped, "=")
		key = strings.TrimSpace(key)
		if luantiConfKeyRe.MatchString(key) {
			values[key] = strings.TrimSpace(value)
		}
	}
	return values
}

func luantiMaskSecrets(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		m := luantiConfLineRe.FindStringSubmatch(line)
		if m != nil && luantiSecretKeyRe.MatchString(m[2]) && m[4] != "" {
			lines[i] = m[1] + m[2] + m[3] + luantiSecretMask + m[5]
		}
	}
	return strings.Join(lines, "\n")
}

func luantiRestoreSecrets(newText, oldText string) (string, error) {
	oldValues := map[string]string{}
	for _, line := range strings.Split(oldText, "\n") {
		if m := luantiConfOldRe.FindStringSubmatch(line); m != nil && luantiSecretKeyRe.MatchString(m[1]) {
			oldValues[m[1]] = m[2]
		}
	}
	lines := strings.Split(newText, "\n")
	for i, line := range lines {
		m := luantiConfLineRe.FindStringSubmatch(line)
		if m != nil && luantiSecretKeyRe.MatchString(m[2]) && m[4] == luantiSecretMask {
			old, ok := oldValues[m[2]]
			if !ok {
				return "", lValue("A masked secret has no existing value to preserve")
			}
			lines[i] = m[1] + m[2] + m[3] + old + m[5]
		}
	}
	return strings.Join(lines, "\n"), nil
}

// luantiWriteAtomic mirrors Python _write_atomic() on top of the shared
// atomicWrite helper: parent created 0700, replace without following a
// final symlink (callers reject symlinked targets beforehand).
func luantiWriteAtomic(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return luantiOSError(err)
	}
	if err := atomicWrite(path, data, mode); err != nil {
		return luantiOSError(err)
	}
	return nil
}

type luantiPrefs struct {
	BinaryPath          string
	ConfigPath          string
	GamesPath           string
	WorldsPath          string
	ModsPath            string
	SkinsPath           string
	UserPath            string
	PathDefaultsVersion int
	RunAsUser           string
	SelectedWorld       string
	Port                int
	BindAddress         string
}

func luantiDefaultPrefs() luantiPrefs {
	return luantiPrefs{
		BinaryPath:          "/ffp/bin/luantiserver",
		ConfigPath:          "/ffp/etc/luanti/minetest.conf",
		GamesPath:           "/ffp/home/root/.minetest/games",
		WorldsPath:          "/ffp/home/root/.minetest/worlds",
		ModsPath:            "/ffp/home/root/.minetest/mods",
		SkinsPath:           "/ffp/home/root/.minetest/skins",
		UserPath:            "/ffp/home/root/.minetest",
		PathDefaultsVersion: luantiPathDefaultsVersion,
		Port:                30000,
	}
}

func (p luantiPrefs) pathField(field string) string {
	switch field {
	case "binary_path":
		return p.BinaryPath
	case "config_path":
		return p.ConfigPath
	case "games_path":
		return p.GamesPath
	case "worlds_path":
		return p.WorldsPath
	case "mods_path":
		return p.ModsPath
	case "skins_path":
		return p.SkinsPath
	case "user_path":
		return p.UserPath
	}
	return ""
}

func (p *luantiPrefs) setPathField(field, value string) {
	switch field {
	case "binary_path":
		p.BinaryPath = value
	case "config_path":
		p.ConfigPath = value
	case "games_path":
		p.GamesPath = value
	case "worlds_path":
		p.WorldsPath = value
	case "mods_path":
		p.ModsPath = value
	case "skins_path":
		p.SkinsPath = value
	case "user_path":
		p.UserPath = value
	}
}

func (p luantiPrefs) toMap() map[string]any {
	return map[string]any{
		"binary_path":           p.BinaryPath,
		"config_path":           p.ConfigPath,
		"games_path":            p.GamesPath,
		"worlds_path":           p.WorldsPath,
		"mods_path":             p.ModsPath,
		"skins_path":            p.SkinsPath,
		"user_path":             p.UserPath,
		"path_defaults_version": p.PathDefaultsVersion,
		"run_as_user":           p.RunAsUser,
		"selected_world":        p.SelectedWorld,
		"port":                  p.Port,
		"bind_address":          p.BindAddress,
	}
}

// withValues applies known preference keys from a decoded JSON object,
// rejecting wrong types the way Python validation does. Unknown keys are
// ignored here; callers that must reject them check beforehand.
func (p luantiPrefs) withValues(values map[string]any) (luantiPrefs, error) {
	out := p
	for _, field := range luantiPathFields {
		if v, present := values[field]; present {
			s, ok := v.(string)
			if !ok {
				return out, lValue("Use an absolute path up to 2048 characters")
			}
			out.setPathField(field, s)
		}
	}
	if v, present := values["selected_world"]; present {
		switch value := v.(type) {
		case string:
			out.SelectedWorld = value
		case nil, bool:
			// Python stores falsy non-strings; they behave as no selection.
			if value == true {
				return out, lValue("Invalid selected world name")
			}
			out.SelectedWorld = ""
		default:
			return out, lValue("Invalid selected world name")
		}
	}
	if v, present := values["run_as_user"]; present {
		s, ok := v.(string)
		if !ok {
			return out, lValue("Invalid Luanti service account name")
		}
		out.RunAsUser = s
	}
	if v, present := values["port"]; present {
		port, err := luantiValidPort(v)
		if err != nil {
			return out, err
		}
		out.Port = port
	}
	if v, present := values["bind_address"]; present {
		bind, err := luantiValidBind(v)
		if err != nil {
			return out, err
		}
		out.BindAddress = bind
	}
	return out, nil
}

type luantiProcess struct {
	cmd  *exec.Cmd
	done chan struct{}
}

type luantiManager struct {
	mu        sync.Mutex
	stateRoot string
	prefsPath string
	demo      bool
	prefs     luantiPrefs
	proc      *luantiProcess
	// backupFn mirrors the Python backup_callback for the config file.
	backupFn func(path, label string) error
}

func newLuantiManager(stateRoot, prefsPath string, demo bool) *luantiManager {
	m := &luantiManager{
		stateRoot: filepath.Clean(stateRoot),
		prefsPath: filepath.Clean(prefsPath),
		demo:      demo,
		prefs:     luantiDefaultPrefs(),
	}
	if !demo {
		m.loadPreferences()
		// Best effort like the App state directory: failures surface on use.
		if err := os.MkdirAll(m.luantiState(), 0700); err == nil {
			_ = os.Chmod(m.luantiState(), 0700)
		}
	}
	return m
}

func (m *luantiManager) luantiState() string { return filepath.Join(m.stateRoot, "luanti") }
func (m *luantiManager) pidPath() string     { return filepath.Join(m.luantiState(), "server.json") }
func (m *luantiManager) logPath() string     { return filepath.Join(m.luantiState(), "server.log") }
func (m *luantiManager) backupDir() string   { return filepath.Join(m.luantiState(), "backups") }

func (m *luantiManager) loadPreferences() {
	data, err := os.ReadFile(m.prefsPath)
	if err != nil {
		return
	}
	var supplied map[string]any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&supplied); err != nil || supplied == nil {
		return
	}
	merged := m.prefs.toMap()
	for k, v := range supplied {
		merged[k] = v
	}
	if !luantiStoredVersionCurrent(supplied["path_defaults_version"]) {
		migratedUser := false
		for field, legacy := range luantiLegacyDefaults {
			if raw, ok := supplied[field].(string); ok {
				for _, old := range legacy {
					if raw == old {
						merged[field] = m.prefs.pathField(field)
						if field == "user_path" {
							migratedUser = true
						}
					}
				}
			}
		}
		if migratedUser {
			if candidate, err := m.prefs.withValues(merged); err == nil && !m.supportsMinetestUserRoot(candidate) {
				merged["user_path"] = supplied["user_path"]
			}
		}
		merged["path_defaults_version"] = luantiPathDefaultsVersion
	}
	candidate, err := m.prefs.withValues(merged)
	if err != nil {
		return
	}
	validated, err := m.validatePreferences(candidate)
	if err != nil {
		// A malformed preferences file must not prevent the WebUI starting.
		return
	}
	m.prefs = validated
}

func luantiStoredVersionCurrent(v any) bool {
	n, ok := v.(json.Number)
	if !ok {
		return false
	}
	version, err := n.Int64()
	return err == nil && version >= luantiPathDefaultsVersion
}

// realpathLoose mirrors os.path.realpath(): symlinks in the existing
// prefix are resolved, a missing tail stays lexical.
func realpathLoose(path string) string {
	path = filepath.Clean(path)
	for range 40 {
		parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
		if path == "/" {
			return "/"
		}
		cur := "/"
		changed := false
		for i, part := range parts {
			if part == "" {
				continue
			}
			cur = filepath.Join(cur, part)
			fi, err := os.Lstat(cur)
			if err != nil {
				rest := append([]string{cur}, parts[i+1:]...)
				return filepath.Clean(filepath.Join(rest...))
			}
			if fi.Mode()&os.ModeSymlink != 0 {
				target, err := os.Readlink(cur)
				if err != nil {
					return path
				}
				if !filepath.IsAbs(target) {
					target = filepath.Join(filepath.Dir(cur), target)
				}
				path = filepath.Clean(filepath.Join(append([]string{target}, parts[i+1:]...)...))
				changed = true
				break
			}
		}
		if !changed {
			return path
		}
	}
	return path
}

func (m *luantiManager) validatePath(raw string, allowMissing bool) (string, error) {
	if raw == "" || len(raw) > 2048 || strings.ContainsRune(raw, '\x00') || !filepath.IsAbs(raw) {
		return "", lValue("Use an absolute path up to 2048 characters")
	}
	clean := filepath.Clean(raw)
	if clean == "/" {
		return "", lValue("The root directory cannot be used as a Luanti path")
	}
	resolved := realpathLoose(clean)
	stateRoot := realpathLoose(m.stateRoot)
	if resolved == stateRoot || strings.HasPrefix(resolved, stateRoot+"/") {
		return "", lValue("Luanti data paths may not overlap WebUI internal state")
	}
	// Configured paths may pass through symlinked home directories on FFP;
	// internal-state overlap is checked against the resolved path above.
	cur := "/"
	missing := false
	for _, part := range strings.Split(strings.TrimPrefix(clean, "/"), "/") {
		if part == "" {
			continue
		}
		cur = filepath.Join(cur, part)
		if _, err := os.Lstat(cur); err != nil {
			missing = true
			continue
		}
		if missing {
			return "", lValue("Path contains an existing component below a missing parent")
		}
	}
	if !allowMissing {
		if _, err := os.Stat(clean); err != nil {
			return "", lValue("Path does not exist")
		}
	}
	return clean, nil
}

func luantiPathsOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func (m *luantiManager) supportsMinetestUserRoot(p luantiPrefs) bool {
	userPath := filepath.Clean(p.UserPath)
	resolvedUser := realpathLoose(userPath)
	if filepath.Base(userPath) != ".minetest" || filepath.Base(resolvedUser) != ".minetest" {
		return false
	}
	for field, child := range map[string]string{
		"games_path": "games", "worlds_path": "worlds",
		"mods_path": "mods", "skins_path": "skins",
	} {
		category := filepath.Clean(p.pathField(field))
		resolved := realpathLoose(category)
		if category != filepath.Join(userPath, child) {
			return false
		}
		if filepath.Dir(resolved) != resolvedUser || filepath.Base(resolved) != child {
			return false
		}
	}
	return true
}

func (m *luantiManager) validatePaths(p luantiPrefs) (luantiPrefs, error) {
	out := p
	for _, field := range luantiPathFields {
		clean, err := m.validatePath(p.pathField(field), true)
		if err != nil {
			return out, err
		}
		out.setPathField(field, clean)
	}
	dataFields := []string{"games_path", "worlds_path", "mods_path", "skins_path", "user_path"}
	allowUserRoot := m.supportsMinetestUserRoot(out)
	for i, field := range dataFields {
		for _, other := range dataFields[i+1:] {
			if luantiPathsOverlap(realpathLoose(out.pathField(field)), realpathLoose(out.pathField(other))) {
				if allowUserRoot && (field == "user_path" || other == "user_path") {
					continue
				}
				return out, lValue("Luanti data paths may not overlap: %s and %s", field, other)
			}
		}
	}
	return out, nil
}

func (m *luantiManager) validatePreferences(p luantiPrefs) (luantiPrefs, error) {
	out, err := m.validatePaths(p)
	if err != nil {
		return out, err
	}
	if out.SelectedWorld != "" && !luantiValidName(out.SelectedWorld) {
		return out, lValue("Invalid selected world name")
	}
	if len(out.RunAsUser) > 64 || (out.RunAsUser != "" && !luantiAccountRe.MatchString(out.RunAsUser)) {
		return out, lValue("Invalid Luanti service account name")
	}
	if out.Port < 1 || out.Port > 65535 {
		return out, lValue("Port must be a number between 1 and 65535")
	}
	if _, err := luantiValidBind(out.BindAddress); err != nil {
		return out, err
	}
	return out, nil
}

// persistPreferences writes the preferences file before updating memory,
// so a failed save keeps both unchanged.
func (m *luantiManager) persistPreferences(p luantiPrefs) (map[string]any, error) {
	if !m.demo {
		parent := filepath.Dir(m.prefsPath)
		if err := os.MkdirAll(parent, 0700); err != nil {
			return nil, luantiOSError(err)
		}
		if luantiIsSymlink(parent) || luantiIsSymlink(m.prefsPath) {
			return nil, lValue("Luanti preferences path may not be a symlink")
		}
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		if err := enc.Encode(p.toMap()); err != nil {
			return nil, err
		}
		if err := luantiWriteAtomic(m.prefsPath, buf.Bytes(), 0600); err != nil {
			return nil, err
		}
	}
	m.prefs = p
	return p.toMap(), nil
}

func (m *luantiManager) savePreferences(p luantiPrefs) (map[string]any, error) {
	validated, err := m.validatePreferences(p)
	if err != nil {
		return nil, err
	}
	return m.persistPreferences(validated)
}

func luantiIsSymlink(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.Mode()&os.ModeSymlink != 0
}

func (m *luantiManager) updatePaths(values map[string]any) (map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.updatePathsLocked(values)
}

func (m *luantiManager) updatePathsLocked(values map[string]any) (map[string]any, error) {
	allowed := map[string]bool{"run_as_user": true, "selected_world": true}
	for _, field := range luantiPathFields {
		allowed[field] = true
	}
	for key := range values {
		if !allowed[key] {
			return nil, lValue("Unknown Luanti path setting")
		}
	}
	if raw, present := values["run_as_user"]; present && luantiTruthy(raw) {
		name, _ := raw.(string)
		if _, _, err := luantiAccountEntry(name); err != nil {
			return nil, err
		}
	}
	candidate, err := m.prefs.withValues(values)
	if err != nil {
		return nil, err
	}
	return m.savePreferences(candidate)
}

func (m *luantiManager) updatePathsOnly(values map[string]any) (map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(values) == 0 {
		return nil, lValue("Path settings object is required")
	}
	for key := range values {
		found := false
		for _, field := range luantiPathFields {
			if key == field {
				found = true
			}
		}
		if !found {
			return nil, lValue("Path-only settings may contain Luanti paths only")
		}
	}
	candidate, err := m.prefs.withValues(values)
	if err != nil {
		return nil, err
	}
	validated, err := m.validatePaths(candidate)
	if err != nil {
		return nil, err
	}
	return m.persistPreferences(validated)
}

func luantiTruthy(v any) bool {
	switch value := v.(type) {
	case nil:
		return false
	case bool:
		return value
	case string:
		return value != ""
	case json.Number:
		f, err := value.Float64()
		return err == nil && f != 0
	case []any:
		return len(value) > 0
	case map[string]any:
		return len(value) > 0
	default:
		return true
	}
}

// --- Operating-system accounts (parsed from passwd/group like pwd/grp) ---

type luantiAccount struct {
	name string
	uid  int
	gid  int
	home string
}

func luantiParsePasswd() ([]luantiAccount, error) {
	data, err := os.ReadFile(luantiPasswdPath)
	if err != nil {
		return nil, luantiOSError(err)
	}
	var accounts []luantiAccount
	for _, line := range strings.Split(string(data), "\n") {
		parts := strings.Split(line, ":")
		if len(parts) < 6 || parts[0] == "" {
			continue
		}
		uid, err1 := strconv.Atoi(parts[2])
		gid, err2 := strconv.Atoi(parts[3])
		if err1 != nil || err2 != nil {
			continue
		}
		accounts = append(accounts, luantiAccount{name: parts[0], uid: uid, gid: gid, home: parts[5]})
	}
	return accounts, nil
}

func luantiGroupMemberships(name string) []int {
	data, err := os.ReadFile(luantiGroupPath)
	if err != nil {
		return nil
	}
	var groups []int
	for _, line := range strings.Split(string(data), "\n") {
		parts := strings.Split(line, ":")
		if len(parts) < 4 {
			continue
		}
		gid, err := strconv.Atoi(parts[2])
		if err != nil {
			continue
		}
		for _, member := range strings.Split(parts[3], ",") {
			if member == name {
				groups = append(groups, gid)
			}
		}
	}
	return groups
}

func luantiAccountEntry(name string) (luantiAccount, map[int]bool, error) {
	if name == "" {
		return luantiAccount{}, nil, lValue("Choose an existing Luanti service account")
	}
	accounts, err := luantiParsePasswd()
	if err != nil {
		return luantiAccount{}, nil, err
	}
	for _, entry := range accounts {
		if entry.name != name {
			continue
		}
		if entry.uid < 0 {
			return luantiAccount{}, nil, lValue("Luanti must run as an existing operating-system account")
		}
		groups := map[int]bool{entry.gid: true}
		for _, gid := range luantiGroupMemberships(name) {
			groups[gid] = true
		}
		if entry.uid != 0 && groups[0] {
			return luantiAccount{}, nil, lValue("Luanti service account may not belong to the root group")
		}
		return entry, groups, nil
	}
	return luantiAccount{}, nil, lValue("The selected Luanti service account does not exist")
}

func (m *luantiManager) runAsUsersLocked() ([]any, error) {
	accounts, err := luantiParsePasswd()
	if err != nil {
		return nil, err
	}
	result := []any{}
	for _, entry := range accounts {
		if entry.uid < 0 {
			continue
		}
		if _, _, err := luantiAccountEntry(entry.name); err != nil {
			continue
		}
		result = append(result, map[string]any{"name": entry.name, "uid": entry.uid, "home": entry.home})
	}
	sort.SliceStable(result, func(i, j int) bool {
		a := result[i].(map[string]any)
		b := result[j].(map[string]any)
		an, bn := strings.ToLower(a["name"].(string)), strings.ToLower(b["name"].(string))
		if an != bn {
			return an < bn
		}
		return a["uid"].(int) < b["uid"].(int)
	})
	return result, nil
}

// accountAccess checks POSIX permission bits for the service account on
// every component of the resolved path, like Python _account_access().
func luantiAccountAccess(path string, entry luantiAccount, groups map[int]bool, needed int) error {
	clean := realpathLoose(path)
	parts := strings.Split(strings.TrimPrefix(clean, "/"), "/")
	cur := "/"
	for index, part := range parts {
		if part == "" {
			continue
		}
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if err != nil {
			return luantiOSError(err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return lValue("Resolved Luanti service path unexpectedly contains a symlink")
		}
		if entry.uid == 0 {
			continue // Root uses normal POSIX privilege overrides.
		}
		final := index == len(parts)-1
		required := 1 // execute/search on each parent directory
		if final {
			required = needed
		}
		uid, gid := luantiOwner(fi)
		var bits int
		switch {
		case uid == entry.uid:
			bits = int(fi.Mode().Perm()>>6) & 7
		case groups[gid]:
			bits = int(fi.Mode().Perm()>>3) & 7
		default:
			bits = int(fi.Mode().Perm()) & 7
		}
		if bits&required != required {
			return lValue("Luanti service account lacks required access to %s", path)
		}
	}
	return nil
}

func luantiOwner(fi os.FileInfo) (int, int) {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return int(st.Uid), int(st.Gid)
	}
	return -1, -1
}

func (m *luantiManager) prepareSelectedWorld() (map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.prepareSelectedWorldLocked()
}

func (m *luantiManager) prepareSelectedWorldLocked() (map[string]any, error) {
	if m.isRunningLocked() {
		return nil, lValue("Stop the Luanti server before changing world ownership")
	}
	name := m.prefs.RunAsUser
	entry, _, err := luantiAccountEntry(name)
	if err != nil {
		return nil, err
	}
	worldName := m.prefs.SelectedWorld
	if worldName == "" {
		return nil, lValue("Select a world before preparing its ownership")
	}
	root, err := m.itemPathLocked("worlds", worldName, true)
	if err != nil {
		return nil, err
	}
	visited := 0
	var walk func(dir string) error
	walk = func(dir string) error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return luantiOSError(err)
		}
		var dirs []string
		for _, child := range entries {
			path := filepath.Join(dir, child.Name())
			if child.Type()&os.ModeSymlink != 0 {
				continue
			}
			if child.IsDir() {
				dirs = append(dirs, path)
				if err := os.Chown(path, entry.uid, entry.gid); err != nil {
					return luantiOSError(err)
				}
				visited++
			}
		}
		if err := os.Chown(dir, entry.uid, entry.gid); err != nil {
			return luantiOSError(err)
		}
		visited++
		for _, child := range entries {
			if child.Type()&os.ModeSymlink != 0 || child.IsDir() {
				continue
			}
			if err := os.Chown(filepath.Join(dir, child.Name()), entry.uid, entry.gid); err != nil {
				return luantiOSError(err)
			}
			visited++
		}
		if visited > 50000 {
			return lValue("World ownership preparation stopped at the 50,000-entry safety limit")
		}
		for _, sub := range dirs {
			if err := walk(sub); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(root); err != nil {
		return nil, err
	}
	return map[string]any{"world": worldName, "owner": name, "entries": visited}, nil
}

// --- Server configuration (minetest.conf) ---

func (m *luantiManager) readConfig() (map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.readConfigLocked()
}

func (m *luantiManager) readConfigLocked() (map[string]any, error) {
	path, err := m.validatePath(m.prefs.ConfigPath, true)
	if err != nil {
		return nil, err
	}
	var text string
	if _, err := os.Stat(path); os.IsNotExist(err) {
		text = fmt.Sprintf("# Luanti server configuration\nport = %d\nbind_address = %s\n", m.prefs.Port, m.prefs.BindAddress)
	} else {
		fi, err := os.Lstat(path)
		if err != nil {
			return nil, luantiOSError(err)
		}
		if !fi.Mode().IsRegular() || fi.Size() > luantiMaxConfigBytes {
			return nil, lValue("Luanti config must be a regular file up to 2 MiB")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, luantiOSError(err)
		}
		text = strings.ToValidUTF8(string(data), "�")
		if len(text) > luantiMaxConfigBytes {
			return nil, lValue("Luanti config exceeds 2 MiB")
		}
	}
	values := luantiParseConf(text)
	port := m.prefs.Port
	if raw, present := values["port"]; present {
		if parsed, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && parsed >= 1 && parsed <= 65535 {
			port = parsed
		}
	}
	bind := m.prefs.BindAddress
	if raw, present := values["bind_address"]; present {
		if valid, err := luantiValidBind(raw); err == nil {
			bind = valid
		}
	}
	hasSecrets := false
	for key := range values {
		if luantiSecretKeyRe.MatchString(key) {
			hasSecrets = true
		}
	}
	return map[string]any{
		"content":      luantiMaskSecrets(text),
		"port":         port,
		"bind_address": bind,
		"has_secrets":  hasSecrets,
	}, nil
}

func (m *luantiManager) saveConfig(content, port, bind any) (map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.saveConfigLocked(content, port, bind, true)
}

func (m *luantiManager) saveConfigLocked(content, portValue, bindValue any, withBackup bool) (map[string]any, error) {
	if m.isRunningLocked() {
		return nil, lValue("Stop the Luanti server before changing its configuration")
	}
	text, ok := content.(string)
	if !ok || len(text) > luantiMaxConfigBytes || strings.ContainsRune(text, '\x00') {
		return nil, lValue("Luanti config must be UTF-8 text up to 2 MiB")
	}
	port, err := luantiValidPort(portValue)
	if err != nil {
		return nil, err
	}
	bind, err := luantiValidBind(bindValue)
	if err != nil {
		return nil, err
	}
	path, err := m.validatePath(m.prefs.ConfigPath, true)
	if err != nil {
		return nil, err
	}
	old := ""
	if _, err := os.Stat(path); err == nil {
		fi, err := os.Lstat(path)
		if err != nil {
			return nil, luantiOSError(err)
		}
		if !fi.Mode().IsRegular() || fi.Size() > luantiMaxConfigBytes {
			return nil, lValue("Luanti config must be a regular file up to 2 MiB")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, luantiOSError(err)
		}
		old = strings.ToValidUTF8(string(data), "�")
		if withBackup && m.backupFn != nil {
			if err := m.backupFn(path, "luanti-config"); err != nil {
				return nil, err
			}
		}
	}
	text, err = luantiRestoreSecrets(text, old)
	if err != nil {
		return nil, err
	}
	for key, value := range luantiParseConf(text) {
		if key == "secure.enable_security" {
			switch strings.ToLower(value) {
			case "false", "no", "0":
				return nil, lValue("Luanti mod security may not be disabled from the WebUI")
			}
		}
	}
	var lines []string
	for _, line := range luantiSplitLines(text) {
		stripped := strings.TrimSpace(line)
		if strings.Contains(stripped, "=") && !strings.HasPrefix(stripped, "#") {
			key := strings.TrimSpace(strings.SplitN(stripped, "=", 2)[0])
			if key == "port" || key == "bind_address" {
				continue
			}
		}
		lines = append(lines, line)
	}
	lines = append(lines, fmt.Sprintf("port = %d", port), "bind_address = "+bind)
	data := []byte(strings.TrimRightFunc(strings.Join(lines, "\n"), unicode.IsSpace) + "\n")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, luantiOSError(err)
	}
	if luantiIsSymlink(path) {
		return nil, lValue("Luanti config file may not be a symlink")
	}
	if err := luantiWriteAtomic(path, data, 0600); err != nil {
		return nil, err
	}
	candidate := m.prefs
	candidate.Port = port
	candidate.BindAddress = bind
	if _, err := m.savePreferences(candidate); err != nil {
		return nil, err
	}
	if err := m.setAuthOwnerLocked(path); err != nil {
		return nil, err
	}
	return map[string]any{"path": path, "port": port, "bind_address": bind, "bytes": len(data)}, nil
}

func (m *luantiManager) writeWorldFileLocked(path string, data []byte) error {
	if luantiIsSymlink(path) {
		return lValue("Luanti world metadata may not be a symlink")
	}
	if err := luantiWriteAtomic(path, data, 0600); err != nil {
		return err
	}
	return m.setAuthOwnerLocked(path)
}

func (m *luantiManager) setAuthOwnerLocked(path string) error {
	if m.prefs.RunAsUser == "" {
		return nil
	}
	entry, _, err := luantiAccountEntry(m.prefs.RunAsUser)
	if err != nil {
		return err
	}
	if err := os.Chown(path, entry.uid, entry.gid); err != nil {
		return luantiOSError(err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		return luantiOSError(err)
	}
	return nil
}

// --- Categories: games, worlds, mods, skins, userdata ---

func (m *luantiManager) categoryRootLocked(category string, create bool) (string, error) {
	field, ok := luantiCategoryFields[category]
	if !ok {
		return "", lValue("Unknown Luanti item category")
	}
	root, err := m.validatePath(m.prefs.pathField(field), true)
	if err != nil {
		return "", err
	}
	if create {
		if err := os.MkdirAll(root, 0755); err != nil {
			return "", luantiOSError(err)
		}
	}
	if fi, err := os.Stat(root); err == nil && !fi.IsDir() {
		return "", lValue("Configured category path is not a directory")
	}
	return root, nil
}

func (m *luantiManager) itemPathLocked(category, name string, requireDir bool) (string, error) {
	if !luantiValidName(name) {
		return "", lValue("Invalid Luanti item name")
	}
	root, err := m.categoryRootLocked(category, false)
	if err != nil {
		return "", err
	}
	path, err := m.validatePath(filepath.Join(root, name), false)
	if err != nil {
		return "", err
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return "", luantiOSError(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || (requireDir && !fi.IsDir()) {
		return "", lValue("Luanti item must be a regular directory")
	}
	return path, nil
}

func luantiReadText(path string, limit int64) (string, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return "", luantiOSError(err)
	}
	if !fi.Mode().IsRegular() || fi.Size() > limit {
		return "", lValue("Luanti metadata file is not a regular file within size limits")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", luantiOSError(err)
	}
	return strings.ToValidUTF8(string(data), "�"), nil
}

func luantiHasReadme(dir string) bool {
	for _, candidate := range []string{"README.md", "REDADME.md"} {
		fi, err := os.Lstat(filepath.Join(dir, candidate))
		if err == nil && fi.Mode().IsRegular() {
			return true
		}
	}
	return false
}

func (m *luantiManager) listCategory(category string) ([]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.listCategoryLocked(category)
}

func (m *luantiManager) listCategoryLocked(category string) ([]any, error) {
	root, err := m.categoryRootLocked(category, false)
	if err != nil {
		return nil, err
	}
	result := []any{}
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		return result, nil
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return result, nil
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.SliceStable(names, func(i, j int) bool {
		return strings.ToLower(names[i]) < strings.ToLower(names[j])
	})
	var modConfig map[string]string
	if category == "mods" && m.prefs.SelectedWorld != "" {
		if _, _, text, err := m.worldConfLocked(m.prefs.SelectedWorld); err == nil {
			modConfig = luantiParseConf(text)
		}
	}
	for _, name := range names {
		if !luantiValidName(name) {
			continue
		}
		path := filepath.Join(root, name)
		fi, err := os.Lstat(path)
		if err != nil || fi.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if !fi.IsDir() && !(category == "userdata" && fi.Mode().IsRegular()) {
			continue
		}
		kind := "file"
		var size any
		if fi.IsDir() {
			kind = "directory"
		} else {
			size = fi.Size()
		}
		entry := map[string]any{
			"name":       name,
			"kind":       kind,
			"size":       size,
			"modified":   fi.ModTime().Unix(),
			"has_readme": false,
		}
		if fi.IsDir() {
			entry["has_readme"] = luantiHasReadme(path)
			switch category {
			case "worlds":
				gameID := m.worldGameIDLocked(name)
				entry["gameid"] = gameID
				entry["resolved_gameid"] = ""
				if gameID != "" {
					if game, err := m.resolveGameLocked(gameID); err == nil {
						entry["resolved_gameid"] = game.gameID
					}
				}
			case "games":
				if game, err := m.gameEntryLocked(name); err == nil {
					entry["gameid"] = game.gameID
					entry["aliases"] = game.aliases
					entry["title"] = game.title
					if game.title == "" {
						entry["title"] = name
					}
				} else {
					entry["title"] = name
				}
			case "mods":
				entry["title"] = m.modTitleLocked(name)
				entry["enabled"] = luantiModEnabledFromValues(name, modConfig)
			}
		}
		result = append(result, entry)
	}
	return result, nil
}

func (m *luantiManager) worldGameIDLocked(worldName string) string {
	path, err := m.itemPathLocked("worlds", worldName, true)
	if err != nil {
		return ""
	}
	text, err := luantiReadText(filepath.Join(path, "world.mt"), 1<<20)
	if err != nil {
		return ""
	}
	gameID := luantiParseConf(text)["gameid"]
	if luantiValidName(gameID) {
		return gameID
	}
	return ""
}

func luantiNormalizeGameID(gameID string) string {
	if strings.HasSuffix(gameID, "_game") && len(gameID) > len("_game") {
		return gameID[:len(gameID)-len("_game")]
	}
	return gameID
}

type luantiGame struct {
	name    string
	gameID  string
	title   string
	aliases []string
	path    string
}

func (m *luantiManager) gameEntryLocked(folderName string) (luantiGame, error) {
	path, err := m.itemPathLocked("games", folderName, true)
	if err != nil {
		return luantiGame{}, err
	}
	text, err := luantiReadText(filepath.Join(path, "game.conf"), 1<<20)
	if err != nil {
		return luantiGame{}, err
	}
	values := luantiParseConf(text)
	gameID := luantiNormalizeGameID(folderName)
	if !luantiValidName(gameID) {
		return luantiGame{}, lValue("Invalid Luanti game ID derived from its folder name")
	}
	aliases := []string{}
	for _, alias := range strings.Split(values["aliases"], ",") {
		alias = luantiNormalizeGameID(strings.TrimSpace(alias))
		if luantiValidName(alias) {
			found := false
			for _, existing := range aliases {
				if existing == alias {
					found = true
				}
			}
			if !found {
				aliases = append(aliases, alias)
			}
		}
	}
	title := values["title"]
	if title == "" {
		title = values["name"]
	}
	return luantiGame{name: folderName, gameID: gameID, title: title, aliases: aliases, path: path}, nil
}

func (m *luantiManager) availableGamesLocked() ([]luantiGame, error) {
	root, err := m.categoryRootLocked("games", false)
	if err != nil {
		return nil, err
	}
	games := []luantiGame{}
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		return games, nil
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return games, nil
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.SliceStable(names, func(i, j int) bool {
		return strings.ToLower(names[i]) < strings.ToLower(names[j])
	})
	for _, name := range names {
		if !luantiValidName(name) {
			continue
		}
		fi, err := os.Lstat(filepath.Join(root, name))
		if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			continue
		}
		if game, err := m.gameEntryLocked(name); err == nil {
			games = append(games, game)
		}
	}
	return games, nil
}

func (m *luantiManager) resolveGameLocked(gameIDValue any) (luantiGame, error) {
	gameID, ok := gameIDValue.(string)
	if !ok || !luantiValidName(gameID) {
		return luantiGame{}, lValue("Invalid Luanti game ID")
	}
	normalized := luantiNormalizeGameID(gameID)
	games, err := m.availableGamesLocked()
	if err != nil {
		return luantiGame{}, err
	}
	var matches []luantiGame
	for _, game := range games {
		if game.gameID == normalized {
			matches = append(matches, game)
		}
	}
	if len(matches) == 0 {
		for _, game := range games {
			for _, alias := range game.aliases {
				if alias == normalized {
					matches = append(matches, game)
				}
			}
		}
	}
	if len(matches) > 1 {
		return luantiGame{}, lValue("Luanti game ID is ambiguous in the configured games path")
	}
	if len(matches) == 0 {
		return luantiGame{}, lValue("Luanti game ID is not installed in the configured games path")
	}
	return matches[0], nil
}

func (m *luantiManager) modTitleLocked(modName string) string {
	path, err := m.itemPathLocked("mods", modName, true)
	if err != nil {
		return modName
	}
	text, err := luantiReadText(filepath.Join(path, "mod.conf"), 1<<20)
	if err != nil {
		return modName
	}
	if title := luantiParseConf(text)["name"]; title != "" {
		return title
	}
	return modName
}

func luantiModEnabledFromValues(modName string, values map[string]string) any {
	if values == nil {
		return nil
	}
	value, present := values["load_mod_"+modName]
	if !present {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "false", "0", "no", "off":
		return false
	default:
		return true
	}
}

func (m *luantiManager) worldConfLocked(worldName string) (string, string, string, error) {
	worldPath, err := m.itemPathLocked("worlds", worldName, true)
	if err != nil {
		return "", "", "", err
	}
	confPath := filepath.Join(worldPath, "world.mt")
	text := ""
	if _, err := os.Stat(confPath); err == nil {
		text, err = luantiReadText(confPath, 1<<20)
		if err != nil {
			return "", "", "", err
		}
	}
	return worldPath, confPath, text, nil
}

func (m *luantiManager) createWorld(nameValue, gameIDValue any) (map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.isRunningLocked() {
		return nil, lValue("Stop the Luanti server before creating or changing worlds")
	}
	name, nameOK := nameValue.(string)
	gameIDRaw, gameOK := gameIDValue.(string)
	if !nameOK || !gameOK || !luantiValidName(name) || !luantiValidName(gameIDRaw) {
		return nil, lValue("World and game names may contain only letters, digits, dot, underscore and hyphen")
	}
	game, err := m.resolveGameLocked(gameIDRaw)
	if err != nil {
		return nil, err
	}
	root, err := m.categoryRootLocked("worlds", true)
	if err != nil {
		return nil, err
	}
	target := filepath.Join(root, name)
	if _, err := os.Lstat(target); err == nil {
		return nil, lExists("A world with this name already exists")
	}
	if err := os.Mkdir(target, 0755); err != nil {
		return nil, luantiOSError(err)
	}
	cleanup := func(err error) (map[string]any, error) {
		_ = os.RemoveAll(target)
		return nil, err
	}
	if err := m.writeWorldFileLocked(filepath.Join(target, "world.mt"), []byte("gameid = "+game.gameID+"\n")); err != nil {
		return cleanup(err)
	}
	if m.prefs.RunAsUser != "" {
		entry, _, err := luantiAccountEntry(m.prefs.RunAsUser)
		if err != nil {
			return cleanup(err)
		}
		if err := os.Chown(target, entry.uid, entry.gid); err != nil {
			return cleanup(luantiOSError(err))
		}
	}
	candidate := m.prefs
	candidate.SelectedWorld = name
	if _, err := m.savePreferences(candidate); err != nil {
		return nil, err
	}
	return map[string]any{"name": name, "gameid": game.gameID, "path": target, "created": true}, nil
}

func (m *luantiManager) setWorldGame(worldValue, gameIDValue any) (map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.isRunningLocked() {
		return nil, lValue("Stop the Luanti server before changing a world game")
	}
	game, err := m.resolveGameLocked(gameIDValue)
	if err != nil {
		return nil, err
	}
	worldName, _ := worldValue.(string)
	_, confPath, text, err := m.worldConfLocked(worldName)
	if err != nil {
		return nil, err
	}
	var lines []string
	for _, line := range luantiSplitLines(text) {
		stripped := strings.TrimSpace(line)
		if strings.Contains(stripped, "=") && !strings.HasPrefix(stripped, "#") &&
			strings.TrimSpace(strings.SplitN(stripped, "=", 2)[0]) == "gameid" {
			continue
		}
		lines = append(lines, line)
	}
	lines = append(lines, "gameid = "+game.gameID)
	data := []byte(strings.TrimRightFunc(strings.Join(lines, "\n"), unicode.IsSpace) + "\n")
	if err := m.writeWorldFileLocked(confPath, data); err != nil {
		return nil, err
	}
	candidate := m.prefs
	candidate.SelectedWorld = worldName
	if _, err := m.savePreferences(candidate); err != nil {
		return nil, err
	}
	return map[string]any{"world": worldName, "gameid": game.gameID}, nil
}

func (m *luantiManager) toggleMod(nameValue, enabledValue any) (map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.isRunningLocked() {
		return nil, lValue("Stop the Luanti server before changing world mods")
	}
	name, nameOK := nameValue.(string)
	enabled, enabledOK := enabledValue.(bool)
	if !nameOK || !enabledOK || !luantiValidName(name) {
		return nil, lValue("A mod name and boolean enabled value are required")
	}
	worldName := m.prefs.SelectedWorld
	if worldName == "" {
		return nil, lValue("Select a world before changing mods")
	}
	worldPath, err := m.itemPathLocked("worlds", worldName, true)
	if err != nil {
		return nil, err
	}
	modsRoot, err := m.categoryRootLocked("mods", false)
	if err != nil {
		return nil, err
	}
	isRealDir := func(path string) bool {
		fi, err := os.Lstat(path)
		return err == nil && fi.IsDir() && fi.Mode()&os.ModeSymlink == 0
	}
	if !isRealDir(filepath.Join(modsRoot, name)) && !isRealDir(filepath.Join(worldPath, "worldmods", name)) {
		return nil, lValue("Mod is not installed in the configured mod path or selected world")
	}
	_, confPath, text, err := m.worldConfLocked(worldName)
	if err != nil {
		return nil, err
	}
	key := "load_mod_" + name
	var lines []string
	for _, line := range luantiSplitLines(text) {
		if strings.Contains(line, "=") && !strings.HasPrefix(strings.TrimSpace(line), "#") &&
			strings.TrimSpace(strings.SplitN(line, "=", 2)[0]) == key {
			continue
		}
		lines = append(lines, line)
	}
	value := "false"
	if enabled {
		value = "true"
	}
	lines = append(lines, key+" = "+value)
	data := []byte(strings.TrimRightFunc(strings.Join(lines, "\n"), unicode.IsSpace) + "\n")
	if err := m.writeWorldFileLocked(confPath, data); err != nil {
		return nil, err
	}
	return map[string]any{"name": name, "enabled": enabled, "world": worldName}, nil
}

func (m *luantiManager) readReadme(category, name string) (map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	root, err := m.itemPathLocked(category, name, true)
	if err != nil {
		return nil, err
	}
	for _, filename := range []string{"README.md", "REDADME.md"} {
		path := filepath.Join(root, filename)
		if _, err := os.Lstat(path); err == nil {
			if luantiIsSymlink(path) {
				return nil, lValue("README may not be a symlink")
			}
			text, err := luantiReadText(path, 1<<20)
			if err != nil {
				return nil, err
			}
			if len(text) > 1<<20 {
				return nil, lValue("README exceeds 1 MiB")
			}
			return map[string]any{"kind": category, "name": name, "filename": filename, "content": text}, nil
		}
	}
	return nil, lNotFound("README.md or REDADME.md was not found")
}

// --- Archive import, backups and deletion ---

func (m *luantiManager) importArchive(categoryValue, nameValue any, archivePath string) (map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.isRunningLocked() {
		return nil, lValue("Stop the Luanti server before importing or installing content")
	}
	name, _ := nameValue.(string)
	if !luantiValidName(name) {
		return nil, lValue("Invalid Luanti item name")
	}
	category, _ := categoryValue.(string)
	if category == "userdata" {
		return nil, lValue("Bulk user-data import is disabled; restore a world backup through Worlds")
	}
	root, err := m.categoryRootLocked(category, true)
	if err != nil {
		return nil, err
	}
	target := filepath.Join(root, name)
	if _, err := os.Lstat(target); err == nil {
		return nil, lExists("An item with this name already exists; import never overwrites")
	}
	fi, err := os.Lstat(archivePath)
	if err != nil {
		return nil, luantiOSError(err)
	}
	if !fi.Mode().IsRegular() || fi.Size() <= 0 || fi.Size() > luantiMaxArchiveBytes {
		return nil, lValue("Import archive must be a regular file up to 512 MiB")
	}
	temporary, err := os.MkdirTemp(root, ".luanti-import-*")
	if err != nil {
		return nil, luantiOSError(err)
	}
	defer os.RemoveAll(temporary)
	if err := luantiExtractArchive(archivePath, temporary); err != nil {
		return nil, err
	}
	payload, err := luantiSourceChildren(temporary)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(target); err == nil {
		return nil, lExists("An item with this name already exists; import never overwrites")
	}
	if err := os.Rename(payload, target); err != nil {
		return nil, luantiOSError(err)
	}
	if m.prefs.RunAsUser != "" && (category == "worlds" || category == "games" || category == "mods") {
		entry, _, err := luantiAccountEntry(m.prefs.RunAsUser)
		if err != nil {
			return nil, err
		}
		err = filepath.Walk(target, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if info.Mode()&os.ModeSymlink != 0 {
				if info.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			return os.Chown(path, entry.uid, entry.gid)
		})
		if err != nil {
			return nil, luantiOSError(err)
		}
	}
	return map[string]any{"name": name, "kind": category, "path": target, "installed": true}, nil
}

func luantiSourceChildren(source string) (string, error) {
	entries, err := os.ReadDir(source)
	if err != nil {
		return "", luantiOSError(err)
	}
	if len(entries) == 0 {
		return "", lValue("Archive contains no installable directory")
	}
	if len(entries) != 1 {
		return "", lValue("Import archive must contain exactly one top-level directory")
	}
	path := filepath.Join(source, entries[0].Name())
	fi, err := os.Lstat(path)
	if err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return "", lValue("Import archive must contain exactly one top-level directory")
	}
	return path, nil
}

type luantiExtractor struct {
	root        string
	createdDirs []string
	created     []string
	count       int
	expanded    int64
}

func luantiArchiveParts(name string) ([]string, error) {
	if name == "" || strings.HasPrefix(name, "/") || luantiDriveRe.MatchString(name) ||
		strings.Contains(name, "\\") || strings.ContainsRune(name, '\x00') {
		return nil, lValue("Archive contains an unsafe path")
	}
	var parts []string
	for _, part := range strings.Split(name, "/") {
		if part == ".." {
			return nil, lValue("Archive contains an unsafe path")
		}
		if part != "" && part != "." {
			parts = append(parts, part)
		}
	}
	if len(parts) == 0 || len(parts) > 64 {
		return nil, lValue("Archive path is too long or empty")
	}
	for _, part := range parts {
		if len(part) > 255 {
			return nil, lValue("Archive path is too long or empty")
		}
	}
	return parts, nil
}

func (e *luantiExtractor) ensureDirs(parts []string) (string, error) {
	current := e.root
	for _, part := range parts {
		current = filepath.Join(current, part)
		if fi, err := os.Lstat(current); err == nil {
			if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
				return "", lValue("Archive directory conflicts with an existing path")
			}
		} else {
			if err := os.Mkdir(current, 0755); err != nil {
				return "", luantiOSError(err)
			}
			e.createdDirs = append(e.createdDirs, current)
		}
	}
	return current, nil
}

func (e *luantiExtractor) writeFile(name string, source io.Reader, size int64, mode os.FileMode) error {
	parts, err := luantiArchiveParts(name)
	if err != nil {
		return err
	}
	if size < 0 || size > luantiMaxArchiveMember {
		return lValue("Archive member exceeds size limits")
	}
	e.expanded += size
	if e.expanded > luantiMaxArchiveBytes {
		return lValue("Expanded archive exceeds 512 MiB")
	}
	parent, err := e.ensureDirs(parts[:len(parts)-1])
	if err != nil {
		return err
	}
	target := filepath.Join(parent, parts[len(parts)-1])
	if _, err := os.Lstat(target); err == nil {
		return lValue("Archive contains duplicate paths")
	}
	fileMode := mode & 0755
	f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
	if err != nil {
		return luantiOSError(err)
	}
	e.created = append(e.created, target)
	copied, copyErr := io.Copy(f, io.LimitReader(source, size+1))
	if copyErr == nil && copied != size {
		copyErr = lValue("Archive member size does not match header")
	}
	if copyErr == nil {
		copyErr = f.Sync()
	}
	if copyErr == nil {
		copyErr = f.Chmod(fileMode)
	}
	closeErr := f.Close()
	if copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		var le *luantiErr
		if errors.As(copyErr, &le) {
			return le
		}
		return &luantiErr{status: 500, msg: "Luanti operation failed safely"}
	}
	return nil
}

func (e *luantiExtractor) cleanup() {
	for i := len(e.created) - 1; i >= 0; i-- {
		_ = os.Remove(e.created[i])
	}
	for i := len(e.createdDirs) - 1; i >= 0; i-- {
		_ = os.Remove(e.createdDirs[i])
	}
}

// luantiExtractArchive mirrors _extract_archive_safe(): zip or tar
// (plain/gzip/bzip2; xz is not in the Go standard library and is rejected
// explicitly), bounded entries and expanded size, no links or specials.
func luantiExtractArchive(archivePath, destination string) error {
	extractor := &luantiExtractor{root: realpathLoose(destination)}
	err := extractor.extract(archivePath)
	if err == nil && len(extractor.createdDirs) == 0 && len(extractor.created) == 0 {
		err = lValue("Archive contains no installable files")
	}
	if err != nil {
		extractor.cleanup()
	}
	return err
}

func (e *luantiExtractor) extract(archivePath string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return luantiOSError(err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return luantiOSError(err)
	}
	if zipReader, err := zip.NewReader(f, fi.Size()); err == nil {
		return e.extractZip(zipReader)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return luantiOSError(err)
	}
	buffered := bufio.NewReader(f)
	magic, _ := buffered.Peek(6)
	var source io.Reader = buffered
	switch {
	case len(magic) >= 2 && magic[0] == 0x1f && magic[1] == 0x8b:
		gz, err := gzip.NewReader(buffered)
		if err != nil {
			return luantiOSError(err)
		}
		defer gz.Close()
		source = gz
	case len(magic) >= 3 && string(magic[:3]) == "BZh":
		source = bzip2.NewReader(buffered)
	case len(magic) >= 6 && bytes.Equal(magic, []byte{0xfd, '7', 'z', 'X', 'Z', 0x00}):
		return lValue("XZ tar archives are not supported by the Go backend; use .tar.gz, .tar.bz2, .tar or .zip")
	}
	return e.extractTar(tar.NewReader(source))
}

func (e *luantiExtractor) extractZip(reader *zip.Reader) error {
	if len(reader.File) > luantiMaxArchiveFiles {
		return lValue("Archive exceeds the 5,000-entry limit")
	}
	for _, entry := range reader.File {
		e.count++
		if e.count > luantiMaxArchiveFiles {
			return lValue("Archive exceeds the 5,000-entry limit")
		}
		parts, err := luantiArchiveParts(entry.Name)
		if err != nil {
			return err
		}
		mode := (entry.ExternalAttrs >> 16) & 0xffff
		kind := mode & 0o170000
		if kind != 0 && kind != 0o100000 && kind != 0o040000 {
			return lValue("Archive links and special files are not accepted")
		}
		if strings.HasSuffix(entry.Name, "/") || kind == 0o040000 {
			if _, err := e.ensureDirs(parts); err != nil {
				return err
			}
			continue
		}
		source, err := entry.Open()
		if err != nil {
			return &luantiErr{status: 500, msg: "Luanti operation failed safely"}
		}
		fileMode := os.FileMode(mode & 0o777)
		if fileMode == 0 {
			fileMode = 0644
		}
		err = e.writeFile(entry.Name, source, int64(entry.UncompressedSize64), fileMode)
		_ = source.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func (e *luantiExtractor) extractTar(reader *tar.Reader) error {
	for {
		header, err := reader.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return &luantiErr{status: 500, msg: "Luanti operation failed safely"}
		}
		e.count++
		if e.count > luantiMaxArchiveFiles {
			return lValue("Archive exceeds the 5,000-entry limit")
		}
		parts, err := luantiArchiveParts(header.Name)
		if err != nil {
			return err
		}
		switch header.Typeflag {
		case tar.TypeDir:
			if _, err := e.ensureDirs(parts); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := e.writeFile(header.Name, reader, header.Size, os.FileMode(header.Mode&0o777)); err != nil {
				return err
			}
		default:
			return lValue("Archive links and special files are not accepted")
		}
	}
}

func (m *luantiManager) backupItem(categoryValue, nameValue any) (map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.backupItemLocked(categoryValue, nameValue)
}

func (m *luantiManager) backupItemLocked(categoryValue, nameValue any) (map[string]any, error) {
	if m.isRunningLocked() {
		return nil, lValue("Stop the Luanti server before creating a consistent backup")
	}
	category, _ := categoryValue.(string)
	name, _ := nameValue.(string)
	source, err := m.itemPathLocked(category, name, category != "userdata")
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(m.backupDir(), 0700); err != nil {
		return nil, luantiOSError(err)
	}
	stamp := time.Now().UTC().Format("20060102T150405Z")
	archiveName := fmt.Sprintf("%s-%s-%s.tar.gz", category, name, stamp)
	archivePath := filepath.Join(m.backupDir(), archiveName)
	if _, err := os.Lstat(archivePath); err == nil {
		archiveName = fmt.Sprintf("%s-%s-%s-%s.tar.gz", category, name, stamp, randomID()[:8])
		archivePath = filepath.Join(m.backupDir(), archiveName)
	}
	count, expanded, err := luantiWriteBackupArchive(source, name, archivePath)
	if err != nil {
		_ = os.Remove(archivePath)
		return nil, err
	}
	fi, err := os.Stat(archivePath)
	if err != nil {
		_ = os.Remove(archivePath)
		return nil, luantiOSError(err)
	}
	if fi.Size() > luantiMaxArchiveBytes {
		_ = os.Remove(archivePath)
		return nil, lValue("Compressed backup exceeds 512 MiB")
	}
	_ = os.Chmod(archivePath, 0600)
	return map[string]any{
		"name":          archiveName,
		"path":          archivePath,
		"download_url":  "/api/luanti/backup?name=" + archiveName,
		"entries":       count,
		"bytes":         expanded,
		"archive_bytes": fi.Size(),
	}, nil
}

func luantiWriteBackupArchive(source, name, archivePath string) (int, int64, error) {
	out, err := os.OpenFile(archivePath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return 0, 0, luantiOSError(err)
	}
	gz, err := gzip.NewWriterLevel(out, gzip.BestCompression)
	if err != nil {
		_ = out.Close()
		return 0, 0, err
	}
	writer := tar.NewWriter(gz)
	owners := luantiTarOwners()
	count := 0
	var expanded int64
	addFile := func(path, arcName string, fi os.FileInfo) error {
		header, err := tar.FileInfoHeader(fi, "")
		if err != nil {
			return err
		}
		header.Name = arcName
		owners.fill(header)
		if err := writer.WriteHeader(header); err != nil {
			return err
		}
		if fi.IsDir() {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(writer, f)
		closeErr := f.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	}
	sourceInfo, err := os.Lstat(source)
	if err != nil {
		_ = writer.Close()
		_ = gz.Close()
		_ = out.Close()
		return 0, 0, luantiOSError(err)
	}
	if sourceInfo.Mode().IsRegular() {
		count, expanded = 1, sourceInfo.Size()
		if expanded > luantiMaxArchiveBytes {
			err = lValue("Backup exceeds the 512 MiB content limit")
		} else {
			err = addFile(source, name, sourceInfo)
		}
	} else {
		var walk func(dir, arcDir string) error
		walk = func(dir, arcDir string) error {
			entries, err := os.ReadDir(dir)
			if err != nil {
				return luantiOSError(err)
			}
			var dirs, files []os.DirEntry
			for _, entry := range entries {
				if entry.Type()&os.ModeSymlink != 0 {
					continue
				}
				if entry.IsDir() {
					dirs = append(dirs, entry)
				} else {
					files = append(files, entry)
				}
			}
			sort.Slice(dirs, func(i, j int) bool { return dirs[i].Name() < dirs[j].Name() })
			sort.Slice(files, func(i, j int) bool { return files[i].Name() < files[j].Name() })
			if arcDir != name {
				fi, err := os.Lstat(dir)
				if err != nil {
					return luantiOSError(err)
				}
				if err := addFile(dir, arcDir+"/", fi); err != nil {
					return luantiOSError(err)
				}
				count++
			}
			for _, entry := range files {
				path := filepath.Join(dir, entry.Name())
				fi, err := os.Lstat(path)
				if err != nil {
					return luantiOSError(err)
				}
				if !fi.Mode().IsRegular() {
					continue
				}
				expanded += fi.Size()
				count++
				if count > luantiMaxArchiveFiles || expanded > luantiMaxArchiveBytes {
					return lValue("Backup exceeds archive entry or 512 MiB content limits")
				}
				if err := addFile(path, arcDir+"/"+entry.Name(), fi); err != nil {
					return luantiOSError(err)
				}
			}
			for _, entry := range dirs {
				if err := walk(filepath.Join(dir, entry.Name()), arcDir+"/"+entry.Name()); err != nil {
					return err
				}
			}
			return nil
		}
		err = walk(source, name)
	}
	if closeErr := writer.Close(); err == nil {
		err = closeErr
	}
	if closeErr := gz.Close(); err == nil {
		err = closeErr
	}
	if syncErr := out.Sync(); err == nil {
		err = syncErr
	}
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		var le *luantiErr
		if errors.As(err, &le) {
			return 0, 0, le
		}
		return 0, 0, luantiOSError(err)
	}
	return count, expanded, nil
}

type luantiOwners struct {
	users  map[int]string
	groups map[int]string
}

func luantiTarOwners() luantiOwners {
	owners := luantiOwners{users: map[int]string{}, groups: map[int]string{}}
	if accounts, err := luantiParsePasswd(); err == nil {
		for _, account := range accounts {
			if _, present := owners.users[account.uid]; !present {
				owners.users[account.uid] = account.name
			}
		}
	}
	if data, err := os.ReadFile(luantiGroupPath); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			parts := strings.Split(line, ":")
			if len(parts) >= 3 {
				if gid, err := strconv.Atoi(parts[2]); err == nil {
					if _, present := owners.groups[gid]; !present {
						owners.groups[gid] = parts[0]
					}
				}
			}
		}
	}
	return owners
}

func (o luantiOwners) fill(header *tar.Header) {
	header.Uname = o.users[header.Uid]
	header.Gname = o.groups[header.Gid]
}

func (m *luantiManager) deleteItem(categoryValue, nameValue any) (map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.isRunningLocked() {
		return nil, lValue("Stop the Luanti server before deleting content")
	}
	category, _ := categoryValue.(string)
	name, _ := nameValue.(string)
	if category == "userdata" {
		return nil, lValue("Direct deletion of user-data items is disabled; create and verify a backup first")
	}
	path, err := m.itemPathLocked(category, name, true)
	if err != nil {
		return nil, err
	}
	if category == "worlds" && name == m.prefs.SelectedWorld {
		return nil, lValue("Select a different world before deleting the configured server world")
	}
	backup, err := m.backupItemLocked(category, name)
	if err != nil {
		return nil, err
	}
	if err := os.RemoveAll(path); err != nil {
		return nil, luantiOSError(err)
	}
	return map[string]any{"deleted": name, "kind": category, "backup": backup}, nil
}

func (m *luantiManager) backupPath(name string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !luantiValidName(name) || !strings.HasSuffix(name, ".tar.gz") {
		return "", lValue("Invalid Luanti backup name")
	}
	path := filepath.Join(m.backupDir(), name)
	fi, err := os.Lstat(path)
	if err != nil {
		return "", luantiOSError(err)
	}
	if !fi.Mode().IsRegular() || fi.Size() > luantiMaxArchiveBytes {
		return "", lValue("Luanti backup file is invalid")
	}
	return path, nil
}

func (m *luantiManager) listBackups() ([]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := []any{}
	if m.demo {
		return result, nil
	}
	if fi, err := os.Stat(m.backupDir()); err != nil || !fi.IsDir() {
		return result, nil
	}
	entries, err := os.ReadDir(m.backupDir())
	if err != nil {
		return nil, luantiOSError(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.SliceStable(names, func(i, j int) bool {
		return strings.ToLower(names[i]) > strings.ToLower(names[j])
	})
	for _, name := range names {
		if !luantiValidName(name) || !strings.HasSuffix(name, ".tar.gz") {
			continue
		}
		fi, err := os.Lstat(filepath.Join(m.backupDir(), name))
		if err == nil && fi.Mode().IsRegular() && fi.Size() <= luantiMaxArchiveBytes {
			result = append(result, map[string]any{
				"name":         name,
				"size":         fi.Size(),
				"modified":     fi.ModTime().Unix(),
				"download_url": "/api/luanti/backup?name=" + name,
			})
		}
	}
	return result, nil
}

func (m *luantiManager) logTail() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.demo {
		return "Demo mode: live Luanti logs are not read."
	}
	f, err := os.Open(m.logPath())
	if err != nil {
		return ""
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return ""
	}
	const maxBytes = 32768
	start := fi.Size() - maxBytes
	if start < 0 {
		start = 0
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return ""
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return ""
	}
	return strings.ToValidUTF8(string(data), "�")
}

// --- Process state, status and start/stop/restart ---

func luantiProcStartTicks(pid int) (int64, bool) {
	data, err := os.ReadFile(filepath.Join(luantiProcRoot, strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, false
	}
	text := string(data)
	index := strings.LastIndex(text, ")")
	if index < 0 || index+2 > len(text) {
		return 0, false
	}
	fields := strings.Fields(text[index+2:])
	if len(fields) <= 19 {
		return 0, false
	}
	ticks, err := strconv.ParseInt(fields[19], 10, 64)
	return ticks, err == nil
}

type luantiPidRecord struct {
	pid        int
	binary     string
	configPath string
	worldPath  string
	startTicks any
}

func (m *luantiManager) loadPidLocked() *luantiPidRecord {
	data, err := os.ReadFile(m.pidPath())
	if err != nil {
		return nil
	}
	var value map[string]any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&value); err != nil || value == nil {
		return nil
	}
	pid := 0
	switch raw := value["pid"].(type) {
	case json.Number:
		if f, err := raw.Float64(); err == nil {
			pid = int(f)
		}
	case string:
		pid, _ = strconv.Atoi(raw)
	}
	if pid <= 1 || pid == os.Getpid() {
		return nil
	}
	record := &luantiPidRecord{pid: pid, startTicks: value["start_ticks"]}
	record.binary, _ = value["binary"].(string)
	record.configPath, _ = value["config_path"].(string)
	record.worldPath, _ = value["world_path"].(string)
	return record
}

func (m *luantiManager) matchesProcessLocked(record *luantiPidRecord) bool {
	if record == nil || record.pid <= 1 {
		return false
	}
	expected, ok := record.startTicks.(json.Number)
	if !ok {
		return false
	}
	expectedTicks, err := expected.Int64()
	if err != nil {
		return false
	}
	ticks, ok := luantiProcStartTicks(record.pid)
	if !ok || ticks != expectedTicks {
		return false
	}
	data, err := os.ReadFile(filepath.Join(luantiProcRoot, strconv.Itoa(record.pid), "cmdline"))
	if err != nil {
		return false
	}
	if len(data) > 16384 {
		data = data[:16384]
	}
	var argv []string
	for _, item := range strings.Split(string(data), "\x00") {
		if item != "" {
			argv = append(argv, item)
		}
	}
	if len(argv) == 0 || realpathLoose(argv[0]) != realpathLoose(record.binary) {
		return false
	}
	hasConfig, hasWorld := false, false
	for _, item := range argv {
		if item == record.configPath {
			hasConfig = true
		}
		if item == record.worldPath {
			hasWorld = true
		}
	}
	return hasConfig && hasWorld
}

func (m *luantiManager) processRecordLocked() *luantiPidRecord {
	record := m.loadPidLocked()
	if record != nil && m.matchesProcessLocked(record) {
		return record
	}
	if record != nil {
		_ = os.Remove(m.pidPath())
	}
	return nil
}

func (m *luantiManager) isRunning() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.isRunningLocked()
}

func (m *luantiManager) isRunningLocked() bool {
	if m.demo {
		return false
	}
	if m.proc != nil {
		select {
		case <-m.proc.done:
		default:
			return true
		}
	}
	return m.processRecordLocked() != nil
}

func (m *luantiManager) pathStatusLocked() map[string]any {
	result := map[string]any{}
	for _, field := range luantiPathFields {
		path := m.prefs.pathField(field)
		check := path
		if field == "binary_path" || field == "config_path" {
			check = filepath.Dir(path)
		}
		_, existsErr := os.Stat(path)
		dirInfo, dirErr := os.Stat(check)
		writable := dirErr == nil && dirInfo.IsDir() && syscall.Access(check, 0x2) == nil
		_, isDirErr := os.Stat(path)
		isDir := false
		if isDirErr == nil {
			if fi, err := os.Stat(path); err == nil {
				isDir = fi.IsDir()
			}
		}
		result[field] = map[string]any{
			"path":      path,
			"exists":    existsErr == nil,
			"directory": isDir,
			"writable":  writable,
		}
	}
	return result
}

func (m *luantiManager) status() (map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.statusLocked()
}

func (m *luantiManager) statusLocked() (map[string]any, error) {
	if m.demo {
		return map[string]any{
			"available": false, "running": false, "demo": true,
			"binary_path": m.prefs.BinaryPath, "binary_available": false,
			"selected_world": "", "port": 30000, "bind_address": "",
			"log_path": "", "paths": m.pathStatusLocked(),
			"note": "Demo data only; the NAS and any Luanti server are not inspected.",
		}, nil
	}
	record := m.processRecordLocked()
	binary := m.prefs.BinaryPath
	binaryAvailable := false
	if fi, err := os.Stat(binary); err == nil && fi.Mode().IsRegular() && syscall.Access(binary, 0x1) == nil {
		binaryAvailable = true
	}
	worlds, err := m.listCategoryLocked("worlds")
	if err != nil {
		return nil, err
	}
	selected := m.prefs.SelectedWorld
	worldExists := false
	for _, item := range worlds {
		if item.(map[string]any)["name"] == selected {
			worldExists = true
		}
	}
	config, err := m.readConfigLocked()
	if err != nil {
		return nil, err
	}
	_, _, accountErr := luantiAccountEntry(m.prefs.RunAsUser)
	var pid any
	if record != nil {
		pid = record.pid
	}
	note := ""
	if !binaryAvailable {
		note = "Luanti server executable was not found at the configured path."
	}
	return map[string]any{
		"available": binaryAvailable, "running": record != nil, "demo": false,
		"binary_path": binary, "binary_available": binaryAvailable, "pid": pid,
		"selected_world": selected, "world_exists": worldExists,
		"port": config["port"], "bind_address": config["bind_address"],
		"run_as_user": m.prefs.RunAsUser, "account_valid": accountErr == nil,
		"log_path": m.logPath(), "paths": m.pathStatusLocked(), "note": note,
	}, nil
}

func (m *luantiManager) snapshot() (map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.demo {
		status, err := m.statusLocked()
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"demo":   true,
			"status": status,
			"config": map[string]any{
				"content":      "# Ukázkové nastavení\nport = 30000\nbind_address = \n",
				"port":         30000,
				"bind_address": "",
				"has_secrets":  false,
			},
			"paths":        m.prefs.toMap(),
			"run_as_users": []any{},
			"games":        []any{},
			"worlds":       []any{},
			"mods":         []any{},
			"skins":        []any{},
			"userdata":     []any{},
			"note":         "Ukázková data; soubory NAS ani Luanti instalace se nečtou.",
		}, nil
	}
	status, err := m.statusLocked()
	if err != nil {
		return nil, err
	}
	config, err := m.readConfigLocked()
	if err != nil {
		return nil, err
	}
	users, err := m.runAsUsersLocked()
	if err != nil {
		return nil, err
	}
	snapshot := map[string]any{
		"demo":         false,
		"status":       status,
		"config":       config,
		"paths":        m.prefs.toMap(),
		"run_as_users": users,
		"note":         "",
	}
	for _, category := range []string{"games", "worlds", "mods", "skins", "userdata"} {
		items, err := m.listCategoryLocked(category)
		if err != nil {
			return nil, err
		}
		snapshot[category] = items
	}
	return snapshot, nil
}

func (m *luantiManager) start() (map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.startLocked()
}

func (m *luantiManager) startLocked() (map[string]any, error) {
	if m.demo {
		return nil, lValue("Demo mode does not start Luanti")
	}
	if m.isRunningLocked() {
		return nil, lValue("Luanti server is already running")
	}
	entry, groups, err := luantiAccountEntry(m.prefs.RunAsUser)
	if err != nil {
		return nil, err
	}
	binary, err := m.validatePath(m.prefs.BinaryPath, false)
	if err != nil {
		return nil, err
	}
	if fi, err := os.Stat(binary); err != nil || !fi.Mode().IsRegular() || syscall.Access(binary, 0x1) != nil {
		return nil, lValue("Configured Luanti binary is not an executable regular file")
	}
	if err := luantiAccountAccess(binary, entry, groups, 0x1); err != nil {
		return nil, err
	}
	worldName := m.prefs.SelectedWorld
	if worldName == "" {
		return nil, lValue("Select a world before starting the server")
	}
	worldPath, err := m.itemPathLocked("worlds", worldName, true)
	if err != nil {
		return nil, err
	}
	gameID := m.worldGameIDLocked(worldName)
	if gameID == "" {
		return nil, lValue("Selected world has no valid gameid in world.mt")
	}
	if _, err := m.resolveGameLocked(gameID); err != nil {
		return nil, err
	}
	configPath, err := m.validatePath(m.prefs.ConfigPath, true)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(configPath); os.IsNotExist(err) {
		if _, err := m.saveConfigLocked("", m.prefs.Port, m.prefs.BindAddress, false); err != nil {
			return nil, err
		}
	}
	userPath, err := m.validatePath(m.prefs.UserPath, true)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(userPath); os.IsNotExist(err) {
		if err := os.MkdirAll(filepath.Dir(userPath), 0755); err != nil {
			return nil, luantiOSError(err)
		}
		if err := os.Mkdir(userPath, 0700); err != nil {
			return nil, luantiOSError(err)
		}
		if err := os.Chown(userPath, entry.uid, entry.gid); err != nil {
			return nil, luantiOSError(err)
		}
	}
	if fi, err := os.Stat(userPath); err != nil || !fi.IsDir() {
		return nil, lValue("Configured Luanti user-data path is not a directory")
	}
	if err := luantiAccountAccess(userPath, entry, groups, 0x7); err != nil {
		return nil, err
	}
	gamesPath, err := m.categoryRootLocked("games", false)
	if err != nil {
		return nil, err
	}
	modsPath, err := m.categoryRootLocked("mods", false)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(modsPath, 0755); err != nil {
		return nil, luantiOSError(err)
	}
	if err := luantiAccountAccess(gamesPath, entry, groups, 0x5); err != nil {
		return nil, err
	}
	if err := luantiAccountAccess(modsPath, entry, groups, 0x5); err != nil {
		return nil, err
	}
	if err := luantiAccountAccess(worldPath, entry, groups, 0x7); err != nil {
		return nil, err
	}
	if err := m.setAuthOwnerLocked(configPath); err != nil {
		return nil, err
	}
	if err := luantiAccountAccess(configPath, entry, groups, 0x4); err != nil {
		return nil, err
	}
	logPath := m.logPath()
	if err := os.MkdirAll(filepath.Dir(logPath), 0700); err != nil {
		return nil, luantiOSError(err)
	}
	env := map[string]string{}
	for _, kv := range fixedEnv() {
		if key, value, ok := strings.Cut(kv, "="); ok {
			env[key] = value
		}
	}
	env["LUANTI_GAME_PATH"] = gamesPath
	env["MINETEST_GAME_PATH"] = gamesPath
	env["LUANTI_MOD_PATH"] = modsPath
	env["MINETEST_MOD_PATH"] = modsPath
	env["LUANTI_USER_PATH"] = userPath
	env["MINETEST_USER_PATH"] = userPath
	env["HOME"] = userPath
	env["USER"] = entry.name
	env["LOGNAME"] = entry.name
	argv := []string{binary}
	if base := strings.ToLower(filepath.Base(binary)); base == "luanti" || base == "minetest" {
		argv = append(argv, "--server")
	}
	argv = append(argv, "--config", configPath, "--world", worldPath, "--port", strconv.Itoa(m.prefs.Port))
	logFile, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		return nil, luantiOSError(err)
	}
	groupIDs := make([]uint32, 0, len(groups))
	for gid := range groups {
		groupIDs = append(groupIDs, uint32(gid))
	}
	sort.Slice(groupIDs, func(i, j int) bool { return groupIDs[i] < groupIDs[j] })
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = userPath
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	for key, value := range env {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid: true,
		Credential: &syscall.Credential{
			Uid:    uint32(entry.uid),
			Gid:    uint32(entry.gid),
			Groups: groupIDs,
		},
	}
	startErr := cmd.Start()
	_ = logFile.Close()
	if startErr != nil {
		return nil, luantiOSError(startErr)
	}
	proc := &luantiProcess{cmd: cmd, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		close(proc.done)
	}()
	time.Sleep(luantiStartWait)
	select {
	case <-proc.done:
		return nil, lRuntime("Luanti exited during startup; inspect the server log")
	default:
	}
	var startTicks any
	if ticks, ok := luantiProcStartTicks(cmd.Process.Pid); ok {
		startTicks = ticks
	}
	record := map[string]any{
		"pid":         cmd.Process.Pid,
		"binary":      realpathLoose(binary),
		"config_path": configPath,
		"world_path":  worldPath,
		"start_ticks": startTicks,
		"started_at":  time.Now().UTC().Format("2006-01-02T15:04:05Z"),
	}
	data, err := json.Marshal(record)
	if err != nil {
		return nil, err
	}
	m.proc = proc
	if err := luantiWriteAtomic(m.pidPath(), data, 0600); err != nil {
		// Do not leave an unmanaged server behind.
		_ = cmd.Process.Kill()
		<-proc.done
		m.proc = nil
		return nil, err
	}
	return map[string]any{
		"running": true, "pid": cmd.Process.Pid, "world": worldName,
		"port": m.prefs.Port, "log_path": logPath,
	}, nil
}

func (m *luantiManager) stop() (map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stopLocked(12 * time.Second)
}

func (m *luantiManager) stopLocked(timeout time.Duration) (map[string]any, error) {
	if m.demo {
		return nil, lValue("Demo mode does not stop Luanti")
	}
	record := m.processRecordLocked()
	if record == nil {
		m.proc = nil
		return map[string]any{"running": false, "already_stopped": true}, nil
	}
	pid := record.pid
	var proc *luantiProcess
	if m.proc != nil && m.proc.cmd.Process != nil && m.proc.cmd.Process.Pid == pid {
		proc = m.proc
	}
	if !m.matchesProcessLocked(record) {
		return nil, lValue("Luanti process identity changed; refusing to signal it")
	}
	stillRunning := func() bool {
		if proc != nil {
			select {
			case <-proc.done:
				return false
			default:
				return true
			}
		}
		return m.matchesProcessLocked(record)
	}
	waitForExit := func(limit time.Duration) {
		deadline := time.Now().Add(limit)
		for time.Now().Before(deadline) {
			if !stillRunning() {
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	if err := syscall.Kill(pid, syscall.SIGINT); err != nil {
		return nil, luantiOSError(err)
	}
	waitForExit(timeout)
	if stillRunning() {
		if m.matchesProcessLocked(record) {
			_ = syscall.Kill(pid, syscall.SIGTERM)
		}
		waitForExit(3 * time.Second)
	}
	if stillRunning() && m.matchesProcessLocked(record) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		if proc != nil {
			select {
			case <-proc.done:
			case <-time.After(3 * time.Second):
			}
		}
	}
	m.proc = nil
	_ = os.Remove(m.pidPath())
	return map[string]any{"running": false, "stopped": true, "pid": pid}, nil
}

func (m *luantiManager) restart() (map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.stopLocked(12 * time.Second); err != nil {
		return nil, err
	}
	return m.startLocked()
}
