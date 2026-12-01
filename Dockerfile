# syntax=docker/dockerfile:1

# 可在 docker compose build.args 覆盖：
#   GOLANG_IMAGE、GOPROXY、GOSUMDB、ALPINE_IMAGE、APK_MIRROR
# 国内服务器默认走 goproxy.cn；若 Docker Hub 拉不动，可把 GOLANG_IMAGE 换成
# docker.m.daocloud.io/library/golang:1.27-alpine 等镜像。
ARG GOLANG_IMAGE=golang:1.27-alpine
FROM ${GOLANG_IMAGE} AS build

ARG GOPROXY=https://goproxy.cn,direct
ARG GOSUMDB=sum.golang.org
ENV GOPROXY=${GOPROXY} \
    GOSUMDB=${GOSUMDB} \
    GOFLAGS=-mod=mod

WORKDIR /src
COPY go.mod go.sum ./
# BuildKit 缓存 Go module 下载，重复构建不再走网络。
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download
COPY . .
ARG VERSION=0.1.0-dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux go build -trimpath \
    -ldflags "-s -w \
      -X 'cc-team-go/internal/version.Version=${VERSION}' \
      -X 'cc-team-go/internal/version.Commit=${COMMIT}' \
      -X 'cc-team-go/internal/version.BuildDate=${BUILD_DATE}'" \
    -o /out/ ./cmd/...

ARG ALPINE_IMAGE=alpine:3.22
FROM ${ALPINE_IMAGE}
ARG APK_MIRROR=dl-cdn.alpinelinux.org
RUN if [ "${APK_MIRROR}" != "dl-cdn.alpinelinux.org" ]; then \
      sed -i "s#dl-cdn.alpinelinux.org#${APK_MIRROR}#g" /etc/apk/repositories; \
    fi \
 && addgroup -S cc && adduser -S -G cc cc \
 && apk add --no-cache ca-certificates tzdata
COPY --from=build /out/cc-team /out/gateway /out/admin /out/worker /out/review-worker /usr/local/bin/
# Frontend: run scripts/sync-web.sh before docker build (or mount at runtime).
COPY web/ /usr/share/cc-team/web/
RUN mkdir -p /var/lib/cc-team/blobs /etc/cc-team /usr/share/cc-team/web \
 && chown -R cc:cc /var/lib/cc-team
USER cc
WORKDIR /var/lib/cc-team
EXPOSE 6789
ENTRYPOINT ["/usr/local/bin/cc-team"]
