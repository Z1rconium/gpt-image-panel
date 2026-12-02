package main

import (
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
)

const (
	defaultCgroupRoot       = "/sys/fs/cgroup"
	minContainerMemBytes    = int64(128) << 20 // 128 MiB
	maxContainerMemSentinel = int64(1) << 50   // 1 PiB
)

func envNonEmpty(lookup func(string) (string, bool), name string) bool {
	if lookup == nil {
		return false
	}
	v, ok := lookup(name)
	return ok && strings.TrimSpace(v) != ""
}

func envEnabledDefaultTrue(lookup func(string) (string, bool), name string) bool {
	if lookup == nil {
		return true
	}
	v, ok := lookup(name)
	if !ok {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "0", "false", "no", "off":
		return false
	default:
		return true
	}
}

func readTrimmedFile(path string) (string, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(b)), true
}

func detectCgroupMemoryLimitBytes(cgroupRoot string) (int64, bool) {
	if cgroupRoot == "" {
		return 0, false
	}
	candidates := []string{
		filepath.Join(cgroupRoot, "memory.max"),
		filepath.Join(cgroupRoot, "memory", "memory.limit_in_bytes"),
	}
	for _, p := range candidates {
		raw, ok := readTrimmedFile(p)
		if !ok || raw == "" || raw == "max" {
			continue
		}
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < minContainerMemBytes || v >= maxContainerMemSentinel {
			continue
		}
		return v, true
	}
	return 0, false
}

func detectCgroupCPUQuota(cgroupRoot string, hostCPUs int) (int, bool) {
	if cgroupRoot == "" {
		return 0, false
	}
	if hostCPUs < 1 {
		hostCPUs = 1
	}

	// cgroup v2: "<quota> <period>"
	if raw, ok := readTrimmedFile(filepath.Join(cgroupRoot, "cpu.max")); ok {
		fields := strings.Fields(raw)
		if len(fields) == 2 && fields[0] != "max" {
			quota, qErr := strconv.ParseInt(fields[0], 10, 64)
			period, pErr := strconv.ParseInt(fields[1], 10, 64)
			if qErr == nil && pErr == nil && quota > 0 && period > 0 {
				procs := int(quota / period)
				if procs < 1 {
					procs = 1
				}
				if procs > hostCPUs {
					procs = hostCPUs
				}
				return procs, true
			}
		}
	}

	// cgroup v1: cpu.cfs_quota_us / cpu.cfs_period_us
	qRaw, qOK := readTrimmedFile(filepath.Join(cgroupRoot, "cpu", "cpu.cfs_quota_us"))
	pRaw, pOK := readTrimmedFile(filepath.Join(cgroupRoot, "cpu", "cpu.cfs_period_us"))
	if qOK && pOK {
		quota, qErr := strconv.ParseInt(qRaw, 10, 64)
		period, pErr := strconv.ParseInt(pRaw, 10, 64)
		if qErr == nil && pErr == nil && quota > 0 && period > 0 {
			procs := int(quota / period)
			if procs < 1 {
				procs = 1
			}
			if procs > hostCPUs {
				procs = hostCPUs
			}
			return procs, true
		}
	}

	return 0, false
}

// applyContainerRuntimeQuotas detects cgroup v2/v1 CPU and memory limits and configures
// Go's GOMAXPROCS and GOMEMLIMIT (85% of container limit) unless explicitly overridden.
func applyContainerRuntimeQuotas(lookup func(string) (string, bool), cgroupRoot string) (memLimit int64, maxProcs int) {
	if !envEnabledDefaultTrue(lookup, "GO_AUTO_CONTAINER_LIMITS") {
		return 0, 0
	}
	if !envNonEmpty(lookup, "GOMEMLIMIT") {
		if limitBytes, ok := detectCgroupMemoryLimitBytes(cgroupRoot); ok {
			softLimit := int64(float64(limitBytes) * 0.85)
			if softLimit >= minContainerMemBytes {
				debug.SetMemoryLimit(softLimit)
				memLimit = softLimit
			}
		}
	}
	if !envNonEmpty(lookup, "GOMAXPROCS") {
		if quotaProcs, ok := detectCgroupCPUQuota(cgroupRoot, runtime.NumCPU()); ok {
			runtime.GOMAXPROCS(quotaProcs)
			maxProcs = quotaProcs
		}
	}
	return memLimit, maxProcs
}
