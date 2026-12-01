"""git 이력 기반 정보: 동시 변경(co-change), 커밋 diff, 파일 이력."""
from __future__ import annotations

import itertools
import subprocess
from collections import Counter

from .graph import Graph


def git(root: str, *args: str) -> str:
    return subprocess.run(["git", "-C", root, *args], capture_output=True, text=True, check=True).stdout


def build_cochange(g: Graph, repo: str, root: str, since: str, scope_files: set[str],
                   max_files: int = 40, min_pairs: int = 2) -> dict:
    out = git(root, "log", f"--since={since}", "--no-merges", "--name-only", "--format=@@%H")
    commits: list[list[str]] = []
    for block in out.split("@@")[1:]:
        files = [f for f in block.splitlines()[1:] if f in scope_files]
        if files:
            commits.append(files)
    file_n: Counter = Counter()
    pair_n: Counter = Counter()
    skipped = 0
    for files in commits:
        file_n.update(set(files))
        if len(files) > max_files:
            skipped += 1
            continue
        for a, b in itertools.combinations(sorted(set(files)), 2):
            pair_n[(a, b)] += 1
    g.db.executemany("INSERT OR REPLACE INTO file_stats(repo,path,commits) VALUES(?,?,?)",
                     [(repo, f, n) for f, n in file_n.items()])
    rows = []
    for (a, b), n in pair_n.items():
        if n >= min_pairs:
            rows += [(repo, a, b, n), (repo, b, a, n)]
    g.db.executemany("INSERT OR REPLACE INTO cochange(repo,a,b,n) VALUES(?,?,?,?)", rows)
    return {"commits": len(commits), "pairs": len(rows) // 2, "skipped_large_commits": skipped}


def commit_diff(root: str, sha: str) -> str:
    return git(root, "show", "--format=", "--unified=0", "--no-color", sha)


def log(root: str, path: str, n: int = 10) -> list[dict]:
    out = git(root, "log", f"-n{n}", "--format=%h%x09%cs%x09%an%x09%s", "--", path)
    return [dict(zip(("sha", "date", "author", "subject"), line.split("\t", 3))) for line in out.splitlines() if line]
