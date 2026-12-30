package dra

import (
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"

	"github.com/janpuc/amd-apu-dra-driver/pkg/drm"
)

func TestBuildDriverResourcesHealthyRyzen3400GE(t *testing.T) {
	dev := drm.Device{
		Name:         "apu-0-128",
		CardName:     "card0",
		RenderName:   "renderD128",
		VendorID:     "0x1002",
		DeviceID:     "0x15d8",
		PCIBusID:     "0000:03:00.0",
		PCIeRoot:     "pci0000:00",
		NUMANode:     -1,
		GTTTotal:     2048 * MiB,
		GTTUsed:      667 * MiB,
		VRAMTotal:    256 * MiB,
		VRAMUsed:     56 * MiB,
		ComputeUnits: 11,
		SIMDUnits:    44,
	}
	mem := drm.HostMemorySnapshot{
		MemTotalBytes:     16000 * MiB,
		MemAvailableBytes: 4000 * MiB,
		PSIAvailable:      true,
		PSISomeAvg10:      0.5,
	}
	policy := DefaultSlicePolicy("apu.amd.com", "node-0")
	res, caps := BuildDriverResources([]drm.Device{dev}, mem, policy)

	if len(caps) != 1 {
		t.Fatalf("expected 1 computed capacity, got %d", len(caps))
	}
	if caps[0].AdvertisedGTTBytes != 1920*MiB {
		t.Errorf("expected 1920MiB GTT, got %d", caps[0].AdvertisedGTTBytes/MiB)
	}
	if caps[0].AdvertisedVRAMBytes != 224*MiB {
		t.Errorf("expected 224MiB VRAM, got %d", caps[0].AdvertisedVRAMBytes/MiB)
	}
	if caps[0].ComputeUnits != 11 || caps[0].VCNSessions != 4 {
		t.Errorf("unexpected CU/VCN: %+v", caps[0])
	}
	if caps[0].MemoryPressureTaint {
		t.Errorf("expected no pressure taint")
	}

	sliceDev := res.Pools["node-0"].Slices[0].Devices[0]
	if sliceDev.AllowMultipleAllocations == nil || !*sliceDev.AllowMultipleAllocations {
		t.Fatalf("expected AllowMultipleAllocations=true")
	}
	validateCapacityPolicyInvariants(t, sliceDev.Capacity)
}

func TestBuildDriverResourcesTightRAMAndPSI(t *testing.T) {
	dev := drm.Device{
		Name:         "apu-0-128",
		CardName:     "card0",
		RenderName:   "renderD128",
		VendorID:     "0x1002",
		DeviceID:     "0x15d8",
		GTTTotal:     2048 * MiB,
		GTTUsed:      100 * MiB,
		VRAMTotal:    256 * MiB,
		ComputeUnits: 11,
	}
	mem := drm.HostMemorySnapshot{
		MemTotalBytes:     16000 * MiB,
		MemAvailableBytes: 300 * MiB,
		PSIAvailable:      true,
		PSISomeAvg10:      22.5,
	}
	policy := DefaultSlicePolicy("apu.amd.com", "node-1")
	res, caps := BuildDriverResources([]drm.Device{dev}, mem, policy)

	if !caps[0].MemoryPressureTaint {
		t.Fatalf("expected memory pressure taint")
	}
	sliceDev := res.Pools["node-1"].Slices[0].Devices[0]
	if len(sliceDev.Taints) != 1 || sliceDev.Taints[0].Effect != resourcev1.DeviceTaintEffectNoSchedule {
		t.Fatalf("expected NoSchedule device taint, got %+v", sliceDev.Taints)
	}
	validateCapacityPolicyInvariants(t, sliceDev.Capacity)
}

func TestComputeCapacityCapsOverClaimGTT(t *testing.T) {
	// Reproduces the node-pressure bug: a pod claimed 2304 MiB GTT but used 6923 MiB,
	// driving MemAvailable down to 550 MiB. Advertised GTT must NOT inflate to 6400 MiB.
	dev := drm.Device{
		Name:              "apu-0-128",
		CardName:          "card0",
		GTTTotal:          8192 * MiB,
		GTTUsed:           6923 * MiB,
		AllocatedGTT:      2304 * MiB,
		AllocatedGTTKnown: true,
		VRAMTotal:         256 * MiB,
		ComputeUnits:      11,
	}
	mem := drm.HostMemorySnapshot{
		MemTotalBytes:     15652 * MiB,
		MemAvailableBytes: 550 * MiB,
		PSIAvailable:      true,
		PSISomeAvg10:      45.0,
	}
	policy := DefaultSlicePolicy("apu.amd.com", "k8s-2")
	capInfo := ComputeCapacity(dev, mem, policy)

	// effectiveRAM = 550 + 2304 = 2854; ramBoundedGTT = 2854 - 1024 = 1830 -> rounded down to 1792 MiB.
	// Since 1792 < 2304 allocated, scheduler sees 0 free GTT instead of 4096 MiB free.
	if capInfo.AdvertisedGTTBytes != 1792*MiB {
		t.Fatalf("expected advertised GTT 1792 MiB, got %d MiB", capInfo.AdvertisedGTTBytes/MiB)
	}
	if !capInfo.MemoryPressureTaint {
		t.Fatalf("expected memory pressure taint")
	}

	// Also test hardware GTT aperture cap when host RAM is abundant:
	// maxGTT=8064, unclaimed=6923-2304=4619 -> hwBounded=3445 -> rounded down to 3392 MiB.
	abundantMem := drm.HostMemorySnapshot{
		MemTotalBytes:     64000 * MiB,
		MemAvailableBytes: 32000 * MiB,
	}
	capHW := ComputeCapacity(dev, abundantMem, policy)
	if capHW.AdvertisedGTTBytes != 3392*MiB {
		t.Fatalf("expected hardware-bounded GTT 3392 MiB, got %d MiB", capHW.AdvertisedGTTBytes/MiB)
	}
}

func validateCapacityPolicyInvariants(t *testing.T, caps map[resourcev1.QualifiedName]resourcev1.DeviceCapacity) {
	t.Helper()
	for name, capVal := range caps {
		rp := capVal.RequestPolicy
		if rp == nil || rp.ValidRange == nil {
			continue
		}
		val := capVal.Value.Value()
		minV := rp.ValidRange.Min.Value()
		maxV := rp.ValidRange.Max.Value()
		defV := rp.Default.Value()
		if minV < 0 || minV > val {
			t.Errorf("%s: min %d out of [0,%d]", name, minV, val)
		}
		if maxV < minV || maxV > val {
			t.Errorf("%s: max %d out of [%d,%d]", name, maxV, minV, val)
		}
		if defV < minV || defV > maxV {
			t.Errorf("%s: default %d out of [%d,%d]", name, defV, minV, maxV)
		}
		if rp.ValidRange.Step != nil {
			step := rp.ValidRange.Step.Value()
			if minV+step > val {
				t.Errorf("%s: min(%d)+step(%d) > val(%d)", name, minV, step, val)
			}
			if maxV%step != 0 {
				t.Errorf("%s: max %d not multiple of step %d", name, maxV, step)
			}
			if defV%step != 0 {
				t.Errorf("%s: default %d not multiple of step %d", name, defV, step)
			}
		}
	}
}

func TestSliceDebouncerHysteresis(t *testing.T) {
	d := NewSliceDebouncer(30 * time.Second)
	t0 := time.Date(2026, 12, 27, 15, 0, 0, 0, time.UTC)

	if !d.ShouldPublish(t0, 1920*MiB, false, false) {
		t.Fatal("initial publish must succeed")
	}
	d.RecordPublished(t0, 1920*MiB, false)

	// Brief 128 MiB dip followed by return to 1920 MiB must not publish.
	if d.ShouldPublish(t0.Add(5*time.Second), 1792*MiB, false, false) {
		t.Fatal("transient 128 MiB dip should wait for hold")
	}
	if d.ShouldPublish(t0.Add(10*time.Second), 1920*MiB, false, false) {
		t.Fatal("returning to baseline should reset pending dip")
	}

	// Sustained 128 MiB shrink publishes after 15s hold.
	if d.ShouldPublish(t0.Add(20*time.Second), 1792*MiB, false, false) {
		t.Fatal("first tick of shrink should start timer")
	}
	if !d.ShouldPublish(t0.Add(35*time.Second), 1792*MiB, false, false) {
		t.Fatal("sustained 15s shrink should publish")
	}
	d.RecordPublished(t0.Add(35*time.Second), 1792*MiB, false)

	// Recovery waits full 30s hold and min interval.
	if d.ShouldPublish(t0.Add(40*time.Second), 1920*MiB, false, false) {
		t.Fatal("first tick of growth should wait")
	}
	if d.ShouldPublish(t0.Add(65*time.Second), 1920*MiB, false, false) {
		t.Fatal("25s growth should still wait")
	}
	if !d.ShouldPublish(t0.Add(70*time.Second), 1920*MiB, false, false) {
		t.Fatal("30s sustained growth should publish")
	}
	d.RecordPublished(t0.Add(70*time.Second), 1920*MiB, false)

	// Sharp >= 256 MiB drop and taint transitions publish immediately.
	if !d.ShouldPublish(t0.Add(72*time.Second), 1664*MiB, false, false) {
		t.Fatal("256 MiB sharp drop must publish immediately")
	}
	if !d.ShouldPublish(t0.Add(72*time.Second), 1920*MiB, true, false) {
		t.Fatal("pressure taint flip must publish immediately")
	}
}

func TestComputeCapacity_GTTOvercommitRatio(t *testing.T) {
	dev := drm.Device{
		Name:         "apu-0-128",
		GTTTotal:     8192 * MiB,
		VRAMTotal:    512 * MiB,
		ComputeUnits: 11,
	}
	mem := drm.HostMemorySnapshot{
		MemTotalBytes:     16384 * MiB,
		MemAvailableBytes: 7168 * MiB,
	}
	p := DefaultSlicePolicy(DefaultDriverName, "k8s-0")
	p.GTTOvercommitRatio = 1.5
	capInfo := ComputeCapacity(dev, mem, p)
	// Base RAM-bounded GTT is (7168 - 1024) = 6144 MiB; at 1.5x overcommit = 9216 MiB.
	want := int64(9216 * MiB)
	if capInfo.AdvertisedGTTBytes != want {
		t.Fatalf("AdvertisedGTTBytes = %d MiB, want %d MiB", capInfo.AdvertisedGTTBytes/MiB, want/MiB)
	}
	if capInfo.MemoryPressureTaint {
		t.Fatal("expected no memory pressure taint")
	}
}
