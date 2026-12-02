package imagecost

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"math/big"
	"strconv"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
)

const maxUsageTokenValue int64 = 1_000_000_000_000

// RateCard defines USD per million tokens for a model.
type RateCard struct {
	TextInputPerMillion   *float64 `json:"text_input_per_million"`
	ImageInputPerMillion  *float64 `json:"image_input_per_million"`
	ImageOutputPerMillion *float64 `json:"image_output_per_million"`
}

// NormalizedUsage mirrors Python image_cost.NormalizedUsage.
type NormalizedUsage struct {
	Raw               map[string]any `json:"raw"`
	InputTokens       *int64         `json:"input_tokens"`
	OutputTokens      *int64         `json:"output_tokens"`
	TextInputTokens   *int64         `json:"text_input_tokens"`
	ImageInputTokens  *int64         `json:"image_input_tokens"`
	ImageOutputTokens *int64         `json:"image_output_tokens"`
	TotalTokens       *int64         `json:"total_tokens"`
	Available         bool           `json:"available"`
}

// CostEstimate mirrors Python image_cost.CostEstimate.
type CostEstimate struct {
	Currency         string   `json:"currency"`
	EstimatedCostUSD *float64 `json:"estimated_cost_usd"`
	RateSource       string   `json:"rate_source"`
	PricingModel     *string  `json:"pricing_model"`
	Complete         bool     `json:"complete"`
	Reason           *string  `json:"reason"`
}

func f64Ptr(v float64) *float64 { return &v }
func strPtr(v string) *string   { return &v }

var builtinRatesPerMillion = func() map[string]RateCard {
	m := map[string]RateCard{
		"gpt-image-1": {
			TextInputPerMillion:   f64Ptr(5.0),
			ImageInputPerMillion:  f64Ptr(10.0),
			ImageOutputPerMillion: f64Ptr(40.0),
		},
	}
	for _, model := range []string{
		"gpt-image-2.6-flare",
		"gpt-image-2.6-flare-2026-11-04",
		"gpt-image-2.6-sunburst",
		"gpt-image-2.6-sunburst-2026-11-04",
		"gpt-image-2",
		"gpt-image-2-2026-04-21",
		"gpt-image-2.5-flare",
		"gpt-image-2.5-flare-2026-09-08",
		"gpt-image-2.5-sunburst",
		"gpt-image-2.5-sunburst-2026-09-08",
	} {
		m[model] = RateCard{
			TextInputPerMillion:   f64Ptr(5.0),
			ImageInputPerMillion:  f64Ptr(8.0),
			ImageOutputPerMillion: f64Ptr(30.0),
		}
	}
	return m
}()

func coerceNonNegInt(v any) *int64 {
	if v == nil {
		return nil
	}
	var out int64
	switch t := v.(type) {
	case bool:
		return nil
	case int:
		out = int64(t)
	case int64:
		out = t
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			return nil
		}
		out = int64(t)
	case json.Number:
		if i, err := t.Int64(); err == nil {
			out = i
		} else if f, err := t.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			out = int64(f)
		} else {
			return nil
		}
	case string:
		trimmed := strings.TrimSpace(t)
		if trimmed == "" {
			return nil
		}
		parsed, err := strconv.ParseInt(trimmed, 10, 64)
		if err != nil {
			return nil
		}
		out = parsed
	default:
		return nil
	}
	if out < 0 || out > maxUsageTokenValue {
		return nil
	}
	return &out
}

// NormalizeUsage normalizes Images/Responses or Chat Completions upstream usage payloads.
func NormalizeUsage(rawUsage map[string]any, outputFormat string) *NormalizedUsage {
	if len(rawUsage) == 0 {
		return nil
	}
	var textInput, imageInput, imageOutput *int64
	if detailsIn, ok := rawUsage["input_tokens_details"].(map[string]any); ok {
		textInput = coerceNonNegInt(detailsIn["text_tokens"])
		imageInput = coerceNonNegInt(detailsIn["image_tokens"])
	}
	if detailsOut, ok := rawUsage["output_tokens_details"].(map[string]any); ok {
		imageOutput = coerceNonNegInt(detailsOut["image_tokens"])
	}

	inputTokens := coerceNonNegInt(rawUsage["input_tokens"])
	if inputTokens == nil {
		inputTokens = coerceNonNegInt(rawUsage["prompt_tokens"])
	}
	outputTokens := coerceNonNegInt(rawUsage["output_tokens"])
	if outputTokens == nil {
		outputTokens = coerceNonNegInt(rawUsage["completion_tokens"])
	}
	totalTokens := coerceNonNegInt(rawUsage["total_tokens"])
	if totalTokens == nil && inputTokens != nil && outputTokens != nil {
		sum := *inputTokens + *outputTokens
		totalTokens = &sum
	}

	if outputFormat != "svg" && imageOutput == nil && outputTokens != nil && textInput == nil && imageInput == nil {
		v := *outputTokens
		imageOutput = &v
	}

	return &NormalizedUsage{
		Raw:               rawUsage,
		InputTokens:       inputTokens,
		OutputTokens:      outputTokens,
		TextInputTokens:   textInput,
		ImageInputTokens:  imageInput,
		ImageOutputTokens: imageOutput,
		TotalTokens:       totalTokens,
		Available:         true,
	}
}

func loadEnvRates(cfg *config.Config) map[string]RateCard {
	if cfg == nil {
		return nil
	}
	raw := strings.TrimSpace(cfg.ImageCostRatesJSON)
	if raw == "" {
		return nil
	}
	var parsed map[string]map[string]any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		slog.Warn("IMAGE_COST_RATES_JSON is not valid JSON; ignoring")
		return nil
	}
	out := make(map[string]RateCard, len(parsed))
	for model, entry := range parsed {
		if entry == nil {
			continue
		}
		var rc RateCard
		hasAny := false
		for _, field := range []struct {
			key string
			dst **float64
		}{
			{"text_input_per_million", &rc.TextInputPerMillion},
			{"image_input_per_million", &rc.ImageInputPerMillion},
			{"image_output_per_million", &rc.ImageOutputPerMillion},
		} {
			v, ok := entry[field.key]
			if !ok || v == nil {
				continue
			}
			f, err := strconv.ParseFloat(fmt.Sprint(v), 64)
			if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
				continue
			}
			*field.dst = &f
			hasAny = true
		}
		if hasAny {
			out[model] = rc
		}
	}
	return out
}

// ConfiguredModelCount returns the count of models with builtin or env-overridden rates.
func ConfiguredModelCount(cfg *config.Config) int {
	seen := make(map[string]bool, len(builtinRatesPerMillion))
	for k := range builtinRatesPerMillion {
		seen[k] = true
	}
	for k := range loadEnvRates(cfg) {
		seen[k] = true
	}
	return len(seen)
}

func resolveRates(model string, cfg *config.Config) (*RateCard, string) {
	norm := strings.TrimSpace(model)
	if norm == "" {
		return nil, "unknown"
	}
	envRates := loadEnvRates(cfg)
	if rc, ok := envRates[norm]; ok {
		return &rc, "env"
	}
	if rc, ok := builtinRatesPerMillion[norm]; ok {
		return &rc, "builtin"
	}
	return nil, "unknown"
}

func quantize6HalfUp(r *big.Rat) float64 {
	scale := big.NewRat(1_000_000, 1)
	scaled := new(big.Rat).Mul(r, scale)
	num := new(big.Int).Set(scaled.Num())
	den := scaled.Denom()
	q, rem := new(big.Int).QuoRem(num, den, new(big.Int))
	absRem := new(big.Int).Abs(rem)
	twoRem := new(big.Int).Lsh(absRem, 1)
	if twoRem.Cmp(den) >= 0 {
		if scaled.Sign() >= 0 {
			q.Add(q, big.NewInt(1))
		} else {
			q.Sub(q, big.NewInt(1))
		}
	}
	outRat := new(big.Rat).SetFrac(q, big.NewInt(1_000_000))
	f, _ := outRat.Float64()
	return f
}

// EstimateImageCost estimates USD cost from normalized usage and builtin/env rates.
func EstimateImageCost(model string, usage *NormalizedUsage, outputFormat string, cfg *config.Config) CostEstimate {
	normModel := strings.TrimSpace(model)
	var pricingModel *string
	if normModel != "" {
		pricingModel = &normModel
	}
	if outputFormat == "svg" {
		return CostEstimate{
			Currency:     "USD",
			RateSource:   "unknown",
			PricingModel: pricingModel,
			Complete:     false,
			Reason:       strPtr("SVG author-model usage and authoring cost are unavailable"),
		}
	}
	if usage == nil || !usage.Available {
		return CostEstimate{
			Currency:     "USD",
			RateSource:   "unknown",
			PricingModel: pricingModel,
			Complete:     false,
			Reason:       strPtr("Upstream response did not include usage data"),
		}
	}

	rates, rateSource := resolveRates(normModel, cfg)
	if rates == nil {
		reason := "Model is unknown; cannot estimate cost"
		if normModel != "" {
			reason = fmt.Sprintf("No configured pricing rate for model '%s'", normModel)
		}
		return CostEstimate{
			Currency:     "USD",
			RateSource:   "unknown",
			PricingModel: pricingModel,
			Complete:     false,
			Reason:       strPtr(reason),
		}
	}

	total := new(big.Rat)
	million := big.NewRat(1_000_000, 1)
	pricedAny := false
	var missingFields []string

	for _, item := range []struct {
		key    string
		tokens *int64
		rate   *float64
	}{
		{"text_input_tokens", usage.TextInputTokens, rates.TextInputPerMillion},
		{"image_input_tokens", usage.ImageInputTokens, rates.ImageInputPerMillion},
		{"image_output_tokens", usage.ImageOutputTokens, rates.ImageOutputPerMillion},
	} {
		if item.tokens == nil {
			continue
		}
		if item.rate == nil {
			missingFields = append(missingFields, item.key)
			continue
		}
		rateRat, ok := new(big.Rat).SetString(strconv.FormatFloat(*item.rate, 'g', -1, 64))
		if !ok {
			continue
		}
		tokRat := big.NewRat(*item.tokens, 1)
		term := new(big.Rat).Mul(tokRat, rateRat)
		term.Quo(term, million)
		total.Add(total, term)
		pricedAny = true
	}

	if !pricedAny {
		return CostEstimate{
			Currency:     "USD",
			RateSource:   rateSource,
			PricingModel: pricingModel,
			Complete:     false,
			Reason:       strPtr("Usage tokens were present but none matched a configured rate"),
		}
	}

	rounded := quantize6HalfUp(total)
	complete := len(missingFields) == 0
	var reason *string
	if !complete {
		reason = strPtr("No rate configured for: " + strings.Join(missingFields, ", "))
	}
	return CostEstimate{
		Currency:         "USD",
		EstimatedCostUSD: &rounded,
		RateSource:       rateSource,
		PricingModel:     pricingModel,
		Complete:         complete,
		Reason:           reason,
	}
}

// SumUsage sums contributing NormalizedUsage values across units.
func SumUsage(usages []*NormalizedUsage) *NormalizedUsage {
	var contributing []*NormalizedUsage
	for _, u := range usages {
		if u != nil && u.Available {
			contributing = append(contributing, u)
		}
	}
	if len(contributing) == 0 {
		return nil
	}
	sumField := func(get func(*NormalizedUsage) *int64) *int64 {
		var total int64
		anySet := false
		for _, u := range contributing {
			if v := get(u); v != nil {
				total += *v
				anySet = true
			}
		}
		if !anySet {
			return nil
		}
		return &total
	}
	return &NormalizedUsage{
		Raw:               map[string]any{"aggregated_unit_count": len(contributing)},
		InputTokens:       sumField(func(u *NormalizedUsage) *int64 { return u.InputTokens }),
		OutputTokens:      sumField(func(u *NormalizedUsage) *int64 { return u.OutputTokens }),
		TextInputTokens:   sumField(func(u *NormalizedUsage) *int64 { return u.TextInputTokens }),
		ImageInputTokens:  sumField(func(u *NormalizedUsage) *int64 { return u.ImageInputTokens }),
		ImageOutputTokens: sumField(func(u *NormalizedUsage) *int64 { return u.ImageOutputTokens }),
		TotalTokens:       sumField(func(u *NormalizedUsage) *int64 { return u.TotalTokens }),
		Available:         true,
	}
}

// SumCosts sums CostEstimate values across units.
func SumCosts(costs []*CostEstimate) *CostEstimate {
	var present []*CostEstimate
	for _, c := range costs {
		if c != nil {
			present = append(present, c)
		}
	}
	if len(present) == 0 {
		return nil
	}
	var priced []*CostEstimate
	for _, c := range present {
		if c.EstimatedCostUSD != nil {
			priced = append(priced, c)
		}
	}
	if len(priced) == 0 {
		reasons := make(map[string]bool)
		var single string
		for _, c := range present {
			r := ""
			if c.Reason != nil {
				r = *c.Reason
			}
			reasons[r] = true
			single = r
		}
		reason := "No unit reported a priceable cost"
		if len(reasons) == 1 && single != "" {
			reason = single
		}
		return &CostEstimate{
			Currency:   "USD",
			RateSource: "unknown",
			Complete:   false,
			Reason:     &reason,
		}
	}

	total := new(big.Rat)
	for _, c := range priced {
		r, ok := new(big.Rat).SetString(strconv.FormatFloat(*c.EstimatedCostUSD, 'g', -1, 64))
		if ok {
			total.Add(total, r)
		}
	}
	rounded := quantize6HalfUp(total)
	missingCount := len(present) - len(priced)
	incompleteCount := 0
	for _, c := range present {
		if !c.Complete {
			incompleteCount++
		}
	}
	complete := missingCount == 0 && incompleteCount == 0
	var reason *string
	if !complete {
		var parts []string
		if missingCount > 0 {
			parts = append(parts, fmt.Sprintf("%d of %d units have no cost data", missingCount, len(present)))
		}
		if incompleteCount > 0 {
			parts = append(parts, fmt.Sprintf("%d of %d units have incomplete pricing", incompleteCount, len(present)))
		}
		joined := strings.Join(parts, "; ")
		if joined == "" {
			joined = "Partial cost estimate"
		}
		reason = &joined
	}

	rateSources := make(map[string]bool)
	var singleSource string
	pricingModels := make(map[string]bool)
	var singleModel *string
	for _, c := range priced {
		rateSources[c.RateSource] = true
		singleSource = c.RateSource
		if c.PricingModel == nil {
			pricingModels["<nil>"] = true
		} else {
			pricingModels[*c.PricingModel] = true
			m := *c.PricingModel
			singleModel = &m
		}
	}
	rateSource := "mixed"
	if len(rateSources) == 1 {
		rateSource = singleSource
	}
	pricingModel := singleModel
	if len(pricingModels) != 1 {
		mixed := "mixed"
		pricingModel = &mixed
	} else if pricingModel != nil && *pricingModel == "" {
		pricingModel = nil
	}

	return &CostEstimate{
		Currency:         "USD",
		EstimatedCostUSD: &rounded,
		RateSource:       rateSource,
		PricingModel:     pricingModel,
		Complete:         complete,
		Reason:           reason,
	}
}
