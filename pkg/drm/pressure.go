package drm

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// HostMemorySnapshot captures host RAM availability and Linux PSI memory pressure.
type HostMemorySnapshot struct {
	MemTotalBytes     uint64
	MemAvailableBytes uint64
	MemFreeBytes      uint64
	PSISomeAvg10      float64
	PSISomeAvg60      float64
	PSISomeAvg300     float64
	PSIFullAvg10      float64
	PSIFullAvg60      float64
	PSIFullAvg300     float64
	PSIAvailable      bool
}

// ReadHostMemory reads /proc/meminfo and /proc/pressure/memory.
func ReadHostMemory(procDir string) (HostMemorySnapshot, error) {
	if procDir == "" {
		procDir = "/proc"
	}
	var snap HostMemorySnapshot

	if err := parseMemInfo(filepath.Join(procDir, "meminfo"), &snap); err != nil {
		return snap, err
	}
	if err := parsePSIMemory(filepath.Join(procDir, "pressure", "memory"), &snap); err == nil {
		snap.PSIAvailable = true
	}
	return snap, nil
}

func parseMemInfo(path string, snap *HostMemorySnapshot) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 2 {
			continue
		}
		val, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}
		bytes := val
		if len(fields) >= 3 && strings.EqualFold(fields[2], "kB") {
			bytes = val * 1024
		}
		switch fields[0] {
		case "MemTotal:":
			snap.MemTotalBytes = bytes
		case "MemAvailable:":
			snap.MemAvailableBytes = bytes
		case "MemFree:":
			snap.MemFreeBytes = bytes
		}
	}
	return scanner.Err()
}

func parsePSIMemory(path string, snap *HostMemorySnapshot) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 4 {
			continue
		}
		kind := fields[0]
		for _, kv := range fields[1:] {
			parts := strings.SplitN(kv, "=", 2)
			if len(parts) != 2 {
				continue
			}
			v, err := strconv.ParseFloat(parts[1], 64)
			if err != nil {
				continue
			}
			switch kind + ":" + parts[0] {
			case "some:avg10":
				snap.PSISomeAvg10 = v
			case "some:avg60":
				snap.PSISomeAvg60 = v
			case "some:avg300":
				snap.PSISomeAvg300 = v
			case "full:avg10":
				snap.PSIFullAvg10 = v
			case "full:avg60":
				snap.PSIFullAvg60 = v
			case "full:avg300":
				snap.PSIFullAvg300 = v
			}
		}
	}
	return scanner.Err()
}
