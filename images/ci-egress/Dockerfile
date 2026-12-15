FROM --platform=$BUILDPLATFORM golang:1.25 AS builder

ARG TARGETARCH

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ci-egress ./cmd/ci-egress
COPY internal/egress ./internal/egress
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/ci-egress ./cmd/ci-egress

FROM alpine:3.24
RUN apk add --no-cache ca-certificates
COPY --from=builder /out/ci-egress /usr/local/bin/ci-egress
USER 65532:65532
EXPOSE 3128 5000
ENTRYPOINT ["/usr/local/bin/ci-egress"]
