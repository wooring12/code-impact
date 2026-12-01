"""ci-agent의 tmux 서버(공유 소켓)를 통한 Codex 세션 제어.

tmux 서버는 ci-agent 안에서 돌기 때문에, 여기서 보낸 명령으로 생기는 프로세스(codex)도 ci-agent 안에서 실행된다.
"""
from __future__ import annotations

import re
import subprocess
import time

from . import settings

CODEX_CMD = "codex {args}; exec bash"
SAFE_ARGS = re.compile(r"^[\w .=:/@+-]*$")      # 모델 설정 파일(models.yaml)의 실행 인자에 허용하는 글자
READY_MARKS = ("Ask Codex", "for shortcuts")


def _tmux(*args: str, input_: str | None = None, check: bool = True) -> str:
    r = subprocess.run(["tmux", "-S", settings.TMUX_SOCK, *args], input=input_, capture_output=True, text=True, timeout=15)
    if check and r.returncode != 0:
        raise RuntimeError(f"tmux {' '.join(args[:2])}: {r.stderr.strip() or r.returncode}")
    return r.stdout


def alive() -> bool:
    try:
        return settings.TMUX_TARGET in _tmux("list-sessions", "-F", "#{session_name}").split()
    except Exception:  # noqa: BLE001
        return False


def screen(lines: int = 60) -> str:
    return _tmux("capture-pane", "-p", "-S", f"-{lines}", "-t", settings.TMUX_TARGET)


def ready(timeout: float = 60) -> bool:
    """Codex 입력 대기 화면이 뜰 때까지 기다린다."""
    end = time.time() + timeout
    while time.time() < end:
        try:
            s = screen(40)
            if any(m in s for m in READY_MARKS):
                return True
        except Exception:  # noqa: BLE001
            pass
        time.sleep(1)
    return False


def wait_mcp(timeout: float = 90) -> dict[str, bool]:
    """분석 도구(MCP 서버)가 전부 연결될 때까지 기다린다.

    Codex는 입력 대기 화면을 MCP 서버 준비(약 4초)보다 먼저 띄운다. 그 사이에 프롬프트를 보내면
    모델 요청에 MCP 도구가 빠져 에이전트가 셸 검색만으로 분석한다. `/mcp` 명령의 연결 표시로 확인한다.
    """
    want = settings.MCP_SERVERS
    state = {name: False for name in want}
    end, asked = time.time() + timeout, 0.0
    while time.time() < end:
        if time.time() - asked > 6:            # 준비 전에 물으면 'Loading MCP inventory'만 나오므로 다시 묻는다
            _tmux("send-keys", "-t", settings.TMUX_TARGET, "/mcp")
            time.sleep(0.4)
            _tmux("send-keys", "-t", settings.TMUX_TARGET, "Enter")
            asked = time.time()
        time.sleep(1)
        try:
            s = screen(200)
        except Exception:  # noqa: BLE001
            continue
        for name in want:
            if re.search(rf"{re.escape(name)}: connected \(\d+ tools?\)", s):
                state[name] = True
        if all(state.values()):
            break
    return state


def restart_codex(args: str = "") -> None:
    """Codex 창을 새 프로세스로 다시 띄운다(새 세션 ID). 세션·서버는 유지된다. args: 모델 선택용 Codex 실행 인자."""
    if not SAFE_ARGS.match(args):
        raise RuntimeError("모델 실행 인자에 허용되지 않는 글자")
    _tmux("respawn-window", "-k", "-t", settings.TMUX_TARGET, "-c", "/workspace", CODEX_CMD.format(args=args.strip()))
    if not ready():
        raise RuntimeError("Codex 입력 대기 화면 미확인")
    if settings.MCP_SERVERS:
        state = wait_mcp()
        missing = [name for name, ok in state.items() if not ok]
        if missing:
            raise RuntimeError(f"분석 도구(MCP) 연결 미확인: {', '.join(missing)}")
        time.sleep(1.5)                        # /mcp 출력이 끝난 뒤 입력창이 다시 받을 때까지


def send_prompt(text: str) -> None:
    """여러 줄 프롬프트를 붙여넣기(bracketed paste)로 넣고 전송한다."""
    _tmux("load-buffer", "-b", "ci-prompt", "-", input_=text)
    _tmux("paste-buffer", "-p", "-d", "-b", "ci-prompt", "-t", settings.TMUX_TARGET)
    time.sleep(0.6)
    _tmux("send-keys", "-t", settings.TMUX_TARGET, "Enter")


def interrupt() -> None:
    _tmux("send-keys", "-t", settings.TMUX_TARGET, "Escape")
