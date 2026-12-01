"""브라우저 터미널(xterm.js) ↔ pty ↔ 공유 tmux 소켓. 입력은 관리자만 허용한다."""
from __future__ import annotations

import asyncio
import fcntl
import json
import os
import pty
import signal
import struct
import termios

from starlette.websockets import WebSocket, WebSocketDisconnect

from . import settings


def _set_size(fd: int, cols: int, rows: int) -> None:
    fcntl.ioctl(fd, termios.TIOCSWINSZ, struct.pack("HHHH", max(rows, 5), max(cols, 20), 0, 0))


async def serve(ws: WebSocket, writable: bool) -> None:
    await ws.accept()
    args = ["tmux", "-S", settings.TMUX_SOCK, "attach", "-t", settings.TMUX_TARGET]
    if not writable:
        args.append("-r")
    pid, fd = pty.fork()
    if pid == 0:
        os.environ["TERM"] = "xterm-256color"
        os.execvp(args[0], args)
    loop = asyncio.get_running_loop()
    queue: asyncio.Queue[bytes | None] = asyncio.Queue()

    def on_readable() -> None:
        try:
            data = os.read(fd, 65536)
        except OSError:
            data = b""
        queue.put_nowait(data or None)
        if not data:
            loop.remove_reader(fd)

    loop.add_reader(fd, on_readable)

    async def pump() -> None:
        while True:
            data = await queue.get()
            if data is None:
                await ws.close()
                return
            await ws.send_bytes(data)

    task = asyncio.create_task(pump())
    try:
        while True:
            msg = json.loads(await ws.receive_text())
            if msg.get("type") == "resize":
                _set_size(fd, int(msg.get("cols", 120)), int(msg.get("rows", 30)))
            elif msg.get("type") == "input" and writable:
                os.write(fd, str(msg.get("data", "")).encode())
    except (WebSocketDisconnect, RuntimeError, ValueError):
        pass
    finally:
        task.cancel()
        try:
            loop.remove_reader(fd)
        except Exception:  # noqa: BLE001
            pass
        try:
            os.kill(pid, signal.SIGHUP)
            os.close(fd)
            os.waitpid(pid, 0)
        except OSError:
            pass
