# Build stage — runs natively on BUILDPLATFORM and cross-compiles per
# TARGETARCH, so multi-arch builds never pay the emulation tax.
# golang:1.27 multi-arch index digest
FROM --platform=$BUILDPLATFORM golang:1.27@sha256:205c7636d74e0ffbe3d007162df7d74f859f5a8c8322dfb9f907977686c126cf AS builder
ARG TARGETOS
ARG TARGETARCH
WORKDIR /workspace
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -ldflags="-s -w" -o manager ./cmd && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -ldflags="-s -w" -o crddiff ./cmd/crddiff && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -ldflags="-s -w" -o agent-runtime ./cmd/agent-runtime && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -ldflags="-s -w" -o bundle-puller ./cmd/bundle-puller

# Bundle-puller image: the custom-agent adapter's init container. It fetches
# the digest-pinned artifact layers into the shared /bundle emptyDir, so the
# runtime never reaches the registry itself. Distroless non-root; all
# scratch space lives under the writable bundle mount (read-only rootfs).
# gcr.io/distroless/static:nonroot multi-arch index digest
FROM gcr.io/distroless/static:nonroot@sha256:aafe993665bf6200db38a02c11a9351e782a84b6a45e7f33b6695638c88e3931 AS bundle-puller
WORKDIR /
COPY --from=builder /workspace/bundle-puller .
USER 65532:65532
ENTRYPOINT ["/bundle-puller"]

# Agent-runtime image (design-operator.md §5.8): the A2A-contract runtime,
# distroless non-root (UID 65532), serving A2A on 8080. Same pinned base as
# the operator — verified distroless static.
# gcr.io/distroless/static:nonroot multi-arch index digest
FROM gcr.io/distroless/static:nonroot@sha256:aafe993665bf6200db38a02c11a9351e782a84b6a45e7f33b6695638c88e3931 AS agent-runtime
WORKDIR /
COPY --from=builder /workspace/agent-runtime .
EXPOSE 8080
USER 65532:65532
ENTRYPOINT ["/agent-runtime"]

# Final stage: operator (release.yml target) — distroless, non-root (§9.2)
# gcr.io/distroless/static:nonroot multi-arch index digest
FROM gcr.io/distroless/static:nonroot@sha256:aafe993665bf6200db38a02c11a9351e782a84b6a45e7f33b6695638c88e3931 AS operator
WORKDIR /
COPY --from=builder /workspace/manager .
# §9.5 pre-upgrade schema-diff gate; invoked by the chart's hook Job.
COPY --from=builder /workspace/crddiff .
USER 65532:65532
ENTRYPOINT ["/manager"]
