package webui

// System routes: system, services, environment, users, SSH/SSHFS, tweaks,
// cron and power. Demo-mode 423 placement mirrors the Python dispatch:
// handlers whose Python counterpart checks require_live first do the same.
func (a *App) systemRoutes() []route {
	return []route{
		{Method: "GET", Path: "/api/system", Handler: a.handleSystem},
		{Method: "GET", Path: "/api/services", Handler: a.handleServices},
		{Method: "POST", Path: "/api/services/action", Handler: a.handleServiceAction},
		{Method: "POST", Path: "/api/services/manage", Handler: a.handleServiceManage},
		{Method: "GET", Path: "/api/env", Handler: a.handleEnvGet},
		{Method: "GET", Path: "/api/env/login", Handler: a.handleEnvLoginGet},
		{Method: "GET", Path: "/api/env/profiles", Handler: a.handleEnvProfiles},
		{Method: "POST", Path: "/api/env", Handler: a.handleEnvPost},
		{Method: "GET", Path: "/api/ssh", Handler: a.handleSSHGet},
		{Method: "POST", Path: "/api/ssh/validate", Handler: a.handleSSHValidate},
		{Method: "GET", Path: "/api/sshfs/files", Handler: a.handleSSHFSfiles},
		{Method: "POST", Path: "/api/sshfs/mount", Handler: a.handleSSHFSmount},
		{Method: "POST", Path: "/api/sshfs/unmount", Handler: a.handleSSHFSunmount},
		{Method: "GET", Path: "/api/users", Handler: a.handleUsersGet},
		{Method: "POST", Path: "/api/users/add", Handler: a.handleUserAdd},
		{Method: "POST", Path: "/api/users/edit", Handler: a.handleUserEdit},
		{Method: "POST", Path: "/api/users/delete", Handler: a.handleUserDelete},
		{Method: "POST", Path: "/api/users/password", Handler: a.handleUserPassword},
		{Method: "POST", Path: "/api/users/action", Handler: a.handleUserAction},
		{Method: "POST", Path: "/api/users/env", Handler: a.handleUsersEnv},
		{Method: "GET", Path: "/api/cron", Handler: a.handleCronGet},
		{Method: "POST", Path: "/api/cron", Handler: a.handleCronPost},
		{Method: "GET", Path: "/api/tweaks", Handler: a.handleTweaksGet},
		{Method: "GET", Path: "/api/tweaks/cron", Handler: a.handleTweaksCronGet},
		{Method: "POST", Path: "/api/tweaks/cron", Handler: a.handleTweaksCronPost},
		{Method: "POST", Path: "/api/power", Handler: a.handlePower},
	}
}
