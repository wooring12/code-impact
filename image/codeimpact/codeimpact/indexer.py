"""전체 색인: 소스 추출 -> 그래프(SQLite) -> 동시 변경 -> 테스트 연결 -> 검색엔진 2종 색인.

새 DB를 임시 파일에 만든 뒤 교체하므로, 색인 중에도 에이전트는 이전 DB를 읽는다.
"""
from __future__ import annotations

import datetime as dt
import os
import re

from . import config, gitinfo, search
from .extract_java import JavaExtractor
from .extract_ts import TsExtractor, link_http
from .graph import Graph


def build(skip_search: bool = False, log=print) -> dict:
    scope = config.load_scope()
    os.makedirs(config.DATA_DIR, exist_ok=True)
    tmp = config.DB_PATH + ".tmp"
    for suffix in ("", "-wal", "-shm"):
        if os.path.exists(tmp + suffix):
            os.remove(tmp + suffix)
    g = Graph(tmp)
    report: dict = {"started_at": dt.datetime.now().isoformat(timespec="seconds"), "repos": {}}
    endpoints: list[dict] = []
    http_calls: list = []
    class_names: dict[str, set[str]] = {}
    for rs in scope.repos:
        files = rs.source_files()
        log(f"[index] {rs.name}: 대상 파일 {len(files)}개 ({rs.lang})")
        if rs.lang == "java":
            ex = JavaExtractor(rs.name, rs.root, files)
            stats = ex.run(g)
            endpoints += ex.endpoints
            class_names[rs.name] = set(ex.by_simple)
        else:
            ex = TsExtractor(rs.name, rs.root, files)
            stats = ex.run(g)
            http_calls += ex.http_calls
            class_names[rs.name] = set(ex.classes)
        g.commit()
        cc = gitinfo.build_cochange(g, rs.name, rs.root, rs.since, set(files))
        tests = link_tests(g, rs, class_names[rs.name])
        head = gitinfo.git(rs.root, "rev-parse", "--short", "HEAD").strip()
        report["repos"][rs.name] = {"head": head, **stats, "cochange": cc, "test_links": tests}
        log(f"[index] {rs.name}: {stats} cochange={cc} tests={tests}")
    report["http"] = link_http(g, http_calls, endpoints)
    log(f"[index] UI HTTP 호출 -> API 연결: {report['http']}")
    report["nodes"] = g.db.execute("SELECT count(*) FROM nodes").fetchone()[0]
    report["edges"] = dict(g.db.execute("SELECT kind, count(*) FROM edges GROUP BY kind").fetchall())
    report["ontology_db"] = scope.ontology_db
    g.set_meta("build", report)
    g.commit()
    if not skip_search:
        report["search"] = search.build_index(g, log=log)
        g.set_meta("build", report)
        g.commit()
    g.db.execute("PRAGMA wal_checkpoint(TRUNCATE)")
    g.db.close()
    os.replace(tmp, config.DB_PATH)
    report["finished_at"] = dt.datetime.now().isoformat(timespec="seconds")
    return report


def link_tests(g: Graph, rs: config.RepoScope, names: set[str]) -> int:
    rows = set()
    for rel in rs.test_files():
        try:
            with open(os.path.join(rs.root, rel), encoding="utf-8", errors="replace") as f:
                words = set(re.findall(r"\b[A-Z][A-Za-z0-9]+\b", f.read()))
        except OSError:
            continue
        for w in words & names:
            rows.add((rs.name, rel, w))
    g.db.executemany("INSERT OR IGNORE INTO tests(repo,path,symbol) VALUES(?,?,?)", sorted(rows))
    return len(rows)
