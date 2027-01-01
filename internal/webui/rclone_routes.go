package webui

// Rclone HTTP handlers mirroring the Handler.rclone_* methods and the
// dispatch table in ffp-webui, including demo-mode shapes and the
// ValueError/RuntimeError to HTTP status mapping per route.

import (
	"errors"
	"fmt"
	"net/http"
	"path"
	"strconv"
	"strings"
)

const rcloneMaxMediaPreviewBytes = 33554432 // 32 MiB, MAX_MEDIA_PREVIEW_BYTES

var rclonePreviewContentTypes = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
	".gif": "image/gif", ".webp": "image/webp", ".bmp": "image/bmp",
	".mp4": "video/mp4", ".m4v": "video/mp4", ".webm": "video/webm",
	".mov": "video/quicktime", ".ogv": "video/ogg", ".ogg": "audio/ogg",
	".mkv": "video/x-matroska",
}

func (a *App) rcloneRoutes() []route {
	// Create the bridge eagerly (no rcd process yet, that stays lazy) so
	// the "rclone" state key always holds the bridge for other areas.
	a.rcloneBridge()
	return []route{
		{Method: "GET", Path: "/api/rclone/status", Handler: a.handleRcloneStatus},
		{Method: "GET", Path: "/api/rclone/remotes", Handler: a.handleRcloneRemotes},
		{Method: "GET", Path: "/api/rclone/remote", Handler: a.handleRcloneRemote},
		{Method: "GET", Path: "/api/rclone/providers", Handler: a.handleRcloneProviders},
		{Method: "GET", Path: "/api/rclone/oauth", Handler: a.handleRcloneOAuthStatus},
		{Method: "GET", Path: "/api/rclone/files", Handler: a.handleRcloneFiles},
		{Method: "GET", Path: "/api/rclone/preview", Handler: a.handleRclonePreview},
		{Method: "GET", Path: "/api/rclone/jobs/", Handler: a.handleRcloneJob},
		{Method: "POST", Path: "/api/rclone/config/create", Handler: a.handleRcloneConfigCreate},
		{Method: "POST", Path: "/api/rclone/config/update", Handler: a.handleRcloneConfigUpdate},
		{Method: "POST", Path: "/api/rclone/config/delete", Handler: a.handleRcloneConfigDelete},
		{Method: "POST", Path: "/api/rclone/config/continue", Handler: a.handleRcloneConfigContinue},
		{Method: "POST", Path: "/api/rclone/config/cancel", Handler: a.handleRcloneConfigCancel},
		{Method: "POST", Path: "/api/rclone/oauth/stop", Handler: a.handleRcloneOAuthStop},
		{Method: "POST", Path: "/api/rclone/copy", Handler: a.handleRcloneCopy},
	}
}

// readDispatchJSON mirrors dispatch-level read_json failures: 413 for an
// oversized body, 400 otherwise.
func readDispatchJSON(w http.ResponseWriter, r *http.Request, limit int64) (map[string]any, bool) {
	request, err := readJSONMap(r, limit)
	if err != nil {
		if errors.Is(err, errTooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, err.Error())
		} else {
			writeError(w, http.StatusBadRequest, err.Error())
		}
		return nil, false
	}
	return request, true
}

func (a *App) handleRcloneStatus(w http.ResponseWriter, r *http.Request) {
	if a.cfg.DemoMode {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": true, "version": "demo", "remotes": 1, "demo": true,
			"note": "Ukázkový remote; změny jsou vypnuté.",
		})
		return
	}
	writeJSON(w, http.StatusOK, a.rcloneBridge().status())
}

func (a *App) handleRcloneRemotes(w http.ResponseWriter, r *http.Request) {
	if a.cfg.DemoMode {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": true, "demo": true,
			"remotes": []map[string]any{{"name": "DemoDrive", "type": "demo", "kind": "rclone"}},
		})
		return
	}
	remotes, err := a.rcloneBridge().remoteDetails()
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false, "remotes": []map[string]any{},
			"error": rcloneTrunc(err.Error(), 500),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"available": true, "remotes": remotes})
}

func (a *App) handleRcloneRemote(w http.ResponseWriter, r *http.Request) {
	if a.cfg.DemoMode {
		writeError(w, http.StatusLocked, "Demo režim nepovoluje úpravy vzdálených úložišť")
		return
	}
	profile, err := a.rcloneBridge().remoteEditProfile(queryOne(r, "name", ""))
	if err != nil {
		if rcloneIsValue(err) {
			writeError(w, http.StatusBadRequest, err.Error())
		} else {
			writeError(w, http.StatusBadGateway, rcloneTrunc(err.Error(), 800))
		}
		return
	}
	writeJSON(w, http.StatusOK, profile)
}

func (a *App) handleRcloneProviders(w http.ResponseWriter, r *http.Request) {
	if a.cfg.DemoMode {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false, "demo": true, "providers": []map[string]any{},
			"error": "Demo režim nepřipojuje úložiště.",
		})
		return
	}
	providers, err := a.rcloneBridge().providers(false)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"available": false, "providers": []map[string]any{},
			"error": rcloneTrunc(err.Error(), 500),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"available": true, "providers": providers})
}

func (a *App) handleRcloneOAuthStatus(w http.ResponseWriter, r *http.Request) {
	if a.cfg.DemoMode {
		writeJSON(w, http.StatusOK, map[string]any{
			"supported": false, "status": "unsupported", "auth_url": "",
			"note": "Demo režim OAuth nepoužívá.",
		})
		return
	}
	status, err := a.rcloneBridge().oauthStatus()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, rcloneTrunc(err.Error(), 800))
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (a *App) handleRcloneOAuthStop(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	if _, ok := readDispatchJSON(w, r, 4096); !ok {
		return
	}
	result, err := a.rcloneBridge().oauthStop()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, rcloneTrunc(err.Error(), 800))
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (a *App) handleRcloneFiles(w http.ResponseWriter, r *http.Request) {
	remote := queryOne(r, "remote", "")
	rawPath := queryOne(r, "path", "/")
	if a.cfg.DemoMode {
		clean, err := normalizeRcloneRemotePath(rawPath)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if remote != "DemoDrive" {
			writeError(w, http.StatusNotFound, "Demo remote not found")
			return
		}
		var entries []map[string]any
		switch clean {
		case "":
			entries = []map[string]any{
				{"name": "Documents", "path": "/Documents", "directory": true, "size": 0, "modified": ""},
				{"name": "sample.jpg", "path": "/sample.jpg", "directory": false, "size": 184320, "modified": ""},
			}
		case "Documents":
			entries = []map[string]any{
				{"name": "readme.txt", "path": "/Documents/readme.txt", "directory": false, "size": 128, "modified": ""},
			}
		default:
			entries = []map[string]any{}
		}
		displayPath := "/"
		if clean != "" {
			displayPath = "/" + clean
		}
		parent := ""
		if idx := strings.LastIndex(clean, "/"); idx >= 0 {
			parent = "/" + clean[:idx]
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"remote": remote, "path": displayPath, "parent": parent,
			"entries": entries, "demo": true,
		})
		return
	}
	result, err := a.rcloneBridge().files(remote, rawPath)
	if err != nil {
		if rcloneIsValue(err) {
			writeError(w, http.StatusBadRequest, err.Error())
		} else {
			writeError(w, http.StatusServiceUnavailable, rcloneTrunc(err.Error(), 800))
		}
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (a *App) handleRclonePreview(w http.ResponseWriter, r *http.Request) {
	if a.cfg.DemoMode {
		writeError(w, http.StatusLocked, "Demo mode does not fetch media from Rclone remotes")
		return
	}
	remote := queryOne(r, "remote", "")
	remotePath := queryOne(r, "path", "")
	contentType, allowed := rclonePreviewContentTypes[rclonePreviewExt(remotePath)]
	if !allowed {
		writeError(w, http.StatusUnsupportedMediaType, "Only supported image and video files may be previewed")
		return
	}
	data, err := a.rcloneBridge().previewBytes(remote, remotePath, rcloneMaxMediaPreviewBytes)
	if err != nil {
		switch {
		case rcloneIsValue(err):
			writeError(w, http.StatusBadRequest, err.Error())
		case rcloneIsRuntime(err):
			status := http.StatusBadGateway
			if strings.Contains(err.Error(), "32 MiB") {
				status = http.StatusRequestEntityTooLarge
			}
			writeError(w, status, rcloneTrunc(err.Error(), 800))
		default:
			writeError(w, http.StatusInternalServerError, "Request failed safely")
		}
		return
	}
	if !strings.HasPrefix(contentType, "image/") && !strings.HasPrefix(contentType, "video/") {
		writeError(w, http.StatusUnsupportedMediaType, "Unsupported Rclone preview media type")
		return
	}
	streamRclonePreview(w, r, data, contentType, path.Base(remotePath))
}

// rclonePreviewExt mirrors os.path.splitext(...)[1].lower(): a leading-dot
// basename has no extension.
func rclonePreviewExt(remotePath string) string {
	base := path.Base(remotePath)
	idx := strings.LastIndex(base, ".")
	if idx <= 0 {
		return ""
	}
	return strings.ToLower(base[idx:])
}

// streamRclonePreview mirrors Handler.stream_bytes(ranges=True).
func streamRclonePreview(w http.ResponseWriter, r *http.Request, data []byte, contentType, filename string) {
	size := len(data)
	start, end, status := 0, size-1, http.StatusOK
	if end < 0 {
		end = 0
	}
	if rangeHeader := r.Header.Get("Range"); rangeHeader != "" {
		first, last, valid := parseRcloneRange(rangeHeader)
		if !valid || size == 0 {
			writeRcloneRangeError(w, size)
			return
		}
		if first != "" {
			start, _ = strconv.Atoi(first)
			if last != "" {
				end, _ = strconv.Atoi(last)
			} else {
				end = size - 1
			}
		} else {
			suffix, _ := strconv.Atoi(last)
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
			writeRcloneRangeError(w, size)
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
	w.Header().Set("Content-Disposition", "inline; filename=\""+rcloneQuoteFilename(filename)+"\"")
	w.Header().Set("Content-Length", strconv.Itoa(length))
	w.Header().Set("Accept-Ranges", "bytes")
	if status == http.StatusPartialContent {
		w.Header().Set("Content-Range", "bytes "+strconv.Itoa(start)+"-"+strconv.Itoa(end)+"/"+strconv.Itoa(size))
	}
	w.WriteHeader(status)
	if r.Method != http.MethodHead && length > 0 {
		_, _ = w.Write(data[start : end+1])
	}
}

func parseRcloneRange(header string) (string, string, bool) {
	value := strings.TrimSpace(header)
	if !strings.HasPrefix(value, "bytes=") {
		return "", "", false
	}
	first, last, found := strings.Cut(value[len("bytes="):], "-")
	if !found || strings.Contains(last, "-") {
		return "", "", false
	}
	for _, part := range []string{first, last} {
		for _, ch := range part {
			if ch < '0' || ch > '9' {
				return "", "", false
			}
		}
	}
	return first, last, true
}

func writeRcloneRangeError(w http.ResponseWriter, size int) {
	w.Header().Set("Content-Range", "bytes */"+strconv.Itoa(size))
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
}

// rcloneQuoteFilename mirrors urllib.parse.quote with its default safe set.
func rcloneQuoteFilename(name string) string {
	var builder strings.Builder
	for _, b := range []byte(name) {
		if b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' ||
			strings.ContainsRune("_.-~/", rune(b)) {
			builder.WriteByte(b)
		} else {
			fmt.Fprintf(&builder, "%%%02X", b)
		}
	}
	return builder.String()
}

// rcloneConfigResult writes a wizard result or maps the error like the
// Python config handlers (ValueError 400, RuntimeError 409, other 502).
func (a *App) rcloneConfigResult(w http.ResponseWriter, r *http.Request, result map[string]any, err error, auditAction string) {
	if err != nil {
		switch {
		case rcloneIsValue(err):
			writeError(w, http.StatusBadRequest, err.Error())
		case rcloneIsRuntime(err):
			writeError(w, http.StatusConflict, rcloneTrunc(err.Error(), 800))
		default:
			writeError(w, http.StatusBadGateway, rcloneTrunc(err.Error(), 1000))
		}
		return
	}
	if result["complete"] == true && auditAction != "" {
		remote, _ := result["remote"].(string)
		a.audit(r, auditAction, remote, "ok")
	}
	writeJSON(w, http.StatusOK, result)
}

func (a *App) handleRcloneConfigCreate(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	request, ok := readDispatchJSON(w, r, 65536)
	if !ok {
		return
	}
	result, err := a.rcloneBridge().createRemote(request)
	a.rcloneConfigResult(w, r, result, err, "rclone_remote_create")
}

func (a *App) handleRcloneConfigUpdate(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	request, ok := readDispatchJSON(w, r, 65536)
	if !ok {
		return
	}
	result, err := a.rcloneBridge().updateRemote(request)
	a.rcloneConfigResult(w, r, result, err, "rclone_remote_update")
}

func (a *App) handleRcloneConfigDelete(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	request, ok := readDispatchJSON(w, r, 4096)
	if !ok {
		return
	}
	result, err := a.rcloneBridge().deleteRemote(request)
	if err != nil {
		a.rcloneConfigResult(w, r, nil, err, "")
		return
	}
	remote, _ := result["remote"].(string)
	a.audit(r, "rclone_remote_delete", remote, "ok")
	writeJSON(w, http.StatusOK, result)
}

func (a *App) handleRcloneConfigContinue(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	request, ok := readDispatchJSON(w, r, 12288)
	if !ok {
		return
	}
	result, err := a.rcloneBridge().continueRemote(request)
	auditAction := ""
	if err == nil && result["complete"] == true {
		action, _ := result["action"].(string)
		if action == "" {
			action = "create"
		}
		auditAction = "rclone_remote_" + action
	}
	a.rcloneConfigResult(w, r, result, err, auditAction)
}

func (a *App) handleRcloneConfigCancel(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	request, ok := readDispatchJSON(w, r, 4096)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, a.rcloneBridge().cancelRemote(request))
}

func (a *App) handleRcloneCopy(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	request, ok := readDispatchJSON(w, r, 65536)
	if !ok {
		return
	}
	job, err := a.rcloneBridge().startCopy(request)
	if err != nil {
		switch {
		case rcloneIsValue(err):
			writeError(w, http.StatusBadRequest, err.Error())
		case rcloneIsRuntime(err):
			writeError(w, http.StatusConflict, rcloneTrunc(err.Error(), 800))
		default:
			writeError(w, http.StatusBadGateway, "Could not start the rclone transfer")
		}
		return
	}
	total, _ := job["total"].(int)
	a.audit(r, "rclone_copy", strconv.Itoa(total)+" items", "started")
	writeJSON(w, http.StatusAccepted, job)
}

func (a *App) handleRcloneJob(w http.ResponseWriter, r *http.Request) {
	jid := strings.TrimPrefix(r.URL.Path, "/api/rclone/jobs/")
	job := a.rcloneBridge().job(jid)
	if job == nil {
		writeError(w, http.StatusNotFound, "Rclone job not found")
		return
	}
	writeJSON(w, http.StatusOK, job)
}
