"""auto-ontology 백엔드 조회 어댑터 (GET 전용, 허용 경로만).

공식 auto-ontology-mcp 는 사용자별 OAuth 로그인이 필요해 화면 없는 컨테이너에서 바로 쓰기 어렵다.
여기서는 같은 Docker 네트워크의 백엔드에서 읽기 API 두 개만 호출한다.
"""
from __future__ import annotations

import time

import httpx

from . import config

_cache: dict = {"at": 0.0, "nodes": []}


def _get(path: str, timeout: float = 20) -> dict:
    if not (path.startswith("/api/exploration/graph") or path.startswith("/api/exploration/tables/")):
        raise ValueError("허용되지 않은 온톨로지 경로")
    with httpx.Client(base_url=config.ONTOLOGY_URL, timeout=timeout) as c:
        r = c.get(path)
        r.raise_for_status()
        return r.json()


def _nodes() -> list[dict]:
    if time.time() - _cache["at"] > 600:
        _cache["nodes"] = _get("/api/exploration/graph")["data"]["nodes"]
        _cache["at"] = time.time()
    return _cache["nodes"]


def table(name: str, database: str) -> dict:
    name = name.lower()
    node = next((n for n in _nodes() if n["name"] == name and n["database_name"] == database), None)
    if node is None:
        return {"table": name, "database": database, "found": False}
    det = _get(f"/api/exploration/tables/{node['id']}/details")["data"]
    return {
        "table": name, "database": database, "found": True,
        "description": node.get("description"),
        "columns_count": node.get("columns_count"),
        "terms": [{"name": x["name"], "description": x.get("description"),
                   "relations": x.get("relationship_types")} for x in det.get("terms", [])],
    }


def tables_like(text: str, database: str, limit: int = 20) -> list[dict]:
    text = text.lower()
    return [{"table": n["name"], "description": n.get("description")}
            for n in _nodes() if n["database_name"] == database
            and (text in n["name"].lower() or text in (n.get("description") or "").lower())][:limit]
