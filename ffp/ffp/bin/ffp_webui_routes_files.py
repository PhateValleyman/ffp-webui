# FFP WebUI backend: file manager API routes.
# Handler mixin split from the former ffp-webui monolith; behavior is unchanged.
from ffp_webui_common import *  # noqa: F401,F403
from ffp_webui_backend import *  # noqa: F401,F403
from ffp_webui_terminal import TerminalManager, TerminalSession  # noqa: F401


class FileRoutes(object):
    def files_list(self):
        q = parse_qs(urlsplit(self.path).query)
        raw = q.get('path', [FILE_MANAGER_ROOT])[0]
        if self.app.demo:
            clean = os.path.normpath(raw)
            entries = []
            if clean == '/':
                entries = [{'name': n, 'path': '/' + n, 'directory': True, 'symlink': False, 'size': 0, 'modified': '', 'mode': 'drwxr-xr-x', 'editable': False} for n in ('bin', 'etc', 'ffp', 'home', 'tmp', 'usr', 'var')]
            elif clean == '/ffp':
                entries = [{'name': n, 'path': '/ffp/' + n, 'directory': True, 'symlink': False, 'size': 0, 'modified': '', 'mode': 'drwxr-xr-x', 'editable': False} for n in ('bin', 'etc', 'home', 'start', 'var')]
            parent = '' if clean == '/' else os.path.dirname(clean)
            return write_json(self, 200, {'path': clean, 'parent': parent, 'entries': entries, 'demo': True})
        try:
            path = self.app.secure_path(raw, False)
            if not os.path.isdir(path):
                return self._error(404, 'Directory not found')
            names = os.listdir(path)
        except Exception:
            return self._error(400, 'Directory is unavailable or outside allowed root')
        logical = os.path.normpath(raw)
        entries = []
        for name in names:
            if name.startswith('.ffp-webui-upload-') or name.startswith('.ffp-webui-sshd-check-'):
                continue
            child = os.path.join(path, name)
            logical_child = os.path.join(logical, name)
            if (is_state_path(child) or
                    is_sensitive(logical_child) or is_sensitive(child)):
                continue
            try:
                st = os.lstat(child)
            except Exception:
                continue
            symlink = stat.S_ISLNK(st.st_mode)
            ffp_alias = logical == '/' and name == 'ffp' and symlink
            if ffp_alias:
                try:
                    target_st = os.stat(child)
                    ffp_alias = stat.S_ISDIR(target_st.st_mode)
                except OSError:
                    ffp_alias = False
            if ffp_alias:
                st = target_st
                symlink = False
            directory = ffp_alias or (stat.S_ISDIR(st.st_mode) and not symlink)
            try:
                modified = datetime.utcfromtimestamp(st.st_mtime).isoformat() + 'Z'
            except Exception:
                modified = ''
            regular = not symlink and stat.S_ISREG(st.st_mode)
            entries.append({'name': name, 'path': logical_child, 'directory': directory, 'regular': regular, 'symlink': symlink, 'size': st.st_size, 'modified': modified, 'mode': human_mode(st.st_mode), 'editable': (regular and is_text_editable_path(logical_child))})
        entries.sort(key=lambda x: (not x['directory'], x['name'].lower()))
        display = logical
        parent = '' if display == '/' else os.path.dirname(display)
        return write_json(self, 200, {'path': display, 'parent': parent, 'entries': entries})

    def file_read(self):
        if self.app.demo:
            return self._error(423, 'Demo mode does not read host files')
        raw = parse_qs(urlsplit(self.path).query).get('path', [''])[0]
        try:
            fixed_profile = is_fixed_environment_profile(raw)
            path = self.app.secure_path(raw, allow_missing=fixed_profile)
            if not os.path.exists(path) and fixed_profile:
                return write_json(self, 200, {'path': raw, 'content': '', 'size': 0, 'exists': False})
            st = os.stat(path)
            if not stat.S_ISREG(st.st_mode) or st.st_size > (1 << 20):
                return self._error(400, 'Only regular text files up to 1 MiB may be read')
            if not is_text_editable_path(path):
                return self._error(415, 'File type is not enabled for the text editor')
            data = open(path, 'rb').read((1 << 20) + 1)
            if b'\x00' in data:
                return self._error(415, 'Binary file cannot be edited')
            text = data.decode('utf-8')
        except UnicodeDecodeError:
            return self._error(415, 'File is not valid UTF-8 text')
        except Exception:
            return self._error(400, 'File is outside allowed root or unavailable')
        return write_json(self, 200, {'path': raw, 'content': text, 'size': len(data)})

    def file_download(self):
        if self.app.demo:
            return self._error(423, 'Demo mode does not download host files')
        raw = parse_qs(urlsplit(self.path).query).get('path', [''])[0]
        try:
            path = self.app.secure_path(raw)
            st = os.stat(path)
            if not stat.S_ISREG(st.st_mode) or st.st_size > MAX_ARCHIVE_EXPANDED:
                return self._error(400, 'File unavailable or exceeds download limit')
            self.stream_file(path, 'application/octet-stream', inline=False, ranges=False)
        except Exception:
            return self._error(400, 'File is outside allowed root or unavailable')

    def stream_file(self, path, content_type, inline=True, ranges=True, download_name=None):
        size = os.path.getsize(path)
        start, end, status = 0, max(0, size - 1), 200
        range_header = self.headers.get('Range') if ranges else None
        if range_header:
            match = re.match(r'^bytes=(\d*)-(\d*)$', range_header.strip())
            if not match or size == 0:
                self.send_response(416)
                self.send_header('Content-Range', 'bytes */' + str(size))
                self.send_header('Content-Length', '0')
                self.end_headers()
                return
            first, last = match.groups()
            if first:
                start = int(first)
                end = int(last) if last else size - 1
            else:
                suffix = int(last or '0')
                if suffix < 1:
                    start, end = size, size - 1
                else:
                    start, end = max(0, size - suffix), size - 1
            if start >= size or end < start:
                self.send_response(416)
                self.send_header('Content-Range', 'bytes */' + str(size))
                self.send_header('Content-Length', '0')
                self.end_headers()
                return
            end = min(end, size - 1)
            status = 206
        length = max(0, end - start + 1)
        self.send_response(status)
        self.send_header('Content-Type', content_type)
        self.send_header('Content-Disposition', ('inline' if inline else 'attachment') + '; filename="' + quote(download_name or os.path.basename(path)) + '"')
        self.send_header('Content-Length', str(length))
        if ranges:
            self.send_header('Accept-Ranges', 'bytes')
        if status == 206:
            self.send_header('Content-Range', 'bytes %d-%d/%d' % (start, end, size))
        self.end_headers()
        if self.command == 'HEAD' or not length:
            return
        with open(path, 'rb') as source:
            source.seek(start)
            remaining = length
            while remaining:
                chunk = source.read(min(65536, remaining))
                if not chunk:
                    break
                self.wfile.write(chunk)
                remaining -= len(chunk)

    def stream_bytes(self, data, content_type, filename, ranges=True):
        size = len(data)
        start, end, status = 0, max(0, size - 1), 200
        range_header = self.headers.get('Range') if ranges else None
        if range_header:
            match = re.match(r'^bytes=(\d*)-(\d*)$', range_header.strip())
            if not match or size == 0:
                self.send_response(416)
                self.send_header('Content-Range', 'bytes */' + str(size))
                self.send_header('Content-Length', '0')
                self.end_headers()
                return
            first, last = match.groups()
            if first:
                start = int(first)
                end = int(last) if last else size - 1
            else:
                suffix = int(last or '0')
                if suffix < 1:
                    start, end = size, size - 1
                else:
                    start, end = max(0, size - suffix), size - 1
            if start >= size or end < start:
                self.send_response(416)
                self.send_header('Content-Range', 'bytes */' + str(size))
                self.send_header('Content-Length', '0')
                self.end_headers()
                return
            end = min(end, size - 1)
            status = 206
        length = max(0, end - start + 1)
        self.send_response(status)
        self.send_header('Content-Type', content_type)
        self.send_header('Content-Disposition', 'inline; filename="' + quote(os.path.basename(filename)) + '"')
        self.send_header('Content-Length', str(length))
        if ranges:
            self.send_header('Accept-Ranges', 'bytes')
        if status == 206:
            self.send_header('Content-Range', 'bytes %d-%d/%d' % (start, end, size))
        self.end_headers()
        if self.command != 'HEAD' and length:
            self.wfile.write(data[start:end + 1])

    def file_preview(self):
        if self.app.demo:
            return self._error(423, 'Demo mode does not preview host files')
        raw = parse_qs(urlsplit(self.path).query).get('path', [''])[0]
        try:
            path = self.app.secure_path(raw)
            st = os.stat(path)
            ext = os.path.splitext(path)[1].lower()
            if (not stat.S_ISREG(st.st_mode) or st.st_size > MAX_ARCHIVE_EXPANDED or
                    ext not in IMAGE_EXTENSIONS and ext not in VIDEO_EXTENSIONS):
                return self._error(415, 'Only supported image and video files may be previewed')
            content_type = mimetypes.guess_type(path)[0]
            if not content_type:
                content_type = 'image/jpeg' if ext in ('.jpg', '.jpeg') else ('video/mp4' if ext == '.mp4' else 'application/octet-stream')
            if not content_type.startswith(('image/', 'video/')):
                return self._error(415, 'Unsupported preview media type')
            self.stream_file(path, content_type, inline=True, ranges=True)
        except Exception:
            return self._error(400, 'Media file is outside allowed root or unavailable')

    def file_archive(self):
        if self.app.demo:
            return self._error(423, 'Demo mode does not archive host folders')
        raw = parse_qs(urlsplit(self.path).query).get('path', [''])[0]
        logical = os.path.normpath(raw)
        if logical == FILE_MANAGER_ROOT:
            return self._error(400, 'Download a selected subfolder, not the entire filesystem root')
        try:
            path = self.app.secure_path(raw)
            if not os.path.isdir(path):
                return self._error(400, 'Only directories can be downloaded as archives')
            tmp_dir = self.app.state_path('tmp')
            os.makedirs(tmp_dir, mode=0o700, exist_ok=True)
            fd, archive_path = tempfile.mkstemp(prefix='file-archive-', suffix='.tar.gz', dir=tmp_dir)
            os.close(fd)
            arcname = os.path.basename(logical.rstrip(os.sep)) or 'root'
            create_tar_gz(path, archive_path, arcname)
            size = os.path.getsize(archive_path)
            self.app.audit(self, 'file_archive_download', logical, 'ok')
            self.send_response(200)
            self.send_header('Content-Type', 'application/gzip')
            self.send_header('Content-Disposition', 'attachment; filename="' + quote(arcname + '.tar.gz') + '"')
            self.send_header('Content-Length', str(size))
            self.end_headers()
            if self.command != 'HEAD':
                with open(archive_path, 'rb') as archive:
                    shutil.copyfileobj(archive, self.wfile, 65536)
        except Exception:
            return self._error(400, 'Directory could not be archived or exceeds the archive limits')
        finally:
            try:
                os.unlink(archive_path)
            except (OSError, UnboundLocalError):
                pass

    def file_archive_selection(self):
        if self.app.demo:
            return self._error(423, 'Demo mode does not archive host files')
        archive_path = None
        try:
            req = self.app.read_json(self, 32768)
            paths = req.get('paths')
            if not isinstance(paths, list) or not paths or len(paths) > 100:
                return self._error(400, 'Select between 1 and 100 immediate directory entries')
            logical_paths = [os.path.normpath(path) if isinstance(path, str) else '' for path in paths]
            if any(not path or path in ('/', '/ffp') for path in logical_paths):
                return self._error(403, 'Filesystem roots cannot be included in a selection archive')
            if len(set(logical_paths)) != len(logical_paths) or len({os.path.dirname(path) for path in logical_paths}) != 1:
                return self._error(400, 'Selection must contain unique items from one directory')
            items = []
            for logical in logical_paths:
                path = self.app.secure_path(logical)
                if contains_state_path(path):
                    return self._error(403, 'WebUI state directory cannot be archived')
                st = os.lstat(path)
                if not (stat.S_ISREG(st.st_mode) or stat.S_ISDIR(st.st_mode)):
                    return self._error(400, 'Only regular files and directories can be archived')
                items.append((path, os.path.basename(logical)))
            tmp_dir = self.app.state_path('tmp')
            os.makedirs(tmp_dir, mode=0o700, exist_ok=True)
            fd, archive_path = tempfile.mkstemp(prefix='selection-', suffix='.tar.gz', dir=tmp_dir)
            os.close(fd)
            create_tar_gz_selection(items, archive_path)
            size = os.path.getsize(archive_path)
            self.app.audit(self, 'file_archive_selection', str(len(items)) + ' items', 'ok')
            self.send_response(200)
            self.send_header('Content-Type', 'application/gzip')
            self.send_header('Content-Disposition', 'attachment; filename="selected-files.tar.gz"')
            self.send_header('Content-Length', str(size))
            self.end_headers()
            with open(archive_path, 'rb') as archive:
                shutil.copyfileobj(archive, self.wfile, 65536)
        except ValueError as exc:
            return self._error(400, str(exc)[:400])
        except Exception as exc:
            return self._error(400, 'Selection archive could not be created: ' + str(exc)[:300])
        finally:
            if archive_path:
                try:
                    os.unlink(archive_path)
                except OSError:
                    pass

    def file_save(self):
        if not self.app.require_live(self):
            return
        req = self.app.read_json(self, (1 << 20) + 4096)
        raw, content = req.get('path', ''), req.get('content', '')
        try:
            fixed_profile = is_fixed_environment_profile(raw)
            path = self.app.secure_path(raw, allow_missing=fixed_profile)
            exists = os.path.exists(path)
            if exists:
                st = os.stat(path)
                if not stat.S_ISREG(st.st_mode) or not is_text_editable_path(path):
                    return self._error(415, 'Only regular text files can be edited')
                mode, owner = stat.S_IMODE(st.st_mode), (st.st_uid, st.st_gid)
            else:
                if not fixed_profile or not is_text_editable_path(raw) or not os.path.isdir(os.path.dirname(path)):
                    return self._error(404, 'Only designated missing profile files may be created')
                st, mode, owner = None, 0o644, None
            data = content.encode('utf-8')
            if len(data) > (1 << 20) or b'\x00' in data:
                return self._error(413, 'Text exceeds 1 MiB or contains NUL')
            if req.get('confirm') != 'SAVE ' + os.path.basename(path):
                return self._error(400, 'Exact SAVE confirmation required')
            if path == os.path.realpath(SSHD_CONFIG_PATH):
                if not os.path.isfile(SSHD_BINARY) or not os.access(SSHD_BINARY, os.X_OK):
                    return self._error(503, 'Target sshd validator is unavailable; configuration was not changed')
                try:
                    validate_sshd_candidate(path, data, SSHD_BINARY)
                except Exception as exc:
                    return self._error(422, 'sshd -t rejected the candidate; no file was changed: ' + str(exc)[:1200])
            if exists:
                self.app.backup(path, 'file')
            atomic_write(path, data, mode, owner)
            self.app.audit(self, 'file_save', path, 'ok')
            return write_json(self, 200, {'ok': 'true', 'backup': 'created' if exists else 'not needed', 'created': not exists})
        except Exception:
            return self._error(502, 'File could not be safely backed up or saved')

    def file_upload(self):
        if not self.app.require_live(self):
            return
        params = parse_qs(urlsplit(self.path).query, keep_blank_values=True)
        if set(params) != set(['path', 'name']) or len(params['path']) != 1 or len(params['name']) != 1:
            return self._error(400, 'Upload requires exactly one path and name query value')
        rawdir, rawname = params['path'][0], params['name'][0]
        name = safe_filename(rawname)
        if not name or name.endswith('.txz') or name.endswith('.tgz'):
            return self._error(400, 'Unsafe name; package archives belong in package staging')
        try:
            self.app.secure_path(rawdir)
            # Keep the user-visible /ffp path here; the canonical root may be a symlink on NSA320.
            target = self.app.secure_path(os.path.join(rawdir, name), True)
            size = self.app.stream_upload(self, target, self.app.cfg['max_upload_bytes'])
            self.app.audit(self, 'file_upload', target, 'ok')
            return write_json(self, 201, {'path': target, 'size': size, 'ok': 'true'})
        except OverflowError:
            raise
        except FileExistsError:
            return self._error(409, 'File already exists; upload never overwrites')
        except ValueError as exc:
            return self._error(400, str(exc))
        except Exception:
            return self._error(400, 'Upload destination is invalid or upload failed')

    def file_archive_upload(self):
        if not self.app.require_live(self):
            return
        params = parse_qs(urlsplit(self.path).query, keep_blank_values=True)
        if set(params) != set(['path', 'name']) or len(params['path']) != 1 or len(params['name']) != 1:
            return self._error(400, 'Archive upload requires exactly one path and name')
        rawdir, rawname = params['path'][0], params['name'][0]
        name = safe_filename(rawname)
        if not name or not name.lower().endswith(('.tar', '.tar.gz', '.tgz', '.tar.xz', '.txz', '.zip')):
            return self._error(400, 'Only .tar, .tar.gz, .tgz, .tar.xz, .txz and .zip archives are accepted')
        tmp_path = ''
        try:
            destination = self.app.secure_path(rawdir)
            if not os.path.isdir(destination):
                return self._error(400, 'Archive destination must be an existing directory')
            tmp_dir = self.app.state_path('tmp')
            os.makedirs(tmp_dir, mode=0o700, exist_ok=True)
            tmp_path = os.path.join(tmp_dir, 'archive-upload-' + uuid.uuid4().hex)
            uploaded = self.app.stream_upload(self, tmp_path, self.app.cfg['max_upload_bytes'])
            result = extract_archive_safe(tmp_path, destination)
            self.app.audit(self, 'file_archive_upload', rawdir, 'ok')
            return write_json(self, 201, {'ok': True, 'uploaded_bytes': uploaded, 'extracted': result})
        except OverflowError:
            raise
        except FileExistsError as exc:
            return self._error(409, str(exc)[:300])
        except ValueError as exc:
            return self._error(400, str(exc))
        except Exception:
            return self._error(400, 'Archive is invalid, unsafe or exceeds the extraction limits')
        finally:
            if tmp_path:
                try:
                    os.unlink(tmp_path)
                except OSError:
                    pass

    def file_create(self):
        if not self.app.require_live(self):
            return
        req = self.app.read_json(self, 4096)
        rawdir, rawname, kind = req.get('path', ''), req.get('name', ''), req.get('kind', '')
        name = safe_filename(rawname)
        if not name or kind not in ('file', 'directory'):
            return self._error(400, 'A safe name and kind=file|directory are required')
        try:
            parent = self.app.secure_path(rawdir)
            if not os.path.isdir(parent):
                return self._error(400, 'Parent must be an existing directory')
            logical_target = os.path.join(os.path.normpath(rawdir), name)
            target = self.app.secure_path(logical_target, allow_missing=True)
            if os.path.lexists(target):
                return self._error(409, 'A file or directory with that name already exists')
            if kind == 'directory':
                os.mkdir(target, 0o755)
            else:
                fd = os.open(target, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o644)
                os.close(fd)
            self.app.audit(self, 'file_create_' + kind, logical_target, 'ok')
            return write_json(self, 201, {'ok': True, 'path': logical_target, 'kind': kind})
        except ValueError as exc:
            return self._error(400, str(exc))
        except FileExistsError:
            return self._error(409, 'A file or directory with that name already exists')
        except Exception:
            return self._error(400, 'File or directory could not be created')

    def file_rename(self):
        if not self.app.require_live(self):
            return
        req = self.app.read_json(self, 4096)
        raw, rawname = req.get('path', ''), req.get('name', '')
        name = safe_filename(rawname)
        if not name:
            return self._error(400, 'A safe destination name is required')
        try:
            logical = os.path.normpath(raw)
            if logical in ('/', '/ffp'):
                return self._error(403, 'Filesystem root and /ffp root cannot be renamed')
            source = self.app.secure_path(raw)
            if contains_state_path(source):
                return self._error(403, 'WebUI state directory and its ancestors cannot be renamed')
            st = os.lstat(source)
            if not (stat.S_ISREG(st.st_mode) or stat.S_ISDIR(st.st_mode)):
                return self._error(400, 'Only regular files and directories can be renamed')
            if is_managed_ssh_config(source):
                return self._error(403, 'Managed SSH configuration files cannot be renamed')
            destination_logical = os.path.join(os.path.dirname(logical), name)
            destination = self.app.secure_path(destination_logical, allow_missing=True)
            if os.path.lexists(destination):
                return self._error(409, 'Destination already exists; rename never overwrites')
            if req.get('confirm') != 'RENAME ' + logical + ' -> ' + name:
                return self._error(400, 'Exact RENAME confirmation required')
            os.rename(source, destination)
            self.app.audit(self, 'file_rename', logical, 'ok')
            return write_json(self, 200, {'ok': True, 'path': destination_logical})
        except ValueError as exc:
            return self._error(400, str(exc))
        except Exception:
            return self._error(400, 'File or directory could not be renamed')

    def file_chmod(self):
        if not self.app.require_live(self):
            return
        req = self.app.read_json(self, 4096)
        raw, rawmode = req.get('path', ''), req.get('mode', '')
        if not isinstance(rawmode, str) or not re.match(r'^[0-7]{3,4}$', rawmode):
            return self._error(400, 'Mode must be octal, for example 644 or 755')
        mode = int(rawmode, 8)
        if mode > 0o777:
            return self._error(400, 'Setuid and setgid bits are not accepted')
        try:
            path = self.app.secure_path(raw)
            st = os.lstat(path)
            if not (stat.S_ISREG(st.st_mode) or stat.S_ISDIR(st.st_mode)):
                return self._error(400, 'Only regular files and directories support chmod')
            if req.get('confirm') != 'CHMOD ' + os.path.normpath(raw) + ' ' + rawmode:
                return self._error(400, 'Exact CHMOD confirmation required')
            os.chmod(path, mode)
            self.app.audit(self, 'file_chmod', os.path.normpath(raw), 'ok')
            return write_json(self, 200, {'ok': True, 'mode': '%04o' % mode})
        except ValueError as exc:
            return self._error(400, str(exc))
        except Exception:
            return self._error(400, 'Permissions could not be changed')

    def file_run(self):
        if not self.app.require_live(self):
            return
        req = self.app.read_json(self, 4096)
        raw = req.get('path', '')
        try:
            path = self.app.secure_path(raw)
            st = os.stat(path)
            if not stat.S_ISREG(st.st_mode) or os.path.splitext(path)[1].lower() != '.sh' or st.st_size > (1 << 20):
                return self._error(400, 'Only regular .sh scripts up to 1 MiB can be run')
            if req.get('confirm') != 'RUN ' + os.path.normpath(raw):
                return self._error(400, 'Exact script execution confirmation required')
            shell = command_path('sh') or '/bin/sh'
            def operate():
                return run_fixed([shell, path], min(self.app.cfg['operation_timeout_seconds'], 300), cwd=os.path.dirname(path))
            job = self.app.start_job('run script ' + os.path.normpath(raw), operate)
            self.app.audit(self, 'file_run_script', os.path.normpath(raw), 'started')
            return write_json(self, 202, job)
        except ValueError as exc:
            return self._error(400, str(exc))
        except Exception as exc:
            return self._error(409, str(exc)[:300])

    def file_delete(self):
        if not self.app.require_live(self):
            return
        req = self.app.read_json(self, 4096)
        try:
            raw = req.get('path', '')
            logical = os.path.normpath(raw)
            path = self.app.secure_path(raw)
            if logical == '/' or logical == '/ffp' or path == os.path.realpath(FILE_ROOT):
                return self._error(403, 'Filesystem root and /ffp root cannot be deleted')
            if contains_state_path(path):
                return self._error(403, 'WebUI state directory and its ancestors cannot be deleted')
            st = os.lstat(path)
            if not (stat.S_ISREG(st.st_mode) or stat.S_ISDIR(st.st_mode)):
                return self._error(400, 'Only regular files and directories can be deleted')
            if is_managed_ssh_config(path):
                return self._error(403, 'Managed SSH configuration files cannot be deleted through the file manager')
            basename = os.path.basename(logical.rstrip(os.sep))
            is_directory = stat.S_ISDIR(st.st_mode)
            phrase = ('DELETE RECURSIVELY ' if is_directory else 'DELETE ') + basename
            if req.get('confirm') != phrase:
                return self._error(400, 'Exact DELETE confirmation required')
            if is_directory:
                if contains_mountpoint(path):
                    return self._error(409, 'Directory is or contains a mounted filesystem; unmount it before recursive deletion')
                backup_dir = self.app.state_path('backups')
                os.makedirs(backup_dir, mode=0o700, exist_ok=True)
                backup_path = os.path.join(backup_dir, 'directory-' + uuid.uuid4().hex + '.tar.gz')
                create_tar_gz(path, backup_path, basename or 'directory')
                shutil.rmtree(path)
                backup_name = os.path.basename(backup_path)
            else:
                self.app.backup(path, 'deleted')
                os.unlink(path)
                backup_name = 'created'
            self.app.audit(self, 'file_delete', path, 'ok')
            return write_json(self, 200, {'ok': True, 'backup': backup_name})
        except ValueError as exc:
            return self._error(400, str(exc))
        except Exception:
            return self._error(502, 'File could not be backed up or deleted')
