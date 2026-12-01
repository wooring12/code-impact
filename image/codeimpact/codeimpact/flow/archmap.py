"""실행 상태(예측·조회·수정) → 아키텍처 표시 데이터.

노드는 클래스·파일 단위, 열(계층)은 고정. 그래프(graph.db)에 없는 파일(html·scss·xml·새 파일)도
경로 규칙으로 계층을 정해 빠뜨리지 않는다.
"""
from __future__ import annotations

import os
import re

from .. import config as ci_config
from .. import impact
from ..graph import Graph

LAYERS = ["화면 주소", "화면", "화면 서비스", "API", "핸들러", "서비스", "도메인·저장소", "DB"]
CLASS_KINDS = tuple(impact.CLASS_KINDS)
EDGE_LABEL = {"calls": "호출", "dispatches": "명령", "exposes": "API 공개", "http_calls": "HTTP", "reads_table": "조회",
              "writes_table": "기록", "maps_table": "매핑", "routes_to": "화면 연결", "resolves": "데이터 준비", "renders": "포함"}
STATE_ORDER = {"수정": 0, "예측": 1, "조회": 2, "연결": 3}
MAX_PER_LAYER = 14
MAX_CONTEXT = 4


def _graph() -> Graph | None:
    try:
        return Graph(ci_config.DB_PATH, readonly=True)
    except Exception:  # noqa: BLE001 - 색인 전이면 파일 단위로만 표시
        return None


def layer_of_path(repo: str, path: str) -> int:
    name = os.path.basename(path)
    if repo == "web-app":
        if "routing" in name or name.endswith(".routes.ts"):
            return 0
        if ".component." in name or "/translations/" in path or name.endswith((".html", ".scss", ".css")):
            return 1
        return 2
    low = path.lower()
    if "/db/changelog/" in low or name.endswith(".sql"):
        return 7
    if "/api/" in path or name.endswith("ApiResource.java"):
        return 3
    if "/handler/" in path or name.endswith("CommandHandler.java"):
        return 4
    if "/service/" in path or "/serialization/" in path or "/data/" in path:
        return 5
    if "/domain/" in path or "Repository" in name:
        return 6
    return 5


def layer_of_node(n: dict) -> int:
    k = n["kind"]
    if k == "ui_route":
        return 0
    if k == "ts_component":
        return 1
    if k in ("ts_service", "ts_resolver", "ts_class"):
        return 2
    if k == "endpoint":
        return 3
    if k == "db_table":
        return 7
    return layer_of_path(n["repo"] or "fineract", n["path"] or n["name"])


class Arch:
    def __init__(self, g: Graph | None):
        self.g = g
        self.nodes: dict[str, dict] = {}

    # ---- 노드 등록
    def _add(self, key: str, label: str, layer: int, state: str, **kw) -> dict:
        n = self.nodes.get(key)
        if n is None:
            n = self.nodes[key] = {"key": key, "label": label, "layer": layer, "states": [], **kw}
        if state not in n["states"]:
            n["states"].append(state)
        return n

    def _owner(self, row: dict) -> dict:
        """메서드·내부 클래스 → 최상위 클래스."""
        seen = 0
        while row.get("parent_id") and seen < 5:
            parent = self.g.node(row["parent_id"])
            if parent is None:
                break
            row, seen = parent, seen + 1
        return row

    def add_graph_node(self, row: dict, state: str) -> dict:
        row = self._owner(row) if row["kind"] not in ("endpoint", "db_table", "ui_route") else row
        sub = {"endpoint": "REST API", "db_table": "테이블", "ui_route": "화면 주소"}.get(row["kind"], row["path"] or "")
        return self._add(f"n:{row['id']}", impact.short(row) if row["kind"] != "ui_route" else row["name"],
                         layer_of_node(row), state, id=row["id"], kind=row["kind"], repo=row["repo"],
                         path=row["path"], sub=sub)

    def add_file(self, repo: str, path: str, state: str, mod_kind: str | None = None) -> dict:
        row = None
        if self.g is not None:
            cands = [path]
            m = re.match(r"^(.*\.component)\.(html|scss|css)$", path)
            if m:
                cands.append(m.group(1) + ".ts")     # 템플릿·스타일은 같은 화면(컴포넌트) 노드로 합친다
            for p in cands:
                r = self.g.db.execute(
                    f"SELECT * FROM nodes WHERE repo=? AND path=? AND parent_id IS NULL AND kind IN "
                    f"({','.join('?' * len(CLASS_KINDS))}) ORDER BY start_line LIMIT 1", (repo, p, *CLASS_KINDS)).fetchone()
                if r is not None:
                    row = dict(r)
                    break
        if row is not None:
            n = self.add_graph_node(row, state)
        else:
            n = self._add(f"f:{repo}:{path}", os.path.basename(path), layer_of_path(repo, path), state,
                          kind="file", repo=repo, path=path, sub=path)
        n.setdefault("files", [])
        if path not in n["files"]:
            n["files"].append(path)
        if mod_kind and state == "수정":
            n["mod_kind"] = mod_kind
        return n

    def add_qname(self, qname: str, state: str) -> None:
        if self.g is None:
            return
        r = self.g.db.execute("SELECT * FROM nodes WHERE qname=?", (qname,)).fetchone()
        if r is not None:
            self.add_graph_node(dict(r), state)

    # ---- 연결 노드(화면 주소·API·테이블)와 관계
    def _members(self, ids: list[int]) -> dict[int, int]:
        """노드 id → 소속 최상위(표시) 노드 id. 메서드와 내부 클래스 메서드까지 포함."""
        member = {i: i for i in ids}
        frontier = list(ids)
        for _ in range(3):
            if not frontier:
                break
            nxt = []
            for i in range(0, len(frontier), 400):
                chunk = frontier[i:i + 400]
                for cid, pid in self.g.db.execute(
                        f"SELECT id, parent_id FROM nodes WHERE parent_id IN ({','.join('?' * len(chunk))})", chunk):
                    if cid not in member:
                        member[cid] = member[pid]
                        nxt.append(cid)
            frontier = nxt
        return member

    def _edges_from(self, ids: list[int], kinds: tuple[str, ...]) -> list[tuple[int, int, str]]:
        out = []
        for i in range(0, len(ids), 400):
            chunk = ids[i:i + 400]
            out += self.g.db.execute(
                f"SELECT src, dst, kind FROM edges WHERE src IN ({','.join('?' * len(chunk))}) "
                f"AND kind IN ({','.join('?' * len(kinds))})", (*chunk, *kinds)).fetchall()
        return out

    def bridge(self, core: list[int], max_depth: int = 7, max_visit: int = 4000) -> None:
        """수정·예측 노드 사이를 잇는 중간 경로(화면 서비스 → API → 리소스 → 핸들러 …)를 '연결' 노드로 넣는다.

        화면에서 DB 방향으로만 따라간다: calls, dispatches, http_calls, exposes(API → 구현 메서드),
        overrides(인터페이스 → 구현), routes_to, renders.
        """
        if len(core) < 2:
            return
        member = self._members(core)
        by_owner: dict[int, list[int]] = {}
        for nid, owner in member.items():
            by_owner.setdefault(owner, []).append(nid)

        def step(nid: int) -> list[int]:
            out = [d for d, _k, _e in self.g.out_edges(nid, ["calls", "dispatches", "http_calls", "routes_to", "renders"])]
            out += [s for s, _k, _e in self.g.in_edges(nid, ["exposes"])]      # endpoint → 구현 메서드
            out += [s for s, _k, _e in self.g.in_edges(nid, ["overrides"])][:8]  # 인터페이스 메서드 → 구현 메서드
            out += [d for d, _k, _e in self.g.out_edges(nid, ["contains"])][:60]  # 화면(클래스) → 소속 메서드
            return out

        for owner, sources in by_owner.items():
            prev: dict[int, int | None] = {s: None for s in sources}
            frontier, found = list(sources), []
            for _ in range(max_depth):
                nxt = []
                for nid in frontier:
                    for other in step(nid):
                        if other in prev:
                            continue
                        prev[other] = nid
                        if other in member and member[other] != owner:
                            found.append(other)       # 다른 수정·예측 노드에 닿음 → 더 펼치지 않는다
                        else:
                            nxt.append(other)
                if len(prev) > max_visit or not nxt:
                    break
                frontier = nxt
            for target in found[:12]:
                cur = prev[target]
                while cur is not None and cur not in sources:
                    row = self.g.node(cur)
                    if row is not None:
                        self.add_graph_node(row, "연결")
                    cur = prev[cur]

    def link(self) -> list[dict]:
        if self.g is None:
            return []
        core = [n["id"] for n in self.nodes.values() if "id" in n and ({"수정", "예측"} & set(n["states"]))]
        if core:
            self.bridge(core)
            member = self._members(core)
            added: dict[tuple[int, str], int] = {}
            for src, dst, kind in self._edges_from(list(member), ("exposes", "reads_table", "writes_table", "maps_table")):
                owner = member[src]
                if added.get((owner, kind), 0) < MAX_CONTEXT:
                    row = self.g.node(dst)
                    if row is not None:
                        self.add_graph_node(row, "연결")
                        added[(owner, kind)] = added.get((owner, kind), 0) + 1
            for i in range(0, len(core), 400):
                chunk = core[i:i + 400]
                for src, dst in self.g.db.execute(
                        f"SELECT src, dst FROM edges WHERE kind='routes_to' AND dst IN ({','.join('?' * len(chunk))})", chunk):
                    if added.get((dst, "route"), 0) < MAX_CONTEXT:
                        row = self.g.node(src)
                        if row is not None:
                            self.add_graph_node(row, "연결")
                            added[(dst, "route")] = added.get((dst, "route"), 0) + 1
        ids = [n["id"] for n in self.nodes.values() if "id" in n]
        member = self._members(ids)
        seen, edges = set(), []
        for src, dst, kind in self._edges_from(list(member), tuple(EDGE_LABEL)):
            a, b = member.get(src), member.get(dst)
            if a is None or b is None or a == b or (a, b, kind) in seen:
                continue
            seen.add((a, b, kind))
            edges.append({"from": f"n:{a}", "to": f"n:{b}", "kind": kind, "label": EDGE_LABEL[kind]})
        return edges


def build(predicted: list[tuple[str, str, str]], modified: list[tuple[str, str, str]], read_qnames: list[str],
          read_paths: list[str], diffs: dict[str, str] | None = None) -> dict:
    g = _graph()
    a = Arch(g)
    for repo, path, kind in modified:
        a.add_file(repo, path, "수정", kind)
    for repo, path, _kind in predicted:
        a.add_file(repo, path, "예측")
    for q in read_qnames:
        a.add_qname(q, "조회")
    for rp in read_paths:
        repo, _, path = rp.partition("/")
        if repo in ("web-app", "fineract") and path:
            a.add_file(repo, path, "조회")
    edges = a.link()

    # 수정된 파일의 변경 메서드(변경 전 줄 번호 기준)
    if g is not None and diffs:
        for repo, text in diffs.items():
            for path, ranges in impact.parse_diff_old(text).items():
                if not ranges:
                    continue
                syms = [impact.short(r) for r in impact.changed_symbols(g, repo, path, ranges)]
                for n in a.nodes.values():
                    if n.get("repo") == repo and path in n.get("files", []) and syms:
                        n["changed"] = sorted(set(n.get("changed", []) + syms))[:12]

    layers = []
    visible = set()
    for i, name in enumerate(LAYERS):
        items = sorted((n for n in a.nodes.values() if n["layer"] == i),
                       key=lambda n: (min(STATE_ORDER[s] for s in n["states"]), n["label"]))
        for n in items:
            n["states"].sort(key=STATE_ORDER.get)
        shown = items[:MAX_PER_LAYER]
        visible.update(n["key"] for n in shown)
        layers.append({"name": name, "nodes": shown, "more": len(items) - len(shown)})
    edges = [e for e in edges if e["from"] in visible and e["to"] in visible]
    count = {s: sum(1 for n in a.nodes.values() if s in n["states"]) for s in STATE_ORDER}
    return {"layers": layers, "edges": edges, "count": count, "graph": g is not None}
