package webui

// File manager routes, mirroring the Python dispatch table. Demo-mode
// locking lives inside the handlers exactly where Python applies it
// (require_live in the POST handlers, specific 423 messages in the
// archive/preview/download handlers).
func (a *App) fileRoutes() []route {
	return []route{
		{Method: "GET", Path: "/api/files", Handler: a.handleFilesList},
		{Method: "GET", Path: "/api/files/read", Handler: a.handleFileRead},
		{Method: "GET", Path: "/api/files/download", Handler: a.handleFileDownload},
		{Method: "GET", Path: "/api/files/preview", Handler: a.handleFilePreview},
		{Method: "HEAD", Path: "/api/files/preview", Handler: a.handleFilePreview},
		{Method: "GET", Path: "/api/files/archive", Handler: a.handleFileArchive},
		{Method: "HEAD", Path: "/api/files/archive", Handler: a.handleFileArchive},
		{Method: "POST", Path: "/api/files/archive-selection", Handler: a.handleFileArchiveSelection},
		{Method: "POST", Path: "/api/files/save", Handler: a.handleFileSave},
		{Method: "POST", Path: "/api/files/upload", Handler: a.handleFileUpload},
		{Method: "POST", Path: "/api/files/archive-upload", Handler: a.handleFileArchiveUpload},
		{Method: "POST", Path: "/api/files/create", Handler: a.handleFileCreate},
		{Method: "POST", Path: "/api/files/rename", Handler: a.handleFileRename},
		{Method: "POST", Path: "/api/files/chmod", Handler: a.handleFileChmod},
		{Method: "POST", Path: "/api/files/run", Handler: a.handleFileRun},
		{Method: "POST", Path: "/api/files/delete", Handler: a.handleFileDelete},
	}
}
