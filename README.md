<div align="center">

# code-impact

**하이브리드 코드 검색 · 정적 콜그래프 확장 · 3종 MCP 서버 · 7단계 AI-Coder 검증 흐름을 통합한 코드 변경 영향도 분석 플랫폼**

[![Go Version](https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![Python](https://img.shields.io/badge/Python-3.11%2B-3776AB?logo=python&logoColor=white)](./image/codeimpact/pyproject.toml)
[![Docker Compose](https://img.shields.io/badge/Docker-Compose%20Stack-2496ED?logo=docker&logoColor=white)](./compose.yaml)
[![Search](https://img.shields.io/badge/Search-Elasticsearch%20%2B%20OpenSearch%20RRF-005571?logo=elasticsearch&logoColor=white)](#services--mcp-tools)
[![MCP](https://img.shields.io/badge/MCP-3%20Go%20Servers-6741d9?logo=anthropic&logoColor=white)](#services--mcp-tools)
[![Playwright](https://img.shields.io/badge/Verify-Playwright%20Before%2FAfter-2EAD33?logo=playwright&logoColor=white)](#7-step-ai-coder-flow)

<br/>

<p>
  <a href="#quick-start">
    <img src="https://img.shields.io/badge/Quick%20Start-Container%20Stack-1f6feb?style=for-the-badge&logo=rocket&logoColor=white" alt="Quick Start"/>
  </a>
  <a href="#architecture">
    <img src="https://img.shields.io/badge/Architecture-System%20Map-8957e5?style=for-the-badge&logo=diagramsdotnet&logoColor=white" alt="Architecture"/>
  </a>
  <a href="#services--mcp-tools">
    <img src="https://img.shields.io/badge/MCP%20%26%20Flow-7--Step%20Verify-238636?style=for-the-badge&logo=docker&logoColor=white" alt="Services and Flow"/>
  </a>
</p>

[Demo](#demo) · [Tech Stack](#tech-stack) · [Architecture](#architecture) · [Key Features](#key-features) · [Installation](#download--installation) · [Quick Start](#quick-start) · [Services & MCP](#services--mcp-tools) · [Project Structure](#project-structure) · [References](#references--inspirations)

</div>

---

## Demo

<div align="center">
  <img src="./docs/demo.gif" alt="code-impact CLI & Flow Demo" width="100%"/>
</div>

`code-impact`는 Java 백엔드(Fineract)와 TypeScript/Angular 프런트엔드(Mifos web-app)를 대상으로 **소스 색인(AST + REST/HTTP 매칭 + SQLite 콜그래프) → 하이브리드 RRF 검색(Elasticsearch + OpenSearch) → MCP 도구 연동(Codex CLI) → 전/후(Before/After) 자동 빌드·DB 초기화·Playwright 화면 검증**까지 한 번에 연결하는 컨테이너 기반 영향도 분석·검증 환경입니다.

---

## Tech Stack

<div align="center">

![Go](https://img.shields.io/badge/Go%201.27-00ADD8?style=for-the-badge&logo=go&logoColor=white)
![Python](https://img.shields.io/badge/Python%203.11%2B-3776AB?style=for-the-badge&logo=python&logoColor=white)
![Docker](https://img.shields.io/badge/Docker%20Compose-2496ED?style=for-the-badge&logo=docker&logoColor=white)
![Elasticsearch](https://img.shields.io/badge/Elasticsearch%209.5-005571?style=for-the-badge&logo=elasticsearch&logoColor=white)
![OpenSearch](https://img.shields.io/badge/OpenSearch%203.9-005EB8?style=for-the-badge&logo=opensearch&logoColor=white)
![SQLite](https://img.shields.io/badge/SQLite%20(modernc)-003B57?style=for-the-badge&logo=sqlite&logoColor=white)
![PostgreSQL](https://img.shields.io/badge/PostgreSQL%2016-4169E1?style=for-the-badge&logo=postgresql&logoColor=white)
![Playwright](https://img.shields.io/badge/Playwright%20Chromium-2EAD33?style=for-the-badge&logo=playwright&logoColor=white)
![tmux](https://img.shields.io/badge/tmux%20%2B%20xterm.js-1BB91F?style=for-the-badge&logo=tmux&logoColor=white)

</div>

---

## Architecture

<div align="center">
  <img src="./docs/architecture.svg" alt="code-impact Excalidraw Architecture Diagram" width="100%"/>
</div>

> **보안·격리 경계**: `ci-agent`·`ci-flow`는 `read_only: true`, `cap_drop: [ALL]`, `no-new-privileges:true`로 동작하며, `ci-app`은 `docker.sock` 없이 유닉스 소켓(`./run/app/jobd.sock`, `./run/app/preview.sock`)으로만 허용된 빌드·DB 초기화·캡처 작업을 수신합니다.

---

## Key Features

| 영역 | 구현 상세 |
| :--- | :--- |
| **이중 검색 + RRF 결합** | Elasticsearch(9.5.5)와 OpenSearch(3.9.0)에 동일 심볼 문서를 색인하고 BM25 키워드 + 벡터(`Qwen3-Embedding-0.6B`) 결과를 RRF(Reciprocal Rank Fusion)로 병합하며, 질의 시 `bge-reranker-v2-m3` 재정렬 점수를 30% 반영합니다. |
| **순수 Go 정적 콜그래프** | Java/TypeScript 소스를 추출해 SQLite(`graph.db`)에 `calls`, `dispatches`, `exposes`, `http_calls`, `reads_table`/`writes_table`/`maps_table`, `routes_to`/`resolves`/`renders` 등 15종 이상의 방향성 간선을 구축하고, 깊이(`10`)·점수(`0.25`)·허브(`>25` 호출자 시 상위 `12`개) 규칙으로 가지치기합니다. |
| **Codex MCP 3종 + LLM Shim** | `codeimpact-search-mcp`, `codeimpact-callgraph-mcp`, `codeimpact-impact-mcp` 바이너리가 Codex CLI(tmux PTY)에 근거 심볼·호출 경로·동시 변경·관련 테스트·온톨로지 테이블 정보를 제공하며, `codeimpact-llm-shim`(`127.0.0.1:18000`)이 namespace 도구를 펼치고 첫 응답 지연 시 자동 재시도합니다. |
| **7단계 AI-Coder 흐름 화면** | `ci-flow`(`codeimpact-flow`)가 `SR 요건 → 영향도 분석 → 개발 → 실행 확인 → 추가 수정 → 재확인 → 완료` 전 과정을 SSE/WebSocket(`xterm.js`)과 SQLite(`flow.db`)로 추적하며, `#work`~`#history` 9개 뷰를 제공합니다. |
| **전/후(Before/After) 자동 검증** | `ci-app`(`codeimpact-jobd`)이 변경 영역만 선별 빌드(`ng build`, `bootJar`)한 뒤 `fineract_seed` 템플릿 DB 복제본으로 기동하고, Playwright(`shots.cjs`) 화면 캡처·문구 단언과 API/DB 인수 확인(`config/scenarios.yaml`)을 수행합니다. |
| **자동 시나리오 평가기** | `tools/drive.py`가 `/api/runs` API를 호출해 분석·개발·검증·재요청 루프를 자동 구동하고, 완성도(추가 프롬프트 0회 승인 비율)·영향도 정확도·처리 시간·토큰 사용량을 JSON으로 기록합니다. |

---

## Download & Installation

> 현재 GitHub Releases에 사전 빌드 아티팩트는 게시되어 있지 않으므로 소스 클론 후 Docker Compose 또는 Go 1.27+ 도구체인으로 빌드해 실행합니다.

### 1. 저장소 클론 및 컨테이너 스택 빌드

```bash
git clone https://github.com/wooring12/code-impact.git
cd code-impact

# .env 구성 후 전체 서비스 빌드 및 기동 (ci-agent, ci-flow, ci-app, ci-app-db, ES, OS)
docker compose up -d --build

# 초기 AST · 콜그래프 · 검색 색인 실행 (소스/범위 변경 시 재실행)
docker compose run --rm indexer
```

> 대상 Java 백엔드(Fineract) 빌드에 Git 태그가 필요한 환경에서는 저장소 준비 후 `git fetch upstream tag 1.16.1 --no-tags`로 태그를 먼저 가져옵니다.

### 2. Go 바이너리 단독 빌드 및 테스트

```bash
# Go 1.27+ 환경에서 7종 바이너리 빌드
go build -trimpath -o ./bin/codeimpact ./cmd/codeimpact
go build -trimpath -o ./bin/codeimpact-search-mcp ./cmd/codeimpact-search-mcp
go build -trimpath -o ./bin/codeimpact-callgraph-mcp ./cmd/codeimpact-callgraph-mcp
go build -trimpath -o ./bin/codeimpact-impact-mcp ./cmd/codeimpact-impact-mcp
go build -trimpath -o ./bin/codeimpact-llm-shim ./cmd/codeimpact-llm-shim
go build -trimpath -o ./bin/codeimpact-flow ./cmd/codeimpact-flow
go build -trimpath -o ./bin/codeimpact-jobd ./cmd/codeimpact-jobd

# 단위 테스트 실행
go test ./...
```

---

## Quick Start

### 1. CLI 영향도 분석 · 검색 · 평가

```bash
# 심볼 기준 영향도 조회
docker compose run --rm --no-deps indexer codeimpact impact --symbol 'SavingsAccount#approveApplication'

# 자연어 질의 기준 영향도 조회
docker compose run --rm --no-deps indexer codeimpact impact --query '예금 승인일 검증 변경 (savings approveApplication approvedOnDate)'

# 커밋 diff 기준 영향도 조회 및 통계/하이브리드 검색
docker compose run --rm --no-deps indexer codeimpact impact --commit <sha> --repo fineract
docker compose run --rm --no-deps indexer codeimpact search -k 10 --engine both "approveApplication"
docker compose run --rm --no-deps indexer codeimpact stats

# 최근 커밋 대상 정량 평가
docker compose run --rm --no-deps indexer codeimpact eval -n 40 --since 2025-01-01
```

### 2. Codex 에이전트 접속 및 자동 시험 실행

```bash
# 에이전트 Codex tmux 세션 접속 (분리: Ctrl-b d)
docker exec -it ci-agent ci-attach

# 자동 시나리오 시험기 실행 (분석 -> 개발 -> 실행 확인 -> 자동 판정)
MODEL=deepseek python3 tools/drive.py smoke-batch deposit-limit close-reason-required
```

### 3. DB 시드 및 기준 스택 유지보수

```bash
# 전용 PostgreSQL 시드(fineract_seed) 재생성
./image-app/restore-db.sh

# 원본 커밋 기준 '전(Before)' 스택 재생성
curl -s --unix-socket run/flow/flow.sock -X POST \
  -H 'X-Forwarded-Preferred-Username: <admin-user>' \
  http://localhost/api/stack/prepare

# flow / app 서비스 개별 재기동
docker compose restart flow app
```

---

## Services & MCP Tools

### 컨테이너 서비스 구성 (`compose.yaml`)

| 서비스 | 컨테이너 / 소켓 | 역할 |
| :--- | :--- | :--- |
| `elasticsearch` / `opensearch` | `ci-elasticsearch` (`9.5.5`), `ci-opensearch` (`3.9.0`) | 동일 심볼 이중 색인 및 BM25 + 벡터 하이브리드(RRF) 검색 (`127.0.0.1:19200`, `:19201`) |
| `indexer` | 일회성 (`profiles: ["tools"]`) | 소스 추출 → SQLite 그래프(`graph.db`) → 동시 변경 분석 → 테스트 연결 → ES/OS 색인 |
| `agent` | `ci-agent` (`run/tmux/codex.sock`) | Codex CLI(tmux) + Go MCP 서버 3종 + LLM 중계기(`127.0.0.1:18000`) |
| `flow` | `ci-flow` (`run/flow/flow.sock`) | Go 흐름 화면 UI·API·SSE·`xterm.js` 웹 터미널, 실행 이력 DB(`data/flow/flow.db`) |
| `app` | `ci-app` (`run/app/jobd.sock`, `preview.sock`) | `codeimpact-jobd` — `ng build`/`bootJar`, DB 초기화, Playwright 캡처, 전/후 미리보기 프록시 |
| `app-db` | `ci-app-db` (`postgres:16-alpine`) | 실행마다 `fineract_seed` 템플릿을 `fineract_default`로 복제하는 전용 PostgreSQL |

### MCP 서버 및 제공 도구

| MCP 서버 | 제공 도구 | 주요 기능 |
| :--- | :--- | :--- |
| `code-search` | `search_code`, `get_symbol` | 하이브리드 RRF 검색(ES + OS) 및 심볼 시그니처·본문 조회 |
| `callgraph` | `callers`, `callees`, `neighbors`, `path_between` | 방향성 콜그래프 탐색 및 두 심볼 간 최단 연결 경로 추적 |
| `impact` | `impact_of`, `cochange`, `related_tests`, `git_log`, `ontology_table`, `ontology_find_tables` | 가중치 기반 영향도 확산, Git 동시 변경 이력, 관련 테스트, 온톨로지 테이블 메타데이터 조회 |

### 7-Step AI-Coder Flow

1. **SR 요건**: `config/scenarios.yaml` 또는 사용자 요건 입력, 모델(`config/models.yaml`: `qwen`, `deepseek`) 선택
2. **영향도 분석**: 파일 수정 없이 1턴 분석 및 `수정 대상 파일` 목록 출력(`CI_FLOW_ANALYSIS_RETRY` 자동 보완)
3. **AI 에이전트 개발**: MCP 서버 연결 확인(`wait_mcp`) 후 최대 2턴 코드 수정
4. **실행 확인**: 변경 영역 선별 빌드 → DB 초기화 → `shots.cjs` 전/후 캡처 → 비공개 `screens`·`checks` 인수 확인
5. **추가 수정**: 사용자 추가 프롬프트 기반 보완 수정(자동 재시도와 별도 집계)
6. **재확인**: 재빌드 및 전/후 화면·API·DB 재검증
7. **작업 완료**: 승인 · 반려 · 중단 판정 및 이력(`run`, `run_turn`, `run_step`, `run_file`, `run_check`, `run_shot`) 보관

### 주요 설정 및 환경 변수

| 변수 / 설정 파일 | 설명 |
| :--- | :--- |
| `ADMIN_USERS` | 흐름 화면 변경, 웹 터미널 입력, 미리보기 데이터 변경을 허용할 관리자 목록 |
| `CI_GATEWAY_URL`, `CI_GATEWAY_API_KEY`, `CI_GATEWAY_FIRST_TIMEOUT` | 외부 LLM 게이트웨이 엔드포인트, API 키, 첫 응답 대기 시간(초) |
| `CI_LLM_UPSTREAMS`, `CI_LLM_FIRST_TIMEOUTS`, `CI_LLM_FIRST_TRIES` | `codeimpact-llm-shim` 업스트림 매핑(`gw=...`), 지연 한도, 최대 재시도 횟수(기본 `4`) |
| `CI_FLOW_ANALYSIS_RETRY`, `CI_MCP_SERVERS` | 분석 목록 누락 시 자동 보완 횟수(기본 `1`), 실행 전 확인할 MCP 서버 목록 |
| `config/models.yaml`, `config/scenarios.yaml` | 모델 선택지(`qwen`, `deepseek`) 및 비공개 인수 확인 시나리오(`screens`, `checks`) |

---

## Project Structure

```text
code-impact/
├── cmd/
│   ├── codeimpact/                 # CLI 진입점 (index, stats, search, impact, eval)
│   ├── codeimpact-search-mcp/      # code-search MCP 서버
│   ├── codeimpact-callgraph-mcp/   # callgraph MCP 서버
│   ├── codeimpact-impact-mcp/      # impact MCP 서버
│   ├── codeimpact-llm-shim/        # Responses API namespace 펼침 및 재시도 프록시
│   ├── codeimpact-flow/            # AI-Coder 흐름 화면 Web/SSE/WS 서버
│   └── codeimpact-jobd/            # 빌드·DB 초기화·Playwright·미리보기 데몬
├── internal/
│   ├── config/                     # CI_* 환경변수 및 scope.yaml 로더
│   ├── extract/                    # 순수 Go Java/TypeScript 어휘·구문 및 HTTP 매칭 추출기
│   ├── flow/                       # 7단계 엔진, SQLite store, 검증기, embedded static UI, tmux/pty
│   ├── gitinfo/                    # Git log, diff, 동시 변경(co-change) 분석
│   ├── graph/                      # SQLite(modernc.org/sqlite) 심볼/간선 저장소
│   ├── impact/                     # 가중치 그래프 확장, 가지치기, eval 평가기
│   ├── indexer/                    # 전체 색인 파이프라인 (추출 -> 그래프 -> 테스트 -> 검색)
│   ├── jobd/                       # Gradle/Angular 빌드, lock 재시도, before/after 프록시
│   ├── llmshim/                    # 업스트림 라우팅 및 SSE 첫 응답 재시도 프록시
│   ├── mcp/                        # JSON-RPC stdio MCP 서버 및 도구 핸들러
│   ├── models/                     # 임베딩(Qwen3-Embedding) 및 재정렬(bge-reranker) 클라이언트
│   ├── ontology/                   # ao-backend 읽기 전용 테이블 메타데이터 클라이언트
│   └── search/                     # Elasticsearch + OpenSearch 하이브리드 RRF 검색
├── config/                         # models.yaml, scenarios.yaml
├── image/                          # 에이전트 Dockerfile, entrypoint.sh, ci-attach, Python 참조 구현(tree-sitter)
├── image-app/                      # 실행 스택 Dockerfile, shots.cjs(Playwright), restore-db.sh
├── tools/                          # drive.py (자동 시험 실행기)
├── docs/                           # architecture.svg, demo.gif
├── compose.yaml                    # 전체 컨테이너 오케스트레이션 정의
└── go.mod / go.sum                 # Go 1.27.4 모듈 명세
```

---

## References & Inspirations

| 분류 | 레퍼런스 | 반영된 핵심 설계 |
| :--- | :--- | :--- |
| **MCP Protocol** | [Model Context Protocol (MCP)](https://modelcontextprotocol.io/) | stdio 기반 `code-search`, `callgraph`, `impact` 도구 서버 분리 및 Codex CLI 연동 |
| **Hybrid Search & RRF** | [Elasticsearch](https://www.elastic.co/docs) · [OpenSearch](https://opensearch.org/docs/latest/) · [RRF (Cormack et al., 2009)](https://plg.uwaterloo.ca/~gvcormac/cormacksigir09-rrf.pdf) | 키워드(BM25) + 밀집 벡터 검색 결과를 RRF(`k=60`)로 결합 및 재정렬 반영 |
| **Zero-CGO Storage** | [modernc.org/sqlite](https://pkg.go.dev/modernc.org/sqlite) | `CGO_ENABLED=0` 정적 Go 바이너리 내장 콜그래프(`graph.db`) 및 흐름 이력(`flow.db`) 저장 |
| **Browser Verification** | [Playwright](https://playwright.dev/) | Before/After 스택 동시 기동 후 headless Chromium 화면 캡처 및 DOM/API 인수 단언 |
| **Terminal Streaming** | [xterm.js](https://xtermjs.org/) · [creack/pty](https://github.com/creack/pty) · [gorilla/websocket](https://github.com/gorilla/websocket) | 공유 tmux 소켓 기반 Codex 세션 웹 미러링 및 제어 |
| **Static Parsing & Agent** | [tree-sitter](https://tree-sitter.github.io/tree-sitter/) · [OpenAI Codex CLI](https://github.com/openai/codex) | 다중 언어 AST 추출 구조 및 TTY 기반 자율 에이전트 분석·구현 루프 |

---

## License

별도의 `LICENSE` 파일이 저장소에 포함되어 있지 않습니다. 사용 및 배포 조건은 저장소 소유자(`wooring12`)의 안내를 확인하세요.
