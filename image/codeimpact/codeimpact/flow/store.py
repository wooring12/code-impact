"""실행 기록 저장소(SQLite). 단일 프로세스·단일 작성자."""
from __future__ import annotations

import datetime as dt
import json
import os
import sqlite3
import threading
from importlib import resources

from . import settings


def now() -> str:
    return dt.datetime.now(dt.timezone.utc).isoformat(timespec="milliseconds").replace("+00:00", "Z")


def seconds_between(a: str | None, b: str | None) -> float:
    if not a or not b:
        return 0.0
    fa = dt.datetime.fromisoformat(a.replace("Z", "+00:00"))
    fb = dt.datetime.fromisoformat(b.replace("Z", "+00:00"))
    return max(0.0, (fb - fa).total_seconds())


class Store:
    def __init__(self, path: str = settings.DB_PATH):
        os.makedirs(os.path.dirname(path), exist_ok=True)
        self.db = sqlite3.connect(path, check_same_thread=False, isolation_level=None)
        self.db.row_factory = sqlite3.Row
        self.db.execute("PRAGMA journal_mode=WAL")
        self.db.execute("PRAGMA foreign_keys=ON")
        self.lock = threading.RLock()
        for name in sorted(p.name for p in resources.files(__package__).joinpath("sql").iterdir()):
            self.db.executescript(resources.files(__package__).joinpath("sql", name).read_text(encoding="utf-8"))

    # ---- 공통
    def q(self, sql: str, args: tuple = ()) -> list[dict]:
        with self.lock:
            return [dict(r) for r in self.db.execute(sql, args).fetchall()]

    def one(self, sql: str, args: tuple = ()) -> dict | None:
        rows = self.q(sql, args)
        return rows[0] if rows else None

    def x(self, sql: str, args: tuple = ()) -> int:
        with self.lock:
            cur = self.db.execute(sql, args)
            return cur.lastrowid or cur.rowcount

    def audit(self, actor: str | None, action: str, run_id: int | None = None, detail: str | None = None) -> None:
        self.x("INSERT INTO audit(ts, actor, action, run_id, detail) VALUES(?,?,?,?,?)",
               (now(), actor, action, run_id, detail))

    # ---- 실행
    def active_run(self) -> dict | None:
        return self.one("SELECT * FROM run WHERE status='진행'")

    def run(self, run_id: int) -> dict | None:
        return self.one("SELECT * FROM run WHERE id=?", (run_id,))

    def create_run(self, title: str, requirement: str, scenario_id: str | None, actor: str | None,
                   manifest: dict) -> int:
        return self.x("INSERT INTO run(scenario_id, title, requirement, started_at, started_by, manifest_json) "
                      "VALUES(?,?,?,?,?,?)",
                      (scenario_id, title, requirement, now(), actor, json.dumps(manifest, ensure_ascii=False)))

    def set_run(self, run_id: int, **kw) -> None:
        if kw:
            cols = ", ".join(f"{k}=?" for k in kw)
            self.x(f"UPDATE run SET {cols} WHERE id=?", (*kw.values(), run_id))

    # ---- 턴
    def add_turn(self, run_id: int, kind: str, prompt: str, source: str, actor: str | None) -> int:
        seq = (self.one("SELECT coalesce(max(seq),0)+1 AS n FROM run_turn WHERE run_id=?", (run_id,)) or {"n": 1})["n"]
        return self.x("INSERT INTO run_turn(run_id, seq, kind, source, prompt, sent_at, sent_by) VALUES(?,?,?,?,?,?,?)",
                      (run_id, seq, kind, source, prompt, now(), actor))

    def turns(self, run_id: int) -> list[dict]:
        return self.q("SELECT * FROM run_turn WHERE run_id=? ORDER BY seq", (run_id,))

    def set_turn(self, turn_pk: int, **kw) -> None:
        if kw:
            cols = ", ".join(f"{k}=?" for k in kw)
            self.x(f"UPDATE run_turn SET {cols} WHERE id=?", (*kw.values(), turn_pk))

    # ---- 단계
    def open_step(self, run_id: int, step: int, kind: str = "모델", at: str | None = None) -> None:
        if not self.one("SELECT 1 AS x FROM run_step WHERE run_id=? AND step=? AND ended_at IS NULL", (run_id, step)):
            self.x("INSERT INTO run_step(run_id, step, started_at, kind) VALUES(?,?,?,?)", (run_id, step, at or now(), kind))

    def close_step(self, run_id: int, step: int, at: str | None = None) -> None:
        self.x("UPDATE run_step SET ended_at=? WHERE run_id=? AND step=? AND ended_at IS NULL", (at or now(), run_id, step))

    def close_open_steps(self, run_id: int) -> None:
        self.x("UPDATE run_step SET ended_at=? WHERE run_id=? AND ended_at IS NULL", (now(), run_id))

    def steps(self, run_id: int) -> list[dict]:
        return self.q("SELECT * FROM run_step WHERE run_id=? ORDER BY id", (run_id,))

    # ---- 파일
    def set_predicted(self, run_id: int, files: list[tuple[str, str, str]]) -> None:
        with self.lock:
            self.db.execute("UPDATE run_file SET predicted=0, pred_kind=NULL WHERE run_id=?", (run_id,))
            for repo, path, kind in files:
                self.db.execute(
                    "INSERT INTO run_file(run_id, repo, path, predicted, pred_kind) VALUES(?,?,?,1,?) "
                    "ON CONFLICT(run_id, repo, path) DO UPDATE SET predicted=1, pred_kind=excluded.pred_kind",
                    (run_id, repo, path, kind))
            self.db.execute("DELETE FROM run_file WHERE run_id=? AND predicted=0 AND modified=0", (run_id,))

    def set_modified(self, run_id: int, files: list[tuple[str, str, str]]) -> bool:
        """작업본 git 상태로 수정 파일 집합을 맞춘다. 바뀌었으면 True."""
        with self.lock:
            before = {(r["repo"], r["path"], r["mod_kind"]) for r in self.db.execute(
                "SELECT repo, path, mod_kind FROM run_file WHERE run_id=? AND modified=1", (run_id,))}
            after = set(files)
            if before == after:
                return False
            self.db.execute("UPDATE run_file SET modified=0, mod_kind=NULL WHERE run_id=?", (run_id,))
            for repo, path, kind in files:
                self.db.execute(
                    "INSERT INTO run_file(run_id, repo, path, modified, mod_kind) VALUES(?,?,?,1,?) "
                    "ON CONFLICT(run_id, repo, path) DO UPDATE SET modified=1, mod_kind=excluded.mod_kind",
                    (run_id, repo, path, kind))
            self.db.execute("DELETE FROM run_file WHERE run_id=? AND predicted=0 AND modified=0", (run_id,))
            return True

    def files(self, run_id: int) -> list[dict]:
        return self.q("SELECT * FROM run_file WHERE run_id=? ORDER BY repo DESC, path", (run_id,))

    # ---- 검증·캡처
    def add_check(self, run_id: int, round_: int, name: str, status: str = "대기") -> int:
        return self.x("INSERT INTO run_check(run_id, round, name, status) VALUES(?,?,?,?)", (run_id, round_, name, status))

    def set_check(self, check_id: int, **kw) -> None:
        cols = ", ".join(f"{k}=?" for k in kw)
        self.x(f"UPDATE run_check SET {cols} WHERE id=?", (*kw.values(), check_id))

    def checks(self, run_id: int) -> list[dict]:
        return self.q("SELECT * FROM run_check WHERE run_id=? ORDER BY id", (run_id,))

    def add_shot(self, run_id: int, round_: int, screen: str, variant: str, path: str) -> None:
        self.x("INSERT INTO run_shot(run_id, round, screen, variant, path) VALUES(?,?,?,?,?)",
               (run_id, round_, screen, variant, path))

    def shots(self, run_id: int) -> list[dict]:
        return self.q("SELECT * FROM run_shot WHERE run_id=? ORDER BY id", (run_id,))
