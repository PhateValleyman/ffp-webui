package webui

// GitHub self-update handlers mirroring the dispatch entries and
// Handler.self_update_install() in ffp-webui. The automatic check starts
// with the registrar in live mode only (Python starts it in Backend
// construction); demo mode never contacts GitHub.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Injectable seams for tests; production uses the fixed command lookup and
// the shared runFixed helper.
var (
	selfUpdateFunpkgLookup = commandPath
	selfUpdateRunFixed     = runFixed
)

func (a *App) selfUpdateRoutes() []route {
	// Live startup check plus 24h repeats; staging only, no install.
	// Under `go test` the automatic check stays off unless a fake fetcher
	// is injected, so tests creating live apps never contact GitHub.
	if !a.cfg.DemoMode && selfUpdateAutoCheckEnabled &&
		(!testing.Testing() || selfUpdateFetcherOverride != nil) {
		a.selfUpdater().start()
	}
	return []route{
		{Method: "GET", Path: "/api/self-update", Handler: a.handleSelfUpdateStatus},
		{Method: "POST", Path: "/api/self-update/check", Handler: a.handleSelfUpdateCheck},
		{Method: "POST", Path: "/api/self-update/install", Handler: a.handleSelfUpdateInstall},
	}
}

func (a *App) handleSelfUpdateStatus(w http.ResponseWriter, r *http.Request) {
	if a.cfg.DemoMode {
		writeJSON(w, http.StatusOK, map[string]any{
			"current_version": WebUIVersion, "state": "demo",
			"automatic_check": false, "interval_hours": 24, "latest_version": "",
			"release_url": "", "asset_name": "", "staged_path": "", "sha256": "",
			"last_checked_at": "", "error": "", "notes": "Demo režim nekontaktuje GitHub.",
		})
		return
	}
	writeJSON(w, http.StatusOK, a.selfUpdater().status())
}

func (a *App) handleSelfUpdateCheck(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	updater := a.selfUpdater()
	job, err := a.jobs.start("check FFP-WebUI GitHub release", func() (string, error) {
		encoded, err := json.Marshal(updater.checkNow())
		if err != nil {
			return "", err
		}
		return string(encoded), nil
	})
	if err != nil {
		writeError(w, http.StatusConflict, selfUpdateTrunc(err.Error(), 300))
		return
	}
	writeJSON(w, http.StatusAccepted, job)
}

// handleSelfUpdateInstall mirrors self_update_install(): exact archive-name
// confirmation, staged path and digest re-verified, then funpkg -i (a new
// full package name is not in funpkg's inventory, so -u would report
// "Not installed") and an inventory check that the update really landed.
func (a *App) handleSelfUpdateInstall(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	request, ok := readDispatchJSON(w, r, 8192)
	if !ok {
		return
	}
	for key := range request {
		if key != "confirm" {
			writeError(w, http.StatusBadRequest, "Only an exact update confirmation is accepted")
			return
		}
	}
	target, err := a.selfUpdater().verifiedInstallTarget()
	if err != nil {
		writeError(w, http.StatusConflict, "No verified GitHub installer is ready, or its contents changed")
		return
	}
	confirm := "UPGRADE " + target["asset_name"]
	if value, _ := request["confirm"].(string); value != confirm {
		writeError(w, http.StatusBadRequest, "Exact verified update confirmation required")
		return
	}
	packagePath, err := a.packagePath(target["path"])
	if err != nil || packagePath != target["path"] {
		writeError(w, http.StatusConflict, "Verified staged installer is no longer available")
		return
	}
	actual, err := selfUpdateSHA256File(packagePath)
	if err != nil || !strings.EqualFold(actual, target["sha256"]) {
		writeError(w, http.StatusUnprocessableEntity, "Verified installer SHA-256 changed; funpkg was not run")
		return
	}
	funpkg := selfUpdateFunpkgLookup("funpkg")
	if funpkg == "" {
		writeError(w, http.StatusServiceUnavailable, "funpkg was not found")
		return
	}
	kind := "funpkg -i verified " + target["asset_name"]
	assetName := target["asset_name"]
	operate := func() (string, error) {
		output, err := selfUpdateRunFixed([]string{funpkg, "-i", packagePath}, a.operationTimeout())
		if err != nil {
			return "", err
		}
		installedOutput, err := selfUpdateRunFixed([]string{funpkg, "-q", "."}, 20*time.Second)
		if err != nil {
			return "", err
		}
		expectedName := strings.TrimSuffix(assetName, ".txz")
		for _, line := range strings.Split(installedOutput, "\n") {
			if strings.TrimSpace(line) == expectedName {
				return output, nil
			}
		}
		return "", errSelfUpdateNotInstalled
	}
	job, err := a.jobs.start(kind, operate)
	if err != nil {
		writeError(w, http.StatusConflict, selfUpdateTrunc(err.Error(), 300))
		return
	}
	a.audit(r, "package_self_update", assetName, "started")
	writeJSON(w, http.StatusAccepted, job)
}

var errSelfUpdateNotInstalled = &selfUpdateInstallError{
	msg: "funpkg did not report the FFP-WebUI update as installed",
}

type selfUpdateInstallError struct{ msg string }

func (e *selfUpdateInstallError) Error() string { return e.msg }
