"""실행 확인(4·6단계): 바뀐 쪽만 빌드 → DB 초기화·백엔드 기동 → 화면 캡처·화면 확인 → 인수 확인.

- 빌드·기동 실패는 오류 요약을 에이전트에 자동 전송한다(최대 MAX_AUTO_RETRY회, '자동 재시도'로 따로 집계).
- 인수 확인(요건별 API·DB·화면 검사)은 판정 기준이므로 에이전트에 알려 주지 않는다.
"""
from __future__ import annotations

import hashlib
import json
import os
import threading
import time

import yaml

from . import gitws, jobs, settings
from .store import Store, now

STATE_FILE = os.path.join(settings.DATA_DIR, "stack-state.json")
CLEAN = hashlib.sha256(b"").hexdigest()[:16]


def scenario_spec(scenario_id: str | None) -> dict:
    if not scenario_id:
        return {}
    try:
        with open(settings.SCENARIOS, encoding="utf-8") as f:
            return ((yaml.safe_load(f) or {}).get("scenarios") or {}).get(scenario_id) or {}
    except OSError:
        return {}


class Verifier:
    def __init__(self, engine, store: Store):
        self.engine, self.store = engine, store
        self._running: set[int] = set()
        self._status: tuple[float, dict] = (0.0, {"configured": False})
        self.mutex = threading.Lock()

    # ---- 스택 상태
    def status(self) -> dict:
        if time.time() - self._status[0] > 4:
            st = jobs.status()
            st["state"] = self._load()
            self._status = (time.time(), st)
        return self._status[1]

    def _load(self) -> dict:
        try:
            return json.load(open(STATE_FILE, encoding="utf-8"))
        except Exception:  # noqa: BLE001
            return {"web": CLEAN, "backend": CLEAN, "db_dirty": False}

    def _save(self, state: dict) -> None:
        with open(STATE_FILE, "w", encoding="utf-8") as f:
            json.dump(state, f)

    def busy(self) -> bool:
        """실행 확인이 돌고 있는지(이때는 미리보기에서 데이터를 바꾸지 못하게 한다)."""
        return bool(self._running)

    def mark_db_dirty(self) -> None:
        """미리보기에서 '후' 스택 데이터를 바꾼 경우: 다음 실행 확인 때 DB를 처음 상태로 되돌리도록 표시한다."""
        with self.mutex:
            state = self._load()
            if not state.get("db_dirty"):
                state["db_dirty"] = True
                self._save(state)
                self._status = (0.0, self._status[1])

    def on_reset(self) -> None:
        """작업본 초기화 뒤에는 다음 실행 확인에서 서명 비교로 다시 빌드한다(여기서는 할 일 없음)."""

    def prepare(self, actor: str | None) -> dict:
        """원본 커밋 기준 '전' 스택을 다시 만든다(작업본이 깨끗할 때만)."""
        res = jobs.run("prepare-baseline", {}, timeout=3600)
        if res.get("ok"):
            self._save({"web": CLEAN, "backend": CLEAN, "db_dirty": False})
        self.store.audit(actor, "기준 스택 준비", None, res.get("summary"))
        self._status = (0.0, {})
        return res

    # ---- 실행 확인
    def request(self, run_id: int, after_kind: str = "수동", actor: str | None = None) -> None:
        with self.mutex:
            if run_id in self._running:
                return
            self._running.add(run_id)
        threading.Thread(target=self._guard, args=(run_id, after_kind, actor), daemon=True).start()

    def _guard(self, run_id: int, after_kind: str, actor: str | None) -> None:
        try:
            self._pipeline(run_id, after_kind, actor)
        except Exception as e:  # noqa: BLE001
            self.store.add_check(run_id, self._round(run_id), "실행 확인 오류", "실패")
            self.store.x("UPDATE run_check SET detail=? WHERE id=(SELECT max(id) FROM run_check WHERE run_id=?)",
                         (f"{type(e).__name__}: {e}"[:400], run_id))
            self.store.close_open_steps(run_id)
            self.store.set_run(run_id, phase="확인 완료")
        finally:
            with self.mutex:
                self._running.discard(run_id)
            self.engine.bump()

    def _round(self, run_id: int) -> int:
        r = self.store.one("SELECT coalesce(max(round),0) AS n FROM run_check WHERE run_id=?", (run_id,))
        return (r or {"n": 0})["n"]

    def _job(self, run_id: int, round_: int, name: str, job: str, args: dict, timeout: float = 3000) -> dict:
        cid = self.store.add_check(run_id, round_, name, "대기")
        self.engine.bump()

        def started() -> None:
            self.store.set_check(cid, status="진행", started_at=now())
            self.engine.bump()

        res = jobs.run(job, {"run": run_id, "round": round_, **args}, timeout=timeout, on_start=started)
        self.store.set_check(cid, status="통과" if res.get("ok") else "실패", ended_at=now(),
                             detail=(res.get("summary") or "")[:1500], log_path=res.get("log"))
        self.engine.bump()
        return res

    def _skip(self, run_id: int, round_: int, name: str, why: str) -> None:
        cid = self.store.add_check(run_id, round_, name, "건너뜀")
        self.store.set_check(cid, detail=why)

    def _pipeline(self, run_id: int, after_kind: str, actor: str | None) -> None:
        run = self.store.run(run_id)
        if run is None or run["status"] != "진행":
            return
        if not jobs.status().get("configured"):
            return
        turns = self.store.turns(run_id)
        step = 6 if any(t["kind"] == "추가" for t in turns) else 4
        round_ = self._round(run_id) + 1
        self.store.close_open_steps(run_id)
        self.store.open_step(run_id, step, kind="검증")
        self.store.set_run(run_id, phase="확인 중")
        self.store.audit(actor, "실행 확인 시작", run_id, f"{round_}회차 · {after_kind}")
        self.engine.bump()

        diffs = gitws.all_diff()
        sig = {repo: hashlib.sha256(diffs[repo].encode()).hexdigest()[:16] for repo in diffs}
        state = self._load()
        spec = scenario_spec(run["scenario_id"])
        failure: str | None = None

        # 1) 웹앱
        if sig["web-app"] != state.get("web"):
            res = self._job(run_id, round_, "웹앱 빌드", "web-build", {}, 1200)
            if res.get("ok"):
                state.update(web=sig["web-app"], web_run=run_id)      # web_run: '수정 후' 화면이 어느 실행의 빌드인지
                self._save(state)
            else:
                failure = "웹앱 빌드 오류:\n" + (res.get("summary") or "")
        else:
            self._skip(run_id, round_, "웹앱 빌드", "이전 빌드와 같은 내용")

        # 2) 백엔드
        if failure is None:
            need_build = sig["fineract"] != state.get("backend")
            if need_build:
                res = self._job(run_id, round_, "백엔드 빌드", "backend-build", {}, 3000)
                if not res.get("ok"):
                    failure = "백엔드 빌드 오류:\n" + (res.get("summary") or "")
            else:
                self._skip(run_id, round_, "백엔드 빌드", "이전 빌드와 같은 내용")
            if failure is None and (need_build or state.get("db_dirty")):
                res = self._job(run_id, round_, "DB 초기화", "db-reset", {"variant": "후"}, 300)
                if res.get("ok"):
                    res = self._job(run_id, round_, "백엔드 기동", "backend-start", {"variant": "후"}, 600)
                if res.get("ok"):
                    state.update(backend=sig["fineract"], db_dirty=False, backend_run=run_id)
                    self._save(state)
                else:
                    state.update(backend="unknown")
                    self._save(state)
                    failure = "백엔드 기동 오류(DB 변경 스크립트·설정 확인):\n" + (res.get("summary") or "")
            elif failure is None and not jobs.status().get("backend", {}).get("후"):
                res = self._job(run_id, round_, "백엔드 기동", "backend-start", {"variant": "후"}, 600)
                if not res.get("ok"):
                    failure = "백엔드 기동 오류:\n" + (res.get("summary") or "")

        # 3) 화면 캡처·화면 확인, 4) 인수 확인
        if failure is None:
            screens = spec.get("screens") or []
            if screens and not jobs.status().get("backend", {}).get("전"):
                # 수정 전 화면도 찍으므로 기준(전) 백엔드가 내려가 있으면 먼저 띄운다(내려가 있으면 '전' 로그인에서 캡처가 실패한다)
                self._job(run_id, round_, "기준(전) 백엔드 기동", "backend-start", {"variant": "전"}, 600)
            if screens:
                res = self._job(run_id, round_, "화면 캡처", "shots", {"screens": screens}, 900)
                for s in res.get("shots", []):
                    self.store.add_shot(run_id, round_, s["screen"], s["variant"], s["path"])
                for a in res.get("asserts", []):
                    cid = self.store.add_check(run_id, round_, f"화면 확인: {a['name']}", "통과" if a["ok"] else "실패")
                    self.store.set_check(cid, detail=f"{a['screen']} · {a['detail']}")
            else:
                self._skip(run_id, round_, "화면 캡처", "요건에 지정된 확인 화면 없음")
            checks = spec.get("checks") or []
            if checks:
                if any(c.get("method", "GET") != "GET" for c in checks):
                    state["db_dirty"] = True
                    self._save(state)
                res = jobs.run("accept", {"run": run_id, "round": round_, "checks": checks}, timeout=300)
                for r in res.get("results", []):
                    cid = self.store.add_check(run_id, round_, f"인수 확인: {r['name']}", "통과" if r["ok"] else "실패")
                    self.store.set_check(cid, detail=r["detail"])
                if not res.get("results"):
                    cid = self.store.add_check(run_id, round_, "인수 확인", "실패")
                    self.store.set_check(cid, detail=res.get("summary"))

        self.store.close_open_steps(run_id)
        retries = sum(1 for t in self.store.turns(run_id) if t["kind"] == "자동 재시도")
        still = self.store.run(run_id)
        if still is None or still["status"] != "진행":
            return
        if failure is not None and retries < settings.MAX_AUTO_RETRY:
            self.engine.extra_prompt(run_id, failure[:3000], None, auto=True)
        else:
            self.store.set_run(run_id, phase="확인 완료")
        self.engine.bump()
