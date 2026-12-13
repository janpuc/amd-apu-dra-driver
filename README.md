# amd-apu-dra-driver

Unified-memory Kubernetes Dynamic Resource Allocation (DRA) driver, demand-coupled RAM accounting webhook, Vulkan GTT quota layer, and on-demand HTTP lease proxy for AMD APUs.

> **Hardware Scope Notice (Read First)**
> This project was built and tested exclusively on a 3-node AMD Ryzen 5 PRO 3400GE cluster (Picasso Vega iGPU `0x1002:0x15d8`, 11 compute units, VCN 1.0 media engine, 256 MiB VRAM, 2048 MiB GTT via `amdgpu.gttsize=2048`, 16 GB host RAM) running Talos Linux `6.18.65-talos` and Kubernetes `1.37.3`. Other AMD APUs, discrete AMD GPUs, and non-Talos Linux distributions are untested and best-effort. Non-AMD GPUs are out of scope.

## Why This Exists

Stock Kubernetes DRA GPU drivers treat integrated AMD APUs like exclusive discrete GPUs:

1. One small pod (for example an embedding model using 667 MiB GTT or an idle VAAPI media server using 45 MiB GTT) locks 100% of the APU.
2. Capacity reporting often uses half of host RAM instead of real `amdgpu` sysfs GTT and VRAM limits, and ignores separate GFX compute and VCN media engines.
3. Kernel `amdgpu` GTT pages live outside pod memory cgroups. Reserving static RAM via `kubelet` `systemReserved` wastes host RAM on idle nodes, while leaving it unreserved allows CPU pods and GTT allocations to overcommit into OOMs or Vulkan `ErrorDeviceLost`.

`amd-apu-dra-driver` solves all three without a custom kernel or static RAM carve-outs.

## Core Design

- **Zero static node RAM carve-out**: Nodes without active GPU pods keep 100% of host RAM for CPU workloads.
- **Engine-aware consumable DRA sharing**: Uses Kubernetes 1.37 `DRAConsumableCapacity` (`allowMultipleAllocations: true` and `requestPolicy`) to share `gttMemory`, `vramMemory`, `computeUnits`, and `vcnSessions` across co-located pods.
- **Demand-coupled scheduling**: A scoped `MutatingAdmissionWebhook` adds a GPU pod's claimed `gttMemory` to its scheduling `requests.memory` while keeping `limits.memory` sized for host RSS.
- **Dynamic RAM and PSI gating**: `amd-apu-dra-node` reads `/proc/meminfo` (`MemAvailable`) and `/proc/pressure/memory` (`PSI`), shrinking advertised `gttMemory` or applying a `NoSchedule` `DeviceTaint` when host RAM is tight.
- **Per-pod Vulkan GTT quota and queue priority**: `libvk_amd_apu_dra.so` is injected via CDI into compute pods to cap reported Vulkan memory heaps and `VK_EXT_memory_budget`, reject allocations over the pod's DRA `gttMemory` slice with `VK_ERROR_OUT_OF_DEVICE_MEMORY`, and clamp Vulkan queue priority by tier.
- **Per-pod `fdinfo` telemetry**: Deduplicates `/proc/<pid>/fdinfo/*` by `(drm-pdev, drm-client-id)` and exports Prometheus metrics (`amd_apu_dra_pod_*`) plus `DRAResourceClaimDeviceStatus`.
- **Kernel `dmem` ready**: Auto-detects `dmem` in `/sys/fs/cgroup/cgroup.controllers` and writes `dmem.max` and `dmem.low` automatically when running on a kernel with `CONFIG_CGROUP_DMEM=y`.

## Components

| Binary or Library | Role |
|---|---|
| `cmd/amd-apu-dra-node` | DRA kubelet plugin DaemonSet, stateless `/run/cdi` writer, `DRADeviceBindingConditions` verifier, `fdinfo` and PSI telemetry exporter, optional `dmem` cgroup backend |
| `cmd/amd-apu-dra-controller` | Scoped `MutatingAdmissionWebhook` for demand-coupled RAM accounting, priority arbiter (`realtime` > `interactive` > `batch`), and GTT lease API |
| `layer-vk/libvk_amd_apu_dra.so` | C11 Vulkan implicit layer (`VK_LAYER_AMD_APU_DRA`) injected via CDI for hard per-pod GTT caps and queue priority clamping |
| `cmd/amd-apu-dra-mux` | Optional on-demand HTTP lease and wake proxy for bursty AI backends |

## Quickstart (Helm OCI)

Requires Kubernetes 1.37+ with DRA enabled (`DRAConsumableCapacity`, `DRADeviceBindingConditions`, `DRAResourceClaimDeviceStatus`, `DRADeviceTaints`) and `cert-manager` (or a pre-created TLS secret for the webhook).

```bash
helm upgrade --install amd-apu-dra-driver \
  oci://ghcr.io/janpuc/charts/amd-apu-dra-driver \
  --version 0.1.0 \
  --namespace kube-system \
  --set node.serviceMonitor.enabled=true \
  --set controller.serviceMonitor.enabled=true
```

## Example Consumable Claims

### Vulkan AI Compute Pod (Embedding or Reranker)

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: embed-apu
  namespace: ai
  annotations:
    apu.amd.com/priority: interactive
spec:
  spec:
    devices:
      requests:
        - name: gpu
          exactly:
            deviceClassName: apu.amd.com
            capacity:
              requests:
                gttMemory: 896Mi
                vramMemory: 96Mi
                computeUnits: "5"
                vcnSessions: "0"
```

With host `requests.memory: 320Mi` and `limits.memory: 3Gi`, the webhook rewrites scheduling `requests.memory` to `1216Mi` (`320Mi + 896Mi`) while keeping `limits.memory: 3Gi` and stamping tracking annotations (`apu.amd.com/gtt-coupled: "true"`).

### VAAPI Media Transcode Pod

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: media-apu
  namespace: media
  annotations:
    apu.amd.com/priority: realtime
spec:
  spec:
    devices:
      requests:
        - name: gpu
          exactly:
            deviceClassName: apu.amd.com
            capacity:
              requests:
                gttMemory: 128Mi
                vramMemory: 128Mi
                computeUnits: "0"
                vcnSessions: "4"
```

Because `computeUnits` is `0`, `amd-apu-dra-node` skips Vulkan layer injection for VAAPI-only pods and allows AI compute pods and media transcoding to share the same physical APU concurrently.

## Documentation

- [Architecture](docs/architecture.md)
- [Tested Hardware Matrix](docs/hardware-tested.md)

## License

Apache 2.0. See [LICENSE](LICENSE).
