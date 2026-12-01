"""명령행: index | stats | search | impact | eval"""
from __future__ import annotations

import argparse
import json
import sys

from . import config, impact, indexer, search
from .graph import Graph


def _print(obj) -> None:
    json.dump(obj, sys.stdout, ensure_ascii=False, indent=2)
    sys.stdout.write("\n")


def main() -> None:
    ap = argparse.ArgumentParser(prog="codeimpact")
    sub = ap.add_subparsers(dest="cmd", required=True)
    p = sub.add_parser("index", help="소스 추출·그래프·검색 색인 전체 재생성")
    p.add_argument("--skip-search", action="store_true")
    sub.add_parser("stats", help="현재 그래프 DB 요약")
    p = sub.add_parser("search")
    p.add_argument("query")
    p.add_argument("-k", type=int, default=10)
    p.add_argument("--engine", default="both")
    p = sub.add_parser("impact")
    p.add_argument("--query")
    p.add_argument("--symbol", action="append")
    p.add_argument("--diff-file")
    p.add_argument("--commit")
    p.add_argument("--repo")
    p.add_argument("--top-k", type=int, default=30)
    p.add_argument("--max-depth", type=int, default=10)
    p.add_argument("--no-rerank", action="store_true")
    p = sub.add_parser("eval", help="과거 커밋 재현 평가")
    p.add_argument("--repo", default="fineract")
    p.add_argument("-n", type=int, default=30)
    p.add_argument("--since", default="2025-06-01")
    a = ap.parse_args()

    if a.cmd == "index":
        _print(indexer.build(skip_search=a.skip_search, log=lambda m: print(m, file=sys.stderr, flush=True)))
        return
    g = Graph(config.DB_PATH, readonly=True)
    if a.cmd == "stats":
        _print({"build": g.meta().get("build"),
                "nodes_by_kind": dict(g.db.execute("SELECT kind, count(*) FROM nodes GROUP BY kind").fetchall())})
    elif a.cmd == "search":
        res = search.hybrid(a.query, k=a.k, engine=a.engine)
        rows = g.nodes(h["id"] for h in res["hits"])
        _print({"engines": res["engines"], "errors": res["errors"],
                "hits": [{"symbol": impact.short(rows[h["id"]]), "kind": rows[h["id"]]["kind"],
                          "path": rows[h["id"]]["path"], "rrf": h["rrf"], "sources": h["sources"]}
                         for h in res["hits"] if h["id"] in rows]})
    elif a.cmd == "impact":
        diff = open(a.diff_file, encoding="utf-8").read() if a.diff_file else None
        _print(impact.impact_of(g, query=a.query, symbols=a.symbol, diff=diff, commit=a.commit, repo=a.repo,
                                top_k=a.top_k, max_depth=a.max_depth, use_rerank=not a.no_rerank))
    elif a.cmd == "eval":
        _print(impact.evaluate(g, repo=a.repo, n=a.n, since=a.since,
                               log=lambda m: print(m, file=sys.stderr, flush=True)))


if __name__ == "__main__":
    main()
