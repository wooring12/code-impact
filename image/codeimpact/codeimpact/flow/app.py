"""AI-Coder 흐름 화면 백엔드(FastAPI, 유닉스 소켓).

- 조회: 패스키 관문을 통과한 사용자. 변경·터미널 입력: ADMIN_USERS에 있는 사용자만.
- edge nginx가 넘겨주는 X-Forwarded-Preferred-Username / X-Forwarded-User / X-Forwarded-Email로 사용자를 본다.
- 화면 미리보기(/preview/after·before/): ci-app이 유닉스 소켓으로 내보내는 웹앱·백엔드 API를 그대로 중계한다.
  데이터 변경 요청은 '후' 스택에 한해 관리자만 가능하고, 변경이 있으면 다음 실행 확인 때 DB를 되돌린다.
"""
from __future__ import annotations

import asyncio
import json
import os
from contextlib import asynccontextmanager
from importlib import resources

import httpx
import yaml
from fastapi import FastAPI, HTTPException, Request, WebSocket
from fastapi.responses import FileResponse, JSONResponse, PlainTextResponse, RedirectResponse, StreamingResponse
from fastapi.staticfiles import StaticFiles
from starlette.background import BackgroundTask

from . import gitws, settings, term, tmuxctl
from .engine import STEP_NAMES, Engine, FlowError, load_models
from .store import Store

STATIC_DIR = str(resources.files(__package__).joinpath("static"))
store = Store()
engine = Engine(store)


def identities(headers) -> set[str]:
    return {v for v in (headers.get("x-forwarded-preferred-username"), headers.get("x-forwarded-user"),
                        headers.get("x-forwarded-email")) if v}


def actor_of(headers) -> str | None:
    return headers.get("x-forwarded-preferred-username") or headers.get("x-forwarded-user")


def is_admin(headers) -> bool:
    return "*" in settings.ADMIN_USERS or bool(identities(headers) & settings.ADMIN_USERS)


def require_admin(request: Request) -> str:
    if not is_admin(request.headers):
        raise HTTPException(403, "변경 권한 없음")
    return actor_of(request.headers) or "local"


def load_scenarios() -> list[dict]:
    try:
        with open(settings.SCENARIOS, encoding="utf-8") as f:
            raw = yaml.safe_load(f) or {}
    except OSError:
        return []
    out = []
    for sid, sc in (raw.get("scenarios") or {}).items():
        # 인수 확인(checks)·캡처 절차(screens)는 판정용이라 화면·에이전트에 내보내지 않는다
        # 단, 확인 화면의 이름·주소는 미리보기에서 바로 열 수 있게 내보낸다(판정 문구는 제외)
        out.append({"id": sid, "title": sc.get("title", sid), "requirement": sc.get("requirement", "").strip(),
                    "scope": sc.get("scope", ""),
                    "screens": [{"name": x.get("name", ""), "path": x.get("path", "/")} for x in sc.get("screens") or []]})
    return out


async def poll_loop() -> None:
    while True:
        try:
            await asyncio.to_thread(engine.tick)
        except Exception:  # noqa: BLE001
            pass
        await asyncio.sleep(settings.POLL_SECONDS)


@asynccontextmanager
async def lifespan(_app: FastAPI):
    os.makedirs(settings.ARTIFACTS, exist_ok=True)
    try:
        from . import verify
        engine.verifier = verify.Verifier(engine, store)
    except Exception:  # noqa: BLE001 - 실행 스택 미구성이어도 화면은 동작
        engine.verifier = None
    task = asyncio.create_task(poll_loop())
    yield
    task.cancel()


app = FastAPI(title="AI-Coder 흐름", lifespan=lifespan, docs_url=None, redoc_url=None, openapi_url=None)


@app.exception_handler(FlowError)
async def flow_error(_request: Request, exc: FlowError):
    return JSONResponse({"detail": str(exc)}, status_code=exc.status)


@app.exception_handler(RuntimeError)
async def runtime_error(_request: Request, exc: RuntimeError):
    return JSONResponse({"detail": str(exc)[:300]}, status_code=502)


@app.get("/")
def index():
    return FileResponse(os.path.join(STATIC_DIR, "index.html"), headers={"Cache-Control": "no-store"})


app.mount("/static", StaticFiles(directory=STATIC_DIR), name="static")
if os.path.isdir("/opt/ci/vendor"):
    app.mount("/vendor", StaticFiles(directory="/opt/ci/vendor"), name="vendor")


@app.get("/healthz")
def healthz():
    return {"ok": True}


@app.get("/api/me")
def me(request: Request):
    return {"user": actor_of(request.headers), "admin": is_admin(request.headers)}


@app.get("/api/overview")
def overview(request: Request):
    active = store.active_run()
    last = store.one("SELECT id FROM run ORDER BY id DESC LIMIT 1")
    models, default_model = load_models()
    try:
        dirty = [{"repo": r, "path": p, "kind": k} for r, p, k in gitws.all_status()][:50] if not active else []
    except Exception as e:  # noqa: BLE001
        dirty = [{"repo": "-", "path": f"작업본 확인 실패: {e}"[:120], "kind": ""}]
    return {
        "user": actor_of(request.headers), "admin": is_admin(request.headers),
        "active_run": active["id"] if active else None, "last_run": last["id"] if last else None,
        "codex_session": tmuxctl.alive(), "workspace_dirty": dirty, "busy": engine.busy, "error": engine.last_error,
        "stack": engine.verifier.status() if engine.verifier is not None else {"configured": False},
        "steps": STEP_NAMES, "scenarios": load_scenarios(), "version": engine.version,
        "models": [{k: m[k] for k in ("id", "label", "note")} for m in models], "default_model": default_model,
    }


@app.get("/api/runs")
def runs():
    out = []
    for r in store.q("SELECT * FROM run ORDER BY id DESC LIMIT 200"):
        sc = engine.score(r, store.turns(r["id"]), store.files(r["id"]), store.steps(r["id"]))
        manifest = json.loads(r["manifest_json"] or "{}")
        checks = store.checks(r["id"])
        top = max((c["round"] for c in checks), default=0)
        judged = [c for c in checks if c["round"] == top and c["name"].startswith(("화면 확인", "인수 확인"))]
        out.append({"id": r["id"], "title": r["title"], "scenario_id": r["scenario_id"], "status": r["status"],
                    "phase": r["phase"], "started_at": r["started_at"], "ended_at": r["ended_at"],
                    "started_by": r["started_by"], "closed_by": r["closed_by"], "note": r["note"],
                    "model": manifest.get("model"), "model_id": manifest.get("model_id"),
                    "tokens": (engine.live[r["id"]].tokens if r["status"] == "진행" and r["id"] in engine.live else None)
                    or json.loads(r["tokens_json"] or "{}"),
                    "score": {k: sc[k] for k in sc if k != "steps"},
                    "judged": len(judged), "judged_passed": sum(1 for c in judged if c["status"] == "통과"),
                    "checks_failed": sum(1 for c in checks if c["status"] == "실패")})
    return {"runs": out}


@app.post("/api/runs")
async def create_run(request: Request):
    actor = require_admin(request)
    body = await request.json()
    run_id = await asyncio.to_thread(engine.start_run, body.get("title") or "", body.get("requirement") or "",
                                     body.get("scenario_id"), actor, body.get("model") or None)
    return {"id": run_id}


@app.get("/api/runs/{run_id}")
async def run_state(run_id: int):
    return await asyncio.to_thread(engine.state, run_id)


@app.get("/api/runs/{run_id}/diff")
async def run_diff(run_id: int):
    return await asyncio.to_thread(engine.diffs, run_id)


@app.get("/api/runs/{run_id}/events")
async def run_events(run_id: int, after: int = -1):
    return {"events": await asyncio.to_thread(engine.events, run_id, after)}


@app.post("/api/runs/{run_id}/develop")
async def run_develop(run_id: int, request: Request):
    actor = require_admin(request)
    body = await request.json()
    await asyncio.to_thread(engine.develop, run_id, body.get("extra") or "", actor)
    return {"ok": True}


@app.post("/api/runs/{run_id}/prompt")
async def run_prompt(run_id: int, request: Request):
    actor = require_admin(request)
    body = await request.json()
    await asyncio.to_thread(engine.extra_prompt, run_id, body.get("text") or "", actor)
    return {"ok": True}


@app.post("/api/runs/{run_id}/interrupt")
async def run_interrupt(run_id: int, request: Request):
    actor = require_admin(request)
    await asyncio.to_thread(engine.interrupt, run_id, actor)
    return {"ok": True}


@app.post("/api/runs/{run_id}/verify")
async def run_verify(run_id: int, request: Request):
    actor = require_admin(request)
    if engine.verifier is None:
        raise HTTPException(503, "실행 스택 미구성")
    await asyncio.to_thread(engine.verifier.request, run_id, "수동", actor)
    return {"ok": True}


@app.post("/api/runs/{run_id}/close")
async def run_close(run_id: int, request: Request):
    actor = require_admin(request)
    body = await request.json()
    await asyncio.to_thread(engine.close, run_id, body.get("decision"), body.get("confirmed"), body.get("note"), actor)
    return {"ok": True}


@app.post("/api/reset")
async def reset(request: Request):
    actor = require_admin(request)
    return await asyncio.to_thread(engine.reset_workspace, actor)


@app.post("/api/stack/prepare")
async def stack_prepare(request: Request):
    actor = require_admin(request)
    if engine.verifier is None:
        raise HTTPException(503, "실행 스택 미구성")
    if store.active_run():
        raise HTTPException(409, "진행 중인 실행 있음")
    return await asyncio.to_thread(engine.verifier.prepare, actor)


@app.get("/api/audit")
def audit():
    return {"rows": store.q("SELECT * FROM audit ORDER BY id DESC LIMIT 200")}


@app.get("/api/stream")
async def stream(request: Request):
    async def gen():
        seen = -1
        idle = 0
        while not await request.is_disconnected():
            if engine.version != seen:
                seen = engine.version
                yield f"data: {json.dumps({'version': seen, 'busy': engine.busy})}\n\n"
                idle = 0
            else:
                idle += 1
                if idle % 30 == 0:
                    yield ": keep-alive\n\n"
            await asyncio.sleep(0.5)
    return StreamingResponse(gen(), media_type="text/event-stream",
                             headers={"Cache-Control": "no-store", "X-Accel-Buffering": "no"})


@app.get("/artifacts/{run_id}/{name:path}")
def artifact(run_id: int, name: str):
    base = os.path.realpath(os.path.join(settings.ARTIFACTS, str(run_id)))
    full = os.path.realpath(os.path.join(base, name))
    if not full.startswith(base + os.sep) or not os.path.isfile(full):
        raise HTTPException(404, "파일 없음")
    if full.endswith((".log", ".patch", ".txt")):
        with open(full, encoding="utf-8", errors="replace") as f:
            return PlainTextResponse(f.read()[-400_000:])
    return FileResponse(full)


# ------------------------------------------------------------ 화면 미리보기(수정 전·후 웹앱을 실제로 열어 본다)
PREVIEW_VARIANTS = {"before": "전", "after": "후"}
_PREVIEW_DROP = {"host", "connection", "keep-alive", "te", "trailers", "transfer-encoding", "upgrade", "content-length",
                 "cookie"}      # cookie: 패스키 로그인 쿠키를 대상 업무 백엔드로 넘기지 않는다
_preview_client: httpx.AsyncClient | None = None


def preview_client() -> httpx.AsyncClient:
    global _preview_client
    if _preview_client is None:
        _preview_client = httpx.AsyncClient(transport=httpx.AsyncHTTPTransport(uds=settings.PREVIEW_SOCK),
                                            base_url="http://preview", timeout=httpx.Timeout(130, connect=5))
    return _preview_client


def _preview_refuse(status: int, message: str) -> JSONResponse:
    # 웹앱(Fineract 화면)이 오류 문구를 그대로 띄울 수 있는 형식
    return JSONResponse({"defaultUserMessage": message, "developerMessage": message,
                         "errors": [{"defaultUserMessage": message, "developerMessage": message}]}, status_code=status)


@app.get("/preview/{variant}")
def preview_root(variant: str):
    if variant not in PREVIEW_VARIANTS:
        raise HTTPException(404, "경로 없음")
    return RedirectResponse(f"{variant}/", status_code=307)


@app.api_route("/preview/{variant}/{path:path}", methods=["GET", "HEAD", "POST", "PUT", "DELETE", "PATCH"])
async def preview(variant: str, path: str, request: Request):
    if variant not in PREVIEW_VARIANTS:
        raise HTTPException(404, "경로 없음")
    write = request.method not in ("GET", "HEAD")
    if write:
        if not path.startswith("fineract-provider/"):
            raise HTTPException(405, "허용되지 않은 요청")
        if not path.rstrip("/").endswith("/authentication"):      # 로그인 요청은 누구나, 그 밖의 변경은 제한
            if variant == "before":
                return _preview_refuse(403, "수정 전 화면은 조회 전용")
            if not is_admin(request.headers):
                return _preview_refuse(403, "변경 권한 없음(조회 전용 사용자)")
            if engine.verifier is None or engine.verifier.busy():
                return _preview_refuse(409, "실행 확인 진행 중 — 완료 후 재시도")
            await asyncio.to_thread(engine.verifier.mark_db_dirty)
            store.audit(actor_of(request.headers) or "local", "미리보기 데이터 변경", None,
                        f"{request.method} /{path}"[:200])
    headers = {k: v for k, v in request.headers.items()
               if k.lower() not in _PREVIEW_DROP and not k.lower().startswith("x-forwarded")}
    url = f"/{variant}/{path}" + (f"?{request.url.query}" if request.url.query else "")
    client = preview_client()
    try:
        upstream = await client.send(client.build_request(request.method, url, headers=headers,
                                                          content=await request.body() if write else None), stream=True)
    except httpx.HTTPError as e:
        return _preview_refuse(502, f"실행 스택 연결 불가: {type(e).__name__}")
    out = {k: v for k, v in upstream.headers.items() if k.lower() not in ("connection", "keep-alive", "transfer-encoding")}
    return StreamingResponse(upstream.aiter_raw(), status_code=upstream.status_code, headers=out,
                             background=BackgroundTask(upstream.aclose))


@app.websocket("/api/term")
async def terminal(ws: WebSocket):
    await term.serve(ws, writable=is_admin(ws.headers))


def main() -> None:
    import uvicorn

    sock = settings.LISTEN_SOCK
    os.makedirs(os.path.dirname(sock), exist_ok=True)
    if os.path.exists(sock):
        os.unlink(sock)
    os.umask(0o077)
    uvicorn.run(app, uds=sock, log_level="warning", proxy_headers=True, forwarded_allow_ips="*")


if __name__ == "__main__":
    main()
