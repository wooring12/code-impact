# ci-app: 고친 코드를 빌드·기동하고 화면을 캡처하는 실행 스택 (JDK 25 + Node 22 + Playwright Chromium + psql + Go jobd)
# 허용된 이름의 작업만 받는 작업 실행기(codeimpact-jobd)가 유닉스 소켓으로 대기한다. docker.sock 없음.
ARG GO_VERSION=1.27
FROM golang:${GO_VERSION}-bookworm AS gobuild

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/

RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/codeimpact-jobd ./cmd/codeimpact-jobd

FROM node:22-bookworm-slim AS node

FROM eclipse-temurin:25-jdk
ARG AGENT_UID=1134
ARG AGENT_GID=1133
ENV DEBIAN_FRONTEND=noninteractive LANG=C.UTF-8 LC_ALL=C.UTF-8 PLAYWRIGHT_BROWSERS_PATH=/ms-playwright

RUN apt-get update \
 && apt-get install -y --no-install-recommends git postgresql-client curl ca-certificates procps fonts-noto-cjk \
 && rm -rf /var/lib/apt/lists/*

COPY --from=node /usr/local/bin/node /usr/local/bin/node
COPY --from=node /usr/local/lib/node_modules /usr/local/lib/node_modules
RUN ln -s /usr/local/lib/node_modules/npm/bin/npm-cli.js /usr/local/bin/npm \
 && ln -s /usr/local/lib/node_modules/npm/bin/npx-cli.js /usr/local/bin/npx \
 && npm install -g "playwright@^1.65.0" \
 && /usr/local/lib/node_modules/playwright/cli.js install --with-deps chromium-headless-shell \
 && npm cache clean --force && rm -rf /var/lib/apt/lists/* && chmod -R a+rX /ms-playwright

COPY --from=gobuild /out/codeimpact-jobd /usr/local/bin/codeimpact-jobd

RUN groupadd -g "${AGENT_GID}" build && useradd -m -u "${AGENT_UID}" -g "${AGENT_GID}" -s /bin/bash build \
 && git config --system --add safe.directory '*' && mkdir -p /opt/app
COPY image-app/shots.cjs /opt/app/shots.cjs

USER build
ENV HOME=/home/build GRADLE_USER_HOME=/cache/gradle npm_config_cache=/cache/npm
WORKDIR /workspace
ENTRYPOINT ["/usr/local/bin/codeimpact-jobd"]
