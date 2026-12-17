"""Stands in for virtiofsd: it creates its socket and waits."""

import signal
import socket
import sys

path = next(a.split("=", 1)[1] for a in sys.argv if a.startswith("--socket-path="))
signal.signal(signal.SIGTERM, lambda *_: sys.exit(0))
server = socket.socket(socket.AF_UNIX)
server.bind(path)
server.listen()
signal.pause()
