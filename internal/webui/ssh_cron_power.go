package webui

import (
	"net/http"
	"os"
	"strings"
	"time"
)

// Fixed SSH, cron and power target paths, as variables for tests.
var (
	sshdServicePath = "/ffp/start/sshd.sh"
	rebootBinary    = "/sbin/reboot"
	poweroffBinary  = "/sbin/poweroff"
	powerDelay      = 2 * time.Second
)

func (a *App) handleSSHGet(w http.ResponseWriter, r *http.Request) {
	if a.cfg.DemoMode {
		writeJSON(w, http.StatusOK, map[string]any{
			"demo": true, "ssh_available": false, "sshd_available": false,
			"sshd_service_available": false, "sshfs_available": false,
			"fusermount_available": false, "config_path": "",
			"client_config_path": "", "sshd_settings": []any{}, "sshfs_mounts": []any{},
			"mode": "demo read-only",
			"note": "Demo mode; target SSH settings and mounts are not read.",
		})
		return
	}
	config := ""
	if regularFile(sshdConfigPath) {
		config = sshdConfigPath
	}
	clientConfig := ""
	if regularFile(sshConfigPath) {
		clientConfig = sshConfigPath
	}
	settings := []map[string]string{}
	visible := map[string]bool{
		"PORT": true, "LISTENADDRESS": true, "PERMITROOTLOGIN": true,
		"PASSWORDAUTHENTICATION": true, "PUBKEYAUTHENTICATION": true,
		"KBDINTERACTIVEAUTHENTICATION": true, "CHALLENGERESPONSEAUTHENTICATION": true,
		"AUTHORIZEDKEYSFILE": true, "PROTOCOL": true, "SUBSYSTEM": true,
	}
	if config != "" {
		if data, err := os.ReadFile(config); err == nil {
			for _, line := range strings.Split(string(data), "\n") {
				text := strings.TrimSpace(strings.SplitN(line, "#", 2)[0])
				parts := strings.Fields(text)
				if len(parts) > 1 && visible[strings.ToUpper(parts[0])] {
					settings = append(settings, map[string]string{
						"name": parts[0], "value": strings.Join(parts[1:], " "),
					})
				}
			}
		} else {
			settings = []map[string]string{}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"demo":                   false,
		"ssh_available":          commandLookup("ssh") != "",
		"sshd_available":         regularExecutable(sshdBinaryPath),
		"sshd_service_available": regularFile(sshdServicePath),
		"sshfs_available":        regularExecutable(sshfsBinary),
		"fusermount_available":   regularExecutable(fusermountBinary),
		"config_path":            config,
		"client_config_path":     clientConfig,
		"sshd_settings":          settings,
		"sshfs_mounts":           readSSHFSmounts(),
		"mode":                   "target discovery and controls",
		"note":                   "SSHD edits are backed up and checked by target sshd -t before saving. Restart sshd separately from Applications and Services. SSHFS uses /ffp/etc/ssh/ssh_config, a selected private key if supplied, and non-interactive authentication; passphrase prompts are unsupported. Custom mount options are passed as separate validated argv values; mountpoints must be empty directories below /ffp/home.",
	})
}

func (a *App) handleSSHValidate(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	if _, ok := readReqJSON(w, r, 4096); !ok {
		return
	}
	path, err := a.secureLogicalPath(sshdConfigPath, false)
	if err != nil {
		a.audit(r, "sshd_validate", sshdConfigPath, "invalid")
		writeError(w, http.StatusUnprocessableEntity,
			"Target sshd -t rejected the current configuration: "+truncateChars(err.Error(), 1200))
		return
	}
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > 1<<20 {
		writeError(w, http.StatusBadRequest, "SSHD configuration is missing or larger than 1 MiB")
		return
	}
	content, err := readFileLimited(path, (1<<20)+1)
	if err != nil {
		a.audit(r, "sshd_validate", sshdConfigPath, "invalid")
		writeError(w, http.StatusUnprocessableEntity,
			"Target sshd -t rejected the current configuration: "+truncateChars(err.Error(), 1200))
		return
	}
	if !regularExecutable(sshdBinaryPath) {
		writeError(w, http.StatusServiceUnavailable, "Target sshd validator is unavailable")
		return
	}
	if err := validateSSHDcandidate(path, content); err != nil {
		a.audit(r, "sshd_validate", sshdConfigPath, "invalid")
		writeError(w, http.StatusUnprocessableEntity,
			"Target sshd -t rejected the current configuration: "+truncateChars(err.Error(), 1200))
		return
	}
	a.audit(r, "sshd_validate", sshdConfigPath, "ok")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "valid": true,
		"message": "Target sshd -t accepted the current configuration.",
	})
}

func (a *App) handleCronGet(w http.ResponseWriter, r *http.Request) {
	if a.cfg.DemoMode {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false, "entries": 0, "managed": 0,
			"note": "Demo only; crond and persistence are unverified.",
		})
		return
	}
	crontab := commandLookup("crontab")
	if crontab == "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false, "entries": 0, "managed": 0,
			"note": "crontab was not found.",
		})
		return
	}
	count := 0
	note := "Read-only count only; arbitrary cron editing is disabled."
	output, err := runFixed([]string{crontab, "-l"}, 5*time.Second)
	if err != nil {
		note = "crontab -l failed or no crontab exists; contents are not exposed."
	} else {
		for _, line := range strings.Split(output, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
				count++
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"available": true, "entries": count, "managed": 0, "note": note,
	})
}

// handleCronPost preserves the Python contract: cron changes are a 501,
// after the demo-mode 423 check in dispatch order.
func (a *App) handleCronPost(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	writeError(w, http.StatusNotImplemented,
		"Cron changes are disabled until target behavior and safe persistence are verified.")
}

func (a *App) handlePower(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readReqJSON(w, r, 4096)
	if !ok {
		return
	}
	action, _, _ := reqStringField(req, "action")
	var binary, phrase string
	switch action {
	case "restart":
		binary, phrase = rebootBinary, "REBOOT NSA320"
	case "shutdown":
		binary, phrase = poweroffBinary, "SHUTDOWN NSA320"
	default:
		writeError(w, http.StatusBadRequest, "Allowed power actions are restart and shutdown")
		return
	}
	if !confirmEquals(req, phrase) {
		writeError(w, http.StatusBadRequest, "Exact NAS power confirmation required")
		return
	}
	if !regularExecutable(binary) {
		writeError(w, http.StatusServiceUnavailable,
			"Expected fixed system power command is unavailable; nothing was run")
		return
	}
	_, err := a.jobs.start("power "+action, func() (string, error) {
		time.Sleep(powerDelay)
		return runFixed([]string{binary}, 15*time.Second)
	})
	if err != nil {
		writeError(w, http.StatusConflict, "another administrative job is running")
		return
	}
	a.audit(r, "power_"+action, "NSA320", "scheduled")
	writeJSON(w, http.StatusAccepted, map[string]string{
		"ok": "true", "message": "The fixed power command will run in 2 seconds.",
	})
}
