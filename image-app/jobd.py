#!/usr/bin/env python3
"""ci-app 작업 실행기: 유닉스 소켓으로 '이름이 정해진 작업'만 받아 실행한다(임의 명령 실행 없음).

작업: web-build · backend-build · backend-start · backend-stop · db-reset · prepare-baseline · shots · accept
한 번에 한 작업만 실행한다. 상태 조회(GET /status, GET /jobs/<id>)는 언제나 가능.

화면 미리보기: 두 번째 유닉스 소켓(preview.sock)으로 빌드된 웹앱과 백엔드 API를 내보낸다(ci-flow가 중계).
  /after/...  → "후" 스택,  /before/... → "전" 스택.  /<스택>/fineract-provider/... 는 해당 백엔드로 전달.

구성
- "후" 스택: 작업본(/workspace) 빌드 결과 — 웹 127.0.0.1:4300, 백엔드 127.0.0.1:8080, DB fineract_default
- "전" 스택: 원본 커밋 빌드 보관본(/baseline) — 웹 127.0.0.1:4301, 백엔드 127.0.0.1:8081, DB fineract_default_before
"""
from __future__ import annotations

import base64
import email.utils
import functools
import gzip
import http.client
import http.server
import json
import mimetypes
import os
import re
import shutil
import signal
import socket
import socketserver
import subprocess
import threading
import time
import urllib.error
import urllib.parse
import urllib.request

SOCK = os.environ.get("CI_JOBD_SOCK", "/run/app/jobd.sock")
PREVIEW_SOCK = os.environ.get("CI_PREVIEW_SOCK", "/run/app/preview.sock")
WS = "/workspace"
BASELINE = "/baseline"
ART = "/artifacts"
PGHOST = os.environ.get("PGHOST", "ci-app-db")
PGPASSWORD = os.environ.get("PGPASSWORD", "")
WEB_DIST = "dist/web-app/browser"
STACK = {
    "후": {"web_port": 4300, "api_port": 8080, "db": "fineract_default", "tenants": "fineract_tenants",
          "web_dir": f"{WS}/web-app/{WEB_DIST}", "jar_glob": f"{WS}/fineract/fineract-provider/build/libs"},
    "전": {"web_port": 4301, "api_port": 8081, "db": "fineract_default_before", "tenants": "fineract_tenants_before",
          "web_dir": f"{BASELINE}/web-dist", "jar_glob": BASELINE},
}
MAX_WORKERS = os.environ.get("CI_GRADLE_WORKERS", "8")
LOGIN = {"user": os.environ.get("CI_APP_USER", "mifos"), "pass": os.environ.get("CI_APP_PASS", "password")}

lock = threading.Lock()
jobs: dict[str, dict] = {}
backends: dict[str, subprocess.Popen] = {}
seq = 0


def now() -> str:
    return time.strftime("%Y-%m-%dT%H:%M:%S")


def log_path(args: dict, name: str) -> str:
    d = os.path.join(ART, str(args.get("run", "_stack")), "logs")
    os.makedirs(d, exist_ok=True)
    return os.path.join(d, f"r{args.get('round', 0)}-{name}.log")


def rel(p: str, args: dict) -> str:
    return os.path.relpath(p, os.path.join(ART, str(args.get("run", "_stack"))))


def run_cmd(cmd: list[str], cwd: str, log: str, timeout: int, env: dict | None = None) -> int:
    with open(log, "ab") as f:
        f.write(f"$ {' '.join(cmd)}\n".encode())
        f.flush()
        p = subprocess.Popen(cmd, cwd=cwd, stdout=f, stderr=subprocess.STDOUT, env={**os.environ, **(env or {})},
                             start_new_session=True)
        try:
            return p.wait(timeout=timeout)
        except subprocess.TimeoutExpired:
            os.killpg(p.pid, signal.SIGKILL)
            f.write(f"\n[시간 초과 {timeout}초]\n".encode())
            return 124


def error_lines(log: str, patterns: str, limit: int = 30, context: int = 2) -> str:
    try:
        lines = open(log, encoding="utf-8", errors="replace").read().splitlines()
    except OSError:
        return ""
    rx, out, last = re.compile(patterns), [], -10
    for i, line in enumerate(lines):
        if rx.search(line):
            start = max(i, last + 1)
            out += [re.sub(r"\x1b\[[0-9;]*m", "", x) for x in lines[start:i + 1 + context]]
            last = i + context
            if len(out) >= limit:
                break
    return "\n".join(out[:limit]) or "\n".join(lines[-15:])


def psql(sql: str, db: str = "postgres") -> tuple[int, str]:
    r = subprocess.run(["psql", "-h", PGHOST, "-U", "postgres", "-d", db, "-v", "ON_ERROR_STOP=1", "-Atc", sql],
                       capture_output=True, text=True, env={**os.environ, "PGPASSWORD": PGPASSWORD}, timeout=120)
    return r.returncode, (r.stdout + r.stderr).strip()


def http_get(url: str, auth: bool = False, timeout: int = 10, method: str = "GET", body: dict | None = None):
    req = urllib.request.Request(url, method=method, data=json.dumps(body).encode() if body is not None else None)
    req.add_header("Fineract-Platform-TenantId", "default")
    req.add_header("Content-Type", "application/json")
    if auth:
        req.add_header("Authorization", "Basic " + base64.b64encode(f"{LOGIN['user']}:{LOGIN['pass']}".encode()).decode())
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            return r.status, r.read().decode("utf-8", "replace")
    except urllib.error.HTTPError as e:
        return e.code, e.read().decode("utf-8", "replace")
    except Exception as e:  # noqa: BLE001
        return 0, f"{type(e).__name__}: {e}"


def find_jar(variant: str) -> str | None:
    d = STACK[variant]["jar_glob"]
    try:
        cands = [os.path.join(d, f) for f in os.listdir(d) if f.startswith("fineract-provider") and f.endswith(".jar")
                 and "plain" not in f]
    except OSError:
        return None
    return max(cands, key=os.path.getmtime) if cands else None


def backend_up(variant: str) -> bool:
    code, _ = http_get(f"http://127.0.0.1:{STACK[variant]['api_port']}/fineract-provider/actuator/health", timeout=4)
    return code == 200


# ------------------------------------------------------------------ 작업
def job_web_build(args: dict) -> dict:
    log = log_path(args, "web-build")
    code = run_cmd(["npx", "ng", "build", "--configuration", "development"], f"{WS}/web-app", log, 900)
    ok = code == 0
    return {"ok": ok, "log": rel(log, args),
            "summary": "빌드 성공" if ok else error_lines(log, r"\[ERROR\]|✘|error TS|NG\d{3,}|Error:", 30, 3)}


GRADLE_LOCK_MARKS = (b"Timeout waiting to lock", b"Could not create service of type")
GRADLE_LOCK_TRIES = 4


def job_backend_build(args: dict) -> dict:
    """작업본 백엔드 빌드.

    에이전트가 개발 턴에서 직접 돌린 Gradle(시험·검사)이 아직 끝나지 않았으면 같은 작업본의 .gradle 잠금을 쥐고 있어
    "Gradle could not start your build"로 실패한다. 코드 문제가 아니므로 에이전트에 넘기지 않고 잠시 기다렸다 다시 빌드한다.
    """
    log = log_path(args, "backend-build")
    waited = 0
    for attempt in range(1, GRADLE_LOCK_TRIES + 1):
        start = os.path.getsize(log) if os.path.exists(log) else 0
        code = run_cmd(["./gradlew", "--no-daemon", ":fineract-provider:bootJar", "-x", "test", "--max-workers", MAX_WORKERS],
                       f"{WS}/fineract", log, 2400)
        if code == 0 or attempt == GRADLE_LOCK_TRIES:
            break
        with open(log, "rb") as f:
            f.seek(start)
            out = f.read()
        if not any(m in out for m in GRADLE_LOCK_MARKS):
            break
        with open(log, "ab") as f:
            f.write(f"\n[Gradle 잠금 충돌 — 90초 뒤 다시 빌드 {attempt}/{GRADLE_LOCK_TRIES - 1}]\n".encode())
        waited += 1
        time.sleep(90)
    ok = code == 0 and find_jar("후") is not None
    note = f" (Gradle 잠금 충돌로 {waited}회 다시 빌드)" if waited else ""
    return {"ok": ok, "log": rel(log, args),
            "summary": f"빌드 성공{note}" if ok else error_lines(log, r"error:|FAILED|What went wrong|warning: \[", 30, 3) + note}


def job_backend_stop(args: dict) -> dict:
    variant = args.get("variant", "후")
    p = backends.pop(variant, None)
    if p is not None and p.poll() is None:
        os.killpg(p.pid, signal.SIGTERM)
        try:
            p.wait(timeout=40)
        except subprocess.TimeoutExpired:
            os.killpg(p.pid, signal.SIGKILL)
    return {"ok": True, "summary": "중지"}


def job_backend_start(args: dict) -> dict:
    variant = args.get("variant", "후")
    st = STACK[variant]
    job_backend_stop({"variant": variant})
    jar = find_jar(variant)
    if jar is None:
        return {"ok": False, "summary": "실행 파일(jar) 없음 — 빌드 필요"}
    log = log_path(args, f"backend-{'after' if variant == '후' else 'before'}")
    env = {
        "FINERACT_NODE_ID": "1", "FINERACT_HIKARI_DRIVER_SOURCE_CLASS_NAME": "org.postgresql.Driver",
        "FINERACT_HIKARI_JDBC_URL": f"jdbc:postgresql://{PGHOST}:5432/{st['tenants']}",
        "FINERACT_HIKARI_USERNAME": "postgres", "FINERACT_HIKARI_PASSWORD": PGPASSWORD,
        "FINERACT_DEFAULT_TENANTDB_HOSTNAME": PGHOST, "FINERACT_DEFAULT_TENANTDB_PORT": "5432",
        "FINERACT_DEFAULT_TENANTDB_UID": "postgres", "FINERACT_DEFAULT_TENANTDB_PWD": PGPASSWORD,
        "FINERACT_DEFAULT_TENANTDB_CONN_PARAMS": "", "FINERACT_DEFAULT_TENANTDB_NAME": st["db"],
        "FINERACT_DEFAULT_TENANTDB_IDENTIFIER": "default", "FINERACT_DEFAULT_TENANTDB_TIMEZONE": "Asia/Seoul",
        "FINERACT_SERVER_SSL_ENABLED": "false", "FINERACT_SERVER_PORT": str(st["api_port"]), "TZ": "UTC",
    }
    f = open(log, "ab")
    f.write(f"$ java -jar {jar}\n".encode())
    f.flush()
    p = subprocess.Popen(["java", "-Xmx3g", "-jar", jar], cwd="/tmp", stdout=f, stderr=subprocess.STDOUT,
                         env={**os.environ, **env}, start_new_session=True)
    backends[variant] = p
    t0 = time.time()
    while time.time() - t0 < int(args.get("timeout", 420)):
        if p.poll() is not None:
            return {"ok": False, "log": rel(log, args),
                    "summary": "기동 중 종료\n" + error_lines(log, r"ERROR|Exception|Caused by|APPLICATION FAILED", 30, 2)}
        if backend_up(variant):
            return {"ok": True, "log": rel(log, args), "summary": f"기동 완료 {int(time.time() - t0)}초"}
        time.sleep(3)
    return {"ok": False, "log": rel(log, args),
            "summary": "기동 시간 초과\n" + error_lines(log, r"ERROR|Exception|Caused by", 20, 2)}


def job_db_reset(args: dict) -> dict:
    variant = args.get("variant", "후")
    st = STACK[variant]
    job_backend_stop({"variant": variant})
    out = []
    for sql in (f'DROP DATABASE IF EXISTS "{st["db"]}" WITH (FORCE)', f'CREATE DATABASE "{st["db"]}" TEMPLATE fineract_seed',
                f'DROP DATABASE IF EXISTS "{st["tenants"]}" WITH (FORCE)', f'CREATE DATABASE "{st["tenants"]}"'):
        code, text = psql(sql)
        if code != 0:
            return {"ok": False, "summary": f"DB 초기화 실패: {text[:300]}"}
        out.append(text)
    return {"ok": True, "summary": f"{st['db']} 복원(시드 복사)"}


def job_prepare_baseline(args: dict) -> dict:
    """원본 커밋 상태(작업본 변경 없음)에서 '전' 스택을 만든다: 웹 빌드·jar 보관, 전용 DB, 백엔드 기동."""
    for repo in ("web-app", "fineract"):
        r = subprocess.run(["git", "-C", f"{WS}/{repo}", "status", "--porcelain"], capture_output=True, text=True)
        if r.stdout.strip():
            return {"ok": False, "summary": f"{repo} 작업본에 변경분 있음 — 초기화 후 실행"}
    heads = {repo: subprocess.run(["git", "-C", f"{WS}/{repo}", "rev-parse", "--short", "HEAD"], capture_output=True,
                                  text=True).stdout.strip() for repo in ("web-app", "fineract")}
    steps = []
    if not os.path.isdir(f"{WS}/web-app/node_modules"):
        log = log_path(args, "npm-ci")
        if run_cmd(["npm", "ci", "--no-audit", "--no-fund"], f"{WS}/web-app", log, 1800) != 0:
            return {"ok": False, "log": rel(log, args), "summary": "npm ci 실패\n" + error_lines(log, r"npm error", 20, 1)}
    r = job_web_build(args)
    steps.append(f"웹앱 빌드: {r['summary'][:80]}")
    if not r["ok"]:
        return {"ok": False, "summary": "\n".join(steps), "log": r.get("log")}
    shutil.rmtree(f"{BASELINE}/web-dist", ignore_errors=True)
    shutil.copytree(STACK["후"]["web_dir"], f"{BASELINE}/web-dist")
    r = job_backend_build(args)
    steps.append(f"백엔드 빌드: {r['summary'][:80]}")
    if not r["ok"]:
        return {"ok": False, "summary": "\n".join(steps), "log": r.get("log")}
    for f in os.listdir(BASELINE):
        if f.endswith(".jar"):
            os.remove(os.path.join(BASELINE, f))
    shutil.copy2(find_jar("후"), BASELINE)
    for variant in ("전", "후"):
        r = job_db_reset({"variant": variant})
        if r["ok"]:
            r = job_backend_start({**args, "variant": variant})
        steps.append(f"{variant} 스택: {r['summary'][:120]}")
        if not r["ok"]:
            return {"ok": False, "summary": "\n".join(steps), "log": r.get("log")}
    with open(f"{BASELINE}/baseline.json", "w", encoding="utf-8") as f:
        json.dump({"heads": heads, "prepared_at": now()}, f)
    return {"ok": True, "summary": "\n".join(steps), "heads": heads}


def job_shots(args: dict) -> dict:
    out_dir = os.path.join(ART, str(args["run"]), f"shots-r{args.get('round', 0)}")
    variants = {v: {"web": f"http://127.0.0.1:{STACK[v]['web_port']}", "api": f"http://127.0.0.1:{STACK[v]['api_port']}"}
                for v in args.get("variants", ["전", "후"])}
    spec = {"outDir": out_dir, "lang": args.get("lang", "ko-KO"), "login": LOGIN, "variants": variants,
            "screens": args.get("screens", [])}
    os.makedirs(out_dir, exist_ok=True)
    spec_path = os.path.join(out_dir, "spec.json")
    with open(spec_path, "w", encoding="utf-8") as f:
        json.dump(spec, f, ensure_ascii=False)
    log = log_path(args, "shots")
    code = run_cmd(["node", "/opt/app/shots.cjs", spec_path], "/tmp", log, 600)
    try:
        result = json.load(open(os.path.join(out_dir, "shots.json"), encoding="utf-8"))
    except Exception:  # noqa: BLE001
        result = {"shots": [], "asserts": [], "errors": ["캡처 결과 파일 없음"]}
    for s in result["shots"]:
        s["path"] = os.path.join(f"shots-r{args.get('round', 0)}", s["file"])
    ok = code == 0 and not result["errors"]
    return {"ok": ok, "log": rel(log, args), "summary": "캡처 완료" if ok else "; ".join(result["errors"])[:400] or "캡처 실패",
            **result}


def _dig(obj, path: str):
    for part in path.split("."):
        if isinstance(obj, list):
            obj = obj[int(part)] if part.isdigit() and int(part) < len(obj) else None
        elif isinstance(obj, dict):
            obj = obj.get(part)
        else:
            return None
    return obj


def job_accept(args: dict) -> dict:
    """요건별 인수 확인(후 스택 대상): API 응답·DB 구조. 화면 문구·요소는 shots 작업에서 확인한다."""
    api = f"http://127.0.0.1:{STACK['후']['api_port']}/fineract-provider/api/v1"
    results = []
    for c in args.get("checks", []):
        name, ok, detail = c.get("name", c.get("type")), False, ""
        if c["type"] == "db_column":
            code, text = psql(f"SELECT count(*) FROM information_schema.columns WHERE table_name='{c['table']}' "
                              f"AND column_name='{c['column']}'", STACK["후"]["db"])
            ok, detail = code == 0 and text.strip() == "1", f"{c['table']}.{c['column']} {'있음' if text.strip() == '1' else '없음'}"
        elif c["type"] == "api":
            code, text = http_get(api + c["path"], auth=True, timeout=30, method=c.get("method", "GET"), body=c.get("body"))
            detail = f"{c.get('method', 'GET')} {c['path']} → {code}"
            ok = code == c["status"] if "status" in c else 200 <= code < 300
            if ok and c.get("json_has"):
                try:
                    data = json.loads(text)
                    ok = _dig(data, c["json_has"]) is not None or (c["json_has"] in data if isinstance(data, dict) else False)
                    detail += f", 항목 {c['json_has']} {'있음' if ok else '없음'}"
                except ValueError:
                    ok, detail = False, detail + ", 응답이 JSON 아님"
            if ok and c.get("json_equals"):          # {"항목.경로": 기대값} — 값까지 맞는지 본다
                try:
                    data = json.loads(text)
                    for key, want in c["json_equals"].items():
                        got = _dig(data, key)
                        same = got == want or (isinstance(got, (int, float)) and isinstance(want, (int, float)) and float(got) == float(want))
                        ok = ok and same
                        detail += f", {key}={got!r}{'' if same else f' (기대 {want!r})'}"
                except ValueError:
                    ok, detail = False, detail + ", 응답이 JSON 아님"
            if c.get("body_has"):
                has = c["body_has"] in text
                ok, detail = ok and has, detail + f", 응답 문구 {c['body_has']} {'있음' if has else '없음'}"
            if not ok:
                detail += f" · 응답: {text[:160]}"
        results.append({"name": name, "ok": ok, "detail": detail})
    return {"ok": all(r["ok"] for r in results), "summary": f"{sum(r['ok'] for r in results)}/{len(results)} 통과",
            "results": results}


JOBS = {"web-build": job_web_build, "backend-build": job_backend_build, "backend-start": job_backend_start,
        "backend-stop": job_backend_stop, "db-reset": job_db_reset, "prepare-baseline": job_prepare_baseline,
        "shots": job_shots, "accept": job_accept}


def status() -> dict:
    baseline = None
    try:
        baseline = json.load(open(f"{BASELINE}/baseline.json", encoding="utf-8"))
    except Exception:  # noqa: BLE001
        pass
    running = next((j for j in jobs.values() if j["state"] == "running"), None)
    return {"configured": True, "baseline": baseline,
            "backend": {v: backend_up(v) for v in STACK},
            "web": {v: os.path.isfile(os.path.join(STACK[v]["web_dir"], "index.html")) for v in STACK},
            "running": {"id": running["id"], "job": running["job"], "started_at": running["started_at"]} if running else None,
            "preview": {"ready": os.path.exists(PREVIEW_SOCK), "login": LOGIN}}


def start_job(name: str, args: dict) -> dict:
    global seq
    if name not in JOBS:
        return {"error": f"허용되지 않은 작업: {name}"}
    if not lock.acquire(blocking=False):
        return {"error": "다른 작업 실행 중"}
    seq += 1
    job = {"id": f"j{seq}", "job": name, "state": "running", "started_at": now(), "result": None}
    jobs[job["id"]] = job
    for old in sorted(jobs)[:-50]:
        jobs.pop(old, None)

    def work() -> None:
        try:
            job["result"] = JOBS[name](args)
        except Exception as e:  # noqa: BLE001
            job["result"] = {"ok": False, "summary": f"{type(e).__name__}: {e}"[:400]}
        finally:
            job["state"], job["ended_at"] = "done", now()
            lock.release()

    threading.Thread(target=work, daemon=True).start()
    return {"id": job["id"]}


class Api(http.server.BaseHTTPRequestHandler):
    def _send(self, obj: dict, code: int = 200) -> None:
        data = json.dumps(obj, ensure_ascii=False).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self) -> None:  # noqa: N802
        if self.path == "/status":
            self._send(status())
        elif self.path.startswith("/jobs/"):
            job = jobs.get(self.path.split("/")[2])
            self._send(job or {"error": "작업 없음"}, 200 if job else 404)
        else:
            self._send({"error": "경로 없음"}, 404)

    def do_POST(self) -> None:  # noqa: N802
        body = json.loads(self.rfile.read(int(self.headers.get("Content-Length") or 0)) or b"{}")
        if self.path == "/jobs":
            res = start_job(body.get("job", ""), body.get("args") or {})
            self._send(res, 409 if "error" in res else 200)
        else:
            self._send({"error": "경로 없음"}, 404)

    def address_string(self) -> str:
        return "unix"

    def log_message(self, *a) -> None:
        pass


class UnixServer(socketserver.ThreadingMixIn, socketserver.UnixStreamServer):
    daemon_threads = True


class Quiet(http.server.SimpleHTTPRequestHandler):
    def log_message(self, *a) -> None:
        pass

    def end_headers(self) -> None:
        self.send_header("Cache-Control", "no-store")
        super().end_headers()


def serve_static(variant: str) -> None:
    st = STACK[variant]
    os.makedirs(st["web_dir"], exist_ok=True)
    handler = functools.partial(Quiet, directory=st["web_dir"])
    http.server.ThreadingHTTPServer(("127.0.0.1", st["web_port"]), handler).serve_forever()


# ------------------------------------------------------------------ 화면 미리보기
PREVIEW_SLUG = {"before": "전", "after": "후"}
HOP_HEADERS = {"connection", "keep-alive", "proxy-authenticate", "proxy-authorization", "te", "trailers",
               "transfer-encoding", "upgrade", "host"}
GZIP_TYPES = ("text/", "application/javascript", "application/json", "image/svg+xml")
# index.html 에 넣는 보정 스크립트
#  - 저장소 키를 스택별로 나눈다: 전·후 화면이 같은 주소(origin)를 써서 서버 주소·로그인 정보가 섞이는 것을 막는다
#  - 웹앱이 절대 경로(/assets/…)로 부르는 파일을 미리보기 경로 아래로 돌린다
PREVIEW_HEAD = """<script>(function () {
  var base = location.pathname.replace(/[^/]*$/, ''), ns = 'pv:' + base + ':';
  var P = Storage.prototype, g = P.getItem, s = P.setItem, r = P.removeItem;
  P.getItem = function (k) { return g.call(this, ns + k); };
  P.setItem = function (k, v) { return s.call(this, ns + k, v); };
  P.removeItem = function (k) { return r.call(this, ns + k); };
  P.clear = function () { for (var i = this.length - 1; i >= 0; i--) { var k = this.key(i); if (k && k.indexOf(ns) === 0) r.call(this, k); } };
  function fix(u) { return typeof u === 'string' && u.indexOf('/assets/') === 0 ? base + u.slice(1) : u; }
  var open = XMLHttpRequest.prototype.open;
  XMLHttpRequest.prototype.open = function () { arguments[1] = fix(arguments[1]); return open.apply(this, arguments); };
  var f = window.fetch;
  if (f) window.fetch = function (u, o) { return f.call(this, fix(u), o); };
  // 시험 계정 자동 로그인: 저장된 로그인 정보가 없으면 웹앱이 뜨기 전에 한 번 로그인해 두어 바로 업무 화면이 열리게 한다
  try {
    if (!sessionStorage.getItem('mifosXCredentials') && !localStorage.getItem('mifosXCredentials')) {
      var x = new XMLHttpRequest();
      open.call(x, 'POST', base + 'fineract-provider/api/v1/authentication', false);
      x.setRequestHeader('Content-Type', 'application/json');
      x.setRequestHeader('Fineract-Platform-TenantId', 'default');
      x.send(JSON.stringify(__LOGIN__));
      if (x.status === 200) { var c = JSON.parse(x.responseText); c.rememberMe = false; sessionStorage.setItem('mifosXCredentials', JSON.stringify(c)); }
    }
  } catch (e) { /* 백엔드가 내려가 있으면 로그인 화면 그대로 */ }
})();</script>"""
PREVIEW_HEAD = PREVIEW_HEAD.replace("__LOGIN__", json.dumps({"username": LOGIN["user"], "password": LOGIN["pass"]}))
# 웹앱 설정(assets/env.js): API 주소를 '지금 열린 미리보기 경로'로 잡는다 → 같은 주소로 백엔드까지 연결
PREVIEW_ENV = """(function (w) { w.env = w.env || {};
  var base = w.location.origin + w.location.pathname.replace(/\\/[^\\/]*$/, '');
  w.env.fineractApiUrls = base; w.env.fineractApiUrl = base;
  w.env.apiProvider = '/fineract-provider/api'; w.env.apiVersion = '/v1';
  w.env.fineractPlatformTenantId = 'default'; w.env.fineractPlatformTenantIds = 'default';
  w.env.defaultLanguage = 'ko-KO'; w.env.supportedLanguages = 'ko-KO,en-US';
  w.env.sessionIdleTimeout = '0';
})(window);
"""


class Preview(http.server.BaseHTTPRequestHandler):
    """빌드된 웹앱(정적 파일)과 백엔드 API를 한 경로 아래로 내보낸다. 읽기 전용 파일 제공 + API 전달만 한다."""

    def address_string(self) -> str:
        return "unix"

    def log_message(self, *a) -> None:
        pass

    def _bytes(self, code: int, data: bytes, ctype: str, extra: dict | None = None) -> None:
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(data)))
        for k, v in (extra or {}).items():
            self.send_header(k, v)
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(data)

    def _plain(self, code: int, text: str) -> None:
        self._bytes(code, text.encode(), "text/plain; charset=utf-8", {"Cache-Control": "no-store"})

    def _route(self) -> None:
        path, _, query = self.path.partition("?")
        parts = path.split("/", 2)
        if len(parts) < 3 or parts[1] not in PREVIEW_SLUG:
            return self._plain(404, "경로 없음")
        variant, rest = PREVIEW_SLUG[parts[1]], parts[2]
        if rest.startswith("fineract-provider/"):
            return self._api(variant, "/" + rest + ("?" + query if query else ""))
        if self.command not in ("GET", "HEAD"):
            return self._plain(405, "허용되지 않은 요청")
        if rest == "assets/env.js":
            return self._bytes(200, PREVIEW_ENV.encode(), "application/javascript; charset=utf-8", {"Cache-Control": "no-store"})
        return self._static(variant, rest)

    do_GET = do_HEAD = do_POST = do_PUT = do_DELETE = do_PATCH = _route  # noqa: N815

    def _static(self, variant: str, rest: str) -> None:
        root = os.path.realpath(STACK[variant]["web_dir"])
        full = os.path.realpath(os.path.join(root, urllib.parse.unquote(rest) or "index.html"))
        if not full.startswith(root + os.sep) or not os.path.isfile(full):
            return self._plain(404, "파일 없음")
        if os.path.basename(full) == "index.html":
            html = open(full, encoding="utf-8", errors="replace").read()
            html, n = re.subn(r'<base\s+href="[^"]*"\s*/?>', lambda _m: '<base href="./"/>' + PREVIEW_HEAD, html, count=1)
            if not n:
                html = html.replace("<head>", '<head><base href="./"/>' + PREVIEW_HEAD, 1)
            return self._bytes(200, html.encode(), "text/html; charset=utf-8", {"Cache-Control": "no-store"})
        st = os.stat(full)
        modified = email.utils.formatdate(st.st_mtime, usegmt=True)
        ctype = mimetypes.guess_type(full)[0] or "application/octet-stream"
        if full.endswith((".js", ".mjs")):
            ctype = "application/javascript"
        if ctype.startswith("text/") or ctype in ("application/javascript", "application/json"):
            ctype += "; charset=utf-8"
        headers = {"Cache-Control": "no-cache", "Last-Modified": modified}
        if self.headers.get("If-Modified-Since") == modified:
            self.send_response(304)
            for k, v in headers.items():
                self.send_header(k, v)
            self.end_headers()
            return
        data = open(full, "rb").read()
        if len(data) > 1024 and ctype.startswith(GZIP_TYPES) and "gzip" in (self.headers.get("Accept-Encoding") or ""):
            data = gzip.compress(data, compresslevel=3)
            headers.update({"Content-Encoding": "gzip", "Vary": "Accept-Encoding"})
        self._bytes(200, data, ctype, headers)

    def _api(self, variant: str, path: str) -> None:
        length = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(length) if length else None
        headers = {k: v for k, v in self.headers.items() if k.lower() not in HOP_HEADERS and k.lower() != "content-length"}
        conn = http.client.HTTPConnection("127.0.0.1", STACK[variant]["api_port"], timeout=120)
        try:
            conn.request(self.command, path, body, headers)
            r = conn.getresponse()
            data = r.read()
        except Exception as e:  # noqa: BLE001
            return self._bytes(502, json.dumps({"defaultUserMessage": f"수정 {variant} 백엔드 연결 불가",
                                                "developerMessage": f"{type(e).__name__}: {e}"[:200]},
                                               ensure_ascii=False).encode(), "application/json; charset=utf-8")
        finally:
            conn.close()
        self.send_response(r.status)
        for k, v in r.getheaders():
            # WWW-Authenticate 를 넘기면 브라우저가 자체 로그인 창을 띄운다 → 웹앱 로그인 화면만 쓰도록 뺀다
            if k.lower() not in HOP_HEADERS and k.lower() not in ("content-length", "www-authenticate"):
                self.send_header(k, v)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(data)


def serve_preview() -> None:
    if os.path.exists(PREVIEW_SOCK):
        os.unlink(PREVIEW_SOCK)
    with UnixServer(PREVIEW_SOCK, Preview) as srv:
        srv.serve_forever()


def boot_backends() -> None:
    """컨테이너 재기동 시 보관본·빌드 결과가 있으면 '전'·'후' 백엔드를 차례로 다시 띄운다(미리보기 유지)."""
    for variant in ("전", "후"):
        if variant == "전" and not os.path.isfile(f"{BASELINE}/baseline.json"):
            continue
        if find_jar(variant) is None:
            continue
        while True:
            res = start_job("backend-start", {"variant": variant})
            if "id" in res:
                break
            time.sleep(3)
        while jobs.get(res["id"], {}).get("state") == "running":
            time.sleep(2)


def main() -> None:
    for v in STACK:
        threading.Thread(target=serve_static, args=(v,), daemon=True).start()
    threading.Thread(target=boot_backends, daemon=True).start()
    if os.path.exists(SOCK):
        os.unlink(SOCK)
    os.umask(0o077)
    threading.Thread(target=serve_preview, daemon=True).start()
    with UnixServer(SOCK, Api) as srv:
        srv.serve_forever()


if __name__ == "__main__":
    socket.setdefaulttimeout(None)
    main()
