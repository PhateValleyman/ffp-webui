package webui

// System routes. The area implementation extends this registrar with
// services/manage, env/login/profiles, users, SSH validate, SSHFS and tweaks.
func (a *App) systemRoutes() []route {
	return []route{
		{Method: "GET", Path: "/api/system", Handler: a.handleSystem},
		{Method: "GET", Path: "/api/services", Handler: a.handleServices},
		{Method: "POST", Path: "/api/services/action", Handler: a.handleServiceAction},
		{Method: "GET", Path: "/api/env", Handler: a.handleEnvGet},
		{Method: "POST", Path: "/api/env", Handler: a.handleEnvPost},
		{Method: "GET", Path: "/api/ssh", Handler: a.handleSSHGet},
		{Method: "GET", Path: "/api/cron", Handler: a.handleCronGet},
		{Method: "POST", Path: "/api/cron", Handler: a.handleCronPost},
		{Method: "POST", Path: "/api/power", Handler: a.handlePower},
	}
}
