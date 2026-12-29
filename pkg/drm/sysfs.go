package drm

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

const (
	// AMDVendorID is the PCI vendor ID for AMD GPUs.
	AMDVendorID = "0x1002"
)

// Device describes a discovered AMD APU/GPU DRM device on the host.
type Device struct {
	// Name is the DNS-label device name used in ResourceSlices (e.g. apu-0-render128).
	Name string
	// CardName is the DRM card directory name (e.g. card0).
	CardName string
	// RenderName is the DRM render node name (e.g. renderD128).
	RenderName string
	// CardPath is the host device path (e.g. /dev/dri/card0).
	CardPath string
	// RenderPath is the host render device path (e.g. /dev/dri/renderD128).
	RenderPath string
	// KFDPath is /dev/kfd when present on the host.
	KFDPath string

	CardMajor   int64
	CardMinor   int64
	RenderMajor int64
	RenderMinor int64
	KFDMajor    int64
	KFDMinor    int64
	HasKFD      bool

	VendorID     string
	DeviceID     string
	PCIBusID     string
	PCIeRoot     string
	NUMANode     int64
	GTTTotal          uint64
	GTTUsed           uint64
	AllocatedGTT      uint64
	AllocatedGTTKnown bool
	VRAMTotal         uint64
	VRAMUsed     uint64
	VisVRAMTotal uint64
	VisVRAMUsed  uint64
	ComputeUnits int64
	SIMDUnits    int64
}

// DiscoverOptions overrides host filesystem paths for testing.
type DiscoverOptions struct {
	SysClassDRM string
	SysClassKFD string
	DevDir      string
}

func (o DiscoverOptions) withDefaults() DiscoverOptions {
	if o.SysClassDRM == "" {
		o.SysClassDRM = "/sys/class/drm"
	}
	if o.SysClassKFD == "" {
		o.SysClassKFD = "/sys/class/kfd/kfd/topology/nodes"
	}
	if o.DevDir == "" {
		o.DevDir = "/dev"
	}
	return o
}

type kfdNodeInfo struct {
	simdCount      int64
	simdPerCU      int64
	drmRenderMinor int64
}

// DiscoverAMDDevices finds all AMD DRM devices exposed in sysfs.
func DiscoverAMDDevices(opts DiscoverOptions) ([]Device, error) {
	opts = opts.withDefaults()

	kfdByMinor := readKFDTopology(opts.SysClassKFD)

	entries, err := os.ReadDir(opts.SysClassDRM)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", opts.SysClassDRM, err)
	}

	var cards []string
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "card") || strings.Contains(name, "-") {
			continue
		}
		if _, err := strconv.Atoi(strings.TrimPrefix(name, "card")); err != nil {
			continue
		}
		cards = append(cards, name)
	}
	sort.Strings(cards)

	kfdPath := filepath.Join(opts.DevDir, "kfd")
	kfdMaj, kfdMin, hasKFD := statCharDevice(kfdPath)

	var devices []Device
	for _, card := range cards {
		cardDir := filepath.Join(opts.SysClassDRM, card)
		devDir := filepath.Join(cardDir, "device")

		vendor, err := readTrimmed(filepath.Join(devDir, "vendor"))
		if err != nil || !strings.EqualFold(vendor, AMDVendorID) {
			continue
		}

		deviceID, _ := readTrimmed(filepath.Join(devDir, "device"))
		pciBusID := readPCIBusID(devDir)
		pcieRoot := readPCIeRoot(devDir)
		numaNode := readInt64OrDefault(filepath.Join(devDir, "numa_node"), -1)

		renderName, renderMinor := findRenderNode(devDir, opts.SysClassDRM)
		if renderName == "" {
			continue
		}

		cardPath := filepath.Join(opts.DevDir, "dri", card)
		renderPath := filepath.Join(opts.DevDir, "dri", renderName)

		cardMaj, cardMin, cardOK := statCharDevice(cardPath)
		if !cardOK {
			cardMaj = 226
			cardMin, _ = strconv.ParseInt(strings.TrimPrefix(card, "card"), 10, 64)
		}
		rMaj, rMin, renderOK := statCharDevice(renderPath)
		if !renderOK {
			rMaj = 226
			rMin = renderMinor
		} else {
			renderMinor = rMin
		}

		gttTotal, _ := readUint64(filepath.Join(devDir, "mem_info_gtt_total"))
		gttUsed, _ := readUint64(filepath.Join(devDir, "mem_info_gtt_used"))
		vramTotal, _ := readUint64(filepath.Join(devDir, "mem_info_vram_total"))
		vramUsed, _ := readUint64(filepath.Join(devDir, "mem_info_vram_used"))
		visVRAMTotal, _ := readUint64(filepath.Join(devDir, "mem_info_vis_vram_total"))
		visVRAMUsed, _ := readUint64(filepath.Join(devDir, "mem_info_vis_vram_used"))

		var cus, simds int64
		if kfd, ok := kfdByMinor[renderMinor]; ok {
			simds = kfd.simdCount
			if kfd.simdPerCU > 0 {
				cus = kfd.simdCount / kfd.simdPerCU
			}
		}

		cardIdx := strings.TrimPrefix(card, "card")
		devName := fmt.Sprintf("apu-%s-%d", cardIdx, renderMinor)

		d := Device{
			Name:         devName,
			CardName:     card,
			RenderName:   renderName,
			CardPath:     cardPath,
			RenderPath:   renderPath,
			KFDPath:      kfdPath,
			CardMajor:    cardMaj,
			CardMinor:    cardMin,
			RenderMajor:  rMaj,
			RenderMinor:  renderMinor,
			KFDMajor:     kfdMaj,
			KFDMinor:     kfdMin,
			HasKFD:       hasKFD,
			VendorID:     strings.ToLower(vendor),
			DeviceID:     strings.ToLower(deviceID),
			PCIBusID:     pciBusID,
			PCIeRoot:     pcieRoot,
			NUMANode:     numaNode,
			GTTTotal:     gttTotal,
			GTTUsed:      gttUsed,
			VRAMTotal:    vramTotal,
			VRAMUsed:     vramUsed,
			VisVRAMTotal: visVRAMTotal,
			VisVRAMUsed:  visVRAMUsed,
			ComputeUnits: cus,
			SIMDUnits:    simds,
		}
		devices = append(devices, d)
	}

	return devices, nil
}

// RefreshUsage updates dynamic GTT and VRAM usage counters for a discovered device.
func RefreshUsage(d *Device, opts DiscoverOptions) error {
	opts = opts.withDefaults()
	devDir := filepath.Join(opts.SysClassDRM, d.CardName, "device")

	gttTotal, err := readUint64(filepath.Join(devDir, "mem_info_gtt_total"))
	if err != nil {
		return fmt.Errorf("read mem_info_gtt_total for %s: %w", d.CardName, err)
	}
	gttUsed, err := readUint64(filepath.Join(devDir, "mem_info_gtt_used"))
	if err != nil {
		return fmt.Errorf("read mem_info_gtt_used for %s: %w", d.CardName, err)
	}
	vramTotal, err := readUint64(filepath.Join(devDir, "mem_info_vram_total"))
	if err != nil {
		return fmt.Errorf("read mem_info_vram_total for %s: %w", d.CardName, err)
	}
	vramUsed, err := readUint64(filepath.Join(devDir, "mem_info_vram_used"))
	if err != nil {
		return fmt.Errorf("read mem_info_vram_used for %s: %w", d.CardName, err)
	}

	d.GTTTotal = gttTotal
	d.GTTUsed = gttUsed
	d.VRAMTotal = vramTotal
	d.VRAMUsed = vramUsed
	return nil
}

// CheckHealth verifies that the render node exists and sysfs memory counters are readable.
func CheckHealth(d Device, opts DiscoverOptions) error {
	opts = opts.withDefaults()
	if _, err := os.Stat(d.RenderPath); err != nil {
		return fmt.Errorf("render device %s unavailable: %w", d.RenderPath, err)
	}
	devDir := filepath.Join(opts.SysClassDRM, d.CardName, "device")
	gttTotal, err := readUint64(filepath.Join(devDir, "mem_info_gtt_total"))
	if err != nil {
		return fmt.Errorf("sysfs %s unreadable: %w", d.CardName, err)
	}
	if gttTotal == 0 {
		return fmt.Errorf("device %s reports zero GTT capacity", d.CardName)
	}
	return nil
}

func readKFDTopology(kfdNodesDir string) map[int64]kfdNodeInfo {
	out := make(map[int64]kfdNodeInfo)
	entries, err := os.ReadDir(kfdNodesDir)
	if err != nil {
		return out
	}
	for _, entry := range entries {
		propsPath := filepath.Join(kfdNodesDir, entry.Name(), "properties")
		raw, err := os.ReadFile(propsPath)
		if err != nil {
			continue
		}
		var info kfdNodeInfo
		for _, line := range strings.Split(string(raw), "\n") {
			fields := strings.Fields(line)
			if len(fields) != 2 {
				continue
			}
			val, err := strconv.ParseInt(fields[1], 10, 64)
			if err != nil {
				continue
			}
			switch fields[0] {
			case "simd_count":
				info.simdCount = val
			case "simd_per_cu":
				info.simdPerCU = val
			case "drm_render_minor":
				info.drmRenderMinor = val
			}
		}
		if info.drmRenderMinor > 0 {
			out[info.drmRenderMinor] = info
		}
	}
	return out
}

func findRenderNode(devDir, sysClassDRM string) (string, int64) {
	// Primary: /sys/class/drm/cardN/device/drm/renderD*
	drmSub := filepath.Join(devDir, "drm")
	if entries, err := os.ReadDir(drmSub); err == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "renderD") {
				minor, err := strconv.ParseInt(strings.TrimPrefix(e.Name(), "renderD"), 10, 64)
				if err == nil {
					return e.Name(), minor
				}
			}
		}
	}

	// Fallback: match renderD* symlink pointing to the same PCI device in sysClassDRM
	devReal, err := filepath.EvalSymlinks(devDir)
	if err != nil {
		return "", 0
	}
	entries, err := os.ReadDir(sysClassDRM)
	if err != nil {
		return "", 0
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "renderD") {
			continue
		}
		rDevReal, err := filepath.EvalSymlinks(filepath.Join(sysClassDRM, e.Name(), "device"))
		if err != nil {
			continue
		}
		if rDevReal == devReal {
			minor, err := strconv.ParseInt(strings.TrimPrefix(e.Name(), "renderD"), 10, 64)
			if err == nil {
				return e.Name(), minor
			}
		}
	}
	return "", 0
}

func readPCIBusID(devDir string) string {
	uevent, err := os.ReadFile(filepath.Join(devDir, "uevent"))
	if err == nil {
		for _, line := range strings.Split(string(uevent), "\n") {
			if strings.HasPrefix(line, "PCI_SLOT_NAME=") {
				return strings.TrimSpace(strings.TrimPrefix(line, "PCI_SLOT_NAME="))
			}
		}
	}
	resolved, err := filepath.EvalSymlinks(devDir)
	if err == nil {
		return filepath.Base(resolved)
	}
	return ""
}

func readPCIeRoot(devDir string) string {
	resolved, err := filepath.EvalSymlinks(devDir)
	if err != nil {
		return ""
	}
	for _, part := range strings.Split(resolved, string(os.PathSeparator)) {
		if strings.HasPrefix(part, "pci") && strings.Contains(part, ":") {
			return part
		}
	}
	return ""
}

func statCharDevice(path string) (int64, int64, bool) {
	st, err := os.Stat(path)
	if err != nil {
		return 0, 0, false
	}
	raw, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	rdev := uint64(raw.Rdev)
	major := int64((rdev >> 8) & 0xfff)
	minor := int64((rdev & 0xff) | ((rdev >> 12) & 0xfff00))
	return major, minor, true
}

func readTrimmed(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

func readUint64(path string) (uint64, error) {
	s, err := readTrimmed(path)
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(s, 10, 64)
}

func readInt64OrDefault(path string, def int64) int64 {
	s, err := readTrimmed(path)
	if err != nil {
		return def
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return def
	}
	return v
}
