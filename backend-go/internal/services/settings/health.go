package settings

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	coreerrors "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/redaction"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/secrets"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/validators"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/r2"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/upstream"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/provider"
	settingsschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/settings"
	settingsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
)

var healthStatusRank = map[string]int{
	"ok":      0,
	"warning": 1,
	"error":   2,
}

func maxHealthStatus(checks []settingsschema.PresetHealthCheck) string {
	if len(checks) == 0 {
		return "error"
	}
	best := "ok"
	for _, c := range checks {
		if healthStatusRank[c.Status] > healthStatusRank[best] {
			best = c.Status
		}
	}
	return best
}

func presetHealthStatus(checks []settingsschema.PresetHealthCheck) string {
	var blocking []settingsschema.PresetHealthCheck
	for _, c := range checks {
		if c.Name != "upstream_probe" {
			blocking = append(blocking, c)
		}
	}
	if len(blocking) == 0 {
		return "ok"
	}
	return maxHealthStatus(blocking)
}

func getEffectivePresetAPIKey(cfg *config.Config, preset settingsstore.PresetRecord) (string, error) {
	secretID := strings.TrimSpace(preset.APIKey)
	if secretID == "" {
		return "", &coreerrors.DomainError{Status: http.StatusUnprocessableEntity, Detail: "API credential is not configured"}
	}
	reg, err := secrets.NewRegistry(cfg, nil)
	if err != nil {
		return "", &coreerrors.DomainError{Status: http.StatusUnprocessableEntity, Detail: err.Error(), Err: err}
	}
	envVar, isEnv := secrets.GetEnvVarRefName(secretID)
	resolved, err := reg.ResolveSecretReference(secretID, secrets.PurposeUpstreamAPI, preset.APIURL, "API Key")
	if err != nil {
		return "", &coreerrors.DomainError{Status: http.StatusUnprocessableEntity, Detail: err.Error(), Err: err}
	}
	if resolved == "" {
		if isEnv && envVar != "" {
			return "", &coreerrors.DomainError{
				Status: http.StatusUnprocessableEntity,
				Detail: fmt.Sprintf("API Key environment variable %s is not set or empty. Set it in the server environment.", envVar),
			}
		}
		return "", &coreerrors.DomainError{Status: http.StatusUnprocessableEntity, Detail: "API credential is not configured"}
	}
	return resolved, nil
}

// CheckPresetHealth validates preset config, SSRF safety, optional credentials, and probes upstream.
func (s *Service) CheckPresetHealth(ctx context.Context, presetID string, req *settingsschema.CredentialProbeRequest) (settingsschema.PresetHealthResponse, error) {
	cfg := s.cfgStore.Load()
	st, err := s.store.LoadSettings(ctx)
	if err != nil {
		return settingsschema.PresetHealthResponse{}, err
	}
	var preset *settingsstore.PresetRecord
	for i := range st.Presets {
		if st.Presets[i].ID == presetID {
			preset = &st.Presets[i]
			break
		}
	}
	if preset == nil {
		return settingsschema.PresetHealthResponse{}, &coreerrors.DomainError{Status: http.StatusNotFound, Detail: "Preset not found"}
	}

	var checks []settingsschema.PresetHealthCheck
	apiURL := strings.TrimRight(preset.APIURL, "/")
	apiPath := preset.APIPath
	apiPathOK := false

	if apipaths.NormalizeProviderKind(preset.ProviderKind) == apipaths.ProviderKindAsyncJSON {
		if len(preset.ProviderConfig) == 0 {
			checks = append(checks, settingsschema.PresetHealthCheck{
				Name:    "provider_config",
				Status:  "error",
				Message: "provider_config is required for async_json providers",
			})
		} else {
			res, perr := provider.ResolveProviderConfig(preset.ProviderConfig)
			if perr != nil {
				checks = append(checks, settingsschema.PresetHealthCheck{
					Name:    "provider_config",
					Status:  "error",
					Message: perr.Error(),
				})
			} else {
				subPath, serr := upstream.RenderSubmitPath(res.Submit.Path, preset.DefaultModel)
				if serr != nil {
					checks = append(checks, settingsschema.PresetHealthCheck{
						Name:    "provider_config",
						Status:  "error",
						Message: serr.Error(),
					})
				} else {
					checks = append(checks, settingsschema.PresetHealthCheck{
						Name:    "provider_config",
						Status:  "ok",
						Message: "Async provider mapping is valid; no task was submitted",
					})
					apiPathOK = true
					apiPath = subPath
				}
			}
		}
	} else {
		allowed := []string{apipaths.DefaultAPIPath, apipaths.ResponsesAPIPath, apipaths.ChatCompletionsAPIPath}
		sort.Strings(allowed)
		isAllowed := false
		for _, a := range allowed {
			if apiPath == a {
				isAllowed = true
				break
			}
		}
		if !isAllowed {
			checks = append(checks, settingsschema.PresetHealthCheck{
				Name:    "api_path",
				Status:  "error",
				Message: "API path is not supported. Allowed paths: " + strings.Join(allowed, ", "),
			})
		} else {
			checks = append(checks, settingsschema.PresetHealthCheck{
				Name:    "api_path",
				Status:  "ok",
				Message: fmt.Sprintf("API path %s is supported", apiPath),
			})
			apiPathOK = true
		}
	}

	urlOK := false
	if apiPathOK {
		if apiURL == "" {
			checks = append(checks, settingsschema.PresetHealthCheck{
				Name:    "api_url",
				Status:  "error",
				Message: "API URL is not configured",
			})
		} else if normURL, uerr := validators.NormalizeUpstreamBaseURL(apiURL); uerr != nil {
			checks = append(checks, settingsschema.PresetHealthCheck{
				Name:    "api_url",
				Status:  "error",
				Message: uerr.Error(),
			})
		} else {
			fullUpstream := apipaths.BuildUpstreamURL(normURL, apiPath)
			_, verr := httpx.PrepareOutgoingURL(fullUpstream, func(u string) error {
				return validators.ValidateUpstreamURL(ctx, u, false, s.lookupIPs)
			})
			if verr != nil {
				checks = append(checks, settingsschema.PresetHealthCheck{
					Name:    "ssrf",
					Status:  "error",
					Message: verr.Error(),
				})
			} else {
				checks = append(checks, settingsschema.PresetHealthCheck{
					Name:    "ssrf",
					Status:  "ok",
					Message: "API URL passed scheme, DNS, and private-IP checks",
				})
				urlOK = true
			}
		}
	}

	if strings.TrimSpace(preset.APIKey) != "" {
		checks = append(checks, settingsschema.PresetHealthCheck{
			Name:    "api_key",
			Status:  "ok",
			Message: "A Secret Registry credential is configured",
		})
	} else {
		checks = append(checks, settingsschema.PresetHealthCheck{
			Name:    "api_key",
			Status:  "error",
			Message: "API key is not configured",
		})
	}

	effectiveKey := ""
	if req != nil && req.UseCredentials {
		var kerr error
		effectiveKey, kerr = getEffectivePresetAPIKey(cfg, *preset)
		if kerr != nil {
			return settingsschema.PresetHealthResponse{}, kerr
		}
	}

	if apiPathOK && urlOK {
		probeRes, perr := upstream.ProbeUpstreamEndpoint(ctx, s.pool, cfg, apiURL, apiPath, effectiveKey)
		if perr != nil {
			checks = append(checks, settingsschema.PresetHealthCheck{
				Name:    "upstream_probe",
				Status:  "error",
				Message: "Upstream probe failed: " + redaction.RedactSensitiveText(perr.Error(), cfg.ActiveSecretValues()...),
			})
		} else {
			pStatus, _ := probeRes["status"].(string)
			pMsg, _ := probeRes["message"].(string)
			if pStatus == "" {
				pStatus = "error"
			}
			checks = append(checks, settingsschema.PresetHealthCheck{
				Name:    "upstream_probe",
				Status:  pStatus,
				Message: pMsg,
			})
		}
	} else {
		checks = append(checks, settingsschema.PresetHealthCheck{
			Name:    "upstream_probe",
			Status:  "warning",
			Message: "Skipped upstream probe because local URL/path validation failed",
		})
	}

	return settingsschema.PresetHealthResponse{
		Status: presetHealthStatus(checks),
		Checks: checks,
	}, nil
}

// CheckR2Health validates R2 settings (without persisting) and optionally probes the remote bucket.
func (s *Service) CheckR2Health(ctx context.Context, req *settingsschema.R2BackupSettingsRequest) (settingsschema.PresetHealthResponse, error) {
	cfg := s.cfgStore.Load()
	reg, err := secrets.NewRegistry(cfg, nil)
	if err != nil {
		return settingsschema.PresetHealthResponse{}, err
	}
	current, err := s.store.LoadR2BackupSettings(ctx)
	if err != nil {
		return settingsschema.PresetHealthResponse{}, err
	}
	draft := applyR2Updates(current, req)
	if ep, _ := draft["endpoint_url"].(string); ep != "" {
		if err := validators.ValidateR2EndpointURL(ctx, ep, true, s.lookupIPs); err != nil {
			return settingsschema.PresetHealthResponse{}, &coreerrors.DomainError{
				Status: http.StatusUnprocessableEntity,
				Detail: err.Error(),
				Err:    err,
			}
		}
	}
	if err := validateR2SecretBindings(reg, draft); err != nil {
		return settingsschema.PresetHealthResponse{}, err
	}
	if req == nil || !req.UseCredentials {
		return settingsschema.PresetHealthResponse{
			Status: "warning",
			Checks: []settingsschema.PresetHealthCheck{
				{
					Name:    "configuration",
					Status:  "ok",
					Message: "R2 configuration and secret bindings are valid",
				},
				{
					Name:    "remote_probe",
					Status:  "warning",
					Message: "Credentialed remote probe was not requested",
				},
			},
		}, nil
	}

	var checks []settingsschema.PresetHealthCheck
	eff, err := r2.ResolveBackupSettings(ctx, cfg, draft, false, true, s.lookupIPs)
	if err != nil {
		checks = append(checks, settingsschema.PresetHealthCheck{
			Name:    "configuration",
			Status:  "error",
			Message: err.Error(),
		})
		return settingsschema.PresetHealthResponse{Status: maxHealthStatus(checks), Checks: checks}, nil
	}
	checks = append(checks, settingsschema.PresetHealthCheck{
		Name:    "configuration",
		Status:  "ok",
		Message: "R2 configuration is complete",
	})

	var client r2.S3Client
	if s.s3ClientFactory != nil {
		client = s.s3ClientFactory(eff, cfg.R2SyncConcurrency)
	} else {
		client = r2.NewHTTPS3Client(eff, cfg.R2SyncConcurrency, nil)
	}
	if client == nil {
		checks = append(checks, settingsschema.PresetHealthCheck{
			Name:    "client",
			Status:  "error",
			Message: "Failed to create S3 client: nil client",
		})
		return settingsschema.PresetHealthResponse{Status: maxHealthStatus(checks), Checks: checks}, nil
	}

	if err := client.HeadBucket(ctx, eff.BucketName); err != nil {
		checks = append(checks, settingsschema.PresetHealthCheck{
			Name:    "head_bucket",
			Status:  "error",
			Message: fmt.Sprintf("HeadBucket failed: %v", err),
		})
		return settingsschema.PresetHealthResponse{Status: maxHealthStatus(checks), Checks: checks}, nil
	}
	checks = append(checks, settingsschema.PresetHealthCheck{
		Name:    "head_bucket",
		Status:  "ok",
		Message: "Bucket exists and credentials can access it",
	})

	if _, err := client.ListObjectsV2(ctx, eff.BucketName, eff.KeyPrefix, "", 1); err != nil {
		checks = append(checks, settingsschema.PresetHealthCheck{
			Name:    "list_prefix",
			Status:  "error",
			Message: fmt.Sprintf("ListObjectsV2 failed: %v", err),
		})
		return settingsschema.PresetHealthResponse{Status: maxHealthStatus(checks), Checks: checks}, nil
	}
	checks = append(checks, settingsschema.PresetHealthCheck{
		Name:    "list_prefix",
		Status:  "ok",
		Message: "Prefix-scoped object listing succeeded",
	})

	var rb [16]byte
	_, _ = rand.Read(rb[:])
	probeKey := eff.KeyPrefix + ".r2-sync-probe-" + hex.EncodeToString(rb[:]) + ".txt"
	if err := client.PutObjectBytes(ctx, eff.BucketName, probeKey, []byte("ok"), "text/plain", nil); err != nil {
		checks = append(checks, settingsschema.PresetHealthCheck{
			Name:    "write_probe",
			Status:  "error",
			Message: fmt.Sprintf("Probe object write failed: %v", err),
		})
		return settingsschema.PresetHealthResponse{Status: maxHealthStatus(checks), Checks: checks}, nil
	}
	checks = append(checks, settingsschema.PresetHealthCheck{
		Name:    "write_probe",
		Status:  "ok",
		Message: "Probe object write succeeded",
	})

	if err := client.DeleteObject(ctx, eff.BucketName, probeKey); err != nil {
		checks = append(checks, settingsschema.PresetHealthCheck{
			Name:    "delete_probe",
			Status:  "warning",
			Message: fmt.Sprintf("Probe object was written but cleanup failed: %v", err),
		})
	} else {
		checks = append(checks, settingsschema.PresetHealthCheck{
			Name:    "delete_probe",
			Status:  "ok",
			Message: "Probe object cleanup succeeded",
		})
	}

	return settingsschema.PresetHealthResponse{
		Status: maxHealthStatus(checks),
		Checks: checks,
	}, nil
}
