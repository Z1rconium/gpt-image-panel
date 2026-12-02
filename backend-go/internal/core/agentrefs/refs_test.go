package agentrefs

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestAgentRefsGoldenVectors(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "golden", "agent_refs.json"))
	if err != nil {
		t.Fatalf("read agent_refs.json: %v", err)
	}
	var doc struct {
		Cases []struct {
			Input         string   `json:"input"`
			Mentions      []string `json:"mentions"`
			Rewritten     string   `json:"rewritten"`
			ExtractedTags []string `json:"extracted_tags"`
			Stripped      string   `json:"stripped"`
		} `json:"cases"`
		StreamStripper struct {
			Deltas  []string `json:"deltas"`
			Outputs []string `json:"outputs"`
			Flush   string   `json:"flush"`
		} `json:"stream_stripper"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal agent_refs.json: %v", err)
	}
	if len(doc.Cases) == 0 {
		t.Fatal("expected cases in agent_refs.json")
	}
	for i, tc := range doc.Cases {
		if got := ParseUserMentions(tc.Input); !reflect.DeepEqual(got, tc.Mentions) && !(len(got) == 0 && len(tc.Mentions) == 0) {
			t.Errorf("case %d ParseUserMentions(%q) = %v, want %v", i, tc.Input, got, tc.Mentions)
		}
		if got := RewriteMentionsToRefTags(tc.Input); got != tc.Rewritten {
			t.Errorf("case %d RewriteMentionsToRefTags(%q) = %q, want %q", i, tc.Input, got, tc.Rewritten)
		}
		if got := ExtractRefTags(tc.Input); !reflect.DeepEqual(got, tc.ExtractedTags) && !(len(got) == 0 && len(tc.ExtractedTags) == 0) {
			t.Errorf("case %d ExtractRefTags(%q) = %v, want %v", i, tc.Input, got, tc.ExtractedTags)
		}
		if got := StripRefTags(tc.Input); got != tc.Stripped {
			t.Errorf("case %d StripRefTags(%q) = %q, want %q", i, tc.Input, got, tc.Stripped)
		}
	}
	var s RefTagStripper
	for i, d := range doc.StreamStripper.Deltas {
		if got := s.Feed(d); got != doc.StreamStripper.Outputs[i] {
			t.Errorf("stripper feed %d = %q, want %q", i, got, doc.StreamStripper.Outputs[i])
		}
	}
	if got := s.Flush(); got != doc.StreamStripper.Flush {
		t.Errorf("stripper flush = %q, want %q", got, doc.StreamStripper.Flush)
	}
}

func TestAgentTurnsRefsGoldenVectors(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "golden", "agent_turns_refs.json"))
	if err != nil {
		t.Fatalf("read agent_turns_refs.json: %v", err)
	}
	var doc struct {
		Cases []struct {
			Alias   string `json:"alias"`
			Matched bool   `json:"matched"`
			Text    string `json:"text"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal agent_turns_refs.json: %v", err)
	}
	if len(doc.Cases) == 0 {
		t.Fatal("expected cases in agent_turns_refs.json")
	}
	for i, tc := range doc.Cases {
		if got := HasAssetAliasMention(tc.Text, tc.Alias); got != tc.Matched {
			t.Errorf("case %d HasAssetAliasMention(%q, %q) = %v, want %v", i, tc.Text, tc.Alias, got, tc.Matched)
		}
	}
}
