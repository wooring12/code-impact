"""Codex가 쓰는 MCP 서버 3종 (stdio): code-search, callgraph, impact.

모두 읽기 전용이다. 그래프 DB는 호출마다 읽기 전용으로 열어, 재색인 후에도 재시작 없이 새 DB를 읽는다.
"""
from __future__ import annotations

from mcp.server.fastmcp import FastMCP

from . import config, gitinfo, impact, ontology, search
from .graph import Graph


def _g() -> Graph:
    return Graph(config.DB_PATH, readonly=True)


def _brief(r: dict, with_body: bool = False) -> dict:
    d = {"symbol": impact.short(r), "kind": r["kind"], "qname": r["qname"],
         "location": f"{r['repo']}:{r['path']}:{r['start_line']}-{r['end_line']}" if r["path"] else None,
         "signature": r["signature"]}
    if r.get("doc"):
        d["doc"] = r["doc"][:300]
    if with_body and r.get("body"):
        d["body"] = r["body"][:4000]
    return d


def _resolve(g: Graph, symbol: str) -> tuple[dict | None, list[str]]:
    rows = g.lookup(symbol, limit=10)
    if not rows:
        return None, []
    return rows[0], [r["qname"] for r in rows[1:]]


# ------------------------------------------------------------------ code-search
search_mcp = FastMCP("code-search", log_level="WARNING", instructions=(
    "Hybrid code search over Fineract (Java backend) and Mifos web-app (Angular UI) savings scope. "
    "Runs keyword(BM25)+vector search on BOTH Elasticsearch and OpenSearch and fuses with RRF. "
    "Use it to find starting points; then use callgraph/impact tools."))


@search_mcp.tool()
def search_code(query: str, k: int = 10, kinds: list[str] | None = None, repo: str | None = None,
                engine: str = "both") -> dict:
    """Find code symbols by natural language or identifiers.

    kinds: optional filter, e.g. ["method"], ["endpoint"], ["ts_component","ui_route"], ["db_table"].
    repo: "fineract" or "web-app". engine: "both" | "es" | "os".
    """
    g = _g()
    res = search.hybrid(query, k=min(max(k, 1), 50), kinds=kinds, repo=repo, engine=engine)
    rows = g.nodes(h["id"] for h in res["hits"])
    return {"hits": [{**_brief(rows[h["id"]]), "rrf": h["rrf"], "sources": h["sources"]}
                     for h in res["hits"] if h["id"] in rows],
            "engines": res["engines"], "engine_errors": res["errors"]}


@search_mcp.tool()
def get_symbol(symbol: str, with_body: bool = True) -> dict:
    """Get one symbol's location, signature, doc and source body.

    symbol: qname, 'Class#method', 'Class.method', or a plain name.
    """
    g = _g()
    row, others = _resolve(g, symbol)
    if row is None:
        return {"error": f"symbol not found: {symbol}"}
    return {**_brief(row, with_body), "other_matches": others}


# ------------------------------------------------------------------ callgraph
callgraph_mcp = FastMCP("callgraph", log_level="WARNING", instructions=(
    "Static call/dependency graph. Edge kinds: calls, dispatches (Fineract command -> handler), instantiates, "
    "overrides, inherits, injects, exposes (method -> REST endpoint), http_calls (UI -> endpoint), "
    "reads_table/writes_table/maps_table (-> DB table), routes_to/resolves/renders (UI route/screen), contains."))


def _walk(g: Graph, start: int, direction: str, kinds: list[str], depth: int, limit: int) -> list[dict]:
    seen, frontier, out = {start}, [start], []
    for d in range(1, depth + 1):
        nxt = []
        for nid in frontier:
            edges = g.in_edges(nid, kinds) if direction == "in" else g.out_edges(nid, kinds)
            for other, kind, ev in edges:
                if other in seen:
                    continue
                seen.add(other)
                nxt.append(other)
                out.append({"depth": d, "edge": kind, "evidence": ev, "from": nid, "id": other})
                if len(out) >= limit:
                    break
        frontier = nxt
        if len(out) >= limit or not frontier:
            break
    rows = g.nodes([o["id"] for o in out] + [o["from"] for o in out])
    return [{"depth": o["depth"], "edge": o["edge"], "evidence": o["evidence"],
             "via": impact.short(rows[o["from"]]), **_brief(rows[o["id"]])} for o in out]


@callgraph_mcp.tool()
def callers(symbol: str, depth: int = 1, limit: int = 50) -> dict:
    """Who calls / dispatches to / instantiates / calls over HTTP this symbol (reverse edges)."""
    g = _g()
    row, others = _resolve(g, symbol)
    if row is None:
        return {"error": f"symbol not found: {symbol}"}
    return {"symbol": _brief(row), "other_matches": others,
            "callers": _walk(g, row["id"], "in", ["calls", "dispatches", "instantiates", "http_calls", "overrides"],
                             min(depth, 5), min(limit, 200))}


@callgraph_mcp.tool()
def callees(symbol: str, depth: int = 1, limit: int = 50) -> dict:
    """What this symbol calls, dispatches to, exposes, and which DB tables it reads/writes (forward edges)."""
    g = _g()
    row, others = _resolve(g, symbol)
    if row is None:
        return {"error": f"symbol not found: {symbol}"}
    kinds = ["calls", "dispatches", "instantiates", "exposes", "http_calls", "reads_table", "writes_table"]
    return {"symbol": _brief(row), "other_matches": others,
            "callees": _walk(g, row["id"], "out", kinds, min(depth, 5), min(limit, 200))}


@callgraph_mcp.tool()
def neighbors(symbol: str, edge_kinds: list[str] | None = None, direction: str = "both", limit: int = 80) -> dict:
    """All direct relations of a symbol, optionally filtered by edge kinds. direction: in | out | both."""
    g = _g()
    row, others = _resolve(g, symbol)
    if row is None:
        return {"error": f"symbol not found: {symbol}"}
    res = {"symbol": _brief(row), "other_matches": others}
    if direction in ("out", "both"):
        res["out"] = _walk(g, row["id"], "out", edge_kinds or [], 1, limit) if edge_kinds else \
            _walk_all(g, row["id"], "out", limit)
    if direction in ("in", "both"):
        res["in"] = _walk(g, row["id"], "in", edge_kinds or [], 1, limit) if edge_kinds else \
            _walk_all(g, row["id"], "in", limit)
    return res


def _walk_all(g: Graph, nid: int, direction: str, limit: int) -> list[dict]:
    edges = (g.in_edges(nid) if direction == "in" else g.out_edges(nid))[:limit]
    rows = g.nodes([e[0] for e in edges])
    return [{"edge": k, "evidence": ev, **_brief(rows[o])} for o, k, ev in edges if o in rows]


@callgraph_mcp.tool()
def path_between(source: str, target: str, max_depth: int = 8) -> dict:
    """Shortest dependency path from source to target following forward edges (calls, dispatches, exposes, ...)
    or reverse http_calls, so UI -> API -> service -> table chains can be explained."""
    g = _g()
    a, _ = _resolve(g, source)
    b, _ = _resolve(g, target)
    if a is None or b is None:
        return {"error": "source or target not found"}
    fwd = ["calls", "dispatches", "instantiates", "exposes", "http_calls", "reads_table", "writes_table",
           "overrides", "routes_to", "resolves", "renders", "contains", "maps_table"]
    prev = {a["id"]: None}
    frontier = [a["id"]]
    for _ in range(min(max_depth, 12)):
        nxt = []
        for nid in frontier:
            for other, kind, _ev in g.out_edges(nid, fwd):
                if other not in prev:
                    prev[other] = (nid, kind)
                    nxt.append(other)
        if b["id"] in prev or not nxt:
            break
        frontier = nxt
    if b["id"] not in prev:
        return {"found": False, "source": _brief(a), "target": _brief(b)}
    path, cur = [], b["id"]
    while prev[cur] is not None:
        path.append((cur, prev[cur][1]))
        cur = prev[cur][0]
    rows = g.nodes([a["id"]] + [p[0] for p in path])
    steps = [impact.short(rows[a["id"]])] + [f"--{k}--> {impact.short(rows[n])}" for n, k in reversed(path)]
    return {"found": True, "steps": steps}


# ------------------------------------------------------------------ impact
impact_mcp = FastMCP("impact", log_level="WARNING", instructions=(
    "Impact analysis = search -> graph expansion -> pruning. Call impact_of FIRST with a natural-language change "
    "request (query), symbols, a unified diff, or a commit sha. Every result carries a 'why' chain (evidence path). "
    "Then verify the top items with callgraph/get_symbol, and use ontology_table for DB business meaning."))


@impact_mcp.tool()
def impact_of(query: str | None = None, symbols: list[str] | None = None, diff: str | None = None,
              commit: str | None = None, repo: str | None = None, max_depth: int = 10, top_k: int = 40,
              min_score: float = 0.25, use_rerank: bool = True) -> dict:
    """Ranked list of code, REST APIs, UI routes/screens and DB tables affected by a change, with evidence.

    Give at least one of: query (change request text), symbols, diff (unified diff text), commit (sha).
    """
    g = _g()
    return impact.impact_of(g, query=query, symbols=symbols, diff=diff, commit=commit, repo=repo,
                            max_depth=max_depth, top_k=top_k, min_score=min_score, use_rerank=use_rerank)


@impact_mcp.tool()
def cochange(path: str, repo: str = "fineract", top: int = 15) -> dict:
    """Files that historically changed together with this file (git history since the scope's 'since' date)."""
    g = _g()
    rows = g.db.execute("SELECT b, n FROM cochange WHERE repo=? AND a=? ORDER BY n DESC LIMIT ?",
                        (repo, path, top)).fetchall()
    total = g.db.execute("SELECT commits FROM file_stats WHERE repo=? AND path=?", (repo, path)).fetchone()
    return {"path": path, "commits": total[0] if total else 0, "cochanged": [{"path": b, "n": n} for b, n in rows]}


@impact_mcp.tool()
def related_tests(symbol: str) -> dict:
    """Test files that reference the class of this symbol."""
    g = _g()
    row, _ = _resolve(g, symbol)
    if row is None:
        return {"error": f"symbol not found: {symbol}"}
    cls = row["name"] if row["kind"] in impact.CLASS_KINDS else impact.short(row).replace(".", "#").split("#")[0]
    tests = [dict(r) for r in g.db.execute("SELECT repo, path FROM tests WHERE symbol=? LIMIT 50", (cls,))]
    return {"class": cls, "tests": tests}


@impact_mcp.tool()
def git_log(path: str, repo: str = "fineract", n: int = 10) -> dict:
    """Recent commits touching a file (read-only)."""
    rs = config.load_scope().repo(repo)
    if rs is None:
        return {"error": f"unknown repo {repo}"}
    return {"path": path, "commits": gitinfo.log(rs.root, path, min(n, 50))}


@impact_mcp.tool()
def ontology_table(table: str, database: str | None = None) -> dict:
    """Business meaning of a DB table from auto-ontology (description, business terms). Default DB: fineract_kr."""
    db = database or (_g().meta().get("build") or {}).get("ontology_db", "fineract_kr")
    try:
        return ontology.table(table, db)
    except Exception as e:  # noqa: BLE001
        return {"error": f"{type(e).__name__}: {e}"[:300]}


@impact_mcp.tool()
def ontology_find_tables(text: str, database: str | None = None) -> dict:
    """Find DB tables whose name or ontology description contains the text."""
    db = database or (_g().meta().get("build") or {}).get("ontology_db", "fineract_kr")
    try:
        return {"database": db, "tables": ontology.tables_like(text, db)}
    except Exception as e:  # noqa: BLE001
        return {"error": f"{type(e).__name__}: {e}"[:300]}


def run_search() -> None:
    search_mcp.run()


def run_callgraph() -> None:
    callgraph_mcp.run()


def run_impact() -> None:
    impact_mcp.run()
