package drm

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// DMEMBackend manages kernel cgroup v2 dmem.max / dmem.low limits when CONFIG_CGROUP_DMEM is enabled.
type DMEMBackend struct {
	cgroupRoot string
	available  bool
}

// NewDMEMBackend auto-detects whether the running kernel exposes the cgroup v2 dmem controller.
func NewDMEMBackend(cgroupRoot string) *DMEMBackend {
	if cgroupRoot == "" {
		cgroupRoot = "/sys/fs/cgroup"
	}
	available := detectDMEMController(cgroupRoot)
	return &DMEMBackend{
		cgroupRoot: cgroupRoot,
		available:  available,
	}
}

// Available reports whether CONFIG_CGROUP_DMEM is active on this host.
func (b *DMEMBackend) Available() bool {
	return b != nil && b.available
}

func detectDMEMController(cgroupRoot string) bool {
	data, err := os.ReadFile(filepath.Join(cgroupRoot, "cgroup.controllers"))
	if err != nil {
		return false
	}
	for _, ctrl := range strings.Fields(string(data)) {
		if ctrl == "dmem" {
			return true
		}
	}
	return false
}

// ApplyPodLimits writes drm/<cardName> gtt and vram ceilings into the pod cgroup when dmem is available.
// If dmem is unavailable on the host kernel, it is a safe no-op returning nil.
func (b *DMEMBackend) ApplyPodLimits(podUID, cardName string, gttMaxBytes, vramMaxBytes, vramLowBytes uint64) error {
	if !b.Available() {
		return nil
	}
	podCgroup, err := b.findPodCgroup(podUID)
	if err != nil {
		return err
	}

	var maxLines []string
	if gttMaxBytes > 0 {
		maxLines = append(maxLines, fmt.Sprintf("drm/%s gtt=%d", cardName, gttMaxBytes))
	}
	if vramMaxBytes > 0 {
		maxLines = append(maxLines, fmt.Sprintf("drm/%s vram=%d", cardName, vramMaxBytes))
	}
	if len(maxLines) > 0 {
		maxPath := filepath.Join(podCgroup, "dmem.max")
		if err := os.WriteFile(maxPath, []byte(strings.Join(maxLines, "\n")+"\n"), 0o644); err != nil {
			return fmt.Errorf("write %s: %w", maxPath, err)
		}
	}
	if vramLowBytes > 0 {
		lowPath := filepath.Join(podCgroup, "dmem.low")
		line := fmt.Sprintf("drm/%s vram=%d\n", cardName, vramLowBytes)
		if err := os.WriteFile(lowPath, []byte(line), 0o644); err != nil {
			return fmt.Errorf("write %s: %w", lowPath, err)
		}
	}
	return nil
}

func (b *DMEMBackend) findPodCgroup(podUID string) (string, error) {
	want := strings.ToLower(podUID)
	var found string

	for _, base := range []string{"kubepods", "kubepods.slice"} {
		root := filepath.Join(b.cgroupRoot, base)
		if _, err := os.Stat(root); err != nil {
			continue
		}
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || !d.IsDir() {
				return nil
			}
			if uid, ok := ExtractPodUID(d.Name()); ok && uid == want {
				found = path
				return filepath.SkipAll
			}
			return nil
		})
		if found != "" {
			return found, nil
		}
	}
	return "", fmt.Errorf("pod cgroup not found for UID %s", podUID)
}
