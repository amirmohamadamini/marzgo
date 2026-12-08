# Cross-compile natively; only the final stage runs under emulation for other platforms.
FROM --platform=$BUILDPLATFORM golang:1.26.12-alpine AS builder
ARG TARGETOS TARGETARCH
# Release version reported by `marzgo -version` and the startup log.
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ cmd/
COPY internal/ internal/
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -mod=readonly -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/marzgo ./cmd/marzgo

FROM ghcr.io/xtls/xray-core:26.6.27 AS xray

FROM alpine:3.22
RUN apk add --no-cache ca-certificates \
    && addgroup -g 10001 marzgo \
    && adduser -D -H -u 10001 -G marzgo marzgo
WORKDIR /app
COPY --from=xray /usr/local/bin/xray /usr/local/bin/xray
COPY --from=xray /usr/local/share/xray/ /usr/local/lib/xray/
COPY --from=builder /out/marzgo /usr/local/bin/marzgo
# Docker's bounding set alone does not grant capabilities to a non-root process.
RUN apk add --no-cache --virtual .cap-tools libcap-utils \
    && setcap cap_net_bind_service=ep /usr/local/bin/marzgo \
       cap_net_bind_service=ep /usr/local/bin/xray \
    && apk del .cap-tools
USER 10001:10001
ENTRYPOINT ["/usr/local/bin/marzgo"]
