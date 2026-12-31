# syntax=docker/dockerfile:1
#
# Multi-stage build: compile a static Go binary and ship it on scratch.
# The final image contains only the binary (~6 MB) and CA certificates.
#
# Override the builder image when needed, e.g. for a registry mirror:
#   docker build --build-arg GO_IMAGE=mirror.example.com/library/golang:1.23-alpine -t rtp2httpd-auth-gateway .
ARG GO_IMAGE=golang:1.23-alpine

FROM ${GO_IMAGE} AS builder
WORKDIR /src

RUN apk add --no-cache ca-certificates

COPY go.mod ./
COPY *.go ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/rtp2httpd-auth-gateway .

FROM scratch
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /out/rtp2httpd-auth-gateway /rtp2httpd-auth-gateway

# Run as a non-root user (uid/gid 1000) so mounted secret files stay private.
USER 1000:1000
EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
  CMD ["/rtp2httpd-auth-gateway", "--healthcheck"]

ENTRYPOINT ["/rtp2httpd-auth-gateway"]
