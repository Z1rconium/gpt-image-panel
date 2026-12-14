package r2

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
)

// listCountingClient records LIST pages served and HEAD calls, letting the
// session tests assert the request-amplification fix (P2-3).
type listCountingClient struct {
	lists   atomic.Int64
	heads   atomic.Int64
	objects []ListedObject
	denied  bool
}

func (c *listCountingClient) HeadBucket(context.Context, string) error { return nil }

func (c *listCountingClient) ListObjectsV2(_ context.Context, _ string, prefix, token string, _ int) (ListObjectsResult, error) {
	c.lists.Add(1)
	if c.denied {
		return ListObjectsResult{}, fmt.Errorf("ListObjectsV2 failed: HTTP 403 Forbidden")
	}
	// Serve one ascending page of 3 objects per call, emulating key order.
	start := 0
	if token != "" {
		_, _ = fmt.Sscanf(token, "%d", &start)
	}
	end := min(start+3, len(c.objects))
	page := ListObjectsResult{Objects: append([]ListedObject{}, c.objects[start:end]...)}
	page.IsTruncated = end < len(c.objects)
	if page.IsTruncated {
		page.NextContinuationToken = fmt.Sprintf("%d", end)
	}
	return page, nil
}

func (c *listCountingClient) HeadObject(context.Context, string, string) (string, error) {
	c.heads.Add(1)
	return "", ErrObjectNotFound
}

func (c *listCountingClient) PutObjectFile(context.Context, string, string, string, string, map[string]string) error {
	return nil
}

func (c *listCountingClient) PutObjectBytes(context.Context, string, string, []byte, string, map[string]string) error {
	return nil
}

func (c *listCountingClient) DeleteObject(context.Context, string, string) error { return nil }

func keysFor(prefix string, names ...string) map[string]bool {
	out := make(map[string]bool, len(names))
	for _, n := range names {
		out[prefix+n] = true
	}
	return out
}

func lookupKeySet(l remoteKeyLookup) []string {
	out := make([]string, 0, len(l.keys))
	for k := range l.keys {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestRemoteListSessionCoversBatches asserts one ascending listing serves
// every batch: requests stay at one page per 3 objects (not one full listing
// per batch), absent keys resolve as absent, and present keys carry ETags.
func TestRemoteListSessionCoversBatches(t *testing.T) {
	t.Parallel()
	prefix := "gal/"
	client := &listCountingClient{objects: []ListedObject{
		{Key: prefix + "a.png", ETag: "e1"},
		{Key: prefix + "c.png", ETag: "e2"},
		{Key: prefix + "e.png", ETag: "e3"},
		{Key: prefix + "g.png", ETag: "e4"},
		{Key: prefix + "z.png", ETag: "e5"},
	}}
	session := &remoteListSession{client: client, bucket: "b", prefix: prefix, threshold: 100_000}

	batches := [][]string{
		{"a.png", "b.png"},
		{"c.png", "d.png"},
		{"e.png", "f.png"},
		{"g.png"},
	}
	want := [][]string{
		{prefix + "a.png"},
		{prefix + "c.png"},
		{prefix + "e.png"},
		{prefix + "g.png"},
	}
	for i, batch := range batches {
		lookup, err := session.lookupForBatch(context.Background(), keysFor(prefix, batch...), 2)
		if err != nil {
			t.Fatalf("batch %d: %v", i, err)
		}
		got := lookupKeySet(lookup)
		if len(got) != len(want[i]) {
			t.Fatalf("batch %d keys: got %v want %v", i, got, want[i])
		}
		for j, k := range want[i] {
			if got[j] != k {
				t.Fatalf("batch %d keys: got %v want %v", i, got, want[i])
			}
			if lookup.etags[k] == "" {
				t.Fatalf("batch %d key %s missing etag", i, k)
			}
		}
	}
	// 5 remote objects / 3 per page = 2 LIST calls total, not one per batch.
	if client.lists.Load() != 2 {
		t.Fatalf("expected 2 LIST calls for 4 batches, got %d", client.lists.Load())
	}
	if client.heads.Load() != 0 {
		t.Fatalf("expected 0 HEAD calls, got %d", client.heads.Load())
	}
}

// TestRemoteListSessionAfterLastObject asserts batches past the end of the
// remote listing resolve as absent without extra requests.
func TestRemoteListSessionAfterLastObject(t *testing.T) {
	t.Parallel()
	prefix := "gal/"
	client := &listCountingClient{objects: []ListedObject{{Key: prefix + "a.png", ETag: "e1"}}}
	session := &remoteListSession{client: client, bucket: "b", prefix: prefix, threshold: 100_000}

	if _, err := session.lookupForBatch(context.Background(), keysFor(prefix, "a.png"), 2); err != nil {
		t.Fatal(err)
	}
	listsAfterFirst := client.lists.Load()
	lookup, err := session.lookupForBatch(context.Background(), keysFor(prefix, "z.png"), 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(lookup.keys) != 0 {
		t.Fatalf("expected absent key to stay absent, got %v", lookup.keys)
	}
	if client.lists.Load() != listsAfterFirst {
		t.Fatalf("expected no extra LIST after exhaustion, got %d -> %d", listsAfterFirst, client.lists.Load())
	}
}

// TestRemoteListSessionDeniedFallsBackToHead asserts a 403 listing falls back
// to bounded HEADs for the batch and stays in fallback mode afterwards.
func TestRemoteListSessionDeniedFallsBackToHead(t *testing.T) {
	t.Parallel()
	prefix := "gal/"
	client := &listCountingClient{denied: true}
	session := &remoteListSession{client: client, bucket: "b", prefix: prefix, threshold: 100_000}

	lookup, err := session.lookupForBatch(context.Background(), keysFor(prefix, "a.png", "b.png"), 4)
	if err != nil {
		t.Fatalf("denied listing must fall back to HEAD, got %v", err)
	}
	if len(lookup.keys) != 0 || client.heads.Load() != 2 {
		t.Fatalf("expected HEAD fallback for 2 keys, heads=%d keys=%v", client.heads.Load(), lookup.keys)
	}
	if !session.listDenied {
		t.Fatal("expected denial latch")
	}
	if _, err := session.lookupForBatch(context.Background(), keysFor(prefix, "c.png"), 4); err != nil {
		t.Fatal(err)
	}
	if client.lists.Load() != 1 {
		t.Fatalf("expected 1 denied LIST attempt, got %d", client.lists.Load())
	}
}

// TestRemoteListSessionThresholdFallsBackToHead asserts the per-batch scan
// bound switches a wide batch range to HEAD lookups.
func TestRemoteListSessionThresholdFallsBackToHead(t *testing.T) {
	t.Parallel()
	prefix := "gal/"
	var objects []ListedObject
	for i := 0; i < 10; i++ {
		objects = append(objects, ListedObject{Key: prefix + fmt.Sprintf("remote-%04d", i), ETag: "e"})
	}
	client := &listCountingClient{objects: objects}
	session := &remoteListSession{client: client, bucket: "b", prefix: prefix, threshold: 5}

	lookup, err := session.lookupForBatch(context.Background(), keysFor(prefix, "remote-0000", "remote-9999"), 2)
	if err != nil {
		t.Fatal(err)
	}
	// remote-0000 resolved from the listing; the far-away key fell back to HEAD.
	if !lookup.keys[prefix+"remote-0000"] {
		t.Fatalf("expected in-range key resolved, got %v", lookup.keys)
	}
	if client.heads.Load() != 1 {
		t.Fatalf("expected 1 HEAD for the unresolved far key, got %d", client.heads.Load())
	}
	if !strings.Contains(lookupKeySet(lookup)[0], "remote-0000") {
		t.Fatalf("unexpected key set %v", lookupKeySet(lookup))
	}
}
