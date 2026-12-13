package drm

import (
	"bufio"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// PodUsage holds aggregated per-pod amdgpu fdinfo telemetry.
type PodUsage struct {
	PodUID           string
	GTTBytes         uint64
	VRAMBytes        uint64
	ComputeSeconds   float64
	VCNSeconds       float64
	GFXSeconds       float64
	ActiveDRMClients int
}

// FDInfoOptions overrides host /proc and /sys/fs/cgroup paths for testing.
type FDInfoOptions struct {
	ProcDir   string
	CgroupDir string
	// AllowedPodUIDs restricts scanning to the given lowercase pod UIDs when non-nil.
	// Passing an empty non-nil map skips all /proc scanning on nodes with no GPU pods.
	AllowedPodUIDs map[string]struct{}
}

func (o FDInfoOptions) withDefaults() FDInfoOptions {
	if o.ProcDir == "" {
		o.ProcDir = "/proc"
	}
	if o.CgroupDir == "" {
		o.CgroupDir = "/sys/fs/cgroup"
	}
	return o
}

type drmClientKey struct {
	pdev     string
	clientID string
}

type drmClientSample struct {
	gttBytes   uint64
	vramBytes  uint64
	computeNs  uint64
	decNs      uint64
	encNs      uint64
	gfxNs      uint64
	hasMetrics bool
}

var podUIDPattern = regexp.MustCompile(`pod([0-9a-fA-F]{8}[-_][0-9a-fA-F]{4}[-_][0-9a-fA-F]{4}[-_][0-9a-fA-F]{4}[-_][0-9a-fA-F]{12})`)

// ExtractPodUID extracts a canonical hyphenated Kubernetes pod UID from a cgroup path.
func ExtractPodUID(cgroupPath string) (string, bool) {
	m := podUIDPattern.FindStringSubmatch(cgroupPath)
	if len(m) != 2 {
		return "", false
	}
	return strings.ToLower(strings.ReplaceAll(m[1], "_", "-")), true
}

// CollectPodUsage scans pod cgroups and /proc/<pid>/fdinfo/* to gather per-pod amdgpu metrics.
// Clients are deduplicated by (drm-pdev, drm-client-id) per pod so duplicate fds to the same
// DRM client are never double-counted.
func CollectPodUsage(opts FDInfoOptions) (map[string]PodUsage, error) {
	opts = opts.withDefaults()

	if opts.AllowedPodUIDs != nil && len(opts.AllowedPodUIDs) == 0 {
		return map[string]PodUsage{}, nil
	}

	podPIDs, err := discoverPodPIDsFromCgroups(opts.CgroupDir, opts.AllowedPodUIDs)
	if err != nil || len(podPIDs) == 0 {
		// Fallback to scanning /proc/<pid>/cgroup only when kubepods hierarchy is unavailable.
		if err != nil {
			podPIDs = discoverPodPIDsFromProc(opts.ProcDir, opts.AllowedPodUIDs)
		}
	}

	result := make(map[string]PodUsage)
	for podUID, pids := range podPIDs {
		seenClients := make(map[drmClientKey]drmClientSample)
		for _, pid := range pids {
			fdDir := filepath.Join(opts.ProcDir, pid, "fd")
			fdinfoDir := filepath.Join(opts.ProcDir, pid, "fdinfo")

			// Fast path on live Linux /proc: inspect /proc/<pid>/fd symlinks first so we only
			// open fdinfo for /dev/dri/* descriptors instead of sockets and regular files.
			if fdEntries, fdErr := os.ReadDir(fdDir); fdErr == nil {
				for _, entry := range fdEntries {
					target, err := os.Readlink(filepath.Join(fdDir, entry.Name()))
					if err != nil || !strings.HasPrefix(target, "/dev/dri/") {
						continue
					}
					key, sample, ok := ParseFDInfoFile(filepath.Join(fdinfoDir, entry.Name()))
					if !ok {
						continue
					}
					if _, exists := seenClients[key]; !exists {
						seenClients[key] = sample
					}
				}
				continue
			}

			entries, err := os.ReadDir(fdinfoDir)
			if err != nil {
				continue
			}
			for _, entry := range entries {
				key, sample, ok := ParseFDInfoFile(filepath.Join(fdinfoDir, entry.Name()))
				if !ok {
					continue
				}
				if _, exists := seenClients[key]; !exists {
					seenClients[key] = sample
				}
			}
		}

		if len(seenClients) == 0 {
			continue
		}

		usage := PodUsage{
			PodUID:           podUID,
			ActiveDRMClients: len(seenClients),
		}
		for _, s := range seenClients {
			usage.GTTBytes += s.gttBytes
			usage.VRAMBytes += s.vramBytes
			usage.ComputeSeconds += float64(s.computeNs) / 1e9
			usage.VCNSeconds += float64(s.decNs+s.encNs) / 1e9
			usage.GFXSeconds += float64(s.gfxNs) / 1e9
		}
		result[podUID] = usage
	}

	return result, nil
}

func discoverPodPIDsFromCgroups(cgroupRoot string, allowed map[string]struct{}) (map[string][]string, error) {
	kubepodsDir := filepath.Join(cgroupRoot, "kubepods")
	if _, err := os.Stat(kubepodsDir); err != nil {
		// Check systemd slice path kubepods.slice
		alt := filepath.Join(cgroupRoot, "kubepods.slice")
		if _, altErr := os.Stat(alt); altErr != nil {
			return nil, err
		}
		kubepodsDir = alt
	}

	podPIDs := make(map[string][]string)
	err := filepath.WalkDir(kubepodsDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			if allowed != nil {
				if podUID, ok := ExtractPodUID(d.Name()); ok {
					if _, keep := allowed[podUID]; !keep {
						return filepath.SkipDir
					}
				}
			}
			return nil
		}
		if d.Name() != "cgroup.procs" {
			return nil
		}
		podUID, ok := ExtractPodUID(path)
		if !ok {
			return nil
		}
		if allowed != nil {
			if _, keep := allowed[podUID]; !keep {
				return nil
			}
		}
		f, err := os.Open(path)
		if err != nil {
			return nil
		}
		defer f.Close()
		scanner := bufio.NewScanner(f)
		for scanner.Scan() {
			pid := strings.TrimSpace(scanner.Text())
			if pid != "" {
				podPIDs[podUID] = append(podPIDs[podUID], pid)
			}
		}
		return nil
	})
	return podPIDs, err
}

func discoverPodPIDsFromProc(procDir string, allowed map[string]struct{}) map[string][]string {
	podPIDs := make(map[string][]string)
	entries, err := os.ReadDir(procDir)
	if err != nil {
		return podPIDs
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if len(name) == 0 || name[0] < '0' || name[0] > '9' {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(procDir, name, "cgroup"))
		if err != nil {
			continue
		}
		if podUID, ok := ExtractPodUID(string(raw)); ok {
			if allowed != nil {
				if _, keep := allowed[podUID]; !keep {
					continue
				}
			}
			podPIDs[podUID] = append(podPIDs[podUID], name)
		}
	}
	return podPIDs
}

// ParseFDInfoFile parses a single Linux /proc/<pid>/fdinfo/<fd> file for amdgpu DRM metrics.
func ParseFDInfoFile(path string) (drmClientKey, drmClientSample, bool) {
	f, err := os.Open(path)
	if err != nil {
		return drmClientKey{}, drmClientSample{}, false
	}
	defer f.Close()

	var (
		isAMDGPU bool
		key      drmClientKey
		sample   drmClientSample
		hasResGTT, hasResVRAM bool
	)

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		colon := strings.IndexByte(line, ':')
		if colon < 0 {
			continue
		}
		k := strings.TrimSpace(line[:colon])
		v := strings.TrimSpace(line[colon+1:])

		switch k {
		case "drm-driver":
			if v == "amdgpu" {
				isAMDGPU = true
			} else {
				return drmClientKey{}, drmClientSample{}, false
			}
		case "drm-pdev":
			key.pdev = v
		case "drm-client-id":
			key.clientID = v
		case "drm-resident-gtt":
			if bytes, ok := parseMemoryValue(v); ok {
				sample.gttBytes = bytes
				hasResGTT = true
				sample.hasMetrics = true
			}
		case "drm-memory-gtt":
			if !hasResGTT {
				if bytes, ok := parseMemoryValue(v); ok {
					sample.gttBytes = bytes
					sample.hasMetrics = true
				}
			}
		case "drm-resident-vram":
			if bytes, ok := parseMemoryValue(v); ok {
				sample.vramBytes = bytes
				hasResVRAM = true
				sample.hasMetrics = true
			}
		case "drm-memory-vram":
			if !hasResVRAM {
				if bytes, ok := parseMemoryValue(v); ok {
					sample.vramBytes = bytes
					sample.hasMetrics = true
				}
			}
		case "drm-engine-compute":
			if ns, ok := parseDurationNs(v); ok {
				sample.computeNs = ns
				sample.hasMetrics = true
			}
		case "drm-engine-dec", "drm-engine-vcn_dec", "drm-engine-vcn_unified":
			if ns, ok := parseDurationNs(v); ok {
				sample.decNs += ns
				sample.hasMetrics = true
			}
		case "drm-engine-enc", "drm-engine-vcn_enc":
			if ns, ok := parseDurationNs(v); ok {
				sample.encNs += ns
				sample.hasMetrics = true
			}
		case "drm-engine-gfx":
			if ns, ok := parseDurationNs(v); ok {
				sample.gfxNs = ns
				sample.hasMetrics = true
			}
		}
	}

	if !isAMDGPU {
		return drmClientKey{}, drmClientSample{}, false
	}
	if key.clientID == "" {
		key.clientID = path
	}
	return key, sample, true
}

func parseMemoryValue(raw string) (uint64, bool) {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return 0, false
	}
	n, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil {
		return 0, false
	}
	if len(fields) == 1 {
		return n, true
	}
	switch fields[1] {
	case "B":
		return n, true
	case "KiB", "kB":
		return n * 1024, true
	case "MiB", "MB":
		return n * 1024 * 1024, true
	case "GiB", "GB":
		return n * 1024 * 1024 * 1024, true
	default:
		return n, true
	}
}

func parseDurationNs(raw string) (uint64, bool) {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return 0, false
	}
	n, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil {
		return 0, false
	}
	if len(fields) > 1 {
		switch fields[1] {
		case "us":
			return n * 1000, true
		case "ms":
			return n * 1000 * 1000, true
		case "s":
			return n * 1000 * 1000 * 1000, true
		}
	}
	return n, true
}
