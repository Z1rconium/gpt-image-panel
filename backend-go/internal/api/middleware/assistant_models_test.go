package middleware

import "testing"

// TestAssistantModelsRouteIsBufferedJSON pins the body-limit registration for the
// assistant model list route: without it the request body would fall back to the
// upload cap and skip the buffered-JSON fast path.
func TestAssistantModelsRouteIsBufferedJSON(t *testing.T) {
	t.Parallel()

	if !isKnownJSONRoute("POST", "/api/assistant/models") {
		t.Fatal("POST /api/assistant/models is not registered as a buffered JSON route")
	}
	if !isKnownJSONRoute("post", "/api/assistant/models") {
		t.Fatal("route lookup must be method-case insensitive")
	}
}
