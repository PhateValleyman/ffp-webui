# FFP WebUI backend: SSH, SSHFS, user account and power API routes.
# Handler mixin split from the former ffp-webui monolith; behavior is unchanged.
from ffp_webui_common import *  # noqa: F401,F403
from ffp_webui_backend import *  # noqa: F401,F403
from ffp_webui_terminal import TerminalManager, TerminalSession  # noqa: F401


class AccountRoutes(object):
    def sshfs_files(self):
        q = parse_qs(urlsplit(self.path).query, keep_blank_values=True)
        mountpoint = q.get('mountpoint', [''])[0]
        raw = q.get('path', [mountpoint])[0]
        if self.app.demo:
            return self._error(404, 'No active SSHFS mount is available in demo mode')
        mounts = [mount for mount in read_sshfs_mounts()
                  if mount.get('manageable') and mount.get('mountpoint') == mountpoint]
        if not mounts or not (raw == mountpoint or raw.startswith(mountpoint.rstrip('/') + '/')):
            return self._error(404, 'SSHFS mount is no longer active or path is outside the mount')
        try:
            base = self.app.secure_path(mountpoint)
            path = self.app.secure_path(raw)
            if path != base and not path.startswith(base.rstrip(os.sep) + os.sep):
                return self._error(400, 'Path is outside the selected SSHFS mount')
            if not os.path.isdir(path):
                return self._error(404, 'SSHFS directory not found')
            names = os.listdir(path)
        except Exception:
            return self._error(400, 'SSHFS directory is unavailable')
        logical = os.path.normpath(raw)
        entries = []
        for name in names:
            if name.startswith('.ffp-webui-upload-') or name.startswith('.ffp-webui-sshd-check-'):
                continue
            child = os.path.join(path, name)
            logical_child = os.path.join(logical, name)
            if is_sensitive(logical_child) or is_sensitive(child) or is_state_path(child):
                continue
            try:
                st = os.lstat(child)
            except OSError:
                continue
            symlink = stat.S_ISLNK(st.st_mode)
            directory = stat.S_ISDIR(st.st_mode) and not symlink
            regular = stat.S_ISREG(st.st_mode) and not symlink
            try:
                modified = datetime.utcfromtimestamp(st.st_mtime).isoformat() + 'Z'
            except Exception:
                modified = ''
            entries.append({'name': name, 'path': logical_child, 'directory': directory,
                            'regular': regular, 'symlink': symlink, 'size': st.st_size,
                            'modified': modified, 'mode': human_mode(st.st_mode),
                            'editable': False})
        entries.sort(key=lambda item: (not item['directory'], item['name'].lower()))
        parent = '' if logical == mountpoint else os.path.dirname(logical)
        return write_json(self, 200, {'mountpoint': mountpoint, 'path': logical,
                                      'parent': parent, 'entries': entries})

    def ssh_info(self):
        if self.app.demo:
            return write_json(self, 200, {'demo': True, 'ssh_available': False, 'sshd_available': False,
                'sshd_service_available': False, 'sshfs_available': False,
                'fusermount_available': False, 'config_path': '',
                'client_config_path': '', 'sshd_settings': [], 'sshfs_mounts': [],
                'mode': 'demo read-only', 'note': 'Demo mode; target SSH settings and mounts are not read.'})
        def regular(path):
            try:
                return stat.S_ISREG(os.lstat(path).st_mode)
            except Exception:
                return False
        config = SSHD_CONFIG_PATH if regular(SSHD_CONFIG_PATH) else ''
        client_config = SSH_CONFIG_PATH if regular(SSH_CONFIG_PATH) else ''
        settings = []
        visible = set(('PORT', 'LISTENADDRESS', 'PERMITROOTLOGIN', 'PASSWORDAUTHENTICATION',
                       'PUBKEYAUTHENTICATION', 'KBDINTERACTIVEAUTHENTICATION',
                       'CHALLENGERESPONSEAUTHENTICATION', 'AUTHORIZEDKEYSFILE', 'PROTOCOL', 'SUBSYSTEM'))
        if config:
            try:
                with open(config, 'r') as f:
                    for line in f:
                        text = line.split('#', 1)[0].strip()
                        parts = text.split()
                        if len(parts) > 1 and parts[0].upper() in visible:
                            settings.append({'name': parts[0], 'value': ' '.join(parts[1:])})
            except Exception:
                settings = []
        return write_json(self, 200, {
            'demo': False,
            'ssh_available': bool(command_path('ssh')),
            'sshd_available': os.path.isfile(SSHD_BINARY) and os.access(SSHD_BINARY, os.X_OK),
            'sshd_service_available': regular('/ffp/start/sshd.sh'),
            'sshfs_available': os.path.isfile(SSHFS_BINARY) and os.access(SSHFS_BINARY, os.X_OK),
            'fusermount_available': os.path.isfile(FUSERMOUNT_BINARY) and os.access(FUSERMOUNT_BINARY, os.X_OK),
            'config_path': config, 'client_config_path': client_config, 'sshd_settings': settings,
            'sshfs_mounts': read_sshfs_mounts(), 'mode': 'target discovery and controls',
            'note': 'SSHD edits are backed up and checked by target sshd -t before saving. Restart sshd separately from Applications and Services. SSHFS uses /ffp/etc/ssh/ssh_config, a selected private key if supplied, and non-interactive authentication; passphrase prompts are unsupported. Custom mount options are passed as separate validated argv values; mountpoints must be empty directories below /ffp/home.'})

    def ssh_validate(self):
        self.app.read_json(self, 4096)
        try:
            path = self.app.secure_path(SSHD_CONFIG_PATH)
            st = os.stat(path)
            if not stat.S_ISREG(st.st_mode) or st.st_size > (1 << 20):
                return self._error(400, 'SSHD configuration is missing or larger than 1 MiB')
            with open(path, 'rb') as f:
                content = f.read((1 << 20) + 1)
            if not os.path.isfile(SSHD_BINARY) or not os.access(SSHD_BINARY, os.X_OK):
                return self._error(503, 'Target sshd validator is unavailable')
            validate_sshd_candidate(path, content, SSHD_BINARY)
        except Exception as exc:
            self.app.audit(self, 'sshd_validate', SSHD_CONFIG_PATH, 'invalid')
            return self._error(422, 'Target sshd -t rejected the current configuration: ' + str(exc)[:1200])
        self.app.audit(self, 'sshd_validate', SSHD_CONFIG_PATH, 'ok')
        return write_json(self, 200, {'ok': True, 'valid': True, 'message': 'Target sshd -t accepted the current configuration.'})

    def sshfs_mountpoint(self, raw, mounts):
        clean, candidate = ffp_home_mount_candidate(raw, os.path.realpath(FILE_ROOT))
        home_root = os.path.join(os.path.realpath(FILE_ROOT), 'home')
        for mount in mounts:
            if not mount.get('manageable'):
                continue
            _, mounted_path = ffp_home_mount_candidate(mount['mountpoint'], os.path.realpath(FILE_ROOT))
            if (candidate == mounted_path or candidate.startswith(mounted_path + os.sep) or
                    mounted_path.startswith(candidate + os.sep)):
                raise ValueError('Mountpoint overlaps an existing SSHFS mount')
        if candidate == home_root or not candidate.startswith(home_root + os.sep):
            raise ValueError('Mountpoint must be below /ffp/home')
        if '.ssh' in candidate.lower().split(os.sep):
            raise ValueError('SSHFS mountpoints cannot be inside an SSH identity directory')
        try:
            path = self.app.secure_path(clean)
        except OSError:
            raise ValueError('Mountpoint must be an existing accessible directory')
        if path != candidate:
            raise ValueError('Mountpoint did not resolve to the expected FFP home path')
        try:
            st = os.lstat(path)
            contents = os.listdir(path)
        except OSError:
            raise ValueError('Mountpoint is unavailable')
        if not stat.S_ISDIR(st.st_mode):
            raise ValueError('Mountpoint must be an existing directory')
        if contents:
            raise ValueError('Mountpoint must be empty so existing files are not hidden')
        return clean, path

    def sshfs_mount(self):
        req = self.app.read_json(self, 8192)
        try:
            remote = validate_sshfs_remote(req.get('remote'))
            mounts = read_sshfs_mounts()
            mountpoint, host_path = self.sshfs_mountpoint(req.get('mountpoint'), mounts)
        except (ValueError, OSError) as exc:
            return self._error(400, str(exc))
        if not os.path.isfile(SSHFS_BINARY) or not os.access(SSHFS_BINARY, os.X_OK):
            return self._error(503, 'Target SSHFS binary is unavailable')
        if not os.path.isfile(SSH_CONFIG_PATH):
            return self._error(503, 'Verified FFP SSH client configuration is unavailable')
        raw_port = req.get('port', '')
        if raw_port in ('', None):
            port = None
        else:
            if isinstance(raw_port, bool):
                return self._error(400, 'SSH port must be a number from 1 to 65535')
            try:
                port = int(raw_port)
            except Exception:
                return self._error(400, 'SSH port must be a number from 1 to 65535')
            if port < 1 or port > 65535:
                return self._error(400, 'SSH port must be a number from 1 to 65535')
        reconnect = req.get('reconnect', False)
        compression = req.get('compression', False)
        idmap = req.get('idmap', 'none')
        if not isinstance(reconnect, bool) or not isinstance(compression, bool) or idmap not in ('none', 'user'):
            return self._error(400, 'Invalid SSHFS option')
        try:
            identity_file = validate_sshfs_identity_path(req.get('identity_file', ''))
            mount_options = validate_sshfs_mount_options(req.get('mount_options', ''))
        except ValueError as exc:
            return self._error(400, str(exc))
        phrase = 'MOUNT ' + remote + ' -> ' + mountpoint
        phrase += '\nPort ' + (str(port) if port is not None else 'default')
        phrase += '\nIdmap ' + idmap
        phrase += '\nReconnect ' + ('yes' if reconnect else 'no')
        phrase += '\nCompression ' + ('yes' if compression else 'no')
        if identity_file:
            phrase += '\nIdentityFile ' + identity_file
        if mount_options:
            phrase += '\nOptions ' + ','.join(mount_options)
        if req.get('confirm') != phrase:
            return self._error(400, 'Exact SSHFS mount confirmation required')
        argv = [SSHFS_BINARY, remote, host_path, '-F', SSH_CONFIG_PATH,
                '-o', 'BatchMode=yes', '-o', 'ConnectTimeout=15']
        if identity_file:
            argv.extend(['-o', 'IdentityFile=' + identity_file])
        if port is not None:
            argv.extend(['-p', str(port)])
        if compression:
            argv.append('-C')
        if reconnect:
            argv.extend(['-o', 'reconnect'])
        if idmap == 'user':
            argv.extend(['-o', 'idmap=user'])
        for option in mount_options:
            argv.extend(['-o', option])
        def operate():
            proc = subprocess.Popen(argv, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                                    stderr=subprocess.DEVNULL, env=fixed_env(), close_fds=True)
            try:
                rc = proc.wait(timeout=min(self.app.cfg['operation_timeout_seconds'], 180))
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()
                if any(m['mountpoint'] == mountpoint for m in read_sshfs_mounts()):
                    return 'SSHFS mount is visible after command timeout; inspect current mount state.'
                raise RuntimeError('SSHFS command timed out; check the remote, SSH key and known_hosts setup.')
            if rc != 0:
                if any(m['mountpoint'] == mountpoint for m in read_sshfs_mounts()):
                    return 'SSHFS mount is visible although the launcher returned an error; inspect current mount state.'
                raise RuntimeError('SSHFS mount failed; check the remote path, SSH key and known_hosts setup.')
            for _ in range(40):
                if any(m['mountpoint'] == mountpoint for m in read_sshfs_mounts()):
                    return 'SSHFS mounted at ' + mountpoint
                time.sleep(0.25)
            raise RuntimeError('SSHFS command returned but the mount is not visible; inspect before retrying.')
        try:
            job = self.app.start_job('sshfs mount ' + mountpoint, operate)
        except Exception as exc:
            return self._error(409, str(exc))
        self.app.audit(self, 'sshfs_mount', mountpoint, 'started')
        return write_json(self, 202, job)

    def sshfs_unmount(self):
        req = self.app.read_json(self, 4096)
        try:
            clean, candidate = ffp_home_mount_candidate(req.get('mountpoint'), os.path.realpath(FILE_ROOT))
        except ValueError as exc:
            return self._error(400, str(exc))
        mounted = next((m for m in read_sshfs_mounts() if m.get('manageable') and m['mountpoint'] == clean), None)
        if mounted is None:
            return self._error(404, 'No managed SSHFS mount exists at that path')
        phrase = 'UNMOUNT ' + clean
        if req.get('confirm') != phrase:
            return self._error(400, 'Exact SSHFS unmount confirmation required')
        if not os.path.isfile(FUSERMOUNT_BINARY) or not os.access(FUSERMOUNT_BINARY, os.X_OK):
            return self._error(503, 'Target fusermount binary is unavailable')
        def operate():
            try:
                run_fixed([FUSERMOUNT_BINARY, '-u', candidate], 60)
            except Exception:
                if not any(m['mountpoint'] == clean for m in read_sshfs_mounts()):
                    return 'SSHFS mount is no longer present; inspect current mount state.'
                raise RuntimeError('fusermount failed; the mount is still present.')
            for _ in range(40):
                if not any(m['mountpoint'] == clean for m in read_sshfs_mounts()):
                    return 'SSHFS unmounted from ' + clean
                time.sleep(0.25)
            raise RuntimeError('fusermount returned but the mount is still visible.')
        try:
            job = self.app.start_job('sshfs unmount ' + clean, operate)
        except Exception as exc:
            return self._error(409, str(exc))
        self.app.audit(self, 'sshfs_unmount', clean, 'started')
        return write_json(self, 202, job)

    def account_snapshot(self):
        useradd = '/ffp/sbin/useradd'
        if not os.path.isfile(useradd) or not os.access(useradd, os.X_OK):
            raise RuntimeError('Target /ffp/sbin/useradd is unavailable')
        defaults = {}
        for line in run_fixed([useradd, '-D'], 5).splitlines():
            if '=' in line:
                key, value = line.strip().split('=', 1)
                defaults[key] = value
        limits = {}
        with open('/etc/login.defs', 'r') as f:
            for line in f:
                fields = line.split('#', 1)[0].split()
                if len(fields) >= 2 and fields[0] in ('UID_MIN', 'UID_MAX', 'GID_MIN', 'GID_MAX'):
                    try:
                        limits[fields[0].lower()] = int(fields[1])
                    except ValueError:
                        pass
                elif len(fields) >= 2 and fields[0] in ('ENCRYPT_METHOD', 'MD5_CRYPT_ENAB'):
                    limits[fields[0].lower()] = fields[1].upper()
        for key in ('uid_min', 'uid_max', 'gid_min', 'gid_max'):
            if key not in limits:
                raise RuntimeError('Required account range is missing from /etc/login.defs')
        if limits['uid_min'] <= 0 or limits['uid_max'] < limits['uid_min'] or limits['gid_max'] < limits['gid_min']:
            raise RuntimeError('Invalid UID/GID range in /etc/login.defs')
        groups = []
        with open('/etc/group', 'r') as f:
            for line in f:
                fields = line.rstrip('\r\n').split(':')
                if len(fields) < 4:
                    continue
                if not GROUP_RE.fullmatch(fields[0]):
                    continue
                try:
                    gid = int(fields[2])
                except ValueError:
                    continue
                # The group password field (fields[1]) is deliberately ignored.
                groups.append({'name': fields[0], 'gid': gid,
                               'members': [v for v in fields[3].split(',') if v]})
        group_by_gid = {}
        for group in groups:
            group_by_gid.setdefault(group['gid'], group['name'])
        users = []
        with open('/etc/passwd', 'r') as f:
            for line in f:
                fields = line.rstrip('\r\n').split(':')
                if len(fields) != 7:
                    continue
                try:
                    uid = int(fields[2])
                    gid = int(fields[3])
                except ValueError:
                    continue
                supplementary = [g['name'] for g in groups if fields[0] in g['members']]
                users.append({'username': fields[0], 'uid': uid, 'gid': gid,
                              'primary_group': group_by_gid.get(gid, ''),
                              'supplementary_groups': supplementary,
                              'gecos': fields[4], 'home': fields[5], 'shell': fields[6],
                              'can_manage': (uid >= limits['uid_min'] and uid <= limits['uid_max'] and uid != 0 and fields[0] != 'root'),
                              'can_password': ((uid == 0 and fields[0] == 'root') or (uid >= limits['uid_min'] and uid <= limits['uid_max']))})
                if len(users) >= 4096:
                    break
        shells = set(['/ffp/bin/bash', '/bin/sh'])
        try:
            with open('/etc/shells', 'r') as f:
                for line in f:
                    shell = line.split('#', 1)[0].strip()
                    if shell.startswith('/'):
                        shells.add(shell)
        except OSError:
            pass
        shells = sorted([s for s in shells if os.path.isfile(s) and os.access(s, os.X_OK)])
        home_bases = []
        for base in (defaults.get('HOME', ''), '/ffp/home'):
            if base and base.startswith('/') and os.path.normpath(base) == base and os.path.isdir(base) and base not in home_bases:
                home_bases.append(base)
        eligible_groups = [g for g in groups if limits['gid_min'] <= g['gid'] <= limits['gid_max']]
        algorithm = effective_password_algorithm(limits)
        if algorithm == 'DES' and 'encrypt_method' not in limits:
            password_method = 'DES (local chpasswd manual default; ENCRYPT_METHOD unset)'
        else:
            password_method = algorithm
        policy = dict(limits)
        policy.update({'default_group': defaults.get('GROUP', ''),
                       'default_group_exists': any(str(g['gid']) == defaults.get('GROUP', '') for g in groups),
                       'home_base': defaults.get('HOME', ''),
                       'default_shell': defaults.get('SHELL', ''),
                       'skeleton': defaults.get('SKEL', ''),
                       'create_mail_spool': defaults.get('CREATE_MAIL_SPOOL', ''),
                       'password_algorithm': algorithm,
                       'password_method': password_method})
        return {'users': users, 'groups': eligible_groups, 'all_groups': groups, 'shells': shells,
                'home_bases': home_bases, 'policy': policy}

    def account_login(self, value):
        if not isinstance(value, str) or not LOGIN_RE.fullmatch(value) or value in ('.', '..'):
            raise ValueError('Login must use lowercase letters, digits, underscore, and hyphen; it must start with a letter or underscore and be at most 32 characters')
        return value

    def account_comment(self, value):
        if not isinstance(value, str) or len(value) > 200 or any(c in value for c in ('\x00', '\r', '\n', ':')):
            raise ValueError('Comment must be at most 200 characters and cannot contain colon or line breaks')
        if value.startswith('-'):
            raise ValueError('Comment cannot begin with a dash')
        return value

    def account_home(self, value, snapshot):
        if not isinstance(value, str) or not value.startswith('/') or any(c in value for c in ('\x00', '\r', '\n', ':')) or os.path.normpath(value) != value:
            raise ValueError('Home must be a normalized absolute path')
        base = None
        for candidate in snapshot['home_bases']:
            if value.startswith(candidate.rstrip('/') + '/'):
                base = candidate
                break
        if not base:
            raise ValueError('Home must be below an existing NAS home base (/home or /ffp/home)')
        parent = os.path.dirname(value)
        if not os.path.isdir(parent):
            raise ValueError('The parent directory of home must already exist')
        rel_parent = os.path.relpath(parent, base)
        current = base
        if rel_parent != '.':
            for part in rel_parent.split(os.sep):
                if part in ('', '.', '..'):
                    raise ValueError('Invalid home parent path')
                current = os.path.join(current, part)
                try:
                    part_stat = os.lstat(current)
                except OSError:
                    raise ValueError('Home parent path is not available')
                if stat.S_ISLNK(part_stat.st_mode) or not stat.S_ISDIR(part_stat.st_mode):
                    raise ValueError('Home parent path contains a symlink or non-directory')
        real_base = os.path.realpath(base)
        real_parent = os.path.realpath(parent)
        if real_parent != real_base and not real_parent.startswith(real_base.rstrip('/') + os.sep):
            raise ValueError('Home parent resolves outside its NAS home base')
        return value

    def account_shell(self, value, snapshot):
        if not isinstance(value, str) or value not in snapshot['shells']:
            raise ValueError('Choose an existing executable shell from the NAS list')
        return value

    def account_group_ids(self, values, snapshot):
        if not isinstance(values, list) or len(values) > 64:
            raise ValueError('Group list must contain up to 64 existing user groups')
        allowed = set(g['gid'] for g in snapshot['groups'])
        result = []
        for value in values:
            if isinstance(value, bool):
                raise ValueError('Invalid group ID')
            try:
                gid = int(value)
            except Exception:
                raise ValueError('Invalid group ID')
            if gid not in allowed:
                raise ValueError('A selected group no longer exists or is outside the configured GID range')
            if gid not in result:
                result.append(gid)
        return result

    def account_user(self, snapshot, username, allow_root_password=False):
        user = next((u for u in snapshot['users'] if u['username'] == username), None)
        if user is None:
            raise ValueError('Account was not found')
        if user['uid'] == 0 and user['username'] == 'root' and allow_root_password:
            return user
        if not user['can_manage']:
            raise ValueError('System and root accounts are read-only for this operation')
        return user

    def account_command(self, name, args, timeout=60):
        path = '/ffp/sbin/' + name
        if not os.path.isfile(path) or not os.access(path, os.X_OK):
            raise RuntimeError('Target account command is unavailable: ' + name)
        return run_fixed([path] + args, timeout)

    def users_get(self):
        if self.app.demo:
            return write_json(self, 200, {'users': [], 'groups': [], 'shells': ['/ffp/bin/bash'],
                                          'home_bases': ['/home', '/ffp/home'],
                                          'policy': {'uid_min': 501, 'uid_max': 60000, 'gid_min': 500, 'gid_max': 60000,
                                                     'default_group': '100', 'default_group_exists': False,
                                                     'home_base': '/home', 'default_shell': '',
                                                     'skeleton': '/ffp/etc/skel', 'create_mail_spool': 'no',
                                                     'password_algorithm': 'unknown', 'password_method': 'NAS default (demo)'},
                                          'demo': True, 'note': 'Demo mode; account files are not read and mutations are blocked.'})
        try:
            data = self.account_snapshot()
        except Exception:
            return self._error(503, 'The local account inventory or configured useradd defaults could not be read')
        data['demo'] = False
        data['note'] = 'Read-only /etc/passwd, /etc/group, and account defaults; shadow and group-password fields are never read. Root and UID values outside the normal-user range are protected.'
        data.pop('all_groups', None)
        return write_json(self, 200, data)

    def user_add(self):
        req = self.app.read_json(self, 16384)
        username = self.account_login(req.get('username'))
        if req.get('confirm') != 'CREATE ' + username:
            return self._error(400, 'Exact account-creation confirmation required')
        try:
            snapshot = self.account_snapshot()
        except Exception:
            return self._error(503, 'Account defaults and local groups could not be read')
        if any(u['username'] == username for u in snapshot['users']):
            return self._error(409, 'That login already exists')
        comment = self.account_comment(req.get('comment', ''))
        private_group = req.get('private_group', False)
        if not isinstance(private_group, bool):
            return self._error(400, 'private_group must be true or false')
        args = []
        if private_group:
            if any(g['name'] == username for g in snapshot['all_groups']):
                return self._error(409, 'A same-name group already exists; choose it as the primary group instead')
            args.append('-U')
        else:
            try:
                primary_gid = int(req.get('primary_gid'))
            except Exception:
                return self._error(400, 'Choose an existing primary group or create a same-name private group')
            if primary_gid not in set(g['gid'] for g in snapshot['groups']):
                return self._error(400, 'Primary group is not an existing user group in the configured GID range')
            primary_group_name = next(g['name'] for g in snapshot['groups'] if g['gid'] == primary_gid)
            args.extend(['-N', '-g', primary_group_name])
        requested_uid = None
        uid_raw = req.get('uid', '')
        if uid_raw not in ('', None):
            try:
                requested_uid = int(uid_raw)
            except Exception:
                return self._error(400, 'UID must be a number or blank for automatic allocation')
            if requested_uid < snapshot['policy']['uid_min'] or requested_uid > snapshot['policy']['uid_max']:
                return self._error(400, 'UID is outside the configured normal-user range')
            if any(u['uid'] == requested_uid for u in snapshot['users']):
                return self._error(409, 'That UID is already assigned')
            args.extend(['-u', str(requested_uid)])
        home = self.account_home(req.get('home'), snapshot)
        if any(u['home'] == home for u in snapshot['users']) or os.path.lexists(home):
            return self._error(409, 'Home path is already in use; choose a new, unused directory')
        shell = self.account_shell(req.get('shell'), snapshot)
        create_home = req.get('create_home', False)
        if not isinstance(create_home, bool):
            return self._error(400, 'create_home must be true or false')
        extras = self.account_group_ids(req.get('extra_gids', []), snapshot)
        if not private_group:
            extras = [gid for gid in extras if gid != primary_gid]
        args.extend(['-d', home, '-s', shell, '-m' if create_home else '-M'])
        if comment:
            args.extend(['-c', comment])
        if extras:
            group_names = {g['gid']: g['name'] for g in snapshot['groups']}
            args.extend(['-G', ','.join(group_names[gid] for gid in extras)])
        args.append(username)
        try:
            self.account_command('useradd', args, 120)
        except Exception as exc:
            self.app.audit(self, 'user_add', username, 'failed')
            return self._error(500, str(exc))
        try:
            verified = self.account_snapshot()
            created = next((u for u in verified['users'] if u['username'] == username), None)
            groups_after = verified['all_groups']
            created_ok = (created is not None and created['home'] == home and created['shell'] == shell and created['gecos'] == comment)
            if requested_uid is not None:
                created_ok = created_ok and created['uid'] == requested_uid
            else:
                created_ok = created_ok and verified['policy']['uid_min'] <= created['uid'] <= verified['policy']['uid_max']
            if not private_group:
                created_ok = created_ok and created['gid'] == primary_gid
            else:
                created_ok = created_ok and any(g['name'] == username and g['gid'] == created['gid'] for g in groups_after)
                if created is not None:
                    created_ok = created_ok and verified['policy']['gid_min'] <= created['gid'] <= verified['policy']['gid_max']
            for gid in extras:
                created_ok = created_ok and any(g['gid'] == gid and username in g['members'] for g in groups_after)
            if create_home:
                created_ok = created_ok and os.path.isdir(home) and os.stat(home).st_uid == created['uid']
            if not created_ok:
                self.app.audit(self, 'user_add', username, 'completed_unverified')
                return self._error(500, 'useradd returned success, but the resulting account did not match the requested fields; inspect the account list before retrying')
        except Exception:
            self.app.audit(self, 'user_add', username, 'completed_unverified')
            return self._error(500, 'useradd returned success, but the account could not be verified; inspect the account list before retrying')
        self.app.audit(self, 'user_add', username, 'ok')
        return write_json(self, 201, {'ok': True, 'username': username,
                                     'message': 'Account created. Set its password separately; no password was sent to useradd.'})

    def user_edit(self):
        req = self.app.read_json(self, 16384)
        username = self.account_login(req.get('username'))
        if req.get('confirm') != 'UPDATE ' + username:
            return self._error(400, 'Exact account-update confirmation required')
        try:
            snapshot = self.account_snapshot()
            user = self.account_user(snapshot, username)
        except ValueError as exc:
            return self._error(400, str(exc))
        except Exception:
            return self._error(503, 'Account defaults and local groups could not be read')
        args = []
        comment = self.account_comment(req.get('comment', user['gecos']))
        if comment != user['gecos']:
            args.extend(['-c', comment])
        if 'primary_gid' in req:
            try:
                gid = int(req.get('primary_gid'))
            except Exception:
                return self._error(400, 'Invalid primary group ID')
            if gid != user['gid']:
                if gid not in set(g['gid'] for g in snapshot['groups']):
                    return self._error(400, 'Primary group is not an existing user group in the configured GID range')
                group_name = next(g['name'] for g in snapshot['groups'] if g['gid'] == gid)
                args.extend(['-g', group_name])
        expected_gid = gid if 'primary_gid' in req else user['gid']
        add_gids = self.account_group_ids(req.get('add_gids', []), snapshot)
        current_group_ids = set(g['gid'] for g in snapshot['all_groups'] if username in g['members'])
        add_gids = [gid for gid in add_gids if gid not in current_group_ids and gid != user['gid']]
        if add_gids:
            # -a is explicit: preserve every existing supplementary group.
            group_names = {g['gid']: g['name'] for g in snapshot['groups']}
            args.extend(['-a', '-G', ','.join(group_names[gid] for gid in add_gids)])
        move_home = req.get('move_home', False)
        if not isinstance(move_home, bool):
            return self._error(400, 'move_home must be true or false')
        requested_home = req.get('home', user['home'])
        expected_home = requested_home
        if requested_home != user['home']:
            home = self.account_home(requested_home, snapshot)
            if any(u['username'] != username and u['home'] == home for u in snapshot['users']):
                return self._error(409, 'Home path is already assigned to another account')
            if move_home:
                try:
                    source_home = self.account_home(user['home'], snapshot)
                    source_stat = os.lstat(source_home)
                except (OSError, ValueError):
                    return self._error(400, 'Current home directory is unavailable or outside the managed home roots')
                if stat.S_ISLNK(source_stat.st_mode) or not stat.S_ISDIR(source_stat.st_mode) or source_stat.st_uid != user['uid']:
                    return self._error(400, 'Current home must be a non-symlink directory owned by this account before it can be moved')
                if os.path.lexists(home):
                    return self._error(409, 'Destination already exists; refusing to merge or overwrite it')
                args.extend(['-m', '-d', home])
            else:
                if os.path.lexists(home):
                    try:
                        destination_stat = os.lstat(home)
                    except OSError:
                        return self._error(400, 'Existing home destination could not be inspected')
                    if stat.S_ISLNK(destination_stat.st_mode) or not stat.S_ISDIR(destination_stat.st_mode) or destination_stat.st_uid != user['uid']:
                        return self._error(409, 'Existing home destination is not an owned, non-symlink directory')
                args.extend(['-d', home])
        elif move_home:
            return self._error(400, 'Move-home requires a changed destination path')
        requested_shell = req.get('shell', user['shell'])
        shell = self.account_shell(requested_shell, snapshot) if requested_shell != user['shell'] else user['shell']
        if shell != user['shell']:
            args.extend(['-s', shell])
        if not args:
            return write_json(self, 200, {'ok': True, 'message': 'No account fields changed.'})
        args.append(username)
        try:
            self.account_command('usermod', args, 300 if move_home else 60)
        except Exception as exc:
            self.app.audit(self, 'user_edit', username, 'failed')
            return self._error(500, str(exc))
        try:
            verified = self.account_snapshot()
            updated = next((u for u in verified['users'] if u['username'] == username), None)
            memberships = set(g['gid'] for g in verified['all_groups'] if username in g['members'])
            if (updated is None or updated['gecos'] != comment or updated['gid'] != expected_gid or
                    updated['home'] != expected_home or updated['shell'] != shell or
                    any(gid not in memberships for gid in add_gids)):
                self.app.audit(self, 'user_edit', username, 'completed_unverified')
                return self._error(500, 'usermod returned success, but the resulting account did not match the requested fields; inspect the account list before retrying')
        except Exception:
            self.app.audit(self, 'user_edit', username, 'completed_unverified')
            return self._error(500, 'usermod returned success, but the account could not be verified; inspect the account list before retrying')
        self.app.audit(self, 'user_edit', username, 'ok')
        return write_json(self, 200, {'ok': True, 'username': username,
                                     'message': 'Account fields updated. Supplementary groups were appended, not replaced.'})

    def user_delete(self):
        req = self.app.read_json(self, 4096)
        username = self.account_login(req.get('username'))
        if req.get('confirm') != 'DELETE ' + username:
            return self._error(400, 'Exact account-deletion confirmation required')
        try:
            snapshot = self.account_snapshot()
            self.account_user(snapshot, username)
            # Deliberately no -r and no -f: retain home and avoid force removal.
            self.account_command('userdel', [username], 60)
            after = self.account_snapshot()
            if any(u['username'] == username for u in after['users']):
                self.app.audit(self, 'user_delete', username, 'completed_unverified')
                return self._error(500, 'userdel returned success, but the account still appears in /etc/passwd; inspect before retrying')
        except ValueError as exc:
            return self._error(400, str(exc))
        except Exception as exc:
            self.app.audit(self, 'user_delete', username, 'failed')
            return self._error(500, str(exc))
        self.app.audit(self, 'user_delete', username, 'ok_home_retained')
        return write_json(self, 200, {'ok': True, 'username': username,
                                     'message': 'Account deleted without -r; home removal was not requested.'})

    def user_action(self):
        req = self.app.read_json(self, 4096)
        username = self.account_login(req.get('username'))
        action = req.get('action')
        if action not in ('lock', 'unlock'):
            return self._error(400, 'Allowed actions are lock and unlock')
        if req.get('confirm') != action.upper() + ' ' + username:
            return self._error(400, 'Exact account-action confirmation required')
        try:
            snapshot = self.account_snapshot()
            self.account_user(snapshot, username)
            flag = '-L' if action == 'lock' else '-U'
            self.account_command('usermod', [flag, username], 60)
        except ValueError as exc:
            return self._error(400, str(exc))
        except Exception as exc:
            self.app.audit(self, 'user_' + action, username, 'failed')
            return self._error(500, str(exc))
        self.app.audit(self, 'user_' + action, username, 'ok')
        return write_json(self, 200, {'ok': True, 'username': username,
                                     'message': 'The fixed usermod action completed; no password database content was read.'})

    def user_password(self):
        req = self.app.read_json(self, 8192)
        username = ''
        password = None
        repeated = None
        try:
            username = self.account_login(req.get('username'))
            if req.get('confirm') != 'SET PASSWORD ' + username:
                return self._error(400, 'Exact password-change confirmation required')
            snapshot = self.account_snapshot()
            self.account_user(snapshot, username, allow_root_password=True)
            password = req.get('password')
            repeated = req.get('password_confirm')
            if not isinstance(password, str) or password != repeated or not password:
                return self._error(400, 'Enter the same non-empty password twice')
            try:
                encoded = password.encode('ascii')
            except UnicodeEncodeError:
                return self._error(400, 'Password must use printable ASCII characters on this FFP target')
            if len(encoded) > 256 or any(b < 32 or b > 126 or b == 58 for b in encoded):
                return self._error(400, 'Password must be at most 256 printable ASCII characters and cannot contain a colon')
            algorithm = snapshot['policy'].get('password_algorithm', '')
            if algorithm == 'DES' and len(encoded) > 8:
                return self._error(400, 'The configured NAS default is DES; refusing a password longer than eight characters because traditional DES may silently ignore the rest')
            if algorithm not in ('DES', 'MD5', 'SHA256', 'SHA512'):
                return self._error(400, 'Password encryption method is not a supported encrypted method in /etc/login.defs; no password was changed')
            secret = bytearray(username.encode('ascii') + b':' + encoded + b'\n')
            path = '/ffp/sbin/chpasswd'
            if not os.path.isfile(path) or not os.access(path, os.X_OK):
                for i in range(len(secret)):
                    secret[i] = 0
                return self._error(503, 'Target /ffp/sbin/chpasswd is unavailable')
            try:
                run_secret_input([path], secret, 60)
            except Exception:
                self.app.audit(self, 'user_password', username, 'failed')
                return self._error(500, 'chpasswd failed; the password was not logged or returned')
            self.app.audit(self, 'user_password', username, 'ok')
            return write_json(self, 200, {'ok': True, 'username': username,
                                         'message': 'Password sent through chpasswd stdin; it was not placed in argv or the audit log.'})
        finally:
            req.clear()
            password = None
            repeated = None

    def power_action(self):
        req = self.app.read_json(self, 4096)
        action = req.get('action', '')
        choices = {'restart': ('/sbin/reboot', 'REBOOT NSA320'),
                   'shutdown': ('/sbin/poweroff', 'SHUTDOWN NSA320')}
        if action not in choices:
            return self._error(400, 'Allowed power actions are restart and shutdown')
        binary, phrase = choices[action]
        if req.get('confirm') != phrase:
            return self._error(400, 'Exact NAS power confirmation required')
        if not os.path.isfile(binary) or not os.access(binary, os.X_OK):
            return self._error(503, 'Expected fixed system power command is unavailable; nothing was run')
        def operate():
            time.sleep(2)
            return run_fixed([binary], 15)
        try:
            self.app.start_job('power ' + action, operate)
        except Exception as exc:
            return self._error(409, str(exc))
        self.app.audit(self, 'power_' + action, 'NSA320', 'scheduled')
        return write_json(self, 202, {'ok': 'true', 'message': 'The fixed power command will run in 2 seconds.'})

    def query_one(self, name, default=None):
        values = parse_qs(urlsplit(self.path).query, keep_blank_values=True).get(name, [])
        if len(values) > 1:
            raise ValueError('duplicate query parameter: ' + name)
        return values[0] if values else default
