# 构建阶段
FROM golang:1.25-alpine AS build
WORKDIR /src

# 先拷依赖描述，利用层缓存
COPY go.mod ./
COPY go.sum* ./
RUN go mod download 2>/dev/null || true

COPY cmd ./cmd
COPY internal ./internal

ARG VERSION=dev
ARG COMMIT=none
ARG DATE=unknown
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.date=${DATE}" \
    -o /out/capy2api ./cmd/capy2api

# 运行阶段：只带二进制和证书
FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata && \
    adduser -D -u 10001 capy && \
    mkdir -p /data && chown capy:capy /data

COPY --from=build /out/capy2api /usr/local/bin/capy2api

USER capy
WORKDIR /data
ENV CAPY2API_DATA=/data \
    CAPY2API_LISTEN=0.0.0.0:7864

VOLUME ["/data"]
EXPOSE 7864

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
    CMD wget -qO- http://127.0.0.1:7864/healthz >/dev/null || exit 1

ENTRYPOINT ["capy2api"]
