package galleryjobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/r2"
)

// reviewS3 counts mock requests and can fail every remote call immediately.
type reviewS3 struct {
	fakeS3Client
	fail         bool
	heads, lists atomic.Int32
}

func (f *reviewS3) HeadObject(context.Context, string, string) (string, error) {
	f.heads.Add(1)
	if f.fail {
		return "", errors.New("simulated unavailable service")
	}
	return "etag", nil
}

func (f *reviewS3) ListObjectsV2(context.Context, string, string, string, int) (r2.ListObjectsResult, error) {
	f.lists.Add(1)
	if f.fail {
		return r2.ListObjectsResult{}, errors.New("simulated unavailable service")
	}
	return r2.ListObjectsResult{}, nil
}

// TestRunSyncJobRemoteErrorTerminatesPromptly reproduces the P0-4 finding: a
// remote error on the first batch must end the sync job with a failure terminal
// state quickly — the producer side must be cancelled by the consumer error
// instead of blocking on the batch channels until an external cancel.
func TestRunSyncJobRemoteErrorTerminatesPromptly(t *testing.T) {
	t.Setenv("R2_ACCESS_KEY_ID", "test-ak")
	t.Setenv("R2_SECRET_ACCESS_KEY", "test-sk")
	svc, cs, d, coord, _, _ := newTestJobsHarness(t)
	ctx := context.Background()

	const n = 2000
	// Only the first batch has local files; the remaining batches exist to
	// keep the producers busy so a missing cancel would deadlock on the
	// capacity-2 channels.
	for i := 0; i < 500; i++ {
		if err := os.WriteFile(filepath.Join(cs.Load().ImagesDir, fmt.Sprintf("f%04d.png", i)), testPNGBytes, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.WriteTx(ctx, func(c *sql.Conn) error {
		if _, err := c.ExecContext(ctx, `INSERT OR REPLACE INTO settings_kv (key,value) VALUES ('r2_backup_settings','{"enabled":true,"endpoint_url":"https://account.r2.cloudflarestorage.com","bucket_name":"img-bkt","region":"auto","key_prefix":"gal/","access_key_id":"test-ak","secret_access_key":"test-sk"}')`); err != nil {
			return err
		}
		_, err := c.ExecContext(ctx, `WITH RECURSIVE seq(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM seq WHERE i+1<?)
			INSERT INTO gallery_entries(id,prompt,size,filename,created_at,bytes,favorite,sort_seq)
			SELECT 'id-'||i,'cat','1x1',printf('f%04d.png',i),'2026-01-01',70,0,i+1 FROM seq`, n)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	fake := &reviewS3{fail: true}
	svc.r2ClientFactory = func(r2.EffectiveSettings, int) r2.S3Client { return fake }

	if _, err := svc.ReserveSyncJob(ctx, n, map[string]any{"full_reconcile": true, "dry_run": true}); err != nil {
		t.Fatal(err)
	}
	job, err := coord.ClaimNextGalleryJob(ctx, KindSync, "review", time.Now().UTC().Add(time.Minute), time.Now().UTC(), 1, []string{KindSync})
	if err != nil || job == nil {
		t.Fatalf("claim sync job: %v", err)
	}

	// A generous outer budget: the old implementation only returned once this
	// context was cancelled, leaving the job in "running".
	limit, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	begin := time.Now()
	runErr := svc.RunSyncJob(limit, job, "review")
	elapsed := time.Since(begin)
	if limit.Err() != nil {
		t.Fatalf("RunSyncJob still running after %v (external cancel needed): err=%v", elapsed, runErr)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("RunSyncJob took %v after an immediate remote failure", elapsed)
	}

	after, readErr := coord.GetGalleryJob(ctx, KindSync, job.JobID)
	if readErr != nil || after == nil {
		t.Fatal(readErr)
	}
	if after.Status != "error" {
		t.Fatalf("expected terminal error state, got %q", after.Status)
	}
	// The cancelled group must stop issuing HEADs for the remaining candidates
	// instead of finishing all 500 lookups against a failing remote.
	if heads := fake.heads.Load(); heads > 100 {
		t.Fatalf("expected the failed lookup to cancel remaining HEADs, got %d", heads)
	}
}

// TestRunSyncJobSuccessPathStillCompletes guards the success path against the
// consumer-error rewiring: a healthy dry-run sync must still finish green.
func TestRunSyncJobSuccessPathStillCompletes(t *testing.T) {
	t.Setenv("R2_ACCESS_KEY_ID", "test-ak")
	t.Setenv("R2_SECRET_ACCESS_KEY", "test-sk")
	svc, cs, d, coord, _, _ := newTestJobsHarness(t)
	ctx := context.Background()

	if err := os.WriteFile(filepath.Join(cs.Load().ImagesDir, "ok.png"), testPNGBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteTx(ctx, func(c *sql.Conn) error {
		if _, err := c.ExecContext(ctx, `INSERT OR REPLACE INTO settings_kv (key,value) VALUES ('r2_backup_settings','{"enabled":true,"endpoint_url":"https://account.r2.cloudflarestorage.com","bucket_name":"img-bkt","region":"auto","key_prefix":"gal/","access_key_id":"test-ak","secret_access_key":"test-sk"}')`); err != nil {
			return err
		}
		_, err := c.ExecContext(ctx, `INSERT INTO gallery_entries(id,prompt,size,filename,created_at,bytes,favorite,sort_seq)
			VALUES ('id-ok','cat','1x1','ok.png','2026-01-01',70,0,1)`)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	fake := &reviewS3{fail: false}
	svc.r2ClientFactory = func(r2.EffectiveSettings, int) r2.S3Client { return fake }

	if _, err := svc.ReserveSyncJob(ctx, 1, map[string]any{"full_reconcile": true, "dry_run": true}); err != nil {
		t.Fatal(err)
	}
	job, err := coord.ClaimNextGalleryJob(ctx, KindSync, "review", time.Now().UTC().Add(time.Minute), time.Now().UTC(), 1, []string{KindSync})
	if err != nil || job == nil {
		t.Fatalf("claim sync job: %v", err)
	}
	if err := svc.RunSyncJob(ctx, job, "review"); err != nil {
		t.Fatalf("RunSyncJob: %v", err)
	}
	after, readErr := coord.GetGalleryJob(ctx, KindSync, job.JobID)
	if readErr != nil || after == nil {
		t.Fatal(readErr)
	}
	if after.Status != "success" {
		t.Fatalf("expected success, got %q", after.Status)
	}
}
