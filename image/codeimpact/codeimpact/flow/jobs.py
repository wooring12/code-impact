"""ci-app 작업 실행기(jobd) 클라이언트 — 유닉스 소켓 HTTP."""
from __future__ import annotations

import http.client
import json
import socket
import time

from . import settings


class _Conn(http.client.HTTPConnection):
    def __init__(self, timeout: float = 15):
        super().__init__("jobd", timeout=timeout)

    def connect(self) -> None:
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.settimeout(self.timeout)
        self.sock.connect(settings.JOBD_SOCK)


def _call(method: str, path: str, body: dict | None = None) -> dict:
    c = _Conn()
    try:
        c.request(method, path, json.dumps(body).encode() if body is not None else None,
                  {"Content-Type": "application/json"})
        return json.loads(c.getresponse().read() or b"{}")
    finally:
        c.close()


def status() -> dict:
    try:
        return _call("GET", "/status")
    except Exception as e:  # noqa: BLE001
        return {"configured": False, "error": f"{type(e).__name__}: {e}"[:160]}


def run(job: str, args: dict, timeout: float = 3000, on_start=None) -> dict:
    """작업을 시작하고 끝날 때까지 기다린다. 다른 작업이 돌고 있으면 잠시 기다렸다가 다시 시도한다."""
    deadline = time.time() + timeout
    while True:
        res = _call("POST", "/jobs", {"job": job, "args": args})
        if "id" in res:
            break
        if time.time() > deadline or "실행 중" not in res.get("error", ""):
            return {"ok": False, "summary": res.get("error", "작업 시작 실패")}
        time.sleep(3)
    if on_start:
        on_start()
    while time.time() < deadline:
        time.sleep(2)
        try:
            j = _call("GET", f"/jobs/{res['id']}")
        except Exception:  # noqa: BLE001
            continue
        if j.get("state") == "done":
            return j.get("result") or {"ok": False, "summary": "결과 없음"}
    return {"ok": False, "summary": "작업 대기 시간 초과"}
