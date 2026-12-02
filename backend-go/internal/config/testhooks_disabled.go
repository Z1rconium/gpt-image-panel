//go:build !testhooks

package config

func applyTestTimingHooks(*Config, func(string) (string, bool)) {}
