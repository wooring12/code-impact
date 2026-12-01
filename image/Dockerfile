# code-impact 공용 이미지: Codex CLI(에이전트) + Go 분석 도구·MCP 서버·흐름 서버(codeimpact*)
# agent, indexer, flow 서비스가 같은 이미지를 쓴다.
ARG GO_VERSION=1.27
FROM golang:${GO_VERSION}-bookworm AS gobuild

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/

RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/codeimpact ./cmd/codeimpact \
 && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/codeimpact-search-mcp ./cmd/codeimpact-search-mcp \
 && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/codeimpact-callgraph-mcp ./cmd/codeimpact-callgraph-mcp \
 && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/codeimpact-impact-mcp ./cmd/codeimpact-impact-mcp \
 && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/codeimpact-llm-shim ./cmd/codeimpact-llm-shim \
 && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/codeimpact-flow ./cmd/codeimpact-flow

FROM node:22-bookworm-slim AS node

FROM debian:bookworm-slim
ARG CODEX_VERSION=0.167.0
ARG AGENT_UID=1134
ARG AGENT_GID=1133
ENV DEBIAN_FRONTEND=noninteractive LANG=C.UTF-8 LC_ALL=C.UTF-8 TERM=xterm-256color

RUN apt-get update \
 && apt-get install -y --no-install-recommends git tmux tini ripgrep curl ca-certificates less procps jq \
 && rm -rf /var/lib/apt/lists/*

COPY --from=node /usr/local/bin/node /usr/local/bin/node
COPY --from=node /usr/local/lib/node_modules /usr/local/lib/node_modules
RUN ln -s /usr/local/lib/node_modules/npm/bin/npm-cli.js /usr/local/bin/npm \
 && ln -s /usr/local/lib/node_modules/npm/bin/npx-cli.js /usr/local/bin/npx \
 && npm install -g "@openai/codex@${CODEX_VERSION}" \
 && npm cache clean --force

COPY --from=gobuild /out/codeimpact /out/codeimpact-search-mcp /out/codeimpact-callgraph-mcp /out/codeimpact-impact-mcp /out/codeimpact-llm-shim /out/codeimpact-flow /usr/local/bin/

# 흐름 화면 터미널용 xterm.js(정적 파일, 폐쇄망 대비 이미지에 포함)
RUN mkdir -p /opt/ci/vendor /tmp/xt && cd /tmp/xt \
 && npm pack --silent @xterm/xterm@5.5.0 @xterm/addon-fit@0.10.0 \
 && tar -xzf xterm-xterm-5.5.0.tgz && cp package/lib/xterm.js package/css/xterm.css /opt/ci/vendor/ && rm -rf package \
 && tar -xzf xterm-addon-fit-0.10.0.tgz && cp package/lib/addon-fit.js /opt/ci/vendor/ \
 && cd / && rm -rf /tmp/xt && npm cache clean --force

RUN groupadd -g "${AGENT_GID}" agent \
 && useradd -m -u "${AGENT_UID}" -g "${AGENT_GID}" -s /bin/bash agent \
 && git config --system --add safe.directory '*' \
 && mkdir -p /workspace /data /opt/ci /run/tmux && chown agent:agent /workspace /run/tmux

COPY image/entrypoint.sh /usr/local/bin/ci-entrypoint
COPY image/ci-attach /usr/local/bin/ci-attach
COPY image/codex-config.toml image/AGENTS.md image/tmux.conf image/qwen-models.json /opt/ci/
RUN chmod 755 /usr/local/bin/ci-entrypoint /usr/local/bin/ci-attach

USER agent
WORKDIR /workspace
ENTRYPOINT ["tini", "--", "ci-entrypoint"]
CMD ["agent"]
