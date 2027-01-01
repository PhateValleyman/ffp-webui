# FFP WebUI backend: terminal and ADB API routes.
# Handler mixin split from the former ffp-webui monolith; behavior is unchanged.
from ffp_webui_common import *  # noqa: F401,F403
from ffp_webui_backend import *  # noqa: F401,F403
from ffp_webui_terminal import TerminalManager, TerminalSession  # noqa: F401


class AdbTerminalRoutes(object):
    def terminal_start(self):
        req = self.app.read_json(self, 8192)
        kind = req.get('kind', 'local')
        serial = None
        context = {}
        env = fixed_env()
        env['TERM'] = 'xterm'
        env['PS1'] = 'ffp-webui$ '
        cwd = env.get('HOME') if os.path.isdir(env.get('HOME', '')) else '/'
        if kind == 'local':
            logical_cwd = req.get('cwd', cwd)
            try:
                logical_cwd = os.path.normpath(logical_cwd)
                cwd = self.app.secure_path(logical_cwd)
                if not os.path.isdir(cwd):
                    return self._error(400, 'NAS terminal working directory must exist')
            except Exception as exc:
                return self._error(400, 'Invalid NAS terminal working directory: ' + str(exc)[:300])
            context = {'source': 'nas', 'cwd': logical_cwd}
            shell = command_path('bash') or command_path('sh')
            if not shell:
                return self._error(503, 'No interactive shell was found on the NAS')
            argv = [shell, '-i']
        elif kind == 'adb':
            try:
                serial = validate_adb_serial(req.get('serial'))
                remote_cwd = validate_adb_remote_path(req.get('cwd', '/sdcard'))
                adb = self.adb_require_device(serial)
            except ValueError as exc:
                return self._error(400, str(exc))
            except Exception as exc:
                return self._error(503, str(exc))
            remote_command = 'cd ' + shlex.quote(remote_cwd) + ' && exec ${SHELL:-/system/bin/sh} -i'
            argv = [adb, '-s', serial, 'shell', '-t', remote_command]
            context = {'source': 'adb', 'serial': serial, 'cwd': remote_cwd}
        elif kind == 'ssh':
            remote = req.get('remote', '')
            target = req.get('target', '')
            remote_cwd = req.get('cwd', '.')
            port = None
            identity_file = ''
            context = {'source': 'ssh'}
            try:
                if remote:
                    if not isinstance(remote, str) or not re.fullmatch(r'[A-Za-z0-9_.-]{1,64}', remote):
                        raise ValueError('Invalid SFTP remote name')
                    connection = self.app.rclone.sftp_connection(remote)
                    target = connection['target']
                    port = connection['port']
                    identity_file = connection['key_file']
                    root = connection['root']
                    panel_path = validate_ssh_remote_path(remote_cwd)
                    relative = panel_path.lstrip('/')
                    if root:
                        remote_cwd = posixpath.normpath(posixpath.join(root, relative)) if relative else root
                    else:
                        remote_cwd = posixpath.normpath(relative) if relative else '.'
                    context = {'source': 'sftp', 'remote': remote, 'cwd': panel_path}
                else:
                    if (not isinstance(target, str) or not re.fullmatch(r'(?:[A-Za-z0-9]|\[)[A-Za-z0-9_.:@\-\[\]]{0,254}', target)):
                        raise ValueError('SSH target must be a host, user@host, or configured alias')
                    remote_cwd = validate_ssh_remote_path(remote_cwd)
                    context = {'source': 'ssh', 'target': target, 'cwd': remote_cwd}
                    if req.get('panel_source') == 'sshfs':
                        mountpoint = self.app.secure_path(req.get('mountpoint', ''))
                        panel_path = self.app.secure_path(req.get('panel_path', ''))
                        logical_mount = os.path.normpath(req.get('mountpoint', ''))
                        logical_panel = os.path.normpath(req.get('panel_path', ''))
                        managed = any(item.get('manageable') and os.path.normpath(item.get('mountpoint', '')) == logical_mount
                                      for item in read_sshfs_mounts())
                        if (not managed or not os.path.isdir(mountpoint) or
                                not (logical_panel == logical_mount or logical_panel.startswith(logical_mount.rstrip('/') + '/')) or
                                not os.path.isdir(panel_path)):
                            raise ValueError('SSHFS source is not an active managed mount directory')
                        context = {'source': 'sshfs', 'target': target, 'cwd': remote_cwd,
                                   'mountpoint': logical_mount, 'path': logical_panel}
                ssh = command_path('ssh')
                if not ssh:
                    return self._error(503, 'SSH client is unavailable')
                argv = [ssh, '-tt', '-o', 'ConnectTimeout=10', '-o', 'ServerAliveInterval=30']
                if os.path.isfile(SSH_CONFIG_PATH):
                    argv.extend(['-F', SSH_CONFIG_PATH])
                if port:
                    argv.extend(['-p', str(port)])
                if identity_file:
                    key_path = identity_file
                    if key_path.startswith('~/'):
                        key_path = os.path.join(env.get('HOME', '/ffp/home/root'), key_path[2:])
                    elif not os.path.isabs(key_path):
                        key_path = os.path.join(env.get('HOME', '/ffp/home/root'), key_path)
                    key_path = self.app.secure_path(key_path)
                    if not stat.S_ISREG(os.lstat(key_path).st_mode):
                        raise ValueError('Configured SSH identity is not a regular file')
                    argv.extend(['-i', key_path])
                argv.extend([target, 'cd ' + shlex.quote(remote_cwd) + ' && exec sh -i'])
            except ValueError as exc:
                return self._error(400, str(exc))
            except Exception as exc:
                return self._error(503, 'Could not prepare SSH session: ' + str(exc)[:300])
        else:
            return self._error(400, 'Terminal kind must be local, adb, or ssh')
        try:
            sid = self.app.terminal.start(argv, env, cwd, kind, serial, context)
        except Exception as exc:
            return self._error(503, 'Could not start PTY session: ' + str(exc)[:300])
        self.app.audit(self, 'terminal_start', kind, 'ok')
        return write_json(self, 201, {'id': sid, 'kind': kind, 'serial': serial,
                                      'context': context, 'offset': 0})

    def terminal_read(self):
        if self.app.demo:
            return self._error(423, 'Terminal sessions are disabled in demo mode')
        try:
            sid = self.query_one('id', '')
            offset_text = self.query_one('offset', '0')
            if not offset_text.isdigit():
                raise ValueError('invalid terminal offset')
            session = self.app.terminal.get(sid)
            return write_json(self, 200, session.read(int(offset_text)))
        except ValueError as exc:
            return self._error(400, str(exc))
        except Exception as exc:
            return self._error(500, str(exc)[:300])

    def terminal_input(self):
        req = self.app.read_json(self, 8192)
        try:
            session = self.app.terminal.get(req.get('id', ''))
            session.write(req.get('data', ''))
        except ValueError as exc:
            return self._error(400, str(exc))
        except Exception as exc:
            return self._error(409, str(exc)[:300])
        return write_json(self, 200, {'ok': True})

    def terminal_close(self):
        req = self.app.read_json(self, 4096)
        sid = req.get('id', '')
        if not isinstance(sid, str) or not re.fullmatch(r'[a-f0-9]{32}', sid):
            return self._error(400, 'Invalid terminal session ID')
        closed = self.app.terminal.close(sid)
        self.app.audit(self, 'terminal_close', sid[:8], 'ok' if closed else 'already-closed')
        return write_json(self, 200, {'ok': True, 'closed': closed})

    def adb_binary(self):
        if self.app.demo:
            return None
        return command_path('adb')

    def adb_device_snapshot(self, adb):
        output = run_fixed([adb, 'devices', '-l'], 30)
        devices = []
        valid_states = ('device', 'offline', 'unauthorized', 'recovery', 'sideload', 'no permissions')
        for line in output.splitlines():
            parts = line.strip().split()
            if len(parts) >= 2 and parts[1] in valid_states and ADB_SERIAL_RE.fullmatch(parts[0]):
                devices.append({'serial': parts[0], 'state': parts[1], 'details': ' '.join(parts[2:])})
        return devices

    def adb_require_device(self, serial):
        adb = self.adb_binary()
        if not adb:
            raise RuntimeError('The adb client binary is unavailable on the NAS')
        devices = self.adb_device_snapshot(adb)
        if not any(item['serial'] == serial and item['state'] == 'device' for item in devices):
            raise ValueError('Select a currently connected ADB device in state device')
        return adb

    def adb_status(self):
        if self.app.demo:
            return write_json(self, 200, {'available': False, 'demo': True, 'devices': [], 'error': 'ADB is disabled in demo mode'})
        adb = self.adb_binary()
        if not adb:
            return write_json(self, 200, {'available': False, 'demo': False, 'devices': [], 'error': 'adb executable was not found in the configured command paths'})
        try:
            devices = self.adb_device_snapshot(adb)
            return write_json(self, 200, {'available': True, 'demo': False, 'binary': adb, 'devices': devices, 'error': ''})
        except Exception as exc:
            return write_json(self, 200, {'available': True, 'demo': False, 'binary': adb, 'devices': [], 'error': str(exc)[:500]})

    def adb_screen_capture(self):
        if self.app.demo:
            return self._error(423, 'Demo mode does not access Android devices')
        lock = self.app.adb_screen_lock
        if not lock.acquire(False):
            return self._error(429, 'An Android screen capture is already in progress')
        try:
            serial = validate_adb_serial(self.query_one('serial', ''))
            adb = self.adb_require_device(serial)
            image = run_capture_limited(
                [adb, '-s', serial, 'exec-out', 'screencap', '-p'],
                12, ADB_SCREEN_MAX_BYTES, discard_stderr=True)
            if (len(image) < 24 or image[:8] != b'\x89PNG\r\n\x1a\n' or
                    image[12:16] != b'IHDR'):
                return self._error(502, 'Android returned an invalid PNG screen capture')
            width, height = struct.unpack('>II', image[16:24])
            if (width < 1 or height < 1 or width > ADB_SCREEN_MAX_DIMENSION or
                    height > ADB_SCREEN_MAX_DIMENSION or width * height > ADB_SCREEN_MAX_PIXELS):
                return self._error(502, 'Android screen dimensions exceed the safe limit')
            self.send_response(200)
            self.send_header('Content-Type', 'image/png')
            self.send_header('Content-Length', str(len(image)))
            self.end_headers()
            self.wfile.write(image)
        except ValueError as exc:
            return self._error(400, str(exc))
        except RuntimeError as exc:
            status = 413 if 'output exceeded the configured limit' in str(exc) else 502
            return self._error(status, 'ADB screen capture failed: ' + str(exc)[:300])
        except Exception as exc:
            return self._error(502, 'ADB screen capture failed: ' + str(exc)[:300])
        finally:
            lock.release()
    def adb_screen_input(self):
        req = None
        try:
            req = self.app.read_json(self, 8192)
            if self.app.demo:
                return self._error(423, 'Demo mode does not control Android devices')
            serial = validate_adb_serial(req.get('serial'))
            action = req.get('action')
            if action == 'tap':
                x = validate_adb_screen_coordinate(req.get('x'))
                y = validate_adb_screen_coordinate(req.get('y'))
                command = 'input tap %d %d' % (x, y)
            elif action == 'swipe':
                x1 = validate_adb_screen_coordinate(req.get('x1'))
                y1 = validate_adb_screen_coordinate(req.get('y1'))
                x2 = validate_adb_screen_coordinate(req.get('x2'))
                y2 = validate_adb_screen_coordinate(req.get('y2'))
                duration = req.get('duration_ms', 350)
                if type(duration) is not int or duration < 50 or duration > 1500:
                    raise ValueError('Swipe duration must be between 50 and 1500 milliseconds')
                command = 'input swipe %d %d %d %d %d' % (x1, y1, x2, y2, duration)
            elif action == 'key':
                key = req.get('key')
                if not isinstance(key, str) or key not in ADB_SCREEN_KEYCODES:
                    raise ValueError('Allowed screen keys: back, home, recent')
                command = 'input keyevent ' + ADB_SCREEN_KEYCODES[key]
            elif action == 'text':
                text = req.get('text')
                if not isinstance(text, str) or not text or len(text) > 256 or any(ord(ch) < 32 or ord(ch) == 127 for ch in text):
                    raise ValueError('Text input must contain 1–256 characters without control characters')
                try:
                    encoded_text = text.encode('utf-8')
                except UnicodeEncodeError:
                    raise ValueError('Text input must be valid UTF-8')
                if len(encoded_text) > 1024:
                    raise ValueError('Text input exceeds the 1 KiB limit')
                if '%s' in text:
                    raise ValueError('Text input cannot contain the reserved sequence %s')
                command = 'input text ' + shlex.quote(text.replace(' ', '%s'))
            else:
                raise ValueError('Screen action must be tap, swipe, key, or text')
            adb = self.adb_require_device(serial)
            run_fixed([adb, '-s', serial, 'shell', command], 8)
            self.app.audit(self, 'adb_screen_input', serial + ':' + action, 'ok')
            return write_json(self, 200, {'ok': True, 'serial': serial, 'action': action})
        except ValueError as exc:
            return self._error(400, str(exc))
        except Exception as exc:
            return self._error(502, 'ADB screen control failed: ' + str(exc)[:300])
        finally:
            if req is not None:
                req.clear()
    def adb_pm_list(self, adb, serial, args):
        command = 'pm list packages ' + args
        output = run_capture_limited([adb, '-s', serial, 'shell', command], 45, 4 * 1024 * 1024)
        return output.decode('utf-8', 'replace')

    def adb_pm_names(self, output):
        names = set()
        paths = {}
        for line in output.splitlines():
            value = line.strip()
            if not value.startswith('package:'):
                continue
            value = value[len('package:'):]
            if '=' in value:
                apk, package = value.rsplit('=', 1)
                if ADB_PACKAGE_RE.fullmatch(package):
                    names.add(package)
                    paths[package] = apk
            elif ADB_PACKAGE_RE.fullmatch(value):
                names.add(value)
        return names, paths

    def adb_app_inventory(self, serial):
        adb = self.adb_require_device(serial)
        full, full_paths = self.adb_pm_names(self.adb_pm_list(adb, serial, '-f'))
        system, _ = self.adb_pm_names(self.adb_pm_list(adb, serial, '-s'))
        third_party, _ = self.adb_pm_names(self.adb_pm_list(adb, serial, '-3'))
        disabled, _ = self.adb_pm_names(self.adb_pm_list(adb, serial, '-d'))
        enabled, _ = self.adb_pm_names(self.adb_pm_list(adb, serial, '-e'))
        cache_only = False
        try:
            help_text = run_fixed([adb, '-s', serial, 'shell', 'pm help'], 15).lower()
            cache_only = '--cache-only' in help_text
        except Exception:
            pass
        apps = []
        for package in sorted(full):
            if package in system:
                category = 'system'
            elif package in third_party:
                category = 'user'
            else:
                category = 'unknown'
            if package in disabled:
                state = 'disabled'
            elif package in enabled:
                state = 'enabled'
            else:
                state = 'unknown'
            apps.append({'package': package, 'type': category, 'state': state,
                         'apk_path': full_paths.get(package, '')})
            if len(apps) >= 10000:
                raise RuntimeError('Android package inventory exceeds 10000 entries')
        return adb, apps, cache_only

    def adb_apps(self):
        if self.app.demo:
            return write_json(self, 200, {'available': False, 'demo': True, 'apps': [],
                'cache_only_supported': False, 'note': 'ADB app inventory is unavailable in demo mode.'})
        try:
            serial = validate_adb_serial(self.query_one('serial', ''))
            _adb, apps, cache_only = self.adb_app_inventory(serial)
            return write_json(self, 200, {'available': True, 'serial': serial, 'apps': apps,
                'cache_only_supported': cache_only,
                'note': 'System-package uninstall is scoped to Android user 0. `pm clear` erases app data and cache; cache-only is enabled only when `pm help` advertises it.'})
        except ValueError as exc:
            return self._error(400, str(exc))
        except Exception as exc:
            return self._error(502, 'ADB app inventory failed: ' + str(exc)[:500])

    def adb_app_action(self):
        req = self.app.read_json(self, 8192)
        try:
            serial = validate_adb_serial(req.get('serial'))
            package = validate_adb_package(req.get('package'))
            action = req.get('action', '')
            allowed = ('start', 'stop', 'freeze', 'unfreeze', 'uninstall', 'clear-cache', 'clear-data')
            if action not in allowed:
                return self._error(400, 'Unsupported Android app action')
            _adb, apps, cache_only = self.adb_app_inventory(serial)
            app = next((item for item in apps if item['package'] == package), None)
            if app is None:
                return self._error(404, 'Android package is not currently installed')
            if action == 'clear-cache' and not cache_only:
                return self._error(409, 'This Android device does not advertise `pm clear --cache-only`; no data-clearing fallback was run')
            phrase = {'start': 'START APP ', 'stop': 'STOP APP ', 'freeze': 'FREEZE APP ',
                      'unfreeze': 'UNFREEZE APP ', 'uninstall': 'UNINSTALL APP ',
                      'clear-cache': 'CLEAR APP CACHE ', 'clear-data': 'CLEAR APP DATA '}[action] + package
            if req.get('confirm') != phrase:
                return self._error(400, 'Exact app and action confirmation required')
            adb = self.adb_require_device(serial)
            if action == 'start':
                argv = [adb, '-s', serial, 'shell', 'am start -a android.intent.action.MAIN -c android.intent.category.LAUNCHER -p ' + package]
            elif action == 'stop':
                argv = [adb, '-s', serial, 'shell', 'am force-stop ' + package]
            elif action == 'freeze':
                argv = [adb, '-s', serial, 'shell', 'pm disable-user --user 0 ' + package]
            elif action == 'unfreeze':
                argv = [adb, '-s', serial, 'shell', 'pm enable ' + package]
            elif action == 'clear-cache':
                argv = [adb, '-s', serial, 'shell', 'pm clear --cache-only ' + package]
            elif action == 'clear-data':
                argv = [adb, '-s', serial, 'shell', 'pm clear ' + package]
            elif app['type'] == 'system':
                argv = [adb, '-s', serial, 'shell', 'pm uninstall --user 0 ' + package]
            else:
                argv = [adb, '-s', serial, 'uninstall', package]
            def operate():
                output = run_fixed(argv, 180)
                lower = output.lower()
                if 'failure' in lower or 'error:' in lower:
                    raise RuntimeError(output[-800:])
                if action == 'uninstall' and app['type'] == 'system':
                    output += '\nSystem image package retained; removed only for Android user 0.'
                return output
            job = self.app.start_job('ADB app ' + action + ' ' + package, operate)
            self.app.audit(self, 'adb_app_' + action, serial + ':' + package, 'started')
            req.clear()
            return write_json(self, 202, job)
        except ValueError as exc:
            return self._error(400, str(exc))
        except Exception as exc:
            return self._error(502, 'ADB app action failed: ' + str(exc)[:500])
        finally:
            req.clear()

    def adb_app_install(self):
        local = None
        try:
            serial = validate_adb_serial(self.query_one('serial', ''))
            filename = self.query_one('filename', '')
            confirm = self.query_one('confirm', '')
            if not allowed_name(filename) or not filename.lower().endswith('.apk'):
                return self._error(400, 'Upload one .apk file; split APK sets are not supported here')
            if confirm != 'INSTALL APK ' + filename + ' ON ' + serial:
                return self._error(400, 'Exact APK and target-device confirmation required')
            adb = self.adb_require_device(serial)
            local = self.app.state_path('adb-app-' + uuid.uuid4().hex + '.apk')
            size = self.app.stream_upload(self, local, self.app.cfg['max_package_bytes'])
            def operate():
                try:
                    output = run_fixed([adb, '-s', serial, 'install', '-r', local], 600)
                    if 'failure' in output.lower() or 'error:' in output.lower():
                        raise RuntimeError(output[-800:])
                    return output
                finally:
                    try:
                        os.unlink(local)
                    except OSError:
                        pass
            job = self.app.start_job('ADB install ' + filename + ' on ' + serial, operate)
            self.app.audit(self, 'adb_app_install', serial + ':' + filename, 'started bytes=' + str(size))
            local = None
            return write_json(self, 202, job)
        except OverflowError as exc:
            return self._error(413, str(exc))
        except ValueError as exc:
            return self._error(400, str(exc))
        except Exception as exc:
            return self._error(502, 'ADB APK upload/install failed: ' + str(exc)[:500])
        finally:
            if local:
                try:
                    os.unlink(local)
                except OSError:
                    pass

    def adb_app_apk_download(self):
        locals_to_remove = []
        try:
            serial = validate_adb_serial(self.query_one('serial', ''))
            package = validate_adb_package(self.query_one('package', ''))
            adb = self.adb_require_device(serial)
            output = run_fixed([adb, '-s', serial, 'shell', 'pm path ' + package], 20)
            paths = []
            for line in output.splitlines():
                candidate = line.strip()
                if candidate.startswith('package:'):
                    remote = validate_adb_remote_path(candidate[len('package:'):])
                    if remote not in paths:
                        paths.append(remote)
            if not paths:
                return self._error(404, 'No installed APK path was returned for this package')
            total = 0
            pulled = []
            for remote in paths:
                local, size = self.adb_pull_file(adb, serial, remote, self.app.cfg['max_package_bytes'])
                locals_to_remove.append(local)
                total += size
                if total > self.app.cfg['max_package_bytes']:
                    raise OverflowError('APK set exceeds the configured package transfer limit')
                pulled.append((remote, local))
            if len(pulled) == 1:
                payload = pulled[0][1]
                name = package + '.apk'
                content_type = 'application/vnd.android.package-archive'
            else:
                fd, payload = tempfile.mkstemp(prefix='adb-apks-', suffix='.zip', dir=STATE_ROOT)
                os.close(fd)
                locals_to_remove.append(payload)
                with zipfile.ZipFile(payload, 'w', compression=zipfile.ZIP_STORED) as archive:
                    for index, (remote, local) in enumerate(pulled):
                        basename = posixpath.basename(remote) or ('split-%d.apk' % index)
                        archive.write(local, arcname=('%03d-' % index) + basename)
                name = package + '-split-apks.zip'
                content_type = 'application/zip'
            size = os.path.getsize(payload)
            self.send_response(200)
            self.send_header('Content-Type', content_type)
            self.send_header('Content-Disposition', 'attachment; filename="%s"' % name)
            self.send_header('Content-Length', str(size))
            self.end_headers()
            with open(payload, 'rb') as handle:
                shutil.copyfileobj(handle, self.wfile, 65536)
        except ValueError as exc:
            return self._error(400, str(exc))
        except OverflowError as exc:
            return self._error(413, str(exc))
        except Exception as exc:
            return self._error(502, 'ADB APK download failed: ' + str(exc)[:500])
        finally:
            for path in locals_to_remove:
                try:
                    os.unlink(path)
                except OSError:
                    pass

    def adb_connect(self):
        req = self.app.read_json(self, 8192)
        pairing_code = req.get('pairing_code', '')
        try:
            endpoint = validate_adb_endpoint(req.get('endpoint'))
            pair_endpoint = req.get('pair_endpoint', '')
            adb = self.adb_binary()
            if not adb:
                return self._error(503, 'adb executable was not found on the NAS')
            if pair_endpoint or pairing_code:
                pair_endpoint = validate_adb_endpoint(pair_endpoint)
                if not isinstance(pairing_code, str) or not re.fullmatch(r'[0-9]{6}', pairing_code):
                    return self._error(400, 'Enter the six-digit Android pairing code')
                secret = bytearray(pairing_code.encode('ascii') + b'\n')
                try:
                    pair_output = run_capture([adb, 'pair', pair_endpoint], 35, secret)
                finally:
                    for index in range(len(secret)):
                        secret[index] = 0
                if 'successfully paired' not in pair_output.lower() and 'already paired' not in pair_output.lower():
                    return self._error(502, 'ADB pairing did not report success: ' + pair_output[-500:])
            connect_output = run_fixed([adb, 'connect', endpoint], 30)
            if 'failed to connect' in connect_output.lower() or 'unable to connect' in connect_output.lower():
                return self._error(502, connect_output[-500:])
            devices = self.adb_device_snapshot(adb)
            self.app.audit(self, 'adb_connect', endpoint, 'ok')
            req.clear()
            return write_json(self, 200, {'ok': True, 'message': connect_output[-500:], 'devices': devices})
        except ValueError as exc:
            return self._error(400, str(exc))
        except Exception as exc:
            return self._error(502, 'ADB connect failed: ' + str(exc)[:500])
        finally:
            pairing_code = None
            req.clear()

    def adb_disconnect(self):
        req = self.app.read_json(self, 4096)
        try:
            serial = validate_adb_serial(req.get('serial'))
            adb = self.adb_binary()
            if not adb:
                return self._error(503, 'adb executable was not found on the NAS')
            devices = self.adb_device_snapshot(adb)
            if not any(item['serial'] == serial for item in devices):
                return self._error(404, 'ADB device is not currently listed')
            output = run_fixed([adb, 'disconnect', serial], 20)
            self.app.audit(self, 'adb_disconnect', serial, 'ok')
            return write_json(self, 200, {'ok': True, 'message': output, 'devices': self.adb_device_snapshot(adb)})
        except ValueError as exc:
            return self._error(400, str(exc))
        except Exception as exc:
            return self._error(502, str(exc)[:500])

    def adb_open_webui(self):
        req = self.app.read_json(self, 4096)
        try:
            serial = validate_adb_serial(req.get('serial'))
            adb = self.adb_require_device(serial)
            def operate():
                return run_fixed([adb, '-s', serial, 'shell',
                    'am start -a android.intent.action.VIEW -d http://192.168.1.20:8888'], 25)
            job = self.app.start_job('Open FFP WebUI on Android device ' + serial, operate)
            self.app.audit(self, 'adb_open_webui', serial, 'started')
            return write_json(self, 202, job)
        except ValueError as exc:
            return self._error(400, str(exc))
        except Exception as exc:
            return self._error(502, 'ADB could not open the WebUI: ' + str(exc)[:400])
        finally:
            req.clear()

    def adb_server_action(self):
        req = self.app.read_json(self, 4096)
        if req.get('action') != 'restart' or req.get('confirm') != 'RESTART ADB SERVER':
            return self._error(400, 'Exact ADB server restart confirmation required')
        adb = self.adb_binary()
        if not adb:
            return self._error(503, 'adb executable was not found on the NAS')
        try:
            run_fixed([adb, 'kill-server'], 20)
            started = run_fixed([adb, 'start-server'], 30)
            devices = self.adb_device_snapshot(adb)
            self.app.audit(self, 'adb_server_restart', 'adb', 'ok')
            return write_json(self, 200, {'ok': True, 'message': started, 'devices': devices})
        except Exception as exc:
            self.app.audit(self, 'adb_server_restart', 'adb', 'failed')
            return self._error(502, str(exc)[:500])

    def adb_reboot_device(self):
        req = self.app.read_json(self, 4096)
        try:
            serial = validate_adb_serial(req.get('serial'))
            mode = req.get('mode')
            if mode not in ('system', 'recovery', 'bootloader', 'fastboot'):
                return self._error(400, 'Allowed reboot modes: system, recovery, bootloader, fastboot')
            phrase = 'REBOOT ' + mode.upper() + ' ' + serial
            if req.get('confirm') != phrase:
                return self._error(400, 'Exact device reboot confirmation required')
            adb = self.adb_require_device(serial)
            argv = [adb, '-s', serial, 'reboot']
            if mode != 'system':
                argv.append(mode)

            def operate():
                try:
                    output = run_fixed(argv, 30)
                    self.app.audit(self, 'adb_reboot_' + mode, serial, 'ok')
                    return 'ADB reboot requested: %s on %s.\n%s' % (mode, serial, output[-1000:])
                except Exception:
                    self.app.audit(self, 'adb_reboot_' + mode, serial, 'failed')
                    raise

            job = self.app.start_job('ADB reboot ' + mode + ' on ' + serial, operate)
            self.app.audit(self, 'adb_reboot_' + mode, serial, 'started')
            req.clear()
            return write_json(self, 202, job)
        except ValueError as exc:
            return self._error(400, str(exc))
        except Exception as exc:
            return self._error(502, 'ADB reboot failed: ' + str(exc)[:400])
        finally:
            req.clear()

    def adb_query_device_path(self):
        serial = validate_adb_serial(self.query_one('serial', ''))
        path = validate_adb_remote_path(self.query_one('path', '/sdcard'))
        adb = self.adb_require_device(serial)
        return adb, serial, path

    def adb_script_run(self):
        req = self.app.read_json(self, 8192)
        try:
            serial = validate_adb_serial(req.get('serial'))
            path = validate_adb_remote_path(req.get('path'))
            if not path.lower().endswith('.sh'):
                return self._error(415, 'Only .sh files can be executed from the Android file panel')
            phrase = 'RUN ANDROID SCRIPT ' + serial + ':' + path
            if req.get('confirm') != phrase:
                return self._error(400, 'Exact Android script-run confirmation required')
            adb = self.adb_require_device(serial)
            remote_command = 'sh ' + shlex.quote(path)
            job = self.app.start_job('ADB script ' + posixpath.basename(path),
                                     lambda: run_fixed([adb, '-s', serial, 'shell', remote_command], 300))
            self.app.audit(self, 'adb_script_run', serial + ':' + posixpath.basename(path), 'started')
            return write_json(self, 202, job)
        except ValueError as exc:
            return self._error(400, str(exc))
        except Exception as exc:
            return self._error(502, 'ADB script could not be started: ' + str(exc)[:400])
        finally:
            req.clear()

    def adb_files(self):
        try:
            adb, serial, path = self.adb_query_device_path()
            command = 'ls -1Ap ' + shlex.quote(path)
            output = run_fixed([adb, '-s', serial, 'shell', command], 20)
            entries = []
            for raw in output.splitlines():
                name = raw.rstrip('\r')
                if not name:
                    continue
                is_dir = name.endswith('/')
                name = name.rstrip('/') if is_dir else name
                if name in ('.', '..') or '/' in name or any(ord(ch) < 32 for ch in name):
                    continue
                entries.append({'name': name, 'directory': is_dir,
                                'text': not is_dir and os.path.splitext(name)[1].lower() in TEXT_EXTENSIONS})
            entries.sort(key=lambda item: (not item['directory'], item['name'].lower()))
            return write_json(self, 200, {'serial': serial, 'path': path, 'entries': entries})
        except ValueError as exc:
            return self._error(400, str(exc))
        except Exception as exc:
            return self._error(502, 'ADB directory listing failed: ' + str(exc)[:500])

    def adb_remote_size(self, adb, serial, path):
        quoted = shlex.quote(path)
        output = run_fixed([adb, '-s', serial, 'shell', 'test -f %s && wc -c < %s' % (quoted, quoted)], 20)
        match = re.search(r'\b([0-9]{1,16})\b', output)
        if not match:
            raise ValueError('ADB path is not a readable regular file')
        return int(match.group(1))

    def adb_temp_path(self):
        os.makedirs(STATE_ROOT, mode=0o700, exist_ok=True)
        fd, path = tempfile.mkstemp(prefix='adb-', suffix='.tmp', dir=STATE_ROOT)
        os.close(fd)
        os.unlink(path)
        return path

    def adb_pull_file(self, adb, serial, path, limit):
        size = self.adb_remote_size(adb, serial, path)
        if size > limit:
            raise OverflowError('Android file exceeds the configured transfer limit')
        local = self.adb_temp_path()
        try:
            run_fixed([adb, '-s', serial, 'pull', path, local], 300)
            st = os.lstat(local)
            if not stat.S_ISREG(st.st_mode) or st.st_size > limit:
                raise ValueError('ADB pull produced an invalid or oversized file')
            return local, st.st_size
        except Exception:
            try:
                os.unlink(local)
            except OSError:
                pass
            raise

    def adb_file_read(self):
        try:
            adb, serial, path = self.adb_query_device_path()
            if os.path.splitext(path)[1].lower() not in TEXT_EXTENSIONS:
                return self._error(415, 'Only recognized text-file extensions can be opened in the editor')
            local, _ = self.adb_pull_file(adb, serial, path, 1048576)
            try:
                with open(local, 'rb') as handle:
                    data = handle.read(1048577)
            finally:
                os.unlink(local)
            if len(data) > 1048576 or b'\x00' in data:
                return self._error(413, 'ADB text file is too large or binary')
            content = data.decode('utf-8')
            return write_json(self, 200, {'serial': serial, 'path': path, 'content': content})
        except UnicodeDecodeError:
            return self._error(415, 'ADB editor currently supports UTF-8 text files only')
        except ValueError as exc:
            return self._error(400, str(exc))
        except OverflowError as exc:
            return self._error(413, str(exc))
        except Exception as exc:
            return self._error(502, 'ADB file read failed: ' + str(exc)[:500])

    def adb_file_save(self):
        req = self.app.read_json(self, 1100000)
        try:
            serial = validate_adb_serial(req.get('serial'))
            path = validate_adb_remote_path(req.get('path'))
            content = req.get('content')
            if os.path.splitext(path)[1].lower() not in TEXT_EXTENSIONS:
                return self._error(415, 'Only recognized text-file extensions can be saved')
            if not isinstance(content, str) or len(content.encode('utf-8')) > 1048576 or '\x00' in content:
                return self._error(413, 'Text content exceeds the 1 MiB editor limit or contains NUL')
            if req.get('confirm') != 'SAVE ' + path:
                return self._error(400, 'Exact remote file-save confirmation required')
            adb = self.adb_require_device(serial)
            self.adb_remote_size(adb, serial, path)
            local = self.adb_temp_path()
            try:
                with open(local, 'wb') as handle:
                    handle.write(content.encode('utf-8'))
                run_fixed([adb, '-s', serial, 'push', local, path], 60)
            finally:
                try:
                    os.unlink(local)
                except OSError:
                    pass
            self.app.audit(self, 'adb_file_save', serial, 'ok')
            return write_json(self, 200, {'ok': True, 'path': path})
        except ValueError as exc:
            return self._error(400, str(exc))
        except Exception as exc:
            return self._error(502, 'ADB file save failed: ' + str(exc)[:500])
        finally:
            req.clear()

    def adb_file_download(self):
        local = None
        try:
            adb, serial, path = self.adb_query_device_path()
            local, size = self.adb_pull_file(adb, serial, path, self.app.cfg['max_upload_bytes'])
            name = re.sub(r'[^A-Za-z0-9._-]+', '_', posixpath.basename(path)) or 'download.bin'
            self.send_response(200)
            self.send_header('Content-Type', 'application/octet-stream')
            self.send_header('Content-Disposition', 'attachment; filename="%s"' % name)
            self.send_header('Content-Length', str(size))
            self.end_headers()
            with open(local, 'rb') as handle:
                shutil.copyfileobj(handle, self.wfile, 65536)
        except ValueError as exc:
            return self._error(400, str(exc))
        except OverflowError as exc:
            return self._error(413, str(exc))
        except Exception as exc:
            return self._error(502, 'ADB download failed: ' + str(exc)[:500])
        finally:
            if local:
                try:
                    os.unlink(local)
                except OSError:
                    pass

    def adb_file_preview(self):
        local = None
        try:
            adb, serial, path = self.adb_query_device_path()
            ext = os.path.splitext(path)[1].lower()
            if ext not in IMAGE_EXTENSIONS and ext not in VIDEO_EXTENSIONS:
                return self._error(415, 'Only supported image and video files may be previewed')
            size = self.adb_remote_size(adb, serial, path)
            if size > MAX_MEDIA_PREVIEW_BYTES:
                return self._error(413, 'Android preview files are limited to 32 MiB')
            local, _ = self.adb_pull_file(adb, serial, path, MAX_MEDIA_PREVIEW_BYTES)
            content_type = mimetypes.guess_type(path)[0] or 'application/octet-stream'
            if not content_type.startswith(('image/', 'video/')):
                return self._error(415, 'Unsupported Android preview media type')
            self.stream_file(local, content_type, inline=True, ranges=True,
                             download_name=posixpath.basename(path))
        except ValueError as exc:
            return self._error(400, str(exc))
        except OverflowError as exc:
            return self._error(413, str(exc))
        except Exception as exc:
            return self._error(502, 'Android media preview failed: ' + str(exc)[:500])
        finally:
            if local:
                try:
                    os.unlink(local)
                except OSError:
                    pass

    def adb_archive_selection(self):
        if self.app.demo:
            return self._error(423, 'Demo mode does not access Android devices')
        staging = archive_path = None
        try:
            req = self.app.read_json(self, 32768)
            serial = validate_adb_serial(req.get('serial'))
            paths = req.get('paths')
            if not isinstance(paths, list) or not paths or len(paths) > 100:
                return self._error(400, 'Select between 1 and 100 Android directory entries')
            paths = [validate_adb_remote_path(path) for path in paths]
            if len(set(paths)) != len(paths) or len({posixpath.dirname(path) for path in paths}) != 1:
                return self._error(400, 'Selection must contain unique Android items from one directory')
            adb = self.adb_require_device(serial)
            tmp_root = self.app.state_path('tmp')
            os.makedirs(tmp_root, mode=0o700, exist_ok=True)
            staging = tempfile.mkdtemp(prefix='adb-selection-', dir=tmp_root)
            total, count = 0, 0
            pulled = []
            for index, remote in enumerate(paths):
                basename = posixpath.basename(remote.rstrip('/')) or 'item'
                local = os.path.join(staging, basename)
                run_fixed([adb, '-s', serial, 'pull', remote, local], 300)
                pulled.append((local, basename))
            fd, archive_path = tempfile.mkstemp(prefix='adb-selection-', suffix='.zip', dir=tmp_root)
            os.close(fd)
            with zipfile.ZipFile(archive_path, 'w', compression=zipfile.ZIP_STORED) as archive:
                for root, dirs, files in os.walk(staging, topdown=True, followlinks=False):
                    dirs[:] = [name for name in dirs if not os.path.islink(os.path.join(root, name))]
                    for name in dirs + files:
                        local = os.path.join(root, name)
                        try:
                            st = os.lstat(local)
                        except OSError:
                            continue
                        if stat.S_ISLNK(st.st_mode):
                            continue
                        if stat.S_ISREG(st.st_mode):
                            total += st.st_size
                        elif not stat.S_ISDIR(st.st_mode):
                            continue
                        count += 1
                        if count > MAX_ARCHIVE_FILES or total > self.app.cfg['max_package_bytes']:
                            raise OverflowError('ADB selection exceeds the configured archive limits')
                        arcname = os.path.relpath(local, staging).replace(os.sep, '/')
                        archive.write(local, arcname=arcname)
            size = os.path.getsize(archive_path)
            if size > self.app.cfg['max_package_bytes']:
                raise OverflowError('ADB archive exceeds the configured transfer limit')
            self.send_response(200)
            self.send_header('Content-Type', 'application/zip')
            self.send_header('Content-Disposition', 'attachment; filename="android-selection.zip"')
            self.send_header('Content-Length', str(size))
            self.end_headers()
            with open(archive_path, 'rb') as archive:
                shutil.copyfileobj(archive, self.wfile, 65536)
        except OverflowError as exc:
            return self._error(413, str(exc))
        except ValueError as exc:
            return self._error(400, str(exc))
        except Exception as exc:
            return self._error(502, 'ADB selection archive failed: ' + str(exc)[:400])
        finally:
            if archive_path:
                try:
                    os.unlink(archive_path)
                except OSError:
                    pass
            if staging:
                shutil.rmtree(staging, ignore_errors=True)

    def adb_archive_upload(self):
        if self.app.demo:
            return self._error(423, 'Demo mode does not upload to Android devices')
        staging = None
        try:
            serial = validate_adb_serial(self.query_one('serial', ''))
            remote_dir = validate_adb_remote_path(self.query_one('path', ''))
            filename = self.query_one('name', '')
            confirm = self.query_one('confirm', '')
            supported = ('.zip', '.tar', '.tar.gz', '.tgz', '.tar.xz', '.txz')
            if not allowed_name(filename) or not filename.lower().endswith(supported):
                return self._error(400, 'Supported archive types: ZIP, TAR, TAR.GZ, TGZ, TAR.XZ, TXZ')
            if confirm != 'UPLOAD ARCHIVE ' + filename + ' TO ' + remote_dir:
                return self._error(400, 'Exact archive and Android destination confirmation required')
            adb = self.adb_require_device(serial)
            tmp_root = self.app.state_path('tmp')
            os.makedirs(tmp_root, mode=0o700, exist_ok=True)
            staging = tempfile.mkdtemp(prefix='adb-upload-', dir=tmp_root)
            archive_local = os.path.join(staging, 'upload-archive')
            size = self.app.stream_upload(self, archive_local, self.app.cfg['max_package_bytes'])
            extracted = os.path.join(staging, 'extracted')
            os.mkdir(extracted, 0o700)
            result = extract_archive_safe(archive_local, extracted, allow_state_destination=True)
            entries = sorted(os.listdir(extracted))
            if not entries:
                return self._error(400, 'Archive contains no uploadable files or folders')

            def operate():
                outputs = []
                try:
                    for name in entries:
                        local = os.path.join(extracted, name)
                        target = posixpath.join(remote_dir, name)
                        outputs.append(run_fixed([adb, '-s', serial, 'push', local, target], 600))
                    return 'Uploaded %d archive entries (%d files, %d directories, %d bytes expanded).\n%s' % (
                        len(entries), result['files'], result['directories'], result['bytes'], '\n'.join(outputs))
                finally:
                    shutil.rmtree(staging, ignore_errors=True)
            job = self.app.start_job('ADB archive upload ' + filename + ' to ' + serial, operate)
            self.app.audit(self, 'adb_archive_upload', serial + ':' + remote_dir, 'started bytes=' + str(size))
            staging = None
            return write_json(self, 202, job)
        except OverflowError as exc:
            return self._error(413, str(exc))
        except ValueError as exc:
            return self._error(400, str(exc))
        except Exception as exc:
            return self._error(502, 'ADB archive upload failed: ' + str(exc)[:500])
        finally:
            if staging:
                shutil.rmtree(staging, ignore_errors=True)

    def adb_file_upload(self):
        local = None
        try:
            serial = validate_adb_serial(self.query_one('serial', ''))
            directory = validate_adb_remote_path(self.query_one('path', ''))
            filename = self.query_one('filename', '')
            if not allowed_name(filename):
                return self._error(400, 'Invalid Android upload filename')
            target = posixpath.join(directory, filename)
            if self.query_one('confirm', '') != 'UPLOAD ' + target:
                return self._error(400, 'Exact remote upload confirmation required')
            adb = self.adb_require_device(serial)
            local = self.app.state_path('adb-upload-' + uuid.uuid4().hex)
            count = self.app.stream_upload(self, local, self.app.cfg['max_upload_bytes'])
            result = run_fixed([adb, '-s', serial, 'push', local, target], 300)
            self.app.audit(self, 'adb_file_upload', serial, 'ok')
            return write_json(self, 200, {'ok': True, 'path': target, 'bytes': count, 'message': result[-500:]})
        except OverflowError as exc:
            return self._error(413, str(exc))
        except ValueError as exc:
            return self._error(400, str(exc))
        except Exception as exc:
            return self._error(502, 'ADB upload failed: ' + str(exc)[:500])
        finally:
            if local:
                try:
                    os.unlink(local)
                except OSError:
                    pass

    def adb_file_copy(self):
        req = self.app.read_json(self, 8192)
        local = None
        try:
            serial = validate_adb_serial(req.get('serial'))
            source = validate_adb_remote_path(req.get('source'))
            destination = validate_adb_remote_path(req.get('destination'))
            if source == destination:
                return self._error(400, 'Source and destination are identical')
            confirm = 'COPY ' + source + ' -> ' + destination
            if req.get('confirm') != confirm:
                return self._error(400, 'Exact remote file-copy confirmation required')
            adb = self.adb_require_device(serial)
            def operate():
                local_path = None
                try:
                    local_path, size = self.adb_pull_file(adb, serial, source, self.app.cfg['max_upload_bytes'])
                    output = run_fixed([adb, '-s', serial, 'push', local_path, destination], 300)
                    self.app.audit(self, 'adb_file_copy', serial, 'ok')
                    return 'Copied %d bytes from %s to %s\n%s' % (size, source, destination, output[-500:])
                finally:
                    if local_path:
                        try:
                            os.unlink(local_path)
                        except OSError:
                            pass
            job = self.app.start_job('ADB copy ' + source + ' -> ' + destination, operate)
            self.app.audit(self, 'adb_file_copy', serial, 'started')
            req.clear()
            return write_json(self, 202, job)
        except ValueError as exc:
            return self._error(400, str(exc))
        except OverflowError as exc:
            return self._error(413, str(exc))
        except Exception as exc:
            return self._error(502, 'ADB file copy failed: ' + str(exc)[:500])
        finally:
            req.clear()
