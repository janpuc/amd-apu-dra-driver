package dra

import (
	"math"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/dynamic-resource-allocation/resourceslice"

	"github.com/janpuc/amd-apu-dra-driver/pkg/drm"
)

const (
	MiB = 1024 * 1024
)

// SlicePolicy controls how physical APU resources and host RAM pressure map to ResourceSlice capacity.
type SlicePolicy struct {
	DriverName              string
	NodeName                string
	GTTSafetyReserveBytes   uint64
	VRAMSystemReserveBytes  uint64
	HostRAMHeadroomBytes    uint64
	GTTOvercommitRatio      float64
	CriticalRAMBytes        uint64
	CriticalPSISomeAvg10    float64
	GTTStepBytes            int64
	GTTMinBytes             int64
	GTTDefaultBytes         int64
	VRAMStepBytes           int64
	VRAMMinBytes            int64
	VRAMDefaultBytes        int64
	VCNSessions             int64
	DefaultComputeUnits     int64
	EnableBindingConditions bool
}

// DefaultSlicePolicy returns safe defaults tuned for unified-memory AMD APUs.
func DefaultSlicePolicy(driverName, nodeName string) SlicePolicy {
	if driverName == "" {
		driverName = DefaultDriverName
	}
	return SlicePolicy{
		DriverName:              driverName,
		NodeName:                nodeName,
		GTTSafetyReserveBytes:   128 * MiB,
		VRAMSystemReserveBytes:  32 * MiB,
		HostRAMHeadroomBytes:    1024 * MiB,
		GTTOvercommitRatio:      1.0,
		CriticalRAMBytes:        512 * MiB,
		CriticalPSISomeAvg10:    15.0,
		GTTStepBytes:            64 * MiB,
		GTTMinBytes:             64 * MiB,
		GTTDefaultBytes:         256 * MiB,
		VRAMStepBytes:           16 * MiB,
		VRAMMinBytes:            16 * MiB,
		VRAMDefaultBytes:        16 * MiB,
		VCNSessions:             4,
		DefaultComputeUnits:     11,
		EnableBindingConditions: true,
	}
}

// ComputedCapacity captures the calculated ResourceSlice values and pressure state.
type ComputedCapacity struct {
	AdvertisedGTTBytes  int64
	AdvertisedVRAMBytes int64
	ComputeUnits        int64
	VCNSessions         int64
	MemoryPressureTaint bool
}

// ComputeCapacity calculates dynamic GTT/VRAM/CU/VCN capacities bounded by host RAM and PSI.
func ComputeCapacity(dev drm.Device, mem drm.HostMemorySnapshot, p SlicePolicy) ComputedCapacity {
	var maxGTT uint64
	if dev.GTTTotal > p.GTTSafetyReserveBytes {
		maxGTT = dev.GTTTotal - p.GTTSafetyReserveBytes
	}

	// Guard against over-claim or unmanaged GTT usage in both bounds when DRA claim totals are known:
	// 1. Hardware GTT aperture: subtract GTT used beyond allocated DRA claims from maxGTT.
	// 2. Host RAM headroom: credit back at most allocated DRA claims when adding GTTUsed to MemAvailable.
	creditedGTT := dev.GTTUsed
	var unclaimedGTT uint64
	if dev.AllocatedGTTKnown && dev.GTTUsed > dev.AllocatedGTT {
		creditedGTT = dev.AllocatedGTT
		unclaimedGTT = dev.GTTUsed - dev.AllocatedGTT
	}

	hwBoundedGTT := maxGTT
	if unclaimedGTT >= hwBoundedGTT {
		hwBoundedGTT = 0
	} else {
		hwBoundedGTT -= unclaimedGTT
	}

	// Effective physical RAM available for GTT = MemAvailable + creditedGTT - HostRAMHeadroom.
	// Adding back creditedGTT avoids double-subtracting memory already accounted for by DRA claims
	// without inflating advertised capacity when a workload exceeds its claim.
	effectiveRAM := mem.MemAvailableBytes + creditedGTT
	var ramBoundedGTT uint64
	if mem.MemTotalBytes == 0 {
		ramBoundedGTT = hwBoundedGTT
	} else if effectiveRAM > p.HostRAMHeadroomBytes {
		ramBoundedGTT = effectiveRAM - p.HostRAMHeadroomBytes
	}

	advGTT := hwBoundedGTT
	if ramBoundedGTT < advGTT {
		advGTT = ramBoundedGTT
	}

	// Optional scheduling overcommit for time-sliced/sleeping DRA models coordinated
	// at runtime by the arbiter lease budget and per-pod Vulkan GTT quota layer.
	if p.GTTOvercommitRatio > 1.0 && advGTT > 0 {
		advGTT = uint64(math.Floor(float64(advGTT) * p.GTTOvercommitRatio))
	}

	step := uint64(p.GTTStepBytes)
	if step == 0 {
		step = 64 * MiB
	}
	advGTT = (advGTT / step) * step

	pressureTaint := false
	if mem.MemTotalBytes > 0 && mem.MemAvailableBytes < p.CriticalRAMBytes {
		pressureTaint = true
	}
	if mem.PSIAvailable && p.CriticalPSISomeAvg10 > 0 && mem.PSISomeAvg10 >= p.CriticalPSISomeAvg10 {
		pressureTaint = true
	}

	// Keep at least Min + Step as structural floor when validRange with Step is used,
	// and apply a NoSchedule taint if physical RAM fell below minimum GTT.
	minFloor := uint64(p.GTTMinBytes + p.GTTStepBytes)
	if advGTT < minFloor {
		pressureTaint = true
		if maxGTT >= minFloor {
			advGTT = minFloor
		} else {
			advGTT = maxGTT
		}
	}

	var advVRAM uint64
	if dev.VRAMTotal > p.VRAMSystemReserveBytes {
		advVRAM = dev.VRAMTotal - p.VRAMSystemReserveBytes
	} else {
		advVRAM = dev.VRAMTotal
	}
	vStep := uint64(p.VRAMStepBytes)
	if vStep == 0 {
		vStep = 16 * MiB
	}
	advVRAM = (advVRAM / vStep) * vStep

	cus := dev.ComputeUnits
	if cus <= 0 {
		cus = p.DefaultComputeUnits
	}

	return ComputedCapacity{
		AdvertisedGTTBytes:  int64(advGTT),
		AdvertisedVRAMBytes: int64(advVRAM),
		ComputeUnits:        cus,
		VCNSessions:         p.VCNSessions,
		MemoryPressureTaint: pressureTaint,
	}
}

// BuildDriverResources constructs the Kubernetes 1.37 ResourceSlice structure for discovered AMD APUs.
func BuildDriverResources(devs []drm.Device, mem drm.HostMemorySnapshot, p SlicePolicy) (resourceslice.DriverResources, []ComputedCapacity) {
	allowMulti := true
	bindsToNode := true
	now := metav1.NewTime(time.Now().UTC())

	sliceDevs := make([]resourcev1.Device, 0, len(devs))
	computed := make([]ComputedCapacity, 0, len(devs))

	for _, dev := range devs {
		capInfo := ComputeCapacity(dev, mem, p)
		computed = append(computed, capInfo)

		attrs := map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
			"type":       {StringValue: ptr("amd-apu")},
			"vendorID":   {StringValue: ptr(dev.VendorID)},
			"deviceID":   {StringValue: ptr(dev.DeviceID)},
			"card":       {StringValue: ptr(dev.CardName)},
			"renderNode": {StringValue: ptr(dev.RenderName)},
			"numaNode":   {IntValue: ptr(dev.NUMANode)},
		}
		if dev.PCIBusID != "" {
			attrs["resource.kubernetes.io/pciBusID"] = resourcev1.DeviceAttribute{StringValue: ptr(dev.PCIBusID)}
		}
		if dev.PCIeRoot != "" {
			attrs["resource.kubernetes.io/pcieRoot"] = resourcev1.DeviceAttribute{StringValue: ptr(dev.PCIeRoot)}
		}
		if dev.SIMDUnits > 0 {
			attrs["simdUnits"] = resourcev1.DeviceAttribute{IntValue: ptr(dev.SIMDUnits)}
		}

		capacities := map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{
			CapacityGTTMemory:    buildRangeCapacity(capInfo.AdvertisedGTTBytes, p.GTTMinBytes, p.GTTStepBytes, p.GTTDefaultBytes, resource.BinarySI),
			CapacityVRAMMemory:   buildRangeCapacity(capInfo.AdvertisedVRAMBytes, p.VRAMMinBytes, p.VRAMStepBytes, p.VRAMDefaultBytes, resource.BinarySI),
			CapacityComputeUnits: buildRangeCapacity(capInfo.ComputeUnits, 0, 1, 0, resource.DecimalSI),
			CapacityVCNSessions:  buildRangeCapacity(capInfo.VCNSessions, 0, 1, 0, resource.DecimalSI),
		}

		rdev := resourcev1.Device{
			Name:                     dev.Name,
			Attributes:               attrs,
			Capacity:                 capacities,
			AllowMultipleAllocations: &allowMulti,
		}
		if p.EnableBindingConditions {
			rdev.BindsToNode = &bindsToNode
			rdev.BindingConditions = []string{ConditionReady}
			rdev.BindingFailureConditions = []string{ConditionDeviceUnhealthy}
		}
		if capInfo.MemoryPressureTaint {
			rdev.Taints = []resourcev1.DeviceTaint{
				{
					Key:       TaintKeyMemoryPressure,
					Value:     "high",
					Effect:    resourcev1.DeviceTaintEffectNoSchedule,
					TimeAdded: &now,
				},
			}
		}

		sliceDevs = append(sliceDevs, rdev)
	}

	return resourceslice.DriverResources{
		Pools: map[string]resourceslice.Pool{
			p.NodeName: {
				Slices: []resourceslice.Slice{
					{Devices: sliceDevs},
				},
			},
		},
	}, computed
}

// buildRangeCapacity builds a valid Kubernetes 1.37 DeviceCapacity with RequestPolicy.ValidRange
// guaranteeing all API invariants:
//   - Min <= Default <= Max <= Value
//   - Default and Max are multiples of Step (when Step is set)
//   - Min + Step <= Value (when Step is set)
func buildRangeCapacity(total, minVal, stepVal, defVal int64, format resource.Format) resourcev1.DeviceCapacity {
	if total < 0 {
		total = 0
	}
	if minVal < 0 {
		minVal = 0
	}
	if minVal > total {
		minVal = total
	}

	valQty := *resource.NewQuantity(total, format)

	// If step does not fit (Min + Step > total) or step <= 0, use an unconstrained validRange [minVal, total].
	if stepVal <= 0 || minVal+stepVal > total {
		if defVal < minVal {
			defVal = minVal
		}
		if defVal > total {
			defVal = total
		}
		return resourcev1.DeviceCapacity{
			Value: valQty,
			RequestPolicy: &resourcev1.CapacityRequestPolicy{
				Default: resource.NewQuantity(defVal, format),
				ValidRange: &resourcev1.CapacityRequestPolicyRange{
					Min: resource.NewQuantity(minVal, format),
					Max: resource.NewQuantity(total, format),
				},
			},
		}
	}

	// Align max down to a multiple of step (API requires Max and Default be multiples of Step).
	maxVal := (total / stepVal) * stepVal
	if maxVal < minVal {
		maxVal = minVal
	}
	if defVal < minVal {
		defVal = minVal
	}
	if defVal > maxVal {
		defVal = maxVal
	}
	// Align default to a multiple of step, >= minVal and <= maxVal.
	defVal = (defVal / stepVal) * stepVal
	if defVal < minVal {
		defVal = ((minVal + stepVal - 1) / stepVal) * stepVal
	}
	if defVal > maxVal {
		defVal = maxVal
	}

	return resourcev1.DeviceCapacity{
		Value: valQty,
		RequestPolicy: &resourcev1.CapacityRequestPolicy{
			Default: resource.NewQuantity(defVal, format),
			ValidRange: &resourcev1.CapacityRequestPolicyRange{
				Min:  resource.NewQuantity(minVal, format),
				Max:  resource.NewQuantity(maxVal, format),
				Step: resource.NewQuantity(stepVal, format),
			},
		},
	}
}

func ptr[T any](v T) *T {
	return &v
}
