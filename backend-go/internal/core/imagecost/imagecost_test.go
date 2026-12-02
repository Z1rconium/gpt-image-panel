package imagecost

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
)

type goldenImageCostFile struct {
	NormalizeUsage []struct {
		RawUsage     map[string]any   `json:"raw_usage"`
		OutputFormat string           `json:"output_format"`
		Output       *NormalizedUsage `json:"output"`
	} `json:"normalize_usage"`
	EstimateImageCost []struct {
		Model           string           `json:"model"`
		OutputFormat    string           `json:"output_format"`
		NormalizedUsage *NormalizedUsage `json:"normalized_usage"`
		Estimate        CostEstimate     `json:"estimate"`
	} `json:"estimate_image_cost"`
	SumUsage *NormalizedUsage `json:"sum_usage"`
	SumCosts *CostEstimate    `json:"sum_costs"`
}

func TestImageCostGoldenVectors(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "golden", "image_cost.json"))
	if err != nil {
		t.Fatalf("read image_cost.json: %v", err)
	}
	var golden goldenImageCostFile
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatalf("parse image_cost.json: %v", err)
	}

	cfg := &config.Config{
		ImageCostRatesJSON: `{"custom-model-x":{"text_input_per_million":2.0,"image_input_per_million":4.0,"image_output_per_million":20.0}}`,
	}

	for i, tc := range golden.NormalizeUsage {
		got := NormalizeUsage(tc.RawUsage, tc.OutputFormat)
		if !reflect.DeepEqual(got, tc.Output) {
			t.Fatalf("normalize_usage[%d]: got %#v want %#v", i, got, tc.Output)
		}
	}

	var usages []*NormalizedUsage
	var estimates []*CostEstimate
	for i, tc := range golden.EstimateImageCost {
		norm := tc.NormalizedUsage
		if norm != nil {
			usages = append(usages, norm)
		}
		got := EstimateImageCost(tc.Model, norm, "", cfg)
		if !reflect.DeepEqual(got, tc.Estimate) {
			t.Fatalf("estimate_image_cost[%d] (%s): got %#v want %#v", i, tc.Model, got, tc.Estimate)
		}
		if i < 3 {
			c := got
			estimates = append(estimates, &c)
		}
	}

	gotSumUsage := SumUsage(usages)
	gotJSON, _ := json.Marshal(gotSumUsage)
	wantJSON, _ := json.Marshal(golden.SumUsage)
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("sum_usage: got %s want %s", gotJSON, wantJSON)
	}
	gotSumCosts := SumCosts(estimates)
	if !reflect.DeepEqual(gotSumCosts, golden.SumCosts) {
		t.Fatalf("sum_costs: got %#v want %#v", gotSumCosts, golden.SumCosts)
	}

	// Verify SVG short-circuit when outputFormat="svg" is passed directly.
	svgEst := EstimateImageCost("gpt-image-2.6-flare", usages[0], "svg", cfg)
	if svgEst.Complete || svgEst.Reason == nil || *svgEst.Reason == "" {
		t.Fatalf("expected SVG estimate incomplete, got %+v", svgEst)
	}
}
