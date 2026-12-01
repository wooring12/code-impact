"""환경 변수와 분석 범위(scope.yaml) 설정."""
from __future__ import annotations

import fnmatch
import os
import subprocess
from dataclasses import dataclass, field

import yaml


def _env(name: str, default: str) -> str:
    return os.environ.get(name, default)


DATA_DIR = _env("CI_DATA_DIR", "/data")
DB_PATH = os.path.join(DATA_DIR, "graph.db")
SRC_ROOT = _env("CI_SRC_ROOT", "/src")
SCOPE_FILE = _env("CI_SCOPE", "/etc/codeimpact/scope.yaml")

ES_URL = _env("CI_ES_URL", "http://elasticsearch:9200")
OS_URL = _env("CI_OS_URL", "http://opensearch:9200")
INDEX_NAME = _env("CI_INDEX", "code_symbols")

EMBED_URL = _env("CI_EMBED_URL", "http://ao-embed:8000/v1")
EMBED_MODEL = _env("CI_EMBED_MODEL", "Qwen3-Embedding-0.6B")
EMBED_DIM = int(_env("CI_EMBED_DIM", "1024"))
RERANK_URL = _env("CI_RERANK_URL", "http://ao-rerank:8000")
RERANK_MODEL = _env("CI_RERANK_MODEL", "bge-reranker-v2-m3")

ONTOLOGY_URL = _env("CI_ONTOLOGY_URL", "http://ao-backend:3001")


@dataclass
class RepoScope:
    name: str
    lang: str
    include: list[str]
    exclude: list[str] = field(default_factory=list)
    tests: list[str] = field(default_factory=list)
    since: str = "2025-01-01"

    @property
    def root(self) -> str:
        return os.path.join(SRC_ROOT, self.name)

    @property
    def ext(self) -> tuple[str, ...]:
        return (".java",) if self.lang == "java" else (".ts",)

    def _match(self, rel: str, pats: list[str]) -> bool:
        return any(fnmatch.fnmatch(rel, p) for p in pats)

    def tracked_files(self) -> list[str]:
        out = subprocess.run(["git", "-C", self.root, "ls-files"], capture_output=True, text=True, check=True)
        return [f for f in out.stdout.splitlines() if f.endswith(self.ext)]

    def source_files(self) -> list[str]:
        return [f for f in self.tracked_files()
                if self._match(f, self.include) and not self._match(f, self.exclude) and not self.is_test(f)]

    def is_test(self, rel: str) -> bool:
        return self._match(rel, self.tests) or rel.endswith(".spec.ts") or "/src/test/" in rel

    def test_files(self) -> list[str]:
        return [f for f in self.tracked_files() if self._match(f, self.tests)]


@dataclass
class Scope:
    repos: list[RepoScope]
    ontology_db: str = "fineract_kr"

    def repo(self, name: str) -> RepoScope | None:
        return next((r for r in self.repos if r.name == name), None)


def load_scope(path: str = SCOPE_FILE) -> Scope:
    with open(path, encoding="utf-8") as f:
        raw = yaml.safe_load(f)
    repos = [RepoScope(name=k, **v) for k, v in raw["repos"].items()]
    return Scope(repos=repos, ontology_db=raw.get("ontology", {}).get("database", "fineract_kr"))
