FROM golang:1.25-alpine AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ cmd/
COPY internal/ internal/
RUN CGO_ENABLED=0 go build -mod=readonly -trimpath -o /out/marzgo ./cmd/marzgo

FROM ghcr.io/xtls/xray-core:26.11.9 AS xray

FROM alpine:3.22
RUN apk add --no-cache ca-certificates
WORKDIR /app
COPY --from=xray /usr/local/bin/xray /usr/local/bin/xray
COPY --from=xray /usr/local/share/xray/ /usr/local/lib/xray/
COPY --from=builder /out/marzgo /usr/local/bin/marzgo
ENTRYPOINT ["/usr/local/bin/marzgo"]
