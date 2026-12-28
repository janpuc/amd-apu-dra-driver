package dra

import (
	"strings"

	resourcev1 "k8s.io/api/resource/v1"
)

const (
	// DefaultDriverName is the default Kubernetes DRA driver name.
	DefaultDriverName = "apu.amd.com"

	// Capacity keys advertised in ResourceSlices and requested in ResourceClaims.
	CapacityGTTMemory    resourcev1.QualifiedName = "gttMemory"
	CapacityVRAMMemory   resourcev1.QualifiedName = "vramMemory"
	CapacityComputeUnits resourcev1.QualifiedName = "computeUnits"
	CapacityVCNSessions  resourcev1.QualifiedName = "vcnSessions"

	// Binding conditions used with DRADeviceBindingConditions.
	ConditionReady           = "Ready"
	ConditionDeviceUnhealthy = "DeviceUnhealthy"

	// Taint key applied to devices under critical host memory or PSI pressure.
	TaintKeyMemoryPressure = "apu.amd.com/memory-pressure"

	// Pod and ResourceClaimTemplate annotations.
	AnnotationGTTCoupled            = "apu.amd.com/gtt-coupled"
	AnnotationOriginalMemoryRequest = "apu.amd.com/original-memory-request"
	AnnotationCoupledGTTMemory      = "apu.amd.com/coupled-gtt-memory"
	AnnotationGTTCouplingRatio      = "apu.amd.com/gtt-coupling-ratio"
	AnnotationEffectiveMemoryReq    = "apu.amd.com/effective-memory-request"
	AnnotationMemoryLimitRaised     = "apu.amd.com/memory-limit-raised"
	AnnotationPriority              = "apu.amd.com/priority"
	AnnotationSleepURL              = "apu.amd.com/sleep-url"
	AnnotationSleepMethod           = "apu.amd.com/sleep-method"
	AnnotationWakeURL               = "apu.amd.com/wake-url"
	AnnotationVulkanLayer           = "apu.amd.com/vulkan-layer"

	PriorityRealtime    = "realtime"
	PriorityInteractive = "interactive"
	PriorityBatch       = "batch"
)

// NormalizePriority maps arbitrary input into one of realtime, interactive, or batch.
func NormalizePriority(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case PriorityRealtime:
		return PriorityRealtime
	case PriorityBatch:
		return PriorityBatch
	default:
		return PriorityInteractive
	}
}

// PriorityRank returns a numeric ordering where higher means higher scheduling/retention priority.
func PriorityRank(tier string) int {
	switch NormalizePriority(tier) {
	case PriorityRealtime:
		return 3
	case PriorityInteractive:
		return 2
	default:
		return 1
	}
}

// InferPriority derives a default priority tier from capacity requests when no annotation is set.
func InferPriority(vcnSessions, computeUnits int64) string {
	if vcnSessions > 0 && computeUnits == 0 {
		return PriorityRealtime
	}
	return PriorityInteractive
}
