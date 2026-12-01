#!/usr/bin/env python3
"""AI-Coder 흐름 화면 자동 시험 실행기.

요건을 차례로 넣고(분석 → 개발 → 실행 확인), 확인 결과로 판정한다.
- 실행 확인이 전부 통과하면 승인.
- 실패가 있으면 사람 시험자가 하듯 증상을 추가 프롬프트 1회로 알리고 재확인, 그래도 실패면 반려.
사용: [MODEL=모델ID] drive.py <묶음 이름> <요건 ID> [요건 ID ...]
결과: out/runs/<묶음>/<순번>-<요건 ID>.json, 진행 기록 out/runs/<묶음>/progress.log
"""
import json
import os
import sys
import time
import urllib.error
import urllib.request

BASE = os.environ.get("FLOW_URL", "http://127.0.0.1:18095")
ACTOR = "ai-tester"
HERE = os.path.dirname(os.path.abspath(__file__))
LIMIT = {"분석 중": 40 * 60, "개발 중": 60 * 60, "추가 수정 중": 40 * 60, "확인 대기": 5 * 60, "확인 중": 45 * 60}
MAX_EXTRA = int(os.environ.get("MAX_EXTRA", "1"))


def call(method: str, path: str, body: dict | None = None, tries: int = 6):
    data = json.dumps(body).encode() if body is not None else None
    for i in range(tries):
        req = urllib.request.Request(BASE + path, data=data, method=method,
                                     headers={"X-Forwarded-Preferred-Username": ACTOR, "Content-Type": "application/json"})
        try:
            with urllib.request.urlopen(req, timeout=180) as r:
                return r.status, json.loads(r.read().decode() or "{}")
        except urllib.error.HTTPError as e:
            text = e.read().decode("utf-8", "replace")
            if e.code in (502, 503, 504) and i < tries - 1:
                time.sleep(10)
                continue
            try:
                return e.code, json.loads(text)
            except ValueError:
                return e.code, {"detail": text[:300]}
        except Exception as e:  # noqa: BLE001 - 터널·재기동 중 끊김은 잠시 뒤 다시 시도
            if i == tries - 1:
                return 0, {"detail": f"{type(e).__name__}: {e}"}
            time.sleep(10)
    return 0, {"detail": "응답 없음"}


class Batch:
    def __init__(self, name: str):
        self.dir = os.path.join(HERE, "out", "runs", name)
        os.makedirs(self.dir, exist_ok=True)
        self.log_path = os.path.join(self.dir, "progress.log")

    def log(self, msg: str) -> None:
        line = f"{time.strftime('%m-%d %H:%M:%S')} {msg}"
        with open(self.log_path, "a", encoding="utf-8") as f:
            f.write(line + "\n")
        print(line, flush=True)


def last_round(checks: list[dict]) -> list[dict]:
    if not checks:
        return []
    top = max(c["round"] for c in checks)
    return [c for c in checks if c["round"] == top]


def wait_done(b: Batch, run_id: int) -> tuple[str, dict]:
    """'확인 완료'까지 기다린다. 개발 대기면 개발을 시작한다. 반환: (끝난 이유, 상태)"""
    phase, since, developed = None, time.time(), False
    while True:
        code, st = call("GET", f"/api/runs/{run_id}")
        if code != 200:
            b.log(f"  상태 조회 실패 {code} {st.get('detail')}")
            time.sleep(20)
            if time.time() - since > 15 * 60:
                return "조회 실패", {}
            continue
        run = st["run"]
        if run["phase"] != phase:
            phase, since = run["phase"], time.time()
            b.log(f"  #{run_id} 단계: {phase}")
        if run["status"] != "진행":
            return "종료됨", st
        if phase == "개발 대기" and not developed:
            code, res = call("POST", f"/api/runs/{run_id}/develop", {"extra": ""})
            developed = code == 200
            if not developed:
                b.log(f"  개발 시작 실패 {code} {res.get('detail')}")
                time.sleep(15)
        elif phase == "확인 완료" and not st["turn_running"]:
            return "확인 완료", st
        elif phase in LIMIT and time.time() - since > LIMIT[phase]:
            return f"시간 초과({phase})", st
        time.sleep(12)


def fail_text(checks: list[dict]) -> str:
    rows = []
    for c in checks:
        if c["status"] == "실패":
            rows.append(f"- {c['name']}: {(c.get('detail') or '').strip()[:500]}")
    return "\n".join(rows)


def run_one(b: Batch, seq: int, sid: str, scenarios: dict) -> dict:
    sc = scenarios[sid]
    out = {"scenario": sid, "title": sc["title"], "scope": sc["scope"], "started": time.strftime("%Y-%m-%d %H:%M:%S")}
    code, ov = call("GET", "/api/overview")
    if ov.get("active_run"):
        out["error"] = f"진행 중 실행 #{ov['active_run']} 있음"
        return out
    if ov.get("workspace_dirty"):
        code, res = call("POST", "/api/reset", {})
        b.log(f"  작업본 초기화 {code} {json.dumps(res, ensure_ascii=False)[:120]}")
    code, res = call("POST", "/api/runs", {"title": sc["title"], "requirement": sc["requirement"], "scenario_id": sid,
                                           "model": os.environ.get("MODEL") or None}, tries=1)
    if code != 200:
        out["error"] = f"실행 시작 실패 {code} {res.get('detail')}"
        return out
    run_id = out["run_id"] = res["id"]
    b.log(f"[{seq}] {sid} → 실행 #{run_id} 시작")
    extra = 0
    while True:
        why, st = wait_done(b, run_id)
        out["end_reason"] = why
        if why != "확인 완료":
            break
        checks = last_round(st["checks"])
        failed = [c for c in checks if c["status"] == "실패"]
        judged = [c for c in checks if c["name"].startswith(("화면 확인", "인수 확인"))]
        if not failed and judged:
            break
        if not failed and not judged:
            out["note"] = "판정 항목 없음(화면 확인·인수 확인 미실행)"
            break
        if extra >= MAX_EXTRA:
            break
        extra += 1
        text = ("실행 확인(시험)에서 아래 항목이 충족되지 않았다. 요건을 다시 읽고 원인을 찾아 고쳐라.\n" + fail_text(checks))[:2500]
        code, res = call("POST", f"/api/runs/{run_id}/prompt", {"text": text})
        b.log(f"  추가 프롬프트 {extra}회 전송 {code} {res.get('detail', '')}")
        if code != 200:
            out["error"] = f"추가 프롬프트 실패 {code}"
            break
        time.sleep(20)
    code, st = call("GET", f"/api/runs/{run_id}")
    checks = last_round(st.get("checks", []))
    failed = [c for c in checks if c["status"] == "실패"]
    judged = [c for c in checks if c["name"].startswith(("화면 확인", "인수 확인"))]
    if out["end_reason"] == "확인 완료" and not failed and judged:
        decision, note = "승인", f"자동 시험 판정: 실행 확인 전 항목 통과(판정 항목 {len(judged)}건), 추가 프롬프트 {extra}회"
    elif out["end_reason"].startswith("시간 초과") or out["end_reason"] == "조회 실패":
        decision, note = "중단", f"자동 시험 판정: {out['end_reason']}"
    else:
        names = ", ".join(c["name"] for c in failed)[:300]
        decision, note = "반려", f"자동 시험 판정: 실패 {len(failed)}건({names}), 추가 프롬프트 {extra}회"
    if st.get("run", {}).get("status") == "진행":
        if decision == "중단":
            call("POST", f"/api/runs/{run_id}/interrupt", {})
            time.sleep(5)
        code, res = call("POST", f"/api/runs/{run_id}/close", {"decision": decision, "note": note})
        b.log(f"  판정 {decision} {code} {res.get('detail', '')}")
    code, st = call("GET", f"/api/runs/{run_id}")
    sc_ = st.get("score", {})
    out.update(decision=st.get("run", {}).get("status"), note=note, extra_prompts=sc_.get("extra_prompts"),
               auto_retries=sc_.get("auto_retries"), complete=sc_.get("complete"),
               predicted=sc_.get("predicted"), final=sc_.get("final"), matched=sc_.get("matched"),
               missed=sc_.get("missed"), false_positive=sc_.get("false_positive"),
               model_seconds=sc_.get("model_seconds"), total_seconds=sc_.get("total_seconds"),
               steps=[(s["name"], s["state"], s["seconds"], s["rounds"]) for s in sc_.get("steps", [])],
               tokens=st.get("run", {}).get("tokens"), model=st.get("run", {}).get("manifest", {}).get("model"),
               turns=[(t["kind"], t["source"], round((t["duration_ms"] or 0) / 1000)) for t in st.get("turns", [])],
               checks=[(c["round"], c["name"], c["status"], (c.get("detail") or "")[:300]) for c in st.get("checks", [])],
               files=[(f["repo"], f["path"], f["predicted"], f["modified"]) for f in st.get("files", [])],
               ended=time.strftime("%Y-%m-%d %H:%M:%S"))
    return out


def main() -> None:
    name, ids = sys.argv[1], sys.argv[2:]
    b = Batch(name)
    code, ov = call("GET", "/api/overview")
    scenarios = {s["id"]: s for s in ov.get("scenarios", [])}
    missing = [i for i in ids if i not in scenarios]
    if missing:
        sys.exit(f"요건 ID 없음: {missing}")
    b.log(f"묶음 {name} 시작: {len(ids)}건")
    for sid in ids:
        seq = len([f for f in os.listdir(b.dir) if f.endswith(".json")]) + 1
        res = run_one(b, seq, sid, scenarios)
        with open(os.path.join(b.dir, f"{seq:02d}-{sid}.json"), "w", encoding="utf-8") as f:
            json.dump(res, f, ensure_ascii=False, indent=1)
        b.log(f"[{seq}] {sid} 끝: {res.get('decision') or res.get('error')} · 추가 {res.get('extra_prompts')} · 재시도 {res.get('auto_retries')} · "
              f"예측 {res.get('predicted')}/일치 {res.get('matched')}/누락 {res.get('missed')}/오탐 {res.get('false_positive')} · 모델 {res.get('model_seconds')}초")
        if res.get("error"):
            b.log("오류로 묶음 중단")
            sys.exit(2)
        time.sleep(5)
    b.log(f"묶음 {name} 끝")


if __name__ == "__main__":
    main()
