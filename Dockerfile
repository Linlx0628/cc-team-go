# syntax=docker/dockerfile:1

FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=0.1.0-dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath \
    -ldflags "-s -w \
      -X 'cc-team-go/internal/version.Version=${VERSION}' \
      -X 'cc-team-go/internal/version.Commit=${COMMIT}' \
      -X 'cc-team-go/internal/version.BuildDate=${BUILD_DATE}'" \
    -o /out/ ./cmd/...

FROM alpine:3.22
RUN addgroup -S cc && adduser -S -G cc cc \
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
