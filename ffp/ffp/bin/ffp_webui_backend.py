# FFP WebUI backend: application core (config-backed state, jobs, packages).
# Split from the former ffp-webui monolith; behavior is unchanged.
from ffp_webui_common import *  # noqa: F401,F403
from ffp_webui_terminal import TerminalManager, TerminalSession  # noqa: F401
from ffp_webui_rclone import RcloneBridge, normalize_remote_path  # noqa: F401
from ffp_webui_luanti import LuantiManager  # noqa: F401
from ffp_webui_update import GitHubSelfUpdater  # noqa: F401


class Backend(object):
    def __init__(self, cfg):
        self.cfg = cfg
        self.demo = bool(cfg['demo_mode'])
        self.job_lock = threading.Lock()
        self.adb_screen_lock = threading.Lock()
        self.jobs = {}
        self.job_order = []
        self.job_active = False
        self.terminal = TerminalManager()
        self.rclone = RcloneBridge(self, command_path, fixed_env, read_sshfs_mounts)
        self.luanti = LuantiManager(state_root=STATE_ROOT, demo=self.demo, find_binary=command_path)
        self.audit_file = None
        self.self_updater = None
        if not self.demo:
            os.makedirs(STATE_ROOT, mode=0o700, exist_ok=True)
            os.chmod(STATE_ROOT, 0o700)
            os.makedirs(os.path.join(STATE_ROOT, 'backups'), mode=0o700, exist_ok=True)
            audit = os.path.join(STATE_ROOT, 'audit.log')
            fd = os.open(audit, os.O_WRONLY | os.O_CREAT | os.O_APPEND, 0o600)
            self.audit_file = os.fdopen(fd, 'a')
            self.self_updater = GitHubSelfUpdater(WEBUI_VERSION, STATE_ROOT,
                                                  self.cfg['max_package_bytes'])
            self.self_updater.start()

    def audit(self, handler, action, target, result):
        # Submitted values, request bodies, hashes, and credentials never enter the audit log.
        if self.audit_file is None:
            return
        remote = handler.client_address[0] if handler.client_address else '?'
        line = '%s remote=%r action=%r target=%r result=%r\n' % (datetime.utcnow().isoformat() + 'Z', remote, action, target, result)
        self.audit_file.write(line)
        self.audit_file.flush()

    def close(self):
        if self.self_updater is not None:
            self.self_updater.close()
        self.terminal.close_all()
        self.rclone.close()
        if self.audit_file is not None:
            try:
                self.audit_file.flush()
                self.audit_file.close()
            except Exception:
                pass
            self.audit_file = None

    def require_live(self, h):
        if self.demo:
            error(h, 423, 'Demo mode is read-only; changes are disabled.')
            return False
        return True

    def state_path(self, *parts):
        return os.path.join(STATE_ROOT, *parts)

    def secure_path(self, raw, allow_missing=False):
        if not raw or '\x00' in raw or not raw.startswith('/'):
            raise ValueError('absolute path required')
        clean = os.path.normpath(raw)
        allowed_roots = self.cfg.get('allowed_roots', [FILE_MANAGER_ROOT])
        if not any(root == '/' or clean == root or clean.startswith(root.rstrip(os.sep) + os.sep)
                   for root in allowed_roots):
            raise ValueError('outside allowed filesystem root')
        if is_state_path(clean) or is_sensitive(clean):
            raise ValueError('private path')
        # /ffp may itself be a NAS symlink. Preserve that one managed alias, while
        # requiring all descendants and all other paths to be real, non-symlink components.
        if clean == FILE_ROOT or clean.startswith(FILE_ROOT + os.sep):
            real_root = os.path.realpath(FILE_ROOT)
            if clean == FILE_ROOT:
                return real_root
            rel = clean[len(FILE_ROOT):].lstrip(os.sep)
            current = real_root
            parts = rel.split(os.sep)
            boundary = real_root
        else:
            if clean == FILE_MANAGER_ROOT:
                return FILE_MANAGER_ROOT
            current = FILE_MANAGER_ROOT
            parts = clean.lstrip(os.sep).split(os.sep)
            boundary = FILE_MANAGER_ROOT
        for idx, part in enumerate(parts):
            if not part or part in ('.', '..'):
                raise ValueError('invalid path component')
            current = os.path.join(current, part)
            try:
                st = os.lstat(current)
            except OSError:
                if allow_missing and idx == len(parts) - 1:
                    parent = os.path.realpath(os.path.dirname(current))
                    parent_expected = os.path.dirname(current)
                    if parent != parent_expected:
                        raise ValueError('symlink parent not allowed')
                    if is_sensitive(current):
                        raise ValueError('private path')
                    return current
                raise
            if stat.S_ISLNK(st.st_mode):
                raise ValueError('symlink not allowed')
            if idx < len(parts) - 1 and not stat.S_ISDIR(st.st_mode):
                raise ValueError('not a directory')
        real = os.path.realpath(current)
        if real != current or (boundary != FILE_MANAGER_ROOT and real != boundary and
                               not real.startswith(boundary + os.sep)):
            raise ValueError('path resolution escaped its root')
        if is_state_path(real) or is_sensitive(real):
            raise ValueError('private path')
        return real

    def backup(self, path, label):
        st = os.lstat(path)
        if not stat.S_ISREG(st.st_mode) or st.st_size > self.cfg['max_package_bytes']:
            raise ValueError('backup source is not a permitted regular file')
        os.makedirs(self.state_path('backups'), mode=0o700, exist_ok=True)
        base = os.path.basename(path)
        name = '%s-%s-%s-%s' % (label, datetime.utcnow().strftime('%Y%m%dT%H%M%SZ'), uuid.uuid4().hex[:16], base)
        dest = self.state_path('backups', name)
        copy_exclusive(path, dest, self.cfg['max_package_bytes'])
        return dest

    def read_json(self, h, limit):
        length = h.headers.get('Content-Length')
        if length is None:
            raise ValueError('Content-Length is required')
        try:
            n = int(length)
        except Exception:
            raise ValueError('invalid Content-Length')
        if n < 0 or n > limit:
            raise OverflowError('request body too large')
        data = h.rfile.read(n)
        if len(data) != n:
            raise ValueError('incomplete request body')
        obj = json.loads(data.decode('utf-8'))
        if not isinstance(obj, dict):
            raise ValueError('JSON object required')
        return obj

    def stream_upload(self, h, dest, limit):
        content_type = (h.headers.get('Content-Type') or '').split(';', 1)[0].strip().lower()
        if content_type != 'application/octet-stream':
            raise ValueError('Upload body must use application/octet-stream')
        length = h.headers.get('Content-Length')
        if length is None:
            raise ValueError('Content-Length is required')
        try:
            n = int(length)
        except Exception:
            raise ValueError('invalid Content-Length')
        if n <= 0:
            raise ValueError('empty uploads are not accepted')
        if n > limit:
            raise OverflowError('upload exceeds configured size limit')
        parent = os.path.dirname(dest)
        temp = os.path.join(parent, '.ffp-webui-upload-' + uuid.uuid4().hex)
        fd = os.open(temp, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        out = os.fdopen(fd, 'wb')
        remaining = n
        try:
            while remaining:
                chunk = h.rfile.read(min(65536, remaining))
                if not chunk:
                    raise ValueError('incomplete upload body')
                out.write(chunk)
                remaining -= len(chunk)
            out.flush()
            os.fsync(out.fileno())
            out.close()
            # A same-directory hardlink publishes the complete file without overwriting an existing target.
            os.link(temp, dest)
            try:
                os.unlink(temp)
            except OSError:
                pass
            return n
        except Exception:
            try:
                out.close()
            except Exception:
                pass
            try:
                os.unlink(temp)
            except OSError:
                pass
            raise

    def packages(self):
        installed = []
        funpkg = command_path('funpkg')
        inventory_error = ''
        if not funpkg:
            inventory_error = 'funpkg is unavailable'
        else:
            try:
                out = run_fixed([funpkg, '-q', '.'], 20)
                installed = [line.strip() for line in out.splitlines() if line.strip()]
            except Exception as exc:
                inventory_error = 'funpkg -q . failed: ' + str(exc)[:300]
        archives = []
        roots = list(self.cfg['package_roots']) + [self.state_path('packages')]
        for root in roots:
            try:
                entries = os.listdir(root)
            except OSError:
                continue
            for name in entries:
                low = name.lower()
                if not allowed_name(name) or not (low.endswith('.txz') or low.endswith('.tgz')):
                    continue
                path = os.path.join(root, name)
                try:
                    st = os.lstat(path)
                    if not stat.S_ISREG(st.st_mode) or st.st_size > self.cfg['max_package_bytes']:
                        continue
                    digest = sha256_file(path)
                except Exception:
                    continue
                src = 'staging WebUI' if path.startswith(self.state_path('packages') + os.sep) else 'NAS package store'
                archives.append({'name': name, 'path': path, 'size': st.st_size, 'sha256': digest, 'source': src})
        archives.sort(key=lambda x: x['name'].lower())
        return {'manager': funpkg or 'unavailable', 'inventory_source': 'funpkg -q .',
                'inventory_status': 'error' if inventory_error else 'ok', 'inventory_error': inventory_error,
                'installed': installed, 'archives': archives,
                'note': 'A matching SHA-256 confirms file equality only, not package trust or device compatibility.'}

    def package_path(self, raw):
        if not raw or not os.path.isabs(raw):
            raise ValueError('absolute package path required')
        clean = os.path.normpath(raw)
        for root in list(self.cfg['package_roots']) + [self.state_path('packages')]:
            root_real = os.path.realpath(root)
            if clean != root and not clean.startswith(root.rstrip('/') + '/'):
                continue
            if not (clean.lower().endswith('.txz') or clean.lower().endswith('.tgz')):
                break
            st = os.lstat(clean)
            if not stat.S_ISREG(st.st_mode) or st.st_size <= 0 or st.st_size > self.cfg['max_package_bytes']:
                raise ValueError('invalid package file')
            real = os.path.realpath(clean)
            if real != root_real and not real.startswith(root_real.rstrip('/') + '/'):
                raise ValueError('package outside configured root')
            return real
        raise ValueError('package path outside configured roots')

    def start_job(self, kind, fn):
        with self.job_lock:
            if self.job_active:
                raise RuntimeError('another administrative job is running')
            self.job_active = True
            jid = uuid.uuid4().hex[:24]
            job = {'id': jid, 'kind': kind, 'state': 'running', 'started_at': datetime.utcnow().isoformat() + 'Z'}
            self.jobs[jid] = job
            self.job_order.append(jid)
            while len(self.job_order) > 40:
                old = self.job_order.pop(0)
                if old != jid:
                    self.jobs.pop(old, None)
        def worker():
            try:
                out = fn()
                state = 'completed'
                err = None
            except Exception as exc:
                out = ''
                state = 'failed'
                err = str(exc)[:1200]
            with self.job_lock:
                current = self.jobs.get(jid, job)
                current['ended_at'] = datetime.utcnow().isoformat() + 'Z'
                current['state'] = state
                if out:
                    current['output'] = out[-65536:]
                if err:
                    current['error'] = err
                self.jobs[jid] = current
                self.job_active = False
        thread = threading.Thread(target=worker)
        thread.daemon = True
        thread.start()
        return job


class PinnedHTTPSConnection(HTTPSConnection):
    def __init__(self, host, port, ip, timeout):
        HTTPSConnection.__init__(self, host, port=port, timeout=timeout)
        self.pinned_ip = ip
    def connect(self):
        sock = socket.create_connection((self.pinned_ip, self.port), self.timeout)
        context = ssl.create_default_context()
        self.sock = context.wrap_socket(sock, server_hostname=self.host)


def public_ip(address):
    ip = ipaddress.ip_address(address)
    if ip.is_private or ip.is_loopback or ip.is_link_local or ip.is_multicast or ip.is_reserved or ip.is_unspecified:
        return False
    if isinstance(ip, ipaddress.IPv4Address):
        # Also deny shared, documentation, benchmarking and future-use IPv4 ranges.
        for network in ('100.64.0.0/10', '192.0.0.0/24', '192.0.2.0/24', '198.18.0.0/15',
                        '198.51.100.0/24', '203.0.113.0/24', '240.0.0.0/4'):
            if ip in ipaddress.ip_network(network):
                return False
    return True


def resolve_public(host):
    try:
        infos = socket.getaddrinfo(host, 443, 0, socket.SOCK_STREAM)
    except Exception:
        raise ValueError('host could not be resolved')
    addresses = []
    for info in infos:
        address = info[4][0].split('%')[0]
        try:
            if not public_ip(address):
                raise ValueError('private or reserved network destinations are forbidden')
        except (socket.error, ValueError) as exc:
            if isinstance(exc, ValueError):
                raise
            raise ValueError('invalid DNS address')
        if address not in addresses:
            addresses.append(address)
    if not addresses:
        raise ValueError('host has no public address')
    return addresses


def sha256_file(path):
    h = hashlib.sha256()
    f = open(path, 'rb')
    try:
        while True:
            b = f.read(65536)
            if not b:
                break
            h.update(b)
    finally:
        f.close()
    return h.hexdigest()


def md5_file(path):
    digest = hashlib.md5()
    with open(path, 'rb') as handle:
        while True:
            chunk = handle.read(65536)
            if not chunk:
                break
            digest.update(chunk)
    return digest.hexdigest()


def copy_exclusive(src, dest, limit):
    source = open(src, 'rb') if isinstance(src, str) else src
    own = isinstance(src, str)
    fd = os.open(dest, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    out = os.fdopen(fd, 'wb')
    total = 0
    try:
        while True:
            data = source.read(65536)
            if not data:
                break
            total += len(data)
            if total > limit:
                raise ValueError('file exceeds configured limit')
            out.write(data)
        out.flush()
        os.fsync(out.fileno())
    except Exception:
        out.close()
        try:
            os.unlink(dest)
        except OSError:
            pass
        raise
    out.close()
    if own:
        source.close()


def atomic_write(path, data, mode, owner=None):
    temp = path + '.save-' + uuid.uuid4().hex
    fd = os.open(temp, os.O_WRONLY | os.O_CREAT | os.O_EXCL, mode & 0o777)
    try:
        if owner is not None:
            os.fchown(fd, owner[0], owner[1])
        os.fchmod(fd, mode & 0o777)
        f = os.fdopen(fd, 'wb')
        fd = None
        with f:
            f.write(data)
            f.flush()
            os.fsync(f.fileno())
        os.rename(temp, path)
    except Exception:
        if fd is not None:
            try:
                os.close(fd)
            except OSError:
                pass
        try:
            os.unlink(temp)
        except OSError:
            pass
        raise


