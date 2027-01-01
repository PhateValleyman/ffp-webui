package webui

// ADB core mirroring the Python validation helpers and constants
// (ffp-webui lines 766-819), the device snapshot/inventory/pull helpers
// (lines 4699-4760, 4845-4900, 5200-5260) and extract_archive_safe
// (lines 439-545). All device access goes through fixed argv vectors to
// the adb binary found in the configured command paths; no shell is
// ever invoked locally, and remote shell strings are built only from
// validated values and shlex-quoted paths.

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// adbCommandPath is a variable so tests can substitute a fake adb.
var adbCommandPath = func() string { return commandPath("adb") }

// adbWebUIURL is the fixed address opened on the device by
// adb_open_webui, identical to the Python literal.
var adbWebUIURL = "http://192.168.1.20:8888"

var (
	adbEndpointPattern = regexp.MustCompile(`^(\[[0-9A-Fa-f:.]+\]|[A-Za-z0-9][A-Za-z0-9.-]{0,252}):([0-9]{1,5})$`)
	adbSerialPattern   = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	adbPackagePattern  = regexp.MustCompile(`^[A-Za-z0-9_]+(?:\.[A-Za-z0-9_]+)+$`)
)

const (
	adbScreenMaxBytes     = 16 * 1024 * 1024
	adbScreenMaxDimension = 16384
	adbScreenMaxPixels    = 33554432
	adbMaxArchiveFiles    = 10000
	adbMaxArchiveExpanded = 1073741824
	adbMaxArchiveMember   = 536870912
	adbMaxMediaPreview    = 33554432
)

var adbScreenKeycodes = map[string]string{
	"back":        "KEYCODE_BACK",
	"home":        "KEYCODE_HOME",
	"recent":      "KEYCODE_APP_SWITCH",
	"lock":        "KEYCODE_POWER",
	"volume_up":   "KEYCODE_VOLUME_UP",
	"volume_down": "KEYCODE_VOLUME_DOWN",
}

var adbTextExtensions = map[string]bool{
	".txt": true, ".conf": true, ".cfg": true, ".ini": true, ".json": true,
	".yaml": true, ".yml": true, ".toml": true, ".md": true, ".sh": true,
	".profile": true, ".log": true, ".list": true, ".xml": true,
	".html": true, ".css": true, ".js": true, ".service": true,
	".cron": true, ".tab": true,
}

var adbImageExtensions = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true,
	".webp": true, ".bmp": true,
}

var adbVideoExtensions = map[string]bool{
	".mp4": true, ".m4v": true, ".webm": true, ".mov": true,
	".ogv": true, ".ogg": true, ".mkv": true,
}

// adbPreviewContentTypes mirrors Python mimetypes.guess_type() for the
// previewable extensions, including .ogg mapping to audio/ogg which the
// Python handler then rejects as a non-media type.
var adbPreviewContentTypes = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
	".gif": "image/gif", ".webp": "image/webp", ".bmp": "image/bmp",
	".mp4": "video/mp4", ".m4v": "video/mp4", ".webm": "video/webm",
	".mov": "video/quicktime", ".ogv": "video/ogg", ".ogg": "audio/ogg",
	".mkv": "video/x-matroska",
}

func validateAdbEndpoint(value any) (string, error) {
	s, ok := value.(string)
	if !ok || len(s) > 260 || s != strings.TrimSpace(s) {
		return "", valueInputErrorf("ADB endpoint must be host:port")
	}
	match := adbEndpointPattern.FindStringSubmatch(s)
	if match == nil {
		return "", valueInputErrorf("ADB endpoint must be host:port")
	}
	port, _ := strconv.Atoi(match[2])
	if port < 1 || port > 65535 {
		return "", valueInputErrorf("ADB port must be between 1 and 65535")
	}
	return s, nil
}

func validateAdbSerial(value any) (string, error) {
	s, ok := value.(string)
	if !ok || !adbSerialPattern.MatchString(s) {
		return "", valueInputErrorf("Invalid ADB serial")
	}
	return s, nil
}

func validateAdbPackage(value any) (string, error) {
	s, ok := value.(string)
	if !ok || len(s) > 255 || !adbPackagePattern.MatchString(s) {
		return "", valueInputErrorf("Invalid Android package name")
	}
	return s, nil
}

func validateAdbRemotePath(value any) (string, error) {
	s, ok := value.(string)
	if !ok || !strings.HasPrefix(s, "/") || len(s) > 2048 || terminalHasControlChars(s) ||
		path.Clean(s) != s || hasDotSegment(s) {
		return "", valueInputErrorf("ADB path must be a normalized absolute path without control characters or dot segments")
	}
	return s, nil
}

func hasDotSegment(s string) bool {
	for _, part := range strings.Split(s, "/") {
		if part == "." || part == ".." {
			return true
		}
	}
	return false
}

// validateAdbScreenCoordinate mirrors the Python type(value) is int
// check: JSON floats, strings and booleans are rejected, only integral
// JSON numbers in range pass.
func validateAdbScreenCoordinate(req map[string]any, key string) (int64, error) {
	value, ok := intField(req, key)
	if !ok || value < 0 || value >= adbScreenMaxDimension {
		return 0, valueInputErrorf("Screen coordinates must be integers from 0 to 16383")
	}
	return value, nil
}

func (a *App) adbBinary() string {
	if a.cfg.DemoMode {
		return ""
	}
	return adbCommandPath()
}

type adbDevice struct {
	Serial  string `json:"serial"`
	State   string `json:"state"`
	Details string `json:"details"`
}

func (a *App) adbDeviceSnapshot(adb string) ([]adbDevice, error) {
	output, err := runFixed([]string{adb, "devices", "-l"}, 30*time.Second)
	if err != nil {
		return nil, err
	}
	devices := []adbDevice{}
	validStates := map[string]bool{
		"device": true, "offline": true, "unauthorized": true,
		"recovery": true, "sideload": true, "no permissions": true,
	}
	for _, line := range strings.Split(output, "\n") {
		parts := strings.Fields(strings.TrimSpace(line))
		if len(parts) >= 2 && validStates[parts[1]] && adbSerialPattern.MatchString(parts[0]) {
			devices = append(devices, adbDevice{
				Serial: parts[0], State: parts[1],
				Details: strings.Join(parts[2:], " "),
			})
		}
	}
	return devices, nil
}

// adbRequireDevice mirrors Python adb_require_device: a missing binary
// is a RuntimeError, a device not in state "device" is a ValueError.
func (a *App) adbRequireDevice(serial string) (string, error) {
	adb := a.adbBinary()
	if adb == "" {
		return "", errors.New("The adb client binary is unavailable on the NAS")
	}
	devices, err := a.adbDeviceSnapshot(adb)
	if err != nil {
		return "", err
	}
	for _, item := range devices {
		if item.Serial == serial && item.State == "device" {
			return adb, nil
		}
	}
	return "", valueInputErrorf("Select a currently connected ADB device in state device")
}

// adbScreenLock mirrors Backend.adb_screen_lock (one capture at a time).
func (a *App) adbScreenLock() *sync.Mutex {
	return a.getState("adbScreenLock", func() any { return &sync.Mutex{} }).(*sync.Mutex)
}

func adbPmList(adb, serial, args string) (string, error) {
	output, err := runCaptureLimited(
		[]string{adb, "-s", serial, "shell", "pm list packages " + args},
		45*time.Second, 4*1024*1024, false)
	if err != nil {
		return "", err
	}
	return strings.ToValidUTF8(string(output), "�"), nil
}

func adbPmNames(output string) (map[string]bool, map[string]string) {
	names := map[string]bool{}
	paths := map[string]string{}
	for _, line := range strings.Split(output, "\n") {
		value := strings.TrimSpace(line)
		if !strings.HasPrefix(value, "package:") {
			continue
		}
		value = strings.TrimPrefix(value, "package:")
		if idx := strings.LastIndex(value, "="); idx >= 0 {
			apk, pkg := value[:idx], value[idx+1:]
			if adbPackagePattern.MatchString(pkg) {
				names[pkg] = true
				paths[pkg] = apk
			}
		} else if adbPackagePattern.MatchString(value) {
			names[value] = true
		}
	}
	return names, paths
}

type adbApp struct {
	Package string `json:"package"`
	Type    string `json:"type"`
	State   string `json:"state"`
	ApkPath string `json:"apk_path"`
}

func (a *App) adbAppInventory(serial string) (string, []adbApp, bool, error) {
	adb, err := a.adbRequireDevice(serial)
	if err != nil {
		return "", nil, false, err
	}
	fullOutput, err := adbPmList(adb, serial, "-f")
	if err != nil {
		return "", nil, false, err
	}
	full, fullPaths := adbPmNames(fullOutput)
	sets := make([]map[string]bool, 4)
	for i, args := range []string{"-s", "-3", "-d", "-e"} {
		output, err := adbPmList(adb, serial, args)
		if err != nil {
			return "", nil, false, err
		}
		sets[i], _ = adbPmNames(output)
	}
	system, thirdParty, disabled, enabled := sets[0], sets[1], sets[2], sets[3]
	cacheOnly := false
	if helpText, err := runFixed([]string{adb, "-s", serial, "shell", "pm help"}, 15*time.Second); err == nil {
		cacheOnly = strings.Contains(strings.ToLower(helpText), "--cache-only")
	}
	packages := make([]string, 0, len(full))
	for pkg := range full {
		packages = append(packages, pkg)
	}
	sort.Strings(packages)
	apps := []adbApp{}
	for _, pkg := range packages {
		category := "unknown"
		if system[pkg] {
			category = "system"
		} else if thirdParty[pkg] {
			category = "user"
		}
		state := "unknown"
		if disabled[pkg] {
			state = "disabled"
		} else if enabled[pkg] {
			state = "enabled"
		}
		apps = append(apps, adbApp{Package: pkg, Type: category, State: state, ApkPath: fullPaths[pkg]})
		if len(apps) >= 10000 {
			return "", nil, false, errors.New("Android package inventory exceeds 10000 entries")
		}
	}
	return adb, apps, cacheOnly, nil
}

func adbRemoteSize(adb, serial, remotePath string) (int64, error) {
	quoted := terminalShlexQuote(remotePath)
	output, err := runFixed([]string{adb, "-s", serial, "shell",
		fmt.Sprintf("test -f %s && wc -c < %s", quoted, quoted)}, 20*time.Second)
	if err != nil {
		return 0, err
	}
	match := regexp.MustCompile(`\b([0-9]{1,16})\b`).FindStringSubmatch(output)
	if match == nil {
		return 0, valueInputErrorf("ADB path is not a readable regular file")
	}
	return strconv.ParseInt(match[1], 10, 64)
}

// adbTempPath mirrors Python adb_temp_path: reserve a name inside the
// state directory, then unlink it so adb pull / the caller creates it.
func (a *App) adbTempPath() (string, error) {
	if err := os.MkdirAll(a.cfg.StateDir, 0700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(a.cfg.StateDir, "adb-*.tmp")
	if err != nil {
		return "", err
	}
	name := f.Name()
	f.Close()
	if err := os.Remove(name); err != nil {
		return "", err
	}
	return name, nil
}

func (a *App) adbPullFile(adb, serial, remotePath string, limit int64) (string, int64, error) {
	size, err := adbRemoteSize(adb, serial, remotePath)
	if err != nil {
		return "", 0, err
	}
	if size > limit {
		return "", 0, overflowInputErrorf("Android file exceeds the configured transfer limit")
	}
	local, err := a.adbTempPath()
	if err != nil {
		return "", 0, err
	}
	if _, err := runFixed([]string{adb, "-s", serial, "pull", remotePath, local}, 300*time.Second); err != nil {
		_ = os.Remove(local)
		return "", 0, err
	}
	fi, err := os.Lstat(local)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > limit {
		_ = os.Remove(local)
		return "", 0, valueInputErrorf("ADB pull produced an invalid or oversized file")
	}
	return local, fi.Size(), nil
}

// adbQueryDevicePath mirrors Python adb_query_device_path().
func (a *App) adbQueryDevicePath(r *http.Request) (string, string, string, error) {
	serial, err := validateAdbSerial(queryOne(r, "serial", ""))
	if err != nil {
		return "", "", "", err
	}
	remotePath, err := validateAdbRemotePath(queryOne(r, "path", "/sdcard"))
	if err != nil {
		return "", "", "", err
	}
	adb, err := a.adbRequireDevice(serial)
	if err != nil {
		return "", "", "", err
	}
	return adb, serial, remotePath, nil
}

// adbFail maps an error the way the Python handlers do: ValueError ->
// 400, OverflowError -> 413, anything else -> 502 with the handler's
// prefix and truncation.
func adbFail(w http.ResponseWriter, err error, prefix string, truncate int) {
	switch {
	case errors.Is(err, errValueInput):
		writeError(w, http.StatusBadRequest, errorText(err))
	case errors.Is(err, errOverflowInput):
		writeError(w, http.StatusRequestEntityTooLarge, errorText(err))
	default:
		writeError(w, http.StatusBadGateway, prefix+firstRunes(errorText(err), truncate))
	}
}

// serveAdbFile streams a local file like Python stream_file with Range
// support, used by the media preview.
func serveAdbFile(w http.ResponseWriter, r *http.Request, localPath, contentType, downloadName string) {
	fi, err := os.Stat(localPath)
	if err != nil {
		writeError(w, http.StatusBadGateway, "Android media preview failed: "+firstRunes(err.Error(), 500))
		return
	}
	size := fi.Size()
	start, end, status := int64(0), size-1, http.StatusOK
	if end < 0 {
		end = 0
	}
	if rangeHeader := r.Header.Get("Range"); rangeHeader != "" {
		match := regexp.MustCompile(`^bytes=(\d*)-(\d*)$`).FindStringSubmatch(strings.TrimSpace(rangeHeader))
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
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", `inline; filename="`+quoteFilename(downloadName)+`"`)
	w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	w.Header().Set("Accept-Ranges", "bytes")
	if status == http.StatusPartialContent {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
	}
	w.WriteHeader(status)
	if r.Method == http.MethodHead || length == 0 {
		return
	}
	f, err := os.Open(localPath)
	if err != nil {
		return
	}
	defer f.Close()
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return
	}
	_, _ = io.CopyN(w, f, length)
}

// quoteFilename mirrors urllib.parse.quote with its default safe set.
func quoteFilename(name string) string {
	var b strings.Builder
	for _, c := range []byte(name) {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			strings.ContainsRune("_.-~", rune(c)) {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// --- Safe archive extraction (Python extract_archive_safe) ---

type adbArchiveResult struct {
	files       int
	directories int
	bytes       int64
}

func adbSafeArchiveParts(name string) ([]string, error) {
	if name == "" || len(name) > 4096 || strings.HasPrefix(name, "/") ||
		strings.Contains(name, "\\") || strings.ContainsRune(name, '\x00') ||
		regexp.MustCompile(`^[A-Za-z]:`).MatchString(name) || terminalHasControlChars(name) {
		return nil, valueInputErrorf("Archive contains an unsafe path")
	}
	rawParts := strings.Split(name, "/")
	parts := []string{}
	for _, part := range rawParts {
		if part == ".." {
			return nil, valueInputErrorf("Archive path traversal is not allowed")
		}
		if part != "" && part != "." {
			parts = append(parts, part)
		}
	}
	for _, part := range parts {
		if len(part) > 255 {
			return nil, valueInputErrorf("Archive path is too long")
		}
	}
	if len(parts) > 64 {
		return nil, valueInputErrorf("Archive path is too long")
	}
	return parts, nil
}

// adbExtractArchiveSafe extracts ZIP and TAR (plain/gzip) archives with
// the Python limits: 10000 entries, 512 MiB per member, 1 GiB expanded,
// no links or special files, no overwriting, rollback on failure.
// XZ-compressed tarballs (.tar.xz/.txz) cannot be decoded with the Go
// standard library alone and are rejected; see the area report.
func (a *App) adbExtractArchiveSafe(archivePath, destination string) (adbArchiveResult, error) {
	var result adbArchiveResult
	root, err := filepath.EvalSymlinks(destination)
	if err != nil {
		root = filepath.Clean(destination)
	}
	var createdFiles, createdDirs []string
	rollback := func() {
		for i := len(createdFiles) - 1; i >= 0; i-- {
			_ = os.Remove(createdFiles[i])
		}
		for i := len(createdDirs) - 1; i >= 0; i-- {
			_ = os.Remove(createdDirs[i])
		}
	}
	ensureDirs := func(parts []string) (string, error) {
		current := root
		for _, part := range parts {
			current = filepath.Join(current, part)
			if a.isStatePath(current) && !strings.HasPrefix(current, root+string(os.PathSeparator)) {
				return "", valueInputErrorf("Archives may not write into WebUI state")
			}
			if fi, err := os.Lstat(current); err == nil {
				if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
					return "", valueInputErrorf("Archive conflicts with a non-directory path")
				}
			} else {
				if err := os.Mkdir(current, 0755); err != nil {
					return "", err
				}
				createdDirs = append(createdDirs, current)
			}
		}
		return current, nil
	}
	writeMember := func(name string, source io.Reader, size int64, mode os.FileMode) error {
		parts, err := adbSafeArchiveParts(name)
		if err != nil {
			return err
		}
		if len(parts) == 0 {
			return nil
		}
		if size < 0 || size > adbMaxArchiveMember {
			return valueInputErrorf("Archive exceeds file-count or per-file limits")
		}
		result.bytes += size
		if result.bytes > adbMaxArchiveExpanded {
			return valueInputErrorf("Expanded archive exceeds 1 GiB")
		}
		parent, err := ensureDirs(parts[:len(parts)-1])
		if err != nil {
			return err
		}
		target := filepath.Join(parent, parts[len(parts)-1])
		if _, err := os.Lstat(target); err == nil {
			return valueInputErrorf("Archive would overwrite existing path: %s", parts[len(parts)-1])
		}
		f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode.Perm()&0777)
		if err != nil {
			return err
		}
		createdFiles = append(createdFiles, target)
		copied, copyErr := io.Copy(f, io.LimitReader(source, size+1))
		if copyErr == nil && (copied > size || copied > adbMaxArchiveMember) {
			copyErr = valueInputErrorf("Archive member exceeds its declared size")
		}
		if copyErr == nil && copied != size {
			copyErr = valueInputErrorf("Archive member size does not match its header")
		}
		if copyErr == nil {
			copyErr = f.Sync()
		}
		if copyErr == nil {
			copyErr = f.Chmod(mode.Perm() & 0777)
		}
		closeErr := f.Close()
		if copyErr == nil {
			copyErr = closeErr
		}
		return copyErr
	}
	count := 0
	countEntry := func() error {
		count++
		if count > adbMaxArchiveFiles {
			return valueInputErrorf("Archive exceeds the 10,000-entry limit")
		}
		return nil
	}

	extractErr := func() error {
		if zipReader, err := zip.OpenReader(archivePath); err == nil {
			defer zipReader.Close()
			if len(zipReader.File) > adbMaxArchiveFiles {
				return valueInputErrorf("Archive exceeds the 10,000-entry limit")
			}
			for _, info := range zipReader.File {
				if err := countEntry(); err != nil {
					return err
				}
				parts, err := adbSafeArchiveParts(info.Name)
				if err != nil {
					return err
				}
				if len(parts) == 0 {
					continue
				}
				mode := info.Mode()
				if mode&os.ModeSymlink != 0 || mode&os.ModeType != 0 && !mode.IsDir() && !mode.IsRegular() {
					return valueInputErrorf("Archive links and special files are not accepted")
				}
				if info.FileInfo().IsDir() || strings.HasSuffix(info.Name, "/") {
					if _, err := ensureDirs(parts); err != nil {
						return err
					}
					continue
				}
				source, err := info.Open()
				if err != nil {
					return err
				}
				perm := mode.Perm()
				if perm == 0 {
					perm = 0644
				}
				err = writeMember(info.Name, source, int64(info.UncompressedSize64), perm)
				source.Close()
				if err != nil {
					return err
				}
			}
			return nil
		}
		f, err := os.Open(archivePath)
		if err != nil {
			return err
		}
		defer f.Close()
		var reader io.Reader = f
		magic := make([]byte, 6)
		n, _ := io.ReadFull(f, magic)
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		if n >= 2 && magic[0] == 0x1f && magic[1] == 0x8b {
			gz, err := gzip.NewReader(f)
			if err != nil {
				return err
			}
			defer gz.Close()
			reader = gz
		} else if n >= 6 && magic[0] == 0xfd && string(magic[1:6]) == "7zXZ\x00" {
			return valueInputErrorf("XZ-compressed archives are not supported by the Go backend")
		}
		tarReader := tar.NewReader(reader)
		for {
			header, err := tarReader.Next()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			if err := countEntry(); err != nil {
				return err
			}
			parts, err := adbSafeArchiveParts(header.Name)
			if err != nil {
				return err
			}
			if len(parts) == 0 {
				continue
			}
			switch header.Typeflag {
			case tar.TypeDir:
				if _, err := ensureDirs(parts); err != nil {
					return err
				}
			case tar.TypeReg, tar.TypeRegA:
				if err := writeMember(header.Name, tarReader, header.Size, os.FileMode(header.Mode)); err != nil {
					return err
				}
			default:
				return valueInputErrorf("Archive links and special files are not accepted")
			}
		}
	}()
	if extractErr != nil {
		rollback()
		return adbArchiveResult{}, extractErr
	}
	result.files = len(createdFiles)
	result.directories = len(createdDirs)
	return result, nil
}

// adbExtension mirrors os.path.splitext(...)[1].lower() for remote paths.
func adbExtension(remotePath string) string {
	base := path.Base(remotePath)
	idx := strings.LastIndex(base, ".")
	if idx <= 0 {
		return ""
	}
	return strings.ToLower(base[idx:])
}
