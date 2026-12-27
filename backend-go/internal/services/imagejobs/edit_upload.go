package imagejobs

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	domainerr "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
)

// P1-10: edit uploads reserve temp-space before any staging copy, count the
// actual streamed bytes, and hand the reservation off atomically to the formal
// queue reservation at enqueue time. Reservation rows live in the
// edit_source_reservations table under ijstore.EditUploadReservationPrefix, so the
// early admission checks here and EnqueueImageJob's formal check account for
// the same combined byte total.

// Shared admission errors for edit upload staging. They are immutable, so a
// single instance per class is safe to return from every rejection.
var (
	errEditUploadTooLarge        = &domainerr.DomainError{Status: http.StatusRequestEntityTooLarge, Detail: "Request body too large"}
	errEditUploadStagingFull     = &domainerr.DomainError{Status: http.StatusTooManyRequests, Detail: "Edit source staging is full"}
	errEditUploadTooMany         = &domainerr.DomainError{Status: http.StatusTooManyRequests, Detail: "Too many concurrent edit uploads"}
	errEditUploadReservationGone = &domainerr.DomainError{Status: http.StatusInternalServerError, Detail: "Edit upload reservation was released"}
)

func editUploadReservationError(reason string) error {
	switch reason {
	case ijstore.EditUploadReasonTooLarge:
		return errEditUploadTooLarge
	case ijstore.EditUploadReasonTempSpaceFull:
		return errEditUploadStagingFull
	case ijstore.EditUploadReasonTooManyInFlight:
		return errEditUploadTooMany
	default:
		return errEditUploadReservationGone
	}
}

func isEditUploadReservationErr(err error) bool {
	return errors.Is(err, errEditUploadTooLarge) ||
		errors.Is(err, errEditUploadStagingFull) ||
		errors.Is(err, errEditUploadTooMany)
}

// EditUploadBudgetBytes returns the pending edit-source byte budget shared by
// in-flight multipart, gallery, and Agent staging plus enqueued jobs, mirroring
// the EnqueueImageJob derivation (config default 200 MiB; non-positive means
// unlimited).
func (s *Service) EditUploadBudgetBytes() int64 {
	mb := int64(200)
	if cfg := s.cfgStore.Load(); cfg != nil && cfg.MaxPendingEditSourceMB >= 0 {
		mb = int64(cfg.MaxPendingEditSourceMB)
	}
	return mb * 1024 * 1024
}

// editUploadMaxInFlight caps concurrent validating edit uploads by the derived
// queue capacity: every validating request is destined for the job queue, so
// more in-flight validations than maxActive+maxQueued can never all enqueue.
func (s *Service) editUploadMaxInFlight() int {
	maxActive, maxQueued := 10, 50
	if cfg := s.cfgStore.Load(); cfg != nil {
		if cfg.MaxActiveGenerateJobs > 0 {
			maxActive = cfg.MaxActiveGenerateJobs
		}
		if cfg.MaxQueuedGenerateJobs >= 0 {
			maxQueued = cfg.MaxQueuedGenerateJobs
		}
	}
	return max(1, maxActive+maxQueued)
}

// EditUploadReservation is a releasable pre-enqueue temp-space reservation for
// one edit upload request (P1-10). Acquire it before staging any bytes, grow it
// while actual bytes stream in, correct it to the actual size before enqueue,
// and hand it off atomically to the formal queue reservation via
// EnqueueImageJob(WithEditUploadHandoff(...)). The SQLite row is the authority;
// bytes is a same-goroutine cache of the last known value.
type EditUploadReservation struct {
	s      *Service
	id     string
	budget int64

	mu    sync.Mutex
	bytes int64
}

// AcquireEditUploadReservation takes a staging reservation for estimate bytes.
// Content-Length may seed the estimate but is never trusted as a bound: staged
// bytes are counted and the reservation grows under the budget while parts
// stream. A request whose estimate alone exceeds the budget is rejected as
// "Request body too large" before the body is read.
func (s *Service) AcquireEditUploadReservation(ctx context.Context, estimate int64) (*EditUploadReservation, error) {
	budget := s.EditUploadBudgetBytes()
	id := ijstore.EditUploadReservationPrefix + utils.NewCorrelationID()
	reserved, reason, err := s.store.AcquireEditUploadReservation(ctx, id, max(0, estimate), budget, s.editUploadMaxInFlight(), time.Now().UTC())
	if err != nil {
		return nil, err
	}
	if !reserved {
		return nil, editUploadReservationError(reason)
	}
	return &EditUploadReservation{s: s, id: id, bytes: max(0, estimate), budget: budget}, nil
}

// ID returns the reservation row key used for the enqueue handoff.
func (r *EditUploadReservation) ID() string {
	if r == nil {
		return ""
	}
	return r.id
}

// ReservedBytes returns the last known reservation size.
func (r *EditUploadReservation) ReservedBytes() int64 {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.bytes
}

// ensureCapacity raises the reservation to at least needed bytes, re-verifying
// the budget when growth is required. It is a cheap no-op while the
// reservation already covers the staged total.
func (r *EditUploadReservation) ensureCapacity(ctx context.Context, needed int64) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ensureCapacityLocked(ctx, needed)
}

func (r *EditUploadReservation) ensureCapacityLocked(ctx context.Context, needed int64) error {
	if needed <= r.bytes {
		return nil
	}
	ok, reason, err := r.s.store.SetEditUploadReservationSize(ctx, r.id, needed, r.budget, time.Now().UTC())
	if err != nil {
		return err
	}
	if !ok {
		return editUploadReservationError(reason)
	}
	r.bytes = needed
	return nil
}

// reserveAdditional atomically grows the reservation by additional bytes.
// Gallery copies use this before their first temp-file write.
func (r *EditUploadReservation) reserveAdditional(ctx context.Context, additional int64) error {
	if r == nil || additional <= 0 {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ensureCapacityLocked(ctx, r.bytes+additional)
}

// settle corrects the reservation to the actual staged total: growth past the
// current reservation is budget-verified, shrinking is unconditional.
func (r *EditUploadReservation) settle(ctx context.Context, actual int64) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.settleLocked(ctx, actual)
}

func (r *EditUploadReservation) settleLocked(ctx context.Context, actual int64) error {
	if actual < 0 {
		return errEditUploadReservationGone
	}
	if actual == r.bytes {
		return nil
	}
	ok, reason, err := r.s.store.SetEditUploadReservationSize(ctx, r.id, actual, r.budget, time.Now().UTC())
	if err != nil {
		return err
	}
	if !ok {
		return editUploadReservationError(reason)
	}
	r.bytes = actual
	return nil
}

// releaseReplacedInput releases the original raw allocation after an atomic
// EXIF rename. The normalized output was already added by reserveAdditional
// before the temporary write, so adding it here would count it twice.
func (r *EditUploadReservation) releaseReplacedInput(ctx context.Context, previous int64) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.settleLocked(ctx, r.bytes-previous)
}

// Release deletes the reservation row. It is idempotent: after the enqueue
// handoff the row is already gone and Release is a no-op.
func (r *EditUploadReservation) Release() {
	if r == nil || r.s == nil || r.id == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// Release may run from a defer after the request context is gone; use a
	// detached context like the gallery import reservation does.
	_, _ = r.s.store.ReleaseEditSourceReservation(context.Background(), r.id)
	r.bytes = 0
}

// stagedUploadPart is one spooled multipart file part with its part metadata.
type stagedUploadPart struct {
	filename    string
	contentType string
	src         EditImageSource
}

// EditUploadStaging spools the file parts of one edit multipart request into
// the edit-source staging area exactly once each (P1-10), replacing the
// ParseMultipartForm spool-then-re-read double copy. Parts may arrive in any
// field order: file parts are spooled size-limited as they arrive, then Finish
// validates in dependency order. It is single-goroutine: the router's parse
// loop owns it from creation until handoff or cleanup.
//
// Per-file violations do not abort the parse (value fields must still win over
// them in the response contract); they are recorded per category and reported
// by Finish in the previous parse-then-stage order. Body-level failures
// (malformed data, route-cap overflow, timeouts) and reservation admission
// failures abort immediately.
type EditUploadStaging struct {
	s   *Service
	res *EditUploadReservation

	stagedFiles []EditImageSource
	stagedBytes int64

	markupParts   []stagedUploadPart
	maskParts     []stagedUploadPart
	imageParts    []stagedUploadPart // field "image", arrival order
	imageArrParts []stagedUploadPart // field "image[]", arrival order

	maskPartCount   int
	markupPartCount int
	imagePartCount  int // arrived "image" parts, staged or rejected
	imageArrCount   int // arrived "image[]" parts, staged or rejected

	valueTooLarge bool

	// Recorded violations, reported in the old prepare order:
	// conflict -> markup -> mask -> count -> image.
	conflictErr error
	markupErr   error
	maskErr     error
	countErr    error
	imageErr    error

	stopped   bool // any violation recorded: stop staging, keep draining
	handedOff bool
}

// NewEditUploadStaging starts staging for one request bound to res (may be nil
// for callers that do not reserve).
func (s *Service) NewEditUploadStaging(res *EditUploadReservation) *EditUploadStaging {
	return &EditUploadStaging{s: s, res: res}
}

// reservationReader counts streamed bytes against the staging reservation,
// growing it while progress is made. Admission failures surface as their own
// DomainErrors so the spooler preserves the response class.
type reservationReader struct {
	ctx context.Context
	st  *EditUploadStaging
	r   io.Reader
}

func (rr *reservationReader) Read(p []byte) (int, error) {
	n, err := rr.r.Read(p)
	if n > 0 {
		next := rr.st.stagedBytes + int64(n)
		// On a failed grow the chunk is discarded rather than passed on, so
		// the staged file never exceeds the approved reservation cap.
		if gerr := rr.st.res.ensureCapacity(rr.ctx, next); gerr != nil {
			return 0, gerr
		}
		rr.st.stagedBytes = next
	}
	return n, err
}

// StageFilePart spools one file part by field name.
func (st *EditUploadStaging) StageFilePart(ctx context.Context, field, filename, contentType string, body io.Reader) error {
	switch field {
	case "markup":
		st.markupPartCount++
		if st.markupPartCount > 1 {
			st.setErr(&st.markupErr, domainerr.New(http.StatusUnprocessableEntity, "Upload one PNG markup layer"))
		}
		if st.maskPartCount > 0 {
			st.setErr(&st.conflictErr, domainerr.New(http.StatusUnprocessableEntity, "Mask and markup cannot be combined"))
		}
		if st.stopped {
			return st.drain(body)
		}
		maxBytes := int64(EditInputLimitBytes - 1)
		if cfg := st.s.cfgStore.Load(); cfg != nil && cfg.MaxFileSizeMB > 0 {
			cfgCap := int64(cfg.MaxFileSizeMB) * 1024 * 1024
			if cfgCap < maxBytes {
				maxBytes = cfgCap
			}
		}
		return st.spool(ctx, &st.markupParts, defaultPartFilename(filename, "markup.png"), "image/png",
			"Markup is empty", "Markup must be smaller than 50 MiB", "Failed to read markup", maxBytes, body,
			func(err error) { st.setErr(&st.markupErr, err) })
	case "mask":
		st.maskPartCount++
		if st.maskPartCount > 1 {
			st.setErr(&st.maskErr, &domainerr.DomainError{Status: http.StatusBadRequest, Detail: "Only one mask is supported."})
		}
		if st.markupPartCount > 0 {
			st.setErr(&st.conflictErr, domainerr.New(http.StatusUnprocessableEntity, "Mask and markup cannot be combined"))
		}
		if st.stopped {
			return st.drain(body)
		}
		if !IsRasterImageUploadMeta(filename, contentType) || ResolveUploadContentTypeMeta(filename, contentType) != "image/png" {
			st.setErr(&st.maskErr, &domainerr.DomainError{Status: http.StatusBadRequest, Detail: "Mask must be a PNG file."})
			return st.drain(body)
		}
		return st.spool(ctx, &st.maskParts, defaultPartFilename(filename, "mask.png"), "image/png",
			"Mask file is empty.", MaskTooLargeDetail, "Failed to read mask upload", MaxEditMaskBytes, body,
			func(err error) { st.setErr(&st.maskErr, err) })
	case "image", "image[]":
		if st.countErr == nil && st.imagePartCount+st.imageArrCount >= MaxEditSourceImages {
			st.setErr(&st.countErr, &domainerr.DomainError{Status: http.StatusBadRequest, Detail: "At most 16 edit source images are supported."})
		}
		if field == "image" {
			st.imagePartCount++
		} else {
			st.imageArrCount++
		}
		if st.stopped {
			return st.drain(body)
		}
		if !IsRasterImageUploadMeta(filename, contentType) {
			st.setErr(&st.imageErr, &domainerr.DomainError{Status: http.StatusBadRequest, Detail: "Upload must be an image file."})
			return st.drain(body)
		}
		cfg := st.s.cfgStore.Load()
		maxMB := 50
		if cfg != nil && cfg.MaxFileSizeMB > 0 {
			maxMB = cfg.MaxFileSizeMB
		}
		return st.spool(ctx, st.imageBucket(field), defaultPartFilename(filename, "image.png"), ResolveUploadContentTypeMeta(filename, contentType),
			"Uploaded image is empty.", "Uploaded image is too large. Max size is "+strconv.Itoa(maxMB)+" MB.", "Failed to read uploaded image", 0, body,
			func(err error) { st.setErr(&st.imageErr, err) })
	default:
		// Unknown file fields were spooled-but-ignored before; drain them.
		_, _ = io.Copy(io.Discard, body)
		return nil
	}
}

// imageBucket returns the arrival-order bucket for an image field, preserving
// the collectMultipartFileHeaders(form, "image", "image[]") priority.
func (st *EditUploadStaging) imageBucket(field string) *[]stagedUploadPart {
	if field == "image[]" {
		return &st.imageArrParts
	}
	return &st.imageParts
}

func (st *EditUploadStaging) setErr(slot *error, err error) {
	if *slot == nil {
		*slot = err
	}
	st.stopped = true
}

func (st *EditUploadStaging) drain(body io.Reader) error {
	_, _ = io.Copy(io.Discard, body)
	return nil
}

func defaultPartFilename(filename, fallback string) string {
	if filename == "" {
		return fallback
	}
	return filename
}

// spool streams one file part into a staging temp file exactly once.
func (st *EditUploadStaging) spool(
	ctx context.Context,
	bucket *[]stagedUploadPart,
	filename, contentType string,
	emptyDetail, tooLargeDetail, readErrDetail string,
	maxBytes int64,
	body io.Reader,
	onErr func(error),
) error {
	src, err := st.s.CopyEditSourceStreamToTemp(
		ctx,
		&reservationReader{ctx: ctx, st: st, r: body},
		filename, contentType, emptyDetail, tooLargeDetail, readErrDetail,
		maxBytes, false, nil, "",
	)
	if err != nil {
		// Reservation admission failures abort the stream; per-file violations
		// are recorded and the parse continues so value fields keep winning.
		if isEditUploadReservationErr(err) {
			return err
		}
		onErr(err)
		return nil
	}
	st.stagedFiles = append(st.stagedFiles, src)
	*bucket = append(*bucket, stagedUploadPart{filename: filename, contentType: contentType, src: src})
	return nil
}

// StagedBytes returns the total bytes spooled into staging so far.
func (st *EditUploadStaging) StagedBytes() int64 {
	return st.stagedBytes
}

// SetValueTooLarge records a bounded-form-value overflow seen by the parse loop.
func (st *EditUploadStaging) SetValueTooLarge() {
	st.valueTooLarge = true
}

// ValueTooLarge reports whether a form value part exceeded the value bound.
func (st *EditUploadStaging) ValueTooLarge() bool {
	return st.valueTooLarge
}

// removeStagedFiles deletes every spooled temp file; safe to call twice.
func (st *EditUploadStaging) removeStagedFiles() {
	CleanupEditSources(st.stagedFiles)
	st.stagedFiles = nil
}

// Cleanup removes staged temp files when the staging has not been handed off
// to EditInputs. After a successful Finish the job owns the files; cleanup on
// the enqueue-failure path is the caller's existing CleanupEditSources.
func (st *EditUploadStaging) Cleanup() {
	if st.handedOff {
		return
	}
	st.removeStagedFiles()
}

// Finish validates the staged parts in dependency order, stages gallery
// sources, and returns the EditInputs for admission. On error all staged files
// are removed. referenceIDs are the raw reference_image_id /
// reference_image_id[] values collected from the form body.
func (st *EditUploadStaging) Finish(ctx context.Context, galleryPrimaryID string, referenceIDs []string) (*EditInputs, error) {
	fail := func(err error) (*EditInputs, error) {
		st.removeStagedFiles()
		return nil, err
	}

	// Old prepare order: mask/markup conflict, markup (count, stage, decode),
	// mask (count, classification, stage), count checks, then sources.
	if st.conflictErr != nil {
		return fail(st.conflictErr)
	}
	var markupSrc *EditImageSource
	if st.markupErr != nil {
		return fail(st.markupErr)
	}
	if len(st.markupParts) == 1 {
		src := st.markupParts[0].src
		w, h, byteSize, nerr := st.s.NormalizeStagedEditSource(ctx, src.TempPath, src.Filename, src.ContentType, nil, st.res)
		if nerr != nil {
			return fail(nerr)
		}
		src.Width, src.Height, src.ByteSize = w, h, byteSize
		src.Role = "markup"
		st.markupParts[0].src = src
		markupSrc = &st.markupParts[0].src
	}
	if st.maskErr != nil {
		return fail(st.maskErr)
	}

	refIDs := make([]string, 0, len(referenceIDs))
	for _, id := range referenceIDs {
		if galleryPrimaryID != "" && id == galleryPrimaryID {
			continue
		}
		refIDs = append(refIDs, id)
	}
	totalPre := st.imagePartCount + st.imageArrCount + len(refIDs)
	if galleryPrimaryID != "" {
		totalPre++
	}
	if st.countErr != nil {
		return fail(st.countErr)
	}
	if totalPre > MaxEditSourceImages {
		return fail(&domainerr.DomainError{Status: http.StatusBadRequest, Detail: "At most 16 edit source images are supported."})
	}
	if totalPre == 0 {
		return fail(&domainerr.DomainError{Status: http.StatusUnprocessableEntity, Detail: "Upload image is required."})
	}
	// Arrival-time image violations surface where the old flow surfaced its
	// staging errors: after the count checks, before any source is staged.
	if st.imageErr != nil {
		return fail(st.imageErr)
	}

	var maskDim *[2]int
	if len(st.maskParts) == 1 {
		maskDim = sniffMaskDimensions(&st.maskParts[0].src)
	}

	// Canonical image order: image fields first, then image[] fields, matching
	// collectMultipartFileHeaders(form, "image", "image[]").
	uploads := make([]*stagedUploadPart, 0, len(st.imageParts)+len(st.imageArrParts))
	for i := range st.imageParts {
		uploads = append(uploads, &st.imageParts[i])
	}
	for i := range st.imageArrParts {
		uploads = append(uploads, &st.imageArrParts[i])
	}

	sources := make([]EditImageSource, 0, totalPre)
	addStaged := func(src EditImageSource) {
		st.stagedFiles = append(st.stagedFiles, src)
		sources = append(sources, src)
	}
	decodeUpload := func(part *stagedUploadPart, maskSize *[2]int) error {
		w, h, byteSize, nerr := st.s.NormalizeStagedEditSource(ctx, part.src.TempPath, part.src.Filename, part.src.ContentType, maskSize, st.res)
		if nerr != nil {
			return nerr
		}
		part.src.Width, part.src.Height, part.src.ByteSize = w, h, byteSize
		return nil
	}

	if galleryPrimaryID != "" {
		prim, gerr := st.s.ReadGalleryEditSource(ctx, galleryPrimaryID, maskDim, st.res)
		if gerr != nil {
			return fail(gerr)
		}
		addStaged(prim)
		for _, part := range uploads {
			if derr := decodeUpload(part, nil); derr != nil {
				return fail(derr)
			}
			addStaged(part.src)
		}
	} else if len(uploads) > 0 {
		for i, part := range uploads {
			var maskSize *[2]int
			if i == 0 {
				maskSize = maskDim
			}
			if derr := decodeUpload(part, maskSize); derr != nil {
				return fail(derr)
			}
			addStaged(part.src)
		}
	} else if len(refIDs) > 0 {
		refSrcs, rerr := st.s.ReadGalleryReferenceEditSources(ctx, refIDs, maskDim, st.res)
		if rerr != nil {
			return fail(rerr)
		}
		for _, src := range refSrcs {
			addStaged(src)
		}
	}
	if galleryPrimaryID != "" || len(uploads) > 0 {
		if len(refIDs) > 0 {
			refSrcs, rerr := st.s.ReadGalleryReferenceEditSources(ctx, refIDs, nil, st.res)
			if rerr != nil {
				return fail(rerr)
			}
			for _, src := range refSrcs {
				addStaged(src)
			}
		}
	}

	if len(sources) == 0 {
		return fail(&domainerr.DomainError{Status: http.StatusUnprocessableEntity, Detail: "Upload image is required."})
	}

	// Correct the reservation to the actual staged total (uploads + mask +
	// markup + gallery + normalized sizes) before the enqueue handoff.
	var actualTotal int64
	for _, src := range sources {
		actualTotal += src.ByteSize
	}
	if len(st.maskParts) == 1 {
		actualTotal += st.maskParts[0].src.ByteSize
	}
	if markupSrc != nil {
		actualTotal += markupSrc.ByteSize
	}
	if serr := st.res.settle(ctx, actualTotal); serr != nil {
		return fail(serr)
	}

	st.handedOff = true
	inputs := &EditInputs{
		Sources:           sources,
		Markup:            markupSrc,
		UploadReservation: st.res,
	}
	if len(st.maskParts) == 1 {
		mask := st.maskParts[0].src
		mask.Role = "mask"
		inputs.Mask = &mask
	}
	return inputs, nil
}
