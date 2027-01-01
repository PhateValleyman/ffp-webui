package webui

// Package, catalog, Zypkg and job routes, mirroring the Python dispatch
// table. Catalog update/action, uninstall and Zypkg mutations get the
// demo-mode lock in dispatch (requireLiveHandler); package upload/fetch/
// action apply it inside the handler, like Python.
func (a *App) packageRoutes() []route {
	return []route{
		{Method: "GET", Path: "/api/packages", Handler: a.handlePackagesGet},
		{Method: "GET", Path: "/api/packages/catalog", Handler: a.handlePackageCatalog},
		{Method: "POST", Path: "/api/packages/catalog/update", Handler: a.requireLiveHandler(a.handlePackageCatalogUpdate)},
		{Method: "POST", Path: "/api/packages/catalog/action", Handler: a.requireLiveHandler(a.handlePackageCatalogAction)},
		{Method: "GET", Path: "/api/packages/detail", Handler: a.handlePackageDetail},
		{Method: "POST", Path: "/api/packages/uninstall", Handler: a.requireLiveHandler(a.handlePackageUninstall)},
		{Method: "POST", Path: "/api/packages/upload", Handler: a.handlePackageUpload},
		{Method: "POST", Path: "/api/packages/fetch", Handler: a.handlePackageFetch},
		{Method: "POST", Path: "/api/packages/action", Handler: a.handlePackageAction},
		{Method: "GET", Path: "/api/zypkg", Handler: a.handleZypkgQuery},
		{Method: "POST", Path: "/api/zypkg/action", Handler: a.requireLiveHandler(a.handleZypkgAction)},
		{Method: "POST", Path: "/api/zypkg/update-list", Handler: a.requireLiveHandler(a.handleZypkgUpdateList)},
		{Method: "GET", Path: "/api/jobs/", Handler: a.handleJobGet},
	}
}
