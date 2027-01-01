import importlib.machinery
import importlib.util
import io
import os
import socket
import socketserver
import unittest
from unittest import mock


SCRIPT = os.path.join(os.path.dirname(os.path.dirname(__file__)), 'ffp', 'ffp', 'bin', 'ffp-webui')
LOADER = importlib.machinery.SourceFileLoader('ffp_webui_runtime_test_module', SCRIPT)
SPEC = importlib.util.spec_from_loader(LOADER.name, LOADER)
FFP = importlib.util.module_from_spec(SPEC)
LOADER.exec_module(FFP)

def backend_source(script):
    """Entrypoint plus split backend modules, for source contract checks."""
    bin_dir = os.path.dirname(script)
    parts = []
    with open(script, encoding='utf-8') as handle:
        parts.append(handle.read())
    for name in sorted(os.listdir(bin_dir)):
        if name.startswith('ffp_webui_') and name.endswith('.py'):
            with open(os.path.join(bin_dir, name), encoding='utf-8') as handle:
                parts.append(handle.read())
    return '\n'.join(parts)



class RuntimeTests(unittest.TestCase):
    def test_ip_discovery_reads_interfaces_without_dns(self):
        ifreq = bytearray(256)
        ifreq[20:24] = socket.inet_aton('192.168.1.20')
        original_open = open

        def fake_open(path, *args, **kwargs):
            if path == '/proc/net/if_inet6':
                return io.StringIO('')
            return original_open(path, *args, **kwargs)

        with mock.patch.object(FFP.socket, 'if_nameindex', return_value=[(2, 'eth0')]), \
             mock.patch.object(FFP.fcntl, 'ioctl', return_value=bytes(ifreq)), \
             mock.patch.object(FFP.socket, 'getaddrinfo', side_effect=AssertionError('DNS lookup attempted')), \
             mock.patch('builtins.open', side_effect=fake_open):
            self.assertEqual(FFP.local_ip_addresses(), ['192.168.1.20'])

    def test_server_uses_threading_http_server(self):
        self.assertTrue(issubclass(FFP.ThreadingHTTPServer, socketserver.ThreadingMixIn))

    def test_entrypoint_and_service_use_verified_static_python_shim(self):
        project = os.path.dirname(os.path.dirname(__file__))
        with open(SCRIPT, 'r', encoding='utf-8') as handle:
            self.assertEqual(handle.readline().strip(), '#!/ffp/opt/python-3.13-static/bin/python3.13')
        backend = backend_source(SCRIPT)
        self.assertIn("os.environ.setdefault('SSL_CERT_FILE', '/ffp/opt/python-3.13-static/ssl/cert.pem')", backend)
        self.assertIn("'/ffp/bin/bash', '/ffp/opt/python-3.13-static/bin/python3.13'", backend)
        self.assertIn('from ffp_webui_rclone import RcloneBridge, normalize_remote_path', backend)
        self.assertIn('from ffp_webui_update import GitHubSelfUpdater', backend)
        build_path = os.path.join(project, 'build.sh')
        self.assertTrue(os.access(build_path, os.X_OK), 'GitHub Actions invokes ./build.sh directly')
        with open(build_path, 'r', encoding='utf-8') as handle:
            builder = handle.read()
        self.assertIn('ffp_webui_rclone.py" "$STAGE/ffp/bin/ffp_webui_rclone.py"', builder)
        self.assertIn('ffp_webui_update.py" "$STAGE/ffp/bin/ffp_webui_update.py"', builder)
        # Release assets: Python package plus a separate Go ARMv5 binary,
        # and no checksum manifest is generated.
        self.assertNotIn('SHA256SUMS', builder)
        self.assertNotIn('sha256sum', builder)
        self.assertIn('GO_NAME="ffp-webui-${VERSION}-go-armv5-UNVERIFIED"', builder)
        self.assertIn('GOOS=linux GOARCH=arm GOARM=5', builder)
        workflow_path = os.path.join(project, '.github', 'workflows', 'release.yml')
        with open(workflow_path, 'r', encoding='utf-8') as handle:
            workflow = handle.read()
        self.assertNotIn('SHA256SUMS', workflow)
        self.assertIn('"dist/$GO_NAME"', workflow)
        service_path = os.path.join(project, 'ffp', 'ffp', 'start', 'ffp-webui.sh')
        with open(service_path, 'r', encoding='utf-8') as handle:
            service = handle.read()
        self.assertIn('WEBUI_PYTHON=/ffp/bin/python3.13-static', service)
        self.assertIn('import hashlib, math, ssl', service)
        self.assertIn('"$WEBUI_PYTHON" "$WEBUI_BIN" --config "$WEBUI_CONFIG"', service)


if __name__ == '__main__':
    unittest.main()
