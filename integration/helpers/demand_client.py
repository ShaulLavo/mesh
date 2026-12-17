#!/usr/bin/env python3
"""Hold one connection to an on-demand route open until killed.

`http HOST PORT READY` makes one keep-alive request and keeps the connection.
`websocket HOST PORT PATH READY` upgrades and keeps the socket. Either writes the
first response line to READY once the route has answered. A refused connection is
retried for 30 seconds, so a client can wait for a daemon that is starting.
"""
import base64
import os
import socket
import sys
import time


def connect(host, port):
    deadline = time.monotonic() + 30
    while True:
        try:
            return socket.create_connection((host, port), timeout=15)
        except ConnectionRefusedError:
            if time.monotonic() >= deadline:
                raise
            time.sleep(0.05)


def main():
    mode, host, port = sys.argv[1], sys.argv[2], int(sys.argv[3])
    connection = connect(host, port)
    authority = f"[{host}]:{port}" if ":" in host else f"{host}:{port}"
    host_header = b"Host: " + authority.encode("ascii") + b"\r\n"
    if mode == "http":
        ready = sys.argv[4]
        connection.sendall(b"GET / HTTP/1.1\r\n" + host_header + b"\r\n")
    else:
        path, ready = sys.argv[4], sys.argv[5]
        key = base64.b64encode(os.urandom(16))
        connection.sendall(
            b"GET " + path.encode() + b" HTTP/1.1\r\n" + host_header + b"Upgrade: websocket\r\n"
            + b"Connection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: " + key + b"\r\n\r\n"
        )
    response = b""
    while b"\r\n" not in response:
        chunk = connection.recv(4096)
        if not chunk:
            raise SystemExit("connection closed before a response")
        response += chunk
    with open(ready + ".tmp", "w", encoding="utf-8") as output:
        output.write(response.split(b"\r\n", 1)[0].decode("latin-1"))
    os.rename(ready + ".tmp", ready)
    while True:
        time.sleep(60)


if __name__ == "__main__":
    main()
