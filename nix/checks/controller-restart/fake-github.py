"""The part of GitHub that microvm-scaleset talks to, for one organization.

The test sets how many jobs are assigned by writing a number to
/run/fake-github/assigned. Removed runners are appended to
/run/fake-github/removed.
"""

import base64
import json
import pathlib
import re
import ssl
import sys
import threading
import time
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

STATE = pathlib.Path("/run/fake-github")
SERVICE = "https://api.github.com/svc"
lock = threading.Lock()
scale_sets = {}
runners = {}
# The assignment count each session last told the controller.
told = {}
message_id = 0


def assigned():
    try:
        return int((STATE / "assigned").read_text())
    except (OSError, ValueError):
        return 0


def statistics(n):
    return {"totalAssignedJobs": n, "totalRegisteredRunners": len(runners)}


def admin_token():
    def part(value):
        raw = json.dumps(value).encode()
        return base64.urlsafe_b64encode(raw).rstrip(b"=").decode()

    return ".".join(
        [part({"alg": "HS256", "typ": "JWT"}), part({"exp": 4102444800}), "c2ln"]
    )


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, fmt, *args):
        sys.stderr.write("%s %s\n" % (self.command, self.path))

    def reply(self, status, body=None):
        raw = b"" if body is None else json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def body(self):
        length = int(self.headers.get("Content-Length") or 0)
        return json.loads(self.rfile.read(length) or b"null")

    def handle_request(self):
        global message_id
        method = self.command
        path, _, query = self.path.partition("?")
        params = dict(p.split("=", 1) for p in query.split("&") if "=" in p)
        body = self.body()

        if method == "GET" and re.fullmatch(r"/orgs/[^/]+/installation", path):
            return self.reply(200, {"id": 1})
        if method == "POST" and path == "/app/installations/1/access_tokens":
            return self.reply(
                201, {"token": "access", "expires_at": "2099-01-01T00:00:00Z"}
            )
        if method == "POST" and path.endswith("/actions/runners/registration-token"):
            return self.reply(
                201, {"token": "registration", "expires_at": "2099-01-01T00:00:00Z"}
            )
        if method == "POST" and path == "/actions/runner-registration":
            return self.reply(200, {"url": SERVICE + "/", "token": admin_token()})

        if not path.startswith("/svc/"):
            return self.reply(404, {"message": "unknown " + path})
        path = path[len("/svc"):]
        sets = "/_apis/runtime/runnerscalesets"
        agents = "/_apis/distributedtask/pools/0/agents"

        with lock:
            if path == sets and method == "GET":
                found = [s for s in scale_sets.values() if s["name"] == params["name"]]
                return self.reply(200, {"count": len(found), "value": found})
            if path == sets and method == "POST":
                body["id"] = len(scale_sets) + 1
                scale_sets[body["id"]] = body
                return self.reply(200, body)
            if m := re.fullmatch(sets + r"/(\d+)", path):
                if method == "PATCH":
                    body["id"] = int(m[1])
                    scale_sets[body["id"]] = body
                    return self.reply(200, body)
            if re.fullmatch(sets + r"/\d+/sessions", path) and method == "POST":
                session = str(uuid.uuid4())
                told[session] = assigned()
                return self.reply(
                    200,
                    {
                        "sessionId": session,
                        "ownerName": body["ownerName"],
                        "messageQueueUrl": SERVICE + "/queue/" + session,
                        "messageQueueAccessToken": "queue",
                        "statistics": statistics(told[session]),
                    },
                )
            if m := re.fullmatch(sets + r"/\d+/sessions/([0-9a-f-]+)", path):
                if method == "DELETE":
                    told.pop(m[1], None)
                    return self.reply(204)
            if re.fullmatch(sets + r"/\d+/generatejitconfig", path):
                runner = {
                    "id": len(runners) + 100,
                    "name": body["name"],
                    "runnerScaleSetId": 1,
                }
                runners[runner["id"]] = runner
                return self.reply(
                    200,
                    {"runner": runner, "encodedJITConfig": "jit-for-" + body["name"]},
                )
            if path == agents and method == "GET":
                found = [r for r in runners.values() if r["name"] == params["agentName"]]
                return self.reply(200, {"count": len(found), "value": found})
            if m := re.fullmatch(agents + r"/(\d+)", path):
                if method == "DELETE":
                    runner = runners.pop(int(m[1]), None)
                    if runner:
                        with open(STATE / "removed", "a") as f:
                            f.write(runner["name"] + "\n")
                    return self.reply(204)
            if re.fullmatch(r"/queue/[0-9a-f-]+/\d+", path) and method == "DELETE":
                return self.reply(204)

        if m := re.fullmatch(r"/queue/([0-9a-f-]+)", path):
            # The long poll: a message when the assignment changed, else 202.
            deadline = time.time() + 2
            while time.time() < deadline:
                with lock:
                    if m[1] not in told:
                        return self.reply(404, {"message": "no such session"})
                    now = assigned()
                    if now != told[m[1]]:
                        told[m[1]] = now
                        message_id += 1
                        return self.reply(
                            200,
                            {
                                "messageId": message_id,
                                "messageType": "RunnerScaleSetJobMessages",
                                "body": "[]",
                                "statistics": statistics(now),
                            },
                        )
                time.sleep(0.2)
            return self.reply(202)

        return self.reply(404, {"message": "unknown %s %s" % (method, path)})

    do_GET = do_POST = do_PATCH = do_DELETE = handle_request


def main():
    cert, key = sys.argv[1:3]
    STATE.mkdir(exist_ok=True)
    server = ThreadingHTTPServer(("127.0.0.1", 443), Handler)
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(cert, key)
    server.socket = context.wrap_socket(server.socket, server_side=True)
    server.serve_forever()


main()
