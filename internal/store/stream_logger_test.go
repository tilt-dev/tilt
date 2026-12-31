package store

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/tilt-dev/tilt/pkg/logger"
	"github.com/tilt-dev/tilt/pkg/model"
	"github.com/tilt-dev/tilt/pkg/model/logstore"
)

// 1KB of text, so that a stream's room is easy to count.
var kilobyteLine = []byte(strings.Repeat("x", 1023) + "\n")

func newTestStream(ctx context.Context, st Dispatcher, mn string) logger.Logger {
	return newTestStreamWithClock(ctx, st, mn, clockwork.NewRealClock())
}

func newTestStreamWithClock(ctx context.Context, st Dispatcher, mn string, clock clockwork.Clock) logger.Logger {
	ctx = logger.WithLogger(ctx, logger.NewTestLogger(nil))
	ctx = WithManifestLogHandler(ctx, st, model.ManifestName(mn), logstore.SpanID(mn))
	return NewStreamLimit(st, clock).Logger(ctx, "")
}

func appendLogs(_ context.Context, s *EngineState, a Action) {
	if log, ok := a.(LogAction); ok {
		s.LogStore.Append(log, nil)
	}
}

// Writes until the stream starts to drop output.
func fillStream(l logger.Logger, p []byte) (writes int) {
	for start := time.Now(); time.Since(start) < maxStreamWait; writes++ {
		l.Write(logger.InfoLvl, p)
	}
	return writes
}

func logText(st *Store, mn string) string {
	s := st.RLockState()
	defer st.RUnlockState()
	return s.LogStore.ManifestLog(model.ManifestName(mn))
}

func TestStreamWaitsOnlyOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st, release, _ := newStalledStore(t, appendLogs)
		l := newTestStream(t.Context(), st, "noisy")

		start := time.Now()
		fillStream(l, kilobyteLine)
		require.Equal(t, maxStreamWait, time.Since(start))

		for range 10_000 {
			l.Write(logger.InfoLvl, kilobyteLine)
		}
		require.Equal(t, maxStreamWait, time.Since(start), "writes waited again after the first timeout")

		release()
		time.Sleep(time.Second)
	})
}

func TestStreamReportsDroppedOutput(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(l logger.Logger, cancel func())
	}{
		{"goes quiet", func(logger.Logger, func()) {}},
		{"stops", func(_ logger.Logger, cancel func()) { cancel() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				st, release, _ := newStalledStore(t, appendLogs)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				l := newTestStream(ctx, st, "noisy")

				accepted := fillStream(l, kilobyteLine) - 1
				l.Write(logger.InfoLvl, []byte("the end of a line\nhalf"))
				l.Write(logger.InfoLvl, []byte(" of another"))
				l.Write(logger.InfoLvl, nil)
				tc.end(l, cancel)
				release()
				time.Sleep(time.Second)

				_, notices, _ := strings.Cut(logText(st, "noisy"), strings.Repeat(string(kilobyteLine), accepted))
				require.Equal(t,
					"[Tilt is dropping output here: it arrives faster than Tilt can process it]\n"+
						"[Tilt dropped 1057 bytes of output here, including the ends of 2 lines]\n",
					notices)
			})
		})
	}
}

func TestStreamResumesAfterDroppingOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st, release, _ := newStalledStore(t, appendLogs)
		l := newTestStream(t.Context(), st, "noisy")
		fillStream(l, []byte(strings.Repeat("x", 1024)))
		release()
		time.Sleep(time.Second)
		l.Write(logger.InfoLvl, []byte("after\n"))
		time.Sleep(time.Second)

		text := logText(st, "noisy")
		require.Contains(t, text, "x\n[Tilt is dropping output here")
		require.True(t, strings.HasSuffix(text, "including the ends of 0 lines]\nafter\n"), text[len(text)-200:])
	})
}

// A program that is being stopped can take a while, and what it says then is
// often why someone looks at its log.
func TestStoppedProgramKeepsItsLastWords(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := NewStore(appendLogs, false)
		loopCtx, endLoop := context.WithCancel(t.Context())
		defer endLoop()
		go func() { _ = st.Loop(loopCtx) }()
		ctx, stop := context.WithCancel(t.Context())
		l := newTestStream(ctx, st, "noisy")

		stop()
		for range 1024 {
			l.Write(logger.InfoLvl, kilobyteLine)
		}
		time.Sleep(time.Second)
		require.Equal(t, strings.Repeat(string(kilobyteLine), 1024), logText(st, "noisy"))
	})
}

func TestStoppingDoesNotWaitForTheLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st, release, _ := newStalledStore(t, appendLogs)
		ctx, stop := context.WithCancel(t.Context())
		l := newTestStream(ctx, st, "noisy")
		written := make(chan struct{})
		go func() {
			for range 1024 {
				l.Write(logger.InfoLvl, kilobyteLine)
			}
			close(written)
		}()
		synctest.Wait() // it is waiting for room now

		start := time.Now()
		stop()
		<-written
		require.Less(t, time.Since(start), time.Second)

		release()
		time.Sleep(time.Second)
		text := logText(st, "noisy")
		require.Contains(t, text, "[Tilt dropped 628736 bytes of output here, including the ends of 614 lines]\n")
		require.NotContains(t, text, "faster than Tilt can process")
	})
}

func TestLoopExitsWhileStreamIsFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sub := &subscriberThatLogsOnTearDown{}
		st, release, done := newStalledStore(t, func(_ context.Context, s *EngineState, _ Action) { s.ExitSignal = true }, sub)
		l := newTestStream(t.Context(), st, "noisy")
		sub.l = l
		fillStream(l, kilobyteLine)

		start := time.Now()
		release()
		require.NoError(t, <-done)
		require.Less(t, time.Since(start), time.Second)

		// The program may ignore its stop signal and go on writing.
		start = time.Now()
		for range 10_000 {
			l.Write(logger.InfoLvl, kilobyteLine)
		}
		require.Zero(t, time.Since(start))
		time.Sleep(time.Second)
		// The test fails here if a goroutine still waits for the loop.
	})
}

// Like a local program that writes while Tilt stops it.
type subscriberThatLogsOnTearDown struct{ l logger.Logger }

func (s *subscriberThatLogsOnTearDown) OnChange(context.Context, RStore, ChangeSummary) error {
	return nil
}
func (s *subscriberThatLogsOnTearDown) TearDown(context.Context) {
	for range 1024 {
		s.l.Write(logger.InfoLvl, kilobyteLine)
	}
}

func TestFullStreamDelaysNobodyElse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st, release, _ := newStalledStore(t, appendLogs)
		noisy := newTestStream(t.Context(), st, "noisy")
		go func() {
			for range 1024 {
				noisy.Write(logger.InfoLvl, kilobyteLine)
			}
		}()
		synctest.Wait() // it is waiting for room now

		start := time.Now()
		noisy.Infof("Tilt's own message about the noisy resource")
		noisy.WithFields(logger.Fields{logger.FieldNameProgressID: "id"}).Infof("Tilt's own progress")
		noisy.Write(logger.WarnLvl, []byte("Tilt's own warning\n"))
		newTestStream(t.Context(), st, "quiet").Write(logger.InfoLvl, []byte("quiet\n"))
		require.Zero(t, time.Since(start))

		release()
		time.Sleep(time.Second)
		text := logText(st, "noisy")
		for _, s := range []string{"own message", "own progress", "own warning"} {
			require.Contains(t, text, s)
		}
		require.Equal(t, "quiet\n", logText(st, "quiet"))
		require.NotContains(t, text, "dropping output")
	})
}

// A subscriber may log while it holds the state lock. The loop needs that lock
// to make room, so neither may wait for the other.
func TestLogWhileHoldingStateLock(t *testing.T) {
	st := NewStore(appendLogs, false)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	go func() { _ = st.Loop(ctx) }()

	st.RLockState()
	clock := clockwork.NewFakeClock()
	noisy := newTestStreamWithClock(ctx, st, "noisy", clock)
	go func() {
		for range 1024 {
			noisy.Write(logger.InfoLvl, kilobyteLine)
		}
	}()
	require.NoError(t, clock.BlockUntilContext(ctx, 1)) // it is waiting for room now

	logged := make(chan struct{})
	go func() {
		noisy.Infof("hi")
		close(logged)
	}()
	select {
	case <-logged:
	case <-ctx.Done():
		t.Fatal("logging waited for the loop, which waits for this lock")
	}
	st.RUnlockState()

	require.Eventually(t, func() bool {
		text := logText(st, "noisy")
		return strings.Contains(text, "hi\n") && strings.Count(text, string(kilobyteLine)) == 1024
	}, 20*time.Second, 10*time.Millisecond)
}

func TestMarkersAloneWakeNobody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sub := &countingSubscriber{}
		st := NewStore(EmptyReducer, false)
		require.NoError(t, st.AddSubscriber(t.Context(), sub))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() { _ = st.Loop(ctx) }()

		marker := streamMarker{reached: make(chan struct{})}
		st.Dispatch(marker)
		<-marker.reached
		time.Sleep(time.Second)
		require.Zero(t, sub.changes.Load())

		st.Dispatch(LogAction{})
		time.Sleep(time.Second)
		require.Equal(t, int64(1), sub.changes.Load())
	})
}

type countingSubscriber struct{ changes atomic.Int64 }

func (s *countingSubscriber) OnChange(context.Context, RStore, ChangeSummary) error {
	s.changes.Add(1)
	return nil
}

// Counts the text that is queued, and never gets around to reducing it.
type stuckDispatcher struct {
	mu     sync.Mutex
	queued int
	marker streamMarker
}

func (d *stuckDispatcher) Dispatch(action Action) {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch action := action.(type) {
	case LogAction:
		d.queued += len(action.Message())
	case streamMarker:
		d.marker = action
	}
}

func TestStreamLimitCountsPrefixes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &stuckDispatcher{}
		ctx := WithManifestLogHandler(logger.WithLogger(t.Context(), logger.NewTestLogger(nil)), d, "noisy", "noisy")
		write := []byte(strings.Repeat("\n", 1024))
		fillStream(NewStreamLimit(d, clockwork.NewRealClock()).Logger(ctx, "[container-name] "), write)
		// The write that crosses each half of the limit is let in.
		prefixedWrite := len(write) * len("[container-name] \n")
		require.LessOrEqual(t, d.queued, maxQueuedStreamBytes+2*prefixedWrite)
		close(d.marker.reached)
	})
}

func TestTinyWritesStayBounded(t *testing.T) {
	const streams = 50
	st, release, _ := newStalledStore(t, func(context.Context, *EngineState, Action) {})
	heap := func() int64 {
		var m runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}

	before := heap()
	var wg sync.WaitGroup
	for i := range streams {
		wg.Go(func() { fillStream(newTestStream(t.Context(), st, fmt.Sprint(i)), []byte("x")) })
	}
	wg.Wait()
	perStream := (heap() - before) / streams
	t.Logf("each full stream holds %d KiB", perStream>>10)
	require.LessOrEqual(t, perStream, int64(maxQueuedStreamBytes*3/2))
	release()
}
