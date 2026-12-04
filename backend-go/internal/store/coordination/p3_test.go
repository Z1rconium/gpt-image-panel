package coordination

import (
	"context"
	"testing"
	"time"
)

func TestLeasesSSESlotsGalleryJobsAndReservations(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, _ := openTestCoordStore(t)
	now := time.Now().UTC()

	// 1. Background lease & slot
	ok, err := store.AcquireBackgroundLease(ctx, "gc", "w1", now.Add(time.Minute), now, nil)
	if err != nil || !ok {
		t.Fatalf("AcquireBackgroundLease w1=(%v,%v)", ok, err)
	}
	ok2, err := store.AcquireBackgroundLease(ctx, "gc", "w2", now.Add(time.Minute), now, nil)
	if err != nil || ok2 {
		t.Fatalf("expected w2 blocked while w1 lease active: (%v,%v)", ok2, err)
	}
	if ok, err := store.ReleaseBackgroundLease(ctx, "gc", "w1", now); err != nil || !ok {
		t.Fatalf("release lease: (%v,%v)", ok, err)
	}

	slot, err := store.AcquireBackgroundSlot(ctx, "thumbnail_cpu", "owner1", 1, now.Add(time.Minute), now)
	if err != nil || slot != "thumbnail_cpu:0" {
		t.Fatalf("AcquireBackgroundSlot=(%q,%v)", slot, err)
	}
	if renewed, err := store.RenewBackgroundSlot(ctx, slot, "owner1", now.Add(2*time.Minute), now); err != nil || !renewed {
		t.Fatalf("RenewBackgroundSlot=(%v,%v)", renewed, err)
	}
	if slot2, err := store.AcquireBackgroundSlot(ctx, "thumbnail_cpu", "owner2", 1, now.Add(time.Minute), now); err != nil || slot2 != "" {
		t.Fatalf("expected slot exhausted, got (%q,%v)", slot2, err)
	}
	_, _ = store.ReleaseBackgroundSlot(ctx, slot, "owner1", now)

	// 2. SSE slots
	if ok, reason, err := store.AcquireSSESlot(ctx, "1.2.3.4", "c1", now.Add(time.Minute), now, 2, 1); err != nil || !ok || reason != "acquired" {
		t.Fatalf("AcquireSSESlot c1=(%v,%s,%v)", ok, reason, err)
	}
	if ok, reason, err := store.AcquireSSESlot(ctx, "1.2.3.4", "c2", now.Add(time.Minute), now, 2, 1); err != nil || ok || reason != "per_ip_limit" {
		t.Fatalf("expected per_ip_limit, got (%v,%s,%v)", ok, reason, err)
	}
	if _, err := store.ReleaseSSESlot(ctx, "c1", now); err != nil {
		t.Fatal(err)
	}

	// 3. Gallery job lifecycle + lease-fenced update + cancellation
	reserved, err := store.ReserveGalleryJobCapacity(ctx, &GalleryJob{
		JobID:          "job-1",
		Kind:           "nodeimage_upload",
		Status:         "queued",
		RequestedCount: 1,
		Payload:        map[string]any{"ids": []string{"img1"}},
	}, []string{"nodeimage_upload"}, 1, now)
	if err != nil || reserved == nil {
		t.Fatalf("ReserveGalleryJobCapacity=(%v,%v)", reserved, err)
	}
	if dup, err := store.ReserveGalleryJobCapacity(ctx, &GalleryJob{JobID: "job-2", Kind: "nodeimage_upload"}, []string{"nodeimage_upload"}, 1, now); err != nil || dup != nil {
		t.Fatalf("expected capacity full, got (%v,%v)", dup, err)
	}
	claimed, err := store.ClaimNextGalleryJob(ctx, "nodeimage_upload", "w1", now.Add(time.Minute), now, 1, nil)
	if err != nil || claimed == nil || claimed.Status != "running" {
		t.Fatalf("ClaimNextGalleryJob=(%v,%v)", claimed, err)
	}
	if upd, err := store.UpdateGalleryJob(ctx, "job-1", map[string]any{"progress": 50}, "wrong-owner", now, ""); err != nil || upd != nil {
		t.Fatalf("expected wrong lease owner rejected, got (%v,%v)", upd, err)
	}
	canc, err := store.RequestGalleryJobCancellation(ctx, "nodeimage_upload", "job-1", now)
	if err != nil || canc == nil || canc.Payload["cancel_requested"] != true {
		t.Fatalf("RequestGalleryJobCancellation=(%v,%v)", canc, err)
	}
	// Preserve cancel_requested on subsequent lease-fenced payload update!
	upd, err := store.UpdateGalleryJob(ctx, "job-1", map[string]any{"payload": map[string]any{"ids": []string{"img1"}}}, "w1", now, "")
	if err != nil || upd == nil || upd.Payload["cancel_requested"] != true {
		t.Fatalf("expected cancel_requested preserved, got (%v,%v)", upd, err)
	}

	// 4. Import reservations
	if ok, reason, err := store.ReserveImportUploadCapacity(ctx, "r1", "5.6.7.8", 100, 150, 2, now.Add(time.Minute), now); err != nil || !ok || reason != "reserved" {
		t.Fatalf("ReserveImportUploadCapacity=(%v,%s,%v)", ok, reason, err)
	}
	if ok, reason, err := store.ReserveImportUploadCapacity(ctx, "r2", "5.6.7.8", 100, 150, 2, now.Add(time.Minute), now); err != nil || ok || reason != "temp_space" {
		t.Fatalf("expected temp_space, got (%v,%s,%v)", ok, reason, err)
	}
	if _, err := store.ResizeImportUploadReservation(ctx, "r1", 20, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReleaseImportUploadReservation(ctx, "r1", now); err != nil {
		t.Fatal(err)
	}

	// 5. Heartbeat & auxiliary cleanup
	if err := store.TouchWorkerHeartbeat(ctx, "go-test-1", 0, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CleanupAuxiliaryState(ctx, now); err != nil {
		t.Fatal(err)
	}
}

func TestSSESlotExpiryAndBestEffortRefresh(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, _ := openTestCoordStore(t)
	now := time.Now().UTC()

	// Expired rows must not count toward quotas and must be replaceable on re-acquire.
	if ok, reason, err := store.AcquireSSESlot(ctx, "5.6.7.8", "exp-1", now.Add(-time.Minute), now, 2, 2); err != nil || !ok || reason != "acquired" {
		t.Fatalf("AcquireSSESlot expired-lease c1=(%v,%s,%v)", ok, reason, err)
	}
	if ok, reason, err := store.AcquireSSESlot(ctx, "5.6.7.8", "exp-1", now.Add(time.Minute), now, 2, 2); err != nil || !ok || reason != "acquired" {
		t.Fatalf("expected re-acquire over expired row to succeed, got (%v,%s,%v)", ok, reason, err)
	}
	if ok, reason, err := store.AcquireSSESlot(ctx, "5.6.7.8", "live-2", now.Add(time.Minute), now, 2, 2); err != nil || !ok || reason != "acquired" {
		t.Fatalf("expected live slot despite one expired row (quota 2), got (%v,%s,%v)", ok, reason, err)
	}
	if ok, reason, err := store.AcquireSSESlot(ctx, "5.6.7.8", "live-3", now.Add(time.Minute), now, 2, 2); err != nil || ok || reason != "global_limit" {
		t.Fatalf("expected global_limit with 2 active slots, got (%v,%s,%v)", ok, reason, err)
	}

	// Refreshing an already-expired slot reports missing (lease cannot resurrect).
	if res, err := store.RefreshSSESlot(ctx, "gone", now.Add(time.Minute), now); err != nil || res != SSESlotMissing {
		t.Fatalf("expected SSESlotMissing for absent row, got (%v,%v)", res, err)
	}

	// CountActiveSSESlots only counts unexpired rows.
	if n, err := store.CountActiveSSESlots(ctx, "", now); err != nil || n != 2 {
		t.Fatalf("expected 2 active slots, got %d err=%v", n, err)
	}
	if n, err := store.CountActiveSSESlots(ctx, "5.6.7.8", now.Add(2*time.Minute)); err != nil || n != 0 {
		t.Fatalf("expected 0 active slots at later now, got %d err=%v", n, err)
	}
}
