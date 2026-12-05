package main

import (
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"testing"
)

func TestApplyContainerRuntimeQuotasV2(t *testing.T) {
	prevMem := debug.SetMemoryLimit(-1)
	debug.SetMemoryLimit(prevMem)
	prevProcs := runtime.GOMAXPROCS(0)
	t.Cleanup(func() {
		debug.SetMemoryLimit(prevMem)
		runtime.GOMAXPROCS(prevProcs)
	})

	root := t.TempDir()
	// 1 GiB memory.max -> 85% = 912680550 bytes
	if err := os.WriteFile(filepath.Join(root, "memory.max"), []byte("1073741824\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 200ms per 100ms period -> 2 CPUs (capped to host NumCPU)
	if err := os.WriteFile(filepath.Join(root, "cpu.max"), []byte("200000 100000\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	mem, procs := applyContainerRuntimeQuotas(func(string) (string, bool) { return "", false }, root)
	limitV2 := int64(1073741824)
	wantMem := int64(float64(limitV2) * 0.85)
	if mem != wantMem {
		t.Fatalf("memLimit=%d want %d", mem, wantMem)
	}
	wantProcs := min(runtime.NumCPU(), 2)
	if procs != wantProcs || runtime.GOMAXPROCS(0) != wantProcs {
		t.Fatalf("procs=%d runtime=%d want %d", procs, runtime.GOMAXPROCS(0), wantProcs)
	}
}

func TestApplyContainerRuntimeQuotasV1AndOverrides(t *testing.T) {
	prevMem := debug.SetMemoryLimit(-1)
	debug.SetMemoryLimit(prevMem)
	prevProcs := runtime.GOMAXPROCS(0)
	t.Cleanup(func() {
		debug.SetMemoryLimit(prevMem)
		runtime.GOMAXPROCS(prevProcs)
	})

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "memory"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "cpu"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "memory", "memory.limit_in_bytes"), []byte("536870912\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "cpu", "cpu.cfs_quota_us"), []byte("100000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "cpu", "cpu.cfs_period_us"), []byte("100000\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Explicit GOMEMLIMIT/GOMAXPROCS skips auto-tuning.
	mem, procs := applyContainerRuntimeQuotas(func(k string) (string, bool) {
		if k == "GOMEMLIMIT" {
			return "256MiB", true
		}
		if k == "GOMAXPROCS" {
			return "4", true
		}
		return "", false
	}, root)
	if mem != 0 || procs != 0 {
		t.Fatalf("expected explicit env override to skip auto quota, got mem=%d procs=%d", mem, procs)
	}

	// GO_AUTO_CONTAINER_LIMITS=false disables auto-tuning.
	mem, procs = applyContainerRuntimeQuotas(func(k string) (string, bool) {
		if k == "GO_AUTO_CONTAINER_LIMITS" {
			return "false", true
		}
		return "", false
	}, root)
	if mem != 0 || procs != 0 {
		t.Fatalf("expected GO_AUTO_CONTAINER_LIMITS=false to disable, got mem=%d procs=%d", mem, procs)
	}

	// Enabled v1 fallback applies limits.
	mem, procs = applyContainerRuntimeQuotas(func(string) (string, bool) { return "", false }, root)
	limitV1 := int64(536870912)
	wantMem := int64(float64(limitV1) * 0.85)
	if mem != wantMem || procs != 1 {
		t.Fatalf("v1 fallback got mem=%d procs=%d want mem=%d procs=1", mem, procs, wantMem)
	}
}

func TestReadCgroupCPUQuotaCeiling(t *testing.T) {
	v2Root := t.TempDir()
	if err := os.WriteFile(filepath.Join(v2Root, "cpu.max"), []byte("150000 100000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if procs, ok := detectCgroupCPUQuota(v2Root, 8); !ok || procs != 2 {
		t.Fatalf("v2 1.5 CPU got procs=%d ok=%v want 2, true", procs, ok)
	}
	if err := os.WriteFile(filepath.Join(v2Root, "cpu.max"), []byte("50000 100000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if procs, ok := detectCgroupCPUQuota(v2Root, 8); !ok || procs != 1 {
		t.Fatalf("v2 0.5 CPU got procs=%d ok=%v want 1, true", procs, ok)
	}

	v1Root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(v1Root, "cpu"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v1Root, "cpu", "cpu.cfs_quota_us"), []byte("150000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v1Root, "cpu", "cpu.cfs_period_us"), []byte("100000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if procs, ok := detectCgroupCPUQuota(v1Root, 8); !ok || procs != 2 {
		t.Fatalf("v1 1.5 CPU got procs=%d ok=%v want 2, true", procs, ok)
	}
}
