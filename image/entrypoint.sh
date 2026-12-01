#!/usr/bin/env bash
# agent 모드: 작업용 복제본 준비 -> Codex 설정 배치 -> tmux 세션(codex)에서 Codex 실행 -> 컨테이너 유지
# 그 외: 받은 명령 그대로 실행 (예: codeimpact index)
set -euo pipefail
mode="${1:-agent}"

if [ "$mode" = "agent" ]; then
  mkdir -p "$HOME/.codex"
  cp /opt/ci/codex-config.toml "$HOME/.codex/config.toml"
  cp /opt/ci/AGENTS.md "$HOME/.codex/AGENTS.md"
  cp /opt/ci/qwen-models.json "$HOME/.codex/qwen-models.json"
  cp /opt/ci/tmux.conf "$HOME/.tmux.conf"

  # /src 는 읽기 전용 원본. 에이전트 수정은 /workspace 의 복제본(--shared, 객체 공유)에서만 한다.
  for r in /src/*/; do
    n="$(basename "$r")"
    [ -d "/workspace/$n/.git" ] || git clone -q --shared "$r" "/workspace/$n"
  done
  # Codex -> SGLang 중계기(namespace 도구 펼침). 127.0.0.1 전용
  pgrep -f codeimpact-llm-shim >/dev/null || (codeimpact-llm-shim >/tmp/llm-shim.log 2>&1 &)
  # tmux 서버는 공유 소켓으로 띄운다(흐름 화면 ci-flow가 같은 소켓으로 화면 표시·프롬프트 전송)
  SOCK="${CI_TMUX_SOCK:-/run/tmux/codex.sock}"
  if ! tmux -S "$SOCK" has-session -t codex 2>/dev/null; then
    rm -f "$SOCK"
    tmux -S "$SOCK" -f "$HOME/.tmux.conf" new-session -d -s codex -x 140 -y 40 -c /workspace "codex; exec bash"
    chmod 600 "$SOCK"
  fi
  exec sleep infinity
fi
exec "$@"
