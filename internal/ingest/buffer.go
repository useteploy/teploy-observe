package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/neutron-build/neutron/go/neutron"
	"github.com/neutron-build/neutron/go/nucleus"
	"github.com/useteploy/teploy-observe/internal/dbutil"
)

// Event represents a single analytics event ready for storage.
type Event struct {
	EventID        string         `json:"event_id"`
	TenantID       string         `json:"tenant_id"`
	SiteID         string         `json:"site_id"`
	SessionID      string         `json:"session_id"`
	VisitID        string         `json:"visit_id"`
	EventType      string         `json:"event_type"`
	Timestamp      int64          `json:"timestamp"`
	URL            string         `json:"url"`
	Referrer       string         `json:"referrer"`
	Title          string         `json:"title"`
	Hostname       string         `json:"hostname"`
	Pathname       string         `json:"pathname"`
	Language       string         `json:"language"`
	Country        string         `json:"country"`
	Region         string         `json:"region"`
	City           string         `json:"city"`
	Browser        string         `json:"browser"`
	BrowserVersion string         `json:"browser_version"`
	OS             string         `json:"os"`
	OSVersion      string         `json:"os_version"`
	Device         string         `json:"device"`
	ScreenWidth    int            `json:"screen_width"`
	ScreenHeight   int            `json:"screen_height"`
	UTMSource      string         `json:"utm_source"`
	UTMMedium      string         `json:"utm_medium"`
	UTMCampaign    string         `json:"utm_campaign"`
	UTMTerm        string         `json:"utm_term"`
	UTMContent     string         `json:"utm_content"`
	Properties     map[string]any `json:"properties,omitempty"`
	// DistinctID is the hashed user identifier (per identify() SDK call).
	// Empty string means an anonymous event. The hashing happens in the
	// ingest handler before the event reaches this buffer; callers should
	// never put a raw user ID here.
	DistinctID string `json:"distinct_id,omitempty"`
	// ReleaseTag is the application release the SDK was initialized
	// with (git sha, semver, etc.). Empty means the SDK didn't supply
	// one. Used by the session rollup to stamp sessions.release_tag.
	ReleaseTag string `json:"release_tag,omitempty"`
	// minted marks an event whose id this process generated at admission
	// and that has never been offered to the database. Such an id cannot
	// exist in storage yet, so its first flush skips the existence lookup.
	// It is deliberately not serialized: an event replayed from the WAL, or
	// requeued after a failed attempt (whose commit may have landed), goes
	// through the full lookup.
	minted bool
}

// Buffer is a ring buffer that accumulates events and batch-inserts them
// into Nucleus on a time or size trigger. A DiskQueue (if attached) provides
// crash recovery: events pushed since the last successful flush are replayed
// after a restart.
type Buffer struct {
	erasureLookup func(context.Context, string, string) (bool, error)
	mu            sync.Mutex
	events        []Event
	eventBytes    []int
	// eventOffs[i] is the WAL offset just past the frame holding events[i]
	// (zero without a WAL). A flush that takes a prefix of the buffer
	// checkpoints only the frames it fully covers.
	eventOffs []int64
	// inFlight counts events detached by a running flush. They stay on the
	// count budget (maxSize) until their outcome is known: without that, a
	// stalled flush let admission refill the whole buffer behind it and the
	// requeue then stacked the two, so the backlog grew by maxSize per
	// failed attempt until only the byte budget stopped it.
	inFlight         int
	bufferedBytes    int64
	inFlightBytes    int64
	maxSize          int
	maxBufferedBytes int64
	flushSize        int
	flushInterval    time.Duration
	// Overload control (perfbudget flush spiral): one flush writes at most
	// batchLimit events under flushTimeout. The limit halves after a failed
	// attempt and grows back 25% after each full successful one, so a store that
	// slows down gets batches it can finish instead of an ever-larger merged
	// backlog under the same deadline. Failed attempts back off
	// exponentially; flushFailing is reported at /healthz.
	batchLimit    int
	maxBatch      int
	flushTimeout  time.Duration
	failures      int
	nextAttempt   time.Time
	flushFailing  bool
	lastFlushErr  string
	flushFailures atomic.Int64
	refusedFull   atomic.Int64
	committed     atomic.Int64
	// write stores one detached batch; nil means insertBatch. Tests swap in
	// a fake store.
	write  func(context.Context, []Event) (int, error)
	db     *nucleus.Client
	logger *slog.Logger
	stopCh chan struct{}
	// flushCh coalesces size-triggered flush wakeups: capacity one, so any
	// number of above-threshold Pushes while an insertion is in flight
	// collapse into a single pending wakeup instead of piling up goroutines
	// that all block on flushMu to perform the same drain.
	flushCh chan struct{}
	wg      sync.WaitGroup
	queue   *DiskQueue
	// Lifecycle state (AUD-016, round 2), all guarded by mu:
	// started latches on the first Start so a duplicate Start cannot race
	// wg.Add against Stop's wg.Wait; stopped rejects admissions after
	// shutdown; workerErr latches a dead flush goroutine so admission stops
	// acknowledging events nothing will ever flush.
	started   bool
	stopped   bool
	workerErr error
	// lastOffset is the WAL offset after the most recently appended event,
	// guarded by mu. It is the checkpoint target for the current batch: every
	// event in the buffer was WAL-appended at or below it, and no later event
	// exists yet, so checkpointing it covers exactly the flushed batch.
	lastOffset int64
	// flushMu serializes Flush so batches insert and checkpoint in WAL order;
	// the monotonic checkpoint clamp then can't advance past an un-inserted
	// earlier batch.
	flushMu sync.Mutex
	// stopOnce makes Stop idempotent (audit F10): a second Stop (lifecycle
	// hook plus a test defer, or concurrent shutdown paths) must not close
	// an already-closed channel.
	stopOnce sync.Once
	// O01 counters (ADR §5.10), atomics — the admission path must not take
	// a second lock for accounting. Accepted counts events given a 200
	// (both modes); DurablyAcked counts events whose group-commit fsync
	// completed before the ack (durable mode only — in lossy mode it stays
	// 0 and the gap is the mode's declared loss budget); ReplayedOnRestart
	// counts events recovered from the WAL at attach.
	accepted          atomic.Int64
	durablyAcked      atomic.Int64
	replayedOnRestart atomic.Int64
}

// ErrBufferFull is a capacity-class admission refusal: count cap, byte
// budget, or the buffer being stopped/shut down. Maps to HTTP 429 (today's
// consumer contract).
var ErrBufferFull = errors.New("ingest buffer full or closed")

// ErrDurabilityUnavailable is a durability-class admission refusal (O01
// §5.1/§5.2): the WAL latched a write/sync failure (F14), or the group
// commit for this batch failed. Maps to HTTP 503 — retryable, never a
// 200-over-undurable-bytes.
var ErrDurabilityUnavailable = errors.New("ingest durability unavailable")

// BufferStats is the events-signal counter block surfaced at /healthz
// (O01 §5.10). The high-water refusal and potentially-lost gauges live on
// the WAL's own stats block — one source of truth each.
type BufferStats struct {
	Accepted          int64 `json:"accepted"`
	DurablyAcked      int64 `json:"durably_acked"`
	ReplayedOnRestart int64 `json:"replayed_on_restart"`
	// Write-path state: committed counts events the flush stored; pending
	// is queued, in_flight is held by a running flush; refused_full counts
	// events shed with 429 because the queue was full (load shedding, not
	// loss: nothing refused was acknowledged).
	Committed   int64 `json:"committed"`
	Pending     int   `json:"pending"`
	InFlight    int   `json:"in_flight"`
	RefusedFull int64 `json:"refused_full"`
	// flush_failing is true while the latest flush attempt failed;
	// consecutive_failures counts them and flush_failures is the lifetime
	// total. batch_limit is the current per-flush cap (it shrinks while the
	// store cannot keep up).
	FlushFailing        bool   `json:"flush_failing"`
	ConsecutiveFailures int    `json:"consecutive_failures"`
	FlushFailures       int64  `json:"flush_failures"`
	LastFlushError      string `json:"last_flush_error,omitempty"`
	BatchLimit          int    `json:"batch_limit"`
}

// Stats returns a snapshot of the admission and write-path counters.
func (b *Buffer) Stats() BufferStats {
	b.mu.Lock()
	pending, inFlight := len(b.events), b.inFlight
	failing, failures, lastErr, limit := b.flushFailing, b.failures, b.lastFlushErr, b.batchLimit
	b.mu.Unlock()
	return BufferStats{
		Accepted:            b.accepted.Load(),
		DurablyAcked:        b.durablyAcked.Load(),
		ReplayedOnRestart:   b.replayedOnRestart.Load(),
		Committed:           b.committed.Load(),
		Pending:             pending,
		InFlight:            inFlight,
		RefusedFull:         b.refusedFull.Load(),
		FlushFailing:        failing,
		ConsecutiveFailures: failures,
		FlushFailures:       b.flushFailures.Load(),
		LastFlushError:      lastErr,
		BatchLimit:          limit,
	}
}

// FlushFailing reports whether the latest flush attempt failed (readiness).
func (b *Buffer) FlushFailing() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.flushFailing
}

const (
	// defaultMaxFlushBatch caps the events one flush writes. Sized so a
	// healthy store finishes it far inside defaultFlushTimeout; the adaptive
	// limit shrinks it when the store slows down.
	defaultMaxFlushBatch = 5000
	// minFlushBatch is the floor the adaptive limit halves down to: one
	// insert statement's worth.
	minFlushBatch = insertChunkRows
	// defaultFlushTimeout bounds one flush attempt.
	defaultFlushTimeout = 10 * time.Second
	// maxFlushBackoff caps the exponential retry delay after failures.
	maxFlushBackoff = 30 * time.Second
	// stopDrainBudget bounds how long Stop keeps flushing the backlog; what
	// is left stays in the WAL and replays on the next start.
	stopDrainBudget = 30 * time.Second
)

// defaultMaxBufferedBytes bounds the queued+in-flight serialized bytes
// (AUD-015, round 2). Count-based caps alone let many individually legal
// large events exhaust memory while the database stalls.
const defaultMaxBufferedBytes = 256 << 20

// WithMaxBufferedBytes overrides the serialized-byte budget (queued plus
// in-flight). Zero or negative restores the default.
func (b *Buffer) WithMaxBufferedBytes(n int64) *Buffer {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n > 0 {
		b.maxBufferedBytes = n
	}
	return b
}

// NewBuffer creates a new ingestion buffer. If queue is non-nil, every Push
// is also written to the WAL and any events surviving a crash are replayed
// into memory at construction time.
func NewBuffer(db *nucleus.Client, maxSize, flushSize int, flushInterval time.Duration, logger *slog.Logger) *Buffer {
	return &Buffer{
		events:           make([]Event, 0, flushSize),
		maxSize:          maxSize,
		maxBufferedBytes: defaultMaxBufferedBytes,
		flushSize:        flushSize,
		flushInterval:    flushInterval,
		batchLimit:       defaultMaxFlushBatch,
		maxBatch:         defaultMaxFlushBatch,
		flushTimeout:     defaultFlushTimeout,
		db:               db,
		logger:           logger,
		stopCh:           make(chan struct{}),
		flushCh:          make(chan struct{}, 1),
	}
}

// AttachQueue enables WAL-backed durability. Must be called before Start;
// any surviving events from the previous process are recovered immediately.
//
// Audit F15: the queue is installed ONLY after recovery succeeds.
//
// TO-014: recovery is WRITE-THROUGH and bounded — each streamed frame
// chunk is committed to the database through insertBatch (whose per-chunk
// transaction already runs the committed-event-id dedup) before the next
// chunk is read, and the WAL is checkpointed once at the end. Peak replay
// memory is one chunk, not the backlog; a corrupt late frame fails the
// attach with NOTHING partially staged in the buffer (the events already
// committed durably stay committed — the checkpoint simply doesn't
// advance, and the remaining tail replays after the file is repaired).
// The in-memory events buffer is never touched here, so a failed attach
// cannot leave a half-attached prefix behind a memory-only fallback.
func (b *Buffer) AttachQueue(q *DiskQueue) error {
	const recoverChunk = 500
	var chunk []Event
	recovered, dropped := 0, 0
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	flushChunk := func() error {
		if len(chunk) == 0 {
			return nil
		}
		committed, err := b.insertBatch(ctx, chunk)
		if err != nil {
			return fmt.Errorf("WAL recovery commit failed (recovered-and-committed prefix: %d events, failing chunk starts at %d): %w", recovered, committed, err)
		}
		recovered += committed
		dropped += len(chunk) - committed
		chunk = chunk[:0]
		return nil
	}
	if err := q.StreamPending(func(events []Event) error {
		chunk = append(chunk, events...)
		if len(chunk) >= recoverChunk {
			return flushChunk()
		}
		return nil
	}); err != nil {
		return fmt.Errorf("WAL replay failed: %w", err)
	}
	if err := flushChunk(); err != nil {
		return fmt.Errorf("WAL replay failed: %w", err)
	}
	if dropped > 0 {
		b.logger.Info("ingest queue: skipped already-committed events on recovery", "dropped", dropped)
	}
	b.replayedOnRestart.Add(int64(recovered))

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.queue != nil {
		return fmt.Errorf("WAL already attached")
	}
	// Everything recovered is now durable in the database: advance the
	// checkpoint to the WAL end so the recovered region never replays
	// again, and seed the high-water mark for the next flush.
	if err := q.Checkpoint(q.Offset()); err != nil {
		return fmt.Errorf("WAL recovery checkpoint failed (events are committed; the backlog will replay again after a restart): %w", err)
	}
	b.lastOffset = q.Offset()
	if recovered > 0 {
		b.logger.Info("ingest queue: recovered events from WAL", "count", recovered)
	}
	b.queue = q
	return nil
}

// approxEventBytes returns the serialized size of one event for the byte
// budget. Marshal failures count as a floor so accounting never undercounts
// a storable event.
func approxEventBytes(e Event) int {
	raw, err := json.Marshal(e)
	if err != nil {
		return 256
	}
	return len(raw)
}

// eventKey is the durable-dedupe identity of one event (TO-018): the
// producer-assigned event id is only unique within its OWNER SITE — two
// sites choosing the same id are two events, and a cross-site collision
// must not make one of them vanish.
type eventKey struct {
	SiteID  string
	EventID string
}

// existingEventKeys returns which of the given (site, event_id) pairs are
// already stored in table (events or events_recent), with a timestamp floor
// so the lookup stays bounded (see flushDedupeHorizon). Used by the
// flush-time dedup (reconcile), which also covers WAL recovery (TO-014).
//
// A failed lookup fails OPEN (nil map, every candidate kept: a possible
// duplicate beats certain loss) unless the flush deadline itself expired,
// which is returned so the caller stops instead of issuing writes on a
// context that is already done.
func existingEventKeys(ctx context.Context, sqlc *nucleus.SQLModel, table string, events []Event, minTS int64, logger *slog.Logger) (map[eventKey]struct{}, error) {
	existing := make(map[eventKey]struct{}, len(events))
	type keyRow struct {
		SiteID  string `db:"site_id"`
		EventID string `db:"event_id"`
	}
	const chunk = 500
	for i := 0; i < len(events); i += chunk {
		end := i + chunk
		if end > len(events) {
			end = len(events)
		}
		batch := events[i:end]
		ph := make([]string, len(batch))
		args := make([]any, 0, len(batch)+1)
		args = append(args, dbutil.IntParam(minTS))
		for j, e := range batch {
			ph[j] = fmt.Sprintf("$%d", j+2)
			args = append(args, e.EventID)
		}
		q := fmt.Sprintf(
			"SELECT site_id, event_id FROM %s WHERE timestamp >= $1 AND event_id IN (%s)",
			table, strings.Join(ph, ","))
		rows, err := nucleus.Query[keyRow](ctx, sqlc, q, args...)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, fmt.Errorf("event-id lookup in %s: %w", table, err)
			}
			if logger != nil {
				logger.Warn("ingest: event-id dedup lookup failed, keeping all candidates", "table", table, "err", err)
			}
			return nil, nil
		}
		for _, r := range rows {
			existing[eventKey(r)] = struct{}{}
		}
	}
	return existing, nil
}

// Start begins the periodic flush loop. Idempotent-safe: a second Start is
// refused so it cannot race Stop's wg.Wait with a late wg.Add (AUD-016).
func (b *Buffer) Start() {
	b.mu.Lock()
	if b.started || b.stopped {
		b.mu.Unlock()
		return
	}
	b.started = true
	b.wg.Add(1) // before Stop can begin waiting
	b.mu.Unlock()
	go func() {
		defer b.wg.Done()
		defer func() {
			if r := recover(); r != nil {
				// AUD-016: latch the death instead of logging it away — a
				// panicked flush worker left an apparently running process
				// that acknowledged events nothing would ever flush.
				b.mu.Lock()
				b.workerErr = fmt.Errorf("buffer flush goroutine panicked: %v", r)
				b.mu.Unlock()
				b.logger.Error("buffer flush goroutine panicked — admission refused until restart", "err", r)
			}
		}()
		ticker := time.NewTicker(b.flushInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				b.flushIfDue()
			case <-b.flushCh:
				// Audit F10: ONE bounded attempt per wakeup. The old inner
				// loop re-flushed while len(events) >= flushSize without
				// selecting on stopCh — a failing flush requeues its batch,
				// the threshold stayed true, and the worker spun in a tight
				// livelock no Stop could interrupt. A successful flush that
				// leaves a full batch behind re-signals this channel, so the
				// backlog drains at store speed while Stop stays reachable;
				// a failed one waits out its backoff.
				b.flushIfDue()
			case <-b.stopCh:
				// Final drain on this goroutine, under its panic guard.
				b.drain()
				return
			}
		}
	}()
}

// flushIfDue runs one bounded flush attempt unless a previous failure's
// backoff is still running, and keeps a large backlog draining.
func (b *Buffer) flushIfDue() {
	b.mu.Lock()
	wait := time.Now().Before(b.nextAttempt)
	b.mu.Unlock()
	if wait {
		return
	}
	remaining, err := b.flushOnce()
	if err == nil && remaining >= b.flushSize {
		select {
		case b.flushCh <- struct{}{}:
		default:
		}
	}
}

// Stop signals the flush loop to exit and waits for the final flush.
// Idempotent — safe under concurrent or repeated shutdown paths.
//
// The final Flush is SKIPPED when the worker died (workerErr latched,
// AUD-016): whatever killed it (in these tests a nil db panicking
// insertBatch) would panic the same call on the STOP CALLER's goroutine,
// which has no recover — a rare race where the worker died with events
// still buffered turned Stop into a process panic instead of a clean
// unhealthy-shutdown report.
func (b *Buffer) Stop() {
	b.stopOnce.Do(func() {
		b.mu.Lock()
		b.stopped = true
		close(b.stopCh)
		b.mu.Unlock()
		b.wg.Wait()
		if b.WorkerErr() == nil {
			b.drain() // covers a buffer that was never Started
		}
		if b.queue != nil {
			if err := b.queue.Close(); err != nil {
				b.logger.Warn("ingest queue: close failed", "err", err)
			}
		}
	})
}

// drain flushes the backlog at shutdown, ignoring backoff but bounded in
// time: whatever is left is in the WAL and replays on the next start.
func (b *Buffer) drain() {
	deadline := time.Now().Add(stopDrainBudget)
	for time.Now().Before(deadline) {
		remaining, err := b.flushOnce()
		if err != nil || remaining == 0 {
			return
		}
	}
}

// WorkerErr reports a latched flush-worker failure (nil while healthy), for
// readiness surfacing (AUD-016).
func (b *Buffer) WorkerErr() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.workerErr
}

// Push adds an event to the buffer. Returns nil when admitted (and, with a
// WAL attached in durable mode, group-commit fsynced — the condition the
// HTTP handler turns into 200 OK, O01 §5.1); ErrBufferFull for
// capacity-class refusals (429); ErrDurabilityUnavailable when the WAL
// cannot back an ack (503 — audit F14 posture).
func (b *Buffer) Push(e Event) error {
	return b.PushBatch([]Event{e})
}

// PushBatch admits a WHOLE batch under one lock hold — the reservation the
// old Avail-then-Push loop only pretended to make (AUD-010, round 2). Two
// concurrent requests can no longer both pass a capacity snapshot and then
// interleave pushes that accept a prefix and refuse the tail: either every
// event in events is admitted (memory + ONE WAL frame) or none is.
//
// O01 §5.1 (durable mode): the WAL frame is appended under the buffer lock
// (batch atomicity), but the group-commit WAIT happens after releasing it —
// waiting under b.mu would serialize every request behind each 25 ms
// window instead of letting them share one. PushBatch returns nil only
// after the shared fsync covering this batch's frame completed; the ack is
// durable. In lossy mode (ADR §5.3) there is no wait — the admission is
// fast and the fsyncInterval backstop bounds the declared loss window.
func (b *Buffer) PushBatch(events []Event) error {
	if len(events) == 0 {
		return nil
	}
	b.mu.Lock()
	if b.stopped || b.workerErr != nil {
		b.mu.Unlock()
		return ErrBufferFull
	}
	if len(events) > b.maxSize-len(b.events)-b.inFlight {
		b.mu.Unlock()
		b.refusedFull.Add(int64(len(events)))
		return ErrBufferFull
	}
	// AUD-015: acquire the whole batch's serialized-byte credit (queued +
	// in-flight) before journaling it.
	var cost int64
	for _, e := range events {
		cost += int64(approxEventBytes(e))
	}
	if b.bufferedBytes+b.inFlightBytes+cost > b.maxBufferedBytes {
		b.mu.Unlock()
		b.refusedFull.Add(int64(len(events)))
		return ErrBufferFull
	}
	var waitOff, frameOff int64 = -1, 0
	if b.queue != nil {
		off, err := b.queue.AppendBatch(events)
		if err != nil {
			// Nothing was appended to memory: the WAL is the durability
			// contract, and accepting the events anyway would ack data the
			// process promised is crash-safe but is not. The queue latches
			// the error (see DiskQueue.AppendBatch); admission stays refused
			// until it recovers, and /healthz reports the degradation.
			b.mu.Unlock()
			b.logger.Error("ingest queue: append failed — refusing admission (WAL-backed durability unavailable)", "err", err)
			return fmt.Errorf("%w: %w", ErrDurabilityUnavailable, err)
		}
		b.lastOffset = off
		frameOff = off
		if !b.queue.Lossy() {
			waitOff = off
		}
	}
	b.events = append(b.events, events...)
	for _, e := range events {
		b.eventBytes = append(b.eventBytes, approxEventBytes(e))
		b.eventOffs = append(b.eventOffs, frameOff)
	}
	b.bufferedBytes += cost
	shouldFlush := len(b.events) >= b.flushSize
	b.mu.Unlock()

	if waitOff >= 0 {
		// O01 §5.1: the ack boundary. An error here means the fsync backing
		// this batch failed (or the queue closed first) — refuse so the
		// producer retries. The events stay admitted (memory + WAL buffer):
		// they will flush or replay, and the flush-time event-id dedupe
		// absorbs the retry — at-least-once, never a lossy 200.
		if err := b.queue.WaitCommit(waitOff); err != nil {
			b.logger.Error("ingest queue: group commit failed — refusing to acknowledge", "err", err)
			return fmt.Errorf("%w: %w", ErrDurabilityUnavailable, err)
		}
		b.durablyAcked.Add(int64(len(events)))
	}
	b.accepted.Add(int64(len(events)))

	if shouldFlush {
		// Non-blocking wakeup of the owned flush loop: one outstanding
		// signal is enough — the loop drains until below threshold.
		select {
		case b.flushCh <- struct{}{}:
		default:
		}
	}
	return nil
}

// Avail returns how many more events the buffer can accept before backpressure.
// BatchHandler uses it to admit a batch atomically (all-or-nothing) instead of
// accepting a prefix and then refusing the tail (audit F12).
func (b *Buffer) Avail() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.maxSize - len(b.events) - b.inFlight
}

// Flush drains the buffer into Nucleus in bounded batches, stopping at the
// first failed attempt (whose events are requeued). Serialized by flushMu so
// batches are inserted and checkpointed in WAL order — without that, a later
// batch finishing first could checkpoint past an earlier, still un-inserted
// batch and drop it on crash.
func (b *Buffer) Flush() {
	// Bounded by what is queued now, so callers do not chase events that
	// keep arriving under sustained load.
	// Each successful attempt writes at least minFlushBatch events (or all
	// that are queued).
	attempts := b.Len()/minFlushBatch + 1
	for i := 0; i < attempts; i++ {
		remaining, err := b.flushOnce()
		if err != nil || remaining == 0 {
			return
		}
	}
}

// flushOnce writes at most batchLimit events (extended to a WAL frame
// boundary) under flushTimeout and returns how many stay queued. On failure
// the unwritten tail goes back to the front of the buffer, the limit halves,
// and the next attempt waits out an exponential backoff.
func (b *Buffer) flushOnce() (remaining int, err error) {
	b.flushMu.Lock()
	defer b.flushMu.Unlock()

	b.mu.Lock()
	if len(b.events) == 0 {
		b.mu.Unlock()
		return 0, nil
	}
	k := b.batchLimit
	if k < minFlushBatch {
		k = minFlushBatch
	}
	if k > len(b.events) {
		k = len(b.events)
	}
	// Never split a WAL frame: the checkpoint after this batch must not
	// cover an event that is still queued.
	for b.queue != nil && k < len(b.events) && b.eventOffs[k] == b.eventOffs[k-1] {
		k++
	}
	batch := b.events[:k:k]
	batchBytes := b.eventBytes[:k:k]
	batchOffs := b.eventOffs[:k:k]
	b.events = b.events[k:]
	b.eventBytes = b.eventBytes[k:]
	b.eventOffs = b.eventOffs[k:]
	var batchCost int64
	for _, n := range batchBytes {
		batchCost += int64(n)
	}
	// AUD-015: detached batches stay on the byte budget as in-flight credit
	// until their commit outcome is known — released on success, returned to
	// the queued side on requeue. The count budget does the same (inFlight).
	b.bufferedBytes -= batchCost
	if b.bufferedBytes < 0 {
		b.bufferedBytes = 0
	}
	b.inFlightBytes += batchCost
	b.inFlight += k
	// Checkpoint target: the end of the last frame this batch covers. Every
	// event in it was WAL-appended at or below that offset, and the frame
	// boundary rule above keeps every still-queued event above it.
	target := batchOffs[k-1]
	limit := b.batchLimit
	b.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), b.flushTimeout)
	defer cancel()

	write := b.write
	if write == nil {
		write = b.insertBatch
	}
	b.logger.Debug("flushing events", "count", k)
	committed, err := write(ctx, batch)
	if err != nil {
		// Only the unwritten tail is requeued; the written prefix is
		// released so a later flush cannot double-insert it. The tail's
		// outcome is unknown (a timed-out statement may still have landed),
		// so it loses the minted fast path and goes through the existence
		// lookup on retry.
		unsent := batch[committed:]
		for i := range unsent {
			unsent[i].minted = false
		}
		var unsentBytes int64
		for _, n := range batchBytes[committed:] {
			unsentBytes += int64(n)
		}
		b.committed.Add(int64(committed))
		b.flushFailures.Add(1)
		b.mu.Lock()
		// We deliberately do NOT checkpoint, so these events stay in the WAL
		// and a later successful flush checkpoints them. The requeue and the
		// in-flight release share one critical section so admission never
		// sees the batch on neither side of the count budget.
		b.requeueLocked(unsent, batchOffs[committed:], unsentBytes, batchCost)
		b.inFlight -= k
		b.failures++
		b.flushFailing = true
		b.lastFlushErr = err.Error()
		// Split on failure: the next attempt offers half of what this one
		// could not finish.
		next := k / 2
		if next < minFlushBatch {
			next = minFlushBatch
		}
		if next < b.batchLimit {
			b.batchLimit = next
		}
		backoff := b.flushInterval << (b.failures - 1)
		if backoff <= 0 || backoff > maxFlushBackoff {
			backoff = maxFlushBackoff
		}
		b.nextAttempt = time.Now().Add(backoff)
		failures, nextLimit := b.failures, b.batchLimit
		b.mu.Unlock()
		b.logger.Error("flush failed", "committed", committed, "requeue", len(unsent),
			"consecutive_failures", failures, "next_batch_limit", nextLimit, "retry_in", backoff, "err", err)
		return b.Len(), err
	}
	b.committed.Add(int64(k))
	b.mu.Lock()
	b.inFlight -= k
	b.inFlightBytes -= batchCost
	if b.inFlightBytes < 0 {
		b.inFlightBytes = 0
	}
	if b.failures > 0 {
		b.logger.Info("flush recovered", "after_failures", b.failures, "count", k)
	}
	b.failures = 0
	b.flushFailing = false
	b.lastFlushErr = ""
	b.nextAttempt = time.Time{}
	// Grow back gently (+25%) after a batch that used the whole limit:
	// doubling straight back into the size that just timed out would make
	// every other attempt a full-deadline failure.
	if k >= limit && b.batchLimit < b.maxBatch {
		grow := b.batchLimit / 4
		if grow < minFlushBatch {
			grow = minFlushBatch
		}
		b.batchLimit += grow
		if b.batchLimit > b.maxBatch {
			b.batchLimit = b.maxBatch
		}
	}
	remaining = len(b.events)
	b.mu.Unlock()
	if b.queue != nil {
		if err := b.queue.Checkpoint(target); err != nil {
			b.logger.Warn("ingest queue: checkpoint failed", "err", err)
		}
	}
	return remaining, nil
}

// requeueFailed puts a failed batch's uncommitted tail back at the FRONT of
// the buffer, untruncated. The old code appended only what fit below maxSize
// and silently dropped the rest under pressure — but the dropped events were
// already WAL-appended, so the next successful flush checkpointed PAST them
// and they were lost for good, restart included. Admission counts in-flight
// events against maxSize, so the requeue lands inside the budget it held.
func (b *Buffer) requeueFailed(unsent []Event, offs []int64, unsentBytes, batchCost int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.requeueLocked(unsent, offs, unsentBytes, batchCost)
}

// requeueLocked is requeueFailed with b.mu held.
func (b *Buffer) requeueLocked(unsent []Event, offs []int64, unsentBytes, batchCost int64) {
	b.events = append(append(make([]Event, 0, len(unsent)+len(b.events)), unsent...), b.events...)
	sizes := make([]int, len(unsent), len(unsent)+len(b.eventBytes))
	for i := range unsent {
		sizes[i] = approxEventBytes(unsent[i])
	}
	b.eventBytes = append(sizes, b.eventBytes...)
	if len(offs) != len(unsent) {
		offs = make([]int64, len(unsent))
	}
	b.eventOffs = append(append(make([]int64, 0, len(offs)+len(b.eventOffs)), offs...), b.eventOffs...)
	// In-flight credit for the whole detached batch returns to the queued
	// side: unsent becomes queued again, committed cost is released.
	b.inFlightBytes -= batchCost
	if b.inFlightBytes < 0 {
		b.inFlightBytes = 0
	}
	b.bufferedBytes += unsentBytes
}

// Len returns the current number of buffered events.
func (b *Buffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.events)
}

const (
	eventsCols       = 31 // keep in sync with eventsColList / eventRow args
	eventsRecentCols = 12 // keep in sync with eventsRecentColList / eventsRecentRow args
)

const eventsColList = `event_id, tenant_id, site_id, session_id, visit_id, event_type,
	timestamp, url, referrer, title, hostname, pathname,
	language, country, region, city,
	browser, browser_version, os, os_version, device,
	screen_width, screen_height,
	utm_source, utm_medium, utm_campaign, utm_term, utm_content,
	properties, distinct_id, release_tag`

const eventsRecentColList = `event_id, tenant_id, site_id, session_id, event_type,
	timestamp, pathname, referrer, browser, os, country, properties`

// buildPlaceholders returns "($1,$2,...),($N+1,...)..." for rows*cols placeholders.
func buildPlaceholders(rows, cols int) string {
	var b strings.Builder
	b.Grow(rows * cols * 5)
	n := 1
	for r := 0; r < rows; r++ {
		if r > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('(')
		for c := 0; c < cols; c++ {
			if c > 0 {
				b.WriteByte(',')
			}
			b.WriteByte('$')
			b.WriteString(fmt.Sprintf("%d", n))
			n++
		}
		b.WriteByte(')')
	}
	return b.String()
}

// propertiesJSON returns the event's properties as a JSON string. Returns "{}"
// (not "") for nil/empty properties — Nucleus rejects empty-string for JSONB
// columns and makes the row invisible to WHERE-clause queries.
func propertiesJSON(p map[string]any) string {
	if p == nil {
		return "{}"
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

// eventArgs appends the 31 parameter values for one event row (in column order).
func eventArgs(dst []any, e *Event) []any {
	return append(dst,
		e.EventID, e.TenantID, e.SiteID, e.SessionID, e.VisitID, e.EventType,
		dbutil.IntParam(e.Timestamp), e.URL, e.Referrer, e.Title, e.Hostname, e.Pathname,
		e.Language, e.Country, e.Region, e.City,
		e.Browser, e.BrowserVersion, e.OS, e.OSVersion, e.Device,
		dbutil.IntParam(int64(e.ScreenWidth)), dbutil.IntParam(int64(e.ScreenHeight)),
		e.UTMSource, e.UTMMedium, e.UTMCampaign, e.UTMTerm, e.UTMContent,
		propertiesJSON(e.Properties),
		e.DistinctID,
		e.ReleaseTag,
	)
}

// eventsRecentArgs appends the 12 parameter values for one events_recent row.
func eventsRecentArgs(dst []any, e *Event) []any {
	return append(dst,
		e.EventID, e.TenantID, e.SiteID, e.SessionID, e.EventType,
		dbutil.IntParam(e.Timestamp), e.Pathname, e.Referrer, e.Browser, e.OS, e.Country,
		propertiesJSON(e.Properties),
	)
}

// flushDedupeHorizon bounds how far back the flush-time event-id dedup
// searches for an already-committed original. A retried batch is re-prepared
// with fresh server timestamps, so the original copy it would duplicate is
// OLDER than the retry's own timestamps - the floor reaches down past them
// by this margin. A producer retrying the same batch more than a horizon
// later (and after an admission-cache miss) can still double-count; the
// SDKs' bounded retention queues make that window unreachable in practice.
const flushDedupeHorizon = 24 * time.Hour

func dedupePending(chunk []Event, existing map[eventKey]struct{}) []Event {
	if existing == nil {
		existing = make(map[eventKey]struct{}, len(chunk))
	}
	// Retry-owned chunk storage must remain unchanged on transaction failure.
	// Track retained identities too: pending duplicates have no persisted row.
	out := make([]Event, 0, len(chunk))
	for _, e := range chunk {
		if _, dup := existing[eventKey{SiteID: e.SiteID, EventID: e.EventID}]; !dup {
			out = append(out, e)
			existing[eventKey{SiteID: e.SiteID, EventID: e.EventID}] = struct{}{}
		}
	}
	return out
}

// insertChunkRows is the row count of one INSERT statement (31 columns *
// 100 rows = 3,100 parameters, far under protocol limits even for wide rows).
const insertChunkRows = 100

// reconcileGroup is how many events share one existence lookup.
const reconcileGroup = 500

// insertBatch stores a batch in groups and returns how many events are
// durably written, so the caller requeues only the unwritten tail.
//
// Each statement is its own auto-committed INSERT. The pinned Nucleus
// rebuilds every written table's derived state at COMMIT of an explicit
// transaction, so a transaction's commit costs O(rows already in the table)
// however few rows it wrote; at the 50-row-per-transaction granularity this
// used to run, ingest throughput fell as 1/table-size until every flush
// timed out (AUDIT_OPEN "perfbudget flush spiral"). An auto-committed
// statement is maintained incrementally and stays O(rows written).
//
// events and events_recent are therefore no longer written atomically
// together. Convergence replaces atomicity: events goes first, and any
// event that is not known to be new (a producer-assigned id, a requeued
// retry whose earlier attempt may have landed, a WAL replay) is reconciled
// against BOTH tables before writing, so a retry inserts exactly the rows
// each table is missing. A crash or failure between the two statements
// leaves the event in the WAL (no checkpoint) and the replay completes
// events_recent.
//
// F12: the reconcile lookup is the durable dedupe boundary for producer
// ids; Flush is serialized by flushMu, so within one process the lookup and
// the INSERT it guards cannot interleave with another flush of the same ids.
func (b *Buffer) insertBatch(ctx context.Context, batch []Event) (committed int, err error) {
	for start := 0; start < len(batch); start += reconcileGroup {
		end := start + reconcileGroup
		if end > len(batch) {
			end = len(batch)
		}
		if err := b.insertGroup(ctx, batch[start:end]); err != nil {
			return committed, fmt.Errorf("batch %d-%d: %w", start+1, end, err)
		}
		committed = end
	}
	return committed, nil
}

// insertGroup writes one reconcile group: minted events straight into both
// tables, every other event only into the table(s) it is missing from.
func (b *Buffer) insertGroup(ctx context.Context, group []Event) error {
	sqlc := b.db.SQL()
	var minted, check []Event
	for _, e := range group {
		if e.minted {
			minted = append(minted, e)
		} else {
			check = append(check, e)
		}
	}
	toEvents := append([]Event(nil), minted...)
	toRecent := append([]Event(nil), minted...)
	if len(check) > 0 {
		minTS := check[0].Timestamp
		for _, e := range check {
			if e.Timestamp < minTS {
				minTS = e.Timestamp
			}
		}
		minTS -= flushDedupeHorizon.Milliseconds()
		inEvents, err := existingEventKeys(ctx, sqlc, "events", check, minTS, b.logger)
		if err != nil {
			return err
		}
		// Duplicates inside the group collapse too (dedupePending tracks
		// the identities it keeps).
		var stored []Event
		seen := make(map[eventKey]struct{}, len(check))
		for _, e := range check {
			k := eventKey{SiteID: e.SiteID, EventID: e.EventID}
			if _, dup := seen[k]; dup {
				continue
			}
			seen[k] = struct{}{}
			if _, ok := inEvents[k]; ok {
				stored = append(stored, e)
				continue
			}
			toEvents = append(toEvents, e)
			toRecent = append(toRecent, e)
		}
		if len(stored) > 0 {
			// Already in events: a producer retry (nothing to do) or the
			// tail of an attempt that stopped between the two tables
			// (events_recent still missing it).
			inRecent, err := existingEventKeys(ctx, sqlc, "events_recent", stored, minTS, b.logger)
			if err != nil {
				return err
			}
			// A failed lookup fails open here too: a possible duplicate in
			// the 7-day table beats leaving the event missing from it.
			toRecent = append(toRecent, dedupePending(stored, inRecent)...)
		}
	}
	if err := insertRows(ctx, sqlc, "events", eventsColList, eventsCols, toEvents, eventArgs); err != nil {
		return err
	}
	return insertRows(ctx, sqlc, "events_recent", eventsRecentColList, eventsRecentCols, toRecent, eventsRecentArgs)
}

// insertRows writes rows as auto-committed multi-row INSERT statements of
// insertChunkRows each.
func insertRows(ctx context.Context, sqlc *nucleus.SQLModel, table, cols string, ncols int, rows []Event, args func([]any, *Event) []any) error {
	for start := 0; start < len(rows); start += insertChunkRows {
		end := start + insertChunkRows
		if end > len(rows) {
			end = len(rows)
		}
		vals := make([]any, 0, (end-start)*ncols)
		for i := start; i < end; i++ {
			vals = args(vals, &rows[i])
		}
		q := "INSERT INTO " + table + " (" + cols + ") VALUES " + buildPlaceholders(end-start, ncols)
		if _, err := sqlc.Exec(ctx, q, vals...); err != nil {
			return fmt.Errorf("insert %s rows %d-%d: %w", table, start+1, end, err)
		}
	}
	return nil
}

// SetErasureLookup installs the identity tombstone check without a persons
// dependency. Handler admission checks the already-hashed stored identity.
func (b *Buffer) SetErasureLookup(lookup func(context.Context, string, string) (bool, error)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.erasureLookup = lookup
}

func (b *Buffer) checkErasure(ctx context.Context, e *Event) error {
	if e.DistinctID == "" {
		return nil
	}
	b.mu.Lock()
	lookup := b.erasureLookup
	b.mu.Unlock()
	if lookup == nil {
		return nil
	}
	erased, err := lookup(ctx, e.SiteID, e.DistinctID)
	if err != nil {
		return &neutron.AppError{Status: 503, Title: "Service Unavailable", Detail: "identity privacy policy unavailable, retry later"}
	}
	if erased {
		return &neutron.AppError{Status: 410, Title: "Gone", Detail: "identity has been erased"}
	}
	return nil
}
