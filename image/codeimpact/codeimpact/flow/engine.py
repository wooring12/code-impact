"""실행 엔진: 7단계 진행, 세션 기록·작업본 추적, 프롬프트 전송, 종료·초기화.

단계: 1 SR 요건 · 2 영향도 분석 · 3 AI 에이전트 개발 · 4 실행 확인 · 5 추가 수정 · 6 재확인 · 7 작업 완료
"""
from __future__ import annotations

import datetime as dt
import hashlib
import json
import os
import subprocess
import threading
import time
import traceback

from .. import config as ci_config
from . import archmap, gitws, rollout, settings, tmuxctl
from .store import Store, now, seconds_between

STEP_NAMES = ["SR 요건", "영향도 분석", "AI 에이전트 개발", "실행 확인", "추가 수정", "재확인", "작업 완료"]

ANALYZE_PROMPT = """{mark} · 영향도 분석]
SR 요건:
{requirement}

지시: 이번 턴은 영향도 분석만 한다. 파일을 수정하지 않는다.
1) impact, code-search, callgraph 도구로 화면 → API → 서비스 → DB 영향 범위를 찾는다.
2) 수정 계획을 5줄 이내로 적는다.
3) 답변 맨 끝에 수정·신규 대상 파일을 아래 형식 그대로 빠짐없이 적는다(경로는 저장소 기준 상대 경로).
수정 대상 파일:
- web-app:src/app/예시.component.ts (수정)
- fineract:fineract-provider/src/main/예시.java (신규)"""

ANALYZE_RETRY_PROMPT = """{mark} · 영향도 분석 보완]
직전 턴이 '수정 대상 파일' 목록 없이 끝났다. 이번 턴도 분석만 한다. 파일을 수정하지 않는다.
필요한 확인을 impact, code-search, callgraph 도구로 마저 하고, 수정 계획을 5줄 이내로 적는다.
답변 맨 끝에 수정·신규 대상 파일을 아래 형식 그대로 빠짐없이 적는다(경로는 저장소 기준 상대 경로).
수정 대상 파일:
- web-app:src/app/예시.component.ts (수정)
- fineract:fineract-provider/src/main/예시.java (신규)"""

DEVELOP_PROMPT = """{mark} · 개발]
위 분석과 계획대로 /workspace 작업본을 수정한다.{extra}
- 화면, API, 서비스, DB 변경 스크립트(Liquibase)까지 요건에 필요한 범위를 모두 반영한다.
- 요건과 무관한 파일은 건드리지 않는다. git commit은 하지 않는다.
- 끝나면 변경 파일과 변경 내용을 한국어로 요약한다."""

EXTRA_PROMPT = """{mark} · 추가 수정]
{text}"""

RETRY_PROMPT = """{mark} · 자동 재시도]
실행 확인에서 아래 문제가 나왔다. 원인을 고쳐라. 요건과 무관한 파일은 건드리지 않는다.
{text}"""


class Live:
    """진행 중 실행의 메모리 상태(세션 기록에서 다시 만들 수 있다)."""

    def __init__(self) -> None:
        self.events: list[dict] = []
        self.read_qnames: list[str] = []
        self.read_paths: list[str] = []
        self.tokens: dict = {}
        self.cur_turn_id: str | None = None
        self.cur_turn_started: str | None = None
        self.turn_stats: list[dict] = []     # 턴별 도구 사용(세션 기록 순서): 분석 도구(MCP)·셸 명령 횟수

    def absorb(self, ev: dict) -> None:
        if ev["kind"] == "turn_start":
            self.turn_stats.append({"mcp": 0, "shell": 0, "tools": {}})
        elif self.turn_stats and ev["kind"] == "mcp":
            st, name = self.turn_stats[-1], f"{ev.get('server')}.{ev.get('tool')}"
            st["mcp"] += 1
            st["tools"][name] = st["tools"].get(name, 0) + 1
        elif self.turn_stats and ev["kind"] == "shell":
            self.turn_stats[-1]["shell"] += 1
        if ev["kind"] in ("user", "agent", "reasoning", "mcp", "shell", "turn_start", "turn_end"):
            self.events.append(ev)
            del self.events[:-3000]
        if ev["kind"] == "mcp":
            for q in ev.get("qnames", []):
                if q not in self.read_qnames:
                    self.read_qnames.append(q)
        elif ev["kind"] == "shell":
            for p in ev.get("paths", []):
                if p not in self.read_paths:
                    self.read_paths.append(p)
        elif ev["kind"] == "tokens":
            self.tokens = {"input": ev["input"], "output": ev["output"], "cached": ev["cached"]}
        elif ev["kind"] == "turn_start":
            self.cur_turn_id, self.cur_turn_started = ev.get("turn_id"), ev.get("ts")


class FlowError(Exception):
    def __init__(self, message: str, status: int = 409):
        super().__init__(message)
        self.status = status


def load_models() -> tuple[list[dict], str]:
    """모델 후보(config/models.yaml). 파일이 없으면 기본 모델 1개(컨테이너 기본 설정)만 쓴다."""
    try:
        import yaml
        with open(settings.MODELS, encoding="utf-8") as f:
            raw = yaml.safe_load(f) or {}
    except Exception:  # noqa: BLE001
        raw = {}
    models = [{"id": str(mid), "label": str(m.get("label") or mid), "note": str(m.get("note") or ""),
               "args": str(m.get("args") or "")} for mid, m in (raw.get("models") or {}).items()]
    if not models:
        models = [{"id": "default", "label": os.environ.get("CI_MODEL_NAME", "Qwen3.8-27B"), "note": "", "args": ""}]
    default = str(raw.get("default") or models[0]["id"])
    return models, default if any(m["id"] == default for m in models) else models[0]["id"]


class Engine:
    def __init__(self, store: Store):
        self.store = store
        self.lock = threading.RLock()
        self.version = 0
        self.busy: str | None = None
        self.live: dict[int, Live] = {}
        self._diff: dict[int, tuple[int, dict]] = {}
        self._arch: dict[int, tuple[int, dict]] = {}
        self._files_ver: dict[int, int] = {}
        self._tick_n = 0
        self.verifier = None          # P3·P4에서 연결(실행 확인)
        self.last_error: str | None = None

    def bump(self) -> None:
        self.version += 1

    # ------------------------------------------------------------ 시작·전송
    def manifest(self, model: dict | None = None) -> dict:
        m: dict = {"repos": {}}
        for repo in settings.REPOS:
            try:
                m["repos"][repo] = gitws.head(repo)
            except Exception as e:  # noqa: BLE001
                m["repos"][repo] = f"확인 실패: {e}"[:80]
        try:
            m["codex"] = subprocess.run(["codex", "--version"], capture_output=True, text=True, timeout=20).stdout.strip()
        except Exception:  # noqa: BLE001
            m["codex"] = None
        try:
            with open(settings.AGENTS_MD, "rb") as f:
                m["agents_md_sha256"] = hashlib.sha256(f.read()).hexdigest()[:16]
        except OSError:
            m["agents_md_sha256"] = None
        m["model"] = model["label"] if model else os.environ.get("CI_MODEL_NAME", "Qwen3.8-27B")
        m["model_id"] = model["id"] if model else None
        try:
            from ..graph import Graph
            build = Graph(ci_config.DB_PATH, readonly=True).meta().get("build") or {}
            m["graph_built_at"] = build.get("finished_at") or build.get("started_at")
        except Exception:  # noqa: BLE001
            m["graph_built_at"] = None
        return m

    def start_run(self, title: str, requirement: str, scenario_id: str | None, actor: str | None,
                  model_id: str | None = None) -> int:
        requirement = requirement.strip()
        if not requirement:
            raise FlowError("요건 내용 없음", 400)
        models, default = load_models()
        model = next((m for m in models if m["id"] == (model_id or default)), None)
        if model is None:
            raise FlowError(f"모델 없음: {model_id}", 400)
        with self.lock:
            if self.store.active_run():
                raise FlowError("진행 중인 실행 있음")
            if not tmuxctl.alive():
                raise FlowError("Codex 세션 연결 불가(ci-agent 확인 필요)", 503)
            if not gitws.clean():
                raise FlowError("작업본에 변경분 있음 — 작업본 초기화 필요")
            self.busy = "Codex 세션 준비"
            self.bump()
            try:
                tmuxctl.restart_codex(model["args"])
                run_id = self.store.create_run(title.strip() or requirement.splitlines()[0][:60], requirement,
                                               scenario_id, actor, self.manifest(model))
                self.live[run_id] = Live()
                t = now()
                self.store.open_step(run_id, 1, at=t)
                self.store.close_step(run_id, 1, at=t)
                prompt = ANALYZE_PROMPT.format(mark=rollout.marker(run_id), requirement=requirement)
                self.store.add_turn(run_id, "분석", prompt, "화면", actor)
                tmuxctl.send_prompt(prompt)
                self.store.open_step(run_id, 2)
                self.store.set_run(run_id, phase="분석 중")
                self.store.audit(actor, "실행 시작", run_id, f"{title} · 모델 {model['label']}")
                return run_id
            finally:
                self.busy = None
                self.bump()

    def _active(self, run_id: int) -> dict:
        run = self.store.run(run_id)
        if run is None:
            raise FlowError("실행 없음", 404)
        if run["status"] != "진행":
            raise FlowError("종료된 실행")
        return run

    def _turn_running(self, run_id: int) -> bool:
        return any(t["ended_at"] is None for t in self.store.turns(run_id))

    def develop(self, run_id: int, extra: str, actor: str | None) -> None:
        with self.lock:
            run = self._active(run_id)
            if run["phase"] != "개발 대기":
                raise FlowError(f"개발 시작 불가 상태: {run['phase']}")
            extra = extra.strip()
            prompt = DEVELOP_PROMPT.format(mark=rollout.marker(run_id), extra=f"\n추가 지시: {extra}" if extra else "")
            self.store.add_turn(run_id, "개발", prompt, "화면", actor)
            tmuxctl.send_prompt(prompt)
            self.store.open_step(run_id, 3)
            self.store.set_run(run_id, phase="개발 중")
            self.store.audit(actor, "개발 시작", run_id, extra or None)
            self.bump()

    def extra_prompt(self, run_id: int, text: str, actor: str | None, auto: bool = False) -> None:
        text = text.strip()
        if not text:
            raise FlowError("프롬프트 내용 없음", 400)
        with self.lock:
            run = self._active(run_id)
            if self._turn_running(run_id):
                raise FlowError("에이전트 응답 진행 중")
            if run["phase"] in ("분석 중", "개발 대기") and not auto:
                raise FlowError(f"추가 수정 불가 상태: {run['phase']}")
            tpl = RETRY_PROMPT if auto else EXTRA_PROMPT
            prompt = tpl.format(mark=rollout.marker(run_id), text=text)
            self.store.add_turn(run_id, "자동 재시도" if auto else "추가", prompt, "자동" if auto else "화면", actor)
            tmuxctl.send_prompt(prompt)
            self.store.close_open_steps(run_id)
            self.store.open_step(run_id, 3 if auto else 5)
            self.store.set_run(run_id, phase="개발 중" if auto else "추가 수정 중")
            self.store.audit(actor, "자동 재시도 전송" if auto else "추가 프롬프트 전송", run_id, text[:200])
            self.bump()

    def interrupt(self, run_id: int, actor: str | None) -> None:
        self._active(run_id)
        tmuxctl.interrupt()
        self.store.audit(actor, "응답 중단 요청", run_id)

    # ------------------------------------------------------------ 종료·초기화
    def close(self, run_id: int, decision: str, confirmed: list[dict] | None, note: str | None, actor: str | None) -> None:
        if decision not in ("승인", "반려", "중단"):
            raise FlowError("판정 값 오류", 400)
        with self.lock:
            run = self._active(run_id)
            if decision == "승인" and self._turn_running(run_id):
                raise FlowError("에이전트 응답 진행 중")
            self.tick_run(run)
            if confirmed is not None:
                keep = {(c["repo"], c["path"]) for c in confirmed}
                for f in self.store.files(run_id):
                    self.store.x("UPDATE run_file SET confirmed=? WHERE run_id=? AND repo=? AND path=?",
                                 (1 if (f["repo"], f["path"]) in keep else 0, run_id, f["repo"], f["path"]))
                for repo, path in keep - {(f["repo"], f["path"]) for f in self.store.files(run_id)}:
                    self.store.x("INSERT INTO run_file(run_id, repo, path, confirmed) VALUES(?,?,?,1)", (run_id, repo, path))
            else:
                self.store.x("UPDATE run_file SET confirmed=modified WHERE run_id=?", (run_id,))
            dest = os.path.join(settings.ARTIFACTS, str(run_id), "patch")
            info = gitws.archive(dest)
            arch = self.arch(run_id)
            t = now()
            self.store.close_open_steps(run_id)
            self.store.open_step(run_id, 7, kind="대기", at=t)
            self.store.close_step(run_id, 7, at=t)
            live = self.live.get(run_id)
            self.store.set_run(run_id, status=decision, phase="종료", ended_at=t, closed_by=actor, note=note,
                               patch_path=dest if info else None, arch_json=json.dumps(arch, ensure_ascii=False),
                               tokens_json=json.dumps(live.tokens if live else {}, ensure_ascii=False))
            self.store.audit(actor, f"실행 종료({decision})", run_id, note)
            self.bump()

    def reset_workspace(self, actor: str | None) -> dict:
        with self.lock:
            if self.store.active_run():
                raise FlowError("진행 중인 실행 있음 — 종료 후 초기화")
            self.busy = "작업본 초기화"
            self.bump()
            try:
                info = {}
                if not gitws.clean():
                    info = gitws.archive(os.path.join(settings.ARTIFACTS, "reset", time.strftime("%Y%m%d-%H%M%S")))
                    gitws.reset()
                if self.verifier is not None:
                    self.verifier.on_reset()
                self.store.audit(actor, "작업본 초기화", None, json.dumps(info, ensure_ascii=False))
                return {"clean": gitws.clean(), "archived": info}
            finally:
                self.busy = None
                self.bump()

    # ------------------------------------------------------------ 추적
    def tick(self) -> None:
        with self.lock:
            run = self.store.active_run()
            if run is None:
                return
            try:
                self.tick_run(run)
                self.last_error = None
            except Exception as e:  # noqa: BLE001 - 추적 오류는 화면에 표시하고 다음 주기에 다시 시도
                msg = f"{type(e).__name__}: {e}"[:300]
                if msg != self.last_error:
                    self.last_error = msg
                    traceback.print_exc()      # 다음 주기에 지워지는 화면 표시와 달리 컨테이너 로그에는 남긴다
                    self.bump()

    def tick_run(self, run: dict) -> None:
        run_id = run["id"]
        live = self.live.get(run_id)
        path, pos = run["rollout_path"], run["rollout_pos"]
        if live is None:                     # 재기동: 이미 처리한 구간은 메모리 상태만 복원
            live = self.live[run_id] = Live()
            if path and os.path.exists(path):
                old, _ = rollout.read_new(path, 0)
                with open(path, "rb") as fh:
                    head = fh.read(pos)
                consumed = head.count(b"\n")
                for d in old[:consumed]:
                    ev = rollout.normalize(d)
                    if ev:
                        live.absorb(ev)
        if not path:
            started = dt.datetime.fromisoformat(run["started_at"].replace("Z", "+00:00")).timestamp()
            path = rollout.find_session(run_id, started)
            if path:
                meta = rollout.session_meta(path)
                self.store.set_run(run_id, rollout_path=path, session_id=meta.get("session_id"))
                pos = 0
                self.bump()
        if path and os.path.exists(path):
            lines, new_pos = rollout.read_new(path, pos)
            for d in lines:
                ev = rollout.normalize(d)
                if ev is None:
                    continue
                live.absorb(ev)
                self._on_event(run_id, live, ev)
            if new_pos != pos:
                self.store.set_run(run_id, rollout_pos=new_pos)
                self.bump()
        self._tick_n += 1
        if self._tick_n % 2 == 0 or run["phase"] in ("확인 대기",):
            if self.store.set_modified(run_id, gitws.all_status()):
                self._files_ver[run_id] = self._files_ver.get(run_id, 0) + 1
                self.bump()
            else:
                self._check_content_change(run_id)

    def _check_content_change(self, run_id: int) -> None:
        """파일 집합은 같아도 내용이 바뀌면 diff·아키텍처를 다시 만든다(수정 시각 합으로 감지)."""
        sig = 0.0
        for f in self.store.files(run_id):
            if f["modified"]:
                try:
                    sig += os.path.getmtime(os.path.join(settings.WORKSPACE, f["repo"], f["path"]))
                except OSError:
                    pass
        key = -run_id
        if self._files_ver.get(key) != sig:
            self._files_ver[key] = sig
            self._files_ver[run_id] = self._files_ver.get(run_id, 0) + 1
            self.bump()

    def _on_event(self, run_id: int, live: Live, ev: dict) -> None:
        kind = ev["kind"]
        if kind == "user":
            text = ev.get("text", "")
            pending = [t for t in self.store.turns(run_id) if t["turn_id"] is None]
            if rollout.marker(run_id) in text and pending:
                self.store.set_turn(pending[0]["id"], turn_id=live.cur_turn_id, started_at=live.cur_turn_started or ev["ts"])
            else:   # 터미널에서 직접 넣은 프롬프트 → 추가 프롬프트로 집계
                pk = self.store.add_turn(run_id, "추가", text, "터미널", None)
                self.store.set_turn(pk, turn_id=live.cur_turn_id, started_at=live.cur_turn_started or ev["ts"])
                self.store.close_open_steps(run_id)
                self.store.open_step(run_id, 5, at=ev["ts"])
                self.store.set_run(run_id, phase="추가 수정 중")
        elif kind == "turn_end":
            turn = next((t for t in self.store.turns(run_id) if t["turn_id"] == ev.get("turn_id")), None)
            if turn is None or turn["ended_at"]:
                return
            self.store.set_turn(turn["id"], ended_at=ev["ts"], duration_ms=ev.get("duration_ms"), answer=ev.get("answer"))
            self.store.set_run(run_id, tokens_json=json.dumps(live.tokens, ensure_ascii=False))
            if turn["kind"] == "분석":
                targets = rollout.parse_target_files(ev.get("answer") or "")
                # 분석 보완 턴은 종류 '분석' + 출처 '자동'으로 적는다(run_turn.kind 제약을 바꾸지 않는다)
                retried = sum(1 for t in self.store.turns(run_id) if t["kind"] == "분석" and t["source"] == "자동")
                if not targets and retried < settings.MAX_ANALYSIS_RETRY:
                    # 분석 턴이 대상 파일 목록 없이 끝난 경우(중간 말만 하고 끝남, 도구 호출이 글자로 새어 나옴 등):
                    # 개발로 넘기지 않고 목록까지 마저 내라고 한 번 더 요청한다. 단계·상태는 '분석 중' 그대로 둔다.
                    try:
                        prompt = ANALYZE_RETRY_PROMPT.format(mark=rollout.marker(run_id))
                        time.sleep(1.5)
                        tmuxctl.send_prompt(prompt)
                        self.store.add_turn(run_id, "분석", prompt, "자동", None)
                        self.store.audit(None, "분석 보완 요청 자동 전송", run_id, "분석 답변에 수정 대상 파일 목록 없음")
                        return
                    except Exception as e:  # noqa: BLE001 - 보완 요청을 못 보내면 멈추지 말고 목록 없이 개발 대기로 넘긴다
                        self.store.audit(None, "분석 보완 요청 실패", run_id, f"{type(e).__name__}: {e}"[:200])
                self.store.set_predicted(run_id, targets)
                self.store.close_step(run_id, 2, at=ev["ts"])
                self.store.set_run(run_id, phase="개발 대기")
            else:
                step = 5 if turn["kind"] == "추가" else 3
                self.store.close_step(run_id, step, at=ev["ts"])
                self.store.set_run(run_id, phase="확인 대기")
                if self.verifier is not None:
                    self.verifier.request(run_id, after_kind=turn["kind"])

    # ------------------------------------------------------------ 조회
    def diffs(self, run_id: int) -> dict:
        run = self.store.run(run_id)
        if run is None:
            raise FlowError("실행 없음", 404)
        if run["status"] != "진행":
            out = {}
            for repo in settings.REPOS:
                p = os.path.join(run["patch_path"] or "", f"{repo}.patch")
                out[repo] = open(p, encoding="utf-8", errors="replace").read() if run["patch_path"] and os.path.exists(p) else ""
            return out
        ver = self._files_ver.get(run_id, 0)
        cached = self._diff.get(run_id)
        if cached is None or cached[0] != ver:
            cached = self._diff[run_id] = (ver, gitws.all_diff())
        return cached[1]

    def arch(self, run_id: int) -> dict:
        run = self.store.run(run_id)
        if run["status"] != "진행" and run["arch_json"]:
            return json.loads(run["arch_json"])
        live = self.live.get(run_id) or Live()
        files = self.store.files(run_id)
        key = (self._files_ver.get(run_id, 0), len(live.read_qnames), len(live.read_paths),
               sum(f["predicted"] for f in files))
        cached = self._arch.get(run_id)
        if cached is None or cached[0] != key:
            data = archmap.build(
                [(f["repo"], f["path"], f["pred_kind"]) for f in files if f["predicted"]],
                [(f["repo"], f["path"], f["mod_kind"]) for f in files if f["modified"]],
                live.read_qnames, live.read_paths, self.diffs(run_id))
            cached = self._arch[run_id] = (key, data)
        return cached[1]

    def events(self, run_id: int, after: int = -1) -> list[dict]:
        run = self.store.run(run_id)
        if run is None:
            raise FlowError("실행 없음", 404)
        live = self.live.get(run_id)
        if live is None:
            live = Live()
            if run["rollout_path"] and os.path.exists(run["rollout_path"]):
                lines, _ = rollout.read_new(run["rollout_path"], 0)
                for d in lines:
                    ev = rollout.normalize(d)
                    if ev:
                        live.absorb(ev)
            if run["status"] != "진행":
                self.live[run_id] = live
        return [e for e in live.events if (e.get("ordinal") or 0) > after]

    def tool_stats(self, run_id: int) -> list[dict]:
        """턴별 도구 사용 집계(세션 기록 순서 = 턴 순서): 분석 도구(MCP) 호출 수·도구별 횟수, 셸 명령 수."""
        try:
            self.events(run_id)               # 종료된 실행은 세션 기록을 한 번 읽어 메모리 상태를 만든다
        except Exception:  # noqa: BLE001
            return []
        live = self.live.get(run_id)
        return live.turn_stats if live else []

    def score(self, run: dict, turns: list[dict], files: list[dict], steps: list[dict]) -> dict:
        extra = sum(1 for t in turns if t["kind"] == "추가")
        retry = sum(1 for t in turns if t["kind"] == "자동 재시도")
        decided = any(f["confirmed"] is not None for f in files)
        final = {(f["repo"], f["path"]) for f in files if (f["confirmed"] if decided else f["modified"])}
        pred = {(f["repo"], f["path"]) for f in files if f["predicted"]}
        end = run["ended_at"] or now()
        per_step = []
        for i, name in enumerate(STEP_NAMES, 1):
            rows = [s for s in steps if s["step"] == i]
            secs = sum(seconds_between(s["started_at"], s["ended_at"] or end) for s in rows)
            state = "대기" if not rows else ("진행" if any(s["ended_at"] is None for s in rows) else "완료")
            per_step.append({"step": i, "name": name, "state": state, "seconds": round(secs, 1), "rounds": len(rows)})
        return {
            "extra_prompts": extra, "auto_retries": retry,
            "complete": run["status"] == "승인" and extra == 0,
            "predicted": len(pred), "final": len(final), "final_basis": "확정" if decided else "수정",
            "matched": len(pred & final), "missed": len(final - pred), "false_positive": len(pred - final),
            "model_seconds": round(sum((t["duration_ms"] or 0) for t in turns) / 1000, 1),
            # 처리 시간: 분석·개발·실행 확인·추가 수정·재확인 단계만 더한다(사람이 판정을 기다린 시간 제외)
            "work_seconds": round(sum(s["seconds"] for s in per_step if 2 <= s["step"] <= 6), 1),
            "verify_seconds": round(sum(s["seconds"] for s in per_step if s["step"] in (4, 6)), 1),
            "total_seconds": round(seconds_between(run["started_at"], end), 1),
            "steps": per_step,
        }

    def state(self, run_id: int) -> dict:
        run = self.store.run(run_id)
        if run is None:
            raise FlowError("실행 없음", 404)
        turns, files, steps = self.store.turns(run_id), self.store.files(run_id), self.store.steps(run_id)
        live = self.live.get(run_id)
        out_run = {k: v for k, v in run.items() if k not in ("arch_json", "manifest_json", "tokens_json")}
        out_run["manifest"] = json.loads(run["manifest_json"] or "{}")
        out_run["tokens"] = (live.tokens if live and run["status"] == "진행" else None) or json.loads(run["tokens_json"] or "{}")
        stats = self.tool_stats(run_id)
        started = [t for t in turns if t["started_at"]]          # 세션 기록에 시작이 잡힌 턴만 순서대로 대응
        usage = {t["seq"]: stats[i] for i, t in enumerate(started) if i < len(stats)}
        return {
            "run": out_run,
            "turns": [{**{k: t[k] for k in ("seq", "kind", "source", "prompt", "sent_at", "sent_by", "started_at",
                                              "ended_at", "duration_ms", "answer")},
                       "usage": usage.get(t["seq"])} for t in turns],
            "files": files,
            "checks": self.store.checks(run_id),
            "shots": self.store.shots(run_id),
            "score": self.score(run, turns, files, steps),
            "arch": self.arch(run_id),
            "turn_running": any(t["ended_at"] is None for t in turns) and run["status"] == "진행",
            # 모델이 조용한 시간을 화면에서 재도록: 세션 기록에 잡힌 마지막 활동 시각과 서버 현재 시각
            "last_activity": live.events[-1].get("ts") if live and live.events else None,
            "server_now": now(),
        }
