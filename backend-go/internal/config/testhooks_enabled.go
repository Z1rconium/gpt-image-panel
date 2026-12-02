//go:build testhooks

package config

import (
	"strconv"
	"strings"
)

func applyTestTimingHooks(cfg *Config, lookup func(string) (string, bool)) {
	if cfg == nil || lookup == nil {
		return
	}
	if raw, ok := lookup("GO_TEST_IMAGE_UNIT_LEASE_SECONDS"); ok {
		if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && n >= 1 {
			cfg.ImageJobUnitLeaseSeconds = n
		}
	}
	if raw, ok := lookup("GO_TEST_IMAGE_UNIT_POLL_INTERVAL_SECONDS"); ok {
		if f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64); err == nil && f > 0 {
			cfg.ImageJobUnitPollIntervalSeconds = f
		}
	}
}
