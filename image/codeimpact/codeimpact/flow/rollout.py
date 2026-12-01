"""Codex 세션 기록(rollout JSONL) 추적.

- 실행은 프롬프트 첫 줄의 표식([AI-Coder 실행 #N …])으로 세션 파일에 묶는다(가장 최근 파일을 쓰지 않는다).
- 파일 수정은 기록에 구조화돼 남지 않으므로(모델이 셸로 씀) 여기서는 판단하지 않는다 → gitws가 담당.
"""
from __future__ import annotations

import glob
import json
import os
import re

from . import settings

PATH_RE = re.compile(r"(?:/workspace/|/src/)?((?:web-app|fineract)/[\w./@$+-]+\.(?:java|ts|html|scss|css|xml|json|sql|properties|yml|yaml|md))")


def marker(run_id: int) -> str:
    return f"[AI-Coder 실행 #{run_id}"


def find_session(run_id: int, since_epoch: float) -> str | None:
    """표식이 든 사용자 메시지를 가진 세션 파일을 찾는다."""
    mark = marker(run_id)
    files = [f for f in glob.glob(os.path.join(settings.SESSIONS_DIR, "**", "rollout-*.jsonl"), recursive=True)
             if os.path.getmtime(f) >= since_epoch - 5]
    for f in sorted(files, key=os.path.getmtime, reverse=True):
        try:
            with open(f, encoding="utf-8", errors="replace") as fh:
                for line in fh:
                    if mark in line and '"UserMessage"' in line:
                        return f
        except OSError:
            continue
    return None


def session_meta(path: str) -> dict:
    try:
        with open(path, encoding="utf-8", errors="replace") as fh:
            d = json.loads(fh.readline())
        p = d.get("payload", {})
        return {"session_id": p.get("id"), "cli_version": p.get("cli_version"), "originator": p.get("originator"),
                "model_provider": p.get("model_provider"), "cwd": p.get("cwd")}
    except Exception:  # noqa: BLE001
        return {}


def read_new(path: str, pos: int) -> tuple[list[dict], int]:
    """pos 이후의 완결된 줄만 읽는다."""
    out = []
    with open(path, "rb") as fh:
        fh.seek(pos)
        while True:
            line = fh.readline()
            if not line or not line.endswith(b"\n"):
                break
            pos = fh.tell()
            try:
                out.append(json.loads(line))
            except ValueError:
                continue
    return out, pos


def _text(content) -> str:
    if isinstance(content, str):
        return content
    if isinstance(content, list):
        return "".join(c.get("text", "") for c in content if isinstance(c, dict))
    return ""


def _collect_qnames(obj, out: list[str], limit: int = 80) -> None:
    if len(out) >= limit:
        return
    if isinstance(obj, dict):
        q = obj.get("qname")
        if isinstance(q, str):
            out.append(q)
        for v in obj.values():
            _collect_qnames(v, out, limit)
    elif isinstance(obj, list):
        for v in obj:
            _collect_qnames(v, out, limit)


def normalize(d: dict) -> dict | None:
    """세션 기록 한 줄 → 화면용 이벤트. 관심 없는 줄은 None."""
    p = d.get("payload") if isinstance(d.get("payload"), dict) else {}
    ts, typ, ptype = d.get("timestamp"), d.get("type"), p.get("type")
    base = {"ts": ts, "ordinal": d.get("ordinal")}
    if typ == "event_msg" and ptype == "task_started":
        return {**base, "kind": "turn_start", "turn_id": p.get("turn_id")}
    if typ == "event_msg" and ptype == "task_complete":
        return {**base, "kind": "turn_end", "turn_id": p.get("turn_id"), "answer": p.get("last_agent_message") or "",
                "duration_ms": p.get("duration_ms")}
    if typ == "event_msg" and ptype == "token_count":
        tot = (p.get("info") or {}).get("total_token_usage") or {}
        return {**base, "kind": "tokens", "input": tot.get("input_tokens", 0), "output": tot.get("output_tokens", 0),
                "cached": tot.get("cached_input_tokens", 0)}
    if typ == "event_msg" and ptype == "item_completed":
        item = p.get("item") or {}
        it = item.get("type")
        if it == "UserMessage":
            return {**base, "kind": "user", "text": _text(item.get("content"))}
        if it == "AgentMessage":
            text = _text(item.get("content")).strip()
            return {**base, "kind": "agent", "text": text} if text else None
        if it == "Reasoning":
            text = " ".join(item.get("summary_text") or []).strip()
            return {**base, "kind": "reasoning", "text": text[:600]} if text else None
        if it == "McpToolCall":
            qnames: list[str] = []
            res = item.get("result") or {}
            for c in res.get("content") or []:
                try:
                    _collect_qnames(json.loads(c.get("text", "")), qnames)
                except (ValueError, AttributeError):
                    pass
            return {**base, "kind": "mcp", "server": item.get("server"), "tool": item.get("tool"),
                    "args": item.get("arguments"), "status": item.get("status"), "qnames": qnames}
        if it == "CommandExecution":
            cmd = item.get("command") or []
            text = cmd[-1] if isinstance(cmd, list) and cmd else str(cmd)
            paths = sorted({m.group(1) for m in PATH_RE.finditer(text)})
            return {**base, "kind": "shell", "cmd": text[:500], "paths": paths[:20],
                    "exit": item.get("exit_code"), "status": item.get("status")}
    return None


FILES_HEAD = re.compile(r"수정\s*대상\s*파일")
FILE_LINE = re.compile(r"[-*•\d.)\s]*[`\[(]*\s*(web-app|fineract)\s*[:/]\s*([\w./@$+-]+\.[A-Za-z0-9]+)[`\])]*\s*(?:[-–—:(\[]\s*)?(신규|수정|삭제|new|modify|create)?",
                       re.I)


def parse_target_files(answer: str) -> list[tuple[str, str, str]]:
    """분석 턴 답변 끝의 '수정 대상 파일' 목록을 [(저장소, 경로, 수정·신규)]로 뽑는다."""
    m = None
    for m in FILES_HEAD.finditer(answer or ""):
        pass
    if m is None:
        return []
    seen, out = set(), []
    for line in answer[m.end():].splitlines():
        fm = FILE_LINE.match(line.strip())
        if not fm:
            continue
        repo, path = fm.group(1).lower(), fm.group(2).lstrip("/")
        if path.startswith(repo + "/"):
            path = path[len(repo) + 1:]
        kind = (fm.group(3) or "수정").lower()
        kind = "신규" if kind in ("신규", "new", "create") else ("삭제" if kind == "삭제" else "수정")
        if (repo, path) not in seen:
            seen.add((repo, path))
            out.append((repo, path, kind))
    return out
