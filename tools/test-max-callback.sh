#!/usr/bin/env bash
# test-max-callback.sh
# Run from the project root. The callback URL comes from compose.yml.
# Usage: test-max-callback.sh [--send]
# --send calls the running gateway. The listener stays up until Ctrl+C.
# Optional .env settings: TEST_CHAT_ID, TEST_GATEWAY_URL, TEST_INTERACTION_ID.
set -euo pipefail

main() {
  if [[ "${1:-}" == --help || "${1:-}" == -h ]]; then
    cat -- "${BASH_SOURCE[0]}"
    return
  fi

  [[ $# -eq 0 || ( $# -eq 1 && "$1" == --send ) ]] || { echo "Unexpected arguments" >&2; exit 2; }
  source ./.env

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

  if [[ $# -eq 0 ]]; then
    listen
  fi

  workdir=$(mktemp -d)
  ready_file="$workdir/ready"
  server_pid=
  trap cleanup EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM

  listen &
  server_pid=$!
  for ((attempt = 0; attempt < 100; attempt++)); do
    [[ -f "$ready_file" ]] && break
    kill -0 "$server_pid" 2>/dev/null || break
    sleep 0.05
  done
  [[ -f "$ready_file" ]] || { echo 'Callback listener failed to start' >&2; exit 1; }

  gateway="${TEST_GATEWAY_URL:-http://127.0.0.1:17011}"
  send_tests
  echo 'Приёмник продолжает работу. Для остановки нажми Ctrl+C.'
  wait "$server_pid"
}

# region functions

listen() {
  exec python3 -u - "$port" "${ready_file:-}" <<'PY'
from email import policy
from email.parser import BytesParser
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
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

            parts = {}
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

                for part in mime.iter_parts():
                    name = part.get_param("name", header="Content-Disposition")
                    if not name or name in parts:
                        raise ValueError("Missing or duplicate part name")
                    parts[name] = part.get_payload(decode=True)

                event = json.loads(parts.pop("event"))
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
        for name, data in parts.items():
            print(f"Attachment {name!r}: {len(data)} bytes")
        self.send_response(204)
        self.end_headers()


port = int(sys.argv[1])
with HTTPServer(("0.0.0.0", port), Handler) as server:
    print(f"Listening on :{port}/v1/events/messenger")
    if sys.argv[2]:
        Path(sys.argv[2]).touch()
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        sys.exit(130)
PY
}

cleanup() {
  if [[ -n "$server_pid" ]]; then
    kill "$server_pid" 2>/dev/null || true
    wait "$server_pid" 2>/dev/null || true
  fi
  rm -rf -- "$workdir"
}

request() {
  local method="$1" path="$2"
  shift 2
  printf '\n%s %s\n' "$method" "$path" >&2
  curl -sS --max-time 30 -X "$method" "${gateway%/}$path" "$@" \
    -o "$workdir/response.json" -w 'HTTP %{http_code}\n' >&2 || return
  cat -- "$workdir/response.json"
  printf '\n'
}

send_json() {
  request POST /v1/messages \
    -H 'Content-Type: application/json' \
    -H "Idempotency-Key: $1" \
    --data-binary "$2"
}

send_tests() {
  local chat_id="${TEST_CHAT_ID:-}"
  if [[ -z "$chat_id" ]]; then
    printf 'Напиши боту в MAX и введи chat_id из колбэка: ' >&2
    read -r chat_id || chat_id=
  fi
  if [[ ! "$chat_id" =~ ^-?[0-9]+$ ]]; then
    echo 'Нужен числовой chat_id для отправки. Приёмник продолжает работу.' >&2
    return
  fi

  local run_id text_message response buttons fixture message
  local reply_data message_id reply path interaction_id
  local chat_path="/v1/chats/$chat_id"
  run_id=$(python3 -c 'import uuid; print(uuid.uuid4())')

  text_message=$(printf '{"chat_id":"%s","text":"MAX Gateway smoke test"}' "$chat_id")
  response=$(send_json "$run_id-text" "$text_message") || response=
  printf '%s\n' "$response"

  buttons=$(printf '{"chat_id":"%s","text":"Нажми тестовую кнопку","buttons":[[{"type":"action","text":"Тест callback","payload":"test:%s"},{"type":"link","text":"Ссылка","url":"https://example.org"}]]}' "$chat_id" "$run_id")
  send_json "$run_id-buttons" "$buttons" || true

  fixture="$workdir/hello.txt"
  printf 'Hello from MAX Gateway smoke test!\n' >"$fixture"
  message=$(printf '{"chat_id":"%s","text":"Тест файла","attachments":[{"part":"file_1","filename":"hello.txt","content_type":"text/plain"}]}' "$chat_id")
  request POST /v1/messages -H "Idempotency-Key: $run_id-file" \
    --form "message=$message;type=application/json" \
    --form "file_1=@$fixture;filename=hello.txt;type=text/plain" || true

  reply_data=$(python3 -c '
import json, sys
from urllib.parse import quote
try:
    message_id = json.load(sys.stdin)["message_ids"][0]
    path_id = quote(message_id, safe="")
except (ValueError, KeyError, IndexError, TypeError):
    sys.exit(0)

reply = {"chat_id": sys.argv[1], "reply_to": message_id, "text": "Тест ответа на сообщение"}
print(path_id, json.dumps(reply), sep="\t")
' "$chat_id" <<< "$response")
  IFS=$'\t' read -r message_id reply <<< "$reply_data"
  if [[ -n "$message_id" ]]; then
    send_json "$run_id-reply" "$reply" || true
    path="$chat_path/messages/$message_id"
    request PATCH "$path" -H 'Content-Type: application/json' \
      --data-binary '{"text":"MAX Gateway smoke test — edited"}' || true
    request DELETE "$path" || true
  else
    echo 'Шлюз не вернул message_id для правки и удаления.' >&2
  fi

  if [[ -n "${TEST_INTERACTION_ID:-}" ]]; then
    interaction_id=$(python3 -c 'import sys; from urllib.parse import quote; print(quote(sys.argv[1], safe=""))' "$TEST_INTERACTION_ID")
    request POST "/v1/interactions/$interaction_id/answer" \
      -H 'Content-Type: application/json' --data-binary '{"text":"Тест уведомления"}' || true
  fi

  request POST "$chat_path/seen" || true
  request POST "$chat_path/typing" || true
}

# endregion

main "$@"
