"""Codex <-> 모델 서버 Responses API 중계기 (컨테이너 내부 127.0.0.1 전용).

기본 대상은 SGLang(CI_LLM_UPSTREAM). 주소 앞에 /이름/ 을 붙이면 CI_LLM_UPSTREAMS 에 적은 다른 대상으로 보낸다.
예: CI_LLM_UPSTREAMS="gw=https://게이트웨이주소" → http://127.0.0.1:18000/gw/v1/responses 는 게이트웨이로 간다.

Codex는 MCP 도구를 Responses API의 'namespace' 도구로 묶어 보내는데, SGLang은 이 형식을 무시해
모델이 MCP 도구를 보지 못한다. 요청의 namespace 도구를 일반 function 도구(mcp__서버__도구)로 펼치고,
응답의 function_call 이름은 다시 (namespace, name)으로 되돌린다. 그 외 내용은 그대로 전달한다.

첫 응답 지연 대응: 외부 제공자는 가끔 요청 하나를 몇 분씩 붙잡고 답을 시작하지 않는다(같은 요청을 다시 보내면 바로 답한다).
CI_LLM_FIRST_TIMEOUTS="gw=60" 처럼 대상별 '첫 응답 대기 한도(초)'를 주면, 그 시간 안에 내용 있는 응답이 시작되지 않을 때
연결을 끊고 같은 요청을 다시 보낸다(최대 CI_LLM_FIRST_TRIES회). Codex에는 아직 아무것도 보내지 않은 상태라 재요청이 드러나지 않는다.
"""
from __future__ import annotations

import http.server
import itertools
import json
import os
import socket
import sys
import time
import urllib.error
import urllib.request

UPSTREAM = os.environ.get("CI_LLM_UPSTREAM", "http://qwen-llm:30000")
UPSTREAMS = dict(part.strip().split("=", 1) for part in os.environ.get("CI_LLM_UPSTREAMS", "").split(",") if "=" in part)
FIRST_TIMEOUTS = {k.strip(): float(v) for k, v in (part.split("=", 1) for part in os.environ.get("CI_LLM_FIRST_TIMEOUTS", "").split(",") if "=" in part)}
FIRST_TRIES = max(1, int(os.environ.get("CI_LLM_FIRST_TRIES", "4")))
LONG_TIMEOUT = 900
PREAMBLE = ("response.created", "response.in_progress")      # 내용 없이 먼저 오는 알림: 이것만 오고 멈추는 경우도 지연으로 본다
LISTEN = int(os.environ.get("CI_LLM_SHIM_PORT", "18000"))
SEP = "__"


def flatten(req: dict) -> dict[str, tuple[str, str]]:
    """namespace 도구를 펼치고, 펼친 이름 -> (namespace, 원래 이름) 대응표를 돌려준다."""
    mapping: dict[str, tuple[str, str]] = {}
    tools = []
    for t in req.get("tools") or []:
        if t.get("type") == "namespace" and isinstance(t.get("tools"), list):
            ns = t.get("name", "")
            for sub in t["tools"]:
                flat = f"{ns}{SEP}{sub.get('name')}"
                mapping[flat] = (ns, sub.get("name"))
                ft = {k: v for k, v in sub.items() if k != "namespace"}
                ft["type"] = "function"
                ft["name"] = flat
                if t.get("description") and ft.get("description"):
                    ft["description"] = f"[{ns}] {ft['description']}"
                tools.append(ft)
        else:
            tools.append(t)
    if mapping:
        req["tools"] = tools
    # 이전 턴의 namespace 호출 기록도 펼친 이름으로 맞춘다.
    for item in req.get("input") or []:
        if isinstance(item, dict) and item.get("type") == "function_call" and item.get("namespace"):
            flat = f"{item['namespace']}{SEP}{item['name']}"
            mapping.setdefault(flat, (item["namespace"], item["name"]))
            item["name"] = flat
            item.pop("namespace", None)
    return mapping


def restore(obj, mapping: dict[str, tuple[str, str]]):
    if isinstance(obj, dict):
        if obj.get("type") == "function_call" and obj.get("name") in mapping:
            obj["namespace"], obj["name"] = mapping[obj["name"]]
        for v in obj.values():
            restore(v, mapping)
    elif isinstance(obj, list):
        for v in obj:
            restore(v, mapping)
    return obj


def route(path: str) -> tuple[str, str, float]:
    """요청 주소 → (대상 서버, 대상 주소, 첫 응답 대기 한도 초). /이름/… 이 등록된 이름이면 그 서버로, 아니면 기본 서버로 보낸다."""
    head, _, rest = path.lstrip("/").partition("/")
    if head in UPSTREAMS:
        return UPSTREAMS[head].rstrip("/"), "/" + rest, FIRST_TIMEOUTS.get(head, 0.0)
    return UPSTREAM, path, FIRST_TIMEOUTS.get("default", 0.0)


def log(msg: str) -> None:
    print(f"{time.strftime('%m-%d %H:%M:%S')} llm-shim {msg}", file=sys.stderr, flush=True)


def is_content(line: bytes) -> bool:
    """SSE 한 줄이 '내용 있는 응답'의 시작인지. 빈 줄·주석(핑)·event 줄·시작 알림은 아니다."""
    if not line.startswith(b"data:"):
        return False
    try:
        return json.loads(line[5:]).get("type") not in PREAMBLE
    except (ValueError, AttributeError):
        return True


class FirstByteTimeout(Exception):
    pass


def open_stream(req: urllib.request.Request, first: float):
    """대상에 요청을 보내고 (응답, 먼저 읽어 둔 줄들)을 돌려준다.

    first > 0 이면 그 시간 안에 응답 머리말과 내용 있는 첫 줄이 와야 한다. 못 오면 FirstByteTimeout.
    스트림이 아닌 응답(오류 JSON 등)은 머리말만 확인하고 바로 돌려준다.
    """
    if first <= 0:
        return urllib.request.urlopen(req, timeout=LONG_TIMEOUT), []
    start = time.monotonic()
    try:
        resp = urllib.request.urlopen(req, timeout=first)
    except urllib.error.HTTPError:
        raise
    except (socket.timeout, TimeoutError) as e:
        raise FirstByteTimeout("응답 머리말 없음") from e
    except urllib.error.URLError as e:
        if isinstance(e.reason, (socket.timeout, TimeoutError)):
            raise FirstByteTimeout("응답 머리말 없음") from e
        raise
    if "text/event-stream" not in resp.headers.get("Content-Type", ""):
        return resp, []
    head: list[bytes] = []
    try:
        while True:
            line = resp.readline()
            if not line:                      # 내용 없이 끝난 스트림: 받은 만큼 그대로 넘긴다
                return resp, head
            head.append(line)
            if is_content(line):
                break
            if time.monotonic() - start > first:
                raise FirstByteTimeout("시작 알림 뒤 내용 없음")
    except (socket.timeout, TimeoutError) as e:
        resp.close()
        raise FirstByteTimeout("내용 있는 첫 줄 없음") from e
    except FirstByteTimeout:
        resp.close()
        raise
    try:                                      # 내용이 오기 시작했으면 이후는 넉넉한 한도로 읽는다
        resp.fp.raw._sock.settimeout(LONG_TIMEOUT)
    except AttributeError:
        pass
    return resp, head


class Handler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def _forward(self, body: bytes | None) -> None:
        mapping: dict = {}
        if body and self.path.endswith("/responses"):
            try:
                req = json.loads(body)
                mapping = flatten(req)
                body = json.dumps(req).encode()
            except ValueError:
                pass
        hdrs = {k: v for k, v in self.headers.items() if k.lower() in ("content-type", "authorization", "accept")}
        upstream, path, first = route(self.path)
        if not (body and path.endswith("/responses")):
            first = 0.0                       # 첫 응답 한도는 모델 응답 요청에만 건다
        resp, head, err = None, [], None
        for attempt in range(1, (FIRST_TRIES if first > 0 else 1) + 1):
            req = urllib.request.Request(upstream + path, data=body, headers=hdrs, method=self.command)
            try:
                resp, head = open_stream(req, first)
                err = None
                break
            except urllib.error.HTTPError as e:
                resp, err = e, None
                break
            except FirstByteTimeout as e:
                err = e
                log(f"{upstream}{path} 첫 응답 {first:.0f}초 초과({e}) · 시도 {attempt}/{FIRST_TRIES}")
            except Exception as e:  # noqa: BLE001 - 대상 서버 연결 실패
                err = e
                break
        if err is not None or resp is None:   # Codex가 다시 시도하도록 502로 알린다
            e = err
            data = json.dumps({"error": {"message": f"upstream {upstream}: {type(e).__name__}: {e}"[:300]}}).encode()
            self.send_response(502)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(data)))
            self.send_header("Connection", "close")
            self.end_headers()
            self.wfile.write(data)
            self.close_connection = True
            return
        self.send_response(resp.status)
        ctype = resp.headers.get("Content-Type", "")
        for k, v in resp.headers.items():
            if k.lower() not in ("transfer-encoding", "connection", "content-length"):
                self.send_header(k, v)
        self.send_header("Connection", "close")
        if "text/event-stream" in ctype:
            self.end_headers()
            for line in itertools.chain(head, resp):
                if mapping and line.startswith(b"data: ") and b"function_call" in line:
                    try:
                        line = b"data: " + json.dumps(restore(json.loads(line[6:]), mapping)).encode() + b"\n"
                    except ValueError:
                        pass
                self.wfile.write(line)
                self.wfile.flush()
        else:
            data = resp.read()
            if mapping and b"function_call" in data:
                try:
                    data = json.dumps(restore(json.loads(data), mapping)).encode()
                except ValueError:
                    pass
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)
        self.close_connection = True

    def _safe(self, body: bytes | None) -> None:
        try:
            self._forward(body)
        except (BrokenPipeError, ConnectionResetError):
            # Codex가 응답을 다 받고(또는 턴 중단으로) 먼저 끊은 경우: 오류가 아니므로 기록을 남기지 않는다
            self.close_connection = True

    def do_POST(self) -> None:  # noqa: N802
        self._safe(self.rfile.read(int(self.headers.get("Content-Length") or 0)))

    def do_GET(self) -> None:  # noqa: N802
        self._safe(None)

    def log_message(self, *args) -> None:
        pass


def main() -> None:
    http.server.ThreadingHTTPServer(("127.0.0.1", LISTEN), Handler).serve_forever()


if __name__ == "__main__":
    main()
