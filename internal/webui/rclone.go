package webui

// Rclone Remote Control bridge, mirroring ffp_webui_rclone.py.
// The bridge owns a private `rclone rcd` process bound to loopback only
// (--rc-no-auth is safe there because nothing else can reach the port and
// the WebUI never proxies raw RC calls). Only the narrow operations below
// are exposed to handlers; raw config/get output never reaches the browser
// because it can contain OAuth tokens and passwords.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

var (
	rcloneRemotePattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	rcloneOptionPattern  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)
	rcloneMethodPattern  = regexp.MustCompile(`^[a-z][a-z0-9/]+$`)
	rcloneSessionPattern = regexp.MustCompile(`^[a-f0-9]{32}$`)
	rcloneJobPattern     = regexp.MustCompile(`^[a-fA-F0-9]{24}$`)
)

// rcloneCommandLookup finds the rclone binary; tests replace it.
var rcloneCommandLookup = commandPath

// Error kinds mirroring the Python ValueError/RuntimeError split, which the
// handlers map to different HTTP statuses.
type rcloneValueError struct{ msg string }

func (e *rcloneValueError) Error() string { return e.msg }

type rcloneRuntimeError struct{ msg string }

func (e *rcloneRuntimeError) Error() string { return e.msg }

func rcloneValueErr(format string, args ...any) error {
	return &rcloneValueError{msg: fmt.Sprintf(format, args...)}
}

func rcloneRuntimeErr(format string, args ...any) error {
	return &rcloneRuntimeError{msg: fmt.Sprintf(format, args...)}
}

func rcloneIsValue(err error) bool {
	var target *rcloneValueError
	return errors.As(err, &target)
}

func rcloneIsRuntime(err error) bool {
	var target *rcloneRuntimeError
	return errors.As(err, &target)
}

// rcloneTrunc truncates to n runes like a Python string slice.
func rcloneTrunc(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// rcloneStr mirrors Python str() for JSON-decoded values.
func rcloneStr(v any) string {
	switch value := v.(type) {
	case nil:
		return "None"
	case string:
		return value
	case bool:
		if value {
			return "True"
		}
		return "False"
	case json.Number:
		return value.String()
	default:
		return fmt.Sprintf("%v", value)
	}
}

// rcloneTruthy mirrors Python truthiness for JSON-decoded values.
func rcloneTruthy(v any) bool {
	switch value := v.(type) {
	case nil:
		return false
	case bool:
		return value
	case string:
		return value != ""
	case json.Number:
		f, err := value.Float64()
		return err == nil && f != 0
	case []any:
		return len(value) > 0
	case map[string]any:
		return len(value) > 0
	default:
		return true
	}
}

// rcloneInt mirrors Python int() for JSON numbers and numeric strings.
func rcloneInt(v any) (int64, error) {
	switch value := v.(type) {
	case bool:
		if value {
			return 1, nil
		}
		return 0, nil
	case json.Number:
		if i, err := value.Int64(); err == nil {
			return i, nil
		}
		f, err := value.Float64()
		if err != nil {
			return 0, err
		}
		return int64(f), nil
	case string:
		return strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	default:
		return 0, fmt.Errorf("not an integer")
	}
}

func rcloneISOnow() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.999999Z")
}

func rcloneSafeComponent(value any) bool {
	s, ok := value.(string)
	if !ok || s == "" || s == "." || s == ".." || len([]rune(s)) > 255 {
		return false
	}
	if strings.ContainsAny(s, "/\\") {
		return false
	}
	for _, ch := range s {
		if ch < 32 || ch == 127 {
			return false
		}
	}
	return true
}

// normalizeRcloneRemotePath mirrors normalize_remote_path().
func normalizeRcloneRemotePath(raw any) (string, error) {
	s, ok := raw.(string)
	if !ok || len([]rune(s)) > 4096 || strings.ContainsRune(s, '\x00') || strings.Contains(s, "\\") {
		return "", rcloneValueErr("Invalid remote path")
	}
	value := strings.Trim(s, "/")
	if value == "" {
		return "", nil
	}
	parts := strings.Split(value, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || len([]rune(part)) > 255 {
			return "", rcloneValueErr("Invalid remote path component")
		}
		for _, ch := range part {
			if ch < 32 || ch == 127 {
				return "", rcloneValueErr("Invalid remote path component")
			}
		}
	}
	return strings.Join(parts, "/"), nil
}

type rcloneConfigSession struct {
	id         string
	name       string
	remoteType string
	parameters map[string]string
	state      string
	created    time.Time
	operation  string
}

type rcloneSSHFSmount struct {
	mountpoint string
	manageable bool
}

type rcloneBridge struct {
	app *App

	// Injectable seams for tests; production values come from the vars and
	// defaults in newRcloneBridge.
	lookup       func(string) string
	rcBaseURL    string // when set, no rcd process is spawned (fake RC in tests)
	httpClient   *http.Client
	mountReader  func() []rcloneSSHFSmount
	pollInterval time.Duration
	previewLimit time.Duration

	mu     sync.Mutex // rcd process lifecycle
	proc   *exec.Cmd
	done   chan struct{}
	port   int
	binary string
	closed bool

	configMu       sync.Mutex
	sessionsMu     sync.Mutex
	sessions       map[string]*rcloneConfigSession
	transferActive atomic.Bool

	providerMu        sync.Mutex
	providerCache     []map[string]any
	providerCacheTime time.Time

	jobsMu   sync.Mutex
	jobs     map[string]map[string]any
	jobOrder []string
}

func newRcloneBridge(app *App) *rcloneBridge {
	return &rcloneBridge{
		app:          app,
		lookup:       rcloneCommandLookup,
		httpClient:   &http.Client{},
		mountReader:  readRcloneSSHFSmounts,
		pollInterval: time.Second,
		previewLimit: 90 * time.Second,
		sessions:     map[string]*rcloneConfigSession{},
		jobs:         map[string]map[string]any{},
	}
}

func (a *App) rcloneBridge() *rcloneBridge {
	return a.getState("rclone", func() any { return newRcloneBridge(a) }).(*rcloneBridge)
}

// rcRequest performs one RC call against a known loopback port (or the
// injected base URL). Responses are capped at 8 MiB like the Python bridge.
func (b *rcloneBridge) rcRequest(port int, method string, params map[string]any, timeout time.Duration) (map[string]any, error) {
	if !rcloneMethodPattern.MatchString(method) {
		return nil, rcloneValueErr("Unsupported rclone operation")
	}
	if params == nil {
		params = map[string]any{}
	}
	body, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	base := b.rcBaseURL
	if base == "" {
		base = fmt.Sprintf("http://127.0.0.1:%d", port)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/"+method, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return nil, rcloneRuntimeErr("rclone %s is unavailable: %s", method, rcloneTrunc(err.Error(), 300))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 65536))
		message := fmt.Sprintf("HTTP %d", resp.StatusCode)
		var errorData map[string]any
		if json.Unmarshal(raw, &errorData) == nil {
			if msg, ok := errorData["error"]; ok {
				message = rcloneStr(msg)
			}
		}
		return nil, rcloneRuntimeErr("rclone %s: %s", method, rcloneTrunc(message, 800))
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024+1))
	if err != nil {
		return nil, rcloneRuntimeErr("rclone %s is unavailable: %s", method, rcloneTrunc(err.Error(), 300))
	}
	if len(raw) > 8*1024*1024 {
		return nil, rcloneRuntimeErr("rclone response exceeds the 8 MiB limit")
	}
	if len(raw) == 0 {
		return map[string]any{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var result map[string]any
	if err := dec.Decode(&result); err != nil || result == nil {
		if err != nil {
			return nil, rcloneRuntimeErr("rclone returned an invalid JSON response")
		}
		return nil, rcloneRuntimeErr("rclone returned an invalid response")
	}
	return result, nil
}

func rcloneAllocatePort() (int, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port, nil
}

// terminateLocked stops the current rcd process; b.mu must be held.
func (b *rcloneBridge) terminateLocked(wait time.Duration) {
	proc, done := b.proc, b.done
	b.proc, b.done, b.port = nil, nil, 0
	if proc == nil || proc.Process == nil {
		return
	}
	_ = proc.Process.Signal(syscall.SIGTERM)
	select {
	case <-done:
		return
	case <-time.After(wait):
	}
	_ = proc.Process.Kill()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}
}

func (b *rcloneBridge) ensureServer() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return rcloneRuntimeErr("rclone bridge is shutting down")
	}
	if b.rcBaseURL != "" {
		if b.binary == "" {
			b.binary = b.lookup("rclone")
		}
		return nil
	}
	if b.proc != nil {
		select {
		case <-b.done:
			// Process exited on its own; fall through and start a fresh one.
			b.proc, b.done, b.port = nil, nil, 0
		default:
			if _, err := b.rcRequest(b.port, "core/version", map[string]any{}, 2*time.Second); err == nil {
				return nil
			}
			b.terminateLocked(2 * time.Second)
		}
	}
	binary := b.lookup("rclone")
	if binary == "" {
		return rcloneRuntimeErr("rclone executable was not found in /ffp/bin or system PATH")
	}
	port, err := rcloneAllocatePort()
	if err != nil {
		return rcloneRuntimeErr("Could not start the local rclone RC service: %s", rcloneTrunc(err.Error(), 300))
	}
	argv := []string{"rcd", fmt.Sprintf("--rc-addr=127.0.0.1:%d", port), "--rc-no-auth"}
	cmd := exec.Command(binary, argv...)
	cmd.Env = fixedEnv()
	cmd.Dir = "/"
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		return rcloneRuntimeErr("Could not start the local rclone RC service: %s", rcloneTrunc(err.Error(), 300))
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	b.proc, b.done, b.port, b.binary = cmd, done, port, binary
	var lastError error
	for i := 0; i < 50; i++ {
		select {
		case <-done:
			status := -1
			if cmd.ProcessState != nil {
				status = cmd.ProcessState.ExitCode()
			}
			b.proc, b.done, b.port = nil, nil, 0
			return rcloneRuntimeErr("rclone rcd exited during startup (status %d)", status)
		default:
		}
		if _, err := b.rcRequest(port, "core/version", map[string]any{}, time.Second); err == nil {
			return nil
		} else {
			lastError = err
		}
		time.Sleep(100 * time.Millisecond)
	}
	b.terminateLocked(2 * time.Second)
	return rcloneRuntimeErr("rclone rcd did not become ready: %s", rcloneTrunc(fmt.Sprint(lastError), 300))
}

func (b *rcloneBridge) rcCall(method string, params map[string]any, timeout time.Duration) (map[string]any, error) {
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	if err := b.ensureServer(); err != nil {
		return nil, err
	}
	b.mu.Lock()
	port := b.port
	b.mu.Unlock()
	return b.rcRequest(port, method, params, timeout)
}

// close stops the rcd process. The Go App has no shutdown hook yet, so this
// is currently only exercised by tests; see the parity report.
func (b *rcloneBridge) close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	b.terminateLocked(3 * time.Second)
}

func (b *rcloneBridge) status() map[string]any {
	version, err := b.rcCall("core/version", map[string]any{}, 0)
	if err == nil {
		var remotes []string
		remotes, err = b.remoteNames()
		if err == nil {
			versionText := "unknown"
			if value, present := version["version"]; present {
				versionText = rcloneStr(value)
			}
			return map[string]any{
				"available": true,
				"version":   rcloneTrunc(versionText, 80),
				"remotes":   len(remotes),
				"note":      "RC je dostupné pouze přes loopback.",
			}
		}
	}
	return map[string]any{
		"available": false, "version": "", "remotes": 0,
		"error": rcloneTrunc(err.Error(), 500),
	}
}

func (b *rcloneBridge) remoteNames() ([]string, error) {
	data, err := b.rcCall("config/listremotes", map[string]any{}, 0)
	if err != nil {
		return nil, err
	}
	raw, ok := data["remotes"].([]any)
	if !ok {
		return nil, rcloneRuntimeErr("rclone returned an invalid remote list")
	}
	result := []string{}
	seen := map[string]bool{}
	for _, item := range raw {
		name := strings.TrimRight(rcloneStr(item), ":")
		if rcloneRemotePattern.MatchString(name) && !seen[name] {
			seen[name] = true
			result = append(result, name)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		return strings.ToLower(result[i]) < strings.ToLower(result[j])
	})
	return result, nil
}

// remoteConfig returns the raw RC config for server-side use only. Callers
// must never serialize it to the browser.
func (b *rcloneBridge) remoteConfig(name string) (map[string]any, error) {
	if err := b.validateRemote(name); err != nil {
		return nil, err
	}
	names, err := b.remoteNames()
	if err != nil {
		return nil, err
	}
	found := false
	for _, candidate := range names {
		if candidate == name {
			found = true
			break
		}
	}
	if !found {
		return nil, rcloneValueErr("Configured rclone remote was not found")
	}
	data, err := b.rcCall("config/get", map[string]any{"name": name}, 0)
	if err != nil {
		return nil, err
	}
	config, ok := data["config"].(map[string]any)
	if !ok {
		config, ok = data["Config"].(map[string]any)
	}
	if !ok {
		config = data
	}
	if nested, ok := config[name].(map[string]any); ok {
		config = nested
	}
	return config, nil
}

func rcloneConfigValue(config map[string]any, keys ...string) (any, bool) {
	for _, key := range keys {
		if value, ok := config[key]; ok {
			return value, true
		}
	}
	return nil, false
}

func rcloneConfigString(config map[string]any, fallback string, keys ...string) string {
	if value, ok := rcloneConfigValue(config, keys...); ok {
		return rcloneStr(value)
	}
	return fallback
}

func (b *rcloneBridge) remoteDetails() ([]map[string]any, error) {
	names, err := b.remoteNames()
	if err != nil {
		return nil, err
	}
	details := []map[string]any{}
	for _, name := range names {
		remoteType := ""
		if config, err := b.remoteConfig(name); err == nil {
			remoteType = strings.ToLower(rcloneConfigString(config, "", "type", "Type"))
		}
		kind := "rclone"
		if remoteType == "sftp" {
			kind = "sftp"
		}
		if remoteType == "" {
			remoteType = "unknown"
		}
		details = append(details, map[string]any{"name": name, "type": remoteType, "kind": kind})
	}
	return details, nil
}

var (
	rcloneSFTPHostPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:\-\[\]]{0,254}$`)
	rcloneSFTPUserPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)
)

// sftpConnection mirrors the bridge helper the terminal area uses to derive
// an SSH destination from an SFTP remote without exposing its secrets.
func (b *rcloneBridge) sftpConnection(name string) (map[string]any, error) {
	config, err := b.remoteConfig(name)
	if err != nil {
		return nil, err
	}
	if strings.ToLower(rcloneConfigString(config, "", "type", "Type")) != "sftp" {
		return nil, rcloneValueErr("The selected rclone remote is not an SFTP remote")
	}
	host := rcloneConfigString(config, "", "host", "Host")
	user := rcloneConfigString(config, "", "user", "User")
	if !rcloneSFTPHostPattern.MatchString(host) {
		return nil, rcloneValueErr("SFTP remote host is not a supported SSH destination")
	}
	if user != "" && !rcloneSFTPUserPattern.MatchString(user) {
		return nil, rcloneValueErr("SFTP remote username is not a supported SSH username")
	}
	portValue := "22"
	if value, present := rcloneConfigValue(config, "port", "Port"); present && rcloneTruthy(value) {
		portValue = rcloneStr(value)
	}
	port, err := strconv.Atoi(portValue)
	if err != nil || port < 1 || port > 65535 {
		return nil, rcloneValueErr("SFTP remote port is invalid")
	}
	keyFile := ""
	if value, present := rcloneConfigValue(config, "key_file", "keyFile"); present && rcloneTruthy(value) {
		keyFile = rcloneStr(value)
	}
	root := ""
	if value, present := rcloneConfigValue(config, "root", "_root"); present && rcloneTruthy(value) {
		root = rcloneStr(value)
	}
	if root != "" && (!strings.HasPrefix(root, "/") || path.Clean(root) != root || strings.Contains(root, "..")) {
		// Python checks '..' as a path component; Clean inequality covers it,
		// but keep the explicit component test for exactness.
		bad := !strings.HasPrefix(root, "/") || path.Clean(root) != root
		for _, part := range strings.Split(root, "/") {
			if part == ".." {
				bad = true
			}
		}
		if bad {
			return nil, rcloneValueErr("SFTP remote root is not a normalized absolute path")
		}
	}
	target := host
	if user != "" {
		target = user + "@" + host
	}
	return map[string]any{"target": target, "port": port, "key_file": keyFile, "root": root}, nil
}

// rcloneExamples sanitizes provider/question example lists.
func rcloneExamples(raw any) []map[string]any {
	examples := []map[string]any{}
	list, ok := raw.([]any)
	if !ok {
		return examples
	}
	for _, item := range list {
		example, ok := item.(map[string]any)
		if !ok {
			continue
		}
		value, _ := rcloneConfigValue(example, "Value", "value")
		help, _ := rcloneConfigValue(example, "Help", "help")
		examples = append(examples, map[string]any{
			"value": rcloneStr(value),
			"help":  rcloneTrunc(rcloneStr(help), 500),
		})
	}
	return examples
}

// rcloneOptionField reads a capitalized or lowercase RC option field.
func rcloneOptionField(option map[string]any, capitalized, lowercase string) any {
	if value, ok := option[capitalized]; ok {
		return value
	}
	return option[lowercase]
}

// rcloneFieldStr mirrors str(obj.get(Capitalized, obj.get(lowercase, ”))):
// absent keys yield ”, a present null yields 'None' like Python.
func rcloneFieldStr(obj map[string]any, capitalized, lowercase string) string {
	if value, present := rcloneConfigValue(obj, capitalized, lowercase); present {
		return rcloneStr(value)
	}
	return ""
}

func (b *rcloneBridge) providers(force bool) ([]map[string]any, error) {
	b.providerMu.Lock()
	defer b.providerMu.Unlock()
	if b.providerCache != nil && !force && time.Since(b.providerCacheTime) < 60*time.Second {
		return b.providerCache, nil
	}
	data, err := b.rcCall("config/providers", map[string]any{}, 0)
	if err != nil {
		return nil, err
	}
	rawProviders, ok := data["providers"].([]any)
	if !ok {
		return nil, rcloneRuntimeErr("rclone returned invalid provider metadata")
	}
	result := []map[string]any{}
	for _, rawProvider := range rawProviders {
		provider, ok := rawProvider.(map[string]any)
		if !ok {
			continue
		}
		name := rcloneFieldStr(provider, "Name", "name")
		if !regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`).MatchString(name) {
			continue
		}
		options := []map[string]any{}
		rawOptions, _ := rcloneOptionField(provider, "Options", "options").([]any)
		for _, rawOption := range rawOptions {
			option, ok := rawOption.(map[string]any)
			if !ok {
				continue
			}
			key := rcloneFieldStr(option, "Name", "name")
			hideRaw := rcloneOptionField(option, "Hide", "hide")
			hide := int64(0)
			if hideRaw != nil {
				parsed, err := rcloneInt(hideRaw)
				if err != nil {
					return nil, rcloneValueErr("invalid provider option visibility")
				}
				hide = parsed
			}
			if !rcloneOptionPattern.MatchString(key) || hide != 0 {
				continue
			}
			isPassword := rcloneTruthy(rcloneOptionField(option, "IsPassword", "isPassword"))
			isSensitive := rcloneTruthy(rcloneOptionField(option, "Sensitive", "sensitive"))
			def := rcloneOptionField(option, "DefaultStr", "default")
			if _, present := option["DefaultStr"]; !present {
				if value, present := option["Default"]; present {
					def = value
				}
			}
			defaultText := ""
			if def != nil && !isPassword && !isSensitive {
				defaultText = rcloneStr(def)
			}
			typeText := "string"
			if value, present := rcloneConfigValue(option, "Type", "type"); present {
				typeText = strings.ToLower(rcloneStr(value))
			}
			options = append(options, map[string]any{
				"name":      key,
				"help":      rcloneTrunc(rcloneFieldStr(option, "Help", "help"), 2000),
				"type":      typeText,
				"default":   defaultText,
				"required":  rcloneTruthy(rcloneOptionField(option, "Required", "required")),
				"password":  isPassword,
				"sensitive": isSensitive,
				"exclusive": rcloneTruthy(rcloneOptionField(option, "Exclusive", "exclusive")),
				"advanced":  rcloneTruthy(rcloneOptionField(option, "Advanced", "advanced")),
				"examples":  rcloneExamples(rcloneOptionField(option, "Examples", "examples")),
			})
		}
		result = append(result, map[string]any{
			"name":        name,
			"description": rcloneTrunc(rcloneFieldStr(provider, "Description", "description"), 500),
			"options":     options,
		})
	}
	sort.Slice(result, func(i, j int) bool {
		return strings.ToLower(result[i]["name"].(string)) < strings.ToLower(result[j]["name"].(string))
	})
	b.providerCache = result
	b.providerCacheTime = time.Now()
	return result, nil
}

func (b *rcloneBridge) files(name string, rawPath any) (map[string]any, error) {
	if err := b.validateRemote(name); err != nil {
		return nil, err
	}
	remotePath, err := normalizeRcloneRemotePath(rawPath)
	if err != nil {
		return nil, err
	}
	names, err := b.remoteNames()
	if err != nil {
		return nil, err
	}
	found := false
	for _, candidate := range names {
		if candidate == name {
			found = true
			break
		}
	}
	if !found {
		return nil, rcloneValueErr("Configured rclone remote was not found")
	}
	data, err := b.rcCall("operations/list", map[string]any{
		"fs": name + ":", "remote": remotePath,
		"opt": map[string]any{"recurse": false},
	}, 0)
	if err != nil {
		return nil, err
	}
	rawEntries, ok := data["list"].([]any)
	if !ok {
		rawEntries, ok = data["List"].([]any)
	}
	if !ok {
		return nil, rcloneRuntimeErr("rclone returned an invalid directory listing")
	}
	if len(rawEntries) > 10000 {
		rawEntries = rawEntries[:10000]
	}
	entries := []map[string]any{}
	for _, rawItem := range rawEntries {
		item, ok := rawItem.(map[string]any)
		if !ok {
			continue
		}
		rel := rcloneStr(rcloneOptionField(item, "Path", "path"))
		if _, present := item["Path"]; !present {
			if _, present := item["path"]; !present {
				rel = ""
			}
		}
		entryName := ""
		if value, present := rcloneConfigValue(item, "Name", "name"); present {
			entryName = rcloneStr(value)
		}
		if entryName == "" && rel != "" {
			entryName = path.Base(strings.TrimRight(rel, "/"))
		}
		if !rcloneSafeComponent(entryName) {
			continue
		}
		isDir := rcloneTruthy(rcloneOptionField(item, "IsDir", "isDir"))
		size := int64(0)
		if value, present := rcloneConfigValue(item, "Size", "size"); present {
			if parsed, err := rcloneInt(value); err == nil {
				size = parsed
			}
		}
		if size < 0 {
			size = 0
		}
		modified := ""
		if value, present := rcloneConfigValue(item, "ModTime", "modTime"); present && value != nil {
			modified = rcloneStr(value)
		}
		relPath := entryName
		if remotePath != "" {
			relPath = remotePath + "/" + entryName
		}
		entries = append(entries, map[string]any{
			"name": entryName, "path": "/" + relPath,
			"directory": isDir, "regular": !isDir, "symlink": false,
			"size": size, "modified": modified, "editable": false,
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		dirI, dirJ := entries[i]["directory"].(bool), entries[j]["directory"].(bool)
		if dirI != dirJ {
			return dirI
		}
		return strings.ToLower(entries[i]["name"].(string)) < strings.ToLower(entries[j]["name"].(string))
	})
	displayPath := "/"
	if remotePath != "" {
		displayPath = "/" + remotePath
	}
	parent := ""
	if remotePath != "" && path.Dir(remotePath) != "." {
		parent = "/" + path.Dir(remotePath)
	}
	return map[string]any{
		"remote": name, "path": displayPath, "parent": parent, "entries": entries,
	}, nil
}

// previewBytes reads one media file through `rclone cat` argv only, with the
// listed size checked first and the actual stream capped at the same limit.
func (b *rcloneBridge) previewBytes(name string, rawPath any, limit int64) ([]byte, error) {
	if err := b.validateRemote(name); err != nil {
		return nil, err
	}
	remotePath, err := normalizeRcloneRemotePath(rawPath)
	if err != nil {
		return nil, err
	}
	names, err := b.remoteNames()
	if err != nil {
		return nil, err
	}
	found := false
	for _, candidate := range names {
		if candidate == name {
			found = true
			break
		}
	}
	if remotePath == "" || !found {
		return nil, rcloneValueErr("Invalid Rclone media path")
	}
	basename := path.Base(remotePath)
	parent := path.Dir(remotePath)
	if parent == "." {
		parent = ""
	}
	listing, err := b.files(name, parent)
	if err != nil {
		return nil, err
	}
	var entry map[string]any
	for _, candidate := range listing["entries"].([]map[string]any) {
		if candidate["name"] == basename && candidate["directory"] == false {
			entry = candidate
			break
		}
	}
	if entry == nil {
		return nil, rcloneValueErr("Rclone preview path is not a regular file")
	}
	if entry["size"].(int64) > limit {
		return nil, rcloneValueErr("Media file exceeds the 32 MiB preview limit")
	}
	if err := b.ensureServer(); err != nil {
		return nil, err
	}
	b.mu.Lock()
	binary := b.binary
	b.mu.Unlock()
	cmd := exec.Command(binary, "cat", name+":"+remotePath)
	cmd.Env = fixedEnv()
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	type readResult struct {
		data []byte
		err  error
	}
	outCh := make(chan readResult, 1)
	errCh := make(chan []byte, 1)
	go func() {
		data, err := io.ReadAll(io.LimitReader(stdout, limit+1))
		outCh <- readResult{data: data, err: err}
	}()
	go func() {
		tail := &tailBuffer{limit: 4096}
		_, _ = io.Copy(tail, stderr)
		errCh <- tail.buf
	}()
	kill := func() {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		_ = cmd.Wait()
	}
	var output []byte
	select {
	case result := <-outCh:
		if result.err != nil {
			kill()
			return nil, result.err
		}
		output = result.data
	case <-time.After(b.previewLimit):
		kill()
		return nil, rcloneRuntimeErr("Rclone media preview timed out")
	}
	if int64(len(output)) > limit {
		kill()
		return nil, rcloneRuntimeErr("Rclone media preview exceeded the 32 MiB limit")
	}
	waitErr := cmd.Wait()
	stderrTail := <-errCh
	if waitErr != nil {
		return nil, rcloneRuntimeErr("rclone cat failed: %s",
			lastChars(strings.ToValidUTF8(string(stderrTail), "�"), 1000))
	}
	return output, nil
}

func (b *rcloneBridge) validateRemote(name string) error {
	if !rcloneRemotePattern.MatchString(name) {
		return rcloneValueErr("Invalid rclone remote name")
	}
	return nil
}

func (b *rcloneBridge) provider(remoteType string) (map[string]any, error) {
	providers, err := b.providers(false)
	if err != nil {
		return nil, err
	}
	for _, provider := range providers {
		if provider["name"] == remoteType {
			return provider, nil
		}
	}
	return nil, rcloneValueErr("Unknown rclone storage type")
}

// sanitizeQuestion shapes one config-wizard question for the browser;
// password/sensitive defaults are always blanked.
func rcloneSanitizeQuestion(option any) any {
	question, ok := option.(map[string]any)
	if !ok {
		return nil
	}
	isPassword := rcloneTruthy(rcloneOptionField(question, "IsPassword", "isPassword"))
	isSensitive := rcloneTruthy(rcloneOptionField(question, "Sensitive", "sensitive"))
	def := rcloneOptionField(question, "DefaultStr", "default")
	if _, present := question["DefaultStr"]; !present {
		if value, present := question["Default"]; present {
			def = value
		}
	}
	defaultText := ""
	if def != nil && !isPassword && !isSensitive {
		defaultText = rcloneStr(def)
	}
	name := "answer"
	if value, present := rcloneConfigValue(question, "Name", "name"); present {
		name = rcloneStr(value)
	}
	optionType := "string"
	if value, present := rcloneConfigValue(question, "Type", "type"); present {
		optionType = strings.ToLower(rcloneStr(value))
	}
	help := ""
	if value, present := rcloneConfigValue(question, "Help", "help"); present {
		help = rcloneStr(value)
	}
	return map[string]any{
		"name":      rcloneTrunc(name, 100),
		"help":      rcloneTrunc(help, 2000),
		"type":      optionType,
		"default":   defaultText,
		"required":  rcloneTruthy(rcloneOptionField(question, "Required", "required")),
		"password":  isPassword || isSensitive,
		"sensitive": isSensitive,
		"exclusive": rcloneTruthy(rcloneOptionField(question, "Exclusive", "exclusive")),
		"examples":  rcloneExamples(rcloneOptionField(question, "Examples", "examples")),
	}
}

// configResponse translates an RC config/create|update reply into the wizard
// shape, registering the session server-side when a question is pending.
func (b *rcloneBridge) configResponse(response map[string]any, session *rcloneConfigSession) (map[string]any, error) {
	if response == nil {
		response = map[string]any{}
	}
	state := ""
	if value, present := rcloneConfigValue(response, "State", "state"); present && value != nil {
		state = rcloneStr(value)
	}
	option, _ := rcloneConfigValue(response, "Option", "option")
	message := ""
	if value, present := rcloneConfigValue(response, "Error", "error"); present && value != nil {
		message = rcloneStr(value)
	}
	message = rcloneTrunc(message, 1500)
	if state != "" {
		if session == nil {
			return nil, rcloneRuntimeErr("rclone returned an incomplete configuration without a session")
		}
		session.state = state
		return map[string]any{
			"complete": false, "session_id": session.id,
			"option": rcloneSanitizeQuestion(option), "error": message,
		}, nil
	}
	if session != nil {
		b.sessionsMu.Lock()
		delete(b.sessions, session.id)
		b.sessionsMu.Unlock()
	}
	if message != "" {
		return map[string]any{"complete": false, "error": message}, nil
	}
	remote, action := "", "create"
	if session != nil {
		remote, action = session.name, session.operation
	}
	return map[string]any{"complete": true, "remote": remote, "action": action}, nil
}

// cleanProviderParameters validates submitted fields against the provider's
// option list. Values are stringified like Python str(); an empty string for
// a secret field is preserved (explicit clear), while the frontend omits
// untouched secret fields entirely (keep existing value).
func rcloneCleanProviderParameters(provider map[string]any, parameters any) (map[string]string, error) {
	params, ok := parameters.(map[string]any)
	if !ok || len(params) > 128 {
		return nil, rcloneValueErr("Invalid provider fields")
	}
	allowed := map[string]bool{}
	for _, option := range provider["options"].([]map[string]any) {
		allowed[option["name"].(string)] = true
	}
	clean := map[string]string{}
	for key, value := range params {
		if !rcloneOptionPattern.MatchString(key) || !allowed[key] {
			return nil, rcloneValueErr("Unsupported provider option: %s", rcloneTrunc(key, 80))
		}
		switch value.(type) {
		case string, bool, json.Number:
		default:
			return nil, rcloneValueErr("Provider values must be plain text")
		}
		text := rcloneStr(value)
		if len([]rune(text)) > 8192 || strings.ContainsRune(text, '\x00') {
			return nil, rcloneValueErr("Provider value is too long or invalid")
		}
		clean[key] = text
	}
	return clean, nil
}

// remoteEditProfile is the only config-derived shape sent to the browser:
// non-secret values plus the names of secret fields that currently hold a
// value. Secret values themselves never leave the server.
func (b *rcloneBridge) remoteEditProfile(name string) (map[string]any, error) {
	config, err := b.remoteConfig(name)
	if err != nil {
		return nil, err
	}
	remoteType := rcloneConfigString(config, "", "type", "Type")
	provider, err := b.provider(remoteType)
	if err != nil {
		return nil, err
	}
	valuesByKey := map[string]any{}
	for key, value := range config {
		valuesByKey[strings.ToLower(key)] = value
	}
	values := map[string]string{}
	secretFields := []string{}
	for _, option := range provider["options"].([]map[string]any) {
		key := option["name"].(string)
		value, present := valuesByKey[strings.ToLower(key)]
		if !present {
			continue
		}
		if option["password"].(bool) || option["sensitive"].(bool) {
			if value != nil && value != "" {
				secretFields = append(secretFields, key)
			}
			continue
		}
		switch value.(type) {
		case string, bool, json.Number:
			values[key] = rcloneStr(value)
		}
	}
	return map[string]any{
		"name": name, "type": remoteType, "values": values, "secret_fields": secretFields,
	}, nil
}

func (b *rcloneBridge) pruneConfigSessions() {
	b.sessionsMu.Lock()
	defer b.sessionsMu.Unlock()
	now := time.Now()
	for sid, session := range b.sessions {
		if now.Sub(session.created) > 900*time.Second {
			delete(b.sessions, sid)
		}
	}
	for len(b.sessions) >= 10 {
		oldestID := ""
		var oldest time.Time
		for sid, session := range b.sessions {
			if oldestID == "" || session.created.Before(oldest) {
				oldestID, oldest = sid, session.created
			}
		}
		delete(b.sessions, oldestID)
	}
}

func (b *rcloneBridge) hasConfigSessions() bool {
	b.sessionsMu.Lock()
	defer b.sessionsMu.Unlock()
	return len(b.sessions) > 0
}

func rcloneRandomHex(bytesCount int) string {
	buf := make([]byte, bytesCount)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%032x", time.Now().UnixNano())[:bytesCount*2]
	}
	return hex.EncodeToString(buf)
}

// startRemoteConfig begins a create/update wizard. b.configMu must be held.
func (b *rcloneBridge) startRemoteConfig(name, remoteType string, parameters any, operation string) (map[string]any, error) {
	b.pruneConfigSessions()
	if b.hasConfigSessions() {
		return nil, rcloneRuntimeErr("Finish or cancel the other pending Rclone configuration first")
	}
	if err := b.validateRemote(name); err != nil {
		return nil, err
	}
	provider, err := b.provider(remoteType)
	if err != nil {
		return nil, err
	}
	clean, err := rcloneCleanProviderParameters(provider, parameters)
	if err != nil {
		return nil, err
	}
	session := &rcloneConfigSession{
		id: rcloneRandomHex(16), name: name, remoteType: remoteType,
		parameters: clean, created: time.Now(), operation: operation,
	}
	method := "config/create"
	if operation == "update" {
		method = "config/update"
	}
	params := map[string]any{}
	for key, value := range clean {
		params[key] = value
	}
	payload := map[string]any{
		"name": name, "parameters": params,
		"opt": map[string]any{"nonInteractive": true},
	}
	if operation == "create" {
		payload["type"] = remoteType
	}
	response, err := b.rcCall(method, payload, 0)
	if err != nil {
		return nil, err
	}
	result, err := b.configResponse(response, session)
	if err != nil {
		return nil, err
	}
	if result["complete"] == false {
		if _, pending := result["session_id"]; pending {
			b.pruneConfigSessions()
			b.sessionsMu.Lock()
			b.sessions[session.id] = session
			b.sessionsMu.Unlock()
		}
	}
	return result, nil
}

func (b *rcloneBridge) createRemote(request map[string]any) (map[string]any, error) {
	name, _ := request["name"].(string)
	remoteType, _ := request["type"].(string)
	b.configMu.Lock()
	defer b.configMu.Unlock()
	if err := b.validateRemote(name); err != nil {
		return nil, err
	}
	if b.transferActive.Load() {
		return nil, rcloneRuntimeErr("Wait for active Rclone transfers before adding a remote")
	}
	names, err := b.remoteNames()
	if err != nil {
		return nil, err
	}
	for _, existing := range names {
		if existing == name {
			return nil, rcloneValueErr("A remote with this name already exists")
		}
	}
	parameters, present := request["parameters"]
	if !present {
		parameters = map[string]any{}
	}
	return b.startRemoteConfig(name, remoteType, parameters, "create")
}

func (b *rcloneBridge) updateRemote(request map[string]any) (map[string]any, error) {
	name, _ := request["name"].(string)
	if err := b.validateRemote(name); err != nil {
		return nil, err
	}
	if b.transferActive.Load() {
		return nil, rcloneRuntimeErr("Wait for active Rclone transfers before editing remote configuration")
	}
	b.configMu.Lock()
	defer b.configMu.Unlock()
	if b.transferActive.Load() {
		return nil, rcloneRuntimeErr("Wait for active Rclone transfers before editing remote configuration")
	}
	if b.hasConfigSessions() {
		return nil, rcloneRuntimeErr("Finish or cancel the pending Rclone configuration first")
	}
	config, err := b.remoteConfig(name)
	if err != nil {
		return nil, err
	}
	remoteType := rcloneConfigString(config, "", "type", "Type")
	requestedType := remoteType
	if value, present := request["type"]; present {
		requestedType, _ = value.(string)
		if _, isString := value.(string); !isString {
			// Python compares the raw value; a non-string never equals the type.
			return nil, rcloneValueErr("Changing a remote type is not supported; create a new remote instead")
		}
	}
	if requestedType != remoteType {
		return nil, rcloneValueErr("Changing a remote type is not supported; create a new remote instead")
	}
	parameters, present := request["parameters"]
	if !present {
		parameters = map[string]any{}
	}
	return b.startRemoteConfig(name, remoteType, parameters, "update")
}

func (b *rcloneBridge) deleteRemote(request map[string]any) (map[string]any, error) {
	name, _ := request["name"].(string)
	if err := b.validateRemote(name); err != nil {
		return nil, err
	}
	if confirm, _ := request["confirm"].(string); confirm != "DELETE RCLONE REMOTE "+name {
		return nil, rcloneValueErr("Exact remote deletion confirmation is required")
	}
	if b.transferActive.Load() {
		return nil, rcloneRuntimeErr("Wait for active Rclone transfers before deleting a remote")
	}
	b.configMu.Lock()
	defer b.configMu.Unlock()
	if b.transferActive.Load() {
		return nil, rcloneRuntimeErr("Wait for active Rclone transfers before deleting a remote")
	}
	if b.hasConfigSessions() {
		return nil, rcloneRuntimeErr("Finish or cancel the pending Rclone configuration first")
	}
	names, err := b.remoteNames()
	if err != nil {
		return nil, err
	}
	found := false
	for _, existing := range names {
		if existing == name {
			found = true
			break
		}
	}
	if !found {
		return nil, rcloneValueErr("Configured rclone remote was not found")
	}
	if _, err := b.rcCall("config/delete", map[string]any{"name": name}, 0); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "remote": name}, nil
}

func (b *rcloneBridge) continueRemote(request map[string]any) (map[string]any, error) {
	sid, _ := request["session_id"].(string)
	if !rcloneSessionPattern.MatchString(sid) {
		return nil, rcloneValueErr("Invalid configuration session")
	}
	result, present := request["result"]
	if !present {
		result = ""
	}
	switch value := result.(type) {
	case string, bool:
	case json.Number:
		if _, err := value.Int64(); err != nil {
			return nil, rcloneValueErr("Invalid configuration answer")
		}
	default:
		return nil, rcloneValueErr("Invalid configuration answer")
	}
	if len([]rune(rcloneStr(result))) > 8192 {
		return nil, rcloneValueErr("Invalid configuration answer")
	}
	b.pruneConfigSessions()
	b.sessionsMu.Lock()
	session := b.sessions[sid]
	b.sessionsMu.Unlock()
	if session == nil {
		return nil, rcloneValueErr("Configuration session expired or was cancelled")
	}
	b.configMu.Lock()
	defer b.configMu.Unlock()
	method := "config/create"
	if session.operation == "update" {
		method = "config/update"
	}
	params := map[string]any{}
	for key, value := range session.parameters {
		params[key] = value
	}
	payload := map[string]any{
		"name": session.name, "parameters": params,
		"opt": map[string]any{
			"nonInteractive": true, "continue": true,
			"state": session.state, "result": rcloneStr(result),
		},
	}
	if method == "config/create" {
		payload["type"] = session.remoteType
	}
	response, err := b.rcCall(method, payload, 0)
	if err != nil {
		return nil, err
	}
	return b.configResponse(response, session)
}

func (b *rcloneBridge) cancelRemote(request map[string]any) map[string]any {
	sid, _ := request["session_id"].(string)
	if sid != "" {
		b.configMu.Lock()
		b.sessionsMu.Lock()
		_, removed := b.sessions[sid]
		delete(b.sessions, sid)
		noPending := len(b.sessions) == 0
		b.sessionsMu.Unlock()
		b.configMu.Unlock()
		if removed && noPending {
			_, _ = b.oauthStop()
		}
	}
	return map[string]any{"ok": true}
}

// oauthStatus feature-detects config/oauthstatus: rclone 1.65.2 on the
// target does not implement it, so an unknown-method reply maps to an
// explicit unsupported shape instead of an error.
func (b *rcloneBridge) oauthStatus() (map[string]any, error) {
	data, err := b.rcCall("config/oauthstatus", map[string]any{}, 0)
	if err != nil {
		if rcloneIsRuntime(err) {
			message := strings.ToLower(err.Error())
			if strings.Contains(message, "not found") || strings.Contains(message, "unknown method") || strings.Contains(message, "404") {
				return map[string]any{
					"supported": false, "status": "unsupported", "auth_url": "",
					"note": "Tato verze rclone nemá config/oauthstatus; použijte OAuth token z rclone authorize.",
				}, nil
			}
		}
		return nil, err
	}
	status := "stopped"
	if value, present := data["status"]; present {
		status = strings.ToLower(rcloneStr(value))
	}
	authURL := ""
	if value, present := rcloneConfigValue(data, "authUrl", "auth_url"); present && value != nil {
		authURL = rcloneStr(value)
	}
	if authURL != "" {
		if !rcloneValidOAuthURL(authURL) {
			return nil, rcloneRuntimeErr("rclone returned an unexpected OAuth callback URL")
		}
	}
	if status != "running" && status != "stopped" {
		status = "unknown"
	}
	return map[string]any{
		"supported": true, "status": status, "auth_url": authURL,
		"requires_loopback": authURL != "",
		"note":              "Loopback callback je dostupný jen lokálně nebo přes SSH tunel.",
	}, nil
}

func rcloneValidOAuthURL(raw string) bool {
	// Only a loopback callback with an explicit port is ever surfaced.
	scheme, rest, found := strings.Cut(raw, "://")
	if !found || (scheme != "http" && scheme != "https") {
		return false
	}
	authority := rest
	if idx := strings.IndexAny(authority, "/?#"); idx >= 0 {
		authority = authority[:idx]
	}
	if strings.Contains(authority, "@") {
		return false
	}
	host, port, err := net.SplitHostPort(authority)
	if err != nil || port == "" {
		return false
	}
	if _, err := strconv.Atoi(port); err != nil {
		return false
	}
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func (b *rcloneBridge) oauthStop() (map[string]any, error) {
	status, err := b.oauthStatus()
	if err != nil {
		return nil, err
	}
	if status["supported"] != true || status["status"] != "running" {
		return map[string]any{"stopped": false, "supported": status["supported"] == true}, nil
	}
	if _, err := b.rcCall("config/oauthstop", map[string]any{}, 0); err != nil {
		return nil, err
	}
	return map[string]any{"stopped": true, "supported": true}, nil
}

// readRcloneSSHFSmounts mirrors read_sshfs_mounts()/parse_sshfs_mounts():
// manageable mounts live below the real /ffp/home tree and are displayed
// with the /ffp alias.
func readRcloneSSHFSmounts() []rcloneSSHFSmount {
	data, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return nil
	}
	root := "/ffp"
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	homeRoot := filepath.Join(root, "home")
	var result []rcloneSSHFSmount
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 || !strings.HasPrefix(strings.ToLower(fields[2]), "fuse.sshfs") {
			continue
		}
		mountpoint := filepath.Clean(rcloneDecodeMountField(fields[1]))
		display := mountpoint
		if mountpoint == root {
			display = "/ffp"
		} else if strings.HasPrefix(mountpoint, root+string(os.PathSeparator)) {
			if rel, err := filepath.Rel(root, mountpoint); err == nil {
				display = "/ffp/" + filepath.ToSlash(rel)
			}
		}
		result = append(result, rcloneSSHFSmount{
			mountpoint: display,
			manageable: strings.HasPrefix(mountpoint, homeRoot+string(os.PathSeparator)),
		})
	}
	return result
}

var rcloneMountEscapePattern = regexp.MustCompile(`\\([0-7]{3})`)

func rcloneDecodeMountField(value string) string {
	return rcloneMountEscapePattern.ReplaceAllStringFunc(value, func(match string) string {
		code, err := strconv.ParseInt(match[1:], 8, 32)
		if err != nil {
			return match
		}
		return string(rune(code))
	})
}

type rclonePanel struct {
	kind        string
	remote      string
	remotePath  string
	localPath   string
	logicalPath string
	mountpoint  string
}

func (b *rcloneBridge) descriptor(data any) (*rclonePanel, error) {
	panel, ok := data.(map[string]any)
	if !ok {
		return nil, rcloneValueErr("Invalid panel source")
	}
	kind, _ := panel["kind"].(string)
	if kind == "rclone" || kind == "sftp" {
		name, _ := panel["remote"].(string)
		if err := b.validateRemote(name); err != nil {
			return nil, err
		}
		names, err := b.remoteNames()
		if err != nil {
			return nil, err
		}
		found := false
		for _, candidate := range names {
			if candidate == name {
				found = true
				break
			}
		}
		if !found {
			return nil, rcloneValueErr("Configured rclone remote was not found")
		}
		if kind == "sftp" {
			details, err := b.remoteDetails()
			if err != nil {
				return nil, err
			}
			isSFTP := false
			for _, detail := range details {
				if detail["name"] == name && detail["kind"] == "sftp" {
					isSFTP = true
					break
				}
			}
			if !isSFTP {
				return nil, rcloneValueErr("Selected SFTP remote is not configured with the SFTP backend")
			}
		}
		rawPath, present := panel["path"]
		if !present {
			rawPath = "/"
		}
		remotePath, err := normalizeRcloneRemotePath(rawPath)
		if err != nil {
			return nil, err
		}
		return &rclonePanel{kind: kind, remote: name, remotePath: remotePath}, nil
	}
	if kind != "nas" && kind != "sshfs" {
		return nil, rcloneValueErr("Rclone transfers support NAS, SSHFS and rclone sources; use NAS as an ADB bridge")
	}
	raw, _ := panel["path"].(string)
	if !strings.HasPrefix(raw, "/") {
		return nil, rcloneValueErr("An absolute local path is required")
	}
	mountpoint := ""
	if kind == "sshfs" {
		mountpoint, _ = panel["mountpoint"].(string)
		active := false
		for _, mount := range b.mountReader() {
			if mount.manageable && mount.mountpoint == mountpoint {
				active = true
				break
			}
		}
		if !active || !(raw == mountpoint || strings.HasPrefix(raw, strings.TrimRight(mountpoint, "/")+"/")) {
			return nil, rcloneValueErr("SSHFS mount is no longer active or path is outside the selected mount")
		}
	}
	local, _, err := b.app.securePath(raw, false)
	if err != nil {
		return nil, rcloneValueErr("%s", err.Error())
	}
	if info, err := os.Stat(local); err != nil || !info.IsDir() {
		return nil, rcloneValueErr("Local panel path is not a directory")
	}
	return &rclonePanel{
		kind: kind, localPath: local, logicalPath: filepath.Clean(raw), mountpoint: mountpoint,
	}, nil
}

func (p *rclonePanel) isRemote() bool { return p.kind == "rclone" || p.kind == "sftp" }

func (p *rclonePanel) fs(child string) string {
	if p.isRemote() {
		base := p.remote + ":" + p.remotePath
		if child == "" {
			return base
		}
		if p.remotePath != "" {
			return base + "/" + child
		}
		return base + child
	}
	if child == "" {
		return p.localPath
	}
	return filepath.Join(p.localPath, child)
}

type rcloneCopyTask struct {
	method string
	params map[string]any
	name   string
}

func (b *rcloneBridge) startCopy(request map[string]any) (map[string]any, error) {
	b.configMu.Lock()
	defer b.configMu.Unlock()
	if b.hasConfigSessions() {
		return nil, rcloneRuntimeErr("Finish or cancel the pending Rclone configuration first")
	}
	if b.transferActive.Load() {
		return nil, rcloneRuntimeErr("Another rclone transfer is already running")
	}
	return b.startCopyLocked(request)
}

func (b *rcloneBridge) startCopyLocked(request map[string]any) (map[string]any, error) {
	source, err := b.descriptor(request["source"])
	if err != nil {
		return nil, err
	}
	destination, err := b.descriptor(request["destination"])
	if err != nil {
		return nil, err
	}
	items, ok := request["items"].([]any)
	if !ok || len(items) == 0 || len(items) > 200 {
		return nil, rcloneValueErr("Select between 1 and 200 items")
	}
	phrase := fmt.Sprintf("RCLONE COPY %d", len(items))
	if confirm, _ := request["confirm"].(string); confirm != phrase {
		return nil, rcloneValueErr("Exact Rclone copy confirmation required: %s", phrase)
	}
	if source.isRemote() && destination.isRemote() &&
		source.remote == destination.remote && source.remotePath == destination.remotePath {
		return nil, rcloneValueErr("Source and destination are the same directory")
	}
	if !source.isRemote() && !destination.isRemote() && source.localPath == destination.localPath {
		return nil, rcloneValueErr("Source and destination are the same directory")
	}
	tasks := []rcloneCopyTask{}
	seen := map[string]bool{}
	for _, rawItem := range items {
		item, ok := rawItem.(map[string]any)
		if !ok {
			return nil, rcloneValueErr("Invalid selected item")
		}
		name, _ := item["name"].(string)
		if !rcloneSafeComponent(name) || seen[name] {
			return nil, rcloneValueErr("Selected item name is invalid or duplicated")
		}
		seen[name] = true
		isDir := rcloneTruthy(item["directory"])
		if !source.isRemote() {
			full, _, err := b.app.securePath(filepath.Join(source.logicalPath, name), false)
			if err != nil {
				return nil, rcloneValueErr("%s", err.Error())
			}
			info, err := os.Lstat(full)
			if err != nil {
				return nil, rcloneValueErr("A selected local item is no longer available")
			}
			if info.Mode()&os.ModeSymlink != 0 || !(info.IsDir() || info.Mode().IsRegular()) {
				return nil, rcloneValueErr("Only regular files and directories can be copied")
			}
			if info.IsDir() != isDir {
				return nil, rcloneValueErr("Selected item type changed; refresh the panel")
			}
			if !destination.isRemote() && isDir {
				sourceLogical := filepath.Join(source.logicalPath, name)
				dstLogical := destination.logicalPath
				if dstLogical == sourceLogical ||
					strings.HasPrefix(dstLogical, strings.TrimRight(sourceLogical, "/")+"/") {
					return nil, rcloneValueErr("Destination cannot be inside a selected directory")
				}
			}
		}
		if isDir {
			tasks = append(tasks, rcloneCopyTask{
				method: "sync/copy", name: name,
				params: map[string]any{
					"srcFs": source.fs(name), "dstFs": destination.fs(name), "_async": true,
				},
			})
		} else {
			tasks = append(tasks, rcloneCopyTask{
				method: "operations/copyfile", name: name,
				params: map[string]any{
					"srcFs": source.fs(""), "srcRemote": name,
					"dstFs": destination.fs(""), "dstRemote": name, "_async": true,
				},
			})
		}
	}
	if !b.transferActive.CompareAndSwap(false, true) {
		return nil, rcloneRuntimeErr("Another rclone transfer is already running")
	}
	jid := rcloneRandomHex(12)
	job := map[string]any{
		"id": jid, "kind": "rclone copy", "state": "running", "total": len(tasks),
		"completed": 0, "current": "", "progress": map[string]any{},
		"started_at": rcloneISOnow(),
	}
	b.jobsMu.Lock()
	b.jobs[jid] = job
	b.jobOrder = append(b.jobOrder, jid)
	for len(b.jobOrder) > 30 {
		old := b.jobOrder[0]
		b.jobOrder = b.jobOrder[1:]
		if old != jid {
			delete(b.jobs, old)
		}
	}
	snapshot := rcloneCopyJob(job)
	b.jobsMu.Unlock()
	go b.copyWorker(jid, tasks)
	return snapshot, nil
}

func rcloneCopyJob(job map[string]any) map[string]any {
	out := make(map[string]any, len(job))
	for key, value := range job {
		out[key] = value
	}
	return out
}

func (b *rcloneBridge) updateJob(jid string, fields map[string]any) {
	b.jobsMu.Lock()
	defer b.jobsMu.Unlock()
	if job, ok := b.jobs[jid]; ok {
		for key, value := range fields {
			job[key] = value
		}
	}
}

func (b *rcloneBridge) copyWorker(jid string, tasks []rcloneCopyTask) {
	defer b.transferActive.Store(false)
	for index, task := range tasks {
		b.updateJob(jid, map[string]any{"current": task.name, "current_index": index + 1})
		response, err := b.rcCall(task.method, task.params, 30*time.Second)
		if err != nil {
			b.failJob(jid, err)
			return
		}
		rawID, present := rcloneConfigValue(response, "jobid", "jobId")
		if !present || rawID == nil {
			b.failJob(jid, rcloneRuntimeErr("rclone did not return an asynchronous job ID"))
			return
		}
		remoteID, err := rcloneInt(rawID)
		if err != nil {
			b.failJob(jid, rcloneRuntimeErr("rclone returned an invalid job ID"))
			return
		}
		for {
			status, err := b.rcCall("job/status", map[string]any{"jobid": remoteID}, 15*time.Second)
			if err != nil {
				b.failJob(jid, err)
				return
			}
			stats, statsErr := b.rcCall("core/stats", map[string]any{}, 5*time.Second)
			if statsErr != nil {
				stats = map[string]any{}
			}
			progress := map[string]any{}
			for _, key := range []string{"bytes", "totalBytes", "speed", "eta", "transfers", "totalTransfers", "checks", "errors"} {
				if value, ok := stats[key].(json.Number); ok {
					if intValue, err := value.Int64(); err == nil {
						progress[key] = intValue
					} else if floatValue, err := value.Float64(); err == nil {
						progress[key] = floatValue
					}
				}
			}
			progress["job_finished"] = rcloneTruthy(status["finished"])
			b.updateJob(jid, map[string]any{"progress": progress})
			if rcloneTruthy(status["finished"]) {
				success := true
				if value, present := status["success"]; present {
					success = rcloneTruthy(value)
				}
				if !success || rcloneTruthy(status["error"]) {
					message := "rclone transfer failed"
					if rcloneTruthy(status["error"]) {
						message = rcloneStr(status["error"])
					}
					b.failJob(jid, rcloneRuntimeErr("%s", rcloneTrunc(message, 1000)))
					return
				}
				break
			}
			time.Sleep(b.pollInterval)
		}
		b.jobsMu.Lock()
		if job, ok := b.jobs[jid]; ok {
			job["completed"] = index + 1
			job["progress"] = map[string]any{}
		}
		b.jobsMu.Unlock()
	}
	b.updateJob(jid, map[string]any{
		"state": "completed", "ended_at": rcloneISOnow(), "current": "",
		"output": "Rclone copy completed",
	})
}

func (b *rcloneBridge) failJob(jid string, err error) {
	b.updateJob(jid, map[string]any{
		"state": "failed", "ended_at": rcloneISOnow(),
		"error": rcloneTrunc(err.Error(), 1200),
	})
}

func (b *rcloneBridge) job(jid string) map[string]any {
	if !rcloneJobPattern.MatchString(jid) {
		return nil
	}
	b.jobsMu.Lock()
	defer b.jobsMu.Unlock()
	job, ok := b.jobs[jid]
	if !ok {
		return nil
	}
	return rcloneCopyJob(job)
}

// SFTPConnection adapts sftpConnection to the terminal area's
// sftpConnectionProvider interface; validation failures wrap errValueInput
// so they answer 400 like Python ValueError.
func (b *rcloneBridge) SFTPConnection(name string) (SFTPConnection, error) {
	connection, err := b.sftpConnection(name)
	if err != nil {
		if rcloneIsValue(err) {
			return SFTPConnection{}, valueInputErrorf("%s", err.Error())
		}
		return SFTPConnection{}, err
	}
	return SFTPConnection{
		Target:  connection["target"].(string),
		Port:    connection["port"].(int),
		KeyFile: connection["key_file"].(string),
		Root:    connection["root"].(string),
	}, nil
}
