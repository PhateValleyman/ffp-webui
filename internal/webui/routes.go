package webui

import (
	"net/http"
	"strings"
)

// WebUIVersion is the single version constant shared by the Go backend,
// the frontend (FRONTEND_VERSION in assets/app.js) and the Python backend.
const WebUIVersion = "2.0.0"

// route is one registered API route. The explicit table below is used both
// for mux registration and by the contract tests, so coverage of the full
// Python/frontend API surface can be verified mechanically.
type route struct {
	Method  string
	Path    string
	Handler http.HandlerFunc
}

// contractRoute identifies a route in the shared API contract without a handler.
type contractRoute struct {
	Method string
	Path   string
}

// apiContract is the complete API surface of the Python backend: every
// /api path used by the frontend plus the Python-only /api/adb/copy and
// /api/users/env. Prefix routes keep their trailing slash.
var apiContract = []contractRoute{
	{Method: "GET", Path: "/api/adb"},
	{Method: "GET", Path: "/api/adb/apps"},
	{Method: "POST", Path: "/api/adb/apps/action"},
	{Method: "GET", Path: "/api/adb/apps/apk"},
	{Method: "POST", Path: "/api/adb/apps/install"},
	{Method: "POST", Path: "/api/adb/archive-selection"},
	{Method: "POST", Path: "/api/adb/archive-upload"},
	{Method: "POST", Path: "/api/adb/connect"},
	{Method: "POST", Path: "/api/adb/copy"},
	{Method: "POST", Path: "/api/adb/disconnect"},
	{Method: "GET", Path: "/api/adb/download"},
	{Method: "GET", Path: "/api/adb/file"},
	{Method: "GET", Path: "/api/adb/files"},
	{Method: "POST", Path: "/api/adb/open-webui"},
	{Method: "GET", Path: "/api/adb/preview"},
	{Method: "POST", Path: "/api/adb/reboot"},
	{Method: "POST", Path: "/api/adb/run-script"},
	{Method: "POST", Path: "/api/adb/save"},
	{Method: "GET", Path: "/api/adb/screen"},
	{Method: "POST", Path: "/api/adb/screen/input"},
	{Method: "POST", Path: "/api/adb/server"},
	{Method: "POST", Path: "/api/adb/upload"},
	{Method: "GET", Path: "/api/cron"},
	{Method: "POST", Path: "/api/cron"},
	{Method: "GET", Path: "/api/env"},
	{Method: "POST", Path: "/api/env"},
	{Method: "GET", Path: "/api/env/login"},
	{Method: "GET", Path: "/api/env/profiles"},
	{Method: "GET", Path: "/api/files"},
	{Method: "GET", Path: "/api/files/archive"},
	{Method: "HEAD", Path: "/api/files/archive"},
	{Method: "POST", Path: "/api/files/archive-selection"},
	{Method: "POST", Path: "/api/files/archive-upload"},
	{Method: "POST", Path: "/api/files/chmod"},
	{Method: "POST", Path: "/api/files/create"},
	{Method: "POST", Path: "/api/files/delete"},
	{Method: "GET", Path: "/api/files/download"},
	{Method: "GET", Path: "/api/files/preview"},
	{Method: "HEAD", Path: "/api/files/preview"},
	{Method: "GET", Path: "/api/files/read"},
	{Method: "POST", Path: "/api/files/rename"},
	{Method: "POST", Path: "/api/files/run"},
	{Method: "POST", Path: "/api/files/save"},
	{Method: "POST", Path: "/api/files/upload"},
	{Method: "GET", Path: "/api/health"},
	{Method: "GET", Path: "/api/jobs/"},
	{Method: "GET", Path: "/api/luanti"},
	{Method: "POST", Path: "/api/luanti/action"},
	{Method: "GET", Path: "/api/luanti/backup"},
	{Method: "GET", Path: "/api/luanti/backups"},
	{Method: "POST", Path: "/api/luanti/config"},
	{Method: "POST", Path: "/api/luanti/item/backup"},
	{Method: "POST", Path: "/api/luanti/item/delete"},
	{Method: "POST", Path: "/api/luanti/item/upload"},
	{Method: "GET", Path: "/api/luanti/log"},
	{Method: "POST", Path: "/api/luanti/mod"},
	{Method: "POST", Path: "/api/luanti/paths"},
	{Method: "POST", Path: "/api/luanti/permissions"},
	{Method: "POST", Path: "/api/luanti/player"},
	{Method: "GET", Path: "/api/luanti/players"},
	{Method: "GET", Path: "/api/luanti/readme"},
	{Method: "POST", Path: "/api/luanti/world"},
	{Method: "GET", Path: "/api/packages"},
	{Method: "POST", Path: "/api/packages/action"},
	{Method: "GET", Path: "/api/packages/catalog"},
	{Method: "POST", Path: "/api/packages/catalog/action"},
	{Method: "POST", Path: "/api/packages/catalog/update"},
	{Method: "GET", Path: "/api/packages/detail"},
	{Method: "POST", Path: "/api/packages/fetch"},
	{Method: "POST", Path: "/api/packages/uninstall"},
	{Method: "POST", Path: "/api/packages/upload"},
	{Method: "POST", Path: "/api/power"},
	{Method: "POST", Path: "/api/rclone/config/cancel"},
	{Method: "POST", Path: "/api/rclone/config/continue"},
	{Method: "POST", Path: "/api/rclone/config/create"},
	{Method: "POST", Path: "/api/rclone/config/delete"},
	{Method: "POST", Path: "/api/rclone/config/update"},
	{Method: "POST", Path: "/api/rclone/copy"},
	{Method: "GET", Path: "/api/rclone/files"},
	{Method: "GET", Path: "/api/rclone/jobs/"},
	{Method: "GET", Path: "/api/rclone/oauth"},
	{Method: "POST", Path: "/api/rclone/oauth/stop"},
	{Method: "GET", Path: "/api/rclone/preview"},
	{Method: "GET", Path: "/api/rclone/providers"},
	{Method: "GET", Path: "/api/rclone/remote"},
	{Method: "GET", Path: "/api/rclone/remotes"},
	{Method: "GET", Path: "/api/rclone/status"},
	{Method: "GET", Path: "/api/self-update"},
	{Method: "POST", Path: "/api/self-update/check"},
	{Method: "POST", Path: "/api/self-update/install"},
	{Method: "GET", Path: "/api/services"},
	{Method: "POST", Path: "/api/services/action"},
	{Method: "POST", Path: "/api/services/manage"},
	{Method: "GET", Path: "/api/ssh"},
	{Method: "POST", Path: "/api/ssh/validate"},
	{Method: "GET", Path: "/api/sshfs/files"},
	{Method: "POST", Path: "/api/sshfs/mount"},
	{Method: "POST", Path: "/api/sshfs/unmount"},
	{Method: "GET", Path: "/api/system"},
	{Method: "POST", Path: "/api/terminal/close"},
	{Method: "POST", Path: "/api/terminal/input"},
	{Method: "GET", Path: "/api/terminal/read"},
	{Method: "POST", Path: "/api/terminal/start"},
	{Method: "GET", Path: "/api/tweaks"},
	{Method: "GET", Path: "/api/tweaks/cron"},
	{Method: "POST", Path: "/api/tweaks/cron"},
	{Method: "GET", Path: "/api/users"},
	{Method: "POST", Path: "/api/users/action"},
	{Method: "POST", Path: "/api/users/add"},
	{Method: "POST", Path: "/api/users/delete"},
	{Method: "POST", Path: "/api/users/edit"},
	{Method: "POST", Path: "/api/users/env"},
	{Method: "POST", Path: "/api/users/password"},
	{Method: "GET", Path: "/api/zypkg"},
	{Method: "POST", Path: "/api/zypkg/action"},
	{Method: "POST", Path: "/api/zypkg/update-list"},
}

// allRoutes assembles the route table from the core handlers and the
// per-area registrars. Each area owns its registrar in its own file.
func (a *App) allRoutes() []route {
	routes := []route{
		{Method: "GET", Path: "/api/health", Handler: a.handleHealth},
	}
	routes = append(routes, a.fileRoutes()...)
	routes = append(routes, a.packageRoutes()...)
	routes = append(routes, a.systemRoutes()...)
	routes = append(routes, a.terminalRoutes()...)
	routes = append(routes, a.adbRoutes()...)
	routes = append(routes, a.luantiRoutes()...)
	routes = append(routes, a.rcloneRoutes()...)
	routes = append(routes, a.selfUpdateRoutes()...)
	return routes
}

func (a *App) routes() {
	a.mux.HandleFunc("GET /", a.serveIndex)
	a.mux.HandleFunc("GET /assets/", a.serveAsset)
	a.mux.HandleFunc("HEAD /assets/", a.serveAsset)
	for _, r := range a.allRoutes() {
		a.mux.HandleFunc(r.Method+" "+r.Path, r.Handler)
	}
	// Unknown API routes answer like the Python backend: 405 with the
	// method, path and server version so the UI can diagnose a mismatch.
	a.mux.HandleFunc("GET /api/", a.handleUnknownAPI)
	a.mux.HandleFunc("POST /api/", a.handleUnknownAPI)
}

func (a *App) handleUnknownAPI(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.URL.Path, "/api/") {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, http.StatusMethodNotAllowed, map[string]any{
		"error":          "Method not allowed or route not found",
		"method":         r.Method,
		"path":           r.URL.Path,
		"server_version": WebUIVersion,
	})
}
