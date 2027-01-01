package webui

// Package routes. The area implementation extends this registrar with
// catalog/detail/uninstall and the Zypkg routes.
func (a *App) packageRoutes() []route {
	return []route{
		{Method: "GET", Path: "/api/packages", Handler: a.handlePackagesGet},
		{Method: "POST", Path: "/api/packages/upload", Handler: a.handlePackageUpload},
		{Method: "POST", Path: "/api/packages/fetch", Handler: a.handlePackageFetch},
		{Method: "POST", Path: "/api/packages/action", Handler: a.handlePackageAction},
		{Method: "GET", Path: "/api/jobs/", Handler: a.handleJobGet},
	}
}
