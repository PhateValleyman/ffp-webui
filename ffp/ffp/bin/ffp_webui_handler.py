# FFP WebUI backend: HTTP handler and API route implementations.
# Split from the former ffp-webui monolith; behavior is unchanged.
from ffp_webui_common import *  # noqa: F401,F403
from ffp_webui_backend import *  # noqa: F401,F403
from ffp_webui_backend import Backend  # noqa: F401
from ffp_webui_terminal import TerminalManager, TerminalSession  # noqa: F401
from ffp_webui_routes_luanti import LuantiRoutes  # noqa: F401
from ffp_webui_routes_system import SystemRoutes  # noqa: F401
from ffp_webui_routes_files import FileRoutes  # noqa: F401
from ffp_webui_routes_packages import PackageRoutes  # noqa: F401
from ffp_webui_routes_rclone import RcloneRoutes  # noqa: F401
from ffp_webui_routes_accounts import AccountRoutes  # noqa: F401
from ffp_webui_routes_adb import AdbTerminalRoutes  # noqa: F401
from ffp_webui_routes_tweaks import TweaksRoutes  # noqa: F401


class Handler(LuantiRoutes, SystemRoutes, FileRoutes, PackageRoutes,
              RcloneRoutes, AccountRoutes, AdbTerminalRoutes, TweaksRoutes,
              BaseHTTPRequestHandler):
    server_version = 'FFP-WebUI/' + WEBUI_VERSION
    sys_version = ''
    protocol_version = 'HTTP/1.1'

    def log_message(self, fmt, *args):
        # Avoid logging request URLs or bodies, which could contain sensitive query values.
        sys.stderr.write('%s client=%s request handled\n' % (self.log_date_time_string(), self.client_address[0]))

    @property
    def app(self):
        return self.server.app

    def end_headers(self):
        self.send_header('X-Content-Type-Options', 'nosniff')
        self.send_header('X-Frame-Options', 'DENY')
        self.send_header('Referrer-Policy', 'no-referrer')
        self.send_header('Cache-Control', 'no-store')
        self.send_header('Content-Security-Policy', "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data: blob:; connect-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'")
        self.send_header('Permissions-Policy', 'camera=(), microphone=(), geolocation=()')
        BaseHTTPRequestHandler.end_headers(self)

    def _secure_headers(self):
        self.send_header('X-Content-Type-Options', 'nosniff')
        self.send_header('X-Frame-Options', 'DENY')
        self.send_header('Referrer-Policy', 'no-referrer')
        self.send_header('Cache-Control', 'no-store')
        self.send_header('Content-Security-Policy', "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data: blob:; connect-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'")
        self.send_header('Permissions-Policy', 'camera=(), microphone=(), geolocation=()')

    def _error(self, status, message):
        error(self, status, message)

    def _preflight(self):
        if self.headers.get('Host', '').strip().lower() != self.app.cfg['listen_addr'].lower():
            self._error(421, 'Host header is not permitted')
            return False
        if self.command not in ('GET', 'HEAD', 'POST'):
            self.send_response(405)
            self.send_header('Allow', 'GET, HEAD, POST')
            self.send_header('Content-Length', '0')
            self.end_headers()
            return False
        if self.command == 'POST':
            origin = self.headers.get('Origin') or self.headers.get('Referer')
            if origin:
                try:
                    u = urlsplit(origin)
                    if u.scheme not in ('http', 'https') or u.netloc.lower() != self.headers.get('Host', '').lower():
                        self._error(403, 'Request must have the same origin')
                        return False
                except Exception:
                    self._error(403, 'Invalid request origin')
                    return False
        return True

    def do_GET(self):
        self.dispatch()
    def do_HEAD(self):
        self.dispatch()
    def do_POST(self):
        self.dispatch()

    def dispatch(self):
        try:
            # POST bodies may intentionally be rejected before parsing (demo, power, cron); close to avoid reusing unread bytes.
            if self.command == 'POST':
                self.close_connection = True
            if not self._preflight():
                return
            path = urlsplit(self.path).path
            if path == '/' and self.command in ('GET', 'HEAD'):
                return self.serve_asset('index.html')
            if path.startswith('/assets/') and self.command in ('GET', 'HEAD'):
                return self.serve_asset(unquote(path[len('/assets/'):]))
            if path.startswith('/api/'):
                return self.api(path)
            self._error(404, 'Not found')
        except OverflowError as exc:
            self._error(413, str(exc))
        except ValueError as exc:
            self._error(400, str(exc))
        except Exception:
            self._error(500, 'Request failed safely')

    def serve_asset(self, name):
        if not name or name.startswith('/') or '..' in name or '/' in name or '\\' in name:
            self._error(400, 'Invalid asset path')
            return
        root = os.path.realpath(ASSET_DIR)
        path = os.path.realpath(os.path.join(root, name))
        if not path.startswith(root + os.sep) or not os.path.isfile(path):
            self._error(404, 'Asset not found')
            return
        st = os.stat(path)
        self.send_response(200)
        ctype = mimetypes.guess_type(path)[0] or 'application/octet-stream'
        if ctype.startswith('text/') or ctype in ('application/javascript', 'application/json'):
            ctype += '; charset=utf-8'
        self.send_header('Content-Type', ctype)
        self.send_header('Content-Length', str(st.st_size))
        self.send_header('Cache-Control', 'no-store')
        self.end_headers()
        if self.command != 'HEAD':
            f = open(path, 'rb')
            try:
                shutil.copyfileobj(f, self.wfile, 65536)
            finally:
                f.close()

    def api(self, path):
        if path == '/api/health' and self.command == 'GET':
            return write_json(self, 200, {'ok': True, 'demo': self.app.demo,
                                          'authentication': 'disabled', 'version': WEBUI_VERSION})
        if path == '/api/self-update' and self.command == 'GET':
            if self.app.demo:
                return write_json(self, 200, {'current_version': WEBUI_VERSION, 'state': 'demo',
                    'automatic_check': False, 'interval_hours': 24, 'latest_version': '',
                    'release_url': '', 'asset_name': '', 'staged_path': '', 'sha256': '',
                    'last_checked_at': '', 'error': '', 'notes': 'Demo režim nekontaktuje GitHub.'})
            return write_json(self, 200, self.app.self_updater.status())
        if path == '/api/self-update/check' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            try:
                job = self.app.start_job('check FFP-WebUI GitHub release',
                    lambda: json.dumps(self.app.self_updater.check_now(), ensure_ascii=False))
                return write_json(self, 202, job)
            except RuntimeError as exc:
                return self._error(409, str(exc)[:300])
        if path == '/api/self-update/install' and self.command == 'POST':
            return self.self_update_install()
        if path == '/api/luanti' and self.command == 'GET':
            return self.luanti_snapshot()
        if path == '/api/luanti/log' and self.command == 'GET':
            return self.luanti_log()
        if path == '/api/luanti/readme' and self.command == 'GET':
            return self.luanti_readme()
        if path == '/api/luanti/players' and self.command == 'GET':
            return self.luanti_players()
        if path == '/api/luanti/backup' and self.command == 'GET':
            return self.luanti_backup_download()
        if path == '/api/luanti/backups' and self.command == 'GET':
            return write_json(self, 200, {'backups': self.app.luanti.list_backups(), 'demo': self.app.demo})
        if path == '/api/luanti/paths' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.luanti_paths_save()
        if path == '/api/luanti/config' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.luanti_config_save()
        if path == '/api/luanti/action' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.luanti_action()
        if path == '/api/luanti/world' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.luanti_world_action()
        if path == '/api/luanti/mod' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.luanti_mod_action()
        if path == '/api/luanti/player' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.luanti_player_action()
        if path == '/api/luanti/permissions' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.luanti_prepare_owner()
        if path == '/api/luanti/item/upload' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.luanti_item_upload()
        if path == '/api/luanti/item/backup' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.luanti_item_backup()
        if path == '/api/luanti/item/delete' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.luanti_item_delete()
        if path == '/api/terminal/start' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.terminal_start()
        if path == '/api/terminal/read' and self.command == 'GET':
            return self.terminal_read()
        if path == '/api/terminal/input' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.terminal_input()
        if path == '/api/terminal/close' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.terminal_close()
        if path == '/api/adb' and self.command == 'GET':
            return self.adb_status()
        if path == '/api/adb/screen' and self.command == 'GET':
            return self.adb_screen_capture()
        if path == '/api/adb/screen/input' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.adb_screen_input()
        if path == '/api/adb/apps' and self.command == 'GET':
            return self.adb_apps()
        if path == '/api/adb/apps/apk' and self.command == 'GET':
            return self.adb_app_apk_download()
        if path == '/api/adb/apps/action' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.adb_app_action()
        if path == '/api/adb/apps/install' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.adb_app_install()
        if path == '/api/adb/open-webui' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.adb_open_webui()
        if path == '/api/adb/connect' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.adb_connect()
        if path == '/api/adb/disconnect' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.adb_disconnect()
        if path == '/api/adb/server' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.adb_server_action()
        if path == '/api/adb/reboot' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.adb_reboot_device()
        if path == '/api/adb/files' and self.command == 'GET':
            return self.adb_files()
        if path == '/api/adb/file' and self.command == 'GET':
            return self.adb_file_read()
        if path == '/api/adb/download' and self.command == 'GET':
            return self.adb_file_download()
        if path == '/api/adb/preview' and self.command == 'GET':
            return self.adb_file_preview()
        if path == '/api/adb/run-script' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.adb_script_run()
        if path == '/api/adb/archive-selection' and self.command == 'POST':
            return self.adb_archive_selection()
        if path == '/api/adb/save' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.adb_file_save()
        if path == '/api/adb/upload' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.adb_file_upload()
        if path == '/api/adb/archive-upload' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.adb_archive_upload()
        if path == '/api/zypkg' and self.command == 'GET':
            return self.zypkg_query()
        if path == '/api/zypkg/action' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.zypkg_action()
        if path == '/api/zypkg/update-list' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.zypkg_update_list()
        if path == '/api/adb/copy' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.adb_file_copy()
        if path == '/api/rclone/status' and self.command == 'GET':
            return self.rclone_status()
        if path == '/api/rclone/remotes' and self.command == 'GET':
            return self.rclone_remotes()
        if path == '/api/rclone/remote' and self.command == 'GET':
            return self.rclone_remote()
        if path == '/api/rclone/providers' and self.command == 'GET':
            return self.rclone_providers()
        if path == '/api/rclone/oauth' and self.command == 'GET':
            return self.rclone_oauth_status()
        if path == '/api/rclone/files' and self.command == 'GET':
            return self.rclone_files()
        if path == '/api/rclone/preview' and self.command == 'GET':
            return self.rclone_preview()
        if path == '/api/rclone/config/create' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.rclone_config_create()
        if path == '/api/rclone/config/update' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.rclone_config_update()
        if path == '/api/rclone/config/delete' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.rclone_config_delete()
        if path == '/api/rclone/config/continue' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.rclone_config_continue()
        if path == '/api/rclone/config/cancel' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.rclone_config_cancel()
        if path == '/api/rclone/oauth/stop' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.rclone_oauth_stop()
        if path == '/api/rclone/copy' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.rclone_copy()
        if path.startswith('/api/rclone/jobs/') and self.command == 'GET':
            return self.rclone_job_get(path[len('/api/rclone/jobs/'):])
        if path == '/api/system' and self.command == 'GET':
            return self.system_info()
        if path == '/api/services' and self.command == 'GET':
            return self.services()
        if path == '/api/services/action' and self.command == 'POST':
            return self.service_action()
        if path == '/api/services/manage' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.service_manage()
        if path == '/api/env' and self.command == 'GET':
            return self.env_get()
        if path == '/api/env/login' and self.command == 'GET':
            return self.env_login_get()
        if path == '/api/env/profiles' and self.command == 'GET':
            return self.env_profiles()
        if path == '/api/env' and self.command == 'POST':
            return self.env_post()
        if path == '/api/files' and self.command == 'GET':
            return self.files_list()
        if path == '/api/files/read' and self.command == 'GET':
            return self.file_read()
        if path == '/api/files/download' and self.command == 'GET':
            return self.file_download()
        if path == '/api/files/preview' and self.command in ('GET', 'HEAD'):
            return self.file_preview()
        if path == '/api/files/archive' and self.command in ('GET', 'HEAD'):
            return self.file_archive()
        if path == '/api/files/archive-selection' and self.command == 'POST':
            return self.file_archive_selection()
        if path == '/api/files/save' and self.command == 'POST':
            return self.file_save()
        if path == '/api/files/upload' and self.command == 'POST':
            return self.file_upload()
        if path == '/api/files/archive-upload' and self.command == 'POST':
            return self.file_archive_upload()
        if path == '/api/files/create' and self.command == 'POST':
            return self.file_create()
        if path == '/api/files/rename' and self.command == 'POST':
            return self.file_rename()
        if path == '/api/files/chmod' and self.command == 'POST':
            return self.file_chmod()
        if path == '/api/files/run' and self.command == 'POST':
            return self.file_run()
        if path == '/api/files/delete' and self.command == 'POST':
            return self.file_delete()
        if path == '/api/packages' and self.command == 'GET':
            if self.app.demo:
                return write_json(self, 200, {'manager': 'funpkg (unverified)', 'inventory_source': 'unverified', 'inventory_status': 'demo', 'inventory_error': '', 'installed': [], 'archives': [], 'note': 'Demo profile only; target packages are not read.'})
            return write_json(self, 200, self.app.packages())
        if path == '/api/packages/catalog' and self.command == 'GET':
            return self.package_catalog()
        if path == '/api/packages/catalog/update' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.package_catalog_update()
        if path == '/api/packages/catalog/action' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.package_catalog_action()
        if path == '/api/packages/detail' and self.command == 'GET':
            return self.package_detail()
        if path == '/api/packages/uninstall' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.package_uninstall()
        if path == '/api/packages/upload' and self.command == 'POST':
            return self.package_upload()
        if path == '/api/packages/fetch' and self.command == 'POST':
            return self.package_fetch()
        if path == '/api/packages/action' and self.command == 'POST':
            return self.package_action()
        if path.startswith('/api/jobs/') and self.command == 'GET':
            return self.job_get(path[len('/api/jobs/'):])
        if path == '/api/ssh' and self.command == 'GET':
            return self.ssh_info()
        if path == '/api/sshfs/files' and self.command == 'GET':
            return self.sshfs_files()
        if path == '/api/ssh/validate' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.ssh_validate()
        if path == '/api/sshfs/mount' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.sshfs_mount()
        if path == '/api/sshfs/unmount' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.sshfs_unmount()
        if path == '/api/users' and self.command == 'GET':
            return self.users_get()
        if path in ('/api/users/add', '/api/users/edit', '/api/users/delete',
                    '/api/users/password', '/api/users/action', '/api/users/env') and self.command == 'POST':
            if not self.app.require_live(self):
                return
            if path == '/api/users/add':
                return self.user_add()
            if path == '/api/users/edit':
                return self.user_edit()
            if path == '/api/users/delete':
                return self.user_delete()
            if path == '/api/users/password':
                return self.user_password()
            if path == '/api/users/action':
                return self.user_action()
            return self._error(501, 'Per-user environment persistence and login loading are not established for this NAS; no environment file was changed.')
        if path == '/api/cron' and self.command == 'GET':
            return self.cron_get()
        if path == '/api/tweaks' and self.command == 'GET':
            return self.tweaks_get()
        if path == '/api/tweaks/cron' and self.command == 'GET':
            return self.tweaks_cron_get()
        if path == '/api/tweaks/cron' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.tweaks_cron_post()
        if path == '/api/cron' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self._error(501, 'Cron changes are disabled until target behavior and safe persistence are verified.')
        if path == '/api/power' and self.command == 'POST':
            if not self.app.require_live(self):
                return
            return self.power_action()
        if path.startswith('/api/'):
            return write_json(self, 405, {'error': 'Method not allowed or route not found',
                                          'method': self.command, 'path': path,
                                          'server_version': WEBUI_VERSION})
        self._error(404, 'Not found')

