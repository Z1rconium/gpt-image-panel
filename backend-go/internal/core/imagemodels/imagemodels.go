package imagemodels

import (
	"fmt"
	"strings"
)

const MaxPromptChars = 32000

var (
	BaseImageQualities = []string{"auto", "low", "medium", "high"}
	Image25Models      = map[string]bool{
		"gpt-image-2.5-flare":               true,
		"gpt-image-2.5-flare-2026-09-08":    true,
		"gpt-image-2.5-sunburst":            true,
		"gpt-image-2.5-sunburst-2026-09-08": true,
	}
	Image26Models = map[string]bool{
		"gpt-image-2.6-flare":               true,
		"gpt-image-2.6-flare-2026-11-04":    true,
		"gpt-image-2.6-sunburst":            true,
		"gpt-image-2.6-sunburst-2026-11-04": true,
	}
)

// IsImage26 reports whether model is a GPT Image 2.6 model.
func IsImage26(model string) bool {
	return Image26Models[strings.TrimSpace(model)]
}

// IsImage25 reports whether model is a GPT Image 2.5 model.
func IsImage25(model string) bool {
	return Image25Models[strings.TrimSpace(model)]
}

// ImageQualities returns allowed quality strings for model.
func ImageQualities(model string) []string {
	out := append([]string(nil), BaseImageQualities...)
	if IsImage25(model) || IsImage26(model) {
		out = append(out, "xhigh", "max")
	}
	return out
}

// ValidateImageModelOptions checks quality and apiPath compatibility for model.
func ValidateImageModelOptions(model, quality, apiPath string) error {
	allowed := false
	for _, q := range ImageQualities(model) {
		if q == quality {
			allowed = true
			break
		}
	}
	if !allowed {
		return fmt.Errorf("quality '%s' is not supported for model '%s'", quality, model)
	}
	if (IsImage25(model) || IsImage26(model)) && apiPath != "/v1/images/generations" && apiPath != "/v1/images/edits" {
		return fmt.Errorf("GPT Image 2.5/2.6 requires /v1/images/generations or /v1/images/edits")
	}
	return nil
}
