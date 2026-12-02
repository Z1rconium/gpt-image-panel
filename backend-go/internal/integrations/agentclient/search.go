package agentclient

import (
	"net/url"
	"strings"
)

func clipRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}

// SafeSourceURL validates http/https source URLs without credentials or control characters.
func SafeSourceURL(v any) string {
	raw, ok := v.(string)
	if !ok || len(raw) > 2048 {
		return ""
	}
	for _, r := range raw {
		if r <= 32 || r == 127 {
			return ""
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return ""
	}
	return raw
}

func exactInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		if float64(int(n)) == n {
			return int(n), true
		}
		return 0, false
	default:
		return 0, false
	}
}

// CitationEvent parses and bounds-checks one `url_citation` annotation.
func CitationEvent(ann any, itemID string, contentIndex int) *SourceCitation {
	m, ok := ann.(map[string]any)
	if !ok {
		return nil
	}
	if t, _ := m["type"].(string); t != "url_citation" {
		return nil
	}
	rawURL := SafeSourceURL(m["url"])
	start, okS := exactInt(m["start_index"])
	end, okE := exactInt(m["end_index"])
	if rawURL == "" || !okS || !okE || start < 0 || start > end || end > 200_000 {
		return nil
	}
	title, _ := m["title"].(string)
	if title == "" {
		title = rawURL
	}
	return &SourceCitation{
		ItemID:       clipRunes(itemID, 200),
		ContentIndex: contentIndex,
		Title:        clipRunes(title, 300),
		URL:          rawURL,
		StartIndex:   start,
		EndIndex:     end,
	}
}

// SearchEvent parses and bounds-checks one `web_search_call` payload.
func SearchEvent(item map[string]any, statusOverride string) SearchStatus {
	action, _ := item["action"].(map[string]any)
	var queries []string
	if action != nil {
		if rawList, ok := action["queries"].([]any); ok {
			for _, q := range rawList {
				if len(queries) >= 8 {
					break
				}
				if s, ok := q.(string); ok {
					queries = append(queries, clipRunes(s, 500))
				}
			}
		} else if qStr, ok := action["query"].(string); ok && qStr != "" {
			queries = []string{clipRunes(qStr, 500)}
		}
	}
	callID, _ := item["id"].(string)
	if strings.TrimSpace(callID) == "" {
		callID = "search"
	}
	status := statusOverride
	if status == "" {
		if s, _ := item["status"].(string); s != "" {
			status = s
		} else {
			status = "in_progress"
		}
	}
	actionType := "search"
	var actionURL string
	if action != nil {
		if t, _ := action["type"].(string); t != "" {
			actionType = t
		}
		actionURL = SafeSourceURL(action["url"])
	}
	return SearchStatus{
		CallID:  clipRunes(callID, 200),
		Status:  status,
		Action:  clipRunes(actionType, 40),
		Queries: queries,
		URL:     actionURL,
	}
}
