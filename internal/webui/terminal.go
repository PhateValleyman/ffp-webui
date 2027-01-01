package webui

// PTY terminal sessions mirroring Python TerminalSession/TerminalManager
// (ffp-webui lines 820-974) and the terminal_start preparation rules
// (lines 4555-4650). Only the three Python session kinds exist: a local
// NAS shell, an ADB shell and an SSH shell; there is no generic command
// execution route.

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
	"unsafe"
)

// Shared error classes mirroring the Python dispatch mapping:
// ValueError -> 400, OverflowError -> 413, everything else is mapped by
// the individual handler like the Python except clauses do.
var (
	errValueInput    = errors.New("value input")
	errOverflowInput = errors.New("overflow input")
)

func valueInputErrorf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errValueInput, fmt.Sprintf(format, args...))
}

func overflowInputErrorf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errOverflowInput, fmt.Sprintf(format, args...))
}

// firstRunes mirrors Python str(exc)[:n] truncation by characters.
func firstRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// errorText strips the sentinel prefix so messages match Python exactly.
func errorText(err error) string {
	msg := err.Error()
	for _, sentinel := range []error{errValueInput, errOverflowInput} {
		if prefix := sentinel.Error() + ": "; strings.HasPrefix(msg, prefix) {
			return strings.TrimPrefix(msg, prefix)
		}
	}
	return msg
}

// Fixed paths and binary lookup are variables so tests can substitute a
// fake adb/ssh/shell without touching the host filesystem layout.
var (
	terminalCommandPath    = commandPath
	terminalSSHConfigPath  = "/ffp/etc/ssh/ssh_config"
	terminalProcMountsPath = "/proc/mounts"
	ffpRootPath            = "/ffp"
)

// terminalShlexQuote mirrors Python shlex.quote() for the remote shell command
// strings built for ADB and SSH sessions.
var terminalShlexSafePattern = regexp.MustCompile(`^[a-zA-Z0-9_@%+=:,./-]+$`)

func terminalShlexQuote(s string) string {
	if s == "" {
		return "''"
	}
	if terminalShlexSafePattern.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

const (
	terminalMaxOutput   = 262144
	terminalMaxSessions = 6
	terminalIdleLimit   = 1800 * time.Second
	terminalExitedLimit = 120 * time.Second
)

// terminalSession mirrors Python TerminalSession: one PTY master, a
// bounded output buffer addressed by absolute offsets and a context map
// reported back to the file panel.
type terminalSession struct {
	kind       string
	serial     any // string or nil, serialized like Python None
	context    map[string]any
	initialCwd string
	created    time.Time

	mu         sync.Mutex
	lastSeen   time.Time
	baseOffset int64
	buffer     []byte
	master     *os.File
	masterFd   int
	cmd        *exec.Cmd
	exited     chan struct{}
}

type terminalWinsize struct {
	rows, cols, x, y uint16
}

// Linux ioctl numbers for the PTY ioctls; these are asm-generic values
// shared by arm (ARMv5TE target) and the development architectures.
const (
	ioctlTIOCGPTN   = 0x80045430
	ioctlTIOCSPTLCK = 0x40045431
	ioctlTIOCSWINSZ = 0x5414
)

func ioctlPtr(fd uintptr, request uintptr, ptr unsafe.Pointer) error {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, request, uintptr(ptr))
	if errno != 0 {
		return errno
	}
	return nil
}

// openPTY mirrors pty.openpty(): allocate a master/slave pair through
// /dev/ptmx without any external dependency.
func openPTY() (master, slave *os.File, err error) {
	master, err = os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		return nil, nil, err
	}
	var ptn uint32
	if err := ioctlPtr(master.Fd(), ioctlTIOCGPTN, unsafe.Pointer(&ptn)); err != nil {
		master.Close()
		return nil, nil, err
	}
	unlock := int32(0)
	if err := ioctlPtr(master.Fd(), ioctlTIOCSPTLCK, unsafe.Pointer(&unlock)); err != nil {
		master.Close()
		return nil, nil, err
	}
	slave, err = os.OpenFile("/dev/pts/"+strconv.FormatUint(uint64(ptn), 10), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	return master, slave, nil
}

func newTerminalSession(argv []string, env []string, cwd, kind string, serial any, context map[string]any) (*terminalSession, error) {
	if context == nil {
		context = map[string]any{}
	}
	initialCwd := cwd
	if v, ok := context["cwd"].(string); ok {
		initialCwd = v
	}
	master, slave, err := openPTY()
	if err != nil {
		return nil, err
	}
	ws := terminalWinsize{rows: 24, cols: 100}
	_ = ioctlPtr(slave.Fd(), ioctlTIOCSWINSZ, unsafe.Pointer(&ws))
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	cmd.Dir = cwd
	cmd.Env = env
	// New session with the slave as controlling terminal, like Python
	// start_new_session=True plus the PTY slave on stdio.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		master.Close()
		slave.Close()
		return nil, err
	}
	slave.Close()
	// Capture the fd once: os.File.Fd() switches the descriptor back to
	// blocking mode, so it must not be called after SetNonblock.
	masterFd := int(master.Fd())
	if err := syscall.SetNonblock(masterFd, true); err != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		master.Close()
		return nil, err
	}
	now := time.Now()
	s := &terminalSession{
		kind: kind, serial: serial, context: context, initialCwd: initialCwd,
		created: now, lastSeen: now, master: master, masterFd: masterFd, cmd: cmd,
		exited: make(chan struct{}),
	}
	go func() {
		_ = cmd.Wait()
		close(s.exited)
	}()
	return s, nil
}

func (s *terminalSession) running() bool {
	select {
	case <-s.exited:
		return false
	default:
		return true
	}
}

// collect drains whatever the PTY currently offers, keeping only the
// last terminalMaxOutput bytes and advancing baseOffset like Python.
func (s *terminalSession) collect() error {
	buf := make([]byte, 8192)
	for {
		// Raw syscall I/O: os.File.Read would park in the runtime
		// poller despite O_NONBLOCK, while Python collect() polls with
		// select() and never blocks.
		n, err := syscall.Read(s.masterFd, buf)
		if n > 0 {
			s.buffer = append(s.buffer, buf[:n]...)
			if len(s.buffer) > terminalMaxOutput {
				remove := len(s.buffer) - terminalMaxOutput
				s.buffer = append([]byte(nil), s.buffer[remove:]...)
				s.baseOffset += int64(remove)
			}
		}
		if err != nil {
			if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EIO) || errors.Is(err, syscall.EBADF) {
				return nil
			}
			return err
		}
		if n == 0 {
			return nil
		}
	}
}

func (s *terminalSession) currentCwd() string {
	value := s.initialCwd
	if s.kind == "local" && s.cmd.Process != nil {
		if target, err := os.Readlink(fmt.Sprintf("/proc/%d/cwd", s.cmd.Process.Pid)); err == nil {
			realRoot := ffpRootPath
			if resolved, err := filepath.EvalSymlinks(ffpRootPath); err == nil {
				realRoot = resolved
			}
			if target == realRoot {
				value = ffpRootPath
			} else if strings.HasPrefix(target, realRoot+string(os.PathSeparator)) {
				if rel, err := filepath.Rel(realRoot, target); err == nil {
					value = ffpRootPath + "/" + filepath.ToSlash(rel)
				} else {
					value = target
				}
			} else {
				value = target
			}
		}
	}
	return value
}

func (s *terminalSession) read(offset int64) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.collect(); err != nil {
		return nil, err
	}
	s.lastSeen = time.Now()
	end := s.baseOffset + int64(len(s.buffer))
	if offset < s.baseOffset {
		offset = s.baseOffset
	}
	if offset > end {
		offset = end
	}
	data := s.buffer[offset-s.baseOffset:]
	context := make(map[string]any, len(s.context)+1)
	for k, v := range s.context {
		context[k] = v
	}
	context["cwd"] = s.currentCwd()
	return map[string]any{
		"data":        strings.ToValidUTF8(string(data), "�"),
		"offset":      end,
		"base_offset": s.baseOffset,
		"running":     s.running(),
		"kind":        s.kind,
		"serial":      s.serial,
		"context":     context,
	}, nil
}

func (s *terminalSession) write(text string) error {
	if utf8.RuneCountInString(text) > 4096 || strings.ContainsRune(text, '\x00') {
		return valueInputErrorf("Terminal input must be up to 4096 characters and contain no NUL")
	}
	data := []byte(text)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastSeen = time.Now()
	if !s.running() {
		return errors.New("terminal process has exited")
	}
	for len(data) > 0 {
		n, err := syscall.Write(s.masterFd, data)
		if n > 0 {
			data = data[n:]
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return errors.New("terminal input write made no progress")
		}
	}
	return nil
}

func (s *terminalSession) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cmd.Process != nil {
		if err := syscall.Kill(-s.cmd.Process.Pid, syscall.SIGHUP); err != nil {
			_ = s.cmd.Process.Signal(syscall.SIGTERM)
		}
	}
	select {
	case <-s.exited:
	case <-time.After(3 * time.Second):
		if s.cmd.Process != nil {
			_ = syscall.Kill(-s.cmd.Process.Pid, syscall.SIGKILL)
		}
		<-s.exited
	}
	_ = s.master.Close()
}

// terminalManager mirrors Python TerminalManager including its pruning
// rules and six-session cap.
type terminalManager struct {
	mu       sync.Mutex
	sessions map[string]*terminalSession
}

func newTerminalManager() *terminalManager {
	return &terminalManager{sessions: map[string]*terminalSession{}}
}

func (a *App) terminalMgr() *terminalManager {
	return a.getState("terminal", func() any { return newTerminalManager() }).(*terminalManager)
}

func (m *terminalManager) pruneLocked() {
	now := time.Now()
	for sid, session := range m.sessions {
		session.mu.Lock()
		lastSeen := session.lastSeen
		session.mu.Unlock()
		if now.Sub(lastSeen) > terminalIdleLimit ||
			(!session.running() && now.Sub(lastSeen) > terminalExitedLimit) {
			delete(m.sessions, sid)
			session.close()
		}
	}
}

func (m *terminalManager) start(argv []string, env []string, cwd, kind string, serial any, context map[string]any) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked()
	if len(m.sessions) >= terminalMaxSessions {
		return "", errors.New("At most six terminal sessions can be active")
	}
	session, err := newTerminalSession(argv, env, cwd, kind, serial, context)
	if err != nil {
		return "", err
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		session.close()
		return "", err
	}
	sid := hex.EncodeToString(raw[:])
	m.sessions[sid] = session
	return sid, nil
}

func (m *terminalManager) get(sid string) (*terminalSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked()
	session, ok := m.sessions[sid]
	if !ok {
		return nil, valueInputErrorf("Terminal session not found or expired")
	}
	return session, nil
}

func (m *terminalManager) close(sid string) bool {
	m.mu.Lock()
	session, ok := m.sessions[sid]
	if ok {
		delete(m.sessions, sid)
	}
	m.mu.Unlock()
	if ok {
		session.close()
	}
	return ok
}

func (m *terminalManager) closeAll() {
	m.mu.Lock()
	sessions := make([]*terminalSession, 0, len(m.sessions))
	for sid, session := range m.sessions {
		sessions = append(sessions, session)
		delete(m.sessions, sid)
	}
	m.mu.Unlock()
	for _, session := range sessions {
		session.close()
	}
}

// validateSSHRemotePath mirrors Python validate_ssh_remote_path().
func validateSSHRemotePath(value any) (string, error) {
	s, ok := value.(string)
	if !ok || s == "" || len(s) > 2048 || strings.ContainsRune(s, '\x00') || terminalHasControlChars(s) {
		return "", valueInputErrorf("SSH working directory is invalid")
	}
	if path.Clean(s) != s || hasDotDotSegment(s) {
		return "", valueInputErrorf("SSH working directory must be normalized and cannot use parent traversal")
	}
	return s, nil
}

func terminalHasControlChars(s string) bool {
	for _, r := range s {
		if r < 32 || r == 127 {
			return true
		}
	}
	return false
}

func hasDotDotSegment(s string) bool {
	for _, part := range strings.Split(s, "/") {
		if part == ".." {
			return true
		}
	}
	return false
}

// terminalSSHFSmount mirrors one entry of Python parse_sshfs_mounts().
type terminalSSHFSmount struct {
	source     string
	mountpoint string
	manageable bool
	filesystem string
}

var terminalMountFieldEscape = regexp.MustCompile(`\\([0-7]{3})`)

func terminalDecodeMountField(value string) string {
	return terminalMountFieldEscape.ReplaceAllStringFunc(value, func(match string) string {
		n, err := strconv.ParseInt(match[1:], 8, 32)
		if err != nil {
			return match
		}
		return string(rune(n))
	})
}

func terminalParseSSHFSmounts(text, ffpRealRoot string) []terminalSSHFSmount {
	root := filepath.Clean(ffpRealRoot)
	homeRoot := filepath.Join(root, "home")
	var result []terminalSSHFSmount
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 || !strings.HasPrefix(strings.ToLower(fields[2]), "fuse.sshfs") {
			continue
		}
		source := terminalDecodeMountField(fields[0])
		mountpoint := filepath.Clean(terminalDecodeMountField(fields[1]))
		display := mountpoint
		if mountpoint == root {
			display = ffpRootPath
		} else if strings.HasPrefix(mountpoint, root+string(os.PathSeparator)) {
			if rel, err := filepath.Rel(root, mountpoint); err == nil {
				display = ffpRootPath + "/" + filepath.ToSlash(rel)
			}
		}
		result = append(result, terminalSSHFSmount{
			source:     source,
			mountpoint: display,
			manageable: strings.HasPrefix(mountpoint, homeRoot+string(os.PathSeparator)),
			filesystem: fields[2],
		})
	}
	return result
}

func terminalReadSSHFSmounts() []terminalSSHFSmount {
	data, err := os.ReadFile(terminalProcMountsPath)
	if err != nil {
		return nil
	}
	root := ffpRootPath
	if resolved, err := filepath.EvalSymlinks(ffpRootPath); err == nil {
		root = resolved
	}
	return terminalParseSSHFSmounts(string(data), root)
}

// SFTPConnection is the SSH destination derived from a configured rclone
// SFTP remote, mirroring the dict returned by Python
// RcloneBridge.sftp_connection(). The rclone area registers its bridge
// under the "rclone" state key implementing sftpConnectionProvider;
// validation failures must wrap errValueInput so they answer 400 like
// Python ValueError, other errors answer 503.
type SFTPConnection struct {
	Target  string
	Port    int
	KeyFile string
	Root    string
}

type sftpConnectionProvider interface {
	SFTPConnection(name string) (SFTPConnection, error)
}

func (a *App) sftpConnection(name string) (SFTPConnection, error) {
	state := a.getState("rclone", func() any { return nil })
	provider, ok := state.(sftpConnectionProvider)
	if !ok || provider == nil {
		return SFTPConnection{}, valueInputErrorf("Configured rclone remote was not found")
	}
	return provider.SFTPConnection(name)
}
