#syntax=docker/dockerfile:1.2
FROM golang:1.27 AS builder
WORKDIR /usr/src/app
ADD . .
RUN --mount=type=cache,id=gomod,target=/go/pkg/mod \
    --mount=type=cache,id=gobuild,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -o hcloud-fip-k8s .

# Ships CA certificates and runs as a non-root user.
FROM gcr.io/distroless/static:nonroot
COPY --from=builder /usr/src/app/hcloud-fip-k8s /bin/
ENTRYPOINT ["/bin/hcloud-fip-k8s"]
