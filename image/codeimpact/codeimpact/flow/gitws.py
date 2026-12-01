"""작업본(/workspace/<저장소>) git 상태·diff·보관·초기화. 수정 여부의 유일한 근거."""
from __future__ import annotations

import os
import subprocess
import tarfile

from . import settings

ENV = {**os.environ, "GIT_OPTIONAL_LOCKS": "0", "LC_ALL": "C.UTF-8"}
KIND = {"M": "수정", "A": "신규", "D": "삭제", "R": "수정", "??": "신규", "T": "수정"}


def _git(repo: str, *args: str, check: bool = True) -> str:
    r = subprocess.run(["git", "-C", os.path.join(settings.WORKSPACE, repo), "-c", "core.quotepath=off", *args],
                       capture_output=True, text=True, env=ENV, timeout=120, errors="replace")
    if check and r.returncode != 0:
        raise RuntimeError(f"git {args[0]} ({repo}): {r.stderr.strip()[:300]}")
    return r.stdout


def head(repo: str) -> str:
    return _git(repo, "rev-parse", "--short", "HEAD").strip()


def status(repo: str) -> list[tuple[str, str]]:
    """[(경로, 수정·신규·삭제)] — 추적 안 되는 새 파일 포함, git 제외 파일(node_modules·build)은 빠진다."""
    out = []
    for line in _git(repo, "status", "--porcelain", "-uall").splitlines():
        if len(line) < 4:
            continue
        code, path = line[:2], line[3:]
        if " -> " in path:
            path = path.split(" -> ", 1)[1]
        path = path.strip('"')
        key = "??" if code == "??" else (code.strip()[:1] or "M")
        out.append((path, KIND.get(key, "수정")))
    return out


def all_status() -> list[tuple[str, str, str]]:
    return [(repo, path, kind) for repo in settings.REPOS for path, kind in status(repo)]


def diff(repo: str) -> str:
    """HEAD 대비 전체 변경(새 파일 포함)을 unified diff로 돌려준다."""
    parts = [_git(repo, "diff", "HEAD", "--no-color")]
    for path, kind in status(repo):
        if kind == "신규" and not _tracked(repo, path):
            r = subprocess.run(["git", "-C", os.path.join(settings.WORKSPACE, repo), "-c", "core.quotepath=off",
                                "diff", "--no-color", "--no-index", "--", "/dev/null", path],
                               capture_output=True, text=True, env=ENV, timeout=60, errors="replace")
            parts.append(r.stdout)
    return "".join(parts)


def _tracked(repo: str, path: str) -> bool:
    return bool(_git(repo, "ls-files", "--", path, check=False).strip())


def all_diff() -> dict[str, str]:
    return {repo: diff(repo) for repo in settings.REPOS}


def archive(dest_dir: str) -> dict:
    """초기화 전에 변경분을 보관한다: 저장소별 patch + 새 파일 묶음."""
    os.makedirs(dest_dir, exist_ok=True)
    info = {}
    for repo in settings.REPOS:
        st = status(repo)
        if not st:
            continue
        with open(os.path.join(dest_dir, f"{repo}.patch"), "w", encoding="utf-8") as f:
            f.write(diff(repo))
        new_files = [p for p, k in st if k == "신규" and not _tracked(repo, p)]
        if new_files:
            with tarfile.open(os.path.join(dest_dir, f"{repo}-new-files.tar.gz"), "w:gz") as tar:
                for p in new_files:
                    full = os.path.join(settings.WORKSPACE, repo, p)
                    if os.path.isfile(full):
                        tar.add(full, arcname=p)
        info[repo] = {"files": len(st), "new_files": len(new_files)}
    return info


def reset() -> None:
    """작업본을 HEAD로 되돌린다. git 제외 파일(node_modules·build·env.js)은 남긴다."""
    for repo in settings.REPOS:
        _git(repo, "reset", "--hard", "-q", "HEAD")
        _git(repo, "clean", "-fdq")


def clean() -> bool:
    return not all_status()
