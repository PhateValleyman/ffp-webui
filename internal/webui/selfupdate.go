package webui

// GitHub self-update, mirroring ffp_webui_update.py: check the fixed public
// release endpoint over pinned HTTPS (resolved addresses must be public,
// TLS server name stays the hostname), stage the exactly-named installer
// only when its size and the GitHub-provided SHA-256 digest match, and
// never install automatically. Installation is a separate, explicitly
// confirmed handler action (selfupdate_routes.go).

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	selfUpdateOwner       = "PhateValleyman"
	selfUpdateRepository  = "ffp-webui"
	selfUpdateAPIHost     = "api.github.com"
	selfUpdateAPIURL      = "https://api.github.com/repos/PhateValleyman/ffp-webui/releases/latest"
	selfUpdateMaxJSON     = 262144
	selfUpdateAutoSeconds = 24 * 60 * 60
)

var (
	selfUpdateVersionPattern = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	selfUpdateDigestPattern  = regexp.MustCompile(`^sha256:([A-Fa-f0-9]{64})$`)
	selfUpdateAssetPattern   = regexp.MustCompile(`^ffp-webui-[0-9]+\.[0-9]+\.[0-9]+-python3\.13-static-UNVERIFIED\.txz$`)
	selfUpdatePartialPattern = regexp.MustCompile(`^ffp-webui-[0-9]+\.[0-9]+\.[0-9]+-python3\.13-static-UNVERIFIED\.txz\.part-[a-f0-9]{32}$`)
	selfUpdateSHA256Pattern  = regexp.MustCompile(`^[a-f0-9]{64}$`)
	selfUpdateDownloadHosts  = map[string]bool{
		"github.com": true, "release-assets.githubusercontent.com": true,
	}
)

// Injectable seams for tests. Production code leaves the overrides nil and
// uses the pinned-HTTPS opener; tests must never contact real GitHub.
var (
	// selfUpdateAutoCheckEnabled gates the startup/24h automatic check in
	// live mode. Tests creating live apps disable it (or inject a fetcher).
	selfUpdateAutoCheckEnabled = true
	// selfUpdateFetcherOverride replaces the release-metadata fetch.
	selfUpdateFetcherOverride func() (map[string]any, error)
	// selfUpdateDownloaderOverride replaces verified staging.
	selfUpdateDownloaderOverride func(asset map[string]any, destination string, maxBytes int64) (string, error)
	// selfUpdateOpenerOverride replaces the pinned HTTPS opener.
	selfUpdateOpenerOverride func(rawURL string, allowedHosts map[string]bool, headers map[string]string, timeout time.Duration) (*http.Response, error)
	// selfUpdateResolver resolves GitHub hostnames; tests inject fixtures.
	selfUpdateResolver = func(host string) ([]net.IP, error) {
		addrs, err := net.DefaultResolver.LookupIPAddr(context.Background(), host)
		if err != nil {
			return nil, err
		}
		ips := make([]net.IP, 0, len(addrs))
		for _, addr := range addrs {
			ips = append(ips, addr.IP)
		}
		return ips, nil
	}
)

func selfUpdateTrunc(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// selfUpdatePublicIP mirrors _public_ip(): no private, loopback, link-local,
// multicast, reserved or unspecified addresses, plus the special IPv4 ranges
// Python lists explicitly.
func selfUpdatePublicIP(ip net.IP) bool {
	if ip == nil || ip.IsUnspecified() || ip.IsLoopback() || ip.IsMulticast() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		for _, cidr := range []string{
			"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", // private
			"100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24",
			"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24",
			"240.0.0.0/4", // reserved, incl. broadcast
		} {
			_, network, err := net.ParseCIDR(cidr)
			if err == nil && network.Contains(v4) {
				return false
			}
		}
		return true
	}
	// IPv6 unique-local fc00::/7 is private; Go's IsPrivate covers it.
	return !ip.IsPrivate()
}

func selfUpdateResolvePublic(host string) ([]net.IP, error) {
	ips, err := selfUpdateResolver(host)
	if err != nil {
		return nil, fmt.Errorf("GitHub host could not be resolved")
	}
	addresses := []net.IP{}
	seen := map[string]bool{}
	for _, ip := range ips {
		if ip == nil {
			return nil, fmt.Errorf("GitHub host resolved to an invalid address")
		}
		if !selfUpdatePublicIP(ip) {
			return nil, fmt.Errorf("GitHub host resolved to a non-public address")
		}
		if key := ip.String(); !seen[key] {
			seen[key] = true
			addresses = append(addresses, ip)
		}
	}
	if len(addresses) == 0 {
		return nil, fmt.Errorf("GitHub host has no public address")
	}
	return addresses, nil
}

func selfUpdateValidatedURL(raw string, allowedHosts map[string]bool) (*url.URL, error) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" ||
		parsed.User != nil || parsed.Fragment != "" ||
		(parsed.Port() != "" && parsed.Port() != "443") ||
		!allowedHosts[strings.ToLower(parsed.Hostname())] {
		return nil, fmt.Errorf("GitHub returned a URL outside the allowed HTTPS hosts")
	}
	return parsed, nil
}

// selfUpdateIdleReader resets the connection read deadline before every
// read, matching Python's per-recv socket timeout instead of a total
// transfer deadline (a 256 MiB package on a slow link must not be cut off).
type selfUpdateIdleReader struct {
	body    io.ReadCloser
	conn    net.Conn
	timeout time.Duration
}

func (r *selfUpdateIdleReader) Read(p []byte) (int, error) {
	if r.conn != nil {
		_ = r.conn.SetReadDeadline(time.Now().Add(r.timeout))
	}
	return r.body.Read(p)
}

func (r *selfUpdateIdleReader) Close() error { return r.body.Close() }

// selfUpdateOpenResponse mirrors _open_response(): validate the URL, resolve
// the host, require every address to be public, then dial a pinned address
// while keeping TLS verification against the hostname.
func selfUpdateOpenResponse(rawURL string, allowedHosts map[string]bool, headers map[string]string, timeout time.Duration) (*http.Response, error) {
	if selfUpdateOpenerOverride != nil {
		return selfUpdateOpenerOverride(rawURL, allowedHosts, headers, timeout)
	}
	parsed, err := selfUpdateValidatedURL(rawURL, allowedHosts)
	if err != nil {
		return nil, err
	}
	host := strings.ToLower(parsed.Hostname())
	addresses, err := selfUpdateResolvePublic(host)
	if err != nil {
		return nil, err
	}
	var lastError error
	for _, address := range addresses {
		var conn net.Conn
		transport := &http.Transport{
			DisableKeepAlives:     true,
			ResponseHeaderTimeout: timeout,
			TLSHandshakeTimeout:   timeout,
			DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				dialer := &net.Dialer{Timeout: timeout}
				rawConn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(address.String(), "443"))
				if err != nil {
					return nil, err
				}
				tlsConn := tls.Client(rawConn, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})
				if err := tlsConn.HandshakeContext(ctx); err != nil {
					_ = rawConn.Close()
					return nil, err
				}
				conn = tlsConn
				return tlsConn, nil
			},
		}
		client := &http.Client{
			Transport: transport,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		req, err := http.NewRequest(http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, fmt.Errorf("GitHub returned an invalid HTTPS URL")
		}
		for key, value := range headers {
			if strings.EqualFold(key, "Connection") {
				req.Close = true
				continue
			}
			req.Header.Set(key, value)
		}
		resp, err := client.Do(req)
		if err != nil {
			lastError = err
			continue
		}
		resp.Body = &selfUpdateIdleReader{body: resp.Body, conn: conn, timeout: timeout}
		return resp, nil
	}
	if lastError == nil {
		lastError = fmt.Errorf("no public address")
	}
	return nil, fmt.Errorf("GitHub HTTPS request failed: %s", selfUpdateTrunc(lastError.Error(), 180))
}

// selfUpdateReadJSONAPI mirrors _read_json_api().
func selfUpdateReadJSONAPI() (map[string]any, error) {
	if selfUpdateFetcherOverride != nil {
		return selfUpdateFetcherOverride()
	}
	resp, err := selfUpdateOpenResponse(selfUpdateAPIURL,
		map[string]bool{selfUpdateAPIHost: true},
		map[string]string{
			// Python sends 'FFP-WebUI/' + __name__ of the update module.
			"User-Agent":           "FFP-WebUI/ffp_webui_update",
			"Accept":               "application/vnd.github+json",
			"X-GitHub-Api-Version": "2022-11-28",
			"Connection":           "close",
		}, 12*time.Second)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusForbidden {
			return nil, fmt.Errorf("GitHub API is rate-limited or unavailable")
		}
		return nil, fmt.Errorf("GitHub release API returned HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > selfUpdateMaxJSON {
		return nil, fmt.Errorf("GitHub release metadata is too large or invalid")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, selfUpdateMaxJSON+1))
	if err != nil {
		return nil, err
	}
	if len(data) > selfUpdateMaxJSON {
		return nil, fmt.Errorf("GitHub release metadata is too large")
	}
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.UseNumber()
	var document map[string]any
	if err := dec.Decode(&document); err != nil || document == nil {
		if err != nil {
			return nil, fmt.Errorf("GitHub release metadata is not valid JSON")
		}
		return nil, fmt.Errorf("GitHub release metadata has an invalid shape")
	}
	return document, nil
}

func selfUpdateVersionTuple(value any) ([3]int64, error) {
	text, _ := value.(string)
	match := selfUpdateVersionPattern.FindStringSubmatch(text)
	if match == nil {
		return [3]int64{}, fmt.Errorf("Release tag is not a stable vMAJOR.MINOR.PATCH version")
	}
	var tuple [3]int64
	for i := 0; i < 3; i++ {
		tuple[i], _ = strconv.ParseInt(match[i+1], 10, 64)
	}
	return tuple, nil
}

// parseSelfUpdateRelease mirrors parse_release(): only a published stable
// release with exactly one expected installer asset, a GitHub SHA-256
// digest, an in-limit size and the exact expected URLs is accepted.
func parseSelfUpdateRelease(document map[string]any, currentVersion string, maxPackageBytes int64) (map[string]any, error) {
	if document == nil || document["draft"] != false || document["prerelease"] != false {
		return nil, fmt.Errorf("Only published stable GitHub releases are supported")
	}
	tag, _ := document["tag_name"].(string)
	remoteVersion, err := selfUpdateVersionTuple(tag)
	if err != nil {
		return nil, err
	}
	current, err := selfUpdateVersionTuple("v" + currentVersion)
	if err != nil {
		return nil, err
	}
	filename := "ffp-webui-" + tag[1:] + "-python3.13-static-UNVERIFIED.txz"
	assets, ok := document["assets"].([]any)
	if !ok {
		return nil, fmt.Errorf("GitHub release assets are missing")
	}
	var matches []map[string]any
	for _, rawAsset := range assets {
		if asset, ok := rawAsset.(map[string]any); ok && asset["name"] == filename {
			matches = append(matches, asset)
		}
	}
	if len(matches) != 1 {
		return nil, fmt.Errorf("Release does not contain exactly one expected FFP installer")
	}
	asset := matches[0]
	if asset["state"] != "uploaded" {
		return nil, fmt.Errorf("GitHub installer asset is not fully uploaded")
	}
	digestText, _ := asset["digest"].(string)
	digestMatch := selfUpdateDigestPattern.FindStringSubmatch(digestText)
	if digestMatch == nil {
		return nil, fmt.Errorf("GitHub does not provide a SHA-256 digest for this installer")
	}
	sizeNumber, ok := asset["size"].(json.Number)
	if !ok {
		return nil, fmt.Errorf("GitHub installer size is invalid or exceeds the configured limit")
	}
	size, err := sizeNumber.Int64()
	if err != nil || size <= 0 || size > maxPackageBytes {
		return nil, fmt.Errorf("GitHub installer size is invalid or exceeds the configured limit")
	}
	expectedAssetURL := "https://github.com/" + selfUpdateOwner + "/" + selfUpdateRepository +
		"/releases/download/" + tag + "/" + filename
	if asset["browser_download_url"] != expectedAssetURL {
		return nil, fmt.Errorf("GitHub installer URL does not match the expected release asset")
	}
	expectedReleaseURL := "https://github.com/" + selfUpdateOwner + "/" + selfUpdateRepository +
		"/releases/tag/" + tag
	if document["html_url"] != expectedReleaseURL {
		return nil, fmt.Errorf("GitHub release URL does not match the expected repository")
	}
	publishedAt, ok := document["published_at"].(string)
	if !ok || publishedAt == "" {
		return nil, fmt.Errorf("GitHub release is not published")
	}
	notes, _ := document["body"].(string)
	notes = selfUpdateTrunc(notes, 4000)
	newer := false
	for i := 0; i < 3; i++ {
		if remoteVersion[i] != current[i] {
			newer = remoteVersion[i] > current[i]
			break
		}
	}
	return map[string]any{
		"version":      tag[1:],
		"tag":          tag,
		"newer":        newer,
		"release_url":  expectedReleaseURL,
		"asset_name":   filename,
		"asset_url":    expectedAssetURL,
		"sha256":       strings.ToLower(digestMatch[1]),
		"size":         size,
		"published_at": publishedAt,
		"notes":        notes,
	}, nil
}

func selfUpdateSHA256File(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hasher := sha256.New()
	if _, err := io.Copy(hasher, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func selfUpdateRemoveStalePartials(packagesDir string) {
	entries, err := os.ReadDir(packagesDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !selfUpdatePartialPattern.MatchString(entry.Name()) {
			continue
		}
		path := filepath.Join(packagesDir, entry.Name())
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
			_ = os.Remove(path)
		}
	}
}

// selfUpdateDownloadVerified mirrors _download_verified(): stage into a
// private .part file, follow at most five redirects inside the allowed
// download hosts, and publish by rename only when size and the GitHub
// digest match. An existing staged file is reused only on exact digest
// match and is never overwritten.
func selfUpdateDownloadVerified(asset map[string]any, destination string, maxPackageBytes int64) (string, error) {
	if selfUpdateDownloaderOverride != nil {
		return selfUpdateDownloaderOverride(asset, destination, maxPackageBytes)
	}
	dir := filepath.Dir(destination)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return "", err
	}
	expectedDigest, _ := asset["sha256"].(string)
	if info, err := os.Lstat(destination); err == nil {
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("Existing update staging path is not a regular file")
		}
		if info.Size() > maxPackageBytes {
			return "", fmt.Errorf("Existing staged update exceeds the configured size limit")
		}
		digest, err := selfUpdateSHA256File(destination)
		if err != nil {
			return "", err
		}
		if digest != expectedDigest {
			return "", fmt.Errorf("A different package with this release name already exists in staging")
		}
		return destination, nil
	}
	tempPath := destination + ".part-" + rcloneRandomHex(16)
	file, err := os.OpenFile(tempPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	cleanup := func(err error) (string, error) {
		_ = file.Close()
		_ = os.Remove(tempPath)
		return "", err
	}
	hasher := sha256.New()
	var total int64
	downloadURL, _ := asset["asset_url"].(string)
	downloaded := false
	for redirectCount := 0; redirectCount < 6 && !downloaded; redirectCount++ {
		resp, err := selfUpdateOpenResponse(downloadURL, selfUpdateDownloadHosts,
			map[string]string{
				"User-Agent": "FFP-WebUI-release-updater/1",
				"Accept":     "application/octet-stream",
				"Connection": "close",
			}, 20*time.Second)
		if err != nil {
			return cleanup(err)
		}
		func() {
			defer resp.Body.Close()
			switch {
			case resp.StatusCode == 301 || resp.StatusCode == 302 || resp.StatusCode == 303 ||
				resp.StatusCode == 307 || resp.StatusCode == 308:
				location := resp.Header.Get("Location")
				if location == "" || redirectCount >= 5 {
					err = fmt.Errorf("GitHub asset redirect is missing or excessive")
					return
				}
				base, parseErr := url.Parse(downloadURL)
				if parseErr != nil {
					err = fmt.Errorf("GitHub returned an invalid HTTPS URL")
					return
				}
				next, parseErr := base.Parse(location)
				if parseErr != nil {
					err = fmt.Errorf("GitHub returned an invalid HTTPS URL")
					return
				}
				if _, validateErr := selfUpdateValidatedURL(next.String(), selfUpdateDownloadHosts); validateErr != nil {
					err = validateErr
					return
				}
				downloadURL = next.String()
			case resp.StatusCode != http.StatusOK:
				err = fmt.Errorf("GitHub installer download returned HTTP %d", resp.StatusCode)
			default:
				if resp.ContentLength > maxPackageBytes {
					err = fmt.Errorf("GitHub installer exceeds the configured size limit")
					return
				}
				buffer := make([]byte, 65536)
				for {
					var n int
					n, err = resp.Body.Read(buffer)
					if n > 0 {
						total += int64(n)
						if total > maxPackageBytes {
							err = fmt.Errorf("GitHub installer exceeds the configured size limit")
							return
						}
						hasher.Write(buffer[:n])
						if _, writeErr := file.Write(buffer[:n]); writeErr != nil {
							err = writeErr
							return
						}
					}
					if err == io.EOF {
						err = nil
						break
					}
					if err != nil {
						return
					}
				}
				if err = file.Sync(); err != nil {
					return
				}
				downloaded = true
			}
		}()
		if err != nil {
			return cleanup(err)
		}
	}
	if !downloaded {
		return cleanup(fmt.Errorf("GitHub installer redirect limit exceeded"))
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(tempPath)
		return "", err
	}
	expectedSize, _ := asset["size"].(int64)
	if total != expectedSize || hex.EncodeToString(hasher.Sum(nil)) != expectedDigest {
		_ = os.Remove(tempPath)
		return "", fmt.Errorf("GitHub installer size or SHA-256 digest does not match release metadata")
	}
	if err := os.Chmod(tempPath, 0600); err != nil {
		_ = os.Remove(tempPath)
		return "", err
	}
	if _, err := os.Lstat(destination); err == nil {
		_ = os.Remove(tempPath)
		return "", fmt.Errorf("Update package appeared in staging during download")
	}
	if err := os.Rename(tempPath, destination); err != nil {
		_ = os.Remove(tempPath)
		return "", err
	}
	return destination, nil
}

// selfUpdater mirrors GitHubSelfUpdater: automatic check at startup and
// every interval (24h) in live mode, staging verified releases only.
// It never installs; installation needs the explicit confirmed handler.
type selfUpdater struct {
	currentVersion  string
	packagesDir     string
	maxPackageBytes int64
	interval        time.Duration

	// Injectable seams captured at construction so tests can substitute
	// them before the automatic check starts.
	fetch    func() (map[string]any, error)
	download func(asset map[string]any, destination string, maxBytes int64) (string, error)

	stateMu sync.Mutex
	state   map[string]any
	checkMu sync.Mutex
	stop    chan struct{}
	started bool
}

func newSelfUpdater(currentVersion, stateRoot string, maxPackageBytes int64, intervalSeconds int) *selfUpdater {
	if intervalSeconds < 3600 {
		intervalSeconds = 3600
	}
	updater := &selfUpdater{
		currentVersion:  currentVersion,
		packagesDir:     filepath.Join(stateRoot, "packages"),
		maxPackageBytes: maxPackageBytes,
		interval:        time.Duration(intervalSeconds) * time.Second,
		fetch:           selfUpdateReadJSONAPI,
		download:        selfUpdateDownloadVerified,
		stop:            make(chan struct{}),
	}
	selfUpdateRemoveStalePartials(updater.packagesDir)
	updater.state = map[string]any{
		"current_version": currentVersion,
		"state":           "waiting",
		"automatic_check": true,
		"interval_hours":  intervalSeconds / 3600,
		"latest_version":  "",
		"release_url":     "",
		"asset_name":      "",
		"staged_path":     "",
		"sha256":          "",
		"last_checked_at": "",
		"error":           "",
		"notes":           "",
	}
	return updater
}

func (a *App) selfUpdater() *selfUpdater {
	return a.getState("selfupdate", func() any {
		return newSelfUpdater(WebUIVersion, a.cfg.StateDir, a.cfg.MaxPackageBytes, selfUpdateAutoSeconds)
	}).(*selfUpdater)
}

func (u *selfUpdater) status() map[string]any {
	u.stateMu.Lock()
	defer u.stateMu.Unlock()
	out := make(map[string]any, len(u.state))
	for key, value := range u.state {
		out[key] = value
	}
	return out
}

// verifiedInstallTarget mirrors verified_install_target(): the staged file
// must still be the exact regular file in staging with the recorded digest.
func (u *selfUpdater) verifiedInstallTarget() (map[string]string, error) {
	snapshot := u.status()
	if snapshot["state"] != "available" {
		return nil, fmt.Errorf("No verified GitHub update is available")
	}
	assetName, _ := snapshot["asset_name"].(string)
	if !selfUpdateAssetPattern.MatchString(assetName) {
		return nil, fmt.Errorf("Verified GitHub asset name is invalid")
	}
	stagedPath, _ := snapshot["staged_path"].(string)
	expectedPath := filepath.Join(u.packagesDir, assetName)
	absStaged, err := filepath.Abs(stagedPath)
	if err != nil {
		return nil, fmt.Errorf("Verified GitHub asset is outside its staging path")
	}
	absExpected, err := filepath.Abs(expectedPath)
	if err != nil || absStaged != absExpected {
		return nil, fmt.Errorf("Verified GitHub asset is outside its staging path")
	}
	expectedDigest, _ := snapshot["sha256"].(string)
	if !selfUpdateSHA256Pattern.MatchString(expectedDigest) {
		return nil, fmt.Errorf("Verified GitHub asset digest is unavailable")
	}
	info, err := os.Lstat(expectedPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > u.maxPackageBytes {
		return nil, fmt.Errorf("Verified GitHub asset is no longer a regular staged package")
	}
	digest, err := selfUpdateSHA256File(expectedPath)
	if err != nil || digest != expectedDigest {
		return nil, fmt.Errorf("Verified GitHub asset digest changed after staging")
	}
	return map[string]string{
		"asset_name": assetName, "path": expectedPath, "sha256": expectedDigest,
	}, nil
}

// checkNow mirrors check_now(): a concurrent check returns current status;
// failures keep the previous release fields and record the error.
func (u *selfUpdater) checkNow() map[string]any {
	if !u.checkMu.TryLock() {
		return u.status()
	}
	u.stateMu.Lock()
	u.state["state"] = "checking"
	u.state["error"] = ""
	u.stateMu.Unlock()

	var result map[string]any
	document, err := u.fetch()
	var record map[string]any
	if err == nil {
		record, err = parseSelfUpdateRelease(document, u.currentVersion, u.maxPackageBytes)
	}
	if err == nil {
		staged := ""
		state := "current"
		if record["newer"] == true {
			staged, err = u.download(record,
				filepath.Join(u.packagesDir, record["asset_name"].(string)), u.maxPackageBytes)
			state = "available"
		}
		if err == nil {
			assetName, digest := "", ""
			if staged != "" {
				assetName = record["asset_name"].(string)
				digest = record["sha256"].(string)
			}
			result = map[string]any{
				"current_version": u.currentVersion,
				"state":           state,
				"automatic_check": true,
				"interval_hours":  int(u.interval / time.Hour),
				"latest_version":  record["version"],
				"release_url":     record["release_url"],
				"asset_name":      assetName,
				"staged_path":     staged,
				"sha256":          digest,
				"last_checked_at": time.Now().UTC().Format("2006-01-02T15:04:05.999999Z"),
				"error":           "",
				"notes":           record["notes"],
			}
		}
	}
	if err != nil {
		result = u.status()
		result["state"] = "error"
		result["last_checked_at"] = time.Now().UTC().Format("2006-01-02T15:04:05.999999Z")
		result["error"] = selfUpdateTrunc(err.Error(), 300)
	}
	u.checkMu.Unlock()
	u.stateMu.Lock()
	u.state = result
	u.stateMu.Unlock()
	return u.status()
}

// start launches the automatic check loop (immediate check, then every
// interval). It only ever stages verified packages, never installs.
func (u *selfUpdater) start() {
	u.stateMu.Lock()
	if u.started {
		u.stateMu.Unlock()
		return
	}
	u.started = true
	u.stateMu.Unlock()
	go func() {
		for {
			u.checkNow()
			select {
			case <-u.stop:
				return
			case <-time.After(u.interval):
			}
		}
	}()
}

func (u *selfUpdater) close() {
	u.stateMu.Lock()
	defer u.stateMu.Unlock()
	select {
	case <-u.stop:
	default:
		close(u.stop)
	}
}
