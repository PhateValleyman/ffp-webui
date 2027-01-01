# FFP WebUI backend: PTY terminal sessions.
# Split from the former ffp-webui monolith; behavior is unchanged.
from ffp_webui_common import *  # noqa: F401,F403
from ffp_webui_common import fixed_env  # noqa: F401


class TerminalSession(object):
    MAX_OUTPUT = 262144

    def __init__(self, argv, env, cwd, kind, serial=None, context=None):
        self.kind = kind
        self.serial = serial
        self.context = dict(context or {})
        self.initial_cwd = self.context.get('cwd', cwd)
        self.created = time.time()
        self.last_seen = self.created
        self.base_offset = 0
        self.buffer = bytearray()
        self.lock = threading.Lock()
        master, slave = pty.openpty()
        try:
            fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack('HHHH', 24, 100, 0, 0))
            self.proc = subprocess.Popen(argv, stdin=slave, stdout=slave, stderr=slave,
                                         cwd=cwd, env=env, close_fds=True, start_new_session=True)
        except Exception:
            os.close(master)
            os.close(slave)
            raise
        os.close(slave)
        os.set_blocking(master, False)
        self.master = master

    def collect(self):
        while True:
            try:
                ready = select.select([self.master], [], [], 0)[0]
                if not ready:
                    break
                chunk = os.read(self.master, 8192)
                if not chunk:
                    break
                self.buffer.extend(chunk)
                if len(self.buffer) > self.MAX_OUTPUT:
                    remove = len(self.buffer) - self.MAX_OUTPUT
                    del self.buffer[:remove]
                    self.base_offset += remove
            except (OSError, ValueError) as exc:
                if isinstance(exc, OSError) and exc.errno in (errno.EIO, errno.EBADF):
                    break
                raise

    def read(self, offset):
        with self.lock:
            self.collect()
            self.last_seen = time.time()
            offset = max(self.base_offset, min(int(offset), self.base_offset + len(self.buffer)))
            start = offset - self.base_offset
            data = bytes(self.buffer[start:])
            context = dict(self.context)
            context['cwd'] = self.current_cwd()
            return {'data': data.decode('utf-8', 'replace'),
                    'offset': self.base_offset + len(self.buffer),
                    'base_offset': self.base_offset,
                    'running': self.proc.poll() is None,
                    'kind': self.kind, 'serial': self.serial, 'context': context}

    def current_cwd(self):
        value = self.initial_cwd
        if self.kind == 'local':
            try:
                value = os.readlink('/proc/%d/cwd' % self.proc.pid)
                real_root = os.path.realpath('/ffp')
                if value == real_root:
                    value = '/ffp'
                elif value.startswith(real_root + os.sep):
                    value = '/ffp/' + os.path.relpath(value, real_root)
            except Exception:
                pass
        return value

    def write(self, text):
        if not isinstance(text, str) or len(text) > 4096 or '\x00' in text:
            raise ValueError('Terminal input must be up to 4096 characters and contain no NUL')
        data = text.encode('utf-8')
        with self.lock:
            self.last_seen = time.time()
            if self.proc.poll() is not None:
                raise RuntimeError('terminal process has exited')
            view = memoryview(data)
            while view:
                written = os.write(self.master, view)
                view = view[written:]

    def close(self):
        with self.lock:
            try:
                os.killpg(self.proc.pid, signal.SIGHUP)
            except OSError:
                try:
                    self.proc.terminate()
                except OSError:
                    pass
            try:
                self.proc.wait(timeout=3)
            except subprocess.TimeoutExpired:
                try:
                    os.killpg(self.proc.pid, signal.SIGKILL)
                except OSError:
                    pass
                self.proc.wait()
            try:
                os.close(self.master)
            except OSError:
                pass


class TerminalManager(object):
    def __init__(self):
        self.lock = threading.Lock()
        self.sessions = {}

    def _prune(self):
        expired = [sid for sid, session in self.sessions.items()
                   if time.time() - session.last_seen > 1800 or
                   (session.proc.poll() is not None and time.time() - session.last_seen > 120)]
        for sid in expired:
            session = self.sessions.pop(sid)
            session.close()

    def start(self, argv, env, cwd, kind, serial=None, context=None):
        with self.lock:
            self._prune()
            if len(self.sessions) >= 6:
                raise RuntimeError('At most six terminal sessions can be active')
            session = TerminalSession(argv, env, cwd, kind, serial, context)
            sid = uuid.uuid4().hex
            self.sessions[sid] = session
            return sid

    def get(self, sid):
        with self.lock:
            self._prune()
            session = self.sessions.get(sid)
            if session is None:
                raise ValueError('Terminal session not found or expired')
            return session

    def close(self, sid):
        with self.lock:
            session = self.sessions.pop(sid, None)
        if session is not None:
            session.close()
        return session is not None
    def close_all(self):
        with self.lock:
            sessions = list(self.sessions.values())
            self.sessions.clear()
        for session in sessions:
            session.close()


