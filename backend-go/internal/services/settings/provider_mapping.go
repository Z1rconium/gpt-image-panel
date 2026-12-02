package settings

import (
	"fmt"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/providermapping"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/redaction"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/upstream"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/provider"
	settingsschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/settings"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/validate"
)

const (
	maxMappingPreviewChars = 160
	maxMappingErrors       = 24
)

// GetProviderMappingPrompt returns the authoring prompt for declarative provider mappings.
func (s *Service) GetProviderMappingPrompt() settingsschema.ProviderMappingPromptResponse {
	return settingsschema.ProviderMappingPromptResponse{
		Prompt: providermapping.BuildProviderMappingPrompt(),
	}
}

func previewValue(v any) string {
	var text string
	if str, ok := v.(string); ok {
		text = str
	} else if b, err := utils.MarshalNoEscapeHTML(v); err == nil {
		text = string(b)
	} else {
		text = fmt.Sprint(v)
	}
	redacted := redaction.RedactSensitiveText(text)
	runes := []rune(redacted)
	if len(runes) > maxMappingPreviewChars {
		return string(runes[:maxMappingPreviewChars])
	}
	return redacted
}

func fieldResult(found bool, value, source, detail *string) settingsschema.ProviderMappingFieldResult {
	return settingsschema.ProviderMappingFieldResult{
		Found:  found,
		Value:  value,
		Source: source,
		Detail: detail,
	}
}

func strPtrVal(s string) *string {
	return &s
}

func extractTaskID(source any, path *string) string {
	if source == nil || path == nil || *path == "" {
		return ""
	}
	val, err := providermapping.SelectFirst(source, *path)
	if err != nil || val == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(val))
}

func renderTemplateOffline(tpl *string, taskID string) string {
	if tpl == nil || *tpl == "" || taskID == "" {
		return ""
	}
	rendered, err := upstream.RenderURLTemplate(*tpl, taskID)
	if err != nil {
		return ""
	}
	return rendered
}

func formatStringListPy(items []string) string {
	quoted := make([]string, len(items))
	for i, s := range items {
		quoted[i] = "'" + s + "'"
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

func simulateExtraction(
	cfg *provider.ResolvedProviderConfig,
	sampleSubmit, samplePoll, sampleResult any,
) *settingsschema.ProviderMappingExtraction {
	notes := []string{}
	syncMode := cfg.Mode == "sync"

	var taskID, statusURL, resultURL, statusValue settingsschema.ProviderMappingFieldResult
	if syncMode {
		taskID = fieldResult(false, nil, nil, strPtrVal("sync mode submits and receives the result in one request"))
		statusURL = fieldResult(false, nil, nil, strPtrVal("sync mode has no status endpoint"))
		statusValue = fieldResult(false, nil, nil, strPtrVal("sync mode has no status endpoint"))
	}

	var pollTaskIDPath *string
	if !syncMode {
		pollTaskIDPath = cfg.Poll.TaskIDPath
	}
	extractedTaskID := extractTaskID(sampleSubmit, pollTaskIDPath)
	if !syncMode && cfg.Poll.TaskIDPath != nil && *cfg.Poll.TaskIDPath != "" {
		if extractedTaskID != "" {
			taskID = fieldResult(true, strPtrVal(previewValue(extractedTaskID)), strPtrVal("submit"), cfg.Poll.TaskIDPath)
		} else {
			taskID = fieldResult(false, nil, nil, strPtrVal(fmt.Sprintf("no task id at %s in the submit sample", *cfg.Poll.TaskIDPath)))
		}
	}

	if !syncMode && cfg.Poll.URLPath != nil && *cfg.Poll.URLPath != "" {
		var raw any
		if sampleSubmit != nil {
			raw, _ = providermapping.SelectFirst(sampleSubmit, *cfg.Poll.URLPath)
		}
		if s, ok := raw.(string); ok && strings.TrimSpace(s) != "" {
			statusURL = fieldResult(true, strPtrVal(previewValue(strings.TrimSpace(s))), strPtrVal("submit"), strPtrVal("poll.url_path "+*cfg.Poll.URLPath))
			if cfg.Poll.TaskIDPath == nil || *cfg.Poll.TaskIDPath == "" {
				statusMsg := "this mapping reads a status URL, not a task id"
				taskID = fieldResult(false, nil, nil, &statusMsg)
			}
		} else {
			statusURL = fieldResult(false, nil, nil, strPtrVal(fmt.Sprintf("no status URL at %s in the submit sample", *cfg.Poll.URLPath)))
		}
	} else if !syncMode {
		if rendered := renderTemplateOffline(cfg.Poll.URLTemplate, extractedTaskID); rendered != "" {
			tpl := ""
			if cfg.Poll.URLTemplate != nil {
				tpl = *cfg.Poll.URLTemplate
			}
			statusURL = fieldResult(true, &rendered, strPtrVal("submit"), strPtrVal("poll.url_template "+tpl))
		} else {
			statusURL = fieldResult(false, nil, nil, strPtrVal("waiting for a task id before poll.url_template can render"))
		}
	}

	if cfg.Result.URLPath != nil && *cfg.Result.URLPath != "" {
		foundRes := false
		for _, pair := range []struct {
			label  string
			sample any
		}{
			{"submit", sampleSubmit},
			{"poll", samplePoll},
		} {
			if pair.sample == nil {
				continue
			}
			if raw, _ := providermapping.SelectFirst(pair.sample, *cfg.Result.URLPath); raw != nil {
				if s, ok := raw.(string); ok && strings.TrimSpace(s) != "" {
					lbl := pair.label
					resultURL = fieldResult(true, strPtrVal(previewValue(strings.TrimSpace(s))), &lbl, strPtrVal("result.url_path "+*cfg.Result.URLPath))
					foundRes = true
					break
				}
			}
		}
		if !foundRes {
			resultURL = fieldResult(false, nil, nil, strPtrVal(fmt.Sprintf("no result URL at %s in the samples", *cfg.Result.URLPath)))
		}
	} else if cfg.Result.TaskIDPath != nil && *cfg.Result.TaskIDPath != "" && cfg.Result.URLTemplate != nil && *cfg.Result.URLTemplate != "" {
		if rendered := renderTemplateOffline(cfg.Result.URLTemplate, extractedTaskID); rendered != "" {
			resultURL = fieldResult(true, &rendered, strPtrVal("submit"), strPtrVal("result.url_template "+*cfg.Result.URLTemplate))
		} else {
			resultURL = fieldResult(false, nil, nil, strPtrVal("waiting for a task id before result.url_template can render"))
		}
	} else {
		detail := "not configured; images are read from the final response"
		if syncMode {
			detail = "images are read from the submit response"
		}
		resultURL = fieldResult(false, nil, nil, &detail)
	}

	if !syncMode && samplePoll != nil {
		raw, _ := providermapping.SelectFirst(samplePoll, cfg.Poll.StatusPath)
		val := ""
		if raw != nil {
			val = strings.TrimSpace(fmt.Sprint(raw))
		}
		if val != "" {
			state := "pending"
			for _, d := range cfg.Poll.Done {
				if d == val {
					state = "done"
					break
				}
			}
			if state == "pending" {
				for _, f := range cfg.Poll.Failed {
					if f == val {
						state = "failed"
						break
					}
				}
			}
			statusValue = fieldResult(
				true,
				strPtrVal(previewValue(val)),
				strPtrVal("poll"),
				strPtrVal(fmt.Sprintf("%s (done=%s, failed=%s)", state, formatStringListPy(cfg.Poll.Done), formatStringListPy(cfg.Poll.Failed))),
			)
		} else {
			statusValue = fieldResult(false, nil, nil, strPtrVal(fmt.Sprintf("no value at %s in the poll sample", cfg.Poll.StatusPath)))
		}
	} else if !syncMode {
		statusValue = fieldResult(false, nil, nil, strPtrVal("paste a poll response sample to verify the status path"))
	}

	var imageCount *int
	imageSamples := []string{}
	sourceLabel := "poll"
	source := samplePoll
	if syncMode {
		sourceLabel = "submit"
		source = sampleSubmit
	} else if sampleResult != nil {
		sourceLabel = "result"
		source = sampleResult
	}

	if source != nil {
		selected, _ := providermapping.SelectAll(source, cfg.Result.ImagesPath)
		var values []string
		for _, item := range selected {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				values = append(values, strings.TrimSpace(s))
			}
		}
		cnt := len(values)
		imageCount = &cnt
		for i := 0; i < len(values) && i < 2; i++ {
			imageSamples = append(imageSamples, previewValue(values[i]))
		}
		if len(values) == 0 {
			notes = append(notes, fmt.Sprintf("no image strings at %s in the %s sample", cfg.Result.ImagesPath, sourceLabel))
		}
	} else if syncMode {
		notes = append(notes, "paste a submit response sample to verify image extraction")
	} else {
		notes = append(notes, "paste a result or poll response sample to verify image extraction")
	}

	imgKind := cfg.Result.ImageKind
	return &settingsschema.ProviderMappingExtraction{
		TaskID:       taskID,
		StatusURL:    statusURL,
		ResultURL:    resultURL,
		StatusValue:  statusValue,
		ImageCount:   imageCount,
		ImageKind:    &imgKind,
		ImageSamples: imageSamples,
		Notes:        notes,
	}
}

// ValidateProviderMapping validates provider_config offline and simulates sample extraction (always HTTP 200).
func (s *Service) ValidateProviderMapping(req *settingsschema.ProviderMappingValidateRequest) settingsschema.ProviderMappingValidateResponse {
	res, err := provider.ResolveProviderConfig(req.ProviderConfig)
	if err != nil {
		var issues []settingsschema.PresetImportIssue
		if ve, ok := err.(*validate.ValidationErrors); ok {
			limit := min(maxMappingErrors, len(ve.Issues))
			for _, iss := range ve.Issues[:limit] {
				p := strings.Join(iss.Loc, ".")
				if p == "" {
					p = "provider_config"
				}
				issues = append(issues, settingsschema.PresetImportIssue{
					Path:    p,
					Message: iss.Msg,
				})
			}
		} else {
			issues = []settingsschema.PresetImportIssue{{
				Path:    "provider_config",
				Message: redaction.RedactSensitiveText(err.Error()),
			}}
		}
		return settingsschema.ProviderMappingValidateResponse{
			Valid:        false,
			Errors:       issues,
			Extraction:   nil,
			Capabilities: map[string]any{},
		}
	}

	var extraction *settingsschema.ProviderMappingExtraction
	if req.SampleSubmit != nil || req.SamplePoll != nil || req.SampleResult != nil {
		extraction = simulateExtraction(res, req.SampleSubmit, req.SamplePoll, req.SampleResult)
	}
	return settingsschema.ProviderMappingValidateResponse{
		Valid:        true,
		Errors:       []settingsschema.PresetImportIssue{},
		Extraction:   extraction,
		Capabilities: res.Capabilities.AsMap(),
	}
}
