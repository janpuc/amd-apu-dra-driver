package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/janpuc/amd-apu-dra-driver/pkg/dra"
)

type fakeClaimResolver struct {
	templates map[string]*resourcev1.ResourceClaimTemplate
	claims    map[string]*resourcev1.ResourceClaim
}

func (f *fakeClaimResolver) GetResourceClaimTemplate(_ context.Context, ns, name string) (*resourcev1.ResourceClaimTemplate, error) {
	return f.templates[ns+"/"+name], nil
}

func (f *fakeClaimResolver) GetResourceClaim(_ context.Context, ns, name string) (*resourcev1.ResourceClaim, error) {
	return f.claims[ns+"/"+name], nil
}

func (f *fakeClaimResolver) IsManagedDeviceClass(className string) bool {
	return className == "apu.amd.com"
}

func TestMutatingWebhookCouplesGTTIntoMemoryRequest(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	resolver := &fakeClaimResolver{
		templates: map[string]*resourcev1.ResourceClaimTemplate{
			"ai/embed-gpu": {
				ObjectMeta: metav1.ObjectMeta{Name: "embed-gpu", Namespace: "ai"},
				Spec: resourcev1.ResourceClaimTemplateSpec{
					Spec: resourcev1.ResourceClaimSpec{
						Devices: resourcev1.DeviceClaim{
							Requests: []resourcev1.DeviceRequest{
								{
									Name: "gpu",
									Exactly: &resourcev1.ExactDeviceRequest{
										DeviceClassName: "apu.amd.com",
										Count:           1,
										Capacity: &resourcev1.CapacityRequirements{
											Requests: map[resourcev1.QualifiedName]resource.Quantity{
												dra.CapacityGTTMemory:    resource.MustParse("896Mi"),
												dra.CapacityVRAMMemory:   resource.MustParse("96Mi"),
												dra.CapacityComputeUnits: resource.MustParse("5"),
												dra.CapacityVCNSessions:  resource.MustParse("0"),
											},
										},
									},
								},
							},
						},
					},
				},
			},
			"media/transcode-gpu": {
				ObjectMeta: metav1.ObjectMeta{Name: "transcode-gpu", Namespace: "media"},
				Spec: resourcev1.ResourceClaimTemplateSpec{
					Spec: resourcev1.ResourceClaimSpec{
						Devices: resourcev1.DeviceClaim{
							Requests: []resourcev1.DeviceRequest{
								{
									Name: "gpu",
									Exactly: &resourcev1.ExactDeviceRequest{
										DeviceClassName: "apu.amd.com",
										Count:           1,
										Capacity: &resourcev1.CapacityRequirements{
											Requests: map[resourcev1.QualifiedName]resource.Quantity{
												dra.CapacityGTTMemory:    resource.MustParse("128Mi"),
												dra.CapacityVRAMMemory:   resource.MustParse("128Mi"),
												dra.CapacityComputeUnits: resource.MustParse("0"),
												dra.CapacityVCNSessions:  resource.MustParse("4"),
											},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}

	mutator := newPodMutator(logger, resolver, 256*dra.MiB, nil)

	// Case 1: Embedding pod (320Mi host + 896Mi GTT = 1216Mi, 3Gi limit unchanged).
	tplName := "embed-gpu"
	embedPod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "embed-0", Namespace: "ai"},
		Spec: corev1.PodSpec{
			ResourceClaims: []corev1.PodResourceClaim{
				{Name: "gpu", ResourceClaimTemplateName: &tplName},
			},
			Containers: []corev1.Container{
				{
					Name: "server",
					Resources: corev1.ResourceRequirements{
						Claims:   []corev1.ResourceClaim{{Name: "gpu"}},
						Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("320Mi")},
						Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("3Gi")},
					},
				},
			},
		},
	}
	rawPod, _ := json.Marshal(embedPod)
	resp := mutator.admit(context.Background(), &admissionv1.AdmissionRequest{
		UID:       "req-1",
		Namespace: "ai",
		Object:    runtime.RawExtension{Raw: rawPod},
	})
	if !resp.Allowed || len(resp.Patch) == 0 {
		t.Fatalf("expected allowed mutation patch, got allowed=%v patch=%s", resp.Allowed, string(resp.Patch))
	}
	var ops []jsonPatchOp
	if err := json.Unmarshal(resp.Patch, &ops); err != nil {
		t.Fatal(err)
	}
	foundReq := false
	for _, op := range ops {
		if op.Path == "/spec/containers/0/resources/requests/memory" && op.Value == "1216Mi" {
			foundReq = true
		}
		if op.Path == "/spec/containers/0/resources/limits/memory" {
			t.Errorf("limits.memory should remain untouched when >= new request")
		}
	}
	if !foundReq {
		t.Errorf("expected memory request patched to 1216Mi, ops=%+v", ops)
	}

	// Case 2: Non-GPU pod gets zero mutation.
	cpuPod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "cpu-0", Namespace: "default"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app"}},
		},
	}
	rawCPU, _ := json.Marshal(cpuPod)
	cpuResp := mutator.admit(context.Background(), &admissionv1.AdmissionRequest{
		UID:       "req-2",
		Namespace: "default",
		Object:    runtime.RawExtension{Raw: rawCPU},
	})
	if !cpuResp.Allowed || len(cpuResp.Patch) != 0 {
		t.Fatalf("expected non-GPU pod untouched, got patch=%s", string(cpuResp.Patch))
	}

	// Case 3: VCN-only media pod gets priority=realtime and 1152Mi memory request.
	mediaTpl := "transcode-gpu"
	mediaPod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "media-0", Namespace: "media"},
		Spec: corev1.PodSpec{
			ResourceClaims: []corev1.PodResourceClaim{
				{Name: "gpu", ResourceClaimTemplateName: &mediaTpl},
			},
			Containers: []corev1.Container{
				{
					Name: "app",
					Resources: corev1.ResourceRequirements{
						Claims:   []corev1.ResourceClaim{{Name: "gpu"}},
						Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
						Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("8Gi")},
					},
				},
			},
		},
	}
	rawMedia, _ := json.Marshal(mediaPod)
	mediaResp := mutator.admit(context.Background(), &admissionv1.AdmissionRequest{
		UID:       "req-3",
		Namespace: "media",
		Object:    runtime.RawExtension{Raw: rawMedia},
	})
	var mediaOps []jsonPatchOp
	_ = json.Unmarshal(mediaResp.Patch, &mediaOps)
	foundMediaReq := false
	for _, op := range mediaOps {
		if op.Path == "/spec/containers/0/resources/requests/memory" && op.Value == "1152Mi" {
			foundMediaReq = true
		}
	}
	if !foundMediaReq {
		t.Errorf("expected media pod request 1152Mi, ops=%+v", mediaOps)
	}

	// Case 4: Partial coupling ratio (0.25 of 896Mi = 224Mi + 320Mi host = 544Mi).
	partialPod := embedPod.DeepCopy()
	partialPod.Name = "embed-partial"
	partialPod.Annotations = map[string]string{dra.AnnotationGTTCouplingRatio: "0.25"}
	rawPartial, _ := json.Marshal(partialPod)
	partialResp := mutator.admit(context.Background(), &admissionv1.AdmissionRequest{
		UID:       "req-4",
		Namespace: "ai",
		Object:    runtime.RawExtension{Raw: rawPartial},
	})
	var partialOps []jsonPatchOp
	_ = json.Unmarshal(partialResp.Patch, &partialOps)
	foundPartialReq := false
	for _, op := range partialOps {
		if op.Path == "/spec/containers/0/resources/requests/memory" && op.Value == "544Mi" {
			foundPartialReq = true
		}
	}
	if !foundPartialReq {
		t.Errorf("expected partial-coupled pod request 544Mi, ops=%+v", partialOps)
	}
}

func TestLeasePreemptionByPriority(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	arb := newPriorityArbiter(logger, nil, arbiterConfig{
		LeaseBudgetBytes: 1024 * dra.MiB,
	}, nil)

	r1 := arb.acquireLease(context.Background(), LeaseRequest{
		BackendName: "whisper-batch",
		Priority:    dra.PriorityBatch,
		GTTBytes:    768 * dra.MiB,
	}, 5*time.Minute)
	if !r1.Granted {
		t.Fatalf("expected batch lease granted")
	}

	r2 := arb.acquireLease(context.Background(), LeaseRequest{
		BackendName: "embed-interactive",
		Priority:    dra.PriorityInteractive,
		GTTBytes:    768 * dra.MiB,
	}, 5*time.Minute)
	if !r2.Granted || len(r2.Preempted) != 1 || r2.Preempted[0] != "whisper-batch" {
		t.Fatalf("expected interactive lease to preempt batch lease, got %+v", r2)
	}
}
