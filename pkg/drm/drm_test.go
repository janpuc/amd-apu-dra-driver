package drm

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDiscoverAMDDevices(t *testing.T) {
	tmp := t.TempDir()
	sysDRM := filepath.Join(tmp, "sys", "class", "drm")
	sysKFD := filepath.Join(tmp, "sys", "class", "kfd", "kfd", "topology", "nodes")
	devDir := filepath.Join(tmp, "dev")

	pciDev := filepath.Join(tmp, "sys", "devices", "pci0000:00", "0000:00:08.1", "0000:03:00.0")
	mustMkdirAll(t, filepath.Join(pciDev, "drm", "card0"))
	mustMkdirAll(t, filepath.Join(pciDev, "drm", "renderD128"))
	mustMkdirAll(t, sysDRM)
	mustMkdirAll(t, filepath.Join(sysKFD, "1"))
	mustMkdirAll(t, filepath.Join(devDir, "dri"))

	mustWrite(t, filepath.Join(pciDev, "vendor"), "0x1002\n")
	mustWrite(t, filepath.Join(pciDev, "device"), "0x15d8\n")
	mustWrite(t, filepath.Join(pciDev, "uevent"), "DRIVER=amdgpu\nPCI_SLOT_NAME=0000:03:00.0\n")
	mustWrite(t, filepath.Join(pciDev, "mem_info_gtt_total"), "2147483648\n")
	mustWrite(t, filepath.Join(pciDev, "mem_info_gtt_used"), "698318848\n")
	mustWrite(t, filepath.Join(pciDev, "mem_info_vram_total"), "268435456\n")
	mustWrite(t, filepath.Join(pciDev, "mem_info_vram_used"), "58847232\n")

	if err := os.Symlink(filepath.Join(pciDev, "drm", "card0"), filepath.Join(sysDRM, "card0")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(pciDev, filepath.Join(pciDev, "drm", "card0", "device")); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(sysKFD, "1", "properties"), "simd_count 44\nsimd_per_cu 4\ndrm_render_minor 128\n")

	devs, err := DiscoverAMDDevices(DiscoverOptions{
		SysClassDRM: sysDRM,
		SysClassKFD: sysKFD,
		DevDir:      devDir,
	})
	if err != nil {
		t.Fatalf("DiscoverAMDDevices failed: %v", err)
	}
	if len(devs) != 1 {
		t.Fatalf("expected 1 device, got %d", len(devs))
	}
	d := devs[0]
	if d.Name != "apu-0-128" {
		t.Errorf("unexpected name %q", d.Name)
	}
	if d.DeviceID != "0x15d8" || d.PCIBusID != "0000:03:00.0" || d.PCIeRoot != "pci0000:00" {
		t.Errorf("unexpected pci metadata: %+v", d)
	}
	if d.GTTTotal != 2147483648 || d.VRAMTotal != 268435456 {
		t.Errorf("unexpected memory sizes: gtt=%d vram=%d", d.GTTTotal, d.VRAMTotal)
	}
	if d.ComputeUnits != 11 || d.SIMDUnits != 44 {
		t.Errorf("unexpected compute units: cu=%d simd=%d", d.ComputeUnits, d.SIMDUnits)
	}
}

func TestCollectPodUsageDeduplicatesDRMClientID(t *testing.T) {
	tmp := t.TempDir()
	procDir := filepath.Join(tmp, "proc")
	cgDir := filepath.Join(tmp, "cgroup")

	podUID := "1d774194-e5c5-47ef-900d-512da43dbd24"
	podCg := filepath.Join(cgDir, "kubepods", "burstable", "pod"+podUID, "container1")
	mustMkdirAll(t, podCg)
	mustWrite(t, filepath.Join(podCg, "cgroup.procs"), "4242\n")

	fdinfoDir := filepath.Join(procDir, "4242", "fdinfo")
	mustMkdirAll(t, fdinfoDir)

	sample := `pos:	0
drm-driver:	amdgpu
drm-client-id:	4
drm-pdev:	0000:03:00.0
drm-resident-gtt:	671468 KiB
drm-resident-vram:	41196 KiB
drm-memory-vram:	41196 KiB
drm-memory-gtt: 	671468 KiB
drm-engine-compute:	24359155015469 ns
drm-engine-dec:	1500000000 ns
drm-engine-enc:	500000000 ns
`
	// Duplicate fd pointing to the same drm-client-id (real amdgpu behavior).
	mustWrite(t, filepath.Join(fdinfoDir, "3"), sample)
	mustWrite(t, filepath.Join(fdinfoDir, "4"), sample)

	usage, err := CollectPodUsage(FDInfoOptions{ProcDir: procDir, CgroupDir: cgDir})
	if err != nil {
		t.Fatalf("CollectPodUsage failed: %v", err)
	}
	u, ok := usage[podUID]
	if !ok {
		t.Fatalf("expected pod %s in usage map", podUID)
	}
	if u.ActiveDRMClients != 1 {
		t.Errorf("expected 1 deduplicated client, got %d", u.ActiveDRMClients)
	}
	if u.GTTBytes != 671468*1024 {
		t.Errorf("expected GTT %d, got %d", 671468*1024, u.GTTBytes)
	}
	if u.VRAMBytes != 41196*1024 {
		t.Errorf("expected VRAM %d, got %d", 41196*1024, u.VRAMBytes)
	}
	if u.VCNSeconds != 2.0 {
		t.Errorf("expected VCNSeconds 2.0, got %f", u.VCNSeconds)
	}
}

func TestReadHostMemoryAndPSI(t *testing.T) {
	tmp := t.TempDir()
	mustMkdirAll(t, filepath.Join(tmp, "pressure"))
	mustWrite(t, filepath.Join(tmp, "meminfo"), "MemTotal:       16027876 kB\nMemFree:          340896 kB\nMemAvailable:    3987732 kB\n")
	mustWrite(t, filepath.Join(tmp, "pressure", "memory"), "some avg10=1.25 avg60=0.50 avg300=0.10 total=12345\nfull avg10=0.20 avg60=0.05 avg300=0.01 total=678\n")

	snap, err := ReadHostMemory(tmp)
	if err != nil {
		t.Fatalf("ReadHostMemory failed: %v", err)
	}
	if snap.MemAvailableBytes != 3987732*1024 {
		t.Errorf("unexpected MemAvailable: %d", snap.MemAvailableBytes)
	}
	if !snap.PSIAvailable || snap.PSISomeAvg10 != 1.25 || snap.PSIFullAvg10 != 0.20 {
		t.Errorf("unexpected PSI: %+v", snap)
	}
}

func TestDMEMAutoDetect(t *testing.T) {
	tmpNo := t.TempDir()
	mustWrite(t, filepath.Join(tmpNo, "cgroup.controllers"), "cpuset cpu io memory hugetlb pids\n")
	bNo := NewDMEMBackend(tmpNo)
	if bNo.Available() {
		t.Fatalf("expected dmem unavailable")
	}
	if err := bNo.ApplyPodLimits("1d774194-e5c5-47ef-900d-512da43dbd24", "card0", 1024, 512, 0); err != nil {
		t.Fatalf("expected no-op nil error, got %v", err)
	}

	tmpYes := t.TempDir()
	podUID := "1d774194-e5c5-47ef-900d-512da43dbd24"
	podCg := filepath.Join(tmpYes, "kubepods", "burstable", "pod"+podUID)
	mustMkdirAll(t, podCg)
	mustWrite(t, filepath.Join(tmpYes, "cgroup.controllers"), "cpuset cpu io memory dmem pids\n")
	bYes := NewDMEMBackend(tmpYes)
	if !bYes.Available() {
		t.Fatalf("expected dmem available")
	}
	if err := bYes.ApplyPodLimits(podUID, "card0", 939524096, 100663296, 67108864); err != nil {
		t.Fatalf("ApplyPodLimits failed: %v", err)
	}
	maxData, err := os.ReadFile(filepath.Join(podCg, "dmem.max"))
	if err != nil {
		t.Fatalf("read dmem.max: %v", err)
	}
	wantMax := "drm/card0 gtt=939524096\ndrm/card0 vram=100663296\n"
	if string(maxData) != wantMax {
		t.Errorf("unexpected dmem.max: got %q want %q", string(maxData), wantMax)
	}
}

func mustMkdirAll(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
}

func mustWrite(t *testing.T, p, content string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
