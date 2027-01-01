package webui

// File manager routes. The area implementation extends this registrar
// with the remaining archive/preview/create/rename/chmod/run routes.
func (a *App) fileRoutes() []route {
	return []route{
		{Method: "GET", Path: "/api/files", Handler: a.handleFilesList},
		{Method: "GET", Path: "/api/files/download", Handler: a.handleFileDownload},
		{Method: "GET", Path: "/api/files/read", Handler: a.handleFileRead},
		{Method: "POST", Path: "/api/files/save", Handler: a.handleFileSave},
		{Method: "POST", Path: "/api/files/upload", Handler: a.handleFileUpload},
		{Method: "POST", Path: "/api/files/delete", Handler: a.handleFileDelete},
	}
}
