"""SQLite 기반 코드 그래프 저장소 (노드·관계·동시 변경·테스트 연결)."""
from __future__ import annotations

import json
import re
import sqlite3
from typing import Iterable

SCHEMA = """
CREATE TABLE IF NOT EXISTS nodes(
  id INTEGER PRIMARY KEY,
  kind TEXT NOT NULL,
  name TEXT NOT NULL,
  qname TEXT NOT NULL UNIQUE,
  repo TEXT, path TEXT, start_line INTEGER, end_line INTEGER,
  signature TEXT, doc TEXT, body TEXT,
  parent_id INTEGER REFERENCES nodes(id),
  extra TEXT
);
CREATE INDEX IF NOT EXISTS ix_nodes_name ON nodes(name);
CREATE INDEX IF NOT EXISTS ix_nodes_path ON nodes(repo, path);
CREATE INDEX IF NOT EXISTS ix_nodes_kind ON nodes(kind);
CREATE TABLE IF NOT EXISTS edges(
  src INTEGER NOT NULL REFERENCES nodes(id),
  dst INTEGER NOT NULL REFERENCES nodes(id),
  kind TEXT NOT NULL,
  evidence TEXT,
  PRIMARY KEY(src, dst, kind)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS ix_edges_dst ON edges(dst, kind);
CREATE TABLE IF NOT EXISTS cochange(
  repo TEXT NOT NULL, a TEXT NOT NULL, b TEXT NOT NULL, n INTEGER NOT NULL,
  PRIMARY KEY(repo, a, b)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS file_stats(
  repo TEXT NOT NULL, path TEXT NOT NULL, commits INTEGER NOT NULL,
  PRIMARY KEY(repo, path)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS tests(
  repo TEXT NOT NULL, path TEXT NOT NULL, symbol TEXT NOT NULL,
  PRIMARY KEY(repo, path, symbol)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS ix_tests_symbol ON tests(symbol);
CREATE TABLE IF NOT EXISTS meta(k TEXT PRIMARY KEY, v TEXT);
"""

COLS = ["id", "kind", "name", "qname", "repo", "path", "start_line", "end_line",
        "signature", "doc", "body", "parent_id", "extra"]


class Graph:
    def __init__(self, path: str, readonly: bool = False):
        if readonly:
            self.db = sqlite3.connect(f"file:{path}?mode=ro", uri=True, check_same_thread=False)
        else:
            self.db = sqlite3.connect(path)
            self.db.executescript(SCHEMA)
        self.db.row_factory = sqlite3.Row
        self._ids: dict[str, int] = {}

    # ---------- write ----------
    def add_node(self, kind: str, name: str, qname: str, **kw) -> int:
        if qname in self._ids:
            return self._ids[qname]
        extra = kw.pop("extra", None)
        cols = ["kind", "name", "qname"] + list(kw) + (["extra"] if extra is not None else [])
        vals = [kind, name, qname] + list(kw.values()) + ([json.dumps(extra, ensure_ascii=False)] if extra is not None else [])
        cur = self.db.execute(
            f"INSERT OR IGNORE INTO nodes({','.join(cols)}) VALUES({','.join('?' * len(cols))})", vals)
        nid = cur.lastrowid if cur.rowcount else self.db.execute(
            "SELECT id FROM nodes WHERE qname=?", (qname,)).fetchone()[0]
        self._ids[qname] = nid
        return nid

    def add_edge(self, src: int, dst: int, kind: str, evidence: str | None = None) -> None:
        if src and dst and src != dst:
            self.db.execute("INSERT OR IGNORE INTO edges(src,dst,kind,evidence) VALUES(?,?,?,?)",
                            (src, dst, kind, evidence))

    def set_meta(self, k: str, v) -> None:
        self.db.execute("INSERT OR REPLACE INTO meta(k,v) VALUES(?,?)", (k, json.dumps(v, ensure_ascii=False)))

    def commit(self) -> None:
        self.db.commit()

    # ---------- read ----------
    def node(self, nid: int) -> dict | None:
        r = self.db.execute("SELECT * FROM nodes WHERE id=?", (nid,)).fetchone()
        return dict(r) if r else None

    def nodes(self, ids: Iterable[int]) -> dict[int, dict]:
        ids = list(ids)
        out: dict[int, dict] = {}
        for i in range(0, len(ids), 500):
            chunk = ids[i:i + 500]
            for r in self.db.execute(f"SELECT * FROM nodes WHERE id IN ({','.join('?' * len(chunk))})", chunk):
                out[r["id"]] = dict(r)
        return out

    def out_edges(self, nid: int, kinds: Iterable[str] | None = None) -> list[tuple[int, str, str | None]]:
        q = "SELECT dst, kind, evidence FROM edges WHERE src=?"
        args: list = [nid]
        if kinds:
            kinds = list(kinds)
            q += f" AND kind IN ({','.join('?' * len(kinds))})"
            args += kinds
        return [(r[0], r[1], r[2]) for r in self.db.execute(q, args)]

    def in_edges(self, nid: int, kinds: Iterable[str] | None = None) -> list[tuple[int, str, str | None]]:
        q = "SELECT src, kind, evidence FROM edges WHERE dst=?"
        args: list = [nid]
        if kinds:
            kinds = list(kinds)
            q += f" AND kind IN ({','.join('?' * len(kinds))})"
            args += kinds
        return [(r[0], r[1], r[2]) for r in self.db.execute(q, args)]

    def fan_in(self, nid: int, kind: str = "calls") -> int:
        return self.db.execute("SELECT count(*) FROM edges WHERE dst=? AND kind=?", (nid, kind)).fetchone()[0]

    def meta(self) -> dict:
        return {r["k"]: json.loads(r["v"]) for r in self.db.execute("SELECT k, v FROM meta")}

    def lookup(self, sym: str, kinds: Iterable[str] | None = None, limit: int = 10) -> list[dict]:
        """qname, id, 'Class#method', 'Class.method', 단순 이름 순으로 심볼을 찾는다."""
        sym = sym.strip()
        kinds = list(kinds) if kinds else None

        def q(where: str, args: list) -> list[dict]:
            sql = f"SELECT * FROM nodes WHERE {where}"
            if kinds:
                sql += f" AND kind IN ({','.join('?' * len(kinds))})"
                args = args + kinds
            sql += " ORDER BY CASE kind WHEN 'class' THEN 0 WHEN 'interface' THEN 0 ELSE 1 END, length(qname) LIMIT ?"
            return [dict(r) for r in self.db.execute(sql, args + [limit])]

        if sym.isdigit():
            r = self.node(int(sym))
            return [r] if r else []
        r = q("qname=?", [sym])
        if r:
            return r
        m = re.match(r"^([\w$.]+?)[#.](\w+)(\(.*\))?$", sym)
        if m and m.group(1)[:1].isupper() or (m and "#" in sym):
            cls, meth = m.group(1).split(".")[-1], m.group(2)
            r = q("name=? AND (qname LIKE ? OR qname LIKE ?)", [meth, f"%.{cls}#{meth}(%", f"%#{cls}.{meth}"])
            if r:
                return r
        r = q("name=?", [sym])
        if r:
            return r
        return q("qname LIKE ?", [f"%{sym}%"])
