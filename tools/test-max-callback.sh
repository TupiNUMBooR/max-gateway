#!/usr/bin/env bash
# test-max-callback.sh
# Listen for Messenger Gateway v1 callbacks on the Docker host.
set -euo pipefail

exec python3 -u - "${1:-8082}" <<'PY'
from email import policy
from email.parser import BytesParser
from http.server import BaseHTTPRequestHandler, HTTPServer
import json
import sys


class Handler(BaseHTTPRequestHandler):
    def do_POST(self):
        if self.path != "/v1/events/messenger":
            self.send_error(404)
            return

        try:
            length = int(self.headers["Content-Length"])
            if length < 0:
                raise ValueError("Invalid Content-Length")
            body = self.rfile.read(length)
            if len(body) != length:
                raise ValueError("Incomplete request body")

            files = {}
            media_type = self.headers.get_content_type()
            if media_type == "application/json":
                event = json.loads(body)
            elif media_type == "multipart/form-data":
                content_type = self.headers["Content-Type"].encode("ascii")
                mime = BytesParser(policy=policy.default).parsebytes(
                    b"Content-Type: " + content_type + b"\r\n\r\n" + body
                )
                if not mime.is_multipart() or mime.defects:
                    raise ValueError("Invalid multipart body")

                parts = {}
                for part in mime.iter_parts():
                    name = part.get_param("name", header="Content-Disposition")
                    if not name or name in parts:
                        raise ValueError("Missing or duplicate part name")
                    parts[name] = part.get_payload(decode=True)

                event = json.loads(parts.pop("event"))
                files = {name: len(data) for name, data in parts.items()}
            else:
                self.send_error(415)
                return

            if not isinstance(event, dict):
                raise ValueError("Expected an event object")
        except (KeyError, TypeError, ValueError) as error:
            print(f"Invalid callback: {error}", file=sys.stderr)
            self.send_error(400)
            return

        print(json.dumps(event, ensure_ascii=False, indent=2))
        for name, size in files.items():
            print(f"Attachment {name!r}: {size} bytes")
        self.send_response(204)
        self.end_headers()


port = int(sys.argv[1])
with HTTPServer(("0.0.0.0", port), Handler) as server:
    print(f"Listening on :{port}/v1/events/messenger")
    server.serve_forever()
PY
