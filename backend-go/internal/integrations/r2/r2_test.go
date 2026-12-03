package r2

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	settingsschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/settings"
)

type fakeS3Client struct {
	mu      sync.Mutex
	objects map[string]string
	failKey string
}

func (f *fakeS3Client) HeadBucket(context.Context, string) error { return nil }
func (f *fakeS3Client) ListObjectsV2(_ context.Context, _ string, prefix, _ string, _ int) (ListObjectsResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var objs []ListedObject
	for k, etag := range f.objects {
		if strings.HasPrefix(k, prefix) {
			objs = append(objs, ListedObject{Key: k, ETag: etag})
		}
	}
	return ListObjectsResult{Objects: objs}, nil
}
func (f *fakeS3Client) HeadObject(_ context.Context, _ string, key string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	etag, ok := f.objects[key]
	if !ok {
		return "", ErrObjectNotFound
	}
	return etag, nil
}
func (f *fakeS3Client) PutObjectFile(_ context.Context, _ string, key, _ string, _ string, _ map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if key == f.failKey {
		return context.DeadlineExceeded
	}
	f.objects[key] = `"uploaded"`
	return nil
}
func (f *fakeS3Client) PutObjectBytes(_ context.Context, _ string, key string, _ []byte, _ string, _ map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[key] = `"uploaded"`
	return nil
}
func (f *fakeS3Client) DeleteObject(_ context.Context, _ string, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.objects, key)
	return nil
}

func TestSigV4HTTPClientPutHeadListDelete(t *testing.T) {
	t.Parallel()

	var seenAuths []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenAuths = append(seenAuths, r.Header.Get("Authorization"))
		mu.Unlock()
		switch {
		case r.Method == http.MethodHead && r.URL.Path == "/my-bucket":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>gallery/a.png</Key><ETag>"abc"</ETag></Contents></ListBucketResult>`))
		case r.Method == http.MethodHead && r.URL.Path == "/my-bucket/gallery/missing.png":
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPut:
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	client := NewHTTPS3Client(EffectiveSettings{
		Enabled:         true,
		EndpointURL:     srv.URL,
		BucketName:      "my-bucket",
		Region:          "auto",
		AccessKeyID:     "AKIA123",
		SecretAccessKey: "secret456",
	}, 2, srv.Client())

	if err := client.HeadBucket(context.Background(), "my-bucket"); err != nil {
		t.Fatalf("HeadBucket: %v", err)
	}
	listed, err := client.ListObjectsV2(context.Background(), "my-bucket", "gallery/", "", 10)
	if err != nil || len(listed.Objects) != 1 || listed.Objects[0].ETag != "abc" {
		t.Fatalf("ListObjectsV2 got (%+v, %v)", listed, err)
	}
	if _, err := client.HeadObject(context.Background(), "my-bucket", "gallery/missing.png"); err != ErrObjectNotFound {
		t.Fatalf("expected ErrObjectNotFound, got %v", err)
	}
	tmp := filepath.Join(t.TempDir(), "test.png")
	if err := os.WriteFile(tmp, []byte("pngbytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := client.PutObjectFile(context.Background(), "my-bucket", "gallery/test.png", tmp, "image/png", map[string]string{"gallery-id": "id1"}); err != nil {
		t.Fatalf("PutObjectFile: %v", err)
	}
	for _, a := range seenAuths {
		if !strings.HasPrefix(a, "AWS4-HMAC-SHA256 Credential=AKIA123/") || !strings.Contains(a, "SignedHeaders=") {
			t.Fatalf("unexpected SigV4 Authorization header: %q", a)
		}
	}
}

func TestSyncGalleryToR2Modes(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "exists_remote.png"), []byte("1234"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "new_upload.png"), []byte("123456"), 0o600)

	settings := settingsschema.R2BackupSettings{
		Enabled:         true,
		EndpointURL:     "https://example.invalid",
		BucketName:      "bucket",
		AccessKeyID:     "ak",
		SecretAccessKey: "sk",
		KeyPrefix:       "gal",
	}

	fake := &fakeS3Client{objects: map[string]string{"gal/exists_remote.png": "etag1"}}
	var recorded []SyncStateRow

	// Dry run first
	ch1 := make(chan []SyncEntry, 1)
	ch1 <- []SyncEntry{
		{ID: "1", Filename: "exists_remote.png", Bytes: 4},
		{ID: "2", Filename: "new_upload.png", Bytes: 6},
		{ID: "3", Filename: "missing_local.png", Bytes: 5},
	}
	close(ch1)

	dryRes, err := SyncGalleryToR2(context.Background(), nil, settings, ch1, SyncOptions{
		TotalCount: 3,
		DryRun:     true,
		ImagesDir:  dir,
		ClientFactory: func(EffectiveSettings, int) S3Client {
			return fake
		},
	})
	if err != nil {
		t.Fatalf("dry run err: %v", err)
	}
	if dryRes.SkippedExistingCount != 1 || dryRes.PendingUploadCount != 1 || dryRes.MissingLocalCount != 1 {
		t.Fatalf("unexpected dry run result: %+v", dryRes)
	}

	// Real upload
	ch2 := make(chan []SyncEntry, 1)
	ch2 <- []SyncEntry{
		{ID: "1", Filename: "exists_remote.png", Bytes: 4},
		{ID: "2", Filename: "new_upload.png", Bytes: 6},
	}
	close(ch2)

	realRes, err := SyncGalleryToR2(context.Background(), nil, settings, ch2, SyncOptions{
		TotalCount: 2,
		ImagesDir:  dir,
		ClientFactory: func(EffectiveSettings, int) S3Client {
			return fake
		},
		StateRecorder: func(_ context.Context, rows []SyncStateRow) error {
			recorded = append(recorded, rows...)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("real sync err: %v", err)
	}
	if realRes.UploadedCount != 1 || realRes.SkippedExistingCount != 1 || realRes.BytesUploaded != 6 || len(recorded) != 2 {
		t.Fatalf("unexpected real sync result: %+v recorded=%d", realRes, len(recorded))
	}
}
