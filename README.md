# amd-apu-dra-driver

Kubernetes Dynamic Resource Allocation (DRA) driver for sharing integrated AMD APUs across multiple pods without static host RAM carve-outs.

> **Tested hardware scope**
> Built and tested exclusively on a 3-node AMD Ryzen 5 PRO 3400GE cluster (Picasso Vega iGPU `0x1002:0x15d8`, 11 compute units, VCN 1.0 media engine, 256 MiB VRAM, 2048 MiB GTT via `amdgpu.gttsize=2048`, 16 GB host RAM) running Talos Linux `6.18.65-talos` and Kubernetes `1.37.3`. Other AMD APUs, discrete AMD GPUs, and non-Talos distributions are untested and best-effort. Non-AMD GPUs are out of scope.

## Problem

Whole-device GPU plugins do not fit integrated AMD APUs:

1. A single small pod (an embedding server using ~670 MiB GTT or an idle VAAPI media server using ~45 MiB GTT) locks the entire APU.
2. Reporting half of host RAM ignores real `amdgpu` sysfs GTT and VRAM limits and treats GFX compute and VCN media engines as one resource.
3. Kernel `amdgpu` GTT pages sit outside pod memory cgroups. Static `kubelet` `systemReserved` carve-outs waste RAM on idle nodes, while leaving GTT unaccounted lets CPU pods and GPU allocations overcommit into OOMs or Vulkan `ErrorDeviceLost`.

## How it works

The chart deploys two workloads and one CDI-injected Vulkan library, plus an optional on-demand HTTP proxy:

- **`amd-apu-dra-node`** (`DaemonSet`): Reads real GTT, VRAM, and KFD compute unit counts from sysfs and publishes one `ResourceSlice` per node with `allowMultipleAllocations: true` across `gttMemory`, `vramMemory`, `computeUnits`, and `vcnSessions`. Shrinks advertised `gttMemory` or applies a `NoSchedule` `DeviceTaint` when host `MemAvailable` or memory PSI tightens. Verifies device health via `DRADeviceBindingConditions`, writes per-claim `/run/cdi` specs, exports per-pod `fdinfo` Prometheus metrics, and writes cgroup `dmem.max` limits when `CONFIG_CGROUP_DMEM` is present in the kernel.
- **`amd-apu-dra-controller`** (`Deployment`): Runs a `MutatingAdmissionWebhook` (`failurePolicy: Ignore`, excluding `kube-system`) that adds a GPU pod's claimed `gttMemory` onto its scheduling `requests.memory` while leaving `limits.memory` sized for host RSS. Nodes with no GPU pods lose `0 MiB` of RAM. Also runs a priority arbiter (`realtime` > `interactive` > `batch`) and GTT lease API.
- **`libvk_amd_apu_dra.so`** (`layer-vk`): Vulkan implicit layer bind-mounted via CDI into compute pods (`computeUnits > 0`). Caps reported Vulkan memory heaps and `VK_EXT_memory_budget` to the pod's `gttMemory` claim, returns `VK_ERROR_OUT_OF_DEVICE_MEMORY` from `vkAllocateMemory` before a pod can exceed its slice, and clamps Vulkan queue priority by tier.
- **`amd-apu-dra-mux`** (optional): HTTP reverse proxy for bursty AI backends that sleep at `0 MiB` GTT when idle, acquiring and releasing GTT leases on demand.

## Requirements

- Kubernetes `1.37+` with `DRAConsumableCapacity`, `DRADeviceBindingConditions`, `DRAResourceClaimDeviceStatus`, and `DRADeviceTaints` enabled (on by default in `1.37`).
- `containerd` with dynamic CDI enabled in `/run/cdi` and `amdgpu` kernel module loaded.
- `cert-manager` for webhook TLS certificates, or an existing TLS secret referenced via `controller.webhook.tlsSecretName` and `controller.webhook.caBundle`.
- No `kubelet` `systemReserved` carve-out or custom kernel required.

## Install

```bash
helm upgrade --install amd-apu-dra-driver \
  oci://ghcr.io/janpuc/charts/amd-apu-dra-driver \
  --version 0.1.3 \
  --namespace kube-system \
  --set node.serviceMonitor.enabled=true \
  --set controller.serviceMonitor.enabled=true
```

## ResourceClaimTemplate examples

### Vulkan compute pod (embedding or reranker)

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: embed-apu
  namespace: ai
  annotations:
    apu.amd.com/priority: interactive
spec:
  metadata:
    annotations:
      apu.amd.com/priority: interactive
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

For a pod requesting `320Mi` host memory with a `3Gi` limit, the webhook sets scheduling `requests.memory` to `1216Mi` (`320Mi + 896Mi`), keeps `limits.memory` at `3Gi`, and records the split in `apu.amd.com/*` annotations.

### VAAPI media pod

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: media-apu
  namespace: media
  annotations:
    apu.amd.com/priority: realtime
spec:
  metadata:
    annotations:
      apu.amd.com/priority: realtime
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

Because `computeUnits` is `0`, `amd-apu-dra-node` omits the Vulkan layer mount and allows compute and VAAPI pods to share one APU concurrently.

## Verify

Check advertised consumable capacities and live per-claim device status:

```bash
kubectl get resourceslices -o wide
kubectl get resourceclaims -A -o yaml
```

To test hard Vulkan GTT quota enforcement against a live co-tenant on the same GPU, run a short-lived pod using `ghcr.io/janpuc/amd-apu-dra-driver-stress:v0.1.3` with a small `gttMemory` slice (for example `192Mi`). The binary allocates 32 MiB chunks until the layer returns `VK_ERROR_OUT_OF_DEVICE_MEMORY` at the claim limit and exits `0`.

## Prometheus metrics

Node exporter (`:9101/metrics`, `honorLabels: true` on `ServiceMonitor`):

- `amd_apu_dra_pod_gtt_bytes{node,namespace,pod,claim,priority}`
- `amd_apu_dra_pod_vram_bytes{node,namespace,pod,claim,priority}`
- `amd_apu_dra_pod_gtt_limit_bytes`, `amd_apu_dra_pod_vram_limit_bytes`
- `amd_apu_dra_pod_engine_compute_seconds`, `amd_apu_dra_pod_engine_vcn_seconds`
- `amd_apu_dra_node_gtt_total_bytes`, `amd_apu_dra_node_gtt_used_bytes`, `amd_apu_dra_node_gtt_advertised_bytes`
- `amd_apu_dra_node_vram_total_bytes`, `amd_apu_dra_node_vram_used_bytes`
- `amd_apu_dra_node_mem_available_bytes`, `amd_apu_dra_node_psi_memory_some_avg10`, `amd_apu_dra_node_memory_pressure_taint`
- `amd_apu_dra_node_dmem_cgroup_available`

Controller (`:8080/metrics`):

- `amd_apu_dra_webhook_mutations_total{result}`
- `amd_apu_dra_arbiter_sleep_triggers_total{node,namespace,pod,reason}`
- `amd_apu_dra_controller_active_leases`, `amd_apu_dra_controller_leased_gtt_bytes`

## Documentation

- [Architecture](docs/architecture.md)
- [Tested hardware matrix](docs/hardware-tested.md)

## License

Apache 2.0. See [LICENSE](LICENSE).
