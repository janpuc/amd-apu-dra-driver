# Tested Hardware and Software Matrix

This project was built and verified exclusively on the following cluster configuration.

## Reference Cluster

| Component | Verified Value |
|---|---|
| Cluster topology | 3 control-plane + worker nodes (`amd64`) |
| CPU and APU | AMD Ryzen 5 PRO 3400GE |
| Integrated GPU | Picasso Vega iGPU (`0x1002:0x15d8`, PCIe `0000:03:00.0`) |
| Compute units | 11 CUs (44 SIMD units via KFD topology) |
| Media engine | VCN 1.0 (VAAPI decode and encode) |
| Carve-out VRAM | 256 MiB (`mem_info_vram_total: 268435456`) |
| GTT pool | 2048 MiB (`amdgpu.gttsize=2048`, `mem_info_gtt_total: 2147483648`) |
| Host RAM | 16 GB per node (~14.3 GiB Kubernetes allocatable) |
| OS and Kernel | Talos Linux `v1.14.7`, kernel `6.18.65-talos` |
| Container runtime | `containerd://2.3.7` with dynamic CDI in `/run/cdi` |
| Kubernetes | `v1.37.3` |

## Kernel Configuration Verified

- `CONFIG_DRM_AMDGPU=m`
- `CONFIG_HSA_AMD=y`
- `CONFIG_PSI=y`
- `CONFIG_MEMCG=y`
- `CONFIG_BPF_LSM=y`, `CONFIG_CGROUP_BPF=y`
- `# CONFIG_CGROUP_DMEM is not set` (detected at runtime, `dmem` backend auto-activates when enabled)
- `/proc/<pid>/fdinfo/*` exposes `drm-driver`, `drm-client-id`, `drm-pdev`, `drm-resident-gtt`, `drm-resident-vram`, `drm-memory-gtt`, `drm-memory-vram`, `drm-engine-compute`, `drm-engine-dec`, `drm-engine-enc`

## Kubernetes DRA Feature Gates Verified

All required gates are enabled on Kubernetes `1.37.3`:

- `DRAConsumableCapacity`
- `DRAPartitionableDevices`
- `DRADeviceBindingConditions`
- `DRAResourceClaimDeviceStatus`
- `DRADeviceTaints`
- `DRAPrioritizedList`
- `DRAExtendedResource`

## Untested Configurations

- Other AMD APUs (Renoir, Cezanne, Phoenix, Hawk Point, Strix Point, Strix Halo) are untested and best-effort.
- Discrete AMD GPUs (RDNA, CDNA) are untested and best-effort.
- Non-Talos distributions (Ubuntu, Debian, Fedora, NixOS) are untested and best-effort.
- Non-AMD GPUs (Intel, NVIDIA) are out of scope.
