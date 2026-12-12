FROM golang:1.25 AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ci-gate ./cmd/ci-gate
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/ci-gate ./cmd/ci-gate

FROM alpine:3.24
RUN apk add --no-cache ca-certificates git docker-cli \
    && addgroup -g 65532 -S ci-api \
    && adduser -u 65532 -S -G ci-api -H -s /sbin/nologin ci-gate \
    && mkdir -p /run/gate /var/lib/ci-gate \
    && chown 65532:65532 /run/gate /var/lib/ci-gate
COPY --from=builder /out/ci-gate /usr/local/bin/ci-gate
USER 65532:65532
EXPOSE 47291
ENTRYPOINT ["/usr/local/bin/ci-gate"]
CMD ["daemon"]
