package settings

import (
	"encoding/json"
	"fmt"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/validate"
)

var (
	overallConfigUpdateItemFields = map[string]struct{}{
		"name":           {},
		"value":          {},
		"clear_override": {},
	}
	overallConfigUpdateRequestFields = map[string]struct{}{
		"updates": {},
	}
	providerMappingValidateFields = map[string]struct{}{
		"provider_config": {},
		"sample_submit":   {},
		"sample_poll":     {},
		"sample_result":   {},
	}
)

// OverallConfigItem mirrors backend/app/schemas/overall_config.py:OverallConfigItem.
type OverallConfigItem struct {
	Name                string  `json:"name"`
	Type                string  `json:"type"`
	Group               string  `json:"group"`
	Description         string  `json:"description"`
	Value               any     `json:"value"`
	ValueMasked         string  `json:"value_masked"`
	EnvValueMasked      string  `json:"env_value_masked"`
	OverrideValueMasked *string `json:"override_value_masked"`
	Source              string  `json:"source"`
	IsEnvSet            bool    `json:"is_env_set"`
	HasOverride         bool    `json:"has_override"`
	Secret              bool    `json:"secret"`
	HotReload           bool    `json:"hot_reload"`
	RestartRequired     bool    `json:"restart_required"`
	BuildOnly           bool    `json:"build_only"`
	StartupOnly         bool    `json:"startup_only"`
	UpdatedAt           *string `json:"updated_at"`
	OverrideUpdatedAt   *string `json:"override_updated_at"`
}

// OverallConfigResponse mirrors OverallConfigResponse.
type OverallConfigResponse struct {
	Items                []OverallConfigItem `json:"items"`
	RestartRequiredNames []string            `json:"restart_required_names"`
}

// OverallConfigUpdateItem mirrors OverallConfigUpdateItem.
type OverallConfigUpdateItem struct {
	Name          string  `json:"name"`
	Value         *string `json:"value"`
	ClearOverride bool    `json:"clear_override"`
}

// OverallConfigUpdateRequest mirrors OverallConfigUpdateRequest.
type OverallConfigUpdateRequest struct {
	Updates []OverallConfigUpdateItem `json:"updates"`
}

// DecodeOverallConfigUpdateRequest strictly decodes OverallConfigUpdateRequest.
func DecodeOverallConfigUpdateRequest(raw []byte) (*OverallConfigUpdateRequest, error) {
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		return nil, err
	}
	errs := &validate.ValidationErrors{}
	validate.CheckAllowedFields(obj, overallConfigUpdateRequestFields, nil, errs)
	req := &OverallConfigUpdateRequest{
		Updates: []OverallConfigUpdateItem{},
	}
	if v, exists := obj["updates"]; exists && v != nil {
		arr, ok := v.([]any)
		if !ok {
			errs.Add("Input should be a valid list", "updates")
		} else if len(arr) > 128 {
			errs.Add(fmt.Sprintf("List should have at most 128 items after validation, not %d", len(arr)), "updates")
		} else {
			for idx, itemRaw := range arr {
				prefix := []string{"updates", fmt.Sprintf("%d", idx)}
				sub, ok := itemRaw.(map[string]any)
				if !ok {
					errs.Add("Input should be a valid dictionary or instance of OverallConfigUpdateItem", prefix...)
					continue
				}
				validate.CheckAllowedFields(sub, overallConfigUpdateItemFields, prefix, errs)
				item := OverallConfigUpdateItem{}
				if nv, hasName := sub["name"]; !hasName {
					errs.Add("Field required", append(prefix, "name")...)
				} else if nv == nil {
					errs.Add("Input should be a valid string", append(prefix, "name")...)
				} else if s, ok := validate.AsString(nv, append(prefix, "name"), errs); ok {
					if validate.CheckStringBounds(s, 1, 128, nil, append(prefix, "name"), errs) {
						item.Name = s
					}
				}
				if vv, hasVal := sub["value"]; hasVal && vv != nil {
					switch x := vv.(type) {
					case string:
						s := x
						item.Value = &s
					case bool:
						s := "false"
						if x {
							s = "true"
						}
						item.Value = &s
					case json.Number:
						if _, ierr := x.Int64(); ierr == nil {
							s := x.String()
							item.Value = &s
						} else {
							errs.Add("Input should be a valid string", append(prefix, "value")...)
						}
					default:
						errs.Add("Input should be a valid string", append(prefix, "value")...)
					}
				}
				if cb, ok := parseOptBool(sub, "clear_override", prefix, errs); ok && cb != nil {
					item.ClearOverride = *cb
				} else if cv, exists := sub["clear_override"]; exists && cv == nil {
					errs.Add("Input should be a valid boolean", append(prefix, "clear_override")...)
				}
				if item.ClearOverride && item.Value != nil {
					errs.Add("clear_override cannot be combined with value", prefix...)
				}
				req.Updates = append(req.Updates, item)
			}
		}
	}
	if errs.HasErrors() {
		return nil, errs
	}
	return req, nil
}

// ProviderMappingValidateRequest mirrors backend/app/schemas/provider_mapping.py:ProviderMappingValidateRequest.
type ProviderMappingValidateRequest struct {
	ProviderConfig any `json:"provider_config"`
	SampleSubmit   any `json:"sample_submit"`
	SamplePoll     any `json:"sample_poll"`
	SampleResult   any `json:"sample_result"`
}

// ProviderMappingFieldResult mirrors ProviderMappingFieldResult.
type ProviderMappingFieldResult struct {
	Found  bool    `json:"found"`
	Value  *string `json:"value"`
	Source *string `json:"source"`
	Detail *string `json:"detail"`
}

// ProviderMappingExtraction mirrors ProviderMappingExtraction.
type ProviderMappingExtraction struct {
	TaskID       ProviderMappingFieldResult `json:"task_id"`
	StatusURL    ProviderMappingFieldResult `json:"status_url"`
	ResultURL    ProviderMappingFieldResult `json:"result_url"`
	StatusValue  ProviderMappingFieldResult `json:"status_value"`
	ImageCount   *int                       `json:"image_count"`
	ImageKind    *string                    `json:"image_kind"`
	ImageSamples []string                   `json:"image_samples"`
	Notes        []string                   `json:"notes"`
}

// ProviderMappingValidateResponse mirrors ProviderMappingValidateResponse.
type ProviderMappingValidateResponse struct {
	Valid        bool                       `json:"valid"`
	Errors       []PresetImportIssue        `json:"errors"`
	Extraction   *ProviderMappingExtraction `json:"extraction"`
	Capabilities map[string]any             `json:"capabilities"`
}

// ProviderMappingPromptResponse mirrors ProviderMappingPromptResponse.
type ProviderMappingPromptResponse struct {
	Prompt string `json:"prompt"`
}

// DecodeProviderMappingValidateRequest strictly decodes ProviderMappingValidateRequest.
func DecodeProviderMappingValidateRequest(raw []byte) (*ProviderMappingValidateRequest, error) {
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		return nil, err
	}
	errs := &validate.ValidationErrors{}
	validate.CheckAllowedFields(obj, providerMappingValidateFields, nil, errs)
	if errs.HasErrors() {
		return nil, errs
	}
	return &ProviderMappingValidateRequest{
		ProviderConfig: obj["provider_config"],
		SampleSubmit:   obj["sample_submit"],
		SamplePoll:     obj["sample_poll"],
		SampleResult:   obj["sample_result"],
	}, nil
}
