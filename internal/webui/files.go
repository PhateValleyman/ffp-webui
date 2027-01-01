package webui

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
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

// Fixed target paths and binaries. They are variables so tests can point
// them at fixtures; production values match the Python constants.
var (
	ffpRoot         = "/ffp"
	fileManagerRoot = "/"
	stateRootPath   = "/ffp/var/ffp-webui"
	rootHomePath    = "/ffp/home/root"
	profileDirPath  = "/ffp/etc/profile.d"
	sshdConfigPath  = "/ffp/etc/ssh/sshd_config"
	sshConfigPath   = "/ffp/etc/ssh/ssh_config"
	sshdBinaryPath  = "/ffp/sbin/sshd"
	packageDBDir    = "/ffp/funpkg/installed"
)

// shCommand resolves the shell for script execution; tests replace it.
var shCommand = commandPath

var textExtensions = map[string]bool{
	".txt": true, ".conf": true, ".cfg": true, ".ini": true, ".json": true,
	".yaml": true, ".yml": true, ".toml": true, ".md": true, ".sh": true,
	".profile": true, ".log": true, ".list": true, ".xml": true, ".html": true,
	".css": true, ".js": true, ".service": true, ".cron": true, ".tab": true,
}

var imageExtensions = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true, ".bmp": true,
}

var videoExtensions = map[string]bool{
	".mp4": true, ".m4v": true, ".webm": true, ".mov": true, ".ogv": true, ".ogg": true, ".mkv": true,
}

// previewContentTypes mirrors Python mimetypes.guess_type for the preview
// extensions, including .ogg mapping to audio/ogg (then rejected as a
// non-image/video type, exactly like Python).
var previewContentTypes = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
	".gif": "image/gif", ".webp": "image/webp", ".bmp": "image/bmp",
	".mp4": "video/mp4", ".m4v": "video/mp4", ".webm": "video/webm",
	".mov": "video/quicktime", ".ogv": "video/ogg", ".ogg": "audio/ogg",
	".mkv": "video/x-matroska",
}

func textExtension(name string) bool {
	return textExtensions[strings.ToLower(filepath.Ext(name))]
}

func isManagedSSHConfig(path string) bool {
	clean := filepath.Clean(path)
	for _, target := range []string{sshdConfigPath, sshConfigPath,
		evalSymlinksOrSelf(sshdConfigPath), evalSymlinksOrSelf(sshConfigPath)} {
		if clean == target {
			return true
		}
	}
	return false
}

func profileFixedPaths() []string {
	return []string{
		filepath.Join(rootHomePath, ".profile"),
		filepath.Join(rootHomePath, ".bashrc"),
		filepath.Join(ffpRoot, "etc/profile"),
		filepath.Join(ffpRoot, "etc/bash.bashrc"),
	}
}

// profileAliases maps a resolved /ffp path back to its logical alias, like
// the Python environment-profile helpers.
func profileAliases(path string) []string {
	clean := filepath.Clean(path)
	aliases := []string{clean}
	realRoot := evalSymlinksOrSelf(ffpRoot)
	if clean == realRoot || strings.HasPrefix(clean, realRoot+string(os.PathSeparator)) {
		aliases = append(aliases, ffpRoot+clean[len(realRoot):])
	}
	return aliases
}

func isFixedEnvironmentProfile(path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	for _, alias := range profileAliases(path) {
		for _, fixed := range profileFixedPaths() {
			if alias == fixed {
				return true
			}
		}
	}
	return false
}

func isEnvironmentProfilePath(path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	for _, alias := range profileAliases(path) {
		for _, fixed := range profileFixedPaths() {
			if alias == fixed {
				return true
			}
		}
		if filepath.Dir(alias) == profileDirPath && strings.HasSuffix(alias, ".sh") &&
			allowedName(filepath.Base(alias)) {
			return true
		}
	}
	return false
}

// isTextEditablePath mirrors Python is_text_editable_path().
func isTextEditablePath(path string) bool {
	return textExtension(path) || isManagedSSHConfig(path) || isEnvironmentProfilePath(path)
}

// isSensitivePath mirrors Python is_sensitive().
func isSensitivePath(path string) bool {
	p := strings.ToLower(filepath.Clean(path))
	base := strings.ToLower(filepath.Base(p))
	for _, protected := range []string{packageDBDir, "/ffp/var/packages"} {
		protected = strings.ToLower(filepath.Clean(protected))
		if p == protected || strings.HasPrefix(p, protected+string(os.PathSeparator)) {
			return true
		}
	}
	if p == strings.ToLower(envFilePath) || strings.HasSuffix(p, "/ffp/etc/ffp-webui/environment") {
		return true
	}
	if strings.Contains(p, "/.ssh/") {
		return true
	}
	switch base {
	case ".env", "identity", "shadow", "gshadow", "shadow-", "gshadow-", ".htpasswd":
		return true
	}
	if strings.HasPrefix(base, "id_rsa") || strings.HasPrefix(base, "id_ed25519") || strings.HasPrefix(base, "id_ecdsa") {
		return true
	}
	if strings.HasPrefix(base, "ssh_host_") && strings.HasSuffix(base, "_key") {
		return true
	}
	switch filepath.Ext(base) {
	case ".pem", ".key", ".p12", ".pfx", ".ppk", ".secret":
		return true
	}
	return false
}

func (a *App) stateRoots() []string {
	candidates := []string{filepath.Clean(a.cfg.StateDir), filepath.Clean(stateRootPath)}
	for _, root := range candidates {
		if resolved, err := filepath.EvalSymlinks(root); err == nil {
			candidates = append(candidates, filepath.Clean(resolved))
		}
	}
	seen := map[string]bool{}
	out := []string{}
	for _, root := range candidates {
		if !seen[root] {
			seen[root] = true
			out = append(out, root)
		}
	}
	return out
}

// isStatePath mirrors Python is_state_path(), extended with the configured
// state directory so tests and non-default configs stay protected.
func (a *App) isStatePath(path string) bool {
	candidate := filepath.Clean(path)
	for _, root := range a.stateRoots() {
		if candidate == root || strings.HasPrefix(candidate, root+string(os.PathSeparator)) {
			return true
		}
	}
	return false
}

// containsStatePath mirrors Python contains_state_path().
func (a *App) containsStatePath(path string) bool {
	candidate := filepath.Clean(path)
	for _, root := range a.stateRoots() {
		if root == candidate || strings.HasPrefix(root, strings.TrimSuffix(candidate, "/")+"/") {
			return true
		}
	}
	return false
}

// securePath mirrors Python Backend.secure_path(): the filesystem root is
// browsable, the /ffp symlink alias is preserved, every other component
// must be a real non-symlink, and state/sensitive paths are private.
// Configured non-root allowed roots (used by tests) keep the same rules
// with the root's own symlink alias preserved. The second return value is
// the resolved boundary root.
func (a *App) securePath(raw string, allowMissing bool) (string, string, error) {
	if raw == "" || strings.ContainsRune(raw, '\x00') || !filepath.IsAbs(raw) {
		return "", "", fmt.Errorf("absolute path required")
	}
	clean := filepath.Clean(raw)
	inRoot := false
	for _, root := range a.cfg.AllowedRoots {
		root = filepath.Clean(root)
		if root == "/" || clean == root || strings.HasPrefix(clean, root+string(os.PathSeparator)) {
			inRoot = true
			break
		}
		// The resolved form of a symlinked configured root is also inside.
		if resolved, err := filepath.EvalSymlinks(root); err == nil {
			if clean == resolved || strings.HasPrefix(clean, resolved+string(os.PathSeparator)) {
				inRoot = true
				break
			}
		}
	}
	if !inRoot {
		return "", "", fmt.Errorf("outside allowed filesystem root")
	}
	if a.isStatePath(clean) || isSensitivePath(clean) {
		return "", "", fmt.Errorf("private path")
	}

	// Pick the walk start and boundary. With the production root "/" the
	// /ffp alias is preserved exactly like Python; a configured root keeps
	// its own alias.
	var current, boundary string
	var parts []string
	rootIsSlash := len(a.cfg.AllowedRoots) == 1 && filepath.Clean(a.cfg.AllowedRoots[0]) == "/"
	switch {
	case rootIsSlash && (clean == ffpRoot || strings.HasPrefix(clean, ffpRoot+string(os.PathSeparator))):
		realRoot := evalSymlinksOrSelf(ffpRoot)
		if clean == ffpRoot {
			return realRoot, realRoot, nil
		}
		rel := strings.TrimPrefix(clean[len(ffpRoot):], string(os.PathSeparator))
		current, boundary = realRoot, realRoot
		parts = strings.Split(rel, string(os.PathSeparator))
	case rootIsSlash:
		if clean == fileManagerRoot {
			return fileManagerRoot, fileManagerRoot, nil
		}
		current, boundary = fileManagerRoot, fileManagerRoot
		parts = strings.Split(strings.TrimPrefix(clean, string(os.PathSeparator)), string(os.PathSeparator))
	default:
		matched := false
		for _, root := range a.cfg.AllowedRoots {
			root = filepath.Clean(root)
			rootResolved, err := filepath.EvalSymlinks(root)
			if err != nil {
				continue
			}
			var rel string
			switch {
			case clean == root:
				return rootResolved, rootResolved, nil
			case strings.HasPrefix(clean, root+string(os.PathSeparator)):
				rel = clean[len(root)+1:]
			case clean == rootResolved:
				return rootResolved, rootResolved, nil
			case strings.HasPrefix(clean, rootResolved+string(os.PathSeparator)):
				rel = clean[len(rootResolved)+1:]
			default:
				continue
			}
			current, boundary = rootResolved, rootResolved
			parts = strings.Split(rel, string(os.PathSeparator))
			matched = true
		}
		if !matched {
			return "", "", fmt.Errorf("outside allowed filesystem root")
		}
	}

	for idx, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", "", fmt.Errorf("invalid path component")
		}
		current = filepath.Join(current, part)
		fi, err := os.Lstat(current)
		if err != nil {
			if allowMissing && idx == len(parts)-1 {
				parent := evalSymlinksOrSelf(filepath.Dir(current))
				if parent != filepath.Dir(current) {
					return "", "", fmt.Errorf("symlink parent not allowed")
				}
				if isSensitivePath(current) {
					return "", "", fmt.Errorf("private path")
				}
				return current, boundary, nil
			}
			return "", "", err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", "", fmt.Errorf("symlink not allowed")
		}
		if idx < len(parts)-1 && !fi.IsDir() {
			return "", "", fmt.Errorf("not a directory")
		}
	}
	real := evalSymlinksOrSelf(current)
	if real != current || (boundary != fileManagerRoot && real != boundary &&
		!strings.HasPrefix(real, boundary+string(os.PathSeparator))) {
		return "", "", fmt.Errorf("path resolution escaped its root")
	}
	if a.isStatePath(real) || isSensitivePath(real) {
		return "", "", fmt.Errorf("private path")
	}
	return real, boundary, nil
}

// fileModeString mirrors Python stat.filemode() including setuid/setgid/
// sticky letters, which the shared humanMode helper does not render.
func fileModeString(mode os.FileMode) string {
	var b strings.Builder
	switch {
	case mode.IsDir():
		b.WriteByte('d')
	case mode&os.ModeSymlink != 0:
		b.WriteByte('l')
	case mode&os.ModeDevice != 0 && mode&os.ModeCharDevice != 0:
		b.WriteByte('c')
	case mode&os.ModeDevice != 0:
		b.WriteByte('b')
	case mode&os.ModeNamedPipe != 0:
		b.WriteByte('p')
	case mode&os.ModeSocket != 0:
		b.WriteByte('s')
	default:
		b.WriteByte('-')
	}
	perm := mode.Perm()
	const bits = "rwxrwxrwx"
	for i := 0; i < 9; i++ {
		if perm&(1<<uint(8-i)) == 0 {
			b.WriteByte('-')
			continue
		}
		b.WriteByte(bits[i])
	}
	out := []byte(b.String())
	if mode&os.ModeSetuid != 0 {
		if out[3] == 'x' {
			out[3] = 's'
		} else {
			out[3] = 'S'
		}
	}
	if mode&os.ModeSetgid != 0 {
		if out[6] == 'x' {
			out[6] = 's'
		} else {
			out[6] = 'S'
		}
	}
	if mode&os.ModeSticky != 0 {
		if out[9] == 'x' {
			out[9] = 't'
		} else {
			out[9] = 'T'
		}
	}
	return string(out)
}

// readReqJSON mirrors read_json plus the Python dispatch error mapping:
// OverflowError -> 413, ValueError -> 400 with the message.
func readReqJSON(w http.ResponseWriter, r *http.Request, limit int64) (map[string]any, bool) {
	obj, err := readJSONMap(r, limit)
	if err != nil {
		if errors.Is(err, errTooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
		} else {
			writeError(w, http.StatusBadRequest, truncateChars(err.Error(), 500))
		}
		return nil, false
	}
	return obj, true
}

// reqString returns a string field or the fallback when absent/not a string,
// mirroring req.get(key, fallback) followed by Python type failures at use.
func reqString(obj map[string]any, key, fallback string) string {
	if value, ok := strField(obj, key); ok {
		return value
	}
	return fallback
}

// uploadErrorStatus maps streamUpload failures like the Python handlers:
// overflow -> 413 (dispatch), existing target -> 409, validation -> 400
// with the message, anything else -> the handler's generic message.
func writeUploadError(w http.ResponseWriter, err error, existsMessage, genericMessage string) {
	switch {
	case errors.Is(err, errTooLarge):
		writeError(w, http.StatusRequestEntityTooLarge, "upload exceeds configured size limit")
	case errors.Is(err, fs.ErrExist):
		writeError(w, http.StatusConflict, existsMessage)
	case isUploadValidationError(err):
		writeError(w, http.StatusBadRequest, err.Error())
	default:
		writeError(w, http.StatusBadRequest, genericMessage)
	}
}

func isUploadValidationError(err error) bool {
	switch err.Error() {
	case "Upload body must use application/octet-stream",
		"Content-Length is required",
		"empty uploads are not accepted",
		"incomplete upload body",
		"absolute path required",
		"outside allowed filesystem root",
		"private path",
		"symlink not allowed",
		"symlink parent not allowed",
		"not a directory",
		"invalid path component",
		"path resolution escaped its root":
		return true
	}
	return false
}

// exactQuery mirrors the Python parse_qs checks: exactly the given keys,
// each with exactly one value.
func exactQuery(r *http.Request, keys ...string) (map[string]string, bool) {
	values := r.URL.Query()
	if len(values) != len(keys) {
		return nil, false
	}
	out := make(map[string]string, len(keys))
	for _, key := range keys {
		list, ok := values[key]
		if !ok || len(list) != 1 {
			return nil, false
		}
		out[key] = list[0]
	}
	return out, true
}

// handleFilesList mirrors Python files_list().
func (a *App) handleFilesList(w http.ResponseWriter, r *http.Request) {
	raw := queryOne(r, "path", fileManagerRoot)
	if a.cfg.DemoMode {
		clean := filepath.Clean(raw)
		entries := []map[string]any{}
		var names []string
		switch clean {
		case "/":
			names = []string{"bin", "etc", "ffp", "home", "tmp", "usr", "var"}
		case "/ffp":
			names = []string{"bin", "etc", "home", "start", "var"}
		}
		for _, name := range names {
			entries = append(entries, map[string]any{
				"name": name, "path": filepath.Join(clean, name), "directory": true,
				"symlink": false, "size": 0, "modified": "", "mode": "drwxr-xr-x",
				"editable": false,
			})
		}
		parent := ""
		if clean != "/" {
			parent = filepath.Dir(clean)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"path": clean, "parent": parent, "entries": entries, "demo": true,
		})
		return
	}
	path, _, err := a.securePath(raw, false)
	if err != nil {
		writeError(w, http.StatusBadRequest, "Directory is unavailable or outside allowed root")
		return
	}
	if fi, err := os.Stat(path); err != nil {
		writeError(w, http.StatusBadRequest, "Directory is unavailable or outside allowed root")
		return
	} else if !fi.IsDir() {
		writeError(w, http.StatusNotFound, "Directory not found")
		return
	}
	names, err := readDirNames(path)
	if err != nil {
		writeError(w, http.StatusBadRequest, "Directory is unavailable or outside allowed root")
		return
	}
	logical := filepath.Clean(raw)
	entries := []map[string]any{}
	for _, name := range names {
		if strings.HasPrefix(name, ".ffp-webui-upload-") || strings.HasPrefix(name, ".ffp-webui-sshd-check-") {
			continue
		}
		child := filepath.Join(path, name)
		logicalChild := filepath.Join(logical, name)
		if a.isStatePath(child) || isSensitivePath(logicalChild) || isSensitivePath(child) {
			continue
		}
		fi, err := os.Lstat(child)
		if err != nil {
			continue
		}
		symlink := fi.Mode()&os.ModeSymlink != 0
		ffpAlias := logical == "/" && name == "ffp" && symlink
		if ffpAlias {
			target, err := os.Stat(child)
			if err != nil || !target.IsDir() {
				ffpAlias = false
			} else {
				fi = target
				symlink = false
			}
		}
		directory := ffpAlias || (fi.IsDir() && !symlink)
		regular := !symlink && fi.Mode().IsRegular()
		entries = append(entries, map[string]any{
			"name": name, "path": logicalChild, "directory": directory,
			"regular": regular, "symlink": symlink, "size": fi.Size(),
			"modified": pythonTimestamp(fi.ModTime()), "mode": fileModeString(fi.Mode()),
			"editable": regular && isTextEditablePath(logicalChild),
		})
	}
	sort.SliceStable(entries, func(i, j int) bool {
		di, dj := entries[i]["directory"].(bool), entries[j]["directory"].(bool)
		if di != dj {
			return di
		}
		return strings.ToLower(entries[i]["name"].(string)) < strings.ToLower(entries[j]["name"].(string))
	})
	parent := ""
	if logical != "/" {
		parent = filepath.Dir(logical)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"path": logical, "parent": parent, "entries": entries,
	})
}

// handleFileRead mirrors Python file_read().
func (a *App) handleFileRead(w http.ResponseWriter, r *http.Request) {
	if a.cfg.DemoMode {
		writeError(w, http.StatusLocked, "Demo mode does not read host files")
		return
	}
	raw := queryOne(r, "path", "")
	fixedProfile := isFixedEnvironmentProfile(raw)
	path, _, err := a.securePath(raw, fixedProfile)
	if err != nil {
		writeError(w, http.StatusBadRequest, "File is outside allowed root or unavailable")
		return
	}
	if _, err := os.Stat(path); os.IsNotExist(err) && fixedProfile {
		writeJSON(w, http.StatusOK, map[string]any{
			"path": raw, "content": "", "size": 0, "exists": false,
		})
		return
	}
	fi, err := os.Stat(path)
	if err != nil {
		writeError(w, http.StatusBadRequest, "File is outside allowed root or unavailable")
		return
	}
	if !fi.Mode().IsRegular() || fi.Size() > 1<<20 {
		writeError(w, http.StatusBadRequest, "Only regular text files up to 1 MiB may be read")
		return
	}
	if !isTextEditablePath(path) {
		writeError(w, http.StatusUnsupportedMediaType, "File type is not enabled for the text editor")
		return
	}
	data, err := readFileLimited(path, (1<<20)+1)
	if err != nil {
		writeError(w, http.StatusBadRequest, "File is outside allowed root or unavailable")
		return
	}
	if strings.IndexByte(string(data), 0) >= 0 {
		writeError(w, http.StatusUnsupportedMediaType, "Binary file cannot be edited")
		return
	}
	if !utf8.Valid(data) {
		writeError(w, http.StatusUnsupportedMediaType, "File is not valid UTF-8 text")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"path": raw, "content": string(data), "size": len(data),
	})
}

func readFileLimited(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, limit))
}

var rangePattern = regexp.MustCompile(`^bytes=(\d*)-(\d*)$`)

// pythonQuote mirrors urllib.parse.quote with its default safe='/', used
// for Content-Disposition filenames.
func pythonQuote(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '_' || c == '.' || c == '-' || c == '~' || c == '/' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// streamFile mirrors Python stream_file(): single-range support, HEAD
// without a body, quoted filename.
func streamFile(w http.ResponseWriter, r *http.Request, path, contentType string, inline, ranges bool, downloadName string) {
	fi, err := os.Stat(path)
	if err != nil {
		writeError(w, http.StatusBadRequest, "File is outside allowed root or unavailable")
		return
	}
	size := fi.Size()
	start, end, status := int64(0), size-1, http.StatusOK
	if end < 0 {
		end = 0
	}
	rangeHeader := ""
	if ranges {
		rangeHeader = r.Header.Get("Range")
	}
	if rangeHeader != "" {
		match := rangePattern.FindStringSubmatch(strings.TrimSpace(rangeHeader))
		if match == nil || size == 0 {
			w.Header().Set("Content-Range", "bytes */"+strconv.FormatInt(size, 10))
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		first, last := match[1], match[2]
		if first != "" {
			start, _ = strconv.ParseInt(first, 10, 64)
			if last != "" {
				end, _ = strconv.ParseInt(last, 10, 64)
			} else {
				end = size - 1
			}
		} else {
			suffix, _ := strconv.ParseInt(last, 10, 64)
			if suffix < 1 {
				start, end = size, size-1
			} else {
				start = size - suffix
				if start < 0 {
					start = 0
				}
				end = size - 1
			}
		}
		if start >= size || end < start {
			w.Header().Set("Content-Range", "bytes */"+strconv.FormatInt(size, 10))
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		if end > size-1 {
			end = size - 1
		}
		status = http.StatusPartialContent
	}
	length := end - start + 1
	if length < 0 {
		length = 0
	}
	name := downloadName
	if name == "" {
		name = filepath.Base(path)
	}
	disposition := "attachment"
	if inline {
		disposition = "inline"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", disposition+"; filename=\""+pythonQuote(name)+"\"")
	w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	if ranges {
		w.Header().Set("Accept-Ranges", "bytes")
	}
	if status == http.StatusPartialContent {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
	}
	w.WriteHeader(status)
	if r.Method == http.MethodHead || length == 0 {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return
	}
	_, _ = io.CopyN(w, f, length)
}

// handleFileDownload mirrors Python file_download().
func (a *App) handleFileDownload(w http.ResponseWriter, r *http.Request) {
	if a.cfg.DemoMode {
		writeError(w, http.StatusLocked, "Demo mode does not download host files")
		return
	}
	raw := queryOne(r, "path", "")
	path, _, err := a.securePath(raw, false)
	if err != nil {
		writeError(w, http.StatusBadRequest, "File is outside allowed root or unavailable")
		return
	}
	fi, err := os.Stat(path)
	if err != nil {
		writeError(w, http.StatusBadRequest, "File is outside allowed root or unavailable")
		return
	}
	if !fi.Mode().IsRegular() || fi.Size() > maxArchiveExpanded {
		writeError(w, http.StatusBadRequest, "File unavailable or exceeds download limit")
		return
	}
	streamFile(w, r, path, "application/octet-stream", false, false, "")
}

// handleFilePreview mirrors Python file_preview().
func (a *App) handleFilePreview(w http.ResponseWriter, r *http.Request) {
	if a.cfg.DemoMode {
		writeError(w, http.StatusLocked, "Demo mode does not preview host files")
		return
	}
	raw := queryOne(r, "path", "")
	path, _, err := a.securePath(raw, false)
	if err != nil {
		writeError(w, http.StatusBadRequest, "Media file is outside allowed root or unavailable")
		return
	}
	fi, err := os.Stat(path)
	if err != nil {
		writeError(w, http.StatusBadRequest, "Media file is outside allowed root or unavailable")
		return
	}
	ext := strings.ToLower(filepath.Ext(path))
	if !fi.Mode().IsRegular() || fi.Size() > maxArchiveExpanded ||
		(!imageExtensions[ext] && !videoExtensions[ext]) {
		writeError(w, http.StatusUnsupportedMediaType, "Only supported image and video files may be previewed")
		return
	}
	contentType := previewContentTypes[ext]
	if contentType == "" {
		if ext == ".jpg" || ext == ".jpeg" {
			contentType = "image/jpeg"
		} else if ext == ".mp4" {
			contentType = "video/mp4"
		} else {
			contentType = "application/octet-stream"
		}
	}
	if !strings.HasPrefix(contentType, "image/") && !strings.HasPrefix(contentType, "video/") {
		writeError(w, http.StatusUnsupportedMediaType, "Unsupported preview media type")
		return
	}
	streamFile(w, r, path, contentType, true, true, "")
}

// handleFileArchive mirrors Python file_archive().
func (a *App) handleFileArchive(w http.ResponseWriter, r *http.Request) {
	if a.cfg.DemoMode {
		writeError(w, http.StatusLocked, "Demo mode does not archive host folders")
		return
	}
	raw := queryOne(r, "path", "")
	logical := filepath.Clean(raw)
	if logical == fileManagerRoot {
		writeError(w, http.StatusBadRequest, "Download a selected subfolder, not the entire filesystem root")
		return
	}
	path, _, err := a.securePath(raw, false)
	if err != nil {
		writeError(w, http.StatusBadRequest, "Directory could not be archived or exceeds the archive limits")
		return
	}
	if fi, err := os.Stat(path); err != nil || !fi.IsDir() {
		writeError(w, http.StatusBadRequest, "Only directories can be downloaded as archives")
		return
	}
	archivePath, cleanup, err := a.tempArchivePath("file-archive-")
	if err != nil {
		writeError(w, http.StatusBadRequest, "Directory could not be archived or exceeds the archive limits")
		return
	}
	defer cleanup()
	arcname := filepath.Base(strings.TrimSuffix(logical, string(os.PathSeparator)))
	if arcname == "" || arcname == "." || arcname == "/" {
		arcname = "root"
	}
	if _, err := a.createTarGz(path, archivePath, arcname); err != nil {
		writeError(w, http.StatusBadRequest, "Directory could not be archived or exceeds the archive limits")
		return
	}
	fi, err := os.Stat(archivePath)
	if err != nil {
		writeError(w, http.StatusBadRequest, "Directory could not be archived or exceeds the archive limits")
		return
	}
	a.audit(r, "file_archive_download", logical, "ok")
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+pythonQuote(arcname+".tar.gz")+"\"")
	w.Header().Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		if f, err := os.Open(archivePath); err == nil {
			_, _ = io.Copy(w, f)
			_ = f.Close()
		}
	}
}

// tempArchivePath creates an empty temp archive file in the state tmp dir,
// mirroring tempfile.mkstemp in state_path('tmp').
func (a *App) tempArchivePath(prefix string) (string, func(), error) {
	tmpDir := a.statePath("tmp")
	if err := os.MkdirAll(tmpDir, 0700); err != nil {
		return "", nil, err
	}
	path := filepath.Join(tmpDir, prefix+randomID()+".tar.gz")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", nil, err
	}
	_ = f.Close()
	return path, func() { _ = os.Remove(path) }, nil
}

// handleFileArchiveSelection mirrors Python file_archive_selection().
func (a *App) handleFileArchiveSelection(w http.ResponseWriter, r *http.Request) {
	if a.cfg.DemoMode {
		writeError(w, http.StatusLocked, "Demo mode does not archive host files")
		return
	}
	req, ok := readReqJSON(w, r, 32768)
	if !ok {
		return
	}
	rawPaths, isList := listField(req, "paths")
	if !isList || len(rawPaths) == 0 || len(rawPaths) > 100 {
		writeError(w, http.StatusBadRequest, "Select between 1 and 100 immediate directory entries")
		return
	}
	logicalPaths := make([]string, 0, len(rawPaths))
	for _, item := range rawPaths {
		if s, ok := item.(string); ok {
			logicalPaths = append(logicalPaths, filepath.Clean(s))
		} else {
			logicalPaths = append(logicalPaths, "")
		}
	}
	for _, logical := range logicalPaths {
		if logical == "" || logical == "/" || logical == "/ffp" {
			writeError(w, http.StatusForbidden, "Filesystem roots cannot be included in a selection archive")
			return
		}
	}
	seen := map[string]bool{}
	parents := map[string]bool{}
	for _, logical := range logicalPaths {
		seen[logical] = true
		parents[filepath.Dir(logical)] = true
	}
	if len(seen) != len(logicalPaths) || len(parents) != 1 {
		writeError(w, http.StatusBadRequest, "Selection must contain unique items from one directory")
		return
	}
	items := make([]tarSelectionItem, 0, len(logicalPaths))
	for _, logical := range logicalPaths {
		path, _, err := a.securePath(logical, false)
		if err != nil {
			writeError(w, http.StatusBadRequest, truncateChars(err.Error(), 400))
			return
		}
		if a.containsStatePath(path) {
			writeError(w, http.StatusForbidden, "WebUI state directory cannot be archived")
			return
		}
		fi, err := os.Lstat(path)
		if err != nil || !(fi.Mode().IsRegular() || fi.IsDir()) {
			writeError(w, http.StatusBadRequest, "Only regular files and directories can be archived")
			return
		}
		items = append(items, tarSelectionItem{path: path, name: filepath.Base(logical)})
	}
	archivePath, cleanup, err := a.tempArchivePath("selection-")
	if err != nil {
		writeError(w, http.StatusBadRequest, "Selection archive could not be created: "+truncateChars(err.Error(), 300))
		return
	}
	defer cleanup()
	if _, err := a.createTarGzSelection(items, archivePath); err != nil {
		writeError(w, http.StatusBadRequest, "Selection archive could not be created: "+truncateChars(err.Error(), 300))
		return
	}
	fi, err := os.Stat(archivePath)
	if err != nil {
		writeError(w, http.StatusBadRequest, "Selection archive could not be created: "+truncateChars(err.Error(), 300))
		return
	}
	a.audit(r, "file_archive_selection", strconv.Itoa(len(items))+" items", "ok")
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", "attachment; filename=\"selected-files.tar.gz\"")
	w.Header().Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
	w.WriteHeader(http.StatusOK)
	if f, err := os.Open(archivePath); err == nil {
		_, _ = io.Copy(w, f)
		_ = f.Close()
	}
}

// handleFileSave mirrors Python file_save().
func (a *App) handleFileSave(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readReqJSON(w, r, (1<<20)+4096)
	if !ok {
		return
	}
	raw := reqString(req, "path", "")
	content, contentOK := strField(req, "content")
	if _, present := req["content"]; present && !contentOK {
		writeError(w, http.StatusBadGateway, "File could not be safely backed up or saved")
		return
	}
	fixedProfile := isFixedEnvironmentProfile(raw)
	path, _, err := a.securePath(raw, fixedProfile)
	if err != nil {
		writeError(w, http.StatusBadGateway, "File could not be safely backed up or saved")
		return
	}
	fi, statErr := os.Stat(path)
	exists := statErr == nil
	var mode os.FileMode
	var uid, gid int
	hasOwner := false
	if exists {
		if !fi.Mode().IsRegular() || !isTextEditablePath(path) {
			writeError(w, http.StatusUnsupportedMediaType, "Only regular text files can be edited")
			return
		}
		mode = fi.Mode().Perm()
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			uid, gid, hasOwner = int(st.Uid), int(st.Gid), true
		}
	} else {
		parentFi, parentErr := os.Stat(filepath.Dir(path))
		if !fixedProfile || !isTextEditablePath(raw) || parentErr != nil || !parentFi.IsDir() {
			writeError(w, http.StatusNotFound, "Only designated missing profile files may be created")
			return
		}
		mode = 0644
	}
	data := []byte(content)
	if len(data) > 1<<20 || strings.IndexByte(content, 0) >= 0 {
		writeError(w, http.StatusRequestEntityTooLarge, "Text exceeds 1 MiB or contains NUL")
		return
	}
	if reqString(req, "confirm", "") != "SAVE "+filepath.Base(path) {
		writeError(w, http.StatusBadRequest, "Exact SAVE confirmation required")
		return
	}
	if path == evalSymlinksOrSelf(sshdConfigPath) {
		if fi, err := os.Stat(sshdBinaryPath); err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm()&0111 == 0 {
			writeError(w, http.StatusServiceUnavailable, "Target sshd validator is unavailable; configuration was not changed")
			return
		}
		if err := validateSSHDcandidate(path, data); err != nil {
			writeError(w, http.StatusUnprocessableEntity, "sshd -t rejected the candidate; no file was changed: "+truncateChars(err.Error(), 1200))
			return
		}
	}
	if exists {
		if _, err := a.backupFile(path, "file"); err != nil {
			writeError(w, http.StatusBadGateway, "File could not be safely backed up or saved")
			return
		}
	}
	if err := atomicWriteOwner(path, data, mode, uid, gid, hasOwner); err != nil {
		writeError(w, http.StatusBadGateway, "File could not be safely backed up or saved")
		return
	}
	a.audit(r, "file_save", path, "ok")
	backup := "not needed"
	if exists {
		backup = "created"
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": "true", "backup": backup, "created": !exists})
}

// validateSSHDcandidate mirrors Python validate_sshd_candidate().
func validateSSHDcandidate(path string, content []byte) error {
	if len(content) > 1<<20 || strings.IndexByte(string(content), 0) >= 0 {
		return fmt.Errorf("SSHD configuration must be UTF-8 text up to 1 MiB")
	}
	candidate := filepath.Join(filepath.Dir(path), ".ffp-webui-sshd-check-"+randomID())
	f, err := os.OpenFile(candidate, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(content)
	if writeErr == nil {
		writeErr = f.Sync()
	}
	closeErr := f.Close()
	if writeErr == nil {
		writeErr = closeErr
	}
	if writeErr != nil {
		_ = os.Remove(candidate)
		return writeErr
	}
	defer os.Remove(candidate)
	_, err = runFixed([]string{sshdBinaryPath, "-t", "-f", candidate}, 30*time.Second)
	return err
}

// handleFileUpload mirrors Python file_upload(): octet-stream body with
// path+name query values, never overwriting.
func (a *App) handleFileUpload(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	params, ok := exactQuery(r, "path", "name")
	if !ok {
		writeError(w, http.StatusBadRequest, "Upload requires exactly one path and name query value")
		return
	}
	name := safeFilename(params["name"])
	if name == "" || strings.HasSuffix(name, ".txz") || strings.HasSuffix(name, ".tgz") {
		writeError(w, http.StatusBadRequest, "Unsafe name; package archives belong in package staging")
		return
	}
	if _, _, err := a.securePath(params["path"], false); err != nil {
		writeUploadError(w, err, "File already exists; upload never overwrites", "Upload destination is invalid or upload failed")
		return
	}
	// Keep the user-visible /ffp path here; the canonical root may be a symlink on NSA320.
	target, _, err := a.securePath(filepath.Join(filepath.Clean(params["path"]), name), true)
	if err != nil {
		writeUploadError(w, err, "File already exists; upload never overwrites", "Upload destination is invalid or upload failed")
		return
	}
	size, err := a.streamUpload(r, target, a.cfg.MaxUploadBytes)
	if err != nil {
		writeUploadError(w, err, "File already exists; upload never overwrites", "Upload destination is invalid or upload failed")
		return
	}
	a.audit(r, "file_upload", target, "ok")
	writeJSON(w, http.StatusCreated, map[string]any{"path": target, "size": size, "ok": "true"})
}

// handleFileArchiveUpload mirrors Python file_archive_upload().
func (a *App) handleFileArchiveUpload(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	params, ok := exactQuery(r, "path", "name")
	if !ok {
		writeError(w, http.StatusBadRequest, "Archive upload requires exactly one path and name")
		return
	}
	name := safeFilename(params["name"])
	lower := strings.ToLower(name)
	accepted := false
	for _, suffix := range []string{".tar", ".tar.gz", ".tgz", ".tar.xz", ".txz", ".zip"} {
		if strings.HasSuffix(lower, suffix) {
			accepted = true
		}
	}
	if name == "" || !accepted {
		writeError(w, http.StatusBadRequest, "Only .tar, .tar.gz, .tgz, .tar.xz, .txz and .zip archives are accepted")
		return
	}
	destination, _, err := a.securePath(params["path"], false)
	if err != nil {
		writeUploadError(w, err, "", "Archive is invalid, unsafe or exceeds the extraction limits")
		return
	}
	if fi, err := os.Stat(destination); err != nil || !fi.IsDir() {
		writeError(w, http.StatusBadRequest, "Archive destination must be an existing directory")
		return
	}
	tmpDir := a.statePath("tmp")
	if err := os.MkdirAll(tmpDir, 0700); err != nil {
		writeError(w, http.StatusBadRequest, "Archive is invalid, unsafe or exceeds the extraction limits")
		return
	}
	tmpPath := filepath.Join(tmpDir, "archive-upload-"+randomID())
	defer os.Remove(tmpPath)
	uploaded, err := a.streamUpload(r, tmpPath, a.cfg.MaxUploadBytes)
	if err != nil {
		writeUploadError(w, err, "", "Archive is invalid, unsafe or exceeds the extraction limits")
		return
	}
	result, err := a.extractArchiveSafe(tmpPath, destination)
	if err != nil {
		if errors.Is(err, errArchiveExists) {
			writeError(w, http.StatusConflict, truncateChars(err.Error(), 300))
		} else if isArchiveValidationError(err) {
			writeError(w, http.StatusBadRequest, err.Error())
		} else {
			writeError(w, http.StatusBadRequest, "Archive is invalid, unsafe or exceeds the extraction limits")
		}
		return
	}
	a.audit(r, "file_archive_upload", params["path"], "ok")
	writeJSON(w, http.StatusCreated, map[string]any{
		"ok": true, "uploaded_bytes": uploaded, "extracted": result,
	})
}

func isArchiveValidationError(err error) bool {
	msg := err.Error()
	for _, prefix := range []string{
		"Archive contains", "Archive path", "Archive exceeds", "Expanded archive",
		"Archive member", "Archive links", "Archive conflicts", "Archives may not",
	} {
		if strings.HasPrefix(msg, prefix) {
			return true
		}
	}
	return false
}

// handleFileCreate mirrors Python file_create().
func (a *App) handleFileCreate(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readReqJSON(w, r, 4096)
	if !ok {
		return
	}
	rawDir := reqString(req, "path", "")
	kind := reqString(req, "kind", "")
	name := safeFilename(reqString(req, "name", ""))
	if name == "" || (kind != "file" && kind != "directory") {
		writeError(w, http.StatusBadRequest, "A safe name and kind=file|directory are required")
		return
	}
	parent, _, err := a.securePath(rawDir, false)
	if err != nil {
		writeError(w, http.StatusBadRequest, truncateChars(err.Error(), 400))
		return
	}
	if fi, err := os.Stat(parent); err != nil || !fi.IsDir() {
		writeError(w, http.StatusBadRequest, "Parent must be an existing directory")
		return
	}
	logicalTarget := filepath.Join(filepath.Clean(rawDir), name)
	target, _, err := a.securePath(logicalTarget, true)
	if err != nil {
		writeError(w, http.StatusBadRequest, truncateChars(err.Error(), 400))
		return
	}
	if _, err := os.Lstat(target); err == nil {
		writeError(w, http.StatusConflict, "A file or directory with that name already exists")
		return
	}
	if kind == "directory" {
		err = os.Mkdir(target, 0755)
	} else {
		var f *os.File
		f, err = os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
		if err == nil {
			err = f.Close()
		}
	}
	if err != nil {
		if os.IsExist(err) {
			writeError(w, http.StatusConflict, "A file or directory with that name already exists")
		} else {
			writeError(w, http.StatusBadRequest, "File or directory could not be created")
		}
		return
	}
	a.audit(r, "file_create_"+kind, logicalTarget, "ok")
	writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "path": logicalTarget, "kind": kind})
}

// handleFileRename mirrors Python file_rename().
func (a *App) handleFileRename(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readReqJSON(w, r, 4096)
	if !ok {
		return
	}
	raw := reqString(req, "path", "")
	name := safeFilename(reqString(req, "name", ""))
	if name == "" {
		writeError(w, http.StatusBadRequest, "A safe destination name is required")
		return
	}
	logical := filepath.Clean(raw)
	if logical == "/" || logical == "/ffp" {
		writeError(w, http.StatusForbidden, "Filesystem root and /ffp root cannot be renamed")
		return
	}
	source, _, err := a.securePath(raw, false)
	if err != nil {
		writeError(w, http.StatusBadRequest, truncateChars(err.Error(), 400))
		return
	}
	if a.containsStatePath(source) {
		writeError(w, http.StatusForbidden, "WebUI state directory and its ancestors cannot be renamed")
		return
	}
	fi, err := os.Lstat(source)
	if err != nil || !(fi.Mode().IsRegular() || fi.IsDir()) {
		writeError(w, http.StatusBadRequest, "Only regular files and directories can be renamed")
		return
	}
	if isManagedSSHConfig(source) {
		writeError(w, http.StatusForbidden, "Managed SSH configuration files cannot be renamed")
		return
	}
	destinationLogical := filepath.Join(filepath.Dir(logical), name)
	destination, _, err := a.securePath(destinationLogical, true)
	if err != nil {
		writeError(w, http.StatusBadRequest, truncateChars(err.Error(), 400))
		return
	}
	if _, err := os.Lstat(destination); err == nil {
		writeError(w, http.StatusConflict, "Destination already exists; rename never overwrites")
		return
	}
	if reqString(req, "confirm", "") != "RENAME "+logical+" -> "+name {
		writeError(w, http.StatusBadRequest, "Exact RENAME confirmation required")
		return
	}
	if err := os.Rename(source, destination); err != nil {
		writeError(w, http.StatusBadRequest, "File or directory could not be renamed")
		return
	}
	a.audit(r, "file_rename", logical, "ok")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": destinationLogical})
}

var chmodModePattern = regexp.MustCompile(`^[0-7]{3,4}$`)

// handleFileChmod mirrors Python file_chmod().
func (a *App) handleFileChmod(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readReqJSON(w, r, 4096)
	if !ok {
		return
	}
	raw := reqString(req, "path", "")
	rawMode, modeOK := strField(req, "mode")
	if !modeOK || !chmodModePattern.MatchString(rawMode) {
		writeError(w, http.StatusBadRequest, "Mode must be octal, for example 644 or 755")
		return
	}
	mode64, _ := strconv.ParseInt(rawMode, 8, 32)
	if mode64 > 0777 {
		writeError(w, http.StatusBadRequest, "Setuid and setgid bits are not accepted")
		return
	}
	path, _, err := a.securePath(raw, false)
	if err != nil {
		writeError(w, http.StatusBadRequest, truncateChars(err.Error(), 400))
		return
	}
	fi, err := os.Lstat(path)
	if err != nil || !(fi.Mode().IsRegular() || fi.IsDir()) {
		writeError(w, http.StatusBadRequest, "Only regular files and directories support chmod")
		return
	}
	if reqString(req, "confirm", "") != "CHMOD "+filepath.Clean(raw)+" "+rawMode {
		writeError(w, http.StatusBadRequest, "Exact CHMOD confirmation required")
		return
	}
	if err := os.Chmod(path, os.FileMode(mode64)); err != nil {
		writeError(w, http.StatusBadRequest, "Permissions could not be changed")
		return
	}
	a.audit(r, "file_chmod", filepath.Clean(raw), "ok")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": fmt.Sprintf("%04o", mode64)})
}

// handleFileRun mirrors Python file_run().
func (a *App) handleFileRun(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readReqJSON(w, r, 4096)
	if !ok {
		return
	}
	raw := reqString(req, "path", "")
	path, _, err := a.securePath(raw, false)
	if err != nil {
		writeError(w, http.StatusBadRequest, truncateChars(err.Error(), 400))
		return
	}
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() ||
		strings.ToLower(filepath.Ext(path)) != ".sh" || fi.Size() > 1<<20 {
		writeError(w, http.StatusBadRequest, "Only regular .sh scripts up to 1 MiB can be run")
		return
	}
	logical := filepath.Clean(raw)
	if reqString(req, "confirm", "") != "RUN "+logical {
		writeError(w, http.StatusBadRequest, "Exact script execution confirmation required")
		return
	}
	shell := shCommand("sh")
	if shell == "" {
		shell = "/bin/sh"
	}
	timeout := a.operationTimeout()
	if timeout > 300*time.Second {
		timeout = 300 * time.Second
	}
	job, err := a.jobs.start("run script "+logical, func() (string, error) {
		return runFixedIn([]string{shell, path}, timeout, filepath.Dir(path))
	})
	if err != nil {
		writeError(w, http.StatusConflict, truncateChars(err.Error(), 300))
		return
	}
	a.audit(r, "file_run_script", logical, "started")
	writeJSON(w, http.StatusAccepted, job)
}

// handleFileDelete mirrors Python file_delete().
func (a *App) handleFileDelete(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readReqJSON(w, r, 4096)
	if !ok {
		return
	}
	raw := reqString(req, "path", "")
	logical := filepath.Clean(raw)
	path, _, err := a.securePath(raw, false)
	if err != nil {
		writeError(w, http.StatusBadRequest, truncateChars(err.Error(), 400))
		return
	}
	if logical == "/" || logical == "/ffp" || path == evalSymlinksOrSelf(ffpRoot) {
		writeError(w, http.StatusForbidden, "Filesystem root and /ffp root cannot be deleted")
		return
	}
	if a.containsStatePath(path) {
		writeError(w, http.StatusForbidden, "WebUI state directory and its ancestors cannot be deleted")
		return
	}
	fi, err := os.Lstat(path)
	if err != nil || !(fi.Mode().IsRegular() || fi.IsDir()) {
		writeError(w, http.StatusBadRequest, "Only regular files and directories can be deleted")
		return
	}
	if isManagedSSHConfig(path) {
		writeError(w, http.StatusForbidden, "Managed SSH configuration files cannot be deleted through the file manager")
		return
	}
	basename := filepath.Base(strings.TrimSuffix(logical, string(os.PathSeparator)))
	isDirectory := fi.IsDir()
	phrase := "DELETE " + basename
	if isDirectory {
		phrase = "DELETE RECURSIVELY " + basename
	}
	if reqString(req, "confirm", "") != phrase {
		writeError(w, http.StatusBadRequest, "Exact DELETE confirmation required")
		return
	}
	var backupName string
	if isDirectory {
		if containsMountpoint(path) {
			writeError(w, http.StatusConflict, "Directory is or contains a mounted filesystem; unmount it before recursive deletion")
			return
		}
		backupDir := a.statePath("backups")
		if err := os.MkdirAll(backupDir, 0700); err != nil {
			writeError(w, http.StatusBadGateway, "File could not be backed up or deleted")
			return
		}
		backupPath := filepath.Join(backupDir, "directory-"+randomID()+randomID()+".tar.gz")
		arcname := basename
		if arcname == "" {
			arcname = "directory"
		}
		if _, err := a.createTarGz(path, backupPath, arcname); err != nil {
			writeError(w, http.StatusBadGateway, "File could not be backed up or deleted")
			return
		}
		if err := os.RemoveAll(path); err != nil {
			writeError(w, http.StatusBadGateway, "File could not be backed up or deleted")
			return
		}
		backupName = filepath.Base(backupPath)
	} else {
		if _, err := a.backupFile(path, "deleted"); err != nil {
			writeError(w, http.StatusBadGateway, "File could not be backed up or deleted")
			return
		}
		if err := os.Remove(path); err != nil {
			writeError(w, http.StatusBadGateway, "File could not be backed up or deleted")
			return
		}
		backupName = "created"
	}
	a.audit(r, "file_delete", path, "ok")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "backup": backupName})
}

// copyLimitedFile mirrors Python copy_exclusive(): bounded copy to a new
// file that must not already exist.
func copyLimitedFile(path string, src io.Reader, limit int64, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	written, copyErr := io.Copy(f, io.LimitReader(src, limit+1))
	if copyErr == nil && written > limit {
		copyErr = fmt.Errorf("file exceeds configured limit")
	}
	if copyErr == nil {
		copyErr = f.Sync()
	}
	closeErr := f.Close()
	if copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		_ = os.Remove(path)
		return copyErr
	}
	return nil
}

// atomicWrite mirrors Python atomic_write() without owner change.
func atomicWrite(path string, data []byte, mode os.FileMode) error {
	return atomicWriteOwner(path, data, mode, 0, 0, false)
}

func atomicWriteOwner(path string, data []byte, mode os.FileMode, uid, gid int, hasOwner bool) error {
	tmp := path + ".save-" + randomID() + randomID()
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode&0777)
	if err != nil {
		return err
	}
	if hasOwner {
		if err := f.Chown(uid, gid); err != nil {
			_ = f.Close()
			_ = os.Remove(tmp)
			return err
		}
	}
	if err := f.Chmod(mode & 0777); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	_, writeErr := f.Write(data)
	if writeErr == nil {
		writeErr = f.Sync()
	}
	closeErr := f.Close()
	if writeErr == nil {
		writeErr = closeErr
	}
	if writeErr != nil {
		_ = os.Remove(tmp)
		return writeErr
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func (a *App) backupFileIfExists(path, label string) error {
	if _, err := os.Lstat(path); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	_, err := a.backupFile(path, label)
	return err
}

// backupFile mirrors Python Backend.backup().
func (a *App) backupFile(path, label string) (string, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() || fi.Size() > a.cfg.MaxPackageBytes {
		return "", fmt.Errorf("backup source is not a permitted regular file")
	}
	if err := os.MkdirAll(a.statePath("backups"), 0700); err != nil {
		return "", err
	}
	stamp := time.Now().UTC().Format("20060102T150405Z")
	name := fmt.Sprintf("%s-%s-%s-%s", label, stamp, randomID()[:16], filepath.Base(path))
	dest := a.statePath("backups", name)
	if err := copyExclusive(path, dest, a.cfg.MaxPackageBytes); err != nil {
		return "", err
	}
	return dest, nil
}
