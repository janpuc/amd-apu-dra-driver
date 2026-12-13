# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM golang:1.27-bookworm AS go-builder
ARG TARGETOS
ARG TARGETARCH

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY cmd/ cmd/
COPY pkg/ pkg/

RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/amd-apu-dra-node ./cmd/amd-apu-dra-node
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/amd-apu-dra-controller ./cmd/amd-apu-dra-controller
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/amd-apu-dra-mux ./cmd/amd-apu-dra-mux

FROM debian:bookworm-slim AS vk-builder
RUN apt-get update -qq \
    && apt-get install -y -qq --no-install-recommends gcc libc6-dev libvulkan-dev make \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /src/layer-vk
COPY layer-vk/ ./
RUN make test && strip --strip-unneeded libvk_amd_apu_dra.so

FROM gcr.io/distroless/static-debian12:latest
LABEL org.opencontainers.image.source="https://github.com/janpuc/amd-apu-dra-driver"
LABEL org.opencontainers.image.description="Unified-memory AMD APU Kubernetes DRA driver, demand-coupled RAM webhook, Vulkan quota layer, and on-demand mux"
LABEL org.opencontainers.image.licenses="Apache-2.0"

COPY --from=go-builder /out/amd-apu-dra-node /usr/local/bin/amd-apu-dra-node
COPY --from=go-builder /out/amd-apu-dra-controller /usr/local/bin/amd-apu-dra-controller
COPY --from=go-builder /out/amd-apu-dra-mux /usr/local/bin/amd-apu-dra-mux
COPY --from=vk-builder /src/layer-vk/libvk_amd_apu_dra.so /opt/amd-apu-dra/vulkan/libvk_amd_apu_dra.so
COPY --from=vk-builder /src/layer-vk/VkLayer_amd_apu_dra.json /opt/amd-apu-dra/vulkan/VkLayer_amd_apu_dra.json

ENTRYPOINT ["/usr/local/bin/amd-apu-dra-node"]
