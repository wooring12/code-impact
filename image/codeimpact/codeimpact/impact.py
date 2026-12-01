"""영향도 분석 파이프라인: ① 시작점(검색·diff·심볼) -> ② 그래프 확장 -> ③ 가지치기 -> 근거 포함 결과.

점수는 '시작점에서 이 노드까지 경로의 관계 가중치 곱' 중 최댓값이다.
- 깊이 제한(max_depth), 최소 점수(min_score), 탐색 노드 상한(max_nodes)으로 자른다.
- 호출자가 너무 많은 허브 노드(hub_threshold 초과)는 호출자 일부(hub_keep)만 펼치고 결과에 기록한다.
- git 동시 변경 횟수로 가산점을 주고, 질의가 있으면 재정렬 모델 점수를 섞는다.
"""
from __future__ import annotations

import heapq
import math
import re

from . import config, gitinfo, models, ontology, search
from .graph import Graph

# (방향, 관계 종류, 가중치, 설명) : 노드 X가 바뀌면 이웃 Y가 영향을 받는 방향만 적는다.
RULES = [
    ("in", "calls", 0.85, "called by"),
    ("in", "dispatches", 0.85, "command sent from"),
    ("in", "instantiates", 0.6, "instantiated by"),
    ("in", "overrides", 0.9, "overridden by"),
    ("out", "overrides", 0.9, "overrides"),
    ("out", "exposes", 1.0, "exposed as API"),
    ("in", "exposes", 0.9, "implemented by"),
    ("in", "http_calls", 0.95, "called from UI"),
    ("out", "writes_table", 0.8, "writes table"),
    ("in", "reads_table", 0.6, "table read by"),
    ("in", "maps_table", 0.6, "table mapped by entity"),
    ("in", "routes_to", 0.9, "shown at UI route"),
    ("in", "resolves", 0.9, "data loaded for UI route"),
    ("in", "renders", 0.7, "embedded in screen"),
    ("in", "injects", 0.4, "injected into"),
]
CLASS_KINDS = {"class", "interface", "enum", "record", "ts_component", "ts_service", "ts_resolver", "ts_class"}
CALLABLE_KINDS = {"method", "constructor", "ts_method"}
DEFAULTS = dict(max_depth=10, min_score=0.25, top_k=40, hub_threshold=25, hub_keep=12, max_nodes=800)


def short(n: dict) -> str:
    q = n["qname"]
    if n["kind"] in ("method", "constructor"):
        cls, rest = q.split("#", 1)
        return f"{cls.split('.')[-1]}#{rest.split('(')[0]}"
    if q.startswith("ts:"):
        return q.split("#", 1)[1]
    if q.startswith(("endpoint:", "table:")):
        return q.split(":", 1)[1]
    if q.startswith("route:"):
        return "route " + n["name"]
    return q.split(".")[-1]


# ------------------------------------------------------------------ seeds
def parse_diff(diff: str) -> dict[str, list[tuple[int, int]]]:
    files: dict[str, list[tuple[int, int]]] = {}
    cur = old = None
    for line in diff.splitlines():
        if line.startswith("--- "):
            old = re.sub(r"^a/", "", line[4:].strip())
        elif line.startswith("+++ "):
            p = line[4:].strip()
            if p == "/dev/null":
                cur = None
                if old and old != "/dev/null":
                    files[old] = [(1, 10 ** 9)]
            else:
                cur = re.sub(r"^b/", "", p)
                files.setdefault(cur, [])
        elif line.startswith("@@") and cur:
            m = re.match(r"@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@", line)
            if m:
                start, cnt = int(m.group(1)), int(m.group(2) or 1)
                files[cur].append((start, start + max(cnt, 1) - 1))
    return files


def seeds_from_diff(g: Graph, diff: str, repo: str | None = None) -> dict[int, tuple[float, str]]:
    seeds: dict[int, tuple[float, str]] = {}
    for path, ranges in parse_diff(diff).items():
        q = "SELECT * FROM nodes WHERE path=?" + (" AND repo=?" if repo else "")
        rows = [dict(r) for r in g.db.execute(q, (path, repo) if repo else (path,))]
        if not rows:
            continue
        for a, b in ranges or [(1, 10 ** 9)]:
            hit = [r for r in rows if r["kind"] in CALLABLE_KINDS and r["start_line"] <= b and r["end_line"] >= a]
            if not hit:
                cls = [r for r in rows if r["kind"] in CLASS_KINDS and r["start_line"] <= a <= r["end_line"]]
                hit = sorted(cls, key=lambda r: r["end_line"] - r["start_line"])[:1]
            for r in hit:
                seeds[r["id"]] = (1.0, f"changed in diff ({path}:{a}-{b})")
    return seeds


def seeds_from_symbols(g: Graph, symbols: list[str]) -> tuple[dict[int, tuple[float, str]], dict]:
    seeds, ambiguous = {}, {}
    for s in symbols:
        rows = g.lookup(s, limit=10)
        if not rows:
            ambiguous[s] = []
            continue
        if len(rows) > 1 and rows[0]["qname"] != s:
            ambiguous[s] = [r["qname"] for r in rows]
        for r in rows[:3]:
            seeds[r["id"]] = (1.0, f"given symbol {s}")
    return seeds, ambiguous


def seeds_from_query(g: Graph, query: str, k: int = 15) -> tuple[dict[int, tuple[float, str]], dict]:
    res = search.hybrid(query, k=k)
    rows = g.nodes([h["id"] for h in res["hits"]])
    hits = [h for h in res["hits"] if h["id"] in rows]
    try:
        rr = models.rerank(query, [search.doc_text(rows[h["id"]]) for h in hits])
    except Exception:  # noqa: BLE001
        rr = [None] * len(hits)
    ranked = sorted(zip(hits, rr), key=lambda x: (x[1] if x[1] is not None else x[0]["rrf"]), reverse=True)
    seeds = {}
    for i, (h, score) in enumerate(ranked):
        if i < 3 or (score is not None and score >= 0.2):
            seeds[h["id"]] = (0.5 + 0.5 * (score if score is not None else 0.5),
                              f"search hit ({','.join(h['sources'][:2])}, rerank={score if score is None else round(score, 3)})")
    return seeds, {"engines": res["engines"], "engine_errors": res["errors"],
                   "search_hits": [{"symbol": short(rows[h["id"]]), "rerank": None if s is None else round(s, 3)}
                                   for h, s in ranked]}


# ------------------------------------------------------------------ expand
def neighbors(g: Graph, n: dict) -> list[tuple[int, str, float]]:
    out = []
    for direction, kind, w, label in RULES:
        edges = g.in_edges(n["id"], [kind]) if direction == "in" else g.out_edges(n["id"], [kind])
        out += [(other, label, w) for other, _, _ in edges]
    if n["kind"] == "ts_method" and n["parent_id"]:
        p = g.node(n["parent_id"])
        if p and p["kind"] in ("ts_component", "ts_resolver"):
            out.append((p["id"], "member of screen", 0.8))
    if n["kind"] == "method" and n["parent_id"]:
        for tbl, _, _ in g.out_edges(n["parent_id"], ["maps_table"]):
            out.append((tbl, "changes entity state of", 0.5))
    return out


def run(g: Graph, seeds: dict[int, tuple[float, str]], query: str | None = None, use_rerank: bool = True,
        use_cochange: bool = True, with_ontology: bool = True, **kw) -> dict:
    p = {**DEFAULTS, **{k: v for k, v in kw.items() if v is not None}}
    seed_rows = g.nodes(seeds)
    # 클래스 단위 시작점은 소속 메서드까지 시작점으로 넣는다.
    for sid, row in list(seed_rows.items()):
        if row["kind"] in CLASS_KINDS:
            for mid, _, _ in g.out_edges(sid, ["contains"]):
                seeds.setdefault(mid, (seeds[sid][0] * 0.8, f"member of changed {short(row)}"))
    best = {sid: {"score": s, "depth": 0, "prev": None, "label": why} for sid, (s, why) in seeds.items()}
    heap = [(-s, sid) for sid, (s, _) in seeds.items()]
    heapq.heapify(heap)
    expanded, hubs, pruned_low, cache = set(), [], 0, {}
    while heap and len(best) < p["max_nodes"]:
        negs, nid = heapq.heappop(heap)
        if nid in expanded or -negs < best[nid]["score"] - 1e-9:
            continue
        expanded.add(nid)
        if best[nid]["depth"] >= p["max_depth"]:
            continue
        n = cache.get(nid) or g.node(nid)
        cache[nid] = n
        neigh = neighbors(g, n)
        if best[nid]["label"] == "overrides":
            # 인터페이스로 올라온 경우 다시 다른 구현체로 내려가지 않는다(형제 구현체 폭발 방지).
            neigh = [x for x in neigh if x[1] != "overridden by"]
        for lbl in ("called by", "overridden by"):
            group = [x for x in neigh if x[1] == lbl]
            if len(group) > p["hub_threshold"]:
                hubs.append({"symbol": short(n), "relation": lbl, "count": len(group), "expanded": p["hub_keep"]})
                neigh = [x for x in neigh if x[1] != lbl] + group[: p["hub_keep"]]
        for nb, label, w in neigh:
            ns = best[nid]["score"] * w
            if ns < p["min_score"]:
                pruned_low += 1
                continue
            if ns > best.get(nb, {"score": 0})["score"] + 1e-9:
                best[nb] = {"score": ns, "depth": best[nid]["depth"] + 1, "prev": nid, "label": label}
                heapq.heappush(heap, (-ns, nb))

    rows = g.nodes(best)
    seed_files = {(rows[s]["repo"], rows[s]["path"]) for s in seeds if s in rows and rows[s]["path"]}
    cc_bonus: dict[tuple, int] = {}
    if use_cochange and seed_files:
        for repo, path in seed_files:
            for b, cnt in g.db.execute("SELECT b, n FROM cochange WHERE repo=? AND a=?", (repo, path)):
                cc_bonus[(repo, b)] = max(cc_bonus.get((repo, b), 0), cnt)
    for nid, b in best.items():
        key = (rows[nid]["repo"], rows[nid]["path"])
        b["cochange"] = cc_bonus.get(key, 0)
        b["final"] = b["score"] + (min(0.15, 0.05 * math.log2(1 + b["cochange"])) if b["cochange"] else 0)

    cand = sorted((i for i in best if i not in seeds), key=lambda i: best[i]["final"], reverse=True)
    rerank_used = False
    if query and use_rerank and cand:
        top = cand[:80]
        try:
            rr = models.rerank(query, [search.doc_text(rows[i]) for i in top])
            for i, s in zip(top, rr):
                best[i]["rerank"] = round(s, 3)
                best[i]["final"] = 0.7 * best[i]["final"] + 0.3 * s
            rerank_used = True
            cand = sorted(cand, key=lambda i: best[i]["final"], reverse=True)
        except Exception:  # noqa: BLE001
            pass

    def chain(nid: int) -> list[str]:
        out, cur = [], nid
        while cur is not None and best[cur]["prev"] is not None:
            out.append(f"{best[cur]['label']} -> {short(rows[cur])}")
            cur = best[cur]["prev"]
        return [short(rows[cur])] + list(reversed(out)) if cur is not None else out

    def item(i: int) -> dict:
        r, b = rows[i], best[i]
        d = {"symbol": short(r), "kind": r["kind"], "qname": r["qname"],
             "location": f"{r['repo']}:{r['path']}:{r['start_line']}" if r["path"] else None,
             "score": round(b["final"], 3), "depth": b["depth"], "why": chain(i)}
        if b.get("cochange"):
            d["cochanged_commits"] = b["cochange"]
        if "rerank" in b:
            d["rerank"] = b["rerank"]
        return d

    impacted = [item(i) for i in cand[: p["top_k"]]]
    in_graph = {(rows[i]["repo"], rows[i]["path"]) for i in best}
    cochange_only = [{"file": f"{repo}:{path}", "cochanged_commits": n}
                     for (repo, path), n in sorted(cc_bonus.items(), key=lambda x: -x[1])
                     if (repo, path) not in in_graph and n >= 3][:10]

    all_ids = list(best)
    tables = sorted({rows[i]["name"] for i in all_ids if rows[i]["kind"] == "db_table"})
    class_names: set[tuple[str, str]] = set()
    for i in list(seeds) + cand[: p["top_k"]]:
        r = rows[i]
        if r["kind"] in CLASS_KINDS:
            class_names.add((r["repo"], r["name"]))
        elif r["kind"] in CALLABLE_KINDS:
            class_names.add((r["repo"], short(r).replace(".", "#").split("#")[0]))
    tests = []
    if class_names:
        cond = " OR ".join("(repo=? AND symbol=?)" for _ in class_names)
        args = [v for pair in sorted(class_names) for v in pair]
        tests = [dict(x) for x in g.db.execute(
            f"SELECT repo, path, group_concat(symbol, ',') AS covers FROM tests WHERE {cond} "
            f"GROUP BY repo, path ORDER BY count(*) DESC LIMIT 25", args)]
    onto = []
    if with_ontology and tables:
        db = (g.meta().get("build") or {}).get("ontology_db", "fineract_kr")
        for tname in tables[:15]:
            try:
                onto.append(ontology.table(tname, db))
            except Exception as e:  # noqa: BLE001
                onto.append({"table": tname, "error": f"{type(e).__name__}"})
                break
    return {
        "seeds": [{"symbol": short(seed_rows.get(s) or rows[s]), "qname": rows[s]["qname"], "why": why}
                  for s, (_, why) in seeds.items() if s in rows][:30],
        "impacted": impacted,
        # 계층별 요약은 상위 top_k가 아니라 가지치기를 통과한 전체 후보에서 모은다.
        "summary": {layer: [short(rows[i]) for i in cand if rows[i]["kind"] == kind][:30]
                    for layer, kind in (("api_endpoints", "endpoint"), ("ui_routes", "ui_route"),
                                        ("ui_screens", "ts_component"), ("db_tables", "db_table"))},
        "tests": tests,
        "ontology": onto,
        "cochange_only_files": cochange_only,
        "pruning": {"explored_nodes": len(best), "returned": len(impacted),
                    "beyond_top_k": max(0, len(cand) - p["top_k"]), "cut_by_min_score": pruned_low,
                    "hubs_truncated": hubs[:20], "rerank_used": rerank_used, "params": p},
    }


def impact_of(g: Graph, query: str | None = None, symbols: list[str] | None = None, diff: str | None = None,
              commit: str | None = None, repo: str | None = None, **kw) -> dict:
    seeds: dict[int, tuple[float, str]] = {}
    info: dict = {}
    if commit:
        scope = config.load_scope()
        repos = [scope.repo(repo)] if repo else scope.repos
        for rs in repos:
            try:
                d = gitinfo.commit_diff(rs.root, commit)
            except Exception:  # noqa: BLE001
                continue
            seeds.update(seeds_from_diff(g, d, rs.name))
            info["commit_repo"] = rs.name
            break
    if diff:
        seeds.update(seeds_from_diff(g, diff, repo))
    if symbols:
        s, amb = seeds_from_symbols(g, symbols)
        seeds.update(s)
        if amb:
            info["ambiguous_symbols"] = amb
    if query and not seeds:
        s, sinfo = seeds_from_query(g, query)
        seeds.update(s)
        info.update(sinfo)
    if not seeds:
        return {"error": "시작점을 찾지 못함 (query/symbols/diff/commit 확인)", **info}
    res = run(g, seeds, query=query, **kw)
    res["input"] = info
    return res


# ------------------------------------------------------------------ eval
def evaluate(g: Graph, repo: str = "fineract", n: int = 30, since: str = "2025-06-01",
             ks: tuple[int, ...] = (10, 20), log=print) -> dict:
    """과거 커밋 재현 평가: 한 파일의 변경 메서드를 시작점으로 넣고, 같은 커밋의 다른 파일을 맞히는지 본다.

    동시 변경 점수는 같은 이력에서 계산되므로 정답 누설을 막기 위해 끈다.
    """
    rs = config.load_scope().repo(repo)
    known = {r[0] for r in g.db.execute("SELECT DISTINCT path FROM nodes WHERE repo=?", (repo,))}
    out = gitinfo.git(rs.root, "log", f"--since={since}", "--no-merges", "--format=@@%H", "--name-only")
    results = []
    for block in out.split("@@")[1:]:
        lines = block.splitlines()
        sha, files = lines[0], [f for f in lines[1:] if f in known]
        if not 2 <= len(files) <= 12:
            continue
        diff = gitinfo.commit_diff(rs.root, sha)
        per_file: dict[str, list[str]] = {}
        cur = None
        for line in diff.splitlines():
            if line.startswith("+++ "):
                cur = re.sub(r"^b/", "", line[4:].strip())
            elif cur and line[:1] in "+-" and not line.startswith(("+++", "---")):
                per_file.setdefault(cur, []).append(line[1:])
        seed_file = max(files, key=lambda f: len(per_file.get(f, [])))
        changed = "\n".join(per_file.get(seed_file, []))
        seeds = {}
        for r in g.db.execute("SELECT id, name FROM nodes WHERE repo=? AND path=? AND kind IN ('method','constructor')",
                              (repo, seed_file)):
            if re.search(rf"\b{re.escape(r['name'])}\s*\(", changed):
                seeds[r["id"]] = (1.0, "changed")
        if not seeds:
            continue
        res = run(g, seeds, use_rerank=False, use_cochange=False, with_ontology=False, top_k=max(ks) * 4)
        pred: list[str] = []
        for x in res["impacted"]:
            loc = (x["location"] or "").split(":")
            if len(loc) >= 2 and loc[1] != seed_file and loc[1] not in pred:
                pred.append(loc[1])
        truth = set(files) - {seed_file}
        row = {"sha": sha[:9], "seed_file": seed_file.split("/")[-1], "seeds": len(seeds), "truth": len(truth)}
        for k in ks:
            hit = len(set(pred[:k]) & truth)
            row[f"recall@{k}"] = round(hit / len(truth), 3)
            row[f"precision@{k}"] = round(hit / max(1, min(k, len(pred))), 3)
        results.append(row)
        log(f"[eval] {row}")
        if len(results) >= n:
            break
    agg = {"commits": len(results)}
    for k in ks:
        for m in ("recall", "precision"):
            vals = [r[f"{m}@{k}"] for r in results]
            agg[f"{m}@{k}"] = round(sum(vals) / len(vals), 3) if vals else None
        agg[f"hit_rate@{k}"] = round(sum(1 for r in results if r[f"recall@{k}"] > 0) / len(results), 3) if results else None
    return {"aggregate": agg, "commits": results}


# ------------------------------------------------------------------ 작업본 diff 매핑
def parse_diff_old(diff: str) -> dict[str, list[tuple[int, int]]]:
    """unified diff → {변경 전 경로: [(변경 전 시작 줄, 끝 줄)]}.

    그래프는 수정 전 소스로 색인돼 있으므로 작업본 diff는 '변경 전' 줄 번호로 맞춰야 한다.
    새 파일(--- /dev/null)은 변경 전 위치가 없어 빈 목록으로 둔다. 순수 추가(-a,0)는 삽입 지점 앞뒤 줄로 본다.
    """
    files: dict[str, list[tuple[int, int]]] = {}
    cur = None
    for line in diff.splitlines():
        if line.startswith("--- "):
            p = line[4:].strip()
            cur = None if p == "/dev/null" else re.sub(r"^a/", "", p)
            if cur is not None:
                files.setdefault(cur, [])
        elif line.startswith("+++ "):
            p = line[4:].strip()
            if cur is None and p != "/dev/null":
                files.setdefault(re.sub(r"^b/", "", p), [])
        elif line.startswith("@@") and cur:
            m = re.match(r"@@ -(\d+)(?:,(\d+))? \+", line)
            if m:
                start, cnt = int(m.group(1)), int(m.group(2)) if m.group(2) is not None else 1
                files[cur].append((start, start + cnt - 1) if cnt > 0 else (start, start + 1))
    return files


def changed_symbols(g: Graph, repo: str, path: str, ranges: list[tuple[int, int]]) -> list[dict]:
    """파일의 변경 전 줄 범위와 겹치는 메서드 노드(없으면 그 줄을 감싼 가장 안쪽 클래스)."""
    rows = [dict(r) for r in g.db.execute("SELECT * FROM nodes WHERE repo=? AND path=?", (repo, path))]
    out: dict[int, dict] = {}
    for a, b in ranges:
        hit = [r for r in rows if r["kind"] in CALLABLE_KINDS and r["start_line"] <= b and r["end_line"] >= a]
        if not hit:
            cls = [r for r in rows if r["kind"] in CLASS_KINDS and r["start_line"] <= a <= r["end_line"]]
            hit = sorted(cls, key=lambda r: r["end_line"] - r["start_line"])[:1]
        for r in hit:
            out[r["id"]] = r
    return sorted(out.values(), key=lambda r: r["start_line"] or 0)
