#!/usr/bin/env python3
# DS4 tailnet proxy: exposes the localhost-bound ds4-server to the Tailscale IP only.
# 100.75.236.123:8090  ->  127.0.0.1:8080
# Zero dependencies. Designed to run under launchd (KeepAlive). Retries bind until
# the Tailscale interface is up (e.g. right after a reboot).
import socket
import threading
import time
import sys

LISTEN = ("100.75.236.123", 8090)  # tailnet IP only (not LAN/all-interfaces)
TARGET = ("127.0.0.1", 8080)       # ds4-server


def pipe(a, b):
    try:
        while True:
            data = a.recv(65536)
            if not data:
                break
            b.sendall(data)
    except Exception:
        pass
    finally:
        for s in (a, b):
            try:
                s.close()
            except Exception:
                pass


def handle(client):
    try:
        upstream = socket.create_connection(TARGET, timeout=10)
    except Exception:
        client.close()
        return
    threading.Thread(target=pipe, args=(client, upstream), daemon=True).start()
    threading.Thread(target=pipe, args=(upstream, client), daemon=True).start()


def main():
    srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    # Retry bind: the Tailscale IP may not exist yet at boot.
    while True:
        try:
            srv.bind(LISTEN)
            break
        except OSError as e:
            print("bind %s:%d failed (%s); retrying in 3s" % (LISTEN[0], LISTEN[1], e),
                  flush=True)
            time.sleep(3)
    srv.listen(128)
    print("ds4 tailproxy listening on %s:%d -> %s:%d" % (LISTEN + TARGET), flush=True)
    while True:
        try:
            client, _ = srv.accept()
        except Exception as e:
            print("accept error: %s" % e, flush=True)
            time.sleep(1)
            continue
        handle(client)


if __name__ == "__main__":
    try:
        main()
    except KeyboardInterrupt:
        sys.exit(0)
