#!/usr/bin/env python3
import argparse
import base64
import json
import os
from pathlib import Path
import socket
import ssl
import sqlite3
import subprocess

from http_fixture import MARKER, receive_frame, receive_headers


def run(*arguments):
    return subprocess.run(arguments, check=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE).stdout


def fixture_ports(pid):
    listeners, ports = [], []
    base = 25000 + pid % 700 * 32
    for offset in range(700 * 32):
        listener = socket.socket()
        port = 25000 + (base - 25000 + offset) % (700 * 32)
        try:
            listener.bind(('127.0.0.1', port))
        except OSError:
            listener.close()
            continue
        listeners.append(listener)
        ports.append(port)
        if len(ports) == 3:
            break
    for listener in listeners:
        listener.close()
    if len(ports) != 3:
        raise RuntimeError('no fixture ports')
    return ports


def configure(root, pid):
    ports = fixture_ports(pid)
    _, proxy, _ = ports
    (root / 'ports').write_text('\n'.join(map(str, ports)) + '\n')
    run('openssl', 'req', '-x509', '-newkey', 'ec', '-pkeyopt', 'ec_paramgen_curve:P-256',
        '-sha256', '-nodes', '-days', '30', '-subj', '/CN=*.mesh.test',
        '-addext', 'subjectAltName=DNS:*.mesh.test,DNS:*.old.test,DNS:*.mesh.mesh.test,DNS:fregat.old.test',
        '-keyout', str(root / 'tls.key'),
        '-out', str(root / 'tls.pem'))
    token_path = root / 'cf.token'
    token_path.write_text('integration-dummy-token\n')
    os.chmod(token_path, 0o600)
    (root / 'tls-config.json').write_text(json.dumps({
        'environment': 'live',
        'email': 'integration@mesh.test',
        'acceptTerms': True,
        'sans': ['*.mesh.test', '*.old.test', '*.mesh.mesh.test', 'fregat.old.test'],
        'privateNames': ['host.mesh.mesh.test'],
        'zones': [
            {'domain': 'mesh.test', 'tokenFile': str(token_path)},
            {'domain': 'old.test', 'tokenFile': str(token_path)},
        ],
    }))
    peers = {
        'owner-client': {'DNSName': 'phone.app.test.', 'TailscaleIPs': ['100.64.0.9'], 'Online': True, 'UserID': 1},
        'other-user': {'DNSName': 'outsider.app.test.', 'TailscaleIPs': ['100.64.0.10'], 'Online': True, 'UserID': 2},
    }
    status = {
        'BackendState': 'Running',
        'Self': {'DNSName': 'host.app.test.', 'TailscaleIPs': ['127.0.0.1'], 'Online': True, 'UserID': 1},
        'Peer': peers,
    }
    (root / 'status.json').write_text(json.dumps(status))
    (root / 'serve-status.json').write_text(json.dumps({
        'TCP': {'443': {'TCPForward': f'127.0.0.1:{proxy}', 'ProxyProtocol': 1}}
    }))


def websocket_echo(connection, host):
    key = base64.b64encode(os.urandom(16)).decode()
    headers = ['GET /socket HTTP/1.1', f'Host: {host}', f'Origin: https://{host}',
               'Connection: Upgrade', 'Upgrade: websocket', 'Sec-WebSocket-Version: 13', f'Sec-WebSocket-Key: {key}']
    connection.sendall(('\r\n'.join(headers) + '\r\n\r\n').encode())
    response = receive_headers(connection)
    if not response.startswith(b'HTTP/1.1 101 '):
        raise RuntimeError(f'WebSocket upgrade failed: {response!r}')
    mask = os.urandom(4)
    masked = bytes(value ^ mask[index % 4] for index, value in enumerate(MARKER))
    connection.sendall(bytes((0x81, 0x80 | len(MARKER))) + mask + masked)
    opcode, payload = receive_frame(connection)
    if opcode != 1 or payload != MARKER + b'|xfp=https':
        raise RuntimeError(f'unexpected WebSocket response: {payload!r}')
    print(payload.decode())


def websocket(root, port, app_id):
    host = app_id + '.mesh.test'
    with socket.create_connection(('127.0.0.1', port), timeout=5) as raw:
        raw.sendall(f'PROXY TCP4 100.64.0.9 127.0.0.1 12345 {port}\r\n'.encode())
        context = ssl.create_default_context(cafile=str(root / 'tls.pem'))
        with context.wrap_socket(raw, server_hostname=host) as connection:
            websocket_echo(connection, host)


def expire(root, app_id):
    # Set the persisted SQLite deadline while the daemon is stopped to exercise recovery and sweep cleanup.
    with sqlite3.connect(root / 'state' / 'mesh.db') as database:
        database.execute(
            'UPDATE app_registry_apps SET expires_at_ms = ? WHERE label = ?',
            (946684800000, app_id),
        )


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('operation', choices=('configure', 'websocket', 'expire'))
    parser.add_argument('root', type=Path)
    parser.add_argument('arguments', nargs='*')
    args = parser.parse_args()
    if args.operation == 'configure':
        configure(args.root, int(args.arguments[0]))
    elif args.operation == 'expire':
        expire(args.root, args.arguments[0])
    else:
        websocket(args.root, int(args.arguments[0]), args.arguments[1])


if __name__ == '__main__':
    main()
