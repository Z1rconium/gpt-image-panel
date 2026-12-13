package agent

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"unicode/utf8"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/agentrefs"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/agentclient"
)

// ErrSearchBudgetExceeded indicates web_search_call exceeded the round budget.
type ErrSearchBudgetExceeded struct {
	Message string
}

func (e *ErrSearchBudgetExceeded) Error() string { return e.Message }

type searchTextKey struct {
	itemID       string
	contentIndex int
}

type textSegment struct {
	blockID string
	start   int // rune index into part.rawRunes
	end     int // rune index into part.rawRunes
	offset  int // rune offset inside block["text"] when segment began
}

type recordedTextPart struct {
	rawRunes []rune
	segments []textSegment
}

// TurnSearch tracks native web_search_call blocks and rune-indexed URL citations per assistant message.
type TurnSearch struct {
	calls        map[string]map[string]any
	callOrder    []string
	parts        map[searchTextKey]*recordedTextPart
	citations    []agentclient.SourceCitation
	citationSeen map[string]bool
	sourcesBlock map[string]any
}

// NewTurnSearch constructs a TurnSearch state tracker.
func NewTurnSearch() *TurnSearch {
	return &TurnSearch{
		calls:        make(map[string]map[string]any),
		parts:        make(map[searchTextKey]*recordedTextPart),
		citationSeen: make(map[string]bool),
	}
}

// RecordText appends streamed model text using Unicode rune positions matching Python string slicing.
// blockRuneOffset is the rune count already accumulated in the target text
// block; callers pass the EventWriter's incremental count instead of
// re-scanning the block text per delta (P2-2).
func (ts *TurnSearch) RecordText(itemID string, contentIndex int, raw string, blockID string, blockRuneOffset int) {
	key := searchTextKey{itemID: itemID, contentIndex: contentIndex}
	part := ts.parts[key]
	if part == nil {
		part = &recordedTextPart{}
		ts.parts[key] = part
	}
	curRawLen := len(part.rawRunes)
	if len(part.segments) == 0 || part.segments[len(part.segments)-1].blockID != blockID {
		part.segments = append(part.segments, textSegment{
			blockID: blockID,
			start:   curRawLen,
			end:     curRawLen,
			offset:  blockRuneOffset,
		})
	}
	part.rawRunes = append(part.rawRunes, []rune(raw)...)
	part.segments[len(part.segments)-1].end = len(part.rawRunes)
}

// AddCitation deduplicates and stores a citation (capped at 100 citations per turn).
func (ts *TurnSearch) AddCitation(c agentclient.SourceCitation) {
	if len(ts.citations) >= 100 {
		return
	}
	key := fmt.Sprintf("%s\x00%d\x00%s\x00%s\x00%d\x00%d", c.ItemID, c.ContentIndex, c.Title, c.URL, c.StartIndex, c.EndIndex)
	if ts.citationSeen[key] {
		return
	}
	ts.citationSeen[key] = true
	ts.citations = append(ts.citations, c)
}

// Update records progress for a SearchStatus event and enforces maxToolRounds budget.
func (ts *TurnSearch) Update(ctx context.Context, run *RunContext, ev agentclient.SearchStatus) error {
	block := ts.calls[ev.CallID]
	if block == nil {
		if len(ts.calls) >= run.agent.MaxToolRounds || run.roundsUsed >= run.agent.MaxToolRounds {
			return &ErrSearchBudgetExceeded{Message: "The Agent web search tool budget was exceeded."}
		}
		run.roundsUsed++
		block = map[string]any{
			"id":      run.events.NextBlockID("s"),
			"type":    "search",
			"call_id": ev.CallID,
		}
		ts.calls[ev.CallID] = block
		ts.callOrder = append(ts.callOrder, ev.CallID)
	}
	updated := maps.Clone(block)
	updated["status"] = ev.Status
	if len(ev.Queries) > 0 || ev.URL != "" {
		updated["action"] = ev.Action
		qCopy := slices.Clone(ev.Queries)
		if qCopy == nil {
			qCopy = []string{}
		}
		updated["queries"] = qCopy
		updated["url"] = ev.URL
	} else if _, hasAction := updated["action"]; !hasAction {
		updated["action"] = ev.Action
		updated["queries"] = []string{}
		updated["url"] = ev.URL
	}
	ts.calls[ev.CallID] = updated
	return run.events.UpsertBlock(ctx, updated)
}

// PublishSources maps all recorded rune-indexed citations onto visible text blocks and emits a `sources` block.
func (ts *TurnSearch) PublishSources(ctx context.Context, run *RunContext) error {
	if len(ts.citations) == 0 {
		return nil
	}
	sources := make([]map[string]any, 0, min(len(ts.citations), 100))
	limit := min(len(ts.citations), 100)
	for i, c := range ts.citations[:limit] {
		src := map[string]any{
			"id":            fmt.Sprintf("source-%d", i+1),
			"title":         c.Title,
			"url":           c.URL,
			"text_block_id": nil,
			"start_index":   nil,
			"end_index":     nil,
			"excerpt":       "",
		}
		part := ts.parts[searchTextKey{itemID: c.ItemID, contentIndex: c.ContentIndex}]
		if part != nil && c.StartIndex >= 0 && c.EndIndex <= len(part.rawRunes) && c.StartIndex <= c.EndIndex {
			exStr := agentrefs.StripRefTags(string(part.rawRunes[c.StartIndex:c.EndIndex]))
			exRunes := []rune(exStr)
			if len(exRunes) > 500 {
				exStr = string(exRunes[:500])
			}
			src["excerpt"] = exStr

			for _, seg := range part.segments {
				if seg.start <= c.StartIndex && c.EndIndex <= seg.end {
					prefixStart := utf8.RuneCountInString(agentrefs.StripRefTags(string(part.rawRunes[seg.start:c.StartIndex])))
					prefixEnd := utf8.RuneCountInString(agentrefs.StripRefTags(string(part.rawRunes[seg.start:c.EndIndex])))
					src["text_block_id"] = seg.blockID
					src["start_index"] = seg.offset + prefixStart
					src["end_index"] = seg.offset + prefixEnd
					break
				}
			}
		}
		sources = append(sources, src)
	}

	if ts.sourcesBlock == nil {
		ts.sourcesBlock = map[string]any{
			"id":   run.events.NextBlockID("c"),
			"type": "sources",
		}
	}
	updated := maps.Clone(ts.sourcesBlock)
	updated["sources"] = sources
	ts.sourcesBlock = updated
	return run.events.UpsertBlock(ctx, updated)
}

// Settle marks non-terminal search blocks when the turn ends.
func (ts *TurnSearch) Settle(ctx context.Context, run *RunContext, status string) error {
	targetStatus := "interrupted"
	switch status {
	case "failed":
		targetStatus = "failed"
	case "cancelled":
		targetStatus = "cancelled"
	}
	for _, callID := range ts.callOrder {
		blk := ts.calls[callID]
		st, _ := blk["status"].(string)
		if st != "completed" && st != "failed" && st != "cancelled" && st != "interrupted" {
			updated := maps.Clone(blk)
			updated["status"] = targetStatus
			ts.calls[callID] = updated
			if err := run.events.UpsertBlock(ctx, updated); err != nil {
				return err
			}
		}
	}
	return nil
}
