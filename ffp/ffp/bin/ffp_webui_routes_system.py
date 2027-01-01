# FFP WebUI backend: system, services and environment API routes.
# Handler mixin split from the former ffp-webui monolith; behavior is unchanged.
from ffp_webui_common import *  # noqa: F401,F403
from ffp_webui_backend import *  # noqa: F401,F403
from ffp_webui_terminal import TerminalManager, TerminalSession  # noqa: F401


class SystemRoutes(object):
    def system_info(self):
        if self.app.demo:
            return write_json(self, 200, {'hostname': 'NSA320 (demo)', 'kernel': 'not verified', 'arch': 'ARMv5TE profile (not verified)', 'uptime': 'demo', 'memory': {'total': 'not verified', 'free': '—'}, 'storage': [{'path': '/ffp', 'total': '—', 'used': '—', 'free': '—'}], 'ips': ['192.168.1.20 (requested, unverified)'], 'demo': True})
        data = {'hostname': '', 'kernel': '', 'arch': '', 'uptime': '', 'memory': {}, 'storage': [], 'ips': [], 'demo': False}
        try:
            data['hostname'] = socket.gethostname()
        except Exception:
            pass
        for path, key in (('/proc/version', 'kernel'),):
            try:
                data[key] = open(path, 'r').read().strip()
            except Exception:
                pass
        try:
            for line in open('/proc/cpuinfo', 'r'):
                if ':' in line and line.lower().startswith(('model name', 'processor', 'cpu architecture')):
                    data['arch'] = line.split(':', 1)[1].strip()
                    break
        except Exception:
            pass
        try:
            seconds = float(open('/proc/uptime', 'r').read().split()[0])
            data['uptime'] = time.strftime('%d days %H:%M:%S', time.gmtime(seconds))
        except Exception:
            pass
        try:
            for line in open('/proc/meminfo', 'r'):
                bits = line.split()
                if len(bits) >= 3 and bits[0].endswith(':'):
                    data['memory'][bits[0][:-1]] = bits[1] + ' ' + bits[2]
        except Exception:
            pass
        data['ips'] = local_ip_addresses()
        for disk in ('/', '/ffp'):
            try:
                st = os.statvfs(disk)
                total = st.f_blocks * st.f_frsize
                free = st.f_bavail * st.f_frsize
                data['storage'].append({'path': disk, 'total': str(total), 'used': str(total - free), 'free': str(free)})
            except Exception:
                pass
        return write_json(self, 200, data)

    def services(self):
        if self.app.demo:
            return write_json(self, 200, [{'name': 'sshd.sh', 'enabled': True, 'status': 'unknown (demo)', 'script': '/ffp/start/sshd.sh'}, {'name': 'lighttpd.sh', 'enabled': False, 'status': 'unknown (demo)', 'script': '/ffp/start/lighttpd.sh'}])
        out = ''
        ps = command_path('ps')
        if ps:
            try:
                out = run_fixed([ps], 3).lower()
            except Exception:
                pass
        result = []
        try:
            names = os.listdir('/ffp/start')
        except Exception:
            names = []
        for name in sorted(names):
            if not name.endswith('.sh') or name == 'ffp-webui.sh' or not allowed_name(name):
                continue
            path = '/ffp/start/' + name
            try:
                st = os.lstat(path)
                if not stat.S_ISREG(st.st_mode):
                    continue
            except Exception:
                continue
            enabled = bool(st.st_mode & 0o111)
            base = name[:-3].lower()
            running = ('/' + base in out) or (' ' + base + ' ' in out)
            status = 'running' if running else ('not detected' if enabled else 'disabled')
            result.append({'name': name, 'enabled': enabled, 'status': status, 'script': path})
        return write_json(self, 200, result)

    def service_action(self):
        if not self.app.require_live(self):
            return
        req = self.app.read_json(self, 4096)
        name, action = req.get('name', ''), req.get('action', '')
        if not allowed_name(name) or not name.endswith('.sh') or name == 'ffp-webui.sh':
            return self._error(400, 'Invalid or protected service script')
        path = '/ffp/start/' + name
        try:
            st = os.lstat(path)
            if not stat.S_ISREG(st.st_mode):
                raise ValueError()
        except Exception:
            return self._error(404, 'Service script not found')
        confirm_action = 'stop' if action == 'kill' else action
        if action in ('start', 'stop', 'kill', 'restart'):
            phrase = ('STOP' if action == 'kill' else action.upper()) + ' ' + name
            if req.get('confirm') != phrase:
                return self._error(400, 'Exact service confirmation required')
            try:
                output = run_fixed(['/bin/sh', path, confirm_action], self.app.cfg['operation_timeout_seconds'])
            except Exception:
                self.app.audit(self, 'service_' + confirm_action, name, 'failed')
                return self._error(502, 'Service script failed')
            self.app.audit(self, 'service_' + confirm_action, name, 'ok')
            return write_json(self, 200, {'ok': 'true', 'output': output})
        if action in ('autostart-on', 'autostart-off'):
            mode = stat.S_IMODE(st.st_mode)
            mode = (mode | 0o111) if action == 'autostart-on' else (mode & ~0o111)
            os.chmod(path, mode)
            self.app.audit(self, action, name, 'ok')
            return write_json(self, 200, {'ok': 'true'})
        return self._error(400, 'Allowed actions: start, stop, kill, restart, autostart-on/off')

    def service_manage(self):
        req = self.app.read_json(self, 73728)
        action, name = req.get('action', ''), req.get('name', '')
        if action not in ('create', 'save', 'delete'):
            return self._error(400, 'Allowed service changes: create, save, delete')
        if not isinstance(name, str) or not allowed_name(name) or not name.endswith('.sh') or name == 'ffp-webui.sh':
            return self._error(400, 'Service names must be non-protected *.sh basenames')
        start_dir = '/ffp/start'
        try:
            root_st = os.lstat(start_dir)
            if not stat.S_ISDIR(root_st.st_mode) or stat.S_ISLNK(root_st.st_mode):
                return self._error(503, '/ffp/start is not a regular directory')
        except OSError:
            return self._error(503, '/ffp/start is unavailable')
        path = os.path.join(start_dir, name)
        exists = os.path.lexists(path)
        if action == 'create' and exists:
            return self._error(409, 'A service with this name already exists')
        if action in ('save', 'delete'):
            try:
                old_st = os.lstat(path)
                if not stat.S_ISREG(old_st.st_mode) or stat.S_ISLNK(old_st.st_mode):
                    return self._error(400, 'Only an existing regular service script can be edited or deleted')
            except OSError:
                return self._error(404, 'Service script not found')
        phrase = {'create': 'CREATE SERVICE ', 'save': 'SAVE SERVICE ', 'delete': 'DELETE SERVICE '}[action] + name
        if req.get('confirm') != phrase:
            return self._error(400, 'Exact service-file confirmation required')
        if action == 'delete':
            try:
                self.app.backup(path, 'service-deleted')
                os.unlink(path)
                self.app.audit(self, 'service_delete', path, 'ok')
                return write_json(self, 200, {'ok': True, 'deleted': name})
            except Exception as exc:
                return self._error(502, 'Service script could not be backed up and deleted: ' + str(exc)[:300])
        content = req.get('content', '')
        enabled = req.get('enabled', True)
        if not isinstance(content, str) or len(content.encode('utf-8')) > 65536 or '\x00' in content:
            return self._error(400, 'Service script must be UTF-8 text no longer than 64 KiB and contain no NUL bytes')
        if not isinstance(enabled, bool):
            return self._error(400, 'enabled must be boolean')
        try:
            if action == 'save':
                self.app.backup(path, 'service-edited')
                old_st = os.lstat(path)
                mode = stat.S_IMODE(old_st.st_mode)
                uid_gid = (old_st.st_uid, old_st.st_gid)
            else:
                mode, uid_gid = 0o755, None
            if enabled:
                mode |= 0o111
            else:
                mode &= ~0o111
            atomic_write(path, content.encode('utf-8'), mode, uid_gid)
            self.app.audit(self, 'service_' + action, path, 'ok')
            return write_json(self, 200, {'ok': True, 'path': path,
                'enabled': enabled, 'note': 'Saved only; the script was not executed.'})
        except Exception as exc:
            return self._error(502, 'Service script could not be saved: ' + str(exc)[:300])

    def env_values(self):
        values = {}
        try:
            f = open(ENV_FILE, 'r')
        except IOError:
            return values
        try:
            for line in f:
                line = line.rstrip('\r\n')
                if not line or line.startswith('#') or '=' not in line:
                    continue
                key, value = line.split('=', 1)
                if env_key_allowed(key):
                    values[key] = value
        finally:
            f.close()
        return values

    def env_get(self):
        if self.app.demo:
            return write_json(self, 200, {'scope': 'Demo mode; target environment is not read.', 'entries': []})
        values = self.app.env_values()
        reveal = parse_qs(urlsplit(self.path).query).get('reveal', [''])[0] == '1'
        entries = []
        for key in sorted(values):
            entry = {'key': key, 'masked': not reveal}
            if reveal:
                entry['value'] = values[key]
            entries.append(entry)
        return write_json(self, 200, {'scope': 'FFP WebUI and its child processes only; not global system environment', 'entries': entries})

    def env_login_get(self):
        if self.app.demo:
            return write_json(self, 200, {'available': False, 'entries': [],
                'note': 'Demo režim nespouští root login shell.'})
        bash, python = '/ffp/bin/bash', '/ffp/opt/python-3.13-static/bin/python3.13'
        if not (os.path.isfile(bash) and os.access(bash, os.X_OK) and
                os.path.isfile(python) and os.access(python, os.X_OK)):
            return write_json(self, 200, {'available': False, 'entries': [],
                'note': 'Ověřený /ffp/bin/bash nebo /ffp/opt/python-3.13-static/bin/python3.13 není dostupný.'})
        env = fixed_env()
        env.update({'USER': 'root', 'LOGNAME': 'root', 'SHELL': bash, 'PWD': ROOT_HOME})
        collector = "import os,sys;sys.stdout.buffer.write(b'\\0'.join(k.encode('utf-8','surrogateescape')+b'='+v.encode('utf-8','surrogateescape') for k,v in os.environ.items())+b'\\0')"
        command = 'exec ' + shlex.quote(python) + ' -c ' + shlex.quote(collector)
        try:
            raw = run_capture_limited([bash, '-l', '-c', command], 8, 1 << 20,
                                      env=env, discard_stderr=True)
        except Exception as exc:
            return write_json(self, 200, {'available': False, 'entries': [],
                'note': 'Root login shell se nedokončil: ' + str(exc)[:300]})
        values = {}
        for item in raw.split(b'\0'):
            if b'=' not in item:
                continue
            key, value = item.split(b'=', 1)
            name = key.decode('utf-8', 'replace')
            if ENV_KEY_RE.match(name):
                values[name] = value.decode('utf-8', 'replace')
        reveal = parse_qs(urlsplit(self.path).query).get('reveal', [''])[0] == '1'
        secret_key = re.compile(r'(PASS|SECRET|TOKEN|KEY|CREDENTIAL|COOKIE|AUTH)', re.I)
        entries = []
        for key in sorted(values):
            sensitive = bool(secret_key.search(key))
            entry = {'key': key, 'masked': sensitive and not reveal}
            if not sensitive or reveal:
                entry['value'] = values[key]
            entries.append(entry)
        return write_json(self, 200, {'available': True, 'entries': entries,
            'scope': 'Výstup /ffp/bin/bash -l po načtení root login profilu; profily se spustí jako při přihlášení.',
            'note': 'Login shell dostane limit 8 sekund a nejvýše 1 MiB výstupu. Citlivé názvy proměnných jsou ve výchozím stavu skryté.'})

    def env_profiles(self):
        if self.app.demo:
            entries = [{'path': path, 'exists': False, 'editable': False, 'status': 'demo'}
                       for path in PROFILE_FIXED_PATHS]
            return write_json(self, 200, {'home': ROOT_HOME, 'files': entries,
                                         'note': 'Demo mode does not read target profile files.'})
        entries = []

        def describe(path, may_create=False):
            item = {'path': path, 'exists': False, 'editable': False, 'status': 'missing'}
            try:
                resolved = self.app.secure_path(path, True)
                st = os.lstat(resolved)
                if stat.S_ISREG(st.st_mode) and not stat.S_ISLNK(st.st_mode):
                    item.update({'exists': True, 'editable': is_text_editable_path(path),
                                 'status': 'ready', 'size': st.st_size,
                                 'mode': human_mode(st.st_mode)})
                else:
                    item.update({'exists': True, 'status': 'not a regular file'})
            except FileNotFoundError:
                item['editable'] = may_create and environment_profile_parent_exists(self.app, path)
                if may_create and not item['editable']:
                    item['status'] = 'parent directory unavailable'
            except Exception:
                item['status'] = 'unavailable or symlinked'
            return item

        for path in PROFILE_FIXED_PATHS:
            entries.append(describe(path, True))
        try:
            profile_dir = self.app.secure_path(PROFILE_DIR)
            for name in sorted(os.listdir(profile_dir)):
                if name.endswith('.sh') and allowed_name(name):
                    entries.append(describe(PROFILE_DIR + '/' + name, False))
        except Exception:
            pass
        return write_json(self, 200, {'home': ROOT_HOME, 'files': entries,
                                     'note': 'Raw shell text is shown on edit; scripts are not evaluated to extract variables.'})

    def env_post(self):
        if not self.app.require_live(self):
            return
        req = self.app.read_json(self, 16384)
        action, key, value = req.get('action', ''), req.get('key', ''), req.get('value', '')
        if action == 'backup':
            try:
                backup = self.app.backup(ENV_FILE, 'environment')
            except IOError as exc:
                if not os.path.exists(ENV_FILE):
                    return self._error(400, 'Environment file does not exist to back up')
                return self._error(502, 'Environment backup failed')
            self.app.audit(self, 'env_backup', 'environment', 'ok')
            return write_json(self, 200, {'backup': backup})
        if not env_key_allowed(key):
            return self._error(400, 'Only FFP_* and LANG/LC_ALL/TZ keys are allowed')
        if not isinstance(value, str) or len(value.encode('utf-8')) > 4096 or any(ch in value for ch in ('\r', '\n', '\x00')):
            return self._error(400, 'Value is too long or contains forbidden characters')
        values = self.app.env_values()
        if action == 'delete':
            if req.get('confirm') != 'DELETE ' + key:
                return self._error(400, 'Exact DELETE confirmation required')
            values.pop(key, None)
        elif action == 'set':
            values[key] = value
        else:
            return self._error(400, 'Allowed actions are set, delete, and backup')
        if os.path.exists(ENV_FILE):
            try:
                self.app.backup(ENV_FILE, 'environment')
            except Exception:
                return self._error(502, 'Backup failed; environment was not changed')
        lines = []
        for k in sorted(values):
            if not env_key_allowed(k) or any(ch in values[k] for ch in ('\r', '\n', '\x00')):
                return self._error(400, 'Invalid environment entry')
            lines.append(k + '=' + values[k] + '\n')
        os.makedirs(os.path.dirname(ENV_FILE), mode=0o700, exist_ok=True)
        atomic_write(ENV_FILE, ''.join(lines).encode('utf-8'), 0o600)
        self.app.audit(self, 'env_' + action, key, 'ok')
        return write_json(self, 200, {'ok': 'true', 'reload': 'Restart WebUI to load the new value.'})
