# syntax=docker/dockerfile:1.7

# ==================== Stage 1: 前端与内置官方插件 UI 构建 ====================
FROM --platform=$BUILDPLATFORM node:22-alpine AS web-builder
WORKDIR /src/web
COPY web/package.json web/pnpm-lock.yaml web/pnpm-workspace.yaml ./
RUN corepack enable && corepack prepare pnpm@10.28.2 --activate && pnpm install --frozen-lockfile
# 必须在 web pnpm build 之前复制全部官方插件 UI 源码，确保 tokens.css 中的
# @source "../../../plugins" 能扫描并生成全部官方插件独有 Tailwind utility class
# （官方插件通过插件商店远程分发，不再内置硬塞进 Docker 镜像）
WORKDIR /src
COPY web/ ./web/
COPY plugins/embyusermanager/ui ./plugins/embyusermanager/ui
COPY plugins/seedcleaner/ui ./plugins/seedcleaner/ui
COPY plugins/ranksubscribe/ui ./plugins/ranksubscribe/ui
COPY plugins/doubanrankplus/ui ./plugins/doubanrankplus/ui
COPY plugins/wechatforward/ui ./plugins/wechatforward/ui
COPY plugins/smartrename/ui ./plugins/smartrename/ui
COPY plugins/feishuwebhook/ui ./plugins/feishuwebhook/ui

# 构建主站前端并校验官方插件独有样式类已生成
RUN cd /src/web && pnpm build \
 && grep -Fq 'lg\:col-span-3' /src/web/dist/assets/*.css \
 && grep -Fq 'lg\:col-span-9' /src/web/dist/assets/*.css \
 && grep -Fq 'min-w-\[540px\]' /src/web/dist/assets/*.css

# ==================== Stage 2: 纯 Go 无 CGO 单静态二进制构建 ====================
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS go-builder
ARG TARGETOS=linux
ARG TARGETARCH=amd64
WORKDIR /src
COPY go.mod go.sum ./
COPY pkg/pluginsdk/go.mod pkg/pluginsdk/go.sum ./pkg/pluginsdk/
RUN go mod download
COPY . .
COPY --from=web-builder /src/web/dist ./web/dist

ARG VERSION=v2.0.0-go
ARG BUILD_SHA=docker
ARG BUILD_TIME=unknown
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath \
    -ldflags="-s -w -X 'github.com/4Nest/moviepilot-neo-go/internal/config.AppVersion=${VERSION}' -X 'github.com/4Nest/moviepilot-neo-go/internal/config.BuildSHA=${BUILD_SHA}' -X 'github.com/4Nest/moviepilot-neo-go/internal/config.BuildTime=${BUILD_TIME}'" \
    -o /out/mp-neo ./cmd/mp-neo

# ==================== Stage 3: 精简运行镜像 ====================
FROM alpine:3.21

RUN apk add --no-cache \
    ca-certificates \
    tzdata \
    mediainfo \
    ffmpeg \
    su-exec \
    shadow \
    && rm -rf /var/cache/apk/*

ENV TZ=Asia/Shanghai \
    PUID=0 \
    PGID=0 \
    UMASK=022 \
    HOST=0.0.0.0 \
    PORT=3000 \
    CONFIG_DIR=/config \
    GOMEMLIMIT=384MiB \
    GOGC=100

WORKDIR /app
COPY --from=go-builder /out/mp-neo /app/mp-neo

# 容器入口脚本：
# 1. 自动清理旧模板残留的无效 LD_PRELOAD（如 libjemalloc.so）；
# 2. 兼容 MP_NEO_PORT / NGINX_PORT / PORT 端口配置；
# 3. 准备配置/插件/日志目录（官方插件改由插件商店独立下载安装，不再随主镜像强行覆写）；
# 4. 轻量 PUID/PGID 权限修正与 PID 1 信号直传。
RUN cat <<'EOF' > /entrypoint.sh && chmod +x /entrypoint.sh
#!/bin/sh
set -e

if [ -n "${LD_PRELOAD:-}" ] && [ ! -f "${LD_PRELOAD}" ]; then
    unset LD_PRELOAD
fi

if [ -n "${MP_NEO_PORT:-}" ]; then
    export PORT="${MP_NEO_PORT}"
elif [ -n "${NGINX_PORT:-}" ]; then
    export PORT="${NGINX_PORT}"
elif [ -z "${PORT:-}" ]; then
    export PORT="3000"
fi

umask "${UMASK:-022}"
CFG_DIR="${CONFIG_DIR:-/config}"
mkdir -p "${CFG_DIR}/plugins" "${CFG_DIR}/logs"

if [ "${PUID:-0}" != "0" ] || [ "${PGID:-0}" != "0" ]; then
    GROUP_NAME="mpneo"
    USER_NAME="mpneo"
    if ! getent group "${PGID}" >/dev/null 2>&1; then
        addgroup -g "${PGID}" "${GROUP_NAME}"
    else
        GROUP_NAME="$(getent group "${PGID}" | cut -d: -f1)"
    fi
    if ! getent passwd "${PUID}" >/dev/null 2>&1; then
        adduser -D -H -u "${PUID}" -G "${GROUP_NAME}" "${USER_NAME}"
    else
        USER_NAME="$(getent passwd "${PUID}" | cut -d: -f1)"
    fi
    chown "${PUID}:${PGID}" "${CFG_DIR}" "${CFG_DIR}/plugins" "${CFG_DIR}/logs" 2>/dev/null || true
    exec su-exec "${PUID}:${PGID}" /app/mp-neo "$@"
fi

exec /app/mp-neo "$@"
EOF

EXPOSE 3000
VOLUME ["/config"]

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD sh -c 'P="${MP_NEO_PORT:-${NGINX_PORT:-${PORT:-3000}}}"; wget -qO- "http://127.0.0.1:${P}/healthz" >/dev/null 2>&1' || exit 1

ENTRYPOINT ["/entrypoint.sh"]
