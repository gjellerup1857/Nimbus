# syntax=docker/dockerfile:1

# ==========================================
# 階段 1：編譯純標準函式庫零依賴靜態 Binary
# ==========================================
FROM golang:alpine AS builder
WORKDIR /src

COPY go.mod main.go ./

RUN CGO_ENABLED=0 GOOS=linux go build \
    -trimpath \
    -ldflags="-s -w" \
    -o /out/redirect .

# ==========================================
# 階段 2：極致輕量 scratch 執行環境 (< 8MB)
# ==========================================
FROM scratch

USER 65532:65532

COPY --from=builder /out/redirect /redirect

ENV PORT=8080
EXPOSE 8080

ENTRYPOINT ["/redirect"]
