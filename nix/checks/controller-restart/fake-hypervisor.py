"""Stands in for cloud-hypervisor: the guest side of the control channel.

It runs with the arguments and in the directory of a real VM. It fetches the
JIT config, then reports memory statistics, as a guest does, each on its own
connection to the socket cloud-hypervisor forwards the control port to. It
leaves what it saw in its directory for the test: argv.json, jitconfig and
stats (the number of reports the controller accepted). It ends, as a VM that
powers off, when the file "stop" appears there. It also answers the two API
requests the controller sends: vm.info with the boot memory, and vm.resize.
"""

import json
import os
import pathlib
import signal
import socket
import socketserver
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler

CONTROL_PORT = 5001
HOLD_JIT = pathlib.Path("/run/fake-hypervisor/hold-jit")
STATS = {
    "op": "stats",
    "memAvailableKiB": 1572864,
    "memTotalKiB": 2097152,
    "psiSomeAvg10": 0,
    "psiFullAvg10": 0,
}


def request(path, message):
    try:
        with socket.socket(socket.AF_UNIX) as s:
            s.settimeout(5)
            s.connect(path)
            s.sendall(json.dumps(message).encode() + b"\n")
            return json.loads(s.makefile().readline())
    except (OSError, ValueError):
        return {}


class API(BaseHTTPRequestHandler):
    def log_message(self, fmt, *args):
        pass

    def answer(self, status, body=b""):
        self.send_response(status)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        info = {"state": "Running", "memory_actual_size": 2 << 30}
        self.answer(200, json.dumps(info).encode())

    def do_PUT(self):
        self.rfile.read(int(self.headers.get("Content-Length") or 0))
        self.answer(204)


class APIServer(socketserver.ThreadingMixIn, socketserver.UnixStreamServer):
    daemon_threads = True


def main():
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(0))
    args = sys.argv[1:]
    api = args[args.index("--api-socket") + 1].removeprefix("path=")
    threading.Thread(target=APIServer(api, API).serve_forever, daemon=True).start()
    vsock = dict(
        field.split("=", 1) for field in args[args.index("--vsock") + 1].split(",")
    )
    control = "%s_%d" % (vsock["socket"], CONTROL_PORT)
    pathlib.Path("argv.json").write_text(json.dumps(args))

    jit = None
    accepted = 0
    while not os.path.exists("stop"):
        if jit is None and not HOLD_JIT.exists():
            jit = request(control, {"op": "jitconfig"}).get("jitconfig")
            if jit is not None:
                pathlib.Path("jitconfig").write_text(jit)
        if request(control, STATS).get("ok"):
            accepted += 1
            pathlib.Path("stats.tmp").write_text(str(accepted))
            os.replace("stats.tmp", "stats")
        time.sleep(0.5)


main()
