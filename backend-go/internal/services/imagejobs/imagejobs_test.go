package imagejobs

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imaging"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/ssefeed"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
	settingsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
	_ "github.com/mattn/go-sqlite3"
)

type imageAdmissionGolden struct {
	PresetResolutionID string `json:"preset_resolution_id"`
	Cases              []struct {
		Case           string  `json:"case"`
		OK             bool    `json:"ok"`
		Model          string  `json:"model"`
		APIPath        string  `json:"api_path"`
		ResponseFormat *string `json:"response_format"`
		OutputFormat   string  `json:"output_format"`
		PasteBack      *bool   `json:"paste_back"`
		Error          string  `json:"error"`
	} `json:"cases"`
}

func newTestImageJobsService(t *testing.T, extraEnv map[string]string) (*Service, *db.DB, *config.Store, string) {
	return newTestImageJobsServiceWithPool(t, extraEnv)
}

func newTestImageJobsServiceWithPool(t *testing.T, extraEnv map[string]string, poolOpts ...httpx.PoolOption) (*Service, *db.DB, *config.Store, string) {
	t.Helper()
	_ = imaging.InitVips()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "panel.db")
	imagesDir := filepath.Join(dir, "images")
	thumbsDir := filepath.Join(dir, "thumbs")
	masksDir := filepath.Join(dir, "masks")
	for _, d := range []string{imagesDir, thumbsDir, masksDir} {
		_ = os.MkdirAll(d, 0o755)
	}

	schemaBytes, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "contracts", "schema.sql"))
	if err != nil {
		t.Fatalf("read schema.sql: %v", err)
	}
	rawDB, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatalf("open sqlite3: %v", err)
	}
	var clean []string
	for _, line := range strings.Split(string(schemaBytes), "\n") {
		tr := strings.TrimSpace(line)
		if strings.HasPrefix(tr, "--") || (strings.HasPrefix(tr, "CREATE TABLE") && strings.Contains(tr, "gallery_entries_fts_")) {
			continue
		}
		clean = append(clean, line)
	}
	if _, err := rawDB.Exec(strings.Join(clean, "\n")); err != nil {
		_ = rawDB.Close()
		t.Fatalf("exec schema.sql: %v", err)
	}
	_ = rawDB.Close()

	cfg, err := config.Load(func(k string) (string, bool) {
		if v, ok := extraEnv[k]; ok {
			return v, true
		}
		switch k {
		case "DATABASE_FILE":
			return dbPath, true
		case "IMAGES_DIR":
			return imagesDir, true
		case "THUMBNAILS_DIR":
			return thumbsDir, true
		case "MASKS_DIR":
			return masksDir, true
		case "DATA_DIR":
			return dir, true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if raw, ok := extraEnv["IMAGE_JOB_UNIT_POLL_INTERVAL_SECONDS"]; ok && raw == "0.05" {
		cfg.ImageJobUnitPollIntervalSeconds = 0.05
	}
	pool := httpx.NewClientPool(cfg, poolOpts...)
	t.Cleanup(pool.Close)
	cfgStore := config.NewStore(cfg)
	metrics := observability.NewMetricsStore(256)
	database, err := db.Open(cfgStore, metrics, nil)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	ctx := context.Background()
	coord := coordination.NewStore(database)
	gal := gallerystore.NewStore(database)
	setStore := settingsstore.NewStore(database, cfgStore)
	if _, err := setStore.LoadSettings(ctx); err != nil {
		t.Fatalf("LoadSettings: %v", err)
	}
	store := ijstore.NewStore(database, metrics)
	svc := NewService(Dependencies{
		CfgStore:   cfgStore,
		DB:         database,
		Store:      store,
		Gallery:    gal,
		Settings:   setStore,
		Coord:      coord,
		ClientPool: pool,
		Metrics:    metrics,
	})
	return svc, database, cfgStore, dir
}

func TestAdmissionGoldenVectors(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "golden", "image_admission.json"))
	if err != nil {
		t.Fatalf("read golden fixture: %v", err)
	}
	var golden imageAdmissionGolden
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatalf("unmarshal golden fixture: %v", err)
	}

	openaiPreset := settingsstore.PresetRecord{
		ID:                    "p-openai",
		Name:                  "OpenAI",
		APIPath:               "/v1/images/generations",
		DefaultModel:          "gpt-image-2",
		DefaultResponseFormat: "url",
		ProviderKind:          "openai",
	}
	asyncPreset := settingsstore.PresetRecord{
		ID:           "p-async",
		Name:         "Async",
		APIPath:      "/v1/images/generations",
		DefaultModel: "vendor/m",
		ProviderKind: "async_json",
		ProviderConfig: map[string]any{
			"version": 2,
			"auth":    map[string]any{"header": "Authorization", "scheme": "Bearer"},
			"submit":  map[string]any{"path": "/submit", "body": map[string]any{"prompt": "{{prompt}}"}},
			"poll": map[string]any{
				"task_id_path": "$.id", "url_template": "/poll/{{task_id}}",
				"status_path": "$.status", "done": []any{"done"}, "failed": []any{"err"},
			},
			"result":       map[string]any{"images_path": "$.images", "image_kind": "url"},
			"capabilities": map[string]any{"formats": []any{"png", "webp"}},
		},
	}

	// Verify ResolveEffectivePreset
	pID := "p-async"
	resolved, err := ResolveEffectivePreset(&pID, &settingsstore.SettingsPayload{
		ActivePresetID: openaiPreset.ID,
		Presets:        []settingsstore.PresetRecord{openaiPreset, asyncPreset},
	}, nil)
	if err != nil || resolved.ID != golden.PresetResolutionID {
		t.Fatalf("ResolveEffectivePreset got (%q, %v), want %q", resolved.ID, err, golden.PresetResolutionID)
	}

	mustGen := func(m map[string]any) *generation.GenerateRequest {
		r, err := generation.ParseGenerateObject(m)
		if err != nil {
			t.Fatalf("ParseGenerateObject(%v): %v", m, err)
		}
		return r
	}
	mustEdit := func(m map[string]any) *generation.EditRequest {
		r, err := generation.ParseEditObject(m)
		if err != nil {
			t.Fatalf("ParseEditObject(%v): %v", m, err)
		}
		return r
	}

	type testSpec struct {
		op     string
		preset settingsstore.PresetRecord
		gen    *generation.GenerateRequest
		edit   *generation.EditRequest
		inputs *EditInputs
	}
	specs := map[string]testSpec{
		"openai_default": {
			op: "generation", preset: openaiPreset,
			gen: mustGen(map[string]any{"prompt": "hello"}),
		},
		"openai_26_svg": {
			op: "generation", preset: openaiPreset,
			gen: mustGen(map[string]any{"prompt": "vec", "model": "gpt-image-2.6-flare", "output_format": "svg", "complexity": "low"}),
		},
		"openai_26_svg_partial_rejected": {
			op: "generation", preset: openaiPreset,
			gen: mustGen(map[string]any{"prompt": "vec", "model": "gpt-image-2.6-flare", "output_format": "svg", "partial_images": 1}),
		},
		"async_stream_rejected": {
			op: "generation", preset: asyncPreset,
			gen: mustGen(map[string]any{"prompt": "hi", "stream": true}),
		},
		"async_format_rejected": {
			op: "generation", preset: asyncPreset,
			gen: mustGen(map[string]any{"prompt": "hi", "model": "gpt-image-2.6-flare", "output_format": "gif"}),
		},
		"edit_mask_markup_conflict": {
			op: "edit", preset: openaiPreset,
			edit: mustEdit(map[string]any{"prompt": "edit"}),
			inputs: &EditInputs{
				Sources: []EditImageSource{{TempPath: "/tmp/s.png", Filename: "s.png", ContentType: "image/png", ByteSize: 100, Role: "image"}},
				Mask:    &EditImageSource{TempPath: "/tmp/m.png", Filename: "m.png", ContentType: "image/png", ByteSize: 100, Role: "mask"},
				Markup:  &EditImageSource{TempPath: "/tmp/k.png", Filename: "k.png", ContentType: "image/png", ByteSize: 100, Role: "markup"},
			},
		},
		"edit_25_bad_source_mime": {
			op: "edit", preset: openaiPreset,
			edit: mustEdit(map[string]any{"prompt": "edit", "model": "gpt-image-2.5"}),
			inputs: &EditInputs{
				Sources: []EditImageSource{{TempPath: "/tmp/s.gif", Filename: "s.gif", ContentType: "image/gif", ByteSize: 100, Role: "image"}},
			},
		},
	}

	for _, gc := range golden.Cases {
		spec, ok := specs[gc.Case]
		if !ok {
			t.Fatalf("missing test spec for %q", gc.Case)
		}
		admitted, err := AdmitImageJob(spec.gen, spec.edit, spec.op, spec.preset, spec.preset.APIPath, spec.inputs, nil, true)
		if !gc.OK {
			if err == nil {
				t.Fatalf("case %s: expected error %q, got nil", gc.Case, gc.Error)
			}
			if !strings.Contains(err.Error(), gc.Error) {
				t.Fatalf("case %s: got error %q, want %q", gc.Case, err.Error(), gc.Error)
			}
			continue
		}
		if err != nil {
			t.Fatalf("case %s: unexpected error: %v", gc.Case, err)
		}
		if admitted.Model != gc.Model {
			t.Fatalf("case %s: model=%q want %q", gc.Case, admitted.Model, gc.Model)
		}
		if admitted.APIPath != gc.APIPath {
			t.Fatalf("case %s: api_path=%q want %q", gc.Case, admitted.APIPath, gc.APIPath)
		}
		if admitted.Generate.OutputFormat != gc.OutputFormat {
			t.Fatalf("case %s: output_format=%q want %q", gc.Case, admitted.Generate.OutputFormat, gc.OutputFormat)
		}
		switch {
		case gc.ResponseFormat == nil && admitted.Generate.ResponseFormat != nil:
			t.Fatalf("case %s: response_format=%q want nil", gc.Case, *admitted.Generate.ResponseFormat)
		case gc.ResponseFormat != nil && (admitted.Generate.ResponseFormat == nil || *admitted.Generate.ResponseFormat != *gc.ResponseFormat):
			t.Fatalf("case %s: response_format=%v want %q", gc.Case, admitted.Generate.ResponseFormat, *gc.ResponseFormat)
		}
	}
}

func TestSettleTerminalInvariants(t *testing.T) {
	svc, _, cfgStore, dir := newTestImageJobsService(t, nil)
	ctx := context.Background()

	var jobEvents []ssefeed.Event
	var listEvents []ssefeed.Event
	stubEdges := func(context.Context, []string) (map[string]string, error) { return map[string]string{}, nil }
	stubEvent := func(context.Context, string) (ssefeed.Event, error) { return ssefeed.Event{Missing: true}, nil }
	svc.SetSSEFeeds(
		ssefeed.NewKeyedFeed("job", cfgStore, svc.metrics, nil, "poll", 50*time.Millisecond, stubEdges, stubEvent),
		ssefeed.NewKeyedFeed("list", cfgStore, svc.metrics, nil, "poll", 50*time.Millisecond, stubEdges, stubEvent),
	)
	jobFeed, listFeed := svc.ensureSSEFeeds()
	_, unsubJob := jobFeed.Subscribe(ctx, "job-settle")
	defer unsubJob()
	_, unsubList := listFeed.Subscribe(ctx, "all")
	defer unsubList()
	_ = jobEvents
	_ = listEvents

	srcFile := filepath.Join(dir, "staged.png")
	_ = os.WriteFile(srcFile, []byte("png"), 0o644)

	now := utils.UTCNow(time.Now().UTC())
	op := "edit"
	nVal := 1
	job := &ijstore.JobRecord{
		JobID:     "job-settle",
		Status:    "queued",
		Operation: &op,
		N:         &nVal,
		CreatedAt: now,
		UpdatedAt: now,
	}
	editSources := []map[string]any{{"temp_path": srcFile, "role": "image", "byte_size": 3}}
	if _, _, err := svc.store.EnqueueImageJob(ctx, job, "edit", map[string]any{"prompt": "hi"}, 1, "", "", "/v1/images/edits", editSources, 3, 2, 10, 1024*1024); err != nil {
		t.Fatalf("EnqueueImageJob: %v", err)
	}

	// Claim unit so runningCount == 1
	claimed, err := svc.store.ClaimNextImageJobUnit(ctx, "w1", "tok1", utils.UTCNow(time.Now().UTC().Add(time.Minute)), now, 2, 2, 5)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimNextImageJobUnit: %v", err)
	}

	// 1. Cancel with running > 0 keeps source file alive (release_only policy)
	row, err := svc.SettleTerminal(ctx, "job-settle", TerminalOutcome{
		IsCancel:      true,
		CancelMessage: "Generation job cancelled",
	}, false, "edit", true)
	if err != nil || row == nil || row.Status != "cancelled" {
		t.Fatalf("SettleTerminal cancel: row=%+v err=%v", row, err)
	}
	if _, statErr := os.Stat(srcFile); statErr != nil {
		t.Fatalf("expected temp source file kept while runningCount>0, got err=%v", statErr)
	}

	// Second cancel attempt with requireTransition=true -> 409 conflict
	if _, err := svc.SettleTerminal(ctx, "job-settle", TerminalOutcome{IsCancel: true}, false, "edit", true); err == nil {
		t.Fatal("expected duplicate SettleTerminal requireTransition error")
	}

	// 2. Finalize job-delete with Sources="delete" removes temp file
	srcFile2 := filepath.Join(dir, "staged2.png")
	_ = os.WriteFile(srcFile2, []byte("png"), 0o644)
	opGen := "edit"
	job2 := &ijstore.JobRecord{JobID: "job-del", Status: "queued", Operation: &opGen, N: &nVal, CreatedAt: now, UpdatedAt: now}
	_, u2s, err := svc.store.EnqueueImageJob(ctx, job2, "edit", map[string]any{"prompt": "hi"}, 1, "", "", "/v1/images/edits", []map[string]any{{"temp_path": srcFile2, "role": "image", "byte_size": 3}}, 3, 2, 10, 1024*1024)
	if err != nil || len(u2s) != 1 {
		t.Fatalf("EnqueueImageJob 2: %v", err)
	}
	cl2, err := svc.store.ClaimNextImageJobUnit(ctx, "w1", "tok2", utils.UTCNow(time.Now().UTC().Add(time.Minute)), now, 2, 2, 5)
	if err != nil || cl2 == nil {
		t.Fatalf("ClaimNextImageJobUnit 2: %v", err)
	}
	if _, err := svc.store.CompleteImageJobUnit(ctx, cl2.UnitID, "tok2", map[string]any{"images": []any{map[string]any{"image_id": "img-1", "image_url": "/api/image/a.png", "filename": "a.png"}}}, map[string]float64{}, "0.10s", now, nil, nil); err != nil {
		t.Fatalf("CompleteImageJobUnit: %v", err)
	}
	row2, err := svc.AggregateParentImageJob(ctx, "job-del", true)
	if err != nil || row2 == nil || row2.Status != "success" {
		t.Fatalf("AggregateParentImageJob: row=%+v err=%v", row2, err)
	}
	if _, statErr := os.Stat(srcFile2); !os.IsNotExist(statErr) {
		t.Fatalf("expected temp source file deleted after finalize, got err=%v", statErr)
	}
}

func TestSessionAndExecutionRecoveryAndFencing(t *testing.T) {
	svc, _, _, _ := newTestImageJobsService(t, nil)
	ctx := context.Background()
	now := utils.UTCNow(time.Now().UTC())
	op := "generation"
	nVal := 1
	pID := "async-p"

	// Seed an async preset in DB
	st, err := svc.settings.LoadSettings(ctx)
	if err != nil {
		t.Fatalf("LoadSettings: %v", err)
	}
	_ = st
	// Insert async preset row
	err = svc.db.WriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `
			INSERT INTO api_presets (id, name, api_url, api_key, api_path, default_model, default_response_format, supports_mask, prompt_guard, provider_kind, provider_config, position, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, 0, 0, 'async_json', ?, 10, ?, ?)`,
			pID, "AsyncTest", "https://api.example.com", "sk-secret", "/v1/images/generations", "vendor/m", "url",
			`{"version":2,"auth":{"header":"Authorization","scheme":"Bearer"},"submit":{"path":"/sub","body":{"prompt":"{{prompt}}"}},"poll":{"task_id_path":"$.id","url_template":"/p/{{task_id}}","status_path":"$.s","done":["done"],"failed":["err"]},"result":{"images_path":"$.imgs","image_kind":"url"}}`,
			now, now,
		)
		return err
	})
	if err != nil {
		t.Fatalf("insert async preset: %v", err)
	}
	// Out-of-band SQL write: drop the settings cache so later loads see the seeded preset.
	svc.settings.InvalidateCachedSettings()

	// 1. results_ready checkpoint replay completes without touching upstream
	jobReady := &ijstore.JobRecord{JobID: "j-ready", Status: "queued", Operation: &op, N: &nVal, APIPresetID: &pID, CreatedAt: now, UpdatedAt: now}
	if _, _, err := svc.store.EnqueueImageJob(ctx, jobReady, op, map[string]any{"prompt": "hi"}, 1, pID, "AsyncTest", "/v1/images/generations", nil, 0, 2, 10, 0); err != nil {
		t.Fatalf("enqueue j-ready: %v", err)
	}
	clReady, err := svc.store.ClaimNextImageJobUnit(ctx, "w1", "tok-ready", utils.UTCNow(time.Now().UTC().Add(time.Minute)), now, 2, 2, 5)
	if err != nil || clReady == nil {
		t.Fatalf("claim j-ready: %v", err)
	}
	readyState := map[string]any{
		"phase": "results_ready",
		"completion": map[string]any{
			"result":       map[string]any{"images": []any{map[string]any{"image_id": "i1", "image_url": "/api/image/x.png", "filename": "x.png"}}},
			"duration":     "0.50s",
			"completed_at": now,
		},
	}
	wrote, err := svc.store.WriteImageJobUnitRemote(ctx, clReady.UnitID, "tok-ready", readyState, true)
	if err != nil || !wrote {
		t.Fatalf("write checkpoint: wrote=%v err=%v", wrote, err)
	}
	clReady.Remote = readyState
	clReady.Checkpointed = true
	if err := svc.RunClaimedImageUnit(ctx, clReady, "w1"); err != nil {
		t.Fatalf("RunClaimedImageUnit j-ready: %v", err)
	}
	finalReady, _ := svc.store.GetGenerateJob(ctx, "j-ready")
	if finalReady == nil || finalReady.Status != "success" || len(finalReady.Images) != 1 {
		t.Fatalf("expected j-ready success with 1 image, got %+v", finalReady)
	}

	// 2. submit_unknown without idempotency header transitions to interrupted without resubmitting
	jobUnk := &ijstore.JobRecord{JobID: "j-unk", Status: "queued", Operation: &op, N: &nVal, APIPresetID: &pID, CreatedAt: now, UpdatedAt: now}
	if _, _, err := svc.store.EnqueueImageJob(ctx, jobUnk, op, map[string]any{"prompt": "hi"}, 1, pID, "AsyncTest", "/v1/images/generations", nil, 0, 2, 10, 0); err != nil {
		t.Fatalf("enqueue j-unk: %v", err)
	}
	clUnk, _ := svc.store.ClaimNextImageJobUnit(ctx, "w1", "tok-unk", utils.UTCNow(time.Now().UTC().Add(time.Minute)), now, 2, 2, 5)
	clUnk.Remote = map[string]any{"phase": "submitting", "submitted_at": now}
	clUnk.Checkpointed = true
	if err := svc.RunClaimedImageUnit(ctx, clUnk, "w1"); err != nil {
		t.Fatalf("RunClaimedImageUnit j-unk: %v", err)
	}
	uUnkRow, _ := svc.store.GetImageJobUnit(ctx, clUnk.UnitID)
	if uUnkRow == nil || uUnkRow.Status != "interrupted" || uUnkRow.Diagnostics["code"] != "submit_unknown" {
		t.Fatalf("expected interrupted submit_unknown, got %+v", uUnkRow)
	}

	// 3. Lease loss fencing & async_json shouldCancelRemote DB guard
	jobFen := &ijstore.JobRecord{JobID: "j-fen", Status: "queued", Operation: &op, N: &nVal, APIPresetID: &pID, CreatedAt: now, UpdatedAt: now}
	_, _, _ = svc.store.EnqueueImageJob(ctx, jobFen, op, map[string]any{"prompt": "hi"}, 1, pID, "AsyncTest", "/v1/images/generations", nil, 0, 2, 10, 0)
	clFen, _ := svc.store.ClaimNextImageJobUnit(ctx, "w1", "tok-fen", utils.UTCNow(time.Now().UTC().Add(time.Minute)), now, 2, 2, 5)

	ex := &unitExecution{
		svc: svc, unit: clFen, unitID: clFen.UnitID, parentJobID: "j-fen", operation: "generation",
		claimToken: "tok-fen", asyncProvider: true,
		session: NewImageUnitSession(svc, clFen.UnitID, "j-fen", "generation", "tok-fen", "w1"),
	}
	// While still running, shutdown must NOT authorize remote cancel
	if ex.shouldCancelRemote(ctx) {
		t.Fatal("shouldCancelRemote must be false while unit status is running")
	}
	// Outer cancel on asyncProvider must leave unit checkpoint untouched (still running)
	ex.cancel()
	uStillRunning, _ := svc.store.GetImageJobUnit(ctx, clFen.UnitID)
	if uStillRunning == nil || uStillRunning.Status != "running" {
		t.Fatalf("expected async_provider shutdown cancel to keep unit running for recovery, got %+v", uStillRunning)
	}
	// Once DB marks unit cancelled via parent cancel, shouldCancelRemote returns true
	_, _, _, _ = svc.store.CancelGenerateJobWithCountsTx(ctx, "j-fen", "cancelled")
	if !ex.shouldCancelRemote(ctx) {
		t.Fatal("shouldCancelRemote must be true when DB unit status is cancelled")
	}
	// Stale claim_token checkpoint write sets MarkLeaseLost and returns ErrUnitLeaseLost
	err = ex.writeRemoteCheckpoint(ctx, map[string]any{"phase": "submitted"})
	if err != ErrUnitLeaseLost || !ex.session.IsLeaseLost() {
		t.Fatalf("expected ErrUnitLeaseLost on stale token, got err=%v lost=%v", err, ex.session.IsLeaseLost())
	}
}

func TestBuildPreviewDataURLMatchesLegacyFormat(t *testing.T) {
	t.Parallel()
	payload := []byte("streaming partial frame bytes")
	got := buildPreviewDataURL("image/jpeg", payload)
	want := fmt.Sprintf("data:%s;base64,%s", "image/jpeg", base64.StdEncoding.EncodeToString(payload))
	if got != want {
		t.Fatalf("data URL mismatch:\n got=%q\nwant=%q", got, want)
	}
	if got != "data:image/jpeg;base64,"+base64.StdEncoding.EncodeToString(payload) {
		t.Fatal("unexpected base64 encoding")
	}
}

func TestPreviewCacheByteBudgetEviction(t *testing.T) {
	t.Parallel()
	svc, _, _, _ := newTestImageJobsService(t, nil)

	// Two 4-byte data URLs per frame: publish enough distinct slots to exceed
	// a byte budget far below the entry cap.
	frameBytes := 1_000_000
	for i := 0; i < 80; i++ {
		svc.PublishPreview(PreviewFrame{
			JobID:     "job-budget",
			UnitIndex: i,
			CallIndex: 0,
			Sequence:  i + 1,
			MimeType:  "image/png",
			DataURL:   strings.Repeat("x", frameBytes),
		})
	}
	svc.mu.Lock()
	cachedBytes := svc.previewBytesSum
	slots := len(svc.previews["job-budget"])
	orderLen := svc.previewLRU.Len()
	svc.mu.Unlock()

	if cachedBytes > previewCacheMaxTotalBytes {
		t.Fatalf("cache bytes %d exceeds budget %d", cachedBytes, previewCacheMaxTotalBytes)
	}
	// Eviction drops the oldest slots: roughly budget/frameBytes entries remain.
	if slots != orderLen {
		t.Fatalf("order entries %d diverged from cached slots %d", orderLen, slots)
	}

	// Replacing an existing (retained) key must not double-count bytes: use the
	// newest slot, which byte-budget eviction cannot have dropped yet.
	svc.PublishPreview(PreviewFrame{
		JobID:     "job-budget",
		UnitIndex: 79,
		CallIndex: 0,
		Sequence:  999,
		MimeType:  "image/png",
		DataURL:   strings.Repeat("y", 100),
	})
	svc.mu.Lock()
	afterReplace := svc.previewBytesSum
	svc.mu.Unlock()
	if afterReplace != cachedBytes-1_000_000+100 {
		t.Fatalf("replacement misaccounted bytes: %d (want %d)", afterReplace, cachedBytes-1_000_000+100)
	}

	// Clearing a job must zero its contribution and compact previewOrder.
	svc.dropJobMemory("job-budget")
	svc.mu.Lock()
	afterClear := svc.previewBytesSum
	afterClearOrderLen := svc.previewLRU.Len()
	svc.mu.Unlock()
	if afterClear != 0 || afterClearOrderLen != 0 {
		t.Fatalf("expected zero cached preview bytes and order entries after dropJobMemory, got bytes=%d order=%d", afterClear, afterClearOrderLen)
	}
}

func TestPreviewCacheLRUOrderAndUnitCleanup(t *testing.T) {
	t.Parallel()
	svc, _, cfgStore, _ := newTestImageJobsService(t, nil)
	cfg := cfgStore.Load().Clone()
	cfg.PreviewCacheMaxEntries = 2
	cfgStore.Swap(cfg)

	svc.PublishPreview(PreviewFrame{JobID: "j", UnitIndex: 0, DataURL: "aaa"})
	svc.PublishPreview(PreviewFrame{JobID: "j", UnitIndex: 1, DataURL: "bbb"})
	// Refresh unit 0 so unit 1 becomes the LRU victim.
	svc.PublishPreview(PreviewFrame{JobID: "j", UnitIndex: 0, DataURL: "aaa2"})
	svc.PublishPreview(PreviewFrame{JobID: "j", UnitIndex: 2, DataURL: "ccc"})

	svc.mu.Lock()
	_, hasU0 := svc.previews["j"][previewSlotKey{unitIndex: 0}]
	_, hasU1 := svc.previews["j"][previewSlotKey{unitIndex: 1}]
	_, hasU2 := svc.previews["j"][previewSlotKey{unitIndex: 2}]
	svc.mu.Unlock()
	if !hasU0 || hasU1 || !hasU2 {
		t.Fatalf("expected LRU eviction of unit 1; got u0=%v u1=%v u2=%v", hasU0, hasU1, hasU2)
	}

	svc.ClearUnitPreviews("j", 0)
	svc.mu.Lock()
	orderLen := svc.previewLRU.Len()
	svc.mu.Unlock()
	if orderLen != 1 {
		t.Fatalf("expected previewOrder compacted to 1 after ClearUnitPreviews, got %d", orderLen)
	}
}

func TestUnitCleanupClearsPreviewsAndThrottlesIntermediateAggregation(t *testing.T) {
	svc, _, _, _ := newTestImageJobsService(t, nil)
	ctx := context.Background()
	now := utils.UTCNow(time.Now().UTC())
	op := "generation"
	nVal := 2
	job := &ijstore.JobRecord{JobID: "job-mid", Status: "queued", Operation: &op, N: &nVal, CreatedAt: now, UpdatedAt: now}
	if _, _, err := svc.store.EnqueueImageJob(ctx, job, op, map[string]any{"prompt": "hi"}, 2, "", "", "/v1/images/generations", nil, 0, 2, 10, 0); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	u0, err := svc.store.ClaimNextImageJobUnit(ctx, "w1", "tok-0", utils.UTCNow(time.Now().UTC().Add(time.Minute)), now, 2, 2, 5)
	if err != nil || u0 == nil {
		t.Fatalf("claim u0: %v", err)
	}
	// Leave u1 queued (active) while u0 completes.
	if _, err := svc.store.CompleteImageJobUnit(ctx, u0.UnitID, "tok-0", map[string]any{
		"images": []any{map[string]any{"image_id": "img-0", "image_url": "/api/image/0.png", "filename": "0.png"}},
	}, map[string]float64{}, "0.10s", now, nil, nil); err != nil {
		t.Fatalf("complete u0: %v", err)
	}

	svc.PublishPreview(PreviewFrame{JobID: "job-mid", UnitIndex: u0.UnitIndex, DataURL: "preview-0"})
	ex := &unitExecution{
		svc:         svc,
		unit:        u0,
		unitID:      u0.UnitID,
		parentJobID: "job-mid",
		claimToken:  "tok-0",
		session:     NewImageUnitSession(svc, u0.UnitID, "job-mid", op, "tok-0", "w1"),
	}
	ex.cleanup()

	svc.mu.Lock()
	_, previewStillCached := svc.previews["job-mid"][previewSlotKey{unitIndex: u0.UnitIndex}]
	svc.mu.Unlock()
	if previewStillCached {
		t.Fatal("expected unit 0 preview cleared immediately on cleanup even while sibling units remain active")
	}

	parent, err := svc.store.GetGenerateJob(ctx, "job-mid")
	if err != nil || parent == nil {
		t.Fatalf("get parent: %v", err)
	}
	if parent.CompletedCount == nil || *parent.CompletedCount != 1 || len(parent.Images) != 1 {
		t.Fatalf("expected parent immediately updated with unit 0 completion, got completed=%v images=%d", parent.CompletedCount, len(parent.Images))
	}
}
