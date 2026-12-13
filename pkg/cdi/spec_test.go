package cdi

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/janpuc/amd-apu-dra-driver/pkg/drm"
)

func TestWriteAndDeleteClaimSpec(t *testing.T) {
	tmp := t.TempDir()
	cdiDir := filepath.Join(tmp, "cdi")
	layerLib := filepath.Join(tmp, "libvk_amd_apu_dra.so")
	layerJSON := filepath.Join(tmp, "VkLayer_amd_apu_dra.json")
	if err := os.WriteFile(layerLib, []byte("fake-so"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(layerJSON, []byte(`{"file_format_version":"1.2.0"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	w := NewWriter(cdiDir, "apu.amd.com")
	id, err := w.WriteClaimSpec(ClaimSpecParams{
		DriverName: "apu.amd.com",
		NodeName:   "node-0",
		ClaimUID:   "claim-123",
		ShareID:    "share-abc",
		Device: drm.Device{
			Name:        "apu-0-128",
			CardName:    "card0",
			RenderName:  "renderD128",
			CardPath:    "/dev/dri/card0",
			RenderPath:  "/dev/dri/renderD128",
			KFDPath:     "/dev/kfd",
			CardMajor:   226,
			CardMinor:   0,
			RenderMajor: 226,
			RenderMinor: 128,
			KFDMajor:    237,
			KFDMinor:    0,
			HasKFD:      true,
		},
		GTTLimitBytes:     939524096,
		VRAMLimitBytes:    100663296,
		ComputeUnits:      5,
		VCNSessions:       0,
		Priority:          "interactive",
		InjectVulkanLayer: true,
		HostLayerLibPath:  layerLib,
		HostLayerJSONPath: layerJSON,
	})
	if err != nil {
		t.Fatalf("WriteClaimSpec failed: %v", err)
	}
	if id != "apu.amd.com/apu=claim-123-share-abc" {
		t.Fatalf("unexpected CDI ID %q", id)
	}

	raw, err := os.ReadFile(w.SpecPath("claim-123"))
	if err != nil {
		t.Fatalf("read written CDI spec: %v", err)
	}
	text := string(raw)
	for _, want := range []string{
		"AMD_APU_DRA_GTT_LIMIT_BYTES=939524096",
		"AMD_APU_DRA_VK_LAYER_ENABLE=1",
		"AMD_APU_DRA_QUEUE_PRIORITY=normal",
		ContainerLayerLibPath,
		ContainerLayerManifestPath,
		"/dev/dri/renderD128",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("CDI spec missing %q:\n%s", want, text)
		}
	}

	if err := w.DeleteClaimSpec("claim-123"); err != nil {
		t.Fatalf("DeleteClaimSpec failed: %v", err)
	}
	if _, err := os.Stat(w.SpecPath("claim-123")); !os.IsNotExist(err) {
		t.Fatalf("expected CDI spec removed")
	}
}
