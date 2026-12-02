package settings

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strconv"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	coreerrors "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	settingsschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/settings"
)

const maskedOverallSecretValue = "********"

func maskOverallConfigValue(value string, isSecret bool) string {
	if !isSecret {
		return value
	}
	if value != "" {
		return maskedOverallSecretValue
	}
	return ""
}

func typedOverallValue(spec config.OverallConfigSpec, raw string) any {
	switch spec.Type {
	case config.ConfigTypeBool:
		b, err := config.ParseBool(raw)
		if err != nil {
			return false
		}
		return b
	case config.ConfigTypeInt:
		i, err := strconv.Atoi(raw)
		if err != nil {
			return 0
		}
		return i
	default:
		return raw
	}
}

func serializeOverallConfig(rows map[string]config.OverallConfigRow, restartRequiredNames []string) settingsschema.OverallConfigResponse {
	items := make([]settingsschema.OverallConfigItem, 0, len(config.OverallConfigRegistry))
	for _, spec := range config.OverallConfigRegistry {
		if spec.ExposedInSettings || !spec.ExposedInOverallConfig {
			continue
		}
		var rowPtr *config.OverallConfigRow
		var rowCopy config.OverallConfigRow
		if r, ok := rows[spec.Name]; ok {
			rowCopy = r
			rowPtr = &rowCopy
		}
		rawVal, source := config.EffectiveOverallValue(spec, rowPtr, os.Getenv)
		typed := typedOverallValue(spec, rawVal)
		var valOut any = typed
		if spec.Secret && rawVal != "" {
			valOut = maskedOverallSecretValue
		}

		var ovMasked *string
		hasOverride := false
		if rowPtr != nil && rowPtr.OverrideValue != nil {
			hasOverride = true
			m := maskOverallConfigValue(*rowPtr.OverrideValue, spec.Secret)
			ovMasked = &m
		}
		var updatedAt *string
		if rowPtr != nil && rowPtr.UpdatedAt != "" {
			u := rowPtr.UpdatedAt
			updatedAt = &u
		}
		var ovUpdatedAt *string
		if rowPtr != nil && rowPtr.OverrideUpdatedAt != nil {
			u := *rowPtr.OverrideUpdatedAt
			ovUpdatedAt = &u
		}
		envVal := ""
		isEnvSet := false
		if rowPtr != nil {
			envVal = rowPtr.EnvValue
			isEnvSet = rowPtr.IsEnvSet
		}

		items = append(items, settingsschema.OverallConfigItem{
			Name:                spec.Name,
			Type:                string(spec.Type),
			Group:               spec.Group,
			Description:         spec.Description,
			Value:               valOut,
			ValueMasked:         maskOverallConfigValue(rawVal, spec.Secret),
			EnvValueMasked:      maskOverallConfigValue(envVal, spec.Secret),
			OverrideValueMasked: ovUpdatedOrMasked(ovMasked),
			Source:              source,
			IsEnvSet:            isEnvSet,
			HasOverride:         hasOverride,
			Secret:              spec.Secret,
			HotReload:           spec.HotReload && !spec.RestartRequired && !spec.BuildOnly,
			RestartRequired:     spec.RestartRequired,
			BuildOnly:           spec.BuildOnly,
			StartupOnly:         spec.StartupOnly,
			UpdatedAt:           updatedAt,
			OverrideUpdatedAt:   ovUpdatedAt,
		})
	}
	if restartRequiredNames == nil {
		restartRequiredNames = []string{}
	}
	return settingsschema.OverallConfigResponse{
		Items:                items,
		RestartRequiredNames: restartRequiredNames,
	}
}

func ovUpdatedOrMasked(p *string) *string {
	return p
}

// GetOverallConfig returns exposed overall_config_values rows.
func (s *Service) GetOverallConfig(ctx context.Context) (settingsschema.OverallConfigResponse, error) {
	rows, err := s.db.ListOverallConfigValues(ctx)
	if err != nil {
		return settingsschema.OverallConfigResponse{}, err
	}
	return serializeOverallConfig(rows, nil), nil
}

// UpdateOverallConfig validates, persists, and hot-reloads overall_config_values overrides.
func (s *Service) UpdateOverallConfig(ctx context.Context, req *settingsschema.OverallConfigUpdateRequest) (settingsschema.OverallConfigResponse, error) {
	currentRows, err := s.db.ListOverallConfigValues(ctx)
	if err != nil {
		return settingsschema.OverallConfigResponse{}, err
	}

	updates := make(map[string]*string)
	updateOrder := make([]string, 0, len(req.Updates))
	seen := make(map[string]bool, len(req.Updates))
	for _, item := range req.Updates {
		if seen[item.Name] {
			return settingsschema.OverallConfigResponse{}, &coreerrors.DomainError{
				Status: http.StatusUnprocessableEntity,
				Detail: fmt.Sprintf("Duplicate config name: %s", item.Name),
			}
		}
		seen[item.Name] = true
		spec, ok := config.OverallConfigByName[item.Name]
		if !ok || spec.ExposedInSettings || !spec.ExposedInOverallConfig {
			return settingsschema.OverallConfigResponse{}, &coreerrors.DomainError{
				Status: http.StatusUnprocessableEntity,
				Detail: fmt.Sprintf("Unknown config name: %s", item.Name),
			}
		}
		if spec.StartupOnly {
			return settingsschema.OverallConfigResponse{}, &coreerrors.DomainError{
				Status: http.StatusUnprocessableEntity,
				Detail: fmt.Sprintf("%s can only be configured at process startup", item.Name),
			}
		}
		if item.ClearOverride {
			updates[item.Name] = nil
			updateOrder = append(updateOrder, item.Name)
			continue
		}
		if spec.Secret && item.Value != nil && *item.Value == maskedOverallSecretValue {
			continue
		}
		if item.Value == nil {
			return settingsschema.OverallConfigResponse{}, &coreerrors.DomainError{
				Status: http.StatusUnprocessableEntity,
				Detail: fmt.Sprintf("value is required for %s", item.Name),
			}
		}
		norm, nerr := config.NormalizeSecretOverride(spec, *item.Value)
		if nerr != nil {
			return settingsschema.OverallConfigResponse{}, &coreerrors.DomainError{
				Status: http.StatusUnprocessableEntity,
				Detail: fmt.Sprintf("%s: %s", item.Name, nerr.Error()),
				Err:    nerr,
			}
		}
		normCopy := norm
		updates[item.Name] = &normCopy
		updateOrder = append(updateOrder, item.Name)
	}

	projected := make(map[string]config.OverallConfigRow, len(currentRows))
	for k, v := range currentRows {
		projected[k] = v
	}
	for name, val := range updates {
		r := projected[name]
		r.Name = name
		r.OverrideValue = val
		projected[name] = r
	}
	if err := config.ValidateEffectiveSecurity(projected, os.Getenv); err != nil {
		return settingsschema.OverallConfigResponse{}, &coreerrors.DomainError{
			Status: http.StatusUnprocessableEntity,
			Detail: err.Error(),
			Err:    err,
		}
	}

	rows, err := s.db.SaveOverallConfigOverrides(ctx, updates, s.now())
	if err != nil {
		return settingsschema.OverallConfigResponse{}, err
	}
	if s.reloadOverallConfig != nil {
		if err := s.reloadOverallConfig(ctx, false); err != nil {
			return settingsschema.OverallConfigResponse{}, err
		}
	}

	restartRequired := make([]string, 0)
	for _, name := range updateOrder {
		spec := config.OverallConfigByName[name]
		if spec.RestartRequired || spec.BuildOnly {
			restartRequired = append(restartRequired, name)
		}
	}
	return serializeOverallConfig(rows, restartRequired), nil
}
