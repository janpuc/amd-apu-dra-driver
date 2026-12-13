package cdi

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/janpuc/amd-apu-dra-driver/pkg/drm"
)

const (
	// CDIVersion is the CDI specification version generated for containerd.
	CDIVersion = "0.6.0"
	// ContainerLayerLibPath is the container mount destination for the Vulkan quota layer library.
	ContainerLayerLibPath = "/usr/local/lib/amd-apu-dra/libvk_amd_apu_dra.so"
	// ContainerLayerManifestPath is the container mount destination for the Vulkan implicit layer manifest.
	ContainerLayerManifestPath = "/etc/vulkan/implicit_layer.d/VkLayer_amd_apu_dra.json"
)

// Spec is a minimal CDI v0.6.0 document structure.
type Spec struct {
	CDIVersion string       `json:"cdiVersion"`
	Kind       string       `json:"kind"`
	Devices    []SpecDevice `json:"devices"`
}

// SpecDevice represents a single CDI device entry.
type SpecDevice struct {
	Name           string         `json:"name"`
	ContainerEdits ContainerEdits `json:"containerEdits"`
}

// ContainerEdits describes device nodes, mounts, and environment variables injected into a container.
type ContainerEdits struct {
	Env         []string     `json:"env,omitempty"`
	DeviceNodes []DeviceNode `json:"deviceNodes,omitempty"`
	Mounts      []Mount      `json:"mounts,omitempty"`
}

// DeviceNode represents a character device node injected by CDI.
type DeviceNode struct {
	Path        string `json:"path"`
	HostPath    string `json:"hostPath,omitempty"`
	Type        string `json:"type,omitempty"`
	Major       int64  `json:"major,omitempty"`
	Minor       int64  `json:"minor,omitempty"`
	Permissions string `json:"permissions,omitempty"`
}

// Mount represents a read-only host bind mount injected by CDI.
type Mount struct {
	HostPath      string   `json:"hostPath"`
	ContainerPath string   `json:"containerPath"`
	Type          string   `json:"type,omitempty"`
	Options       []string `json:"options,omitempty"`
}

// ClaimSpecParams defines the parameters for generating a per-claim CDI spec.
type ClaimSpecParams struct {
	DriverName        string
	NodeName          string
	ClaimUID          string
	ShareID           string
	Device            drm.Device
	GTTLimitBytes     int64
	VRAMLimitBytes    int64
	ComputeUnits      int64
	VCNSessions       int64
	Priority          string
	InjectVulkanLayer bool
	HostLayerLibPath  string
	HostLayerJSONPath string
}

// Writer manages stateless per-claim CDI spec files in /run/cdi.
type Writer struct {
	CDIDir     string
	DriverName string
}

// NewWriter creates a CDI writer targeting cdiDir.
func NewWriter(cdiDir, driverName string) *Writer {
	if cdiDir == "" {
		cdiDir = "/run/cdi"
	}
	return &Writer{
		CDIDir:     cdiDir,
		DriverName: driverName,
	}
}

// Kind returns the CDI vendor/class string for this driver.
func (w *Writer) Kind() string {
	return w.DriverName + "/apu"
}

// SpecPath returns the deterministic file path for a claim UID.
func (w *Writer) SpecPath(claimUID string) string {
	safeDriver := strings.ReplaceAll(w.DriverName, "/", "_")
	return filepath.Join(w.CDIDir, fmt.Sprintf("%s-%s.yaml", safeDriver, claimUID))
}

// WriteClaimSpec atomically writes a CDI spec file for a single claim and returns its CDI device ID.
func (w *Writer) WriteClaimSpec(p ClaimSpecParams) (string, error) {
	if err := os.MkdirAll(w.CDIDir, 0o755); err != nil {
		return "", fmt.Errorf("create CDI directory %s: %w", w.CDIDir, err)
	}

	devEntryName := p.ClaimUID
	if p.ShareID != "" {
		devEntryName = fmt.Sprintf("%s-%s", p.ClaimUID, p.ShareID)
	}

	nodes := []DeviceNode{
		{
			Path:        "/dev/dri/" + p.Device.RenderName,
			HostPath:    p.Device.RenderPath,
			Type:        "c",
			Major:       p.Device.RenderMajor,
			Minor:       p.Device.RenderMinor,
			Permissions: "rwm",
		},
		{
			Path:        "/dev/dri/" + p.Device.CardName,
			HostPath:    p.Device.CardPath,
			Type:        "c",
			Major:       p.Device.CardMajor,
			Minor:       p.Device.CardMinor,
			Permissions: "rwm",
		},
	}
	if p.Device.HasKFD {
		nodes = append(nodes, DeviceNode{
			Path:        "/dev/kfd",
			HostPath:    p.Device.KFDPath,
			Type:        "c",
			Major:       p.Device.KFDMajor,
			Minor:       p.Device.KFDMinor,
			Permissions: "rwm",
		})
	}

	priority := p.Priority
	if priority == "" {
		priority = "interactive"
	}
	queuePriority := queuePriorityForTier(priority)

	env := []string{
		"AMD_APU_DRA_DRIVER=" + w.DriverName,
		"AMD_APU_DRA_NODE=" + p.NodeName,
		"AMD_APU_DRA_CLAIM_UID=" + p.ClaimUID,
		fmt.Sprintf("AMD_APU_DRA_GTT_LIMIT_BYTES=%d", p.GTTLimitBytes),
		fmt.Sprintf("AMD_APU_DRA_VRAM_LIMIT_BYTES=%d", p.VRAMLimitBytes),
		fmt.Sprintf("AMD_APU_DRA_COMPUTE_UNITS=%d", p.ComputeUnits),
		fmt.Sprintf("AMD_APU_DRA_VCN_SESSIONS=%d", p.VCNSessions),
		"AMD_APU_DRA_PRIORITY=" + priority,
		"AMD_APU_DRA_QUEUE_PRIORITY=" + queuePriority,
	}

	var mounts []Mount
	if p.InjectVulkanLayer && p.HostLayerLibPath != "" && p.HostLayerJSONPath != "" {
		if fileExists(p.HostLayerLibPath) && fileExists(p.HostLayerJSONPath) {
			mounts = append(mounts,
				Mount{
					HostPath:      p.HostLayerLibPath,
					ContainerPath: ContainerLayerLibPath,
					Type:          "bind",
					Options:       []string{"ro", "nosuid", "nodev", "bind"},
				},
				Mount{
					HostPath:      p.HostLayerJSONPath,
					ContainerPath: ContainerLayerManifestPath,
					Type:          "bind",
					Options:       []string{"ro", "nosuid", "nodev", "bind"},
				},
			)
			env = append(env, "AMD_APU_DRA_VK_LAYER_ENABLE=1")
		}
	}

	spec := Spec{
		CDIVersion: CDIVersion,
		Kind:       w.Kind(),
		Devices: []SpecDevice{
			{
				Name: devEntryName,
				ContainerEdits: ContainerEdits{
					Env:         env,
					DeviceNodes: nodes,
					Mounts:      mounts,
				},
			},
		},
	}

	raw, err := yaml.Marshal(spec)
	if err != nil {
		return "", fmt.Errorf("marshal CDI spec: %w", err)
	}

	target := w.SpecPath(p.ClaimUID)
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return "", fmt.Errorf("write temp CDI spec %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("rename CDI spec %s: %w", target, err)
	}

	return fmt.Sprintf("%s=%s", w.Kind(), devEntryName), nil
}

// DeleteClaimSpec removes the CDI spec file for claimUID if present.
func (w *Writer) DeleteClaimSpec(claimUID string) error {
	target := w.SpecPath(claimUID)
	if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove CDI spec %s: %w", target, err)
	}
	return nil
}

func queuePriorityForTier(tier string) string {
	switch strings.ToLower(tier) {
	case "batch":
		return "low"
	case "realtime":
		return "high"
	default:
		return "normal"
	}
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}
