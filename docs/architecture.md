# Architecture

## Overview

`amd-apu-dra-driver` coordinates four layers to safely share an integrated AMD APU across multiple Kubernetes pods without statically reserving host RAM.

## 1. Consumable Capacity Publication (`amd-apu-dra-node`)

On each node, `amd-apu-dra-node` reads `/sys/class/drm/card*/device/` for AMD vendor `0x1002` and `/sys/class/kfd/kfd/topology/nodes/*/properties` for compute unit counts (`simd_count / simd_per_cu`).

It publishes one `ResourceSlice` device per APU with `allowMultipleAllocations: true` and four capacities:

- `gttMemory`: `min(gtt_total - gttSafetyReserve, MemAvailable + active_gtt_used - hostRAMHeadroom)` rounded down to `64Mi` steps (`min: 64Mi`, `default: 256Mi`).
- `vramMemory`: `vram_total - vramSystemReserve` rounded down to `32Mi` steps (`min: 32Mi`, `default: 32Mi`).
- `computeUnits`: hardware CU count (`min: 0`, `step: 1`, `default: 0`).
- `vcnSessions`: configurable media engine slots (`min: 0`, `step: 1`, `default: 0`).

Adding `active_gtt_used` back to `MemAvailable` prevents double-subtracting memory already allocated by running GPU pods on the node. When `MemAvailable` drops below `criticalRAMMiB` or memory PSI `some avg10` exceeds `criticalPSISomeAvg10`, the node plugin applies a `NoSchedule` `DeviceTaint` (`apu.amd.com/memory-pressure=high:NoSchedule`) so new pods avoid the pressured node while running pods stay untouched.

## 2. Binding Health Verification and Stateless CDI

Devices advertise `bindingConditions: ["Ready"]` and `bindingFailureConditions: ["DeviceUnhealthy"]`. When `kube-scheduler` allocates a `ResourceClaim`, `amd-apu-dra-node` verifies local `/dev/dri/renderD*` and sysfs readability and writes `Ready=True` (plus live usage JSON) to `ResourceClaim.status.devices`.

During `PrepareResourceClaims`, the plugin writes an atomic CDI v0.6.0 file to `/run/cdi/<driver>-<claimUID>.yaml` granting `/dev/dri/renderD*`, `/dev/dri/card*`, and `/dev/kfd` (if present), plus `AMD_APU_DRA_*` environment variables. For compute claims (`computeUnits > 0`), it also read-only bind-mounts `/usr/local/lib/amd-apu-dra/libvk_amd_apu_dra.so` and `/etc/vulkan/implicit_layer.d/VkLayer_amd_apu_dra.json` and sets `AMD_APU_DRA_VK_LAYER_ENABLE=1`.

## 3. Demand-Coupled RAM Webhook and Priority Arbiter (`amd-apu-dra-controller`)

The controller runs a scoped `MutatingAdmissionWebhook` (`failurePolicy: Ignore`, excluding `kube-system`) on pod `CREATE`:

1. Pods with zero `resourceClaims` return immediately with no patch.
2. For pods referencing a managed `ResourceClaimTemplate` or `ResourceClaim`, the webhook sums requested `gttMemory` and adds it to the target container's `requests.memory`.
3. `limits.memory` remains untouched unless it is smaller than the new `requests.memory`, in which case it is raised to match so pod validation succeeds.
4. Annotations record the exact split (`apu.amd.com/original-memory-request`, `apu.amd.com/coupled-gtt-memory`, `apu.amd.com/effective-memory-request`, `apu.amd.com/priority`).

The controller also runs a priority arbiter (`realtime` > `interactive` > `batch`) that polls node status snapshots and triggers HTTP sleep hooks (`apu.amd.com/sleep-url`) on lower-priority pods under RAM/PSI pressure or when a `realtime` VCN workload is active above 85% node GTT utilization.

## 4. Vulkan Implicit Layer (`layer-vk`)

`libvk_amd_apu_dra.so` implements Vulkan loader interface v2. Its exported entrypoints are prefixed (`amd_apu_dra_GetInstanceProcAddr`, `amd_apu_dra_GetDeviceProcAddr`) and linked with `-fvisibility=hidden -Wl,-Bsymbolic` so applications linked directly against `-lvulkan` do not hit ELF symbol interposition loops.

- Intercepts `vkGetPhysicalDeviceMemoryProperties` and `vkGetPhysicalDeviceMemoryProperties2` (including `VK_EXT_memory_budget`) to cap reported memory heap sizes and budgets to `AMD_APU_DRA_GTT_LIMIT_BYTES`.
- Intercepts `vkCreateDevice` to clamp per-queue float priorities and `VK_KHR_global_priority` based on `AMD_APU_DRA_QUEUE_PRIORITY` (`low` -> `0.25`/`LOW`, `normal` -> `0.75`/`MEDIUM`, `high` -> `1.0`/`HIGH`).
- Intercepts `vkAllocateMemory` and `vkFreeMemory` to track total per-device Vulkan memory allocations (covering both `DEVICE_LOCAL` allocations that spill into GTT on unified-memory APUs and explicit GTT allocations) and returns `VK_ERROR_OUT_OF_DEVICE_MEMORY` before a pod can exceed its slice.

## 5. On-Demand Lease Proxy (`amd-apu-dra-mux`)

`amd-apu-dra-mux` fronts bursty AI HTTP backends that can sleep at 0 MiB GTT when idle. On request arrival, it acquires a GTT lease from `amd-apu-dra-controller` (preempting lower-priority idle leases if needed), invokes optional wake/health hooks, reverse-proxies the request with streaming support, and sleeps the backend and releases its lease after `idleTimeout`.

## 6. Per-Pod `fdinfo` Telemetry and Future `dmem` Cgroup Backend

`amd-apu-dra-node` walks `/sys/fs/cgroup/kubepods` restricted to pods holding a `ResourceClaim` on the node, filters `/proc/<pid>/fd/*` symlinks to `/dev/dri/*` descriptors, and parses matching `/proc/<pid>/fdinfo/*` files for `drm-driver: amdgpu`. Duplicate file descriptors sharing the same `(drm-pdev, drm-client-id)` are deduplicated before summing `drm-resident-gtt`, `drm-resident-vram`, `drm-engine-compute`, and `drm-engine-dec`/`drm-engine-enc`.

On startup, `amd-apu-dra-node` checks `/sys/fs/cgroup/cgroup.controllers` for `dmem`. When running on a kernel compiled with `CONFIG_CGROUP_DMEM=y`, it writes `drm/<card> gtt=<bytes>` and `vram=<bytes>` limits into the pod's `dmem.max`. On stock kernels without `CONFIG_CGROUP_DMEM`, it skips cgroup writes and reports `amd_apu_dra_node_dmem_cgroup_available 0`.
