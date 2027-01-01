"""API contract tests: frontend paths must be served by the Python backend.

The Go backend carries the same contract in internal/webui/routes.go;
this test pins the Python side so both backends cover the same surface.
"""
import importlib.machinery
import importlib.util
import os
import re
import tempfile
import zipfile
import unittest
from unittest import mock

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))


def read(*parts):
    with open(os.path.join(ROOT, *parts), encoding='utf-8') as handle:
        return handle.read()


def frontend_paths():
    js = read('internal', 'webui', 'assets', 'app.js')
    return set(re.findall(r"['\"`](/api/[A-Za-z0-9/_-]+)", js))


def python_dispatch_paths():
    source = read('ffp', 'ffp', 'bin', 'ffp-webui')
    # After the monolith split the dispatch may live in a sibling module.
    bin_dir = os.path.join(ROOT, 'ffp', 'ffp', 'bin')
    for name in sorted(os.listdir(bin_dir)):
        if name.startswith('ffp_webui_') and name.endswith('.py'):
            source += read('ffp', 'ffp', 'bin', name)
    return set(re.findall(r"['\"](/api/[A-Za-z0-9/_-]+)['\"]", source))


class ApiContractTests(unittest.TestCase):
    def test_frontend_uses_109_api_paths(self):
        self.assertEqual(109, len(frontend_paths()))

    def test_python_backend_covers_every_frontend_path(self):
        missing = frontend_paths() - python_dispatch_paths()
        self.assertEqual(set(), missing)

    def test_python_only_paths_exist(self):
        paths = python_dispatch_paths()
        self.assertIn('/api/adb/copy', paths)
        self.assertIn('/api/users/env', paths)


class EnvRouteRegressionTests(unittest.TestCase):
    def test_live_env_get_reads_managed_file(self):
        # Regression: env_values lives on Handler, not on Backend; calling
        # self.app.env_values() made live GET /api/env fail with 500.
        script = os.path.join(ROOT, 'ffp', 'ffp', 'bin', 'ffp-webui')
        loader = importlib.machinery.SourceFileLoader('ffp_webui_env_test_module', script)
        spec = importlib.util.spec_from_loader(loader.name, loader)
        ffp = importlib.util.module_from_spec(spec)
        loader.exec_module(ffp)
        handler = object.__new__(ffp.Handler)
        handler.server = mock.Mock(app=mock.Mock(demo=False))
        handler.path = '/api/env?reveal=1'
        with tempfile.NamedTemporaryFile('w', delete=False) as handle:
            handle.write('FFP_MODE=live\nIGNORED_KEY=nope\n')
            env_path = handle.name
        try:
            with mock.patch.object(ffp.ffp_webui_routes_system, 'ENV_FILE', env_path), \
                    mock.patch.object(ffp.ffp_webui_routes_system, 'write_json',
                                      side_effect=lambda _h, status, body: (status, body)):
                status, body = handler.env_get()
        finally:
            os.unlink(env_path)
        self.assertEqual(200, status)
        self.assertEqual([{'key': 'FFP_MODE', 'masked': False, 'value': 'live'}], body['entries'])


class ArchiveStagingRegressionTests(unittest.TestCase):
    def test_extract_into_own_state_staging_only_with_flag(self):
        # Regression: adb archive upload called a nonexistent
        # extract_archive_safely and staged inside the state dir, which
        # extract_archive_safe always rejected; the route never worked.
        script = os.path.join(ROOT, 'ffp', 'ffp', 'bin', 'ffp-webui')
        loader = importlib.machinery.SourceFileLoader('ffp_webui_archive_test_module', script)
        spec = importlib.util.spec_from_loader(loader.name, loader)
        ffp = importlib.util.module_from_spec(spec)
        loader.exec_module(ffp)
        with tempfile.TemporaryDirectory() as directory:
            state = os.path.join(directory, 'state')
            staging = os.path.join(state, 'tmp', 'adb-upload-x', 'extracted')
            os.makedirs(staging)
            archive = os.path.join(directory, 'a.zip')
            with zipfile.ZipFile(archive, 'w') as zf:
                zf.writestr('hello.txt', 'hi')
            with mock.patch.object(ffp.ffp_webui_common, 'STATE_ROOT', state):
                with self.assertRaises(ValueError):
                    ffp.extract_archive_safe(archive, staging)
                ffp.extract_archive_safe(archive, staging, allow_state_destination=True)
            with open(os.path.join(staging, 'hello.txt'), encoding='utf-8') as handle:
                self.assertEqual('hi', handle.read())


if __name__ == '__main__':
    unittest.main()
