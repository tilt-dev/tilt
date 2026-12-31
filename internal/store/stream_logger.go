package store

import (
	"bytes"
	"context"
	"io"
	"sync"
	"time"

	"github.com/jonboulle/clockwork"

	"github.com/tilt-dev/tilt/pkg/logger"
)

const (
	// How much output of one stream may wait in the action queue. The LogStore
	// keeps 2MB in total, so queueing more than this per stream buys nothing.
	maxQueuedStreamBytes = 512 * 1024

	// What a queued write costs besides its text: the boxed LogAction, its
	// queue slot, and allocator rounding.
	queuedWriteOverheadBytes = 256

	// How long a stream waits for the store loop before it drops output. Shorter
	// than the pod log health check, which reconnects a stream that has not
	// been read for 15 seconds.
	maxStreamWait = 5 * time.Second

	// How long a program that is being stopped waits instead. Long enough for a
	// busy loop to take its last words, and short enough not to hold up the stop.
	stoppedStreamWait = 500 * time.Millisecond
)

// streamMarker travels through the action queue behind a stream's output. The
// queue is FIFO, so when the loop reaches it, that output has been reduced.
type streamMarker struct {
	reached chan struct{}
}

func (streamMarker) Action() {}

// StreamLimit limits how much output of a container, program or build waits for
// the store loop, because it can be written faster than the store reduces it.
//
// Runs of the same program that follow each other share one limit. Otherwise
// many short runs could queue any amount.
type StreamLimit struct {
	st    Dispatcher
	clock clockwork.Clock

	mu sync.Mutex
	// Bytes queued since the last marker.
	unmarked int
	// The last marker, if any. At most one half of the limit is queued ahead of
	// it, and one half behind it.
	marker streamMarker
	// Whether the last write left its line unfinished.
	midLine bool

	// Set from a wait that ran out until the loop reaches the marker.
	dropping     bool
	announced    bool
	droppedBytes int
	droppedLines int
}

func NewStreamLimit(st Dispatcher, clock clockwork.Clock) *StreamLimit {
	return &StreamLimit{st: st, clock: clock}
}

// Logger returns a logger for the output of one run, which ends with ctx. It
// puts the prefix in front of each line, and logs to the logger in ctx.
func (s *StreamLimit) Logger(ctx context.Context, prefix string) logger.Logger {
	l := logger.Get(ctx)
	if prefix != "" {
		l = logger.NewPrefixedLogger(prefix, l)
	}
	return streamLogger{Logger: l, notices: l, ctx: ctx, prefix: prefix, limit: s}
}

// WithStreamLogger puts a stream logger in the context of a build or deploy, so
// that the programs it runs log through the limit.
func WithStreamLogger(ctx context.Context, st Dispatcher) context.Context {
	return logger.WithLogger(ctx, NewStreamLimit(st, clockwork.NewRealClock()).Logger(ctx, ""))
}

// streamLogger sends what arrives through Write and Writer at InfoLvl through
// the limit: that is the output of containers and programs.
//
// Everything else is Tilt's own message and goes straight to the embedded
// logger: its author may hold a lock that the store loop needs, so it must
// never wait.
type streamLogger struct {
	logger.Logger
	notices logger.Logger
	ctx     context.Context
	prefix  string
	limit   *StreamLimit
}

func (l streamLogger) WithFields(fields logger.Fields) logger.Logger {
	l.Logger = l.Logger.WithFields(fields)
	return l
}

func (l streamLogger) Write(level logger.Level, p []byte) {
	if level != logger.InfoLvl {
		l.Logger.Write(level, p)
		return
	}
	l.limit.write(l, p)
}

func (l streamLogger) Writer(level logger.Level) io.Writer {
	return streamLoggerWriter{l: l, level: level}
}

type streamLoggerWriter struct {
	l     streamLogger
	level logger.Level
}

func (w streamLoggerWriter) Write(p []byte) (int, error) {
	w.l.Write(w.level, p)
	return len(p), nil
}

func (s *StreamLimit) write(l streamLogger, p []byte) {
	if len(p) == 0 {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	lines := bytes.Count(p, []byte{'\n'})
	if !s.dropping && !s.waitForRoom(l.ctx) {
		s.dropping = true
		// The stream may end or go quiet, so the total can't wait for its next write.
		go func() {
			<-s.marker.reached
			s.stopDropping(l)
		}()
	}
	if s.dropping {
		// A program that is being stopped didn't wait long enough to say this.
		if !s.announced && l.ctx.Err() == nil {
			s.announced = true
			s.notice(l, "[Tilt is dropping output here: it arrives faster than Tilt can process it]")
		}
		s.droppedBytes += len(p)
		s.droppedLines += lines
		return
	}

	s.unmarked += len(p) + (lines+1)*len(l.prefix) + queuedWriteOverheadBytes
	s.midLine = p[len(p)-1] != '\n'
	l.Logger.Write(logger.InfoLvl, p)
}

func (s *StreamLimit) waitForRoom(ctx context.Context) bool {
	if s.unmarked < maxQueuedStreamBytes/2 {
		return true
	}
	if s.marker.reached != nil && !s.waitForMarker(ctx) {
		return false
	}
	s.marker = streamMarker{reached: make(chan struct{})}
	s.st.Dispatch(s.marker)
	s.unmarked = 0
	return true
}

func (s *StreamLimit) waitForMarker(ctx context.Context) bool {
	timeout := s.clock.NewTimer(maxStreamWait)
	defer timeout.Stop()
	select {
	case <-s.marker.reached:
		return true
	case <-timeout.Chan():
		return false
	case <-ctx.Done():
	}

	stopped := s.clock.NewTimer(stoppedStreamWait)
	defer stopped.Stop()
	select {
	case <-s.marker.reached:
		return true
	case <-stopped.Chan():
		return false
	}
}

func (s *StreamLimit) stopDropping(l streamLogger) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notice(l, "[Tilt dropped %d bytes of output here, including the ends of %d lines]", s.droppedBytes, s.droppedLines)
	s.dropping = false
	s.announced = false
	s.droppedBytes = 0
	s.droppedLines = 0
}

func (s *StreamLimit) notice(l streamLogger, format string, a ...interface{}) {
	if s.midLine {
		format = "\n" + format
		s.midLine = false
	}
	l.notices.Infof(format, a...)
}
