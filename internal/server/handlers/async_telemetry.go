package handlers

import (
	"context"
	"database/sql"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/store"
)

const (
	// DefaultAsyncTelemetryBufferSize caps queued telemetry events in memory.
	// Overflow events are dropped without blocking HTTP handlers; download_count
	// deltas are coalesced in a separate map and are never dropped.
	DefaultAsyncTelemetryBufferSize = 4096

	// DefaultAsyncTelemetryBatchSize triggers an immediate background flush once
	// at least this many events are buffered.
	DefaultAsyncTelemetryBatchSize = 64

	// DefaultAsyncTelemetryFlushInterval bounds the maximum delay before buffered
	// events and coalesced download counts are flushed to the database.
	DefaultAsyncTelemetryFlushInterval = 150 * time.Millisecond

	// DefaultAsyncTelemetryInsertChunkSize bounds the number of Event rows per
	// multi-row INSERT statement inside each flush transaction on SQLite.
	DefaultAsyncTelemetryInsertChunkSize = 100

	// d1AsyncTelemetryInsertChunkSize keeps multi-row Event INSERTs under
	// Cloudflare D1's 100-bind-parameter limit (14 bound columns per Event row).
	d1AsyncTelemetryInsertChunkSize = 7

	// deferredDeviceIDSentinel marks an event whose session->device lookup was
	// deferred from the HTTP hot path to the background flusher. It is always
	// stripped before persistence and never written to the database.
	deferredDeviceIDSentinel = "\x00aota_defer_sid"
)

// AsyncTelemetryOptions configures the bounded asynchronous telemetry writer.
// Zero values fall back to the corresponding DefaultAsyncTelemetry* constants.
type AsyncTelemetryOptions struct {
	BufferSize      int
	BatchSize       int
	FlushInterval   time.Duration
	InsertChunkSize int
}

// AsyncTelemetryStats reports point-in-time counters for an async writer.
type AsyncTelemetryStats struct {
	Active             bool
	EnqueuedEvents     int64
	FlushedEvents      int64
	DroppedEvents      int64
	CoalescedDownloads int64
	FlushedDownloads   int64
	Flushes            int64
	FlushErrors        int64
}

type queuedTelemetryEvent struct {
	event              store.Event
	deferResolveDevice bool
}

type telemetryFlushRequest struct {
	ctx  context.Context
	done chan error
}

type asyncTelemetryWriter struct {
	db              *gorm.DB
	sqlDB           *sql.DB
	maxBuffer       int
	batchSize       int
	flushInterval   time.Duration
	insertChunkSize int

	runCtx    context.Context
	runCancel context.CancelFunc

	mu                  sync.Mutex
	closed              bool
	events              []queuedTelemetryEvent
	downloads           map[string]int64
	backoffUntil        time.Time
	consecutiveFailures int

	wakeCh     chan struct{}
	flushReqCh chan telemetryFlushRequest
	stopCh     chan telemetryFlushRequest
	doneCh     chan struct{}

	shutdownOnce sync.Once
	shutdownErr  error

	enqueuedEvents     atomic.Int64
	flushedEvents      atomic.Int64
	droppedEvents      atomic.Int64
	coalescedDownloads atomic.Int64
	flushedDownloads   atomic.Int64
	flushes            atomic.Int64
	flushErrors        atomic.Int64
}

var asyncTelemetryWriters sync.Map // *sql.DB -> *asyncTelemetryWriter

func asyncTelemetryFor(db *gorm.DB) *asyncTelemetryWriter {
	if db == nil {
		return nil
	}
	sqlDB, err := db.DB()
	if err != nil || sqlDB == nil {
		return nil
	}
	v, ok := asyncTelemetryWriters.Load(sqlDB)
	if !ok {
		return nil
	}
	return v.(*asyncTelemetryWriter)
}

func isAsyncTelemetryActive(db *gorm.DB) bool {
	return asyncTelemetryFor(db) != nil
}

// ConfigureAsyncTelemetry enables the background batched telemetry writer for
// long-running server instances (!cfg.Server.Serverless). In serverless mode it
// returns nil and leaves telemetry writes synchronous.
func ConfigureAsyncTelemetry(db *gorm.DB, cfg *config.Config, opts ...AsyncTelemetryOptions) func(context.Context) error {
	if db == nil || (cfg != nil && cfg.Server.Serverless) {
		return nil
	}
	return StartAsyncTelemetryWriter(db, opts...)
}

// StartAsyncTelemetryWriter registers and starts a single bounded asynchronous
// telemetry batch writer and download_count coalescer for db (keyed by its
// underlying *sql.DB, matching dbReadCache).
//
// Calling the returned flush function unregisters the writer, drains all
// buffered events and coalesced download_count deltas in a transaction, and
// stops the background goroutine (respecting ctx's deadline). Calling it more
// than once is safe.
func StartAsyncTelemetryWriter(db *gorm.DB, opts ...AsyncTelemetryOptions) func(context.Context) error {
	noop := func(context.Context) error { return nil }
	if db == nil {
		return noop
	}
	sqlDB, err := db.DB()
	if err != nil || sqlDB == nil {
		return noop
	}

	var opt AsyncTelemetryOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	maxBuffer := opt.BufferSize
	if maxBuffer <= 0 {
		maxBuffer = DefaultAsyncTelemetryBufferSize
	}
	batchSize := opt.BatchSize
	if batchSize <= 0 {
		batchSize = DefaultAsyncTelemetryBatchSize
	}
	if batchSize > maxBuffer {
		batchSize = maxBuffer
	}
	flushInterval := opt.FlushInterval
	if flushInterval <= 0 {
		flushInterval = DefaultAsyncTelemetryFlushInterval
	}
	insertChunkSize := opt.InsertChunkSize
	if insertChunkSize <= 0 {
		if store.IsRemoteDB(db) {
			insertChunkSize = d1AsyncTelemetryInsertChunkSize
		} else {
			insertChunkSize = DefaultAsyncTelemetryInsertChunkSize
		}
	}

	rootDB := db.Session(&gorm.Session{
		Context: context.Background(),
		NewDB:   true,
	})
	runCtx, runCancel := context.WithCancel(context.Background())

	w := &asyncTelemetryWriter{
		db:              rootDB,
		sqlDB:           sqlDB,
		maxBuffer:       maxBuffer,
		batchSize:       batchSize,
		flushInterval:   flushInterval,
		insertChunkSize: insertChunkSize,
		runCtx:          runCtx,
		runCancel:       runCancel,
		events:          make([]queuedTelemetryEvent, 0, batchSize),
		downloads:       make(map[string]int64),
		wakeCh:          make(chan struct{}, 1),
		flushReqCh:      make(chan telemetryFlushRequest),
		stopCh:          make(chan telemetryFlushRequest, 1),
		doneCh:          make(chan struct{}),
	}

	if prev, loaded := asyncTelemetryWriters.Swap(sqlDB, w); loaded {
		if oldWriter, ok := prev.(*asyncTelemetryWriter); ok && oldWriter != nil {
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = oldWriter.shutdown(stopCtx)
			cancel()
		}
	}

	go w.run()
	return w.shutdown
}

// FlushAsyncTelemetry forces an immediate synchronous flush of all telemetry
// events and coalesced download_count deltas queued before this call. If no
// async writer is active for db, it returns nil.
func FlushAsyncTelemetry(ctx context.Context, db *gorm.DB) error {
	w := asyncTelemetryFor(db)
	if w == nil {
		return nil
	}
	return w.flush(ctx)
}

// AsyncTelemetrySnapshot returns a point-in-time snapshot of counters for db's
// async telemetry writer.
func AsyncTelemetrySnapshot(db *gorm.DB) AsyncTelemetryStats {
	w := asyncTelemetryFor(db)
	if w == nil {
		return AsyncTelemetryStats{}
	}
	return w.stats()
}

func (w *asyncTelemetryWriter) stats() AsyncTelemetryStats {
	return AsyncTelemetryStats{
		Active:             true,
		EnqueuedEvents:     w.enqueuedEvents.Load(),
		FlushedEvents:      w.flushedEvents.Load(),
		DroppedEvents:      w.droppedEvents.Load(),
		CoalescedDownloads: w.coalescedDownloads.Load(),
		FlushedDownloads:   w.flushedDownloads.Load(),
		Flushes:            w.flushes.Load(),
		FlushErrors:        w.flushErrors.Load(),
	}
}

func (w *asyncTelemetryWriter) enqueueEvent(ev store.Event, deferResolveDevice bool) bool {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return false
	}
	if len(w.events) < w.maxBuffer {
		w.events = append(w.events, queuedTelemetryEvent{
			event:              ev,
			deferResolveDevice: deferResolveDevice,
		})
		w.enqueuedEvents.Add(1)
	} else {
		w.droppedEvents.Add(1)
	}
	shouldWake := len(w.events) >= w.batchSize && (w.backoffUntil.IsZero() || !time.Now().Before(w.backoffUntil))
	w.mu.Unlock()

	if shouldWake {
		select {
		case w.wakeCh <- struct{}{}:
		default:
		}
	}
	return true
}

func (w *asyncTelemetryWriter) enqueueDownload(releaseID string, ev store.Event, deferResolveDevice bool) bool {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return false
	}
	// Download count deltas are coalesced per release and never dropped.
	if releaseID != "" {
		w.downloads[releaseID]++
		w.coalescedDownloads.Add(1)
	}
	if len(w.events) < w.maxBuffer {
		w.events = append(w.events, queuedTelemetryEvent{
			event:              ev,
			deferResolveDevice: deferResolveDevice,
		})
		w.enqueuedEvents.Add(1)
	} else {
		w.droppedEvents.Add(1)
	}
	shouldWake := len(w.events) >= w.batchSize && (w.backoffUntil.IsZero() || !time.Now().Before(w.backoffUntil))
	w.mu.Unlock()

	if shouldWake {
		select {
		case w.wakeCh <- struct{}{}:
		default:
		}
	}
	return true
}

func (w *asyncTelemetryWriter) flush(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	req := telemetryFlushRequest{
		ctx:  ctx,
		done: make(chan error, 1),
	}
	select {
	case w.flushReqCh <- req:
	case <-w.doneCh:
		return w.shutdownErr
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-req.done:
		return err
	case <-w.doneCh:
		return w.shutdownErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (w *asyncTelemetryWriter) shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	w.shutdownOnce.Do(func() {
		defer w.runCancel()
		asyncTelemetryWriters.CompareAndDelete(w.sqlDB, w)

		w.mu.Lock()
		w.closed = true
		w.mu.Unlock()

		req := telemetryFlushRequest{
			ctx:  ctx,
			done: make(chan error, 1),
		}
		w.stopCh <- req

		select {
		case err := <-req.done:
			<-w.doneCh
			w.shutdownErr = err
		case <-ctx.Done():
			// Interrupt any stalled background DB write so run() exits promptly.
			w.runCancel()
			w.shutdownErr = ctx.Err()
		}
	})
	return w.shutdownErr
}

func (w *asyncTelemetryWriter) run() {
	defer close(w.doneCh)
	ticker := time.NewTicker(w.flushInterval)
	defer ticker.Stop()

	flushPending := func(ctx context.Context) error {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		events, downloads := w.takePending()
		return w.flushBatch(ctx, events, downloads)
	}

	for {
		// Prioritize shutdown so a pending wake/tick never delays draining.
		select {
		case req := <-w.stopCh:
			req.done <- flushPending(req.ctx)
			return
		default:
		}

		select {
		case req := <-w.stopCh:
			req.done <- flushPending(req.ctx)
			return
		case <-w.wakeCh:
			if !w.inBackoff() {
				_ = flushPending(w.runCtx)
			}
		case <-ticker.C:
			if !w.inBackoff() {
				_ = flushPending(w.runCtx)
			}
		case req := <-w.flushReqCh:
			req.done <- flushPending(req.ctx)
		}
	}
}

func (w *asyncTelemetryWriter) takePending() ([]queuedTelemetryEvent, map[string]int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.events) == 0 && len(w.downloads) == 0 {
		return nil, nil
	}
	var events []queuedTelemetryEvent
	if len(w.events) > 0 {
		events = w.events
		w.events = make([]queuedTelemetryEvent, 0, w.batchSize)
	}
	var downloads map[string]int64
	if len(w.downloads) > 0 {
		downloads = w.downloads
		w.downloads = make(map[string]int64)
	}
	return events, downloads
}

func (w *asyncTelemetryWriter) inBackoff() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return !w.backoffUntil.IsZero() && time.Now().Before(w.backoffUntil)
}

func (w *asyncTelemetryWriter) clearBackoff() {
	w.mu.Lock()
	w.consecutiveFailures = 0
	w.backoffUntil = time.Time{}
	w.mu.Unlock()
}

func (w *asyncTelemetryWriter) requeueFailed(events []queuedTelemetryEvent, downloads map[string]int64) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.consecutiveFailures++
	shift := w.consecutiveFailures - 1
	if shift > 4 {
		shift = 4
	}
	delay := w.flushInterval << shift
	maxDelay := 2 * time.Second
	if w.flushInterval > maxDelay {
		maxDelay = w.flushInterval
	}
	if delay > maxDelay {
		delay = maxDelay
	}
	w.backoffUntil = time.Now().Add(delay)

	for id, delta := range downloads {
		if id != "" && delta > 0 {
			w.downloads[id] += delta
		}
	}
	if len(events) == 0 {
		return
	}
	room := w.maxBuffer - len(w.events)
	if room <= 0 {
		w.droppedEvents.Add(int64(len(events)))
		return
	}
	keep := events
	if len(keep) > room {
		w.droppedEvents.Add(int64(len(keep) - room))
		keep = keep[len(keep)-room:]
	}
	merged := make([]queuedTelemetryEvent, 0, len(keep)+len(w.events))
	merged = append(merged, keep...)
	merged = append(merged, w.events...)
	w.events = merged
}

func (w *asyncTelemetryWriter) flushBatch(ctx context.Context, events []queuedTelemetryEvent, downloads map[string]int64) error {
	if len(events) == 0 && len(downloads) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	err := w.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if len(events) > 0 {
			rows := make([]store.Event, len(events))
			var (
				nonceDevCache map[string]string
				eventDevCache map[string]string
				batchEventDev map[string]string
				relVarCache   map[string]string
				varProdCache  map[string]string
			)
			for i := range events {
				ev := events[i].event
				if events[i].deferResolveDevice && ev.DeviceID == "" && ev.SessionID != "" {
					if nonceDevCache == nil {
						nonceDevCache = make(map[string]string)
					}
					devID, ok := nonceDevCache[ev.SessionID]
					if !ok {
						devID = lookupDeviceIDBySessionNonce(tx, ev.SessionID)
						nonceDevCache[ev.SessionID] = devID
					}
					if devID == "" && batchEventDev != nil {
						devID = batchEventDev[ev.SessionID]
					}
					if devID == "" {
						if eventDevCache == nil {
							eventDevCache = make(map[string]string)
						}
						devID, ok = eventDevCache[ev.SessionID]
						if !ok {
							devID = lookupDeviceIDBySessionEvent(tx, ev.SessionID)
							eventDevCache[ev.SessionID] = devID
						}
					}
					ev.DeviceID = devID
				}
				if ev.SessionID != "" && ev.DeviceID != "" {
					if batchEventDev == nil {
						batchEventDev = make(map[string]string)
					}
					batchEventDev[ev.SessionID] = ev.DeviceID
				}
				if ev.ProductID == "" && (ev.VariantID != "" || ev.ReleaseID != "") {
					vid := ev.VariantID
					if vid == "" && ev.ReleaseID != "" {
						if relVarCache == nil {
							relVarCache = make(map[string]string)
						}
						var ok bool
						if vid, ok = relVarCache[ev.ReleaseID]; !ok {
							var rel store.Release
							if tx.Select("variant_id").Where("id = ?", ev.ReleaseID).Take(&rel).Error == nil {
								vid = rel.VariantID
							}
							relVarCache[ev.ReleaseID] = vid
						}
					}
					if vid != "" {
						if varProdCache == nil {
							varProdCache = make(map[string]string)
						}
						pid, ok := varProdCache[vid]
						if !ok {
							var v store.Variant
							if tx.Select("product_id").Where("id = ?", vid).Take(&v).Error == nil {
								pid = v.ProductID
							}
							varProdCache[vid] = pid
						}
						ev.ProductID = pid
					}
				}
				rows[i] = ev
			}
			if err := tx.CreateInBatches(&rows, w.insertChunkSize).Error; err != nil {
				return err
			}
		}
		if len(downloads) > 0 {
			ids := make([]string, 0, len(downloads))
			for id, delta := range downloads {
				if id != "" && delta > 0 {
					ids = append(ids, id)
				}
			}
			sort.Strings(ids)
			for _, id := range ids {
				// Raw SQL matches Download's synchronous path: it skips dbReadCache
				// invalidation callbacks so download bursts do not flush cached pages.
				if err := tx.Exec("UPDATE releases SET download_count = download_count + ? WHERE id = ?", downloads[id], id).Error; err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		w.flushErrors.Add(1)
		w.requeueFailed(events, downloads)
		return err
	}
	w.clearBackoff()
	w.flushes.Add(1)
	if len(events) > 0 {
		w.flushedEvents.Add(int64(len(events)))
	}
	if len(downloads) > 0 {
		var total int64
		for _, delta := range downloads {
			if delta > 0 {
				total += delta
			}
		}
		w.flushedDownloads.Add(total)
	}
	return nil
}

func prepareTelemetryEvent(ev store.Event) (store.Event, bool, bool) {
	ev.Type = sanitizeTelemetryToken(ev.Type, 48)
	if ev.Type == "" {
		return store.Event{}, false, false
	}
	deferResolveDevice := false
	if ev.DeviceID == deferredDeviceIDSentinel {
		deferResolveDevice = true
		ev.DeviceID = ""
	} else {
		ev.DeviceID = truncateString(strings.TrimSpace(ev.DeviceID), 64)
	}
	ev.SessionID = normalizeSessionID(ev.SessionID)
	ev.Status = sanitizeTelemetryToken(ev.Status, 24)
	ev.ErrorCode = sanitizeTelemetryToken(ev.ErrorCode, 64)
	ev.ProductID = truncateString(strings.TrimSpace(ev.ProductID), 64)
	ev.AppID = truncateString(strings.TrimSpace(ev.AppID), 64)
	ev.VariantID = truncateString(strings.TrimSpace(ev.VariantID), 64)
	ev.ReleaseID = truncateString(strings.TrimSpace(ev.ReleaseID), 64)
	ev.IP = truncateString(strings.TrimSpace(ev.IP), 64)
	ev.UA = truncateString(strings.TrimSpace(ev.UA), 255)
	if ev.DurationMs < 0 {
		ev.DurationMs = 0
	}
	if ev.Ts.IsZero() {
		ev.Ts = time.Now()
	}
	return ev, deferResolveDevice, true
}

func recordDownloadTelemetry(db *gorm.DB, releaseID string, ev store.Event) {
	if db == nil {
		return
	}
	prepared, deferDevice, ok := prepareTelemetryEvent(ev)
	if !ok {
		return
	}
	if w := asyncTelemetryFor(db); w != nil && w.enqueueDownload(releaseID, prepared, deferDevice) {
		return
	}
	if deferDevice && prepared.DeviceID == "" && prepared.SessionID != "" {
		prepared.DeviceID = resolveDeviceIDBySessionSync(db, prepared.SessionID)
	}
	_ = db.Transaction(func(tx *gorm.DB) error {
		// Raw SQL on purpose: it skips the cache-invalidation callbacks, so a
		// download does not flush every cached page. Cached download counts
		// lag by at most cacheTTL.
		_ = tx.Exec("UPDATE releases SET download_count = download_count + 1 WHERE id = ?", releaseID).Error
		return tx.Create(&prepared).Error
	})
}
