#!/usr/bin/env python3
"""Exercise the real Caddy routing with Docker (Linux host networking)."""
import http.server
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import threading
import time
import urllib.error
import urllib.request

ROOT = Path(__file__).resolve().parent.parent
IMAGE = os.environ.get('CADDY_IMAGE', 'caddy:2.11.9')
state = {'status': 200}

class Upstream(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(state['status'])
        self.end_headers()
        self.wfile.write(b'upstream')
    def log_message(self, *_):
        pass

server = http.server.ThreadingHTTPServer(('127.0.0.1', 0), Upstream)
threading.Thread(target=server.serve_forever, daemon=True).start()
with tempfile.TemporaryDirectory() as directory:
    work = Path(directory)
    shutil.copytree(ROOT / 'maintenance', work / 'maintenance', ignore=shutil.ignore_patterns('enabled'))
    config = (ROOT / 'Caddyfile').read_text().replace('email {$ACME_EMAIL}', 'admin off\n auto_https off')
    config = config.replace('import /tmp/proxies.caddy', '').replace('import /tmp/tls.caddy', '')
    config = config.replace('{$DOMAIN}', 'http://127.0.0.1:18987')
    config = config.replace('web:80', f'127.0.0.1:{server.server_port}')
    (work / 'Caddyfile').write_text(config)
    process = subprocess.Popen(['docker', 'run', '--rm', '--network', 'host', '--entrypoint', 'caddy',
        '-v', f'{work}/Caddyfile:/etc/caddy/Caddyfile:ro',
        '-v', f'{work}/maintenance:/srv/maintenance:ro', IMAGE,
        'run', '--config', '/etc/caddy/Caddyfile', '--adapter', 'caddyfile'],
        stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    def request(path='/', accept='text/html', method='GET'):
        req = urllib.request.Request('http://127.0.0.1:18987' + path, headers={'Accept': accept}, method=method)
        try:
            response = urllib.request.urlopen(req, timeout=10)
        except urllib.error.HTTPError as error:
            response = error
        return response.status, response.headers, response.read()
    try:
        for _ in range(50):
            try:
                assert request()[0] == 200
                break
            except (OSError, AssertionError):
                time.sleep(.1)
        else:
            raise RuntimeError('Caddy did not start')
        assert request('/spaces/example/rooms/example')[2] == b'upstream'
        flag = work / 'maintenance/enabled'
        flag.touch()
        status, headers, body = request('/spaces/example/rooms/example')
        assert status == 503 and b'We\xe2\x80\x99ll be right back.' in body
        assert headers['Cache-Control'] == 'no-store' and headers['Retry-After'] == '30'
        assert "default-src 'none'" in headers['Content-Security-Policy']
        assert request(accept='application/json')[0] == 200
        assert request(method='HEAD')[0] == 503 and request(method='HEAD')[2] == b''
        flag.unlink()
        assert request()[0] == 200
        for code in [500, 502, 503, 504]:
            state['status'] = code
            assert request()[0] == 503 and b'STRAFECHAT' in request()[2]
            assert request('/assets/app.js', '*/*')[0] == code
        state['status'] = 404
        assert request()[0] == 404
        # Refused upstream connection: Caddy's error route, rather than response interception.
        server.shutdown()
        server.server_close()
        assert request()[0] == 503 and b'STRAFECHAT' in request()[2]
        assert b'<!doctype html>' not in request('/assets/app.js', '*/*')[2]
        assert b'<!doctype html>' not in request('/api/users', 'text/html')[2]
        print('Maintenance routing: healthy, manual, HEAD, recovery, upstream errors, connection failure, assets and API: PASS')
    finally:
        process.terminate()
        process.wait(timeout=15)
        server.server_close()
