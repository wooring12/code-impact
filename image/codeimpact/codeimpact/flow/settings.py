"""흐름 화면 환경 설정."""
from __future__ import annotations

import os


def _env(name: str, default: str) -> str:
    return os.environ.get(name, default)


DATA_DIR = _env("CI_FLOW_DATA", "/flowdata")
DB_PATH = os.path.join(DATA_DIR, "flow.db")
ARTIFACTS = os.path.join(DATA_DIR, "artifacts")          # 실행별 패치·캡처·로그 (ci-app과 공유)
LISTEN_SOCK = _env("CI_FLOW_SOCK", "/run/flow/flow.sock")
TMUX_SOCK = _env("CI_TMUX_SOCK", "/run/tmux/codex.sock")
TMUX_TARGET = _env("CI_TMUX_TARGET", "codex")
WORKSPACE = _env("CI_WORKSPACE", "/workspace")
SESSIONS_DIR = _env("CI_SESSIONS", "/sessions")           # ci-agent ~/.codex/sessions (읽기 전용)
AGENTS_MD = _env("CI_AGENTS_MD", "/opt/ci/AGENTS.md")
SCENARIOS = _env("CI_SCENARIOS", "/etc/codeimpact/scenarios.yaml")
JOBD_SOCK = _env("CI_JOBD_SOCK", "/run/app/jobd.sock")
MODELS = _env("CI_MODELS", "/etc/codeimpact/models.yaml")           # 실행에 쓸 모델 후보(Codex 실행 인자)
PREVIEW_SOCK = _env("CI_PREVIEW_SOCK", "/run/app/preview.sock")   # ci-app 화면 미리보기(웹앱·백엔드 API)
ADMIN_USERS = {u.strip() for u in _env("ADMIN_USERS", "").split(",") if u.strip()}
REPOS = ("web-app", "fineract")
POLL_SECONDS = float(_env("CI_FLOW_POLL", "1.5"))
MAX_AUTO_RETRY = int(_env("CI_FLOW_AUTO_RETRY", "2"))
MAX_ANALYSIS_RETRY = int(_env("CI_FLOW_ANALYSIS_RETRY", "1"))   # 분석 답변에 대상 파일 목록이 없을 때 자동 보완 요청 횟수
# 프롬프트 전송 전에 연결을 확인할 분석 도구(MCP 서버) 이름. 비우면 확인하지 않는다.
MCP_SERVERS = [u.strip() for u in _env("CI_MCP_SERVERS", "code-search,callgraph,impact").split(",") if u.strip()]
