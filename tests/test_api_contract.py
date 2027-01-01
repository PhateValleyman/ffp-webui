"""API contract tests: frontend paths must be served by the Python backend.

The Go backend carries the same contract in internal/webui/routes.go;
this test pins the Python side so both backends cover the same surface.
"""
import os
import re
import unittest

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


if __name__ == '__main__':
    unittest.main()
