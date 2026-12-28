package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/janpuc/amd-apu-dra-driver/pkg/dra"
)

// ClaimResolver resolves ResourceClaimTemplates and ResourceClaims for the mutating webhook.
type ClaimResolver interface {
	GetResourceClaimTemplate(ctx context.Context, namespace, name string) (*resourcev1.ResourceClaimTemplate, error)
	GetResourceClaim(ctx context.Context, namespace, name string) (*resourcev1.ResourceClaim, error)
	IsManagedDeviceClass(className string) bool
}

type jsonPatchOp struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value,omitempty"`
}

type podMutator struct {
	logger          *slog.Logger
	resolver        ClaimResolver
	defaultGTTBytes int64
	mutationsTotal  *prometheus.CounterVec
}

func newPodMutator(logger *slog.Logger, resolver ClaimResolver, defaultGTTBytes int64, reg prometheus.Registerer) *podMutator {
	ctr := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "amd_apu_dra_webhook_mutations_total",
		Help: "Total number of pod admission reviews handled by the demand-coupled RAM webhook.",
	}, []string{"result"})
	if reg != nil {
		reg.MustRegister(ctr)
	}
	return &podMutator{
		logger:          logger,
		resolver:        resolver,
		defaultGTTBytes: defaultGTTBytes,
		mutationsTotal:  ctr,
	}
}

func (m *podMutator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 4*1024*1024))
	if err != nil {
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}

	var review admissionv1.AdmissionReview
	if err := json.Unmarshal(body, &review); err != nil {
		http.Error(w, "invalid AdmissionReview JSON", http.StatusBadRequest)
		return
	}
	if review.Request == nil {
		http.Error(w, "missing AdmissionReview.Request", http.StatusBadRequest)
		return
	}

	resp := m.admit(r.Context(), review.Request)
	out := admissionv1.AdmissionReview{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "admission.k8s.io/v1",
			Kind:       "AdmissionReview",
		},
		Response: resp,
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (m *podMutator) admit(ctx context.Context, req *admissionv1.AdmissionRequest) *admissionv1.AdmissionResponse {
	resp := &admissionv1.AdmissionResponse{
		UID:     req.UID,
		Allowed: true,
	}

	var pod corev1.Pod
	if err := json.Unmarshal(req.Object.Raw, &pod); err != nil {
		m.mutationsTotal.WithLabelValues("error").Inc()
		m.logger.Warn("failed to unmarshal pod in webhook", "err", err)
		return resp
	}

	if len(pod.Spec.ResourceClaims) == 0 {
		m.mutationsTotal.WithLabelValues("skipped_no_claims").Inc()
		return resp
	}
	if pod.Annotations != nil && pod.Annotations[dra.AnnotationGTTCoupled] == "true" {
		m.mutationsTotal.WithLabelValues("skipped_already_coupled").Inc()
		return resp
	}

	ns := pod.Namespace
	if ns == "" {
		ns = req.Namespace
	}

	patchBytes, mutated, err := m.buildPodPatch(ctx, ns, &pod)
	if err != nil {
		m.mutationsTotal.WithLabelValues("error").Inc()
		m.logger.Warn("failed to compute demand-coupled GTT patch", "namespace", ns, "pod", pod.Name, "err", err)
		return resp
	}
	if !mutated {
		m.mutationsTotal.WithLabelValues("skipped_unmanaged").Inc()
		return resp
	}

	patchType := admissionv1.PatchTypeJSONPatch
	resp.Patch = patchBytes
	resp.PatchType = &patchType
	m.mutationsTotal.WithLabelValues("mutated").Inc()
	return resp
}

type claimGTTInfo struct {
	gttBytes int64
	priority string
	ratio    float64
}

func parseCouplingRatio(anns map[string]string) (float64, bool) {
	if anns == nil {
		return 1.0, false
	}
	raw, ok := anns[dra.AnnotationGTTCouplingRatio]
	if !ok || strings.TrimSpace(raw) == "" {
		return 1.0, false
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 1.0, false
	}
	if v < 0.0 {
		v = 0.0
	}
	if v > 1.0 {
		v = 1.0
	}
	return v, true
}

func (m *podMutator) buildPodPatch(ctx context.Context, namespace string, pod *corev1.Pod) ([]byte, bool, error) {
	claimInfo := make(map[string]claimGTTInfo)
	var totalPodGTT int64
	derivedPriority := ""

	for _, podClaim := range pod.Spec.ResourceClaims {
		var (
			claimSpec *resourcev1.ResourceClaimSpec
			claimAnns map[string]string
		)
		if podClaim.ResourceClaimTemplateName != nil && *podClaim.ResourceClaimTemplateName != "" {
			tpl, err := m.resolver.GetResourceClaimTemplate(ctx, namespace, *podClaim.ResourceClaimTemplateName)
			if err != nil {
				return nil, false, fmt.Errorf("get ResourceClaimTemplate %s/%s: %w", namespace, *podClaim.ResourceClaimTemplateName, err)
			}
			claimSpec = &tpl.Spec.Spec
			claimAnns = tpl.Spec.ObjectMeta.Annotations
			if len(claimAnns) == 0 {
				claimAnns = tpl.Annotations
			}
		} else if podClaim.ResourceClaimName != nil && *podClaim.ResourceClaimName != "" {
			rc, err := m.resolver.GetResourceClaim(ctx, namespace, *podClaim.ResourceClaimName)
			if err != nil {
				return nil, false, fmt.Errorf("get ResourceClaim %s/%s: %w", namespace, *podClaim.ResourceClaimName, err)
			}
			claimSpec = &rc.Spec
			claimAnns = rc.Annotations
		}
		if claimSpec == nil {
			continue
		}

		gttBytes, cus, vcns, matched := m.extractClaimGTT(claimSpec)
		if !matched || gttBytes <= 0 {
			continue
		}

		prio := ""
		if claimAnns != nil && claimAnns[dra.AnnotationPriority] != "" {
			prio = dra.NormalizePriority(claimAnns[dra.AnnotationPriority])
		} else {
			prio = dra.InferPriority(vcns, cus)
		}
		ratio := 1.0
		if r, ok := parseCouplingRatio(pod.Annotations); ok {
			ratio = r
		} else if r, ok := parseCouplingRatio(claimAnns); ok {
			ratio = r
		}
		coupledBytes := int64(math.Round(float64(gttBytes) * ratio))
		if coupledBytes > 0 && ratio < 1.0 {
			// Round up to nearest MiB for clean Kubernetes quantities.
			coupledBytes = ((coupledBytes + dra.MiB - 1) / dra.MiB) * dra.MiB
		}
		claimInfo[podClaim.Name] = claimGTTInfo{
			gttBytes: coupledBytes,
			priority: prio,
			ratio:    ratio,
		}
		totalPodGTT += coupledBytes
		if derivedPriority == "" || dra.PriorityRank(prio) > dra.PriorityRank(derivedPriority) {
			derivedPriority = prio
		}
	}

	if len(claimInfo) == 0 || len(pod.Spec.Containers) == 0 {
		return nil, false, nil
	}

	// Assign each claim's GTT memory once to the first container that references it
	// (or container 0 if the claim is pod-wide without container-level claims).
	gttPerContainer := make(map[int]int64)
	assignedClaim := make(map[string]bool)

	for ci, c := range pod.Spec.Containers {
		for _, cref := range c.Resources.Claims {
			info, ok := claimInfo[cref.Name]
			if !ok || assignedClaim[cref.Name] {
				continue
			}
			gttPerContainer[ci] += info.gttBytes
			assignedClaim[cref.Name] = true
		}
	}
	for cname, info := range claimInfo {
		if !assignedClaim[cname] {
			gttPerContainer[0] += info.gttBytes
		}
	}

	var ops []jsonPatchOp
	var origTotalMem, effTotalMem int64
	limitRaised := false

	for ci, addGTT := range gttPerContainer {
		if addGTT <= 0 {
			continue
		}
		c := pod.Spec.Containers[ci]
		var origReq int64
		if c.Resources.Requests != nil {
			if q, ok := c.Resources.Requests[corev1.ResourceMemory]; ok {
				origReq = q.Value()
			}
		}
		newReq := origReq + addGTT
		origTotalMem += origReq
		effTotalMem += newReq

		newReqQty := resource.NewQuantity(newReq, resource.BinarySI)
		basePath := fmt.Sprintf("/spec/containers/%d/resources", ci)

		if c.Resources.Requests == nil {
			ops = append(ops, jsonPatchOp{
				Op:    "add",
				Path:  basePath + "/requests",
				Value: map[string]string{"memory": newReqQty.String()},
			})
		} else {
			op := "add"
			if _, exists := c.Resources.Requests[corev1.ResourceMemory]; exists {
				op = "replace"
			}
			ops = append(ops, jsonPatchOp{
				Op:    op,
				Path:  basePath + "/requests/memory",
				Value: newReqQty.String(),
			})
		}

		// Preserve host limits.memory unless it would violate Kubernetes invariant requests <= limits.
		if c.Resources.Limits != nil {
			if limQ, ok := c.Resources.Limits[corev1.ResourceMemory]; ok && limQ.Value() < newReq {
				limitRaised = true
				ops = append(ops, jsonPatchOp{
					Op:    "replace",
					Path:  basePath + "/limits/memory",
					Value: newReqQty.String(),
				})
			}
		}
	}

	// Build annotations patch.
	anns := map[string]string{
		dra.AnnotationGTTCoupled:            "true",
		dra.AnnotationOriginalMemoryRequest: resource.NewQuantity(origTotalMem, resource.BinarySI).String(),
		dra.AnnotationCoupledGTTMemory:      resource.NewQuantity(totalPodGTT, resource.BinarySI).String(),
		dra.AnnotationEffectiveMemoryReq:    resource.NewQuantity(effTotalMem, resource.BinarySI).String(),
	}
	if limitRaised {
		anns[dra.AnnotationMemoryLimitRaised] = "true"
	}
	if pod.Annotations == nil || pod.Annotations[dra.AnnotationPriority] == "" {
		anns[dra.AnnotationPriority] = derivedPriority
	}

	if pod.Annotations == nil {
		ops = append(ops, jsonPatchOp{
			Op:    "add",
			Path:  "/metadata/annotations",
			Value: anns,
		})
	} else {
		for k, v := range anns {
			op := "add"
			if _, exists := pod.Annotations[k]; exists {
				op = "replace"
			}
			ops = append(ops, jsonPatchOp{
				Op:    op,
				Path:  "/metadata/annotations/" + escapeJSONPointer(k),
				Value: v,
			})
		}
	}

	raw, err := json.Marshal(ops)
	if err != nil {
		return nil, false, err
	}
	podLabel := pod.Name
	if podLabel == "" {
		podLabel = pod.GenerateName
	}
	m.logger.Info("coupled DRA gttMemory into pod scheduling memory request",
		"namespace", namespace,
		"pod", podLabel,
		"originalMiB", origTotalMem/dra.MiB,
		"gttMiB", totalPodGTT/dra.MiB,
		"effectiveMiB", effTotalMem/dra.MiB,
		"priority", anns[dra.AnnotationPriority],
		"limitRaised", limitRaised,
	)
	return raw, true, nil
}

func (m *podMutator) extractClaimGTT(spec *resourcev1.ResourceClaimSpec) (gttBytes, cus, vcns int64, matched bool) {
	for _, devReq := range spec.Devices.Requests {
		if devReq.Exactly == nil {
			continue
		}
		if !m.resolver.IsManagedDeviceClass(devReq.Exactly.DeviceClassName) {
			continue
		}
		matched = true
		count := devReq.Exactly.Count
		if count <= 0 {
			count = 1
		}
		reqGTT := m.defaultGTTBytes
		if devReq.Exactly.Capacity != nil && devReq.Exactly.Capacity.Requests != nil {
			if q, ok := devReq.Exactly.Capacity.Requests[dra.CapacityGTTMemory]; ok {
				reqGTT = q.Value()
			}
			if q, ok := devReq.Exactly.Capacity.Requests[dra.CapacityComputeUnits]; ok {
				cus += q.Value() * count
			}
			if q, ok := devReq.Exactly.Capacity.Requests[dra.CapacityVCNSessions]; ok {
				vcns += q.Value() * count
			}
		}
		gttBytes += reqGTT * count
	}
	return gttBytes, cus, vcns, matched
}

func escapeJSONPointer(s string) string {
	s = strings.ReplaceAll(s, "~", "~0")
	return strings.ReplaceAll(s, "/", "~1")
}
