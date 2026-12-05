# Build from the repo root: docker build -f hack/demo/mock/Dockerfile -t leash-mock-upstream:demo .
FROM golang:1.24 AS builder
WORKDIR /src
COPY hack/demo/mock/main.go hack/demo/mock/otlp.go ./
RUN CGO_ENABLED=0 go mod init mock && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /mock-upstream .

FROM gcr.io/distroless/static:nonroot
COPY --from=builder /mock-upstream /mock-upstream
USER 65532:65532
ENTRYPOINT ["/mock-upstream"]
