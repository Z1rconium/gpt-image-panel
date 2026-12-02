// Package agent implements the Agent conversation runtime, tool execution, search citation tracking, and turn SSE streaming.
package agent

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/agentclient"
)

const (
	ToolGenerateImageBatch = "generate_image_batch"
	ToolContinueGeneration = "continue_generation"
	MaxContinueReasonChars = 300
)

var imageIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

const agentInstructionsTemplate = `You are an image-creation agent inside an image workspace. You talk with the user and create or edit images by calling tools. Reply in the user's language.

Tools:
- %s: creates images. Put every image that does not depend on another new image in ONE call (at most %d images per call). To edit or build on an existing image, put <ref id="..."/> for it inside that image's prompt; the system attaches the actual picture for you. A prompt with no <ref/> creates a new image from scratch.
- %s: call it after a batch when the next images depend on images that did not exist before (for example a character sheet first, then scenes that reuse the character). Then call %s again with prompts that use the new <ref/> tags. Do not call it when nothing else is left to create.

Rules:
- Each image prompt must be complete and self-contained: subject, style, composition, text to render. Do not rely on earlier prompts.
- Asset groups list the reference images belonging to an @alias; use their listed refs when the user requests that asset.
- Only use <ref id="..."/> ids that appear in the conversation. Ignore images marked <removed_ref .../>; they are deleted.
- Never write <ref .../> or image ids in your visible reply. In prose, describe images naturally ("the second image from round 2").
- At most %d images can be created per user turn, and at most %d tool rounds. Stop calling tools once the request is satisfied, then give a short summary of what you made.
- If a tool result reports an error for an image, fix the prompt or references and retry once, or explain the problem briefly.
- Ask a short clarifying question instead of generating when the request is genuinely ambiguous.`

// ToolArgumentError indicates model-supplied tool arguments failed validation and should be fed back to the model.
type ToolArgumentError struct {
	Message string
}

func (e *ToolArgumentError) Error() string { return e.Message }

// BatchImage represents one validated image entry in `generate_image_batch`.
type BatchImage struct {
	ID     string
	Prompt string
}

// ContinueRequest represents one validated `continue_generation` call.
type ContinueRequest struct {
	Reason string
}

// BuildInstructions renders the Agent system prompt for maxRounds and optional user preferences.
func BuildInstructions(cfg *config.Config, maxRounds int, userPreferences string) string {
	maxBatch := 4
	maxPerTurn := 12
	if cfg != nil {
		if cfg.AgentMaxImagesPerBatch > 0 {
			maxBatch = cfg.AgentMaxImagesPerBatch
		}
		if cfg.AgentMaxImagesPerTurn > 0 {
			maxPerTurn = cfg.AgentMaxImagesPerTurn
		}
	}
	text := fmt.Sprintf(
		agentInstructionsTemplate,
		ToolGenerateImageBatch, maxBatch, ToolContinueGeneration, ToolGenerateImageBatch, maxPerTurn, maxRounds,
	)
	if prefs := strings.TrimSpace(userPreferences); prefs != "" {
		text += "\n\nUser preferences (follow them unless they conflict with the rules above):\n" + prefs
	}
	return text
}

// BuildTools returns the neutral ToolSpec list exposed when image tools are permitted.
func BuildTools(cfg *config.Config) []agentclient.ToolSpec {
	maxBatch := 4
	if cfg != nil && cfg.AgentMaxImagesPerBatch > 0 {
		maxBatch = cfg.AgentMaxImagesPerBatch
	}
	return []agentclient.ToolSpec{
		{
			Name:        ToolGenerateImageBatch,
			Description: `Create one or more images concurrently. Use <ref id="..."/> inside an image prompt to edit or build on an existing image.`,
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"images": map[string]any{
						"type":     "array",
						"minItems": 1,
						"maxItems": maxBatch,
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"id": map[string]any{
									"type":        "string",
									"description": "Short unique id for this image within the call, e.g. hero or scene_1.",
								},
								"prompt": map[string]any{
									"type":        "string",
									"description": "Complete image prompt.",
								},
							},
							"required":             []string{"id", "prompt"},
							"additionalProperties": false,
						},
					},
				},
				"required":             []string{"images"},
				"additionalProperties": false,
			},
		},
		{
			Name:        ToolContinueGeneration,
			Description: "Start another tool round because the next images depend on images created in this one.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"reason": map[string]any{
						"type":        "string",
						"description": "One short sentence: what depends on what.",
					},
				},
				"required":             []string{"reason"},
				"additionalProperties": false,
			},
		},
	}
}

func loadJSONObjectArgs(rawJSON string) (map[string]any, error) {
	if strings.TrimSpace(rawJSON) == "" {
		rawJSON = "{}"
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(rawJSON), &obj); err != nil {
		return nil, &ToolArgumentError{Message: "Arguments are not valid JSON"}
	}
	if obj == nil {
		return nil, &ToolArgumentError{Message: "Arguments must be a JSON object"}
	}
	return obj, nil
}

// ParseBatchArguments validates tool arguments for `generate_image_batch`.
func ParseBatchArguments(cfg *config.Config, rawJSON string) ([]BatchImage, error) {
	data, err := loadJSONObjectArgs(rawJSON)
	if err != nil {
		return nil, err
	}
	rawImages, ok := data["images"].([]any)
	if !ok || len(rawImages) == 0 {
		return nil, &ToolArgumentError{Message: "'images' must be a non-empty array"}
	}
	maxBatch := 4
	maxPrompt := 4000
	if cfg != nil {
		if cfg.AgentMaxImagesPerBatch > 0 {
			maxBatch = cfg.AgentMaxImagesPerBatch
		}
		if cfg.AgentMaxImagePromptChars > 0 {
			maxPrompt = cfg.AgentMaxImagePromptChars
		}
	}
	if len(rawImages) > maxBatch {
		return nil, &ToolArgumentError{Message: fmt.Sprintf("At most %d images per call; split the rest into a later round", maxBatch)}
	}
	out := make([]BatchImage, 0, len(rawImages))
	seen := make(map[string]bool, len(rawImages))
	for idx, raw := range rawImages {
		m, ok := raw.(map[string]any)
		if !ok {
			return nil, &ToolArgumentError{Message: fmt.Sprintf("images[%d] must be an object", idx+1)}
		}
		imgID, _ := m["id"].(string)
		if !imageIDRe.MatchString(imgID) {
			return nil, &ToolArgumentError{Message: fmt.Sprintf("images[%d].id must be 1-64 characters of letters, digits, '_' or '-'", idx+1)}
		}
		if seen[imgID] {
			return nil, &ToolArgumentError{Message: fmt.Sprintf("Duplicate image id '%s'", imgID)}
		}
		prm, ok := m["prompt"].(string)
		if !ok || strings.TrimSpace(prm) == "" {
			return nil, &ToolArgumentError{Message: fmt.Sprintf("images[%d].prompt must be a non-empty string", idx+1)}
		}
		if len([]rune(prm)) > maxPrompt {
			return nil, &ToolArgumentError{Message: fmt.Sprintf("images[%d].prompt exceeds %d characters", idx+1, maxPrompt)}
		}
		seen[imgID] = true
		out = append(out, BatchImage{ID: imgID, Prompt: strings.TrimSpace(prm)})
	}
	return out, nil
}

// ParseContinueArguments validates tool arguments for `continue_generation`.
func ParseContinueArguments(rawJSON string) (ContinueRequest, error) {
	data, err := loadJSONObjectArgs(rawJSON)
	if err != nil {
		return ContinueRequest{}, err
	}
	reason, ok := data["reason"].(string)
	if !ok {
		return ContinueRequest{}, &ToolArgumentError{Message: "'reason' must be a string"}
	}
	collapsed := strings.Join(strings.Fields(reason), " ")
	r := []rune(collapsed)
	if len(r) > MaxContinueReasonChars {
		collapsed = string(r[:MaxContinueReasonChars])
	}
	return ContinueRequest{Reason: collapsed}, nil
}

// ParseToolArguments parses tool call JSON into either []BatchImage or ContinueRequest.
func ParseToolArguments(cfg *config.Config, name, rawJSON string) (any, error) {
	switch name {
	case ToolGenerateImageBatch:
		return ParseBatchArguments(cfg, rawJSON)
	case ToolContinueGeneration:
		return ParseContinueArguments(rawJSON)
	default:
		return nil, &ToolArgumentError{Message: fmt.Sprintf("Unknown tool '%s'", name)}
	}
}
