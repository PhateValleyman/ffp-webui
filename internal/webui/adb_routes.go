package webui

// ADB routes mirroring the Python dispatch table (ffp-webui lines
// 1615-1696) and the adb_* handlers (lines 4699-5559). Demo handling
// follows the dispatch exactly: POST routes go through requireLive
// except archive-selection, whose handler answers its own demo 423;
// GET status/apps answer demo JSON, screen capture answers demo 423,
// and the remaining GETs fail through the unavailable adb binary.

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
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
	"time"
	"unicode/utf8"
)

func (a *App) adbRoutes() []route {
	return []route{
		{Method: "GET", Path: "/api/adb", Handler: a.handleAdbStatus},
		{Method: "GET", Path: "/api/adb/screen", Handler: a.handleAdbScreenCapture},
		{Method: "POST", Path: "/api/adb/screen/input", Handler: a.handleAdbScreenInput},
		{Method: "GET", Path: "/api/adb/apps", Handler: a.handleAdbApps},
		{Method: "GET", Path: "/api/adb/apps/apk", Handler: a.handleAdbAppApkDownload},
		{Method: "POST", Path: "/api/adb/apps/action", Handler: a.handleAdbAppAction},
		{Method: "POST", Path: "/api/adb/apps/install", Handler: a.handleAdbAppInstall},
		{Method: "POST", Path: "/api/adb/open-webui", Handler: a.handleAdbOpenWebUI},
		{Method: "POST", Path: "/api/adb/connect", Handler: a.handleAdbConnect},
		{Method: "POST", Path: "/api/adb/disconnect", Handler: a.handleAdbDisconnect},
		{Method: "POST", Path: "/api/adb/server", Handler: a.handleAdbServerAction},
		{Method: "POST", Path: "/api/adb/reboot", Handler: a.handleAdbReboot},
		{Method: "GET", Path: "/api/adb/files", Handler: a.handleAdbFiles},
		{Method: "GET", Path: "/api/adb/file", Handler: a.handleAdbFileRead},
		{Method: "GET", Path: "/api/adb/download", Handler: a.handleAdbFileDownload},
		{Method: "GET", Path: "/api/adb/preview", Handler: a.handleAdbFilePreview},
		{Method: "POST", Path: "/api/adb/run-script", Handler: a.handleAdbScriptRun},
		{Method: "POST", Path: "/api/adb/archive-selection", Handler: a.handleAdbArchiveSelection},
		{Method: "POST", Path: "/api/adb/save", Handler: a.handleAdbFileSave},
		{Method: "POST", Path: "/api/adb/upload", Handler: a.handleAdbFileUpload},
		{Method: "POST", Path: "/api/adb/archive-upload", Handler: a.handleAdbArchiveUpload},
		{Method: "POST", Path: "/api/adb/copy", Handler: a.handleAdbFileCopy},
	}
}

func (a *App) handleAdbStatus(w http.ResponseWriter, r *http.Request) {
	if a.cfg.DemoMode {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false, "demo": true, "devices": []adbDevice{},
			"error": "ADB is disabled in demo mode",
		})
		return
	}
	adb := a.adbBinary()
	if adb == "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false, "demo": false, "devices": []adbDevice{},
			"error": "adb executable was not found in the configured command paths",
		})
		return
	}
	devices, err := a.adbDeviceSnapshot(adb)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": true, "demo": false, "binary": adb, "devices": []adbDevice{},
			"error": firstRunes(err.Error(), 500),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"available": true, "demo": false, "binary": adb, "devices": devices, "error": "",
	})
}

func (a *App) handleAdbScreenCapture(w http.ResponseWriter, r *http.Request) {
	if a.cfg.DemoMode {
		writeError(w, http.StatusLocked, "Demo mode does not access Android devices")
		return
	}
	lock := a.adbScreenLock()
	if !lock.TryLock() {
		writeError(w, http.StatusTooManyRequests, "An Android screen capture is already in progress")
		return
	}
	defer lock.Unlock()
	serial, err := validateAdbSerial(queryOne(r, "serial", ""))
	if err != nil {
		writeError(w, http.StatusBadRequest, errorText(err))
		return
	}
	adb, err := a.adbRequireDevice(serial)
	if err != nil {
		adbScreenFail(w, err)
		return
	}
	image, err := runCaptureLimited(
		[]string{adb, "-s", serial, "exec-out", "screencap", "-p"},
		12*time.Second, adbScreenMaxBytes, true)
	if err != nil {
		adbScreenFail(w, err)
		return
	}
	if len(image) < 24 || !bytes.Equal(image[:8], []byte("\x89PNG\r\n\x1a\n")) ||
		string(image[12:16]) != "IHDR" {
		writeError(w, http.StatusBadGateway, "Android returned an invalid PNG screen capture")
		return
	}
	width := binary.BigEndian.Uint32(image[16:20])
	height := binary.BigEndian.Uint32(image[20:24])
	if width < 1 || height < 1 || width > adbScreenMaxDimension ||
		height > adbScreenMaxDimension || uint64(width)*uint64(height) > adbScreenMaxPixels {
		writeError(w, http.StatusBadGateway, "Android screen dimensions exceed the safe limit")
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Content-Length", strconv.Itoa(len(image)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(image)
}

func adbScreenFail(w http.ResponseWriter, err error) {
	if errors.Is(err, errValueInput) {
		writeError(w, http.StatusBadRequest, errorText(err))
		return
	}
	status := http.StatusBadGateway
	if strings.Contains(err.Error(), "output exceeded the configured limit") {
		status = http.StatusRequestEntityTooLarge
	}
	writeError(w, status, "ADB screen capture failed: "+firstRunes(errorText(err), 300))
}

func (a *App) handleAdbScreenInput(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readJSONBody(w, r, 8192)
	if !ok {
		return
	}
	serial, err := validateAdbSerial(req["serial"])
	if err != nil {
		writeError(w, http.StatusBadRequest, errorText(err))
		return
	}
	action, _ := req["action"].(string)
	var command string
	switch action {
	case "tap":
		x, err := validateAdbScreenCoordinate(req, "x")
		if err != nil {
			writeError(w, http.StatusBadRequest, errorText(err))
			return
		}
		y, err := validateAdbScreenCoordinate(req, "y")
		if err != nil {
			writeError(w, http.StatusBadRequest, errorText(err))
			return
		}
		command = fmt.Sprintf("input tap %d %d", x, y)
	case "swipe":
		coords := make([]int64, 4)
		for i, key := range []string{"x1", "y1", "x2", "y2"} {
			value, err := validateAdbScreenCoordinate(req, key)
			if err != nil {
				writeError(w, http.StatusBadRequest, errorText(err))
				return
			}
			coords[i] = value
		}
		duration := int64(350)
		if _, present := req["duration_ms"]; present {
			value, isInt := intField(req, "duration_ms")
			if !isInt || value < 50 || value > 1500 {
				writeError(w, http.StatusBadRequest, "Swipe duration must be between 50 and 1500 milliseconds")
				return
			}
			duration = value
		}
		command = fmt.Sprintf("input swipe %d %d %d %d %d", coords[0], coords[1], coords[2], coords[3], duration)
	case "key":
		key, _ := req["key"].(string)
		keycode, allowed := adbScreenKeycodes[key]
		if !allowed {
			writeError(w, http.StatusBadRequest, "Allowed screen keys: back, home, recent")
			return
		}
		command = "input keyevent " + keycode
	case "text":
		text, isString := req["text"].(string)
		if !isString || text == "" || utf8.RuneCountInString(text) > 256 || terminalHasControlChars(text) {
			writeError(w, http.StatusBadRequest, "Text input must contain 1–256 characters without control characters")
			return
		}
		if !utf8.ValidString(text) {
			writeError(w, http.StatusBadRequest, "Text input must be valid UTF-8")
			return
		}
		if len(text) > 1024 {
			writeError(w, http.StatusBadRequest, "Text input exceeds the 1 KiB limit")
			return
		}
		if strings.Contains(text, "%s") {
			writeError(w, http.StatusBadRequest, "Text input cannot contain the reserved sequence %s")
			return
		}
		command = "input text " + terminalShlexQuote(strings.ReplaceAll(text, " ", "%s"))
	default:
		writeError(w, http.StatusBadRequest, "Screen action must be tap, swipe, key, or text")
		return
	}
	adb, err := a.adbRequireDevice(serial)
	if err != nil {
		adbFail(w, err, "ADB screen control failed: ", 300)
		return
	}
	if _, err := runFixed([]string{adb, "-s", serial, "shell", command}, 8*time.Second); err != nil {
		adbFail(w, err, "ADB screen control failed: ", 300)
		return
	}
	a.audit(r, "adb_screen_input", serial+":"+action, "ok")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "serial": serial, "action": action})
}

func (a *App) handleAdbApps(w http.ResponseWriter, r *http.Request) {
	if a.cfg.DemoMode {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false, "demo": true, "apps": []adbApp{},
			"cache_only_supported": false,
			"note":                 "ADB app inventory is unavailable in demo mode.",
		})
		return
	}
	serial, err := validateAdbSerial(queryOne(r, "serial", ""))
	if err != nil {
		writeError(w, http.StatusBadRequest, errorText(err))
		return
	}
	_, apps, cacheOnly, err := a.adbAppInventory(serial)
	if err != nil {
		adbFail(w, err, "ADB app inventory failed: ", 500)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"available": true, "serial": serial, "apps": apps,
		"cache_only_supported": cacheOnly,
		"note":                 "System-package uninstall is scoped to Android user 0. `pm clear` erases app data and cache; cache-only is enabled only when `pm help` advertises it.",
	})
}

func (a *App) handleAdbAppAction(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readJSONBody(w, r, 8192)
	if !ok {
		return
	}
	serial, err := validateAdbSerial(req["serial"])
	if err != nil {
		writeError(w, http.StatusBadRequest, errorText(err))
		return
	}
	pkg, err := validateAdbPackage(req["package"])
	if err != nil {
		writeError(w, http.StatusBadRequest, errorText(err))
		return
	}
	action, _ := reqValue(req, "action", "").(string)
	phrases := map[string]string{
		"start": "START APP ", "stop": "STOP APP ", "freeze": "FREEZE APP ",
		"unfreeze": "UNFREEZE APP ", "uninstall": "UNINSTALL APP ",
		"clear-cache": "CLEAR APP CACHE ", "clear-data": "CLEAR APP DATA ",
	}
	phrasePrefix, allowed := phrases[action]
	if !allowed {
		writeError(w, http.StatusBadRequest, "Unsupported Android app action")
		return
	}
	_, apps, cacheOnly, err := a.adbAppInventory(serial)
	if err != nil {
		adbFail(w, err, "ADB app action failed: ", 500)
		return
	}
	var app *adbApp
	for i := range apps {
		if apps[i].Package == pkg {
			app = &apps[i]
			break
		}
	}
	if app == nil {
		writeError(w, http.StatusNotFound, "Android package is not currently installed")
		return
	}
	if action == "clear-cache" && !cacheOnly {
		writeError(w, http.StatusConflict, "This Android device does not advertise `pm clear --cache-only`; no data-clearing fallback was run")
		return
	}
	if confirm, _ := req["confirm"].(string); confirm != phrasePrefix+pkg {
		writeError(w, http.StatusBadRequest, "Exact app and action confirmation required")
		return
	}
	adb, err := a.adbRequireDevice(serial)
	if err != nil {
		adbFail(w, err, "ADB app action failed: ", 500)
		return
	}
	var argv []string
	switch action {
	case "start":
		argv = []string{adb, "-s", serial, "shell", "am start -a android.intent.action.MAIN -c android.intent.category.LAUNCHER -p " + pkg}
	case "stop":
		argv = []string{adb, "-s", serial, "shell", "am force-stop " + pkg}
	case "freeze":
		argv = []string{adb, "-s", serial, "shell", "pm disable-user --user 0 " + pkg}
	case "unfreeze":
		argv = []string{adb, "-s", serial, "shell", "pm enable " + pkg}
	case "clear-cache":
		argv = []string{adb, "-s", serial, "shell", "pm clear --cache-only " + pkg}
	case "clear-data":
		argv = []string{adb, "-s", serial, "shell", "pm clear " + pkg}
	default: // uninstall
		if app.Type == "system" {
			argv = []string{adb, "-s", serial, "shell", "pm uninstall --user 0 " + pkg}
		} else {
			argv = []string{adb, "-s", serial, "uninstall", pkg}
		}
	}
	appType := app.Type
	job, err := a.jobs.start("ADB app "+action+" "+pkg, func() (string, error) {
		output, err := runFixed(argv, 180*time.Second)
		if err != nil {
			return "", err
		}
		lower := strings.ToLower(output)
		if strings.Contains(lower, "failure") || strings.Contains(lower, "error:") {
			return "", errors.New(lastChars(output, 800))
		}
		if action == "uninstall" && appType == "system" {
			output += "\nSystem image package retained; removed only for Android user 0."
		}
		return output, nil
	})
	if err != nil {
		adbFail(w, err, "ADB app action failed: ", 500)
		return
	}
	a.audit(r, "adb_app_"+action, serial+":"+pkg, "started")
	writeJSON(w, http.StatusAccepted, job)
}

func (a *App) handleAdbAppInstall(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	serial, err := validateAdbSerial(queryOne(r, "serial", ""))
	if err != nil {
		writeError(w, http.StatusBadRequest, errorText(err))
		return
	}
	filename := queryOne(r, "filename", "")
	confirm := queryOne(r, "confirm", "")
	if !allowedName(filename) || !strings.HasSuffix(strings.ToLower(filename), ".apk") {
		writeError(w, http.StatusBadRequest, "Upload one .apk file; split APK sets are not supported here")
		return
	}
	if confirm != "INSTALL APK "+filename+" ON "+serial {
		writeError(w, http.StatusBadRequest, "Exact APK and target-device confirmation required")
		return
	}
	adb, err := a.adbRequireDevice(serial)
	if err != nil {
		adbFail(w, err, "ADB APK upload/install failed: ", 500)
		return
	}
	local := a.statePath("adb-app-" + randomID() + randomID() + ".apk")
	size, err := a.streamUpload(r, local, a.cfg.MaxPackageBytes)
	if err != nil {
		_ = os.Remove(local)
		adbUploadFail(w, err, "ADB APK upload/install failed: ")
		return
	}
	job, err := a.jobs.start("ADB install "+filename+" on "+serial, func() (string, error) {
		defer os.Remove(local)
		output, err := runFixed([]string{adb, "-s", serial, "install", "-r", local}, 600*time.Second)
		if err != nil {
			return "", err
		}
		if strings.Contains(strings.ToLower(output), "failure") || strings.Contains(strings.ToLower(output), "error:") {
			return "", errors.New(lastChars(output, 800))
		}
		return output, nil
	})
	if err != nil {
		_ = os.Remove(local)
		adbFail(w, err, "ADB APK upload/install failed: ", 500)
		return
	}
	a.audit(r, "adb_app_install", serial+":"+filename, "started bytes="+strconv.FormatInt(size, 10))
	writeJSON(w, http.StatusAccepted, job)
}

// adbUploadFail maps streamUpload errors like Python: OverflowError ->
// 413, ValueError -> 400, other -> 502 with prefix.
func adbUploadFail(w http.ResponseWriter, err error, prefix string) {
	if errors.Is(err, errTooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, "upload exceeds configured size limit")
		return
	}
	// streamUpload validation messages mirror Python ValueError texts.
	for _, msg := range []string{
		"Upload body must use application/octet-stream",
		"Content-Length is required",
		"empty uploads are not accepted",
		"incomplete upload body",
	} {
		if err.Error() == msg {
			writeError(w, http.StatusBadRequest, msg)
			return
		}
	}
	writeError(w, http.StatusBadGateway, prefix+firstRunes(err.Error(), 500))
}

func (a *App) handleAdbAppApkDownload(w http.ResponseWriter, r *http.Request) {
	var localsToRemove []string
	defer func() {
		for _, p := range localsToRemove {
			_ = os.Remove(p)
		}
	}()
	serial, err := validateAdbSerial(queryOne(r, "serial", ""))
	if err != nil {
		writeError(w, http.StatusBadRequest, errorText(err))
		return
	}
	pkg, err := validateAdbPackage(queryOne(r, "package", ""))
	if err != nil {
		writeError(w, http.StatusBadRequest, errorText(err))
		return
	}
	adb, err := a.adbRequireDevice(serial)
	if err != nil {
		adbFail(w, err, "ADB APK download failed: ", 500)
		return
	}
	output, err := runFixed([]string{adb, "-s", serial, "shell", "pm path " + pkg}, 20*time.Second)
	if err != nil {
		adbFail(w, err, "ADB APK download failed: ", 500)
		return
	}
	var paths []string
	for _, line := range strings.Split(output, "\n") {
		candidate := strings.TrimSpace(line)
		if !strings.HasPrefix(candidate, "package:") {
			continue
		}
		remote, err := validateAdbRemotePath(strings.TrimPrefix(candidate, "package:"))
		if err != nil {
			writeError(w, http.StatusBadRequest, errorText(err))
			return
		}
		found := false
		for _, existing := range paths {
			if existing == remote {
				found = true
			}
		}
		if !found {
			paths = append(paths, remote)
		}
	}
	if len(paths) == 0 {
		writeError(w, http.StatusNotFound, "No installed APK path was returned for this package")
		return
	}
	type pulledApk struct{ remote, local string }
	var pulled []pulledApk
	var total int64
	for _, remote := range paths {
		local, size, err := a.adbPullFile(adb, serial, remote, a.cfg.MaxPackageBytes)
		if err != nil {
			adbFail(w, err, "ADB APK download failed: ", 500)
			return
		}
		localsToRemove = append(localsToRemove, local)
		total += size
		if total > a.cfg.MaxPackageBytes {
			writeError(w, http.StatusRequestEntityTooLarge, "APK set exceeds the configured package transfer limit")
			return
		}
		pulled = append(pulled, pulledApk{remote, local})
	}
	var payload, name, contentType string
	if len(pulled) == 1 {
		payload = pulled[0].local
		name = pkg + ".apk"
		contentType = "application/vnd.android.package-archive"
	} else {
		f, err := os.CreateTemp(a.cfg.StateDir, "adb-apks-*.zip")
		if err != nil {
			adbFail(w, err, "ADB APK download failed: ", 500)
			return
		}
		payload = f.Name()
		localsToRemove = append(localsToRemove, payload)
		archive := zip.NewWriter(f)
		for index, item := range pulled {
			basename := path.Base(item.remote)
			if basename == "" || basename == "." || basename == "/" {
				basename = fmt.Sprintf("split-%d.apk", index)
			}
			header := &zip.FileHeader{Name: fmt.Sprintf("%03d-%s", index, basename), Method: zip.Store}
			writer, err := archive.CreateHeader(header)
			if err != nil {
				f.Close()
				adbFail(w, err, "ADB APK download failed: ", 500)
				return
			}
			source, err := os.Open(item.local)
			if err != nil {
				f.Close()
				adbFail(w, err, "ADB APK download failed: ", 500)
				return
			}
			_, copyErr := io.Copy(writer, source)
			source.Close()
			if copyErr != nil {
				f.Close()
				adbFail(w, copyErr, "ADB APK download failed: ", 500)
				return
			}
		}
		if err := archive.Close(); err != nil {
			f.Close()
			adbFail(w, err, "ADB APK download failed: ", 500)
			return
		}
		f.Close()
		name = pkg + "-split-apks.zip"
		contentType = "application/zip"
	}
	fi, err := os.Stat(payload)
	if err != nil {
		adbFail(w, err, "ADB APK download failed: ", 500)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
	w.WriteHeader(http.StatusOK)
	if f, err := os.Open(payload); err == nil {
		_, _ = io.Copy(w, f)
		f.Close()
	}
}

func (a *App) handleAdbConnect(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readJSONBody(w, r, 8192)
	if !ok {
		return
	}
	pairingCode, _ := reqValue(req, "pairing_code", "").(string)
	pairingPresent := req["pairing_code"] != nil && pairingCode != ""
	endpoint, err := validateAdbEndpoint(req["endpoint"])
	if err != nil {
		writeError(w, http.StatusBadRequest, errorText(err))
		return
	}
	pairEndpointRaw := reqValue(req, "pair_endpoint", "")
	pairEndpoint, _ := pairEndpointRaw.(string)
	adb := a.adbBinary()
	if adb == "" {
		writeError(w, http.StatusServiceUnavailable, "adb executable was not found on the NAS")
		return
	}
	if pairEndpoint != "" || pairingPresent {
		pairEndpoint, err = validateAdbEndpoint(pairEndpointRaw)
		if err != nil {
			writeError(w, http.StatusBadRequest, errorText(err))
			return
		}
		if !regexp.MustCompile(`^[0-9]{6}$`).MatchString(pairingCode) {
			writeError(w, http.StatusBadRequest, "Enter the six-digit Android pairing code")
			return
		}
		// The pairing code travels only via stdin and is wiped after use,
		// exactly like the Python bytearray handling.
		secret := []byte(pairingCode + "\n")
		pairOutput, err := runCapture([]string{adb, "pair", pairEndpoint}, 35*time.Second, secret)
		for i := range secret {
			secret[i] = 0
		}
		if err != nil {
			adbFail(w, err, "ADB connect failed: ", 500)
			return
		}
		lower := strings.ToLower(pairOutput)
		if !strings.Contains(lower, "successfully paired") && !strings.Contains(lower, "already paired") {
			writeError(w, http.StatusBadGateway, "ADB pairing did not report success: "+lastChars(pairOutput, 500))
			return
		}
	}
	connectOutput, err := runFixed([]string{adb, "connect", endpoint}, 30*time.Second)
	if err != nil {
		adbFail(w, err, "ADB connect failed: ", 500)
		return
	}
	lower := strings.ToLower(connectOutput)
	if strings.Contains(lower, "failed to connect") || strings.Contains(lower, "unable to connect") {
		writeError(w, http.StatusBadGateway, lastChars(connectOutput, 500))
		return
	}
	devices, err := a.adbDeviceSnapshot(adb)
	if err != nil {
		adbFail(w, err, "ADB connect failed: ", 500)
		return
	}
	a.audit(r, "adb_connect", endpoint, "ok")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "message": lastChars(connectOutput, 500), "devices": devices,
	})
}

func (a *App) handleAdbDisconnect(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readJSONBody(w, r, 4096)
	if !ok {
		return
	}
	serial, err := validateAdbSerial(req["serial"])
	if err != nil {
		writeError(w, http.StatusBadRequest, errorText(err))
		return
	}
	adb := a.adbBinary()
	if adb == "" {
		writeError(w, http.StatusServiceUnavailable, "adb executable was not found on the NAS")
		return
	}
	devices, err := a.adbDeviceSnapshot(adb)
	if err != nil {
		writeError(w, http.StatusBadGateway, firstRunes(err.Error(), 500))
		return
	}
	listed := false
	for _, item := range devices {
		if item.Serial == serial {
			listed = true
		}
	}
	if !listed {
		writeError(w, http.StatusNotFound, "ADB device is not currently listed")
		return
	}
	output, err := runFixed([]string{adb, "disconnect", serial}, 20*time.Second)
	if err != nil {
		writeError(w, http.StatusBadGateway, firstRunes(err.Error(), 500))
		return
	}
	a.audit(r, "adb_disconnect", serial, "ok")
	devices, err = a.adbDeviceSnapshot(adb)
	if err != nil {
		writeError(w, http.StatusBadGateway, firstRunes(err.Error(), 500))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": output, "devices": devices})
}

func (a *App) handleAdbOpenWebUI(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readJSONBody(w, r, 4096)
	if !ok {
		return
	}
	serial, err := validateAdbSerial(req["serial"])
	if err != nil {
		writeError(w, http.StatusBadRequest, errorText(err))
		return
	}
	adb, err := a.adbRequireDevice(serial)
	if err != nil {
		adbFail(w, err, "ADB could not open the WebUI: ", 400)
		return
	}
	job, err := a.jobs.start("Open FFP WebUI on Android device "+serial, func() (string, error) {
		return runFixed([]string{adb, "-s", serial, "shell",
			"am start -a android.intent.action.VIEW -d " + adbWebUIURL}, 25*time.Second)
	})
	if err != nil {
		adbFail(w, err, "ADB could not open the WebUI: ", 400)
		return
	}
	a.audit(r, "adb_open_webui", serial, "started")
	writeJSON(w, http.StatusAccepted, job)
}

func (a *App) handleAdbServerAction(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readJSONBody(w, r, 4096)
	if !ok {
		return
	}
	if action, _ := req["action"].(string); action != "restart" {
		writeError(w, http.StatusBadRequest, "Exact ADB server restart confirmation required")
		return
	}
	if confirm, _ := req["confirm"].(string); confirm != "RESTART ADB SERVER" {
		writeError(w, http.StatusBadRequest, "Exact ADB server restart confirmation required")
		return
	}
	adb := a.adbBinary()
	if adb == "" {
		writeError(w, http.StatusServiceUnavailable, "adb executable was not found on the NAS")
		return
	}
	if _, err := runFixed([]string{adb, "kill-server"}, 20*time.Second); err != nil {
		a.audit(r, "adb_server_restart", "adb", "failed")
		writeError(w, http.StatusBadGateway, firstRunes(err.Error(), 500))
		return
	}
	started, err := runFixed([]string{adb, "start-server"}, 30*time.Second)
	if err != nil {
		a.audit(r, "adb_server_restart", "adb", "failed")
		writeError(w, http.StatusBadGateway, firstRunes(err.Error(), 500))
		return
	}
	devices, err := a.adbDeviceSnapshot(adb)
	if err != nil {
		a.audit(r, "adb_server_restart", "adb", "failed")
		writeError(w, http.StatusBadGateway, firstRunes(err.Error(), 500))
		return
	}
	a.audit(r, "adb_server_restart", "adb", "ok")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": started, "devices": devices})
}

func (a *App) handleAdbReboot(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readJSONBody(w, r, 4096)
	if !ok {
		return
	}
	serial, err := validateAdbSerial(req["serial"])
	if err != nil {
		writeError(w, http.StatusBadRequest, errorText(err))
		return
	}
	mode, _ := req["mode"].(string)
	if mode != "system" && mode != "recovery" && mode != "bootloader" && mode != "fastboot" {
		writeError(w, http.StatusBadRequest, "Allowed reboot modes: system, recovery, bootloader, fastboot")
		return
	}
	if confirm, _ := req["confirm"].(string); confirm != "REBOOT "+strings.ToUpper(mode)+" "+serial {
		writeError(w, http.StatusBadRequest, "Exact device reboot confirmation required")
		return
	}
	adb, err := a.adbRequireDevice(serial)
	if err != nil {
		adbFail(w, err, "ADB reboot failed: ", 400)
		return
	}
	argv := []string{adb, "-s", serial, "reboot"}
	if mode != "system" {
		argv = append(argv, mode)
	}
	job, err := a.jobs.start("ADB reboot "+mode+" on "+serial, func() (string, error) {
		output, err := runFixed(argv, 30*time.Second)
		if err != nil {
			a.audit(r, "adb_reboot_"+mode, serial, "failed")
			return "", err
		}
		a.audit(r, "adb_reboot_"+mode, serial, "ok")
		return fmt.Sprintf("ADB reboot requested: %s on %s.\n%s", mode, serial, lastChars(output, 1000)), nil
	})
	if err != nil {
		adbFail(w, err, "ADB reboot failed: ", 400)
		return
	}
	a.audit(r, "adb_reboot_"+mode, serial, "started")
	writeJSON(w, http.StatusAccepted, job)
}

func (a *App) handleAdbScriptRun(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readJSONBody(w, r, 8192)
	if !ok {
		return
	}
	serial, err := validateAdbSerial(req["serial"])
	if err != nil {
		writeError(w, http.StatusBadRequest, errorText(err))
		return
	}
	remotePath, err := validateAdbRemotePath(req["path"])
	if err != nil {
		writeError(w, http.StatusBadRequest, errorText(err))
		return
	}
	if !strings.HasSuffix(strings.ToLower(remotePath), ".sh") {
		writeError(w, http.StatusUnsupportedMediaType, "Only .sh files can be executed from the Android file panel")
		return
	}
	if confirm, _ := req["confirm"].(string); confirm != "RUN ANDROID SCRIPT "+serial+":"+remotePath {
		writeError(w, http.StatusBadRequest, "Exact Android script-run confirmation required")
		return
	}
	adb, err := a.adbRequireDevice(serial)
	if err != nil {
		adbFail(w, err, "ADB script could not be started: ", 400)
		return
	}
	remoteCommand := "sh " + terminalShlexQuote(remotePath)
	job, err := a.jobs.start("ADB script "+path.Base(remotePath), func() (string, error) {
		return runFixed([]string{adb, "-s", serial, "shell", remoteCommand}, 300*time.Second)
	})
	if err != nil {
		adbFail(w, err, "ADB script could not be started: ", 400)
		return
	}
	a.audit(r, "adb_script_run", serial+":"+path.Base(remotePath), "started")
	writeJSON(w, http.StatusAccepted, job)
}

type adbFileEntry struct {
	Name      string `json:"name"`
	Directory bool   `json:"directory"`
	Text      bool   `json:"text"`
}

func (a *App) handleAdbFiles(w http.ResponseWriter, r *http.Request) {
	adb, serial, remotePath, err := a.adbQueryDevicePath(r)
	if err != nil {
		adbFail(w, err, "ADB directory listing failed: ", 500)
		return
	}
	output, err := runFixed([]string{adb, "-s", serial, "shell", "ls -1Ap " + terminalShlexQuote(remotePath)}, 20*time.Second)
	if err != nil {
		adbFail(w, err, "ADB directory listing failed: ", 500)
		return
	}
	entries := []adbFileEntry{}
	for _, raw := range strings.Split(output, "\n") {
		name := strings.TrimSuffix(raw, "\r")
		if name == "" {
			continue
		}
		isDir := strings.HasSuffix(name, "/")
		if isDir {
			name = strings.TrimRight(name, "/")
		}
		if name == "." || name == ".." || strings.Contains(name, "/") || terminalHasControlChars(name) {
			continue
		}
		entries = append(entries, adbFileEntry{
			Name: name, Directory: isDir,
			Text: !isDir && adbTextExtensions[adbExtension(name)],
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Directory != entries[j].Directory {
			return entries[i].Directory
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
	writeJSON(w, http.StatusOK, map[string]any{"serial": serial, "path": remotePath, "entries": entries})
}

func (a *App) handleAdbFileRead(w http.ResponseWriter, r *http.Request) {
	adb, serial, remotePath, err := a.adbQueryDevicePath(r)
	if err != nil {
		adbFail(w, err, "ADB file read failed: ", 500)
		return
	}
	if !adbTextExtensions[adbExtension(remotePath)] {
		writeError(w, http.StatusUnsupportedMediaType, "Only recognized text-file extensions can be opened in the editor")
		return
	}
	local, _, err := a.adbPullFile(adb, serial, remotePath, 1048576)
	if err != nil {
		adbFail(w, err, "ADB file read failed: ", 500)
		return
	}
	data, readErr := os.ReadFile(local)
	_ = os.Remove(local)
	if readErr != nil {
		adbFail(w, readErr, "ADB file read failed: ", 500)
		return
	}
	if len(data) > 1048576 || bytes.IndexByte(data, 0) >= 0 {
		writeError(w, http.StatusRequestEntityTooLarge, "ADB text file is too large or binary")
		return
	}
	if !utf8.Valid(data) {
		writeError(w, http.StatusUnsupportedMediaType, "ADB editor currently supports UTF-8 text files only")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"serial": serial, "path": remotePath, "content": string(data)})
}

func (a *App) handleAdbFileSave(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readJSONBody(w, r, 1100000)
	if !ok {
		return
	}
	serial, err := validateAdbSerial(req["serial"])
	if err != nil {
		writeError(w, http.StatusBadRequest, errorText(err))
		return
	}
	remotePath, err := validateAdbRemotePath(req["path"])
	if err != nil {
		writeError(w, http.StatusBadRequest, errorText(err))
		return
	}
	content, contentIsString := req["content"].(string)
	if !adbTextExtensions[adbExtension(remotePath)] {
		writeError(w, http.StatusUnsupportedMediaType, "Only recognized text-file extensions can be saved")
		return
	}
	if !contentIsString || len(content) > 1048576 || strings.ContainsRune(content, '\x00') {
		writeError(w, http.StatusRequestEntityTooLarge, "Text content exceeds the 1 MiB editor limit or contains NUL")
		return
	}
	if confirm, _ := req["confirm"].(string); confirm != "SAVE "+remotePath {
		writeError(w, http.StatusBadRequest, "Exact remote file-save confirmation required")
		return
	}
	adb, err := a.adbRequireDevice(serial)
	if err != nil {
		adbFail(w, err, "ADB file save failed: ", 500)
		return
	}
	if _, err := adbRemoteSize(adb, serial, remotePath); err != nil {
		adbFail(w, err, "ADB file save failed: ", 500)
		return
	}
	local, err := a.adbTempPath()
	if err != nil {
		adbFail(w, err, "ADB file save failed: ", 500)
		return
	}
	defer os.Remove(local)
	if err := os.WriteFile(local, []byte(content), 0600); err != nil {
		adbFail(w, err, "ADB file save failed: ", 500)
		return
	}
	if _, err := runFixed([]string{adb, "-s", serial, "push", local, remotePath}, 60*time.Second); err != nil {
		adbFail(w, err, "ADB file save failed: ", 500)
		return
	}
	a.audit(r, "adb_file_save", serial, "ok")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": remotePath})
}

func (a *App) handleAdbFileDownload(w http.ResponseWriter, r *http.Request) {
	adb, serial, remotePath, err := a.adbQueryDevicePath(r)
	if err != nil {
		adbFail(w, err, "ADB download failed: ", 500)
		return
	}
	local, size, err := a.adbPullFile(adb, serial, remotePath, a.cfg.MaxUploadBytes)
	if err != nil {
		adbFail(w, err, "ADB download failed: ", 500)
		return
	}
	defer os.Remove(local)
	name := regexp.MustCompile(`[^A-Za-z0-9._-]+`).ReplaceAllString(path.Base(remotePath), "_")
	if name == "" {
		name = "download.bin"
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.WriteHeader(http.StatusOK)
	if f, err := os.Open(local); err == nil {
		_, _ = io.Copy(w, f)
		f.Close()
	}
}

func (a *App) handleAdbFilePreview(w http.ResponseWriter, r *http.Request) {
	adb, serial, remotePath, err := a.adbQueryDevicePath(r)
	if err != nil {
		adbFail(w, err, "Android media preview failed: ", 500)
		return
	}
	ext := adbExtension(remotePath)
	if !adbImageExtensions[ext] && !adbVideoExtensions[ext] {
		writeError(w, http.StatusUnsupportedMediaType, "Only supported image and video files may be previewed")
		return
	}
	size, err := adbRemoteSize(adb, serial, remotePath)
	if err != nil {
		adbFail(w, err, "Android media preview failed: ", 500)
		return
	}
	if size > adbMaxMediaPreview {
		writeError(w, http.StatusRequestEntityTooLarge, "Android preview files are limited to 32 MiB")
		return
	}
	local, _, err := a.adbPullFile(adb, serial, remotePath, adbMaxMediaPreview)
	if err != nil {
		adbFail(w, err, "Android media preview failed: ", 500)
		return
	}
	defer os.Remove(local)
	contentType := adbPreviewContentTypes[ext]
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	if !strings.HasPrefix(contentType, "image/") && !strings.HasPrefix(contentType, "video/") {
		writeError(w, http.StatusUnsupportedMediaType, "Unsupported Android preview media type")
		return
	}
	serveAdbFile(w, r, local, contentType, path.Base(remotePath))
}

func (a *App) handleAdbArchiveSelection(w http.ResponseWriter, r *http.Request) {
	// No requireLive in the Python dispatch for this route; the handler
	// itself answers the demo 423.
	if a.cfg.DemoMode {
		writeError(w, http.StatusLocked, "Demo mode does not access Android devices")
		return
	}
	req, ok := readJSONBody(w, r, 32768)
	if !ok {
		return
	}
	serial, err := validateAdbSerial(req["serial"])
	if err != nil {
		writeError(w, http.StatusBadRequest, errorText(err))
		return
	}
	rawPaths, isList := listField(req, "paths")
	if !isList || len(rawPaths) == 0 || len(rawPaths) > 100 {
		writeError(w, http.StatusBadRequest, "Select between 1 and 100 Android directory entries")
		return
	}
	paths := make([]string, 0, len(rawPaths))
	seen := map[string]bool{}
	dirs := map[string]bool{}
	for _, raw := range rawPaths {
		validated, err := validateAdbRemotePath(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, errorText(err))
			return
		}
		paths = append(paths, validated)
		seen[validated] = true
		dirs[path.Dir(validated)] = true
	}
	if len(seen) != len(paths) || len(dirs) != 1 {
		writeError(w, http.StatusBadRequest, "Selection must contain unique Android items from one directory")
		return
	}
	adb, err := a.adbRequireDevice(serial)
	if err != nil {
		adbFail(w, err, "ADB selection archive failed: ", 400)
		return
	}
	tmpRoot := a.statePath("tmp")
	if err := os.MkdirAll(tmpRoot, 0700); err != nil {
		adbFail(w, err, "ADB selection archive failed: ", 400)
		return
	}
	staging, err := os.MkdirTemp(tmpRoot, "adb-selection-")
	if err != nil {
		adbFail(w, err, "ADB selection archive failed: ", 400)
		return
	}
	defer os.RemoveAll(staging)
	for _, remote := range paths {
		basename := path.Base(strings.TrimSuffix(remote, "/"))
		if basename == "" || basename == "." || basename == "/" {
			basename = "item"
		}
		local := filepath.Join(staging, basename)
		if _, err := runFixed([]string{adb, "-s", serial, "pull", remote, local}, 300*time.Second); err != nil {
			adbFail(w, err, "ADB selection archive failed: ", 400)
			return
		}
	}
	archiveFile, err := os.CreateTemp(tmpRoot, "adb-selection-*.zip")
	if err != nil {
		adbFail(w, err, "ADB selection archive failed: ", 400)
		return
	}
	archivePath := archiveFile.Name()
	defer os.Remove(archivePath)
	var total int64
	count := 0
	archive := zip.NewWriter(archiveFile)
	walkErr := filepath.Walk(staging, func(current string, info os.FileInfo, err error) error {
		if err != nil || current == staging {
			return nil
		}
		fi, lerr := os.Lstat(current)
		if lerr != nil || fi.Mode()&os.ModeSymlink != 0 {
			if fi != nil && fi.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if fi.Mode().IsRegular() {
			total += fi.Size()
		} else if !fi.IsDir() {
			return nil
		}
		count++
		if count > adbMaxArchiveFiles || total > a.cfg.MaxPackageBytes {
			return overflowInputErrorf("ADB selection exceeds the configured archive limits")
		}
		rel, err := filepath.Rel(staging, current)
		if err != nil {
			return err
		}
		arcname := filepath.ToSlash(rel)
		if fi.IsDir() {
			_, err := archive.Create(arcname + "/")
			return err
		}
		header := &zip.FileHeader{Name: arcname, Method: zip.Store}
		header.SetMode(fi.Mode())
		writer, err := archive.CreateHeader(header)
		if err != nil {
			return err
		}
		source, err := os.Open(current)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(writer, source)
		source.Close()
		return copyErr
	})
	if walkErr == nil {
		walkErr = archive.Close()
	} else {
		archive.Close()
	}
	closeErr := archiveFile.Close()
	if walkErr != nil {
		adbFail(w, walkErr, "ADB selection archive failed: ", 400)
		return
	}
	if closeErr != nil {
		adbFail(w, closeErr, "ADB selection archive failed: ", 400)
		return
	}
	fi, err := os.Stat(archivePath)
	if err != nil {
		adbFail(w, err, "ADB selection archive failed: ", 400)
		return
	}
	if fi.Size() > a.cfg.MaxPackageBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "ADB archive exceeds the configured transfer limit")
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="android-selection.zip"`)
	w.Header().Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
	w.WriteHeader(http.StatusOK)
	if f, err := os.Open(archivePath); err == nil {
		_, _ = io.Copy(w, f)
		f.Close()
	}
}

func (a *App) handleAdbArchiveUpload(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	serial, err := validateAdbSerial(queryOne(r, "serial", ""))
	if err != nil {
		writeError(w, http.StatusBadRequest, errorText(err))
		return
	}
	remoteDir, err := validateAdbRemotePath(queryOne(r, "path", ""))
	if err != nil {
		writeError(w, http.StatusBadRequest, errorText(err))
		return
	}
	filename := queryOne(r, "name", "")
	confirm := queryOne(r, "confirm", "")
	supported := false
	for _, suffix := range []string{".zip", ".tar", ".tar.gz", ".tgz", ".tar.xz", ".txz"} {
		if strings.HasSuffix(strings.ToLower(filename), suffix) {
			supported = true
		}
	}
	if !allowedName(filename) || !supported {
		writeError(w, http.StatusBadRequest, "Supported archive types: ZIP, TAR, TAR.GZ, TGZ, TAR.XZ, TXZ")
		return
	}
	if confirm != "UPLOAD ARCHIVE "+filename+" TO "+remoteDir {
		writeError(w, http.StatusBadRequest, "Exact archive and Android destination confirmation required")
		return
	}
	adb, err := a.adbRequireDevice(serial)
	if err != nil {
		adbFail(w, err, "ADB archive upload failed: ", 500)
		return
	}
	tmpRoot := a.statePath("tmp")
	if err := os.MkdirAll(tmpRoot, 0700); err != nil {
		adbFail(w, err, "ADB archive upload failed: ", 500)
		return
	}
	staging, err := os.MkdirTemp(tmpRoot, "adb-upload-")
	if err != nil {
		adbFail(w, err, "ADB archive upload failed: ", 500)
		return
	}
	archiveLocal := filepath.Join(staging, "upload-archive")
	size, err := a.streamUpload(r, archiveLocal, a.cfg.MaxPackageBytes)
	if err != nil {
		os.RemoveAll(staging)
		adbUploadFail(w, err, "ADB archive upload failed: ")
		return
	}
	extracted := filepath.Join(staging, "extracted")
	if err := os.Mkdir(extracted, 0700); err != nil {
		os.RemoveAll(staging)
		adbFail(w, err, "ADB archive upload failed: ", 500)
		return
	}
	result, err := a.adbExtractArchiveSafe(archiveLocal, extracted)
	if err != nil {
		os.RemoveAll(staging)
		adbFail(w, err, "ADB archive upload failed: ", 500)
		return
	}
	dirEntries, err := os.ReadDir(extracted)
	if err != nil {
		os.RemoveAll(staging)
		adbFail(w, err, "ADB archive upload failed: ", 500)
		return
	}
	entries := make([]string, 0, len(dirEntries))
	for _, entry := range dirEntries {
		entries = append(entries, entry.Name())
	}
	sort.Strings(entries)
	if len(entries) == 0 {
		os.RemoveAll(staging)
		writeError(w, http.StatusBadRequest, "Archive contains no uploadable files or folders")
		return
	}
	job, err := a.jobs.start("ADB archive upload "+filename+" to "+serial, func() (string, error) {
		defer os.RemoveAll(staging)
		outputs := []string{}
		for _, name := range entries {
			local := filepath.Join(extracted, name)
			target := path.Join(remoteDir, name)
			output, err := runFixed([]string{adb, "-s", serial, "push", local, target}, 600*time.Second)
			if err != nil {
				return "", err
			}
			outputs = append(outputs, output)
		}
		return fmt.Sprintf("Uploaded %d archive entries (%d files, %d directories, %d bytes expanded).\n%s",
			len(entries), result.files, result.directories, result.bytes, strings.Join(outputs, "\n")), nil
	})
	if err != nil {
		os.RemoveAll(staging)
		adbFail(w, err, "ADB archive upload failed: ", 500)
		return
	}
	a.audit(r, "adb_archive_upload", serial+":"+remoteDir, "started bytes="+strconv.FormatInt(size, 10))
	writeJSON(w, http.StatusAccepted, job)
}

func (a *App) handleAdbFileUpload(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	serial, err := validateAdbSerial(queryOne(r, "serial", ""))
	if err != nil {
		writeError(w, http.StatusBadRequest, errorText(err))
		return
	}
	directory, err := validateAdbRemotePath(queryOne(r, "path", ""))
	if err != nil {
		writeError(w, http.StatusBadRequest, errorText(err))
		return
	}
	filename := queryOne(r, "filename", "")
	if !allowedName(filename) {
		writeError(w, http.StatusBadRequest, "Invalid Android upload filename")
		return
	}
	target := path.Join(directory, filename)
	if queryOne(r, "confirm", "") != "UPLOAD "+target {
		writeError(w, http.StatusBadRequest, "Exact remote upload confirmation required")
		return
	}
	adb, err := a.adbRequireDevice(serial)
	if err != nil {
		adbFail(w, err, "ADB upload failed: ", 500)
		return
	}
	local := a.statePath("adb-upload-" + randomID() + randomID())
	defer os.Remove(local)
	count, err := a.streamUpload(r, local, a.cfg.MaxUploadBytes)
	if err != nil {
		adbUploadFail(w, err, "ADB upload failed: ")
		return
	}
	result, err := runFixed([]string{adb, "-s", serial, "push", local, target}, 300*time.Second)
	if err != nil {
		adbFail(w, err, "ADB upload failed: ", 500)
		return
	}
	a.audit(r, "adb_file_upload", serial, "ok")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "path": target, "bytes": count, "message": lastChars(result, 500),
	})
}

func (a *App) handleAdbFileCopy(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readJSONBody(w, r, 8192)
	if !ok {
		return
	}
	serial, err := validateAdbSerial(req["serial"])
	if err != nil {
		writeError(w, http.StatusBadRequest, errorText(err))
		return
	}
	source, err := validateAdbRemotePath(req["source"])
	if err != nil {
		writeError(w, http.StatusBadRequest, errorText(err))
		return
	}
	destination, err := validateAdbRemotePath(req["destination"])
	if err != nil {
		writeError(w, http.StatusBadRequest, errorText(err))
		return
	}
	if source == destination {
		writeError(w, http.StatusBadRequest, "Source and destination are identical")
		return
	}
	if confirm, _ := req["confirm"].(string); confirm != "COPY "+source+" -> "+destination {
		writeError(w, http.StatusBadRequest, "Exact remote file-copy confirmation required")
		return
	}
	adb, err := a.adbRequireDevice(serial)
	if err != nil {
		adbFail(w, err, "ADB file copy failed: ", 500)
		return
	}
	job, err := a.jobs.start("ADB copy "+source+" -> "+destination, func() (string, error) {
		localPath, size, err := a.adbPullFile(adb, serial, source, a.cfg.MaxUploadBytes)
		if err != nil {
			return "", err
		}
		defer os.Remove(localPath)
		output, err := runFixed([]string{adb, "-s", serial, "push", localPath, destination}, 300*time.Second)
		if err != nil {
			return "", err
		}
		a.audit(r, "adb_file_copy", serial, "ok")
		return fmt.Sprintf("Copied %d bytes from %s to %s\n%s", size, source, destination, lastChars(output, 500)), nil
	})
	if err != nil {
		adbFail(w, err, "ADB file copy failed: ", 500)
		return
	}
	a.audit(r, "adb_file_copy", serial, "started")
	writeJSON(w, http.StatusAccepted, job)
}
