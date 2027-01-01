# FFP WebUI backend: cron and Tweaks API routes.
# Handler mixin split from the former ffp-webui monolith; behavior is unchanged.
from ffp_webui_common import *  # noqa: F401,F403
from ffp_webui_backend import *  # noqa: F401,F403
from ffp_webui_terminal import TerminalManager, TerminalSession  # noqa: F401


class TweaksRoutes(object):
    def cron_get(self):
        if self.app.demo:
            return write_json(self, 200, {'available': False, 'entries': 0, 'managed': 0, 'note': 'Demo only; crond and persistence are unverified.'})
        crontab = command_path('crontab')
        if not crontab:
            return write_json(self, 200, {'available': False, 'entries': 0, 'managed': 0, 'note': 'crontab was not found.'})
        try:
            output = run_fixed([crontab, '-l'], 5)
            count = len([line for line in output.splitlines() if line.strip() and not line.lstrip().startswith('#')])
            note = 'Read-only count only; arbitrary cron editing is disabled.'
        except Exception:
            count = 0
            note = 'crontab -l failed or no crontab exists; contents are not exposed.'
        return write_json(self, 200, {'available': True, 'entries': count, 'managed': 0, 'note': note})

    def tweaks_cron_paths(self):
        env_stat = os.lstat(TWEAKS_ENV_FILE)
        if not stat.S_ISREG(env_stat.st_mode) or stat.S_ISLNK(env_stat.st_mode) or env_stat.st_size > 65536:
            raise ValueError('Tweaks runtime environment is not a bounded regular file')
        values = {}
        with open(TWEAKS_ENV_FILE, 'r', encoding='utf-8', errors='strict') as handle:
            for line in handle:
                match = re.match(r'^\s*(?:export\s+)?(TWEAKS_CONFDIR|TWEAKS_CONFFILE)\s*=\s*(.*?)\s*;?\s*(?:#.*)?$', line.rstrip('\r\n'))
                if not match:
                    continue
                value = match.group(2).strip()
                if len(value) >= 2 and value[0] == value[-1] and value[0] in ('"', "'"):
                    value = value[1:-1]
                if '$' in value and match.group(1) == 'TWEAKS_CONFFILE':
                    value = value.replace('${TWEAKS_CONFDIR}', values.get('TWEAKS_CONFDIR', ''))
                    value = value.replace('$TWEAKS_CONFDIR', values.get('TWEAKS_CONFDIR', ''))
                if not value or any(ch in value for ch in ('\x00', '\n', '\r', '`', ';', '|', '&')):
                    continue
                values[match.group(1)] = value
        confdir = values.get('TWEAKS_CONFDIR', '').rstrip('/')
        conf_file = values.get('TWEAKS_CONFFILE', '')
        if not confdir.startswith('/') or not conf_file.startswith('/'):
            raise ValueError('Tweaks environment does not define literal TWEAKS_CONFDIR and TWEAKS_CONFFILE paths')
        if '..' in confdir.split('/') or '..' in conf_file.split('/'):
            raise ValueError('Tweaks paths may not contain parent-directory components')
        conf_st = os.lstat(confdir)
        if not stat.S_ISDIR(conf_st.st_mode) or stat.S_ISLNK(conf_st.st_mode):
            raise ValueError('Tweaks configuration root is not a real directory')
        root = os.path.realpath(confdir)
        conf_path = os.path.realpath(conf_file)
        if os.path.commonpath((root, conf_path)) != root:
            raise ValueError('Tweaks config file is outside its discovered root')
        conf_st = os.lstat(conf_file)
        if not stat.S_ISREG(conf_st.st_mode) or stat.S_ISLNK(conf_st.st_mode) or conf_st.st_size > 1048576:
            raise ValueError('Tweaks config file is not a bounded regular file')
        cron_dir = os.path.join(confdir, 'cron.d')
        cron_file = os.path.join(cron_dir, 'Tweaks')
        init_script = os.path.join(confdir, 'init.d', 'Tweaks')
        for path, kind in ((cron_dir, 'dir'), (cron_file, 'file'), (init_script, 'file')):
            if not os.path.lexists(path):
                if path in (cron_dir, cron_file):
                    continue
                raise ValueError('Tweaks cron file or init script is missing')
            st = os.lstat(path)
            if stat.S_ISLNK(st.st_mode):
                raise ValueError('Tweaks cron paths may not be symlinks')
            if kind == 'dir' and not stat.S_ISDIR(st.st_mode):
                raise ValueError('Tweaks cron.d is not a directory')
            if kind == 'file' and not stat.S_ISREG(st.st_mode):
                raise ValueError('Tweaks cron target is not a regular file')
            real = os.path.realpath(path)
            if os.path.commonpath((root, real)) != root:
                raise ValueError('Tweaks cron path escaped its discovered root')
        if not os.access(init_script, os.X_OK):
            raise ValueError('Tweaks init script is not executable')
        return {'root': root, 'confdir': confdir, 'config': conf_file,
                'cron_dir': cron_dir, 'cron_file': cron_file, 'init': init_script}

    def tweaks_cron_get(self):
        if self.app.demo:
            return write_json(self, 200, {'available': False, 'entries': '', 'enabled': False,
                'note': 'Demo režim nečte ani neupravuje konfiguraci Tweaks.'})
        try:
            paths = self.tweaks_cron_paths()
            with open(paths['config'], 'r', encoding='utf-8', errors='replace') as handle:
                config = handle.read(1048577)
            if len(config) > 1048576:
                raise ValueError('Tweaks config file exceeds 1 MiB')
            match = re.search(r'^\s*crond_Enable\s*=\s*([01])\s*(?:#.*)?$', config, re.M)
            if not match:
                raise ValueError('crond_Enable parameter was not found in Tweaks config')
            try:
                with open(paths['cron_file'], 'r', encoding='utf-8', errors='strict') as handle:
                    entries = handle.read(65537)
                if len(entries.encode('utf-8')) > 65536:
                    raise ValueError('Tweaks cron file exceeds 64 KiB')
            except FileNotFoundError:
                entries = ''
            return write_json(self, 200, {'available': True, 'enabled': match.group(1) == '1',
                'entries': entries, 'config_path': paths['config'], 'cron_path': paths['cron_file'],
                'note': 'Používá Tweaks cron.d/Tweaks a crond_Enable; uložené příkazy se spouštějí jako root.'})
        except Exception as exc:
            return write_json(self, 200, {'available': False, 'entries': '', 'enabled': False,
                'note': 'Tweaks cron není bezpečně dostupný: ' + str(exc)[:300]})

    def tweaks_cron_post(self):
        req = self.app.read_json(self, 73728)
        entries, enabled = req.get('entries', ''), req.get('enabled')
        if not isinstance(entries, str) or len(entries.encode('utf-8')) > 65536 or '\x00' in entries or '\r' in entries:
            return self._error(400, 'Cron text musí být nejvýše 64 KiB a bez NUL/CR znaků')
        if not isinstance(enabled, bool):
            return self._error(400, 'enabled must be boolean')
        lines = entries.splitlines()
        if len(lines) > 256 or any(len(line) > 4096 for line in lines):
            return self._error(413, 'Cron plán smí mít nejvýše 256 řádků po 4096 znacích')
        for line in lines:
            stripped = line.strip()
            if not stripped or stripped.startswith('#'):
                continue
            fields = stripped.split(None, 5)
            if stripped.startswith('@'):
                if len(fields) < 2 or fields[0] not in ('@yearly', '@annually', '@monthly', '@weekly', '@daily', '@midnight', '@hourly', '@reboot', '@shutdown'):
                    return self._error(400, 'Neplatná nebo nepodporovaná zkratka cron řádku')
            elif len(fields) < 6:
                return self._error(400, 'Běžný cron řádek musí obsahovat pět časových polí a příkaz')
        phrase = 'APPLY TWEAKS CRON'
        if req.get('confirm') != phrase:
            return self._error(400, 'Explicitní potvrzení APPLY TWEAKS CRON je povinné')
        try:
            paths = self.tweaks_cron_paths()
        except Exception as exc:
            return self._error(503, 'Tweaks cron není dostupný: ' + str(exc)[:300])

        def operate():
            current = self.tweaks_cron_paths()
            if current != paths:
                raise RuntimeError('Tweaks paths changed while the request was queued')
            with open(paths['config'], 'rb') as handle:
                old_config = handle.read(1048577)
            if len(old_config) > 1048576:
                raise RuntimeError('Tweaks config file exceeds 1 MiB')
            config_text = old_config.decode('utf-8', 'replace')
            config_lines = config_text.splitlines()
            result_lines = []
            replaced = False
            for line in config_lines:
                if re.match(r'^\s*crond_Enable\s*=', line):
                    if not replaced:
                        result_lines.append('crond_Enable = ' + ('1' if enabled else '0'))
                        replaced = True
                else:
                    result_lines.append(line)
            if not replaced:
                result_lines.append('crond_Enable = ' + ('1' if enabled else '0'))
            new_config = ('\n'.join(result_lines).rstrip('\n') + '\n').encode('utf-8')
            old_cron = b''
            cron_mode, cron_owner = 0o644, None
            if os.path.exists(paths['cron_file']):
                cron_st = os.lstat(paths['cron_file'])
                if not stat.S_ISREG(cron_st.st_mode) or stat.S_ISLNK(cron_st.st_mode):
                    raise RuntimeError('Tweaks cron file changed type')
                with open(paths['cron_file'], 'rb') as handle:
                    old_cron = handle.read(65537)
                if len(old_cron) > 65536:
                    raise RuntimeError('Tweaks cron file exceeds 64 KiB')
                cron_mode, cron_owner = stat.S_IMODE(cron_st.st_mode), (cron_st.st_uid, cron_st.st_gid)
                self.app.backup(paths['cron_file'], 'tweaks-cron')
            self.app.backup(paths['config'], 'tweaks-config')
            if not os.path.isdir(paths['cron_dir']):
                os.mkdir(paths['cron_dir'], 0o755)
            cron_data = (entries.rstrip('\n') + ('\n' if entries.strip() else '')).encode('utf-8')
            atomic_write(paths['config'], new_config, stat.S_IMODE(os.stat(paths['config']).st_mode),
                         (os.stat(paths['config']).st_uid, os.stat(paths['config']).st_gid))
            atomic_write(paths['cron_file'], cron_data, cron_mode, cron_owner)
            env = fixed_env()
            env.update({'TWEAKS_CONFDIR': paths['confdir'], 'TWEAKS_CONFFILE': paths['config']})
            try:
                output = run_capture_limited([paths['init'], 'command', 'crond', 'Apply'], 60, 65536, env=env)
            except Exception as exc:
                raise RuntimeError('Settings were saved, but Tweaks cron activation failed: ' + str(exc)[:600])
            return 'Tweaks cron saved and activated; enabled=%s, lines=%d.\n%s' % (enabled, len(lines), output.decode('utf-8', 'replace')[-4000:])

        try:
            job = self.app.start_job('apply Tweaks cron settings', operate)
        except Exception as exc:
            return self._error(409, str(exc))
        self.app.audit(self, 'tweaks_cron_apply', paths['cron_file'], 'started')
        req.clear()
        return write_json(self, 202, job)

    def tweaks_get(self):
        if self.app.demo:
            return write_json(self, 200, {'available': False, 'ips': [], 'sockets': [], 'processes': [],
                'note': 'Demo mode does not inspect host processes or network sockets.'})
        sockets = []
        state_names = {'01': 'ESTABLISHED', '02': 'SYN_SENT', '03': 'SYN_RECV', '04': 'FIN_WAIT1',
                       '05': 'FIN_WAIT2', '06': 'TIME_WAIT', '07': 'CLOSE', '08': 'CLOSE_WAIT',
                       '09': 'LAST_ACK', '0A': 'LISTEN', '0B': 'CLOSING'}
        for filename, protocol, ipv6 in (('/proc/net/tcp', 'TCP', False),
                                           ('/proc/net/tcp6', 'TCP6', True),
                                           ('/proc/net/udp', 'UDP', False),
                                           ('/proc/net/udp6', 'UDP6', True)):
            try:
                with open(filename, 'r', encoding='ascii', errors='replace') as handle:
                    next(handle, None)
                    for line in handle:
                        fields = line.split()
                        if len(fields) < 4:
                            continue
                        try:
                            def decode_endpoint(value):
                                address_hex, port_hex = value.split(':', 1)
                                raw = bytes.fromhex(address_hex)
                                if ipv6:
                                    if len(raw) != 16:
                                        return ''
                                    raw = b''.join(raw[index:index + 4][::-1] for index in range(0, 16, 4))
                                else:
                                    if len(raw) != 4:
                                        return ''
                                    raw = raw[::-1]
                                return '%s:%d' % (ipaddress.ip_address(raw), int(port_hex, 16))
                            local = decode_endpoint(fields[1])
                            remote = decode_endpoint(fields[2])
                            if not local:
                                continue
                            state = state_names.get(fields[3].upper(), fields[3].upper()) if protocol.startswith('TCP') else 'UDP'
                            sockets.append({'protocol': protocol, 'local': local, 'remote': remote, 'state': state})
                        except (ValueError, IndexError):
                            continue
                        if len(sockets) >= 500:
                            break
            except OSError:
                continue
        sockets.sort(key=lambda item: (item['protocol'], item['state'] != 'LISTEN', item['local']))
        processes = []
        try:
            for pid in os.listdir('/proc'):
                if not pid.isdigit():
                    continue
                name = ''
                state = ''
                uid = ''
                rss_kb = 0
                try:
                    with open('/proc/' + pid + '/status', 'r', encoding='utf-8', errors='replace') as handle:
                        for line in handle:
                            key, separator, value = line.partition(':')
                            if not separator:
                                continue
                            if key == 'Name':
                                name = value.strip()[:120]
                            elif key == 'State':
                                state = value.strip()[:80]
                            elif key == 'Uid':
                                uid = value.split()[0] if value.split() else ''
                            elif key == 'VmRSS':
                                try:
                                    rss_kb = int(value.split()[0])
                                except (ValueError, IndexError):
                                    pass
                    if name:
                        processes.append({'pid': int(pid), 'name': name, 'state': state, 'uid': uid, 'rss_kb': rss_kb})
                except (OSError, ValueError):
                    continue
        except OSError:
            pass
        processes.sort(key=lambda item: (-item['rss_kb'], item['pid']))
        return write_json(self, 200, {'available': True, 'ips': local_ip_addresses(),
            'sockets': sockets[:200], 'socket_count': len(sockets), 'processes': processes[:100],
            'process_count': len(processes),
            'note': 'Read-only snapshot from /proc. Process command-line arguments are intentionally omitted.'})
