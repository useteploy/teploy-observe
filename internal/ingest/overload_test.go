package ingest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"
)

// slowStore models a database that slows down under load: every row costs
// perRow, and a batch that does not finish before the flush deadline fails
// with nothing written (the perfbudget logs showed exactly that: every flush
// above a few thousand rows hit "context deadline exceeded").
type slowStore struct {
	perRow time.Duration

	mu      sync.Mutex
	stored  map[string]int // event id -> times written
	batches []int
}

func newSlowStore(perRow time.Duration) *slowStore {
	return &slowStore{perRow: perRow, stored: map[string]int{}}
}

func (s *slowStore) write(ctx context.Context, batch []Event) (int, error) {
	s.mu.Lock()
	s.batches = append(s.batches, len(batch))
	s.mu.Unlock()
	select {
	case <-time.After(time.Duration(len(batch)) * s.perRow):
	case <-ctx.Done():
		return 0, fmt.Errorf("batch of %d: %w", len(batch), ctx.Err())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range batch {
		s.stored[e.EventID]++
	}
	return len(batch), nil
}

func (s *slowStore) snapshot() (unique, dupes int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, n := range s.stored {
		unique++
		if n > 1 {
			dupes++
		}
	}
	return unique, dupes
}

// TestBuffer_OverloadDegradesInsteadOfSpiralling reproduces the perfbudget
// flush spiral (2026-05..12): a producer outruns a store that can only
// finish ~200 rows inside the flush deadline. The old write path detached
// the WHOLE buffer per flush, did not count in-flight events against the
// queue cap (so admission refilled the buffer behind a stalled flush and the
// requeue stacked both), and retried at the full merged size every interval
// — no flush ever fit, nothing was written after the first seconds, and the
// backlog grew until the byte budget stopped it.
//
// Required now: the batch limit adapts to what the store can finish, the
// queue (queued + in flight) never exceeds maxSize, excess load is refused
// with ErrBufferFull (429) rather than queued, failures are reported, and
// every accepted event is written exactly once once the load stops.
func TestBuffer_OverloadDegradesInsteadOfSpiralling(t *testing.T) {
	const (
		maxSize   = 2000
		flushSize = 100
		perRow    = 250 * time.Microsecond // 200 rows fit the 50ms deadline
	)
	store := newSlowStore(perRow)
	buf := NewBuffer(nil, maxSize, flushSize, 10*time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)))
	buf.write = store.write
	buf.flushTimeout = 50 * time.Millisecond
	buf.Start()

	var (
		accepted, refused int
		peak              int
	)
	deadline := time.Now().Add(1500 * time.Millisecond)
	for i := 0; time.Now().Before(deadline); i++ {
		batch := make([]Event, 20)
		for j := range batch {
			batch[j] = Event{EventID: fmt.Sprintf("e%d-%d", i, j), SiteID: "s1", Timestamp: 1, minted: true}
		}
		err := buf.PushBatch(batch)
		switch {
		case err == nil:
			accepted += len(batch)
		case errors.Is(err, ErrBufferFull):
			refused += len(batch)
			time.Sleep(time.Millisecond) // a client honoring the 429
		default:
			t.Fatalf("unexpected admission error: %v", err)
		}
		st := buf.Stats()
		if n := st.Pending + st.InFlight; n > peak {
			peak = n
		}
	}

	// Load stops: the backlog must drain completely, at store speed.
	drained := time.Now().Add(10 * time.Second)
	for {
		unique, _ := store.snapshot()
		if unique == accepted && buf.Len() == 0 {
			break
		}
		if time.Now().After(drained) {
			st := buf.Stats()
			t.Fatalf("backlog never drained: stored %d of %d accepted, pending=%d in_flight=%d failures=%d batch_limit=%d",
				unique, accepted, st.Pending, st.InFlight, st.FlushFailures, st.BatchLimit)
		}
		time.Sleep(10 * time.Millisecond)
	}
	buf.Stop()

	unique, dupes := store.snapshot()
	st := buf.Stats()
	t.Logf("accepted=%d refused=%d stored=%d peak_queue=%d flush_failures=%d final_batch_limit=%d",
		accepted, refused, unique, peak, st.FlushFailures, st.BatchLimit)
	if dupes != 0 {
		t.Fatalf("%d events written more than once", dupes)
	}
	if peak > maxSize {
		t.Fatalf("queue (pending + in flight) reached %d, above maxSize %d", peak, maxSize)
	}
	if refused == 0 {
		t.Fatal("overload was never shed with ErrBufferFull")
	}
	if st.FlushFailing || st.ConsecutiveFailures != 0 {
		t.Fatalf("flush still failing after the backlog drained: %+v", st)
	}
	if st.Committed != int64(accepted) {
		t.Fatalf("committed counter %d, want %d", st.Committed, accepted)
	}
	// The store kept writing during the overload (the spiral wrote nothing
	// once the first merged batch outgrew the deadline): beyond the initial
	// queue fill, admission kept being freed by successful flushes.
	if accepted < maxSize+500 {
		t.Fatalf("only %d events accepted in 1.5s (queue cap %d); the write path stalled", accepted, maxSize)
	}
}

// TestBuffer_FailedFlushHalvesBatchAndBacksOff pins the failure policy: a
// failed attempt halves the next batch, reports flush_failing with the
// error, schedules a backoff, and a success clears it all and grows the
// limit back.
func TestBuffer_FailedFlushHalvesBatchAndBacksOff(t *testing.T) {
	buf := NewBuffer(nil, 10000, 100, time.Second, slog.New(slog.NewTextHandler(io.Discard, nil)))
	fail := true
	var sizes []int
	buf.write = func(_ context.Context, batch []Event) (int, error) {
		sizes = append(sizes, len(batch))
		if fail {
			return 0, errors.New("store unavailable")
		}
		return len(batch), nil
	}
	for i := 0; i < 8000; i++ {
		if err := buf.Push(Event{EventID: fmt.Sprint(i), SiteID: "s1", minted: true}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := buf.flushOnce(); err == nil {
		t.Fatal("expected failure")
	}
	st := buf.Stats()
	if !st.FlushFailing || st.ConsecutiveFailures != 1 || st.LastFlushError == "" || st.BatchLimit != defaultMaxFlushBatch/2 {
		t.Fatalf("after one failure: %+v", st)
	}
	if st.Pending != 8000 || st.InFlight != 0 {
		t.Fatalf("failed batch not requeued intact: %+v", st)
	}
	buf.mu.Lock()
	backoff := time.Until(buf.nextAttempt)
	buf.mu.Unlock()
	if backoff <= 0 {
		t.Fatal("no backoff scheduled after a failure")
	}
	// A due-check during the backoff does not hit the store.
	buf.flushIfDue()
	if len(sizes) != 1 {
		t.Fatalf("flush attempted during backoff: %v", sizes)
	}
	if _, err := buf.flushOnce(); err == nil {
		t.Fatal("expected failure")
	}
	if got := buf.Stats(); got.ConsecutiveFailures != 2 || got.BatchLimit != defaultMaxFlushBatch/4 {
		t.Fatalf("second failure must halve again: %+v", got)
	}
	fail = false
	remaining, err := buf.flushOnce()
	if err != nil || remaining != 8000-defaultMaxFlushBatch/4 {
		t.Fatalf("recovery flush: remaining=%d err=%v", remaining, err)
	}
	st = buf.Stats()
	if st.FlushFailing || st.ConsecutiveFailures != 0 || st.LastFlushError != "" || st.BatchLimit != defaultMaxFlushBatch/4+defaultMaxFlushBatch/16 {
		t.Fatalf("success must clear the failure state and grow the limit: %+v", st)
	}
	want := []int{defaultMaxFlushBatch, defaultMaxFlushBatch / 2, defaultMaxFlushBatch / 4}
	for i, w := range want {
		if sizes[i] != w {
			t.Fatalf("attempt sizes %v, want prefix %v", sizes, want)
		}
	}
}

// TestBuffer_InFlightCountsAgainstCapacity: while a flush holds events,
// admission sees them as occupying the queue.
func TestBuffer_InFlightCountsAgainstCapacity(t *testing.T) {
	buf := NewBuffer(nil, 10, 100, time.Hour, slog.New(slog.NewTextHandler(io.Discard, nil)))
	release := make(chan struct{})
	entered := make(chan struct{})
	var once sync.Once
	buf.write = func(_ context.Context, batch []Event) (int, error) {
		once.Do(func() { close(entered) })
		<-release
		return len(batch), nil
	}
	for i := 0; i < 8; i++ {
		if err := buf.Push(ev(fmt.Sprint(i))); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan struct{})
	go func() { buf.Flush(); close(done) }()
	<-entered
	if got := buf.Avail(); got != 2 {
		t.Fatalf("Avail during flush = %d, want 2 (8 in flight of 10)", got)
	}
	if err := buf.PushBatch([]Event{ev("a"), ev("b"), ev("c")}); !errors.Is(err, ErrBufferFull) {
		t.Fatalf("admission past the cap while events are in flight: %v", err)
	}
	if err := buf.PushBatch([]Event{ev("a"), ev("b")}); err != nil {
		t.Fatalf("admission within the cap refused: %v", err)
	}
	close(release)
	<-done
	buf.Flush() // the two admitted during the first flush
	if st := buf.Stats(); st.RefusedFull != 3 || st.InFlight != 0 || st.Pending != 0 {
		t.Fatalf("stats after flush: %+v", st)
	}
}

// TestBuffer_PartialFlushCheckpointsOnlyCoveredFrames: a flush that takes a
// prefix of the backlog must checkpoint the WAL only past frames it wrote,
// never past a frame that is still queued, and must not split a frame.
func TestBuffer_PartialFlushCheckpointsOnlyCoveredFrames(t *testing.T) {
	dir := t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	q, err := NewDiskQueue(dir, "ingest", time.Hour, 1<<30, logger)
	if err != nil {
		t.Fatal(err)
	}
	buf := NewBuffer(nil, 1000, 1000, time.Hour, logger)
	if err := buf.AttachQueue(q); err != nil {
		t.Fatal(err)
	}
	var written []int
	buf.write = func(_ context.Context, batch []Event) (int, error) {
		written = append(written, len(batch))
		return len(batch), nil
	}
	buf.batchLimit, buf.maxBatch = 100, 100
	// Frames of 60 events: a 100-event limit must extend to the 120 frame
	// boundary rather than split the second frame.
	for f := 0; f < 5; f++ {
		frame := make([]Event, 60)
		for i := range frame {
			frame[i] = ev(fmt.Sprintf("f%d-%d", f, i))
		}
		if err := buf.PushBatch(frame); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := buf.flushOnce(); err != nil {
		t.Fatal(err)
	}
	if len(written) != 1 || written[0] != 120 {
		t.Fatalf("first flush wrote %v, want one 120-event batch (two whole frames)", written)
	}
	// Restart now: exactly the three unflushed frames must replay.
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}
	q2, err := NewDiskQueue(dir, "ingest", time.Hour, 1<<30, logger)
	if err != nil {
		t.Fatal(err)
	}
	defer q2.Close()
	pending, err := q2.Pending()
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 180 || pending[0].EventID != "f2-0" {
		first := ""
		if len(pending) > 0 {
			first = pending[0].EventID
		}
		t.Fatalf("replay after a partial flush: %d events starting at %q, want 180 from f2-0", len(pending), first)
	}
}
