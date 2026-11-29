#!/usr/bin/env bash
# test-max-callback.sh
# Run from the project root. The callback URL comes from compose.yml.
# Usage: test-max-callback.sh [--send]
# --send starts the listener, sends test callbacks, and stops the listener.
set -euo pipefail

if [[ "${1:-}" == --help || "${1:-}" == -h ]]; then
  cat -- "${BASH_SOURCE[0]}"
  exit
fi

[[ $# -eq 0 || ( $# -eq 1 && "$1" == --send ) ]] || { echo "Unexpected arguments" >&2; exit 2; }
callback_url=$(docker compose -f compose.yml config --format json | python3 -c '
import json
import sys

print(json.load(sys.stdin)["services"]["max-gateway"]["environment"]["MESSENGER_CALLBACK_URL"])
')
if [[ ! "$callback_url" =~ ^http://(host\.docker\.internal|localhost|127\.0\.0\.1)(:([0-9]{1,5}))?/v1/events/messenger$ ]]; then
  echo 'Expected a local HTTP MESSENGER_CALLBACK_URL ending in /v1/events/messenger' >&2
  exit 2
fi
port=${BASH_REMATCH[3]:-80}
(( 10#$port >= 1 && 10#$port <= 65535 )) || { echo "Invalid callback port: $port" >&2; exit 2; }

listen() {
  exec python3 -u - "$port" <<'PY'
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
}

if [[ "${1:-}" == --send ]]; then
  url="http://127.0.0.1:$port/v1/events/messenger"
  workdir=$(mktemp -d)
  server_pid=
  cleanup() {
    if [[ -n "$server_pid" ]]; then
      kill "$server_pid" 2>/dev/null || true
      wait "$server_pid" 2>/dev/null || true
    fi
    cat -- "$workdir/server.log"
    rm -rf -- "$workdir"
  }
  trap cleanup EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  listen >"$workdir/server.log" 2>&1 &
  server_pid=$!
  for ((attempt = 0; attempt < 100; attempt++)); do
    if grep -q '^Listening on ' "$workdir/server.log"; then
      break
    fi
    kill -0 "$server_pid" 2>/dev/null || break
    sleep 0.05
  done
  grep -q '^Listening on ' "$workdir/server.log" || {
    echo 'Callback listener failed to start' >&2
    exit 1
  }
  fixture="$workdir/hello.txt"
  printf 'Hello from Bash!\n' >"$fixture"

  echo 'Sending button_pressed (JSON)...'
  status=$(curl -fsS --max-time 10 -o /dev/null -w '%{http_code}' "$url" \
    -H 'Content-Type: application/json' \
    --data-binary '{"type":"button_pressed","gateway_id":"test-max","event_id":"test-1","chat_id":"chat-42","user_id":"user-17","interaction_id":"test-click","payload":"buy:5000"}')
  [[ "$status" == 204 ]] || { echo "Expected 204, got $status" >&2; exit 1; }

  echo 'Sending message_received with a file (multipart)...'
  event='{"type":"message_received","gateway_id":"test-max","event_id":"test-2","chat_id":"chat-42","user_id":"user-17","message_id":"test-msg","text":"Hello!","attachments":[{"part":"file_1","filename":"hello.txt","content_type":"text/plain"}]}'
  status=$(curl -fsS --max-time 10 -o /dev/null -w '%{http_code}' "$url" \
    --form "event=$event;type=application/json" \
    --form "file_1=@$fixture;filename=hello.txt;type=text/plain")
  [[ "$status" == 204 ]] || { echo "Expected 204, got $status" >&2; exit 1; }
  echo 'Both callbacks returned 204.'
  exit
fi

listen
