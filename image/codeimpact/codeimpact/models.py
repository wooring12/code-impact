"""A100에 떠 있는 임베딩(ao-embed)·재정렬(ao-rerank) 모델 클라이언트."""
from __future__ import annotations

import httpx

from . import config

QUERY_INSTRUCT = "Instruct: Given a description of a code change or a question about a codebase, retrieve the relevant source code\nQuery: "


def embed(texts: list[str], is_query: bool = False, batch: int = 32) -> list[list[float]]:
    out: list[list[float]] = []
    with httpx.Client(timeout=120) as c:
        for i in range(0, len(texts), batch):
            chunk = [(QUERY_INSTRUCT + x if is_query else x)[:6000] or " " for x in texts[i:i + batch]]
            r = c.post(f"{config.EMBED_URL}/embeddings", json={"model": config.EMBED_MODEL, "input": chunk})
            r.raise_for_status()
            data = sorted(r.json()["data"], key=lambda d: d["index"])
            out.extend(d["embedding"] for d in data)
    return out


def rerank(query: str, docs: list[str]) -> list[float]:
    """문서별 관련도(0~1). 실패 시 예외를 올린다."""
    if not docs:
        return []
    with httpx.Client(timeout=120) as c:
        r = c.post(f"{config.RERANK_URL}/v1/rerank",
                   json={"model": config.RERANK_MODEL, "query": query, "documents": [d[:3000] for d in docs]})
        r.raise_for_status()
        scores = [0.0] * len(docs)
        for item in r.json()["results"]:
            scores[item["index"]] = float(item["relevance_score"])
        return scores
