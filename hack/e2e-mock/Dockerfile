# Test double, build context is this directory: docker build -t topology-gateway-e2e-mock hack/e2e-mock
FROM --platform=$BUILDPLATFORM golang:1.27 AS build
WORKDIR /src
COPY *.go ./
ARG TARGETOS TARGETARCH
# Standard library only, so nothing is downloaded and the go.mod of the repository is not needed.
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w" -o /out/e2e-mock main.go enterprise.go

FROM gcr.io/distroless/static-debian12:nonroot
LABEL org.opencontainers.image.title="topology-gateway-e2e-mock" \
      org.opencontainers.image.description="Upstream, identity provider and Prometheus used by the end-to-end test" \
      org.opencontainers.image.source="https://github.com/TheUnixRoot/topology-gateway-operator" \
      org.opencontainers.image.licenses="MIT"
COPY --from=build /out/e2e-mock /e2e-mock
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/e2e-mock"]
