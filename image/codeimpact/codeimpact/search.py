"""Elasticsearch·OpenSearch 동시 색인과 하이브리드(키워드+벡터) 검색, RRF 결합."""
from __future__ import annotations

import json
from typing import Iterable

import httpx

from . import config, models
from .graph import Graph

SEARCH_KINDS = ("class", "interface", "enum", "record", "method", "constructor", "endpoint", "db_table",
                "ts_component", "ts_service", "ts_resolver", "ts_class", "ts_method", "ui_route")
ENGINES = {"es": config.ES_URL, "os": config.OS_URL}

ANALYSIS = {
    "analysis": {
        "filter": {"code_split": {"type": "word_delimiter", "split_on_case_change": True,
                                  "split_on_numerics": True, "preserve_original": True}},
        "analyzer": {"code": {"type": "custom", "tokenizer": "code_tok", "filter": ["code_split", "lowercase"]}},
        "tokenizer": {"code_tok": {"type": "pattern", "pattern": "[^A-Za-z0-9_]+"}},
    }
}
TEXT_FIELDS = {
    "qname": {"type": "text", "analyzer": "code", "fields": {"raw": {"type": "keyword"}}},
    "name": {"type": "text", "analyzer": "code", "fields": {"raw": {"type": "keyword"}}},
    "kind": {"type": "keyword"}, "repo": {"type": "keyword"},
    "path": {"type": "text", "analyzer": "code", "fields": {"raw": {"type": "keyword"}}},
    "line": {"type": "integer"},
    "signature": {"type": "text", "analyzer": "code"},
    "doc": {"type": "text"},
    "body": {"type": "text", "analyzer": "code"},
}


def index_body(engine: str) -> dict:
    if engine == "es":
        vec = {"type": "dense_vector", "dims": config.EMBED_DIM, "index": True, "similarity": "cosine"}
        settings = {"number_of_shards": 1, "number_of_replicas": 0, **ANALYSIS}
    else:
        vec = {"type": "knn_vector", "dimension": config.EMBED_DIM,
               "method": {"name": "hnsw", "engine": "lucene", "space_type": "cosinesimil"}}
        settings = {"number_of_shards": 1, "number_of_replicas": 0, "knn": True, **ANALYSIS}
    return {"settings": {"index": settings} if engine == "os" else settings,
            "mappings": {"properties": {**TEXT_FIELDS, "embedding": vec}}}


def doc_text(r: dict) -> str:
    parts = [f"{r['kind']} {r['qname']}", r.get("signature") or "", r.get("doc") or "", (r.get("body") or "")[:2500]]
    return "\n".join(p for p in parts if p)


def build_index(g: Graph, log=print) -> dict:
    rows = [dict(r) for r in g.db.execute(
        f"SELECT * FROM nodes WHERE kind IN ({','.join('?' * len(SEARCH_KINDS))})", SEARCH_KINDS)]
    log(f"[search] {len(rows)}개 심볼 임베딩 시작")
    vecs = models.embed([doc_text(r) for r in rows])
    result = {"docs": len(rows)}
    for eng, url in ENGINES.items():
        with httpx.Client(base_url=url, timeout=120) as c:
            c.delete(f"/{config.INDEX_NAME}")
            r = c.put(f"/{config.INDEX_NAME}", json=index_body(eng))
            r.raise_for_status()
            errors = 0
            for i in range(0, len(rows), 500):
                lines = []
                for row, v in zip(rows[i:i + 500], vecs[i:i + 500]):
                    lines.append(json.dumps({"index": {"_index": config.INDEX_NAME, "_id": str(row["id"])}}))
                    lines.append(json.dumps({
                        "qname": row["qname"], "name": row["name"], "kind": row["kind"], "repo": row["repo"],
                        "path": row["path"], "line": row["start_line"], "signature": row["signature"],
                        "doc": row["doc"], "body": (row["body"] or "")[:8000], "embedding": v,
                    }, ensure_ascii=False))
                rr = c.post("/_bulk", content="\n".join(lines) + "\n",
                            headers={"Content-Type": "application/x-ndjson"})
                rr.raise_for_status()
                errors += sum(1 for it in rr.json()["items"] if it["index"].get("error"))
            c.post(f"/{config.INDEX_NAME}/_refresh")
            count = c.get(f"/{config.INDEX_NAME}/_count").json()["count"]
            result[eng] = {"count": count, "errors": errors}
            log(f"[search] {eng}: 문서 {count}건, 오류 {errors}건")
    return result


def _filters(kinds: Iterable[str] | None, repo: str | None) -> list[dict]:
    f = []
    if kinds:
        f.append({"terms": {"kind": list(kinds)}})
    if repo:
        f.append({"term": {"repo": repo}})
    return f


def _bm25(c: httpx.Client, q: str, k: int, flt: list[dict]) -> list[str]:
    body = {"size": k, "_source": False, "query": {"bool": {
        "must": {"multi_match": {"query": q, "fields": ["name^4", "qname^2", "signature^2", "path", "doc", "body"]}},
        "filter": flt}}}
    r = c.post(f"/{config.INDEX_NAME}/_search", json=body)
    r.raise_for_status()
    return [h["_id"] for h in r.json()["hits"]["hits"]]


def _knn(c: httpx.Client, eng: str, vec: list[float], k: int, flt: list[dict]) -> list[str]:
    if eng == "es":
        knn = {"field": "embedding", "query_vector": vec, "k": k, "num_candidates": max(100, k * 5)}
        if flt:
            knn["filter"] = flt
        body = {"size": k, "_source": False, "knn": knn}
    else:
        inner = {"vector": vec, "k": k}
        if flt:
            inner["filter"] = {"bool": {"filter": flt}}
        body = {"size": k, "_source": False, "query": {"knn": {"embedding": inner}}}
    r = c.post(f"/{config.INDEX_NAME}/_search", json=body)
    r.raise_for_status()
    return [h["_id"] for h in r.json()["hits"]["hits"]]


def hybrid(query: str, k: int = 10, kinds: Iterable[str] | None = None, repo: str | None = None,
           engine: str = "both", rrf_k: int = 60) -> dict:
    """엔진별 BM25·kNN 결과 목록을 RRF(순위 역수 합)로 합친다. 한 엔진이 죽어도 나머지로 계속한다."""
    flt = _filters(kinds, repo)
    vec = models.embed([query], is_query=True)[0]
    lists: dict[str, list[str]] = {}
    errors: dict[str, str] = {}
    pool = max(k * 3, 30)
    for eng, url in ENGINES.items():
        if engine not in ("both", eng):
            continue
        try:
            with httpx.Client(base_url=url, timeout=30) as c:
                lists[f"{eng}:bm25"] = _bm25(c, query, pool, flt)
                lists[f"{eng}:knn"] = _knn(c, eng, vec, pool, flt)
        except Exception as e:  # noqa: BLE001 - 엔진 하나 장애는 결과에 기록만 한다
            errors[eng] = f"{type(e).__name__}: {e}"[:200]
    score: dict[str, float] = {}
    prov: dict[str, list[str]] = {}
    for name, ids in lists.items():
        for rank, did in enumerate(ids, 1):
            score[did] = score.get(did, 0.0) + 1.0 / (rrf_k + rank)
            prov.setdefault(did, []).append(f"{name}#{rank}")
    top = sorted(score, key=score.get, reverse=True)[:k]
    return {"hits": [{"id": int(d), "rrf": round(score[d], 5), "sources": prov[d]} for d in top],
            "engines": sorted({n.split(":")[0] for n in lists}), "errors": errors}
