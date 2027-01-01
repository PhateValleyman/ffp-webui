package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Shared helpers mirroring the Python backend semantics. Area code should
// use these instead of rolling its own command execution or JSON parsing,
// so security rules (fixed environment, no shell, bounded output, secrets
// only via stdin) stay identical across both backends.

// fixedEnv mirrors Python fixed_env(): a minimal environment plus approved
// FFP_*/locale variables inherited from the start hook.
func fixedEnv() []string {
	env := map[string]string{
		"PATH": "/ffp/bin:/ffp/sbin:/bin:/sbin",
		"HOME": "/ffp/home/root",
		"LANG": "C",
		"TERM": "dumb",
	}
	for _, kv := range os.Environ() {
		key, value, ok := strings.Cut(kv, "=")
		if ok && envKeyAllowed(key) {
			env[key] = value
		}
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

// envKeyAllowed mirrors Python env_key_allowed().
func envKeyAllowed(key string) bool {
	if !envKeyPattern.MatchString(key) {
		return false
	}
	return strings.HasPrefix(key, "FFP_") || key == "LANG" || key == "LC_ALL" || key == "TZ"
}

// commandPath mirrors Python command_path(): fixed search directories only.
func commandPath(name string) string {
	if name == "" || strings.Contains(name, "/") {
		return ""
	}
	for _, base := range []string{"/ffp/bin", "/ffp/sbin", "/bin", "/sbin", "/usr/bin", "/usr/sbin"} {
		path := filepath.Join(base, name)
		if fi, err := os.Stat(path); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0111 != 0 {
			return path
		}
	}
	return ""
}

// tailBuffer keeps only the last limit bytes written to it.
type tailBuffer struct {
	limit int
	buf   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.limit {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-t.limit:]...)
	}
	return len(p), nil
}

// runFixed mirrors Python run_fixed(): argv only, no shell, fixed
// environment, combined output tail of 12288 bytes, error carries the
// last 1200 characters like the Python RuntimeError messages.
func runFixed(argv []string, timeout time.Duration) (string, error) {
	return runFixedIn(argv, timeout, "")
}

func runFixedIn(argv []string, timeout time.Duration, cwd string) (string, error) {
	if len(argv) == 0 {
		return "", fmt.Errorf("empty command")
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = fixedEnv()
	cmd.Dir = cwd
	cmd.Stdin = nil
	tail := &tailBuffer{limit: 12288}
	cmd.Stdout = tail
	cmd.Stderr = tail
	err := cmd.Run()
	text := strings.TrimSpace(string(tail.buf))
	if ctx.Err() == context.DeadlineExceeded {
		return "", fmt.Errorf("operation timed out")
	}
	if err != nil {
		return "", fmt.Errorf("command failed: %s", lastChars(text, 1200))
	}
	return text, nil
}

// runCaptureLimited mirrors Python run_capture_limited(): separate process
// group killed on timeout or output overflow, hard output limit.
func runCaptureLimited(argv []string, timeout time.Duration, limit int, discardStderr bool) ([]byte, error) {
	if len(argv) == 0 {
		return nil, fmt.Errorf("empty command")
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = fixedEnv()
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}
	var out bytes.Buffer
	cmd.Stdout = &limitedWriter{buf: &out, limit: limit}
	if discardStderr {
		cmd.Stderr = io.Discard
	} else {
		cmd.Stderr = cmd.Stdout
	}
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		return nil, fmt.Errorf("command timed out")
	}
	if out.Len() > limit {
		return nil, fmt.Errorf("command output exceeded the configured limit")
	}
	if err != nil {
		return nil, fmt.Errorf("command failed: %s", lastChars(string(out.Bytes()), 1200))
	}
	return out.Bytes(), nil
}

type limitedWriter struct {
	buf   *bytes.Buffer
	limit int
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	// Keep one byte past the limit so overflow is detectable by the caller.
	room := w.limit + 1 - w.buf.Len()
	if room > 0 {
		if len(p) > room {
			w.buf.Write(p[:room])
		} else {
			w.buf.Write(p)
		}
	}
	return len(p), nil
}

// runCapture mirrors Python run_capture(): stdin data allowed, 64 KiB tail.
func runCapture(argv []string, timeout time.Duration, stdinData []byte) (string, error) {
	if len(argv) == 0 {
		return "", fmt.Errorf("empty command")
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = fixedEnv()
	if stdinData != nil {
		cmd.Stdin = bytes.NewReader(stdinData)
	}
	tail := &tailBuffer{limit: 65536}
	cmd.Stdout = tail
	cmd.Stderr = tail
	err := cmd.Run()
	text := strings.TrimSpace(string(tail.buf))
	if ctx.Err() == context.DeadlineExceeded {
		return "", fmt.Errorf("command timed out")
	}
	if err != nil {
		return "", fmt.Errorf("command failed: %s", lastChars(text, 1200))
	}
	return text, nil
}

// runSecretInput mirrors Python run_secret_input(): the secret travels only
// via stdin, never argv or logs, and the buffer is wiped afterwards.
func runSecretInput(argv []string, secret []byte, timeout time.Duration) error {
	defer func() {
		for i := range secret {
			secret[i] = 0
		}
	}()
	if len(argv) == 0 {
		return fmt.Errorf("empty command")
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = fixedEnv()
	cmd.Stdin = bytes.NewReader(secret)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("password operation timed out")
		}
		return fmt.Errorf("password operation failed")
	}
	return nil
}

func lastChars(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[len(r)-n:])
}

// readJSONMap mirrors Python Backend.read_json(): Content-Length required,
// body must be a JSON object within the limit.
func readJSONMap(r *http.Request, limit int64) (map[string]any, error) {
	if r.ContentLength < 0 {
		return nil, fmt.Errorf("Content-Length is required")
	}
	if r.ContentLength > limit {
		return nil, errTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != r.ContentLength {
		return nil, fmt.Errorf("incomplete request body")
	}
	var obj map[string]any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&obj); err != nil {
		return nil, err
	}
	if obj == nil {
		return nil, fmt.Errorf("JSON object required")
	}
	if dec.More() {
		return nil, fmt.Errorf("trailing data after JSON object")
	}
	return obj, nil
}

var errTooLarge = fmt.Errorf("request body too large")

// Field accessors over decoded JSON objects, mirroring Python dict access
// with explicit type checks (JSON numbers arrive as json.Number).
func strField(obj map[string]any, key string) (string, bool) {
	v, ok := obj[key].(string)
	return v, ok
}

func boolField(obj map[string]any, key string) (bool, bool) {
	v, ok := obj[key].(bool)
	return v, ok
}

// intField accepts only integral JSON numbers, like Python type checks
// that reject floats for ports and coordinates.
func intField(obj map[string]any, key string) (int64, bool) {
	n, ok := obj[key].(json.Number)
	if !ok {
		return 0, false
	}
	v, err := n.Int64()
	return v, err == nil
}

func listField(obj map[string]any, key string) ([]any, bool) {
	v, ok := obj[key].([]any)
	return v, ok
}

// queryOne mirrors Python Handler.query_one().
func queryOne(r *http.Request, name, fallback string) string {
	values := r.URL.Query()[name]
	if len(values) == 0 {
		return fallback
	}
	return values[0]
}

// streamUpload mirrors Python Backend.stream_upload(): octet-stream body
// with exact Content-Length, published by hardlink without overwriting.
func (a *App) streamUpload(r *http.Request, dest string, limit int64) (int64, error) {
	contentType := strings.ToLower(strings.TrimSpace(strings.SplitN(r.Header.Get("Content-Type"), ";", 2)[0]))
	if contentType != "application/octet-stream" {
		return 0, fmt.Errorf("Upload body must use application/octet-stream")
	}
	if r.ContentLength < 0 {
		return 0, fmt.Errorf("Content-Length is required")
	}
	if r.ContentLength == 0 {
		return 0, fmt.Errorf("empty uploads are not accepted")
	}
	if r.ContentLength > limit {
		return 0, errTooLarge
	}
	parent := filepath.Dir(dest)
	tmp := filepath.Join(parent, ".ffp-webui-upload-"+randomID()+randomID())
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return 0, err
	}
	written, copyErr := io.Copy(f, io.LimitReader(r.Body, r.ContentLength))
	if copyErr == nil && written != r.ContentLength {
		copyErr = fmt.Errorf("incomplete upload body")
	}
	if copyErr == nil {
		copyErr = f.Sync()
	}
	closeErr := f.Close()
	if copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		_ = os.Remove(tmp)
		return 0, copyErr
	}
	if err := os.Link(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		return 0, err
	}
	_ = os.Remove(tmp)
	return written, nil
}

// copyExclusive mirrors Python copy_exclusive(): bounded copy that never
// overwrites an existing destination.
func copyExclusive(src, dest string, limit int64) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	return copyLimitedFile(dest, in, limit, 0600)
}

// humanMode mirrors Python human_mode().
func humanMode(mode os.FileMode) string {
	perm := mode.Perm()
	var b strings.Builder
	switch {
	case mode.IsDir():
		b.WriteByte('d')
	case mode&os.ModeSymlink != 0:
		b.WriteByte('l')
	case mode&os.ModeDevice != 0 && mode&os.ModeCharDevice != 0:
		b.WriteByte('c')
	case mode&os.ModeDevice != 0:
		b.WriteByte('b')
	case mode&os.ModeNamedPipe != 0:
		b.WriteByte('p')
	case mode&os.ModeSocket != 0:
		b.WriteByte('s')
	default:
		b.WriteByte('-')
	}
	const bits = "rwxrwxrwx"
	for i := 0; i < 9; i++ {
		if perm&(1<<uint(8-i)) != 0 {
			b.WriteByte(bits[i])
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

// parseIntStrict parses a decimal integer without float truncation,
// mirroring the Luanti port validation shared by frontend and backend.
func parseIntStrict(s string) (int64, error) {
	if s == "" {
		return 0, fmt.Errorf("empty integer")
	}
	for i, r := range s {
		if r < '0' || r > '9' {
			if !(i == 0 && r == '-') {
				return 0, fmt.Errorf("not an integer: %q", s)
			}
		}
	}
	return strconv.ParseInt(s, 10, 64)
}

// getState returns per-area subsystem state, creating it on first use.
// Area implementations keep their manager/bridge instances here so the
// App struct stays stable while areas land independently.
func (a *App) getState(key string, create func() any) any {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state == nil {
		a.state = map[string]any{}
	}
	if v, ok := a.state[key]; ok {
		return v
	}
	v := create()
	a.state[key] = v
	return v
}
