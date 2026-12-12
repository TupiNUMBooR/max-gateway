#!/usr/bin/env python3
# test-max-callback.py

"""Listen for MAX callbacks using the Compose configuration in the project root."""

import argparse
import json
import os
import re
import shlex
import signal
import subprocess
import sys
from email import policy
from email.parser import BytesParser
from http.client import HTTPException
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from threading import Thread
from urllib.error import HTTPError
from urllib.parse import quote
from urllib.request import HTTPRedirectHandler, Request, build_opener
from uuid import uuid4


CALLBACK_PATH = "/v1/events/messenger"
DEFAULT_GATEWAY = "http://127.0.0.1:17021"


class CallbackHandler(BaseHTTPRequestHandler):
    def do_POST(self):
        if self.path != CALLBACK_PATH:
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
                parts = multipart_parts(self.headers["Content-Type"], body)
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

        lines = [json.dumps(event, ensure_ascii=False, indent=2)]
        lines.extend(f"Attachment {name!r}: {len(data)} bytes" for name, data in parts.items())
        print("\n".join(lines), flush=True)
        self.send_response(204)
        self.end_headers()


def multipart_parts(content_type, body):
    header = content_type.encode("ascii")
    mime = BytesParser(policy=policy.default).parsebytes(b"Content-Type: " + header + b"\r\n\r\n" + body)
    if not mime.is_multipart() or mime.defects:
        raise ValueError("Invalid multipart body")

    parts = {}
    for part in mime.iter_parts():
        name = part.get_param("name", header="Content-Disposition")
        data = part.get_payload(decode=True)
        if not name or name in parts:
            raise ValueError("Missing or duplicate part name")
        if data is None:
            raise ValueError("Invalid multipart part")
        parts[name] = data
    return parts


class NoRedirects(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def gateway_request(gateway, method, path, data=None, headers=None):
    print(f"\n{method} {path}", file=sys.stderr)
    headers = dict(headers or {})
    if isinstance(data, dict):
        data = json.dumps(data).encode("utf-8")
        headers["Content-Type"] = "application/json"

    try:
        request = Request(gateway + path, data=data, headers=headers, method=method)
        try:
            response = build_opener(NoRedirects()).open(request, timeout=30)
        except HTTPError as error:
            response = error
        with response:
            print(f"HTTP {response.status}", file=sys.stderr)
            body = response.read()
    except (OSError, HTTPException, ValueError) as error:
        print(f"Gateway request failed: {error}", file=sys.stderr)
        return b""

    print(body.decode("utf-8", errors="replace"), flush=True)
    return body


def send_file(gateway, chat_id, run_id):
    message = json.dumps({
        "chat_id": chat_id,
        "text": "Тест файла",
        "attachments": [{"part": "file_1", "filename": "hello.txt", "content_type": "text/plain"}],
    }).encode("utf-8")
    boundary = uuid4().hex
    marker = f"--{boundary}\r\n".encode("ascii")
    body = b"".join((
        marker,
        b'Content-Disposition: form-data; name="message"\r\nContent-Type: application/json\r\n\r\n',
        message, b"\r\n",
        marker,
        b'Content-Disposition: form-data; name="file_1"; filename="hello.txt"\r\n',
        b"Content-Type: text/plain\r\n\r\nHello from MAX Gateway smoke test!\n\r\n",
        f"--{boundary}--\r\n".encode("ascii"),
    ))
    gateway_request(gateway, "POST", "/v1/messages", body, {
        "Content-Type": f"multipart/form-data; boundary={boundary}",
        "Idempotency-Key": f"{run_id}-file",
    })


def first_message_id(body):
    try:
        message_ids = json.loads(body)["message_ids"]
        if isinstance(message_ids, list) and message_ids and isinstance(message_ids[0], str):
            return message_ids[0]
    except (KeyError, TypeError, ValueError):
        pass
    return ""


def send_tests(settings):
    chat_id = settings.get("TEST_CHAT_ID")
    if not chat_id:
        print("Напиши боту в MAX и введи chat_id из колбэка: ", end="", file=sys.stderr, flush=True)
        chat_id = sys.stdin.readline().strip()
    if not re.fullmatch(r"-?[0-9]+", chat_id):
        print("Нужен числовой chat_id для отправки. Приёмник продолжает работу.", file=sys.stderr)
        return

    gateway = (settings.get("TEST_GATEWAY_URL") or DEFAULT_GATEWAY).rstrip("/")
    chat_path = f"/v1/chats/{chat_id}"
    run_id = uuid4()

    def send_message(suffix, **message):
        return gateway_request(gateway, "POST", "/v1/messages", {"chat_id": chat_id, **message}, {
            "Idempotency-Key": f"{run_id}-{suffix}",
        })

    response = send_message("text", text="MAX Gateway smoke test")
    send_message("buttons", text="Нажми тестовую кнопку", buttons=[[
        {"type": "action", "text": "Тест callback", "payload": f"test:{run_id}"},
        {"type": "link", "text": "Ссылка", "url": "https://example.org"},
    ]])
    send_file(gateway, chat_id, run_id)

    message_id = first_message_id(response)
    if message_id:
        send_message("reply", reply_to=message_id, text="Тест ответа на сообщение")
        path = f"{chat_path}/messages/{quote(message_id, safe='')}"
        gateway_request(gateway, "PATCH", path, {"text": "MAX Gateway smoke test — edited"})
        gateway_request(gateway, "DELETE", path)
    else:
        print("Шлюз не вернул message_id для правки и удаления.", file=sys.stderr)

    interaction_id = settings.get("TEST_INTERACTION_ID")
    if interaction_id:
        path = f"/v1/interactions/{quote(interaction_id, safe='')}/answer"
        gateway_request(gateway, "POST", path, {"text": "Тест уведомления"})
    gateway_request(gateway, "POST", f"{chat_path}/seen")
    gateway_request(gateway, "POST", f"{chat_path}/typing")


def compose_environment():
    result = subprocess.run(
        ["docker", "compose", "-f", "compose.yml", "config", "--format", "json"],
        stdout=subprocess.PIPE, check=True,
    )
    environment = json.loads(result.stdout)["services"]["max-gateway"]["environment"]
    if not isinstance(environment, dict):
        raise ValueError("Expected a Compose environment for max-gateway")
    return environment


def load_test_settings():
    names = ("TEST_CHAT_ID", "TEST_GATEWAY_URL", "TEST_INTERACTION_ID")
    settings = {name: os.environ.get(name, "") for name in names}
    try:
        lines = Path(".env").read_text(encoding="utf-8-sig").splitlines()
    except FileNotFoundError:
        return settings
    for line in lines:
        name, separator, value = line.partition("=")
        name = re.sub(r"^export[ \t]+", "", name.strip())
        if not separator or name not in settings:
            continue
        if value.lstrip().startswith(("'", '"')):
            settings[name] = shlex.split(value, comments=True)[0]
        else:
            settings[name] = re.split(r"[ \t]+#", value, maxsplit=1)[0].strip()
    return settings


def callback_port(url):
    match = re.fullmatch(
        r"http://(?:host\.docker\.internal|localhost|127\.0\.0\.1)(?::([0-9]{1,5}))?" + CALLBACK_PATH,
        url or "",
    )
    if not match:
        raise ValueError(f"Expected a local HTTP MESSENGER_CALLBACK_URL ending in {CALLBACK_PATH}")
    port = int(match[1] or "80")
    if not 1 <= port <= 65535:
        raise ValueError(f"Invalid callback port: {port}")
    return port


def terminate(signum, _frame):
    raise SystemExit(128 + signum)


def main():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False, epilog=(
        "Optional .env settings: TEST_CHAT_ID, TEST_GATEWAY_URL, TEST_INTERACTION_ID."
    ))
    parser.add_argument("--send", action="store_true", help="run smoke tests against the running gateway")
    args = parser.parse_args()
    signal.signal(signal.SIGTERM, terminate)

    try:
        environment = compose_environment()
        port = callback_port(environment.get("MESSENGER_CALLBACK_URL"))
        test_settings = load_test_settings() if args.send else {}
    except subprocess.CalledProcessError as error:
        return error.returncode
    except (OSError, KeyError, TypeError, ValueError) as error:
        print(f"Callback configuration failed: {error}", file=sys.stderr)
        return 2

    try:
        with ThreadingHTTPServer(("0.0.0.0", port), CallbackHandler) as server:
            print(f"Listening on :{port}{CALLBACK_PATH}", flush=True)
            if not args.send:
                server.serve_forever()
                return 0

            listener = Thread(target=server.serve_forever, daemon=True)
            listener.start()
            try:
                send_tests(test_settings)
                print("Приёмник продолжает работу. Для остановки нажми Ctrl+C.", flush=True)
                listener.join()
            finally:
                server.shutdown()
    except OSError as error:
        print(f"Callback listener failed: {error}", file=sys.stderr)
        return 1

    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except KeyboardInterrupt:
        sys.exit(130)
