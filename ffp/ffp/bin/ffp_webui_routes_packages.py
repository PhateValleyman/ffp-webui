# FFP WebUI backend: package, Zypkg, self-update and job API routes.
# Handler mixin split from the former ffp-webui monolith; behavior is unchanged.
from ffp_webui_common import *  # noqa: F401,F403
from ffp_webui_backend import *  # noqa: F401,F403
from ffp_webui_terminal import TerminalManager, TerminalSession  # noqa: F401


class PackageRoutes(object):
    def package_upload(self):
        if not self.app.require_live(self):
            return
        params = parse_qs(urlsplit(self.path).query, keep_blank_values=True)
        if set(params) != set(['name']) or len(params['name']) != 1:
            return self._error(400, 'Upload requires exactly one name query value')
        name = safe_filename(params['name'][0])
        if not name or not name.lower().endswith(('.txz', '.tgz')):
            return self._error(400, 'Only .txz and .tgz packages are accepted')
        try:
            os.makedirs(self.app.state_path('packages'), mode=0o700, exist_ok=True)
            dest = self.app.state_path('packages', name)
            size = self.app.stream_upload(self, dest, self.app.cfg['max_package_bytes'])
            digest = sha256_file(dest)
            self.app.audit(self, 'package_upload', name, 'staged')
            return write_json(self, 201, {'name': name, 'path': dest, 'size': size, 'sha256': digest, 'source': 'staging WebUI'})
        except OverflowError:
            raise
        except FileExistsError:
            return self._error(409, 'Package already exists in staging')
        except ValueError as exc:
            return self._error(400, str(exc))
        except Exception:
            return self._error(502, 'Package upload failed')

    def zypkg_cli(self, command, timeout=45):
        zysh = command_path('zysh')
        if not zysh:
            raise RuntimeError('zysh is unavailable; Zypkg cannot be queried')
        return run_fixed([zysh, '-e', command], timeout)

    def zypkg_query(self):
        params = parse_qs(urlsplit(self.path).query, keep_blank_values=True)
        view_values = params.pop('view', [])
        if len(view_values) != 1 or params.keys() - {'name', 'group'}:
            return self._error(400, 'Provide one supported Zypkg query view')
        view = view_values[0]
        commands = {
            'all': 'zy-pkgs query all',
            'newver': 'zy-pkgs query newver',
            'status': 'zy-pkgs query status',
            'built-in': 'zy-pkgs query built-in',
            'freespace': 'zy-pkgs query freespace',
            'progress': 'zy-pkgs update-list showProgress',
        }
        if view in ('package', 'group'):
            field = 'name' if view == 'package' else 'group'
            values = params.pop(field, [])
            if params or len(values) != 1:
                return self._error(400, 'Provide exactly one Zypkg package or group name')
            pattern = ZYPKG_NAME_RE if view == 'package' else GROUP_RE
            if not pattern.fullmatch(values[0]):
                return self._error(400, 'Invalid Zypkg package or group name')
            command = 'zy-pkgs query "%s"' % values[0] if view == 'package' else 'zy-pkgs query group "%s"' % values[0]
        else:
            if params or view not in commands:
                return self._error(400, 'Unsupported Zypkg query view')
            command = commands[view]
        if self.app.demo:
            return write_json(self, 200, {'available': False, 'demo': True, 'view': view,
                'command': command, 'output': '', 'error': 'Demo mode does not query NAS packages.'})
        try:
            output = self.zypkg_cli(command)
            return write_json(self, 200, {'available': True, 'demo': False, 'view': view,
                'command': command, 'output': output, 'error': ''})
        except Exception as exc:
            return write_json(self, 200, {'available': False, 'demo': False, 'view': view,
                'command': command, 'output': '', 'error': str(exc)[:500]})

    def zypkg_action(self):
        req = self.app.read_json(self, 4096)
        if set(req) != {'action', 'name', 'version', 'confirm'}:
            return self._error(400, 'Zypkg action requires action, name, version, and confirm')
        action, name, version = req.get('action'), req.get('name'), req.get('version')
        if not isinstance(name, str) or not ZYPKG_NAME_RE.fullmatch(name):
            return self._error(400, 'Invalid Zypkg package name')
        if not isinstance(version, str):
            return self._error(400, 'Invalid Zypkg package version')
        if action in ('install', 'uninstall'):
            if not ZYPKG_VERSION_RE.fullmatch(version):
                return self._error(400, 'Install and uninstall require a safe package version')
            expected = '%s %s %s' % (action.upper(), name, version)
            if action == 'install':
                command = 'zy-pkgs install "%s" %s' % (name, version)
            else:
                command = 'zy-pkgs uninstall "%s" "%s"' % (name, version)
        elif action in ('update', 'enable', 'disable'):
            if version:
                return self._error(400, 'This Zypkg action does not accept a package version')
            expected = '%s %s' % (action.upper(), name)
            command = 'zy-pkgs %s "%s"' % (action, name)
        else:
            return self._error(400, 'Unsupported Zypkg action')
        if req.get('confirm') != expected:
            return self._error(400, 'Exact Zypkg action confirmation required')
        try:
            job = self.app.start_job('zy-pkgs ' + action + ' ' + name,
                lambda: self.zypkg_cli(command, self.app.cfg['operation_timeout_seconds']))
        except Exception as exc:
            return self._error(409, str(exc)[:300])
        self.app.audit(self, 'zypkg_' + action, name, 'started')
        req.clear()
        return write_json(self, 202, job)

    def zypkg_update_list(self):
        req = self.app.read_json(self, 4096)
        confirm = 'UPDATE ZYPKG LISTS'
        if set(req) != {'confirm'} or req.get('confirm') != confirm:
            return self._error(400, 'Exact Zypkg list-update confirmation required')
        command = 'zy-pkgs update-list start'
        try:
            job = self.app.start_job('zy-pkgs update-list start',
                lambda: self.zypkg_cli(command, self.app.cfg['operation_timeout_seconds']))
        except Exception as exc:
            return self._error(409, str(exc)[:300])
        self.app.audit(self, 'zypkg_update_list', 'repository indexes', 'started')
        req.clear()
        return write_json(self, 202, job)

    def package_fetch(self):
        if not self.app.require_live(self):
            return
        req = self.app.read_json(self, 8192)
        raw, expected = req.get('url', ''), req.get('sha256', '')
        if not isinstance(expected, str) or not SHA_RE.match(expected):
            return self._error(400, 'Provide an independently obtained 64-character SHA-256')
        u = urlsplit(raw)
        if u.scheme != 'https' or not u.hostname or u.username or u.password or u.fragment or (u.port and u.port != 443):
            return self._error(400, 'Use a direct HTTPS URL without credentials, fragments, or nonstandard ports')
        name = safe_filename(os.path.basename(u.path))
        if not name or not name.lower().endswith(('.txz', '.tgz')):
            return self._error(400, 'URL path must end with .txz or .tgz')
        try:
            addresses = resolve_public(u.hostname)
            os.makedirs(self.app.state_path('packages'), mode=0o700, exist_ok=True)
            dest = self.app.state_path('packages', name)
            # Resolve once, pin the socket to a vetted public IP, retain TLS hostname verification, and never follow redirects.
            conn = None
            last_error = None
            for address in addresses:
                try:
                    conn = PinnedHTTPSConnection(u.hostname, 443, address, 15)
                    target = u.path or '/'
                    if u.query:
                        target += '?' + u.query
                    conn.request('GET', target, headers={'User-Agent': 'FFP-WebUI-package-fetch/0.1'})
                    response = conn.getresponse()
                    if response.status < 200 or response.status >= 300:
                        raise ValueError('download failed; redirects are not followed')
                    length = response.getheader('Content-Length')
                    if length and int(length) > self.app.cfg['max_package_bytes']:
                        raise ValueError('package exceeds size limit')
                    copy_exclusive(response, dest, self.app.cfg['max_package_bytes'])
                    break
                except Exception as exc:
                    last_error = exc
                    if conn:
                        conn.close()
                    conn = None
            if conn is None:
                raise last_error or ValueError('download failed')
            conn.close()
            actual = sha256_file(dest)
            if actual.lower() != expected.lower():
                os.unlink(dest)
                return self._error(422, 'SHA-256 mismatch; downloaded file was removed')
            self.app.audit(self, 'package_download', name, 'verified')
            return write_json(self, 201, {'name': name, 'path': dest, 'size': os.path.getsize(dest), 'sha256': actual, 'source': 'HTTPS staging'})
        except FileExistsError:
            return self._error(409, 'Package already exists in staging')
        except Exception:
            try:
                if 'dest' in locals() and os.path.exists(dest):
                    os.unlink(dest)
            except Exception:
                pass
            self.app.audit(self, 'package_download', name, 'failed')
            return self._error(502, 'HTTPS package fetch failed safely')

    def package_inventory_names(self):
        funpkg = command_path('funpkg')
        if not funpkg:
            raise RuntimeError('funpkg is unavailable')
        output = run_fixed([funpkg, '-q', '.'], 20)
        names = [line.strip() for line in output.splitlines() if line.strip()]
        return funpkg, names

    def package_catalog_rows(self):
        slacker = command_path('slacker')
        if not slacker:
            raise RuntimeError('slacker is unavailable; repository catalog cannot be queried')
        report = run_capture_limited([slacker, '-a', '-F', '-c'], 60, 4 * 1024 * 1024)
        rows = []
        seen = set()
        for line in report.decode('utf-8', 'replace').splitlines():
            fields = line.split(None, 4)
            if len(fields) != 5 or fields[0] not in ('I', 'i', 'u'):
                continue
            status, name, installed, available, location = fields
            if not allowed_name(name) or not allowed_name(available) or not location:
                continue
            key = (name, available, location)
            if key in seen:
                continue
            seen.add(key)
            rows.append({'status': status, 'name': name, 'installed': installed,
                         'available': available, 'location': location})
            if len(rows) >= 20000:
                raise RuntimeError('slacker catalog exceeds 20000 entries')
        try:
            removed = run_capture_limited([slacker, '-r', '-F', '-c'], 60, 2 * 1024 * 1024)
            for line in removed.decode('utf-8', 'replace').splitlines():
                fields = line.split(None, 4)
                if len(fields) != 5 or fields[0] != 'o':
                    continue
                status, name, installed, _available, _location = fields
                if not allowed_name(name) or not allowed_name(installed):
                    continue
                key = (name, installed, '')
                if key not in seen:
                    seen.add(key)
                    rows.append({'status': 'o', 'name': name, 'installed': installed,
                                 'available': '', 'location': ''})
        except Exception:
            pass
        return rows

    def package_catalog(self):
        if self.app.demo:
            return write_json(self, 200, {'available': False, 'rows': [],
                'note': 'Demo režim nečte repozitáře ani katalog balíčků.'})
        try:
            rows = self.package_catalog_rows()
            try:
                updated = datetime.utcfromtimestamp(os.path.getmtime(os.path.join(SLACKER_CACHE_DIR, 'available'))).isoformat() + 'Z'
            except OSError:
                updated = ''
            return write_json(self, 200, {'available': True, 'rows': rows, 'updated': updated,
                'note': 'Stavy pocházejí ze slacker reportu. FFP 0.7 nemá automatické řešení závislostí ani podepsané indexy.'})
        except Exception as exc:
            return write_json(self, 200, {'available': False, 'rows': [],
                'note': 'Katalog není dostupný: ' + str(exc)[:400]})

    def package_catalog_update(self):
        req = self.app.read_json(self, 4096)
        if req.get('confirm') != 'UPDATE FFP PACKAGE LISTS':
            return self._error(400, 'Exact package-index update confirmation required')
        slacker = command_path('slacker')
        if not slacker:
            return self._error(503, 'slacker was not found')
        def operate():
            return run_fixed([slacker, '-U'], 600)
        try:
            job = self.app.start_job('slacker -U (update package lists)', operate)
        except Exception as exc:
            return self._error(409, str(exc))
        self.app.audit(self, 'package_catalog_update', '/ffp/funpkg/cache/available', 'started')
        req.clear()
        return write_json(self, 202, job)

    def package_site_roots(self):
        roots = {}
        with open(SLACKER_SITES_FILE, 'r', encoding='utf-8', errors='replace') as handle:
            for line in handle:
                stripped = line.strip()
                if not stripped or stripped.startswith('#'):
                    continue
                fields = stripped.split()
                if len(fields) < 2 or not re.match(r'^[a-z][a-z0-9_-]{0,31}$', fields[0]):
                    continue
                roots[fields[0]] = fields[1]
        return roots

    def package_catalog_item(self, location):
        if not isinstance(location, str) or ':' not in location:
            raise ValueError('Invalid slacker repository location')
        site, relative = location.split(':', 1)
        if not re.match(r'^[a-z][a-z0-9_-]{0,31}$', site):
            raise ValueError('Invalid slacker repository name')
        relative = relative.lstrip('/')
        while relative.startswith('./'):
            relative = relative[2:]
        clean = posixpath.normpath(relative)
        if not clean or clean == '.' or clean.startswith('../') or clean.startswith('/') or '\\' in clean:
            raise ValueError('Invalid package path from the repository index')
        parts = clean.split('/')
        if any(part in ('', '.', '..') for part in parts):
            raise ValueError('Unsafe package path from the repository index')
        basename = parts[-1]
        if not allowed_name(basename) or not basename.lower().endswith(('.txz', '.tgz')):
            raise ValueError('Repository index does not name a supported FFP archive')
        roots = self.package_site_roots()
        if site not in roots:
            raise ValueError('Repository is no longer present in /ffp/etc/funpkg/sites')
        return site, clean, roots[site], basename

    def package_catalog_checksum(self, site, relative):
        path = os.path.join(SLACKER_CACHE_DIR, site, 'CHECKSUMS.md5')
        st = os.lstat(path)
        if not stat.S_ISREG(st.st_mode) or stat.S_ISLNK(st.st_mode) or st.st_size > 64 * 1024 * 1024:
            raise ValueError('Cached repository CHECKSUMS.md5 is missing or invalid; refresh package lists first')
        expected = ''
        with open(path, 'r', encoding='ascii', errors='replace') as handle:
            for line in handle:
                fields = line.strip().split(None, 1)
                if len(fields) != 2 or not re.match(r'^[a-fA-F0-9]{32}$', fields[0]):
                    continue
                filename = fields[1].lstrip('*').strip()
                while filename.startswith('./'):
                    filename = filename[2:]
                if posixpath.normpath(filename) == relative:
                    expected = fields[0].lower()
                    break
        if not expected:
            raise ValueError('Package has no matching MD5 entry in the cached repository index')
        return expected

    def download_catalog_package(self, row):
        site, relative, root_url, basename = self.package_catalog_item(row['location'])
        expected = self.package_catalog_checksum(site, relative)
        cache_root = os.path.realpath(SLACKER_CACHE_DIR)
        cache_path = os.path.join(SLACKER_CACHE_DIR, site, *relative.split('/'))
        if os.path.lexists(cache_path):
            cached_st = os.lstat(cache_path)
            if stat.S_ISREG(cached_st.st_mode) and not stat.S_ISLNK(cached_st.st_mode):
                if md5_file(cache_path) == expected:
                    return cache_path
        cache_parent = os.path.dirname(cache_path)
        current = SLACKER_CACHE_DIR
        for component in [site] + relative.split('/')[:-1]:
            current = os.path.join(current, component)
            if os.path.lexists(current):
                part_st = os.lstat(current)
                if not stat.S_ISDIR(part_st.st_mode) or stat.S_ISLNK(part_st.st_mode):
                    raise ValueError('Slacker cache contains an unsafe non-directory component')
            else:
                os.mkdir(current, 0o700)
        real_parent = os.path.realpath(cache_parent)
        if os.path.commonpath((cache_root, real_parent)) != cache_root:
            raise ValueError('Slacker cache path escaped its root')
        temp = cache_path + '.webui-' + uuid.uuid4().hex
        scheme = urlsplit(root_url).scheme.lower()
        source_url = root_url.rstrip('/') + '/' + relative
        try:
            if scheme in ('http', 'https', 'ftp'):
                class NoRedirect(urllib.request.HTTPRedirectHandler):
                    def redirect_request(self, req, fp, code, msg, headers, newurl):
                        return None
                opener = urllib.request.build_opener(NoRedirect())
                request = urllib.request.Request(source_url, headers={'User-Agent': 'FFP-WebUI/' + WEBUI_VERSION})
                with opener.open(request, timeout=45) as response:
                    length = response.headers.get('Content-Length')
                    if length and int(length) > self.app.cfg['max_package_bytes']:
                        raise ValueError('Package archive exceeds configured limit')
                    fd = os.open(temp, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
                    total = 0
                    with os.fdopen(fd, 'wb') as output:
                        while True:
                            chunk = response.read(65536)
                            if not chunk:
                                break
                            total += len(chunk)
                            if total > self.app.cfg['max_package_bytes']:
                                raise ValueError('Package archive exceeds configured limit')
                            output.write(chunk)
                        output.flush()
                        os.fsync(output.fileno())
            elif scheme == 'rsync':
                rsync = command_path('rsync')
                if not rsync:
                    raise ValueError('The configured rsync repository requires an rsync client that is not installed')
                run_fixed([rsync, '-q', '--', source_url, temp], 600)
                if os.path.getsize(temp) > self.app.cfg['max_package_bytes']:
                    raise ValueError('Package archive exceeds configured limit')
            elif not scheme and root_url.startswith('/'):
                source = os.path.join(root_url, *relative.split('/'))
                root_real = os.path.realpath(root_url)
                source_real = os.path.realpath(source)
                if os.path.commonpath((root_real, source_real)) != root_real:
                    raise ValueError('Local repository package path escaped its root')
                source_st = os.lstat(source)
                if not stat.S_ISREG(source_st.st_mode) or stat.S_ISLNK(source_st.st_mode):
                    raise ValueError('Local repository archive is not a regular file')
                copy_exclusive(source, temp, self.app.cfg['max_package_bytes'])
            elif scheme == 'srsync':
                raise ValueError('The configured srsync repository scheme is not implemented by the archived slacker downloader; WebUI will not guess a replacement protocol')
            else:
                raise ValueError('Unsupported configured repository protocol: ' + (scheme or 'local path'))
            if md5_file(temp) != expected:
                raise ValueError('Downloaded package MD5 does not match repository CHECKSUMS.md5')
            os.rename(temp, cache_path)
            return cache_path
        except Exception:
            try:
                os.unlink(temp)
            except OSError:
                pass
            raise

    def package_catalog_action(self):
        req = self.app.read_json(self, 8192)
        action = req.get('action', '')
        name = req.get('name', '')
        if action not in ('install', 'upgrade', 'reinstall', 'remove'):
            return self._error(400, 'Allowed catalog actions: install, upgrade, reinstall, remove')
        if not isinstance(name, str) or not allowed_name(name) or '/' in name:
            return self._error(400, 'Invalid catalog package name')
        try:
            rows = self.package_catalog_rows()
        except Exception as exc:
            return self._error(503, 'Cannot validate the current package catalog: ' + str(exc)[:300])
        available = req.get('available', '')
        location = req.get('location', '')
        row = next((item for item in rows if item['name'] == name and
                    item['available'] == available and item['location'] == location), None)
        if action == 'remove':
            installed = req.get('installed', '')
            row = next((item for item in rows if item['name'] == name and
                        item['installed'] == installed and item['status'] in ('I', 'u', 'o')), None)
            if row is None:
                return self._error(404, 'Installed package is no longer present in the slacker report')
            phrase = 'REMOVE ' + row['installed']
            if req.get('confirm') != phrase:
                return self._error(400, 'Exact installed package removal confirmation required')
            funpkg = command_path('funpkg')
            if not funpkg:
                return self._error(503, 'funpkg was not found')
            argv = [funpkg, '-r', row['installed']]
        else:
            if row is None:
                return self._error(404, 'The selected package/version is no longer in the current repository catalog')
            allowed_status = {'install': ('i',), 'upgrade': ('u',), 'reinstall': ('I', 'u')}
            if row['status'] not in allowed_status[action]:
                return self._error(409, 'The package status changed; refresh the catalog before acting')
            phrase = action.upper() + ' ' + name + ' ' + row['available']
            if req.get('confirm') != phrase:
                return self._error(400, 'Exact package/version confirmation required')
            funpkg = command_path('funpkg')
            if not funpkg:
                return self._error(503, 'funpkg was not found')
        if action != 'remove':
            def operate():
                archive = self.download_catalog_package(row)
                flag = {'install': '-i', 'reinstall': '-I', 'upgrade': '-u'}[action]
                return run_fixed([funpkg, flag, archive], self.app.cfg['operation_timeout_seconds'])
        else:
            def operate():
                return run_fixed(argv, self.app.cfg['operation_timeout_seconds'])
        try:
            job = self.app.start_job('slacker catalog ' + action + ' ' + name, operate)
        except Exception as exc:
            return self._error(409, str(exc))
        self.app.audit(self, 'package_catalog_' + action, name, 'started')
        req.clear()
        return write_json(self, 202, job)

    def package_detail(self):
        if self.app.demo:
            return self._error(423, 'Package details are unavailable in demo mode')
        try:
            name = self.query_one('name', '')
            if not allowed_name(name) or '/' in name or name in ('.', '..'):
                return self._error(400, 'Invalid installed package name')
            _, names = self.package_inventory_names()
            if name not in names:
                return self._error(404, 'Package is not in the current funpkg -q . inventory')
            root = PACKAGE_DB_DIR
            manifest = os.path.join(root, name)
            root_st = os.lstat(root)
            if not stat.S_ISDIR(root_st.st_mode) or stat.S_ISLNK(root_st.st_mode):
                return write_json(self, 200, {'name': name, 'available': False, 'file_count': 0, 'files': [],
                    'note': 'The installed FFP package database directory is not a regular directory.'})
            if os.path.dirname(os.path.realpath(manifest)) != os.path.realpath(root):
                return self._error(400, 'Package manifest path escaped the installed package database')
            fd = os.open(manifest, os.O_RDONLY | getattr(os, 'O_NOFOLLOW', 0))
            st = os.fstat(fd)
            if not stat.S_ISREG(st.st_mode) or st.st_size > 8 * 1024 * 1024:
                os.close(fd)
                return self._error(413, 'Package manifest is not a bounded regular file')
            files = []
            with os.fdopen(fd, 'r', encoding='utf-8', errors='replace') as handle:
                for line in handle:
                    item = line.rstrip('\r\n')
                    if not item or len(item) > 4096 or any(ord(ch) < 32 for ch in item):
                        continue
                    files.append(item)
                    if len(files) >= 50000:
                        return self._error(413, 'Package manifest exceeds 50000 entries')
            return write_json(self, 200, {'name': name, 'available': True,
                'source': manifest, 'file_count': len(files), 'files': files,
                'note': 'Paths are read from the installed FFP package database; dependency metadata is not provided.'})
        except FileNotFoundError:
            name = locals().get('name', '')
            return write_json(self, 200, {'name': name, 'available': False, 'file_count': 0, 'files': [],
                'note': 'Installed package database manifest /ffp/var/packages/<package> was not found.'})
        except ValueError as exc:
            return self._error(400, str(exc))
        except Exception as exc:
            return self._error(503, 'Could not read installed package details: ' + str(exc)[:400])

    def package_uninstall(self):
        req = self.app.read_json(self, 8192)
        name = req.get('name', '')
        if not isinstance(name, str) or not allowed_name(name) or '/' in name or name in ('.', '..'):
            return self._error(400, 'Invalid installed package name')
        phrase = 'REMOVE ' + name
        if req.get('confirm') != phrase:
            return self._error(400, 'Exact installed package removal confirmation required')
        try:
            funpkg, installed = self.package_inventory_names()
        except Exception as exc:
            return self._error(503, 'Could not verify the installed package list: ' + str(exc)[:300])
        if name not in installed:
            return self._error(404, 'Package is not in the current funpkg -q . inventory')
        kind = 'funpkg -r ' + name
        def operate():
            return run_fixed([funpkg, '-r', name], self.app.cfg['operation_timeout_seconds'])
        try:
            job = self.app.start_job(kind, operate)
        except Exception as exc:
            return self._error(409, str(exc))
        self.app.audit(self, 'package_uninstall', name, 'started')
        req.clear()
        return write_json(self, 202, job)

    def self_update_install(self):
        if not self.app.require_live(self):
            return
        req = self.app.read_json(self, 8192)
        if any(key != 'confirm' for key in req):
            return self._error(400, 'Only an exact update confirmation is accepted')
        try:
            target = self.app.self_updater.verified_install_target()
        except Exception:
            return self._error(409, 'No verified GitHub installer is ready, or its contents changed')
        confirm = 'UPGRADE ' + target['asset_name']
        if req.get('confirm') != confirm:
            return self._error(400, 'Exact verified update confirmation required')
        try:
            package = self.app.package_path(target['path'])
            if package != target['path']:
                raise ValueError('staged path changed')
        except Exception:
            return self._error(409, 'Verified staged installer is no longer available')
        actual = sha256_file(package)
        if actual.lower() != target['sha256']:
            return self._error(422, 'Verified installer SHA-256 changed; funpkg was not run')
        funpkg = command_path('funpkg')
        if not funpkg:
            return self._error(503, 'funpkg was not found')
        # On the target FFP funpkg, a new full package name is installed with -i;
        # -u reports "Not installed" for a version not already in its inventory.
        kind = 'funpkg -i verified ' + target['asset_name']
        def operate():
            output = run_fixed([funpkg, '-i', package], self.app.cfg['operation_timeout_seconds'])
            installed_output = run_fixed([funpkg, '-q', '.'], 20)
            expected_name = target['asset_name'][:-4]
            installed_names = {line.strip() for line in installed_output.splitlines() if line.strip()}
            if expected_name not in installed_names:
                raise RuntimeError('funpkg did not report the FFP-WebUI update as installed')
            return output
        try:
            job = self.app.start_job(kind, operate)
        except Exception as exc:
            return self._error(409, str(exc)[:300])
        self.app.audit(self, 'package_self_update', target['asset_name'], 'started')
        req.clear()
        return write_json(self, 202, job)

    def package_action(self):
        if not self.app.require_live(self):
            return
        req = self.app.read_json(self, 8192)
        action, raw, expected = req.get('action', ''), req.get('path', ''), req.get('sha256', '')
        try:
            path = self.app.package_path(raw)
        except Exception:
            return self._error(400, 'Package is outside configured package roots')
        if not isinstance(expected, str) or not SHA_RE.match(expected):
            return self._error(400, 'Provide a SHA-256 checksum')
        actual = sha256_file(path)
        if actual.lower() != expected.lower():
            return self._error(422, 'SHA-256 mismatch; funpkg was not run')
        if req.get('confirm') != action.upper() + ' ' + os.path.basename(path):
            return self._error(400, 'Exact action and archive confirmation required')
        if action == 'backup':
            try:
                target_dir = self.app.state_path('backups', 'packages')
                os.makedirs(target_dir, mode=0o700, exist_ok=True)
                name = 'package-' + datetime.utcnow().strftime('%Y%m%dT%H%M%SZ') + '-' + uuid.uuid4().hex[:16] + '-' + os.path.basename(path)
                dest = os.path.join(target_dir, name)
                copy_exclusive(path, dest, self.app.cfg['max_package_bytes'])
                self.app.audit(self, 'package_backup', os.path.basename(path), 'ok')
                return write_json(self, 200, {'backup': dest, 'sha256': actual})
            except Exception:
                return self._error(502, 'Package backup failed')
        # Target funpkg help confirms: -i install, -I reinstall, -u upgrade, -r remove.
        flags = {'install': '-i', 'reinstall': '-I', 'upgrade': '-u', 'remove': '-r'}
        if action not in flags:
            return self._error(400, 'Allowed actions: install, reinstall, remove, backup')
        funpkg = command_path('funpkg')
        if not funpkg:
            return self._error(503, 'funpkg was not found')
        kind = 'funpkg ' + flags[action] + ' ' + os.path.basename(path)
        def operate():
            return run_fixed([funpkg, flags[action], path], self.app.cfg['operation_timeout_seconds'])
        try:
            job = self.app.start_job(kind, operate)
        except Exception as exc:
            return self._error(409, str(exc))
        self.app.audit(self, 'package_' + action, os.path.basename(path), 'started')
        return write_json(self, 202, job)

    def job_get(self, jid):
        if not jid or '/' in jid or not re.match(r'^[A-Fa-f0-9]+$', jid):
            return self._error(400, 'Invalid job ID')
        with self.app.job_lock:
            job = self.app.jobs.get(jid)
            if job is None:
                return self._error(404, 'Job not found')
            return write_json(self, 200, dict(job))
