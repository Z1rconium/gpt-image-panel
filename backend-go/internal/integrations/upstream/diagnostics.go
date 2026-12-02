package upstream

import (
	"fmt"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
)

func normalizedText(val string) string {
	return strings.ToLower(strings.Join(strings.Fields(val), " "))
}

func normalizedSize(val string) string {
	s := strings.ToLower(strings.TrimSpace(val))
	s = strings.ReplaceAll(s, "×", "x")
	s = strings.ReplaceAll(s, " ", "")
	return s
}

// ImageDiagnostics flags upstream behavior that silently diverged from the requested parameters.
func ImageDiagnostics(
	payload *generation.GenerateRequest,
	apiPath string,
	promptGuard bool,
	sentPrompt string,
	revisedPrompt string,
	reportedSize string,
	reportedQuality string,
	actualSize *[2]int,
) []string {
	codes := []string{}
	revised := normalizedText(revisedPrompt)
	if revised != "" && revised != normalizedText(payload.Prompt) && revised != normalizedText(sentPrompt) {
		if promptGuard {
			codes = append(codes, "prompt_rewritten_despite_guard")
		} else {
			codes = append(codes, "prompt_rewritten")
		}
	}

	if apiPath == apipaths.ResponsesAPIPath || apiPath == apipaths.ChatCompletionsAPIPath {
		if payload.Size != "auto" || payload.Quality != "auto" || payload.OutputFormat != "png" || payload.Background != "auto" {
			codes = append(codes, "params_not_sent")
		}
		return codes
	}

	reqSize := normalizedSize(payload.Size)
	if reqSize != "" && reqSize != "auto" {
		rep := normalizedSize(reportedSize)
		actual := ""
		if actualSize != nil {
			actual = fmt.Sprintf("%dx%d", actualSize[0], actualSize[1])
		}
		if (rep != "" && rep != "auto" && rep != reqSize) || (actual != "" && actual != reqSize) {
			codes = append(codes, "size_ignored")
		}
	}

	reqQ := strings.ToLower(strings.TrimSpace(payload.Quality))
	repQ := strings.ToLower(strings.TrimSpace(reportedQuality))
	if reqQ != "" && reqQ != "auto" && repQ != "" && repQ != "auto" && repQ != reqQ {
		codes = append(codes, "quality_ignored")
	}
	return codes
}
