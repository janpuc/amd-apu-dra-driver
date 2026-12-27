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
