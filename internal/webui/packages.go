package webui

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Fixed package paths and binaries; variables so tests can substitute
// fixtures and fake commands. Production values match the Python constants.
var (
	slackerCacheDir  = "/ffp/funpkg/cache"
	slackerSitesFile = "/ffp/etc/funpkg/sites"
)

var (
	funpkgCommand  = commandPath
	slackerCommand = commandPath
	rsyncCommand   = commandPath
)

var shaPattern = regexp.MustCompile(`^[A-Fa-f0-9]{64}$`)
var md5Pattern = regexp.MustCompile(`^[a-fA-F0-9]{32}$`)
var siteNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

type PackageArchive struct {
	Name   string `json:"name"`
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	Source string `json:"source"`
}

func isPackageName(name string) bool {
	lower := strings.ToLower(name)
	return allowedName(name) && (strings.HasSuffix(lower, ".txz") || strings.HasSuffix(lower, ".tgz"))
}

// packagesInventory mirrors Python Backend.packages().
func (a *App) packagesInventory() map[string]any {
	installed := []string{}
	funpkg := funpkgCommand("funpkg")
	inventoryError := ""
	if funpkg == "" {
		inventoryError = "funpkg is unavailable"
	} else {
		out, err := runFixed([]string{funpkg, "-q", "."}, 20*time.Second)
		if err != nil {
			inventoryError = "funpkg -q . failed: " + truncateChars(err.Error(), 300)
		} else {
			for _, line := range strings.Split(out, "\n") {
				if trimmed := strings.TrimSpace(line); trimmed != "" {
					installed = append(installed, trimmed)
				}
			}
		}
	}
	archives := []PackageArchive{}
	roots := append([]string{}, a.cfg.PackageRoots...)
	roots = append(roots, a.statePath("packages"))
	for _, root := range roots {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			name := entry.Name()
			lower := strings.ToLower(name)
			if !allowedName(name) || !(strings.HasSuffix(lower, ".txz") || strings.HasSuffix(lower, ".tgz")) {
				continue
			}
			archivePath := filepath.Join(root, name)
			fi, err := os.Lstat(archivePath)
			if err != nil || !fi.Mode().IsRegular() || fi.Size() > a.cfg.MaxPackageBytes {
				continue
			}
			digest, err := fileSHA(archivePath)
			if err != nil {
				continue
			}
			source := "NAS package store"
			if strings.HasPrefix(archivePath, a.statePath("packages")+string(os.PathSeparator)) {
				source = "staging WebUI"
			}
			archives = append(archives, PackageArchive{
				Name: name, Path: archivePath, Size: fi.Size(), SHA256: digest, Source: source,
			})
		}
	}
	sort.SliceStable(archives, func(i, j int) bool {
		return strings.ToLower(archives[i].Name) < strings.ToLower(archives[j].Name)
	})
	manager := funpkg
	if manager == "" {
		manager = "unavailable"
	}
	status := "ok"
	if inventoryError != "" {
		status = "error"
	}
	return map[string]any{
		"manager": manager, "inventory_source": "funpkg -q .",
		"inventory_status": status, "inventory_error": inventoryError,
		"installed": installed, "archives": archives,
		"note": "A matching SHA-256 confirms file equality only, not package trust or device compatibility.",
	}
}

// handlePackagesGet mirrors the /api/packages dispatch incl. demo shape.
func (a *App) handlePackagesGet(w http.ResponseWriter, r *http.Request) {
	if a.cfg.DemoMode {
		writeJSON(w, http.StatusOK, map[string]any{
			"manager": "funpkg (unverified)", "inventory_source": "unverified",
			"inventory_status": "demo", "inventory_error": "",
			"installed": []string{}, "archives": []PackageArchive{},
			"note": "Demo profile only; target packages are not read.",
		})
		return
	}
	writeJSON(w, http.StatusOK, a.packagesInventory())
}

// packagePath mirrors Python Backend.package_path().
func (a *App) packagePath(raw string) (string, error) {
	if raw == "" || !filepath.IsAbs(raw) {
		return "", fmt.Errorf("absolute package path required")
	}
	clean := filepath.Clean(raw)
	roots := append([]string{}, a.cfg.PackageRoots...)
	roots = append(roots, a.statePath("packages"))
	for _, root := range roots {
		root = filepath.Clean(root)
		if clean != root && !strings.HasPrefix(clean, root+string(os.PathSeparator)) {
			continue
		}
		lower := strings.ToLower(clean)
		if !strings.HasSuffix(lower, ".txz") && !strings.HasSuffix(lower, ".tgz") {
			break
		}
		fi, err := os.Lstat(clean)
		if err != nil {
			return "", err
		}
		if !fi.Mode().IsRegular() || fi.Size() <= 0 || fi.Size() > a.cfg.MaxPackageBytes {
			return "", fmt.Errorf("invalid package file")
		}
		real := evalSymlinksOrSelf(clean)
		rootReal := evalSymlinksOrSelf(root)
		if real != rootReal && !strings.HasPrefix(real, strings.TrimSuffix(rootReal, "/")+"/") {
			return "", fmt.Errorf("package outside configured root")
		}
		return real, nil
	}
	return "", fmt.Errorf("package path outside configured roots")
}

// handlePackageUpload mirrors Python package_upload(): octet-stream body,
// exactly one name query value, staged without overwriting.
func (a *App) handlePackageUpload(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	params, ok := exactQuery(r, "name")
	if !ok {
		writeError(w, http.StatusBadRequest, "Upload requires exactly one name query value")
		return
	}
	name := safeFilename(params["name"])
	lower := strings.ToLower(name)
	if name == "" || !(strings.HasSuffix(lower, ".txz") || strings.HasSuffix(lower, ".tgz")) {
		writeError(w, http.StatusBadRequest, "Only .txz and .tgz packages are accepted")
		return
	}
	if err := os.MkdirAll(a.statePath("packages"), 0700); err != nil {
		writeError(w, http.StatusBadGateway, "Package upload failed")
		return
	}
	dest := a.statePath("packages", name)
	size, err := a.streamUpload(r, dest, a.cfg.MaxPackageBytes)
	if err != nil {
		switch {
		case errors.Is(err, errTooLarge):
			writeError(w, http.StatusRequestEntityTooLarge, "upload exceeds configured size limit")
		case errors.Is(err, fs.ErrExist):
			writeError(w, http.StatusConflict, "Package already exists in staging")
		case isUploadValidationError(err):
			writeError(w, http.StatusBadRequest, err.Error())
		default:
			writeError(w, http.StatusBadGateway, "Package upload failed")
		}
		return
	}
	digest, err := fileSHA(dest)
	if err != nil {
		writeError(w, http.StatusBadGateway, "Package upload failed")
		return
	}
	a.audit(r, "package_upload", name, "staged")
	writeJSON(w, http.StatusCreated, PackageArchive{
		Name: name, Path: dest, Size: size, SHA256: digest, Source: "staging WebUI",
	})
}

// publicIP mirrors Python public_ip() (ipaddress private/reserved ranges
// plus the explicitly denied IPv4 networks).
func publicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		for _, network := range []string{
			"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8",
			"169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24",
			"192.88.99.0/24", "192.168.0.0/16", "198.18.0.0/15",
			"198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
			"255.255.255.255/32",
		} {
			_, cidr, _ := net.ParseCIDR(network)
			if cidr.Contains(v4) {
				return false
			}
		}
		return true
	}
	for _, network := range []string{
		"::/128", "::1/128", "::ffff:0:0/96", "64:ff9b:1::/48", "100::/64",
		"2001::/23", "2001:db8::/32", "2002::/16", "fc00::/7", "fe80::/10",
		"ff00::/8",
	} {
		_, cidr, _ := net.ParseCIDR(network)
		if cidr.Contains(ip) {
			return false
		}
	}
	return true
}

// resolvePublic mirrors Python resolve_public().
func resolvePublic(host string) ([]string, error) {
	ips, err := net.LookupIP(host)
	if err != nil {
		return nil, fmt.Errorf("host could not be resolved")
	}
	addresses := []string{}
	seen := map[string]bool{}
	for _, ip := range ips {
		if !publicIP(ip) {
			return nil, fmt.Errorf("private or reserved network destinations are forbidden")
		}
		address := ip.String()
		if !seen[address] {
			seen[address] = true
			addresses = append(addresses, address)
		}
	}
	if len(addresses) == 0 {
		return nil, fmt.Errorf("host has no public address")
	}
	return addresses, nil
}

// handlePackageFetch mirrors Python package_fetch(): direct HTTPS only,
// DNS resolved once and pinned, TLS hostname verification retained, no
// redirects, SHA-256 must match the independently supplied value.
func (a *App) handlePackageFetch(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readReqJSON(w, r, 8192)
	if !ok {
		return
	}
	raw := reqString(req, "url", "")
	expected, expectedOK := strField(req, "sha256")
	if !expectedOK || !shaPattern.MatchString(expected) {
		writeError(w, http.StatusBadRequest, "Provide an independently obtained 64-character SHA-256")
		return
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		u.Fragment != "" || (u.Port() != "" && u.Port() != "443") {
		writeError(w, http.StatusBadRequest, "Use a direct HTTPS URL without credentials, fragments, or nonstandard ports")
		return
	}
	name := safeFilename(path.Base(u.EscapedPath()))
	lower := strings.ToLower(name)
	if name == "" || !(strings.HasSuffix(lower, ".txz") || strings.HasSuffix(lower, ".tgz")) {
		writeError(w, http.StatusBadRequest, "URL path must end with .txz or .tgz")
		return
	}
	addresses, err := resolvePublic(u.Hostname())
	if err != nil {
		a.audit(r, "package_download", name, "failed")
		writeError(w, http.StatusBadGateway, "HTTPS package fetch failed safely")
		return
	}
	if err := os.MkdirAll(a.statePath("packages"), 0700); err != nil {
		a.audit(r, "package_download", name, "failed")
		writeError(w, http.StatusBadGateway, "HTTPS package fetch failed safely")
		return
	}
	dest := a.statePath("packages", name)
	if _, err := os.Lstat(dest); err == nil {
		writeError(w, http.StatusConflict, "Package already exists in staging")
		return
	}
	var lastErr error
	downloaded := false
	for _, address := range addresses {
		lastErr = a.downloadPinned(u, address, dest)
		if lastErr == nil {
			downloaded = true
			break
		}
		if errors.Is(lastErr, fs.ErrExist) {
			writeError(w, http.StatusConflict, "Package already exists in staging")
			return
		}
		_ = os.Remove(dest)
	}
	if !downloaded {
		a.audit(r, "package_download", name, "failed")
		writeError(w, http.StatusBadGateway, "HTTPS package fetch failed safely")
		return
	}
	actual, err := fileSHA(dest)
	if err != nil {
		_ = os.Remove(dest)
		a.audit(r, "package_download", name, "failed")
		writeError(w, http.StatusBadGateway, "HTTPS package fetch failed safely")
		return
	}
	if !strings.EqualFold(actual, expected) {
		_ = os.Remove(dest)
		writeError(w, http.StatusUnprocessableEntity, "SHA-256 mismatch; downloaded file was removed")
		return
	}
	fi, _ := os.Stat(dest)
	var size int64
	if fi != nil {
		size = fi.Size()
	}
	a.audit(r, "package_download", name, "verified")
	writeJSON(w, http.StatusCreated, PackageArchive{
		Name: name, Path: dest, Size: size, SHA256: actual, Source: "HTTPS staging",
	})
}

// downloadPinned fetches u from one vetted IP without redirects. The TLS
// server name still comes from the URL host, so certificate verification
// is against the hostname, not the pinned address.
func (a *App) downloadPinned(u *url.URL, address, dest string) error {
	dialer := &net.Dialer{Timeout: 15 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, net.JoinHostPort(address, "443"))
		},
		ResponseHeaderTimeout: 15 * time.Second,
	}
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequest(http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "FFP-WebUI-package-fetch/0.1")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("download failed; redirects are not followed")
	}
	if resp.ContentLength > a.cfg.MaxPackageBytes {
		return fmt.Errorf("package exceeds size limit")
	}
	return copyLimitedFile(dest, resp.Body, a.cfg.MaxPackageBytes, 0600)
}

// packageInventoryNames mirrors Python package_inventory_names().
func packageInventoryNames() (string, []string, error) {
	funpkg := funpkgCommand("funpkg")
	if funpkg == "" {
		return "", nil, fmt.Errorf("funpkg is unavailable")
	}
	out, err := runFixed([]string{funpkg, "-q", "."}, 20*time.Second)
	if err != nil {
		return "", nil, err
	}
	names := []string{}
	for _, line := range strings.Split(out, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			names = append(names, trimmed)
		}
	}
	return funpkg, names, nil
}

type catalogRow struct {
	Status    string `json:"status"`
	Name      string `json:"name"`
	Installed string `json:"installed"`
	Available string `json:"available"`
	Location  string `json:"location"`
}

// packageCatalogRows mirrors Python package_catalog_rows().
func packageCatalogRows() ([]catalogRow, error) {
	slacker := slackerCommand("slacker")
	if slacker == "" {
		return nil, fmt.Errorf("slacker is unavailable; repository catalog cannot be queried")
	}
	report, err := runCaptureLimited([]string{slacker, "-a", "-F", "-c"}, 60*time.Second, 4*1024*1024, false)
	if err != nil {
		return nil, err
	}
	rows := []catalogRow{}
	seen := map[string]bool{}
	for _, line := range strings.Split(string(report), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		// Python splits into at most five fields; location keeps the rest.
		location := strings.Join(fields[4:], " ")
		status, name, installed, available := fields[0], fields[1], fields[2], fields[3]
		if status != "I" && status != "i" && status != "u" {
			continue
		}
		if !allowedName(name) || !allowedName(available) || location == "" {
			continue
		}
		key := name + "\x00" + available + "\x00" + location
		if seen[key] {
			continue
		}
		seen[key] = true
		rows = append(rows, catalogRow{
			Status: status, Name: name, Installed: installed,
			Available: available, Location: location,
		})
		if len(rows) >= 20000 {
			return nil, fmt.Errorf("slacker catalog exceeds 20000 entries")
		}
	}
	removed, err := runCaptureLimited([]string{slacker, "-r", "-F", "-c"}, 60*time.Second, 2*1024*1024, false)
	if err == nil {
		for _, line := range strings.Split(string(removed), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 5 || fields[0] != "o" {
				continue
			}
			name, installed := fields[1], fields[2]
			if !allowedName(name) || !allowedName(installed) {
				continue
			}
			key := name + "\x00" + installed + "\x00"
			if !seen[key] {
				seen[key] = true
				rows = append(rows, catalogRow{
					Status: "o", Name: name, Installed: installed,
					Available: "", Location: "",
				})
			}
		}
	}
	return rows, nil
}

// handlePackageCatalog mirrors Python package_catalog().
func (a *App) handlePackageCatalog(w http.ResponseWriter, r *http.Request) {
	if a.cfg.DemoMode {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false, "rows": []catalogRow{},
			"note": "Demo režim nečte repozitáře ani katalog balíčků.",
		})
		return
	}
	rows, err := packageCatalogRows()
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false, "rows": []catalogRow{},
			"note": "Katalog není dostupný: " + truncateChars(err.Error(), 400),
		})
		return
	}
	updated := ""
	if fi, err := os.Stat(filepath.Join(slackerCacheDir, "available")); err == nil {
		updated = pythonTimestamp(fi.ModTime())
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"available": true, "rows": rows, "updated": updated,
		"note": "Stavy pocházejí ze slacker reportu. FFP 0.7 nemá automatické řešení závislostí ani podepsané indexy.",
	})
}

// handlePackageCatalogUpdate mirrors Python package_catalog_update().
// requireLive is applied by the route wrapper, like the Python dispatch.
func (a *App) handlePackageCatalogUpdate(w http.ResponseWriter, r *http.Request) {
	req, ok := readReqJSON(w, r, 4096)
	if !ok {
		return
	}
	if reqString(req, "confirm", "") != "UPDATE FFP PACKAGE LISTS" {
		writeError(w, http.StatusBadRequest, "Exact package-index update confirmation required")
		return
	}
	slacker := slackerCommand("slacker")
	if slacker == "" {
		writeError(w, http.StatusServiceUnavailable, "slacker was not found")
		return
	}
	job, err := a.jobs.start("slacker -U (update package lists)", func() (string, error) {
		return runFixed([]string{slacker, "-U"}, 600*time.Second)
	})
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	a.audit(r, "package_catalog_update", "/ffp/funpkg/cache/available", "started")
	writeJSON(w, http.StatusAccepted, job)
}

// packageSiteRoots mirrors Python package_site_roots().
func packageSiteRoots() (map[string]string, error) {
	data, err := os.ReadFile(slackerSitesFile)
	if err != nil {
		return nil, err
	}
	roots := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		stripped := strings.TrimSpace(line)
		if stripped == "" || strings.HasPrefix(stripped, "#") {
			continue
		}
		fields := strings.Fields(stripped)
		if len(fields) < 2 || !siteNamePattern.MatchString(fields[0]) {
			continue
		}
		roots[fields[0]] = fields[1]
	}
	return roots, nil
}

// packageCatalogItem mirrors Python package_catalog_item().
func packageCatalogItem(location string) (site, relative, rootURL, basename string, err error) {
	site, relative, found := strings.Cut(location, ":")
	if !found {
		return "", "", "", "", fmt.Errorf("Invalid slacker repository location")
	}
	if !siteNamePattern.MatchString(site) {
		return "", "", "", "", fmt.Errorf("Invalid slacker repository name")
	}
	relative = strings.TrimLeft(relative, "/")
	for strings.HasPrefix(relative, "./") {
		relative = relative[2:]
	}
	clean := path.Clean(relative)
	if clean == "" || clean == "." || strings.HasPrefix(clean, "../") ||
		strings.HasPrefix(clean, "/") || strings.Contains(clean, "\\") {
		return "", "", "", "", fmt.Errorf("Invalid package path from the repository index")
	}
	parts := strings.Split(clean, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", "", "", "", fmt.Errorf("Unsafe package path from the repository index")
		}
	}
	basename = parts[len(parts)-1]
	lower := strings.ToLower(basename)
	if !allowedName(basename) || !(strings.HasSuffix(lower, ".txz") || strings.HasSuffix(lower, ".tgz")) {
		return "", "", "", "", fmt.Errorf("Repository index does not name a supported FFP archive")
	}
	roots, err := packageSiteRoots()
	if err != nil {
		return "", "", "", "", err
	}
	rootURL, ok := roots[site]
	if !ok {
		return "", "", "", "", fmt.Errorf("Repository is no longer present in /ffp/etc/funpkg/sites")
	}
	return site, clean, rootURL, basename, nil
}

// packageCatalogChecksum mirrors Python package_catalog_checksum(): the
// MD5 entry from the cached repository CHECKSUMS.md5 is part of the
// slacker index contract, exactly like the Python backend uses it.
func packageCatalogChecksum(site, relative string) (string, error) {
	checksumPath := filepath.Join(slackerCacheDir, site, "CHECKSUMS.md5")
	fi, err := os.Lstat(checksumPath)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0 || fi.Size() > 64*1024*1024 {
		return "", fmt.Errorf("Cached repository CHECKSUMS.md5 is missing or invalid; refresh package lists first")
	}
	data, err := os.ReadFile(checksumPath)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) != 2 || !md5Pattern.MatchString(fields[0]) {
			continue
		}
		filename := strings.TrimSpace(strings.TrimLeft(fields[1], "*"))
		for strings.HasPrefix(filename, "./") {
			filename = filename[2:]
		}
		if path.Clean(filename) == relative {
			return strings.ToLower(fields[0]), nil
		}
	}
	return "", fmt.Errorf("Package has no matching MD5 entry in the cached repository index")
}

func md5File(filePath string) (string, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := md5.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// downloadCatalogPackage mirrors Python download_catalog_package().
func (a *App) downloadCatalogPackage(row catalogRow) (string, error) {
	site, relative, rootURL, _, err := packageCatalogItem(row.Location)
	if err != nil {
		return "", err
	}
	expected, err := packageCatalogChecksum(site, relative)
	if err != nil {
		return "", err
	}
	cacheRoot := evalSymlinksOrSelf(slackerCacheDir)
	cachePath := filepath.Join(append([]string{slackerCacheDir, site}, strings.Split(relative, "/")...)...)
	if fi, err := os.Lstat(cachePath); err == nil {
		if fi.Mode().IsRegular() && fi.Mode()&os.ModeSymlink == 0 {
			if digest, err := md5File(cachePath); err == nil && digest == expected {
				return cachePath, nil
			}
		}
	}
	cacheParent := filepath.Dir(cachePath)
	current := slackerCacheDir
	components := append([]string{site}, strings.Split(relative, "/")[:len(strings.Split(relative, "/"))-1]...)
	for _, component := range components {
		current = filepath.Join(current, component)
		if fi, err := os.Lstat(current); err == nil {
			if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("Slacker cache contains an unsafe non-directory component")
			}
		} else if err := os.Mkdir(current, 0700); err != nil {
			return "", err
		}
	}
	realParent := evalSymlinksOrSelf(cacheParent)
	if realParent != cacheRoot && !strings.HasPrefix(realParent, strings.TrimSuffix(cacheRoot, "/")+"/") {
		return "", fmt.Errorf("Slacker cache path escaped its root")
	}
	temp := cachePath + ".webui-" + randomID() + randomID()
	scheme := ""
	if parsed, err := url.Parse(rootURL); err == nil {
		scheme = strings.ToLower(parsed.Scheme)
	}
	sourceURL := strings.TrimSuffix(rootURL, "/") + "/" + relative
	downloadErr := func() error {
		switch {
		case scheme == "http" || scheme == "https" || scheme == "ftp":
			client := &http.Client{
				Timeout: 45 * time.Second,
				CheckRedirect: func(req *http.Request, via []*http.Request) error {
					return http.ErrUseLastResponse
				},
			}
			req, err := http.NewRequest(http.MethodGet, sourceURL, nil)
			if err != nil {
				return err
			}
			req.Header.Set("User-Agent", "FFP-WebUI/"+WebUIVersion)
			resp, err := client.Do(req)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				return fmt.Errorf("download failed; redirects are not followed")
			}
			if resp.ContentLength > a.cfg.MaxPackageBytes {
				return fmt.Errorf("Package archive exceeds configured limit")
			}
			return copyLimitedFile(temp, resp.Body, a.cfg.MaxPackageBytes, 0600)
		case scheme == "rsync":
			rsync := rsyncCommand("rsync")
			if rsync == "" {
				return fmt.Errorf("The configured rsync repository requires an rsync client that is not installed")
			}
			if _, err := runFixed([]string{rsync, "-q", "--", sourceURL, temp}, 600*time.Second); err != nil {
				return err
			}
			fi, err := os.Stat(temp)
			if err != nil {
				return err
			}
			if fi.Size() > a.cfg.MaxPackageBytes {
				return fmt.Errorf("Package archive exceeds configured limit")
			}
			return nil
		case scheme == "" && strings.HasPrefix(rootURL, "/"):
			source := filepath.Join(append([]string{rootURL}, strings.Split(relative, "/")...)...)
			rootReal := evalSymlinksOrSelf(rootURL)
			sourceReal := evalSymlinksOrSelf(source)
			if sourceReal != rootReal && !strings.HasPrefix(sourceReal, strings.TrimSuffix(rootReal, "/")+"/") {
				return fmt.Errorf("Local repository package path escaped its root")
			}
			fi, err := os.Lstat(source)
			if err != nil || !fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("Local repository archive is not a regular file")
			}
			return copyExclusive(source, temp, a.cfg.MaxPackageBytes)
		case scheme == "srsync":
			return fmt.Errorf("The configured srsync repository scheme is not implemented by the archived slacker downloader; WebUI will not guess a replacement protocol")
		default:
			label := scheme
			if label == "" {
				label = "local path"
			}
			return fmt.Errorf("Unsupported configured repository protocol: " + label)
		}
	}()
	if downloadErr != nil {
		_ = os.Remove(temp)
		return "", downloadErr
	}
	digest, err := md5File(temp)
	if err != nil || digest != expected {
		_ = os.Remove(temp)
		if err != nil {
			return "", err
		}
		return "", fmt.Errorf("Downloaded package MD5 does not match repository CHECKSUMS.md5")
	}
	if err := os.Rename(temp, cachePath); err != nil {
		_ = os.Remove(temp)
		return "", err
	}
	return cachePath, nil
}

// handlePackageCatalogAction mirrors Python package_catalog_action().
// requireLive is applied by the route wrapper, like the Python dispatch.
func (a *App) handlePackageCatalogAction(w http.ResponseWriter, r *http.Request) {
	req, ok := readReqJSON(w, r, 8192)
	if !ok {
		return
	}
	action := reqString(req, "action", "")
	name, nameOK := strField(req, "name")
	if action != "install" && action != "upgrade" && action != "reinstall" && action != "remove" {
		writeError(w, http.StatusBadRequest, "Allowed catalog actions: install, upgrade, reinstall, remove")
		return
	}
	if !nameOK || !allowedName(name) || strings.Contains(name, "/") {
		writeError(w, http.StatusBadRequest, "Invalid catalog package name")
		return
	}
	rows, err := packageCatalogRows()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "Cannot validate the current package catalog: "+truncateChars(err.Error(), 300))
		return
	}
	available := reqString(req, "available", "")
	location := reqString(req, "location", "")
	var row *catalogRow
	for i := range rows {
		if rows[i].Name == name && rows[i].Available == available && rows[i].Location == location {
			row = &rows[i]
			break
		}
	}
	var operate func() (string, error)
	if action == "remove" {
		installed := reqString(req, "installed", "")
		row = nil
		for i := range rows {
			if rows[i].Name == name && rows[i].Installed == installed &&
				(rows[i].Status == "I" || rows[i].Status == "u" || rows[i].Status == "o") {
				row = &rows[i]
				break
			}
		}
		if row == nil {
			writeError(w, http.StatusNotFound, "Installed package is no longer present in the slacker report")
			return
		}
		if reqString(req, "confirm", "") != "REMOVE "+row.Installed {
			writeError(w, http.StatusBadRequest, "Exact installed package removal confirmation required")
			return
		}
		funpkg := funpkgCommand("funpkg")
		if funpkg == "" {
			writeError(w, http.StatusServiceUnavailable, "funpkg was not found")
			return
		}
		argv := []string{funpkg, "-r", row.Installed}
		operate = func() (string, error) {
			return runFixed(argv, a.operationTimeout())
		}
	} else {
		if row == nil {
			writeError(w, http.StatusNotFound, "The selected package/version is no longer in the current repository catalog")
			return
		}
		allowedStatus := map[string][]string{
			"install": {"i"}, "upgrade": {"u"}, "reinstall": {"I", "u"},
		}[action]
		statusOK := false
		for _, status := range allowedStatus {
			if row.Status == status {
				statusOK = true
			}
		}
		if !statusOK {
			writeError(w, http.StatusConflict, "The package status changed; refresh the catalog before acting")
			return
		}
		if reqString(req, "confirm", "") != strings.ToUpper(action)+" "+name+" "+row.Available {
			writeError(w, http.StatusBadRequest, "Exact package/version confirmation required")
			return
		}
		funpkg := funpkgCommand("funpkg")
		if funpkg == "" {
			writeError(w, http.StatusServiceUnavailable, "funpkg was not found")
			return
		}
		selected := *row
		flag := map[string]string{"install": "-i", "reinstall": "-I", "upgrade": "-u"}[action]
		operate = func() (string, error) {
			archive, err := a.downloadCatalogPackage(selected)
			if err != nil {
				return "", err
			}
			return runFixed([]string{funpkg, flag, archive}, a.operationTimeout())
		}
	}
	job, err := a.jobs.start("slacker catalog "+action+" "+name, operate)
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	a.audit(r, "package_catalog_"+action, name, "started")
	writeJSON(w, http.StatusAccepted, job)
}

// handlePackageDetail mirrors Python package_detail().
func (a *App) handlePackageDetail(w http.ResponseWriter, r *http.Request) {
	if a.cfg.DemoMode {
		writeError(w, http.StatusLocked, "Package details are unavailable in demo mode")
		return
	}
	name := queryOne(r, "name", "")
	if !allowedName(name) || strings.Contains(name, "/") || name == "." || name == ".." {
		writeError(w, http.StatusBadRequest, "Invalid installed package name")
		return
	}
	_, names, err := packageInventoryNames()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "Could not read installed package details: "+truncateChars(err.Error(), 400))
		return
	}
	found := false
	for _, installed := range names {
		if installed == name {
			found = true
		}
	}
	if !found {
		writeError(w, http.StatusNotFound, "Package is not in the current funpkg -q . inventory")
		return
	}
	manifest := filepath.Join(packageDBDir, name)
	rootFi, err := os.Lstat(packageDBDir)
	if err != nil {
		if os.IsNotExist(err) {
			writeJSON(w, http.StatusOK, map[string]any{
				"name": name, "available": false, "file_count": 0, "files": []string{},
				"note": "Installed package database manifest /ffp/var/packages/<package> was not found.",
			})
			return
		}
		writeError(w, http.StatusServiceUnavailable, "Could not read installed package details: "+truncateChars(err.Error(), 400))
		return
	}
	if !rootFi.IsDir() || rootFi.Mode()&os.ModeSymlink != 0 {
		writeJSON(w, http.StatusOK, map[string]any{
			"name": name, "available": false, "file_count": 0, "files": []string{},
			"note": "The installed FFP package database directory is not a regular directory.",
		})
		return
	}
	if filepath.Dir(evalSymlinksOrSelf(manifest)) != evalSymlinksOrSelf(packageDBDir) {
		writeError(w, http.StatusBadRequest, "Package manifest path escaped the installed package database")
		return
	}
	f, err := os.Open(manifest)
	if err != nil {
		if os.IsNotExist(err) {
			writeJSON(w, http.StatusOK, map[string]any{
				"name": name, "available": false, "file_count": 0, "files": []string{},
				"note": "Installed package database manifest /ffp/var/packages/<package> was not found.",
			})
			return
		}
		writeError(w, http.StatusServiceUnavailable, "Could not read installed package details: "+truncateChars(err.Error(), 400))
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > 8*1024*1024 {
		writeError(w, http.StatusRequestEntityTooLarge, "Package manifest is not a bounded regular file")
		return
	}
	// A symlinked manifest must not be followed (Python uses O_NOFOLLOW).
	if lfi, err := os.Lstat(manifest); err != nil || lfi.Mode()&os.ModeSymlink != 0 {
		// Python opens with O_NOFOLLOW; a symlink fails the open (503).
		writeError(w, http.StatusServiceUnavailable, "Could not read installed package details: package manifest is a symlink")
		return
	}
	data, err := io.ReadAll(io.LimitReader(f, 8*1024*1024+1))
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "Could not read installed package details: "+truncateChars(err.Error(), 400))
		return
	}
	files := []string{}
	for _, line := range strings.Split(string(data), "\n") {
		item := strings.TrimRight(line, "\r")
		if item == "" || len(item) > 4096 || hasControlChar(item) {
			continue
		}
		files = append(files, item)
		if len(files) >= 50000 {
			writeError(w, http.StatusRequestEntityTooLarge, "Package manifest exceeds 50000 entries")
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name": name, "available": true, "source": manifest,
		"file_count": len(files), "files": files,
		"note": "Paths are read from the installed FFP package database; dependency metadata is not provided.",
	})
}

func hasControlChar(s string) bool {
	for _, ch := range s {
		if ch < 32 {
			return true
		}
	}
	return false
}

// handlePackageUninstall mirrors Python package_uninstall().
// requireLive is applied by the route wrapper, like the Python dispatch.
func (a *App) handlePackageUninstall(w http.ResponseWriter, r *http.Request) {
	req, ok := readReqJSON(w, r, 8192)
	if !ok {
		return
	}
	name, nameOK := strField(req, "name")
	if !nameOK || !allowedName(name) || strings.Contains(name, "/") || name == "." || name == ".." {
		writeError(w, http.StatusBadRequest, "Invalid installed package name")
		return
	}
	if reqString(req, "confirm", "") != "REMOVE "+name {
		writeError(w, http.StatusBadRequest, "Exact installed package removal confirmation required")
		return
	}
	funpkg, installed, err := packageInventoryNames()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "Could not verify the installed package list: "+truncateChars(err.Error(), 300))
		return
	}
	found := false
	for _, item := range installed {
		if item == name {
			found = true
		}
	}
	if !found {
		writeError(w, http.StatusNotFound, "Package is not in the current funpkg -q . inventory")
		return
	}
	job, err := a.jobs.start("funpkg -r "+name, func() (string, error) {
		return runFixed([]string{funpkg, "-r", name}, a.operationTimeout())
	})
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	a.audit(r, "package_uninstall", name, "started")
	writeJSON(w, http.StatusAccepted, job)
}

// handlePackageAction mirrors Python package_action().
func (a *App) handlePackageAction(w http.ResponseWriter, r *http.Request) {
	if !a.requireLive(w) {
		return
	}
	req, ok := readReqJSON(w, r, 8192)
	if !ok {
		return
	}
	action := reqString(req, "action", "")
	raw := reqString(req, "path", "")
	expected, expectedOK := strField(req, "sha256")
	archivePath, err := a.packagePath(raw)
	if err != nil {
		writeError(w, http.StatusBadRequest, "Package is outside configured package roots")
		return
	}
	if !expectedOK || !shaPattern.MatchString(expected) {
		writeError(w, http.StatusBadRequest, "Provide a SHA-256 checksum")
		return
	}
	actual, err := fileSHA(archivePath)
	if err != nil {
		writeError(w, http.StatusBadRequest, "Package is outside configured package roots")
		return
	}
	if !strings.EqualFold(actual, expected) {
		writeError(w, http.StatusUnprocessableEntity, "SHA-256 mismatch; funpkg was not run")
		return
	}
	if reqString(req, "confirm", "") != strings.ToUpper(action)+" "+filepath.Base(archivePath) {
		writeError(w, http.StatusBadRequest, "Exact action and archive confirmation required")
		return
	}
	if action == "backup" {
		targetDir := a.statePath("backups", "packages")
		if err := os.MkdirAll(targetDir, 0700); err != nil {
			writeError(w, http.StatusBadGateway, "Package backup failed")
			return
		}
		name := "package-" + time.Now().UTC().Format("20060102T150405Z") + "-" +
			randomID()[:16] + "-" + filepath.Base(archivePath)
		dest := filepath.Join(targetDir, name)
		if err := copyExclusive(archivePath, dest, a.cfg.MaxPackageBytes); err != nil {
			writeError(w, http.StatusBadGateway, "Package backup failed")
			return
		}
		a.audit(r, "package_backup", filepath.Base(archivePath), "ok")
		writeJSON(w, http.StatusOK, map[string]any{"backup": dest, "sha256": actual})
		return
	}
	// Target funpkg help confirms: -i install, -I reinstall, -u upgrade, -r remove.
	flags := map[string]string{"install": "-i", "reinstall": "-I", "upgrade": "-u", "remove": "-r"}
	flag, allowed := flags[action]
	if !allowed {
		writeError(w, http.StatusBadRequest, "Allowed actions: install, reinstall, remove, backup")
		return
	}
	funpkg := funpkgCommand("funpkg")
	if funpkg == "" {
		writeError(w, http.StatusServiceUnavailable, "funpkg was not found")
		return
	}
	job, err := a.jobs.start("funpkg "+flag+" "+filepath.Base(archivePath), func() (string, error) {
		return runFixed([]string{funpkg, flag, archivePath}, a.operationTimeout())
	})
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	a.audit(r, "package_"+action, filepath.Base(archivePath), "started")
	writeJSON(w, http.StatusAccepted, job)
}

func fileSHA(filePath string) (string, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
