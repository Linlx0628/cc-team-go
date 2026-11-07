# syntax=docker/dockerfile:1

FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
ARG VERSION=0.1.0-dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath \
    -ldflags "-X 'cc-team-go/internal/version.Version=${VERSION}' \
              -X 'cc-team-go/internal/version.Commit=${COMMIT}' \
              -X 'cc-team-go/internal/version.BuildDate=${BUILD_DATE}'" \
    -o /out/cc-team ./cmd/cc-team

FROM alpine:3.22
RUN addgroup -S cc && adduser -S -G cc cc
RUN apk add --no-cache ca-certificates tzdata
COPY --from=build /out/cc-team /usr/local/bin/cc-team
USER cc
WORKDIR /var/lib/cc-team
EXPOSE 6789
ENTRYPOINT ["/usr/local/bin/cc-team"]
