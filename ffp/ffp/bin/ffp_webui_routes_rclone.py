# FFP WebUI backend: Rclone API routes.
# Handler mixin split from the former ffp-webui monolith; behavior is unchanged.
from ffp_webui_common import *  # noqa: F401,F403
from ffp_webui_backend import *  # noqa: F401,F403
from ffp_webui_terminal import TerminalManager, TerminalSession  # noqa: F401


class RcloneRoutes(object):
    def rclone_status(self):
        if self.app.demo:
            return write_json(self, 200, {'available': True, 'version': 'demo', 'remotes': 1, 'demo': True,
                                          'note': 'Ukázkový remote; změny jsou vypnuté.'})
        return write_json(self, 200, self.app.rclone.status())

    def rclone_remotes(self):
        if self.app.demo:
            return write_json(self, 200, {'available': True, 'demo': True,
                                          'remotes': [{'name': 'DemoDrive', 'type': 'demo', 'kind': 'rclone'}]})
        try:
            return write_json(self, 200, {'available': True, 'remotes': self.app.rclone.remote_details()})
        except Exception as exc:
            return write_json(self, 200, {'available': False, 'remotes': [], 'error': str(exc)[:500]})

    def rclone_remote(self):
        if self.app.demo:
            return self._error(423, 'Demo režim nepovoluje úpravy vzdálených úložišť')
        q = parse_qs(urlsplit(self.path).query, keep_blank_values=True)
        name = q.get('name', [''])[0]
        try:
            return write_json(self, 200, self.app.rclone.remote_edit_profile(name))
        except ValueError as exc:
            return self._error(400, str(exc))
        except Exception as exc:
            return self._error(502, str(exc)[:800])

    def rclone_providers(self):
        if self.app.demo:
            return write_json(self, 200, {'available': False, 'demo': True, 'providers': [],
                                          'error': 'Demo režim nepřipojuje úložiště.'})
        try:
            return write_json(self, 200, {'available': True, 'providers': self.app.rclone.providers()})
        except Exception as exc:
            return write_json(self, 503, {'available': False, 'providers': [], 'error': str(exc)[:500]})

    def rclone_oauth_status(self):
        if self.app.demo:
            return write_json(self, 200, {'supported': False, 'status': 'unsupported',
                                          'auth_url': '', 'note': 'Demo režim OAuth nepoužívá.'})
        try:
            return write_json(self, 200, self.app.rclone.oauth_status())
        except Exception as exc:
            return self._error(503, str(exc)[:800])

    def rclone_oauth_stop(self):
        self.app.read_json(self, 4096)
        try:
            return write_json(self, 200, self.app.rclone.oauth_stop())
        except Exception as exc:
            return self._error(503, str(exc)[:800])

    def rclone_files(self):
        q = parse_qs(urlsplit(self.path).query, keep_blank_values=True)
        remote = q.get('remote', [''])[0]
        raw_path = q.get('path', ['/'])[0]
        if self.app.demo:
            try:
                clean = normalize_remote_path(raw_path)
            except ValueError as exc:
                return self._error(400, str(exc))
            if remote != 'DemoDrive':
                return self._error(404, 'Demo remote not found')
            if clean == '':
                entries = [{'name': 'Documents', 'path': '/Documents', 'directory': True, 'size': 0, 'modified': ''},
                           {'name': 'sample.jpg', 'path': '/sample.jpg', 'directory': False, 'size': 184320, 'modified': ''}]
            elif clean == 'Documents':
                entries = [{'name': 'readme.txt', 'path': '/Documents/readme.txt', 'directory': False, 'size': 128, 'modified': ''}]
            else:
                entries = []
            return write_json(self, 200, {'remote': remote, 'path': '/' + clean if clean else '/',
                                          'parent': '/' + clean.rsplit('/', 1)[0] if '/' in clean else '',
                                          'entries': entries, 'demo': True})
        try:
            return write_json(self, 200, self.app.rclone.files(remote, raw_path))
        except ValueError as exc:
            return self._error(400, str(exc))
        except Exception as exc:
            return self._error(503, str(exc)[:800])

    def rclone_preview(self):
        if self.app.demo:
            return self._error(423, 'Demo mode does not fetch media from Rclone remotes')
        q = parse_qs(urlsplit(self.path).query, keep_blank_values=True)
        remote = q.get('remote', [''])[0]
        path = q.get('path', [''])[0]
        ext = os.path.splitext(path)[1].lower()
        if ext not in IMAGE_EXTENSIONS and ext not in VIDEO_EXTENSIONS:
            return self._error(415, 'Only supported image and video files may be previewed')
        try:
            data = self.app.rclone.preview_bytes(remote, path, MAX_MEDIA_PREVIEW_BYTES)
            content_type = mimetypes.guess_type(path)[0] or 'application/octet-stream'
            if not content_type.startswith(('image/', 'video/')):
                return self._error(415, 'Unsupported Rclone preview media type')
            self.stream_bytes(data, content_type, posixpath.basename(path), ranges=True)
        except ValueError as exc:
            return self._error(400, str(exc))
        except RuntimeError as exc:
            status = 413 if '32 MiB' in str(exc) else 502
            return self._error(status, str(exc)[:800])

    def rclone_config_create(self):
        request = self.app.read_json(self, 65536)
        try:
            result = self.app.rclone.create_remote(request)
            if result.get('complete'):
                self.app.audit(self, 'rclone_remote_create', result.get('remote', ''), 'ok')
            return write_json(self, 200, result)
        except ValueError as exc:
            return self._error(400, str(exc))
        except RuntimeError as exc:
            return self._error(409, str(exc)[:800])
        except Exception as exc:
            return self._error(502, str(exc)[:1000])

    def rclone_config_update(self):
        request = self.app.read_json(self, 65536)
        try:
            result = self.app.rclone.update_remote(request)
            if result.get('complete'):
                self.app.audit(self, 'rclone_remote_update', result.get('remote', ''), 'ok')
            return write_json(self, 200, result)
        except ValueError as exc:
            return self._error(400, str(exc))
        except RuntimeError as exc:
            return self._error(409, str(exc)[:800])
        except Exception as exc:
            return self._error(502, str(exc)[:1000])

    def rclone_config_delete(self):
        request = self.app.read_json(self, 4096)
        try:
            result = self.app.rclone.delete_remote(request)
            self.app.audit(self, 'rclone_remote_delete', result.get('remote', ''), 'ok')
            return write_json(self, 200, result)
        except ValueError as exc:
            return self._error(400, str(exc))
        except RuntimeError as exc:
            return self._error(409, str(exc)[:800])
        except Exception as exc:
            return self._error(502, str(exc)[:1000])

    def rclone_config_continue(self):
        request = self.app.read_json(self, 12288)
        try:
            result = self.app.rclone.continue_remote(request)
            if result.get('complete'):
                action = result.get('action', 'create')
                self.app.audit(self, 'rclone_remote_' + action, result.get('remote', ''), 'ok')
            return write_json(self, 200, result)
        except ValueError as exc:
            return self._error(400, str(exc))
        except RuntimeError as exc:
            return self._error(409, str(exc)[:800])
        except Exception as exc:
            return self._error(502, str(exc)[:1000])

    def rclone_config_cancel(self):
        request = self.app.read_json(self, 4096)
        return write_json(self, 200, self.app.rclone.cancel_remote(request))

    def rclone_copy(self):
        request = self.app.read_json(self, 65536)
        try:
            job = self.app.rclone.start_copy(request)
            self.app.audit(self, 'rclone_copy', str(job.get('total', 0)) + ' items', 'started')
            return write_json(self, 202, job)
        except ValueError as exc:
            return self._error(400, str(exc))
        except RuntimeError as exc:
            return self._error(409, str(exc)[:800])
        except Exception:
            return self._error(502, 'Could not start the rclone transfer')

    def rclone_job_get(self, jid):
        job = self.app.rclone.job(jid)
        if job is None:
            return self._error(404, 'Rclone job not found')
        return write_json(self, 200, job)
