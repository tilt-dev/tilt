package tracer

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"

	"go.opentelemetry.io/otel/sdk/trace"

	"github.com/tilt-dev/tilt/internal/tracer/exptel"
)

// SpanCollector accepts spans from OpenTelemetry and holds them in memory
// until a consumer reads them with GetOutgoingSpans.
type SpanCollector struct {
	mu    sync.Mutex
	queue []trace.ReadOnlySpan
}

// SpanSource is the interface for consumers (generally telemetry.Controller)
type SpanSource interface {
	// GetOutgoingSpans gives a consumer access to spans they should send
	// If there are no outgoing spans, err will be io.EOF
	// rejectFn allows client to reject spans, so they can be requeued
	// rejectFn must be called, if at all, before the next call to GetOutgoingSpans
	GetOutgoingSpans() (data io.Reader, rejectFn func(), err error)

	// Close closes the SpanSource; the client may not interact with this SpanSource after calling Close
	Close() error
}

func NewSpanCollector() *SpanCollector {
	return &SpanCollector{}
}

// OpenTelemetry exporter methods

func (c *SpanCollector) ExportSpans(ctx context.Context, spans []trace.ReadOnlySpan) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.queue = appendAndTrim(c.queue, spans...)
	return nil
}

func (c *SpanCollector) Shutdown(ctx context.Context) error {
	return nil
}

// SpanSource
func (c *SpanCollector) GetOutgoingSpans() (io.Reader, func(), error) {
	c.mu.Lock()
	spans := c.queue
	c.queue = nil
	c.mu.Unlock()

	if len(spans) == 0 {
		return nil, nil, io.EOF
	}

	var b strings.Builder
	w := json.NewEncoder(&b)
	for i := range spans {
		span := exptel.NewSpanFromOtel(spans[i], tracerName+"/")
		if err := w.Encode(span); err != nil {
			return nil, nil, fmt.Errorf("Error marshaling %v: %v", span, err)
		}
	}

	rejectFn := func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.queue = appendAndTrim(spans, c.queue...)
	}

	return strings.NewReader(b.String()), rejectFn, nil
}

func (c *SpanCollector) Close() error {
	return nil
}

const maxQueueSize = 1024 // round number that can hold a fair bit of data

func appendAndTrim(lst1 []trace.ReadOnlySpan, lst2 ...trace.ReadOnlySpan) []trace.ReadOnlySpan {
	r := append(lst1, lst2...)
	if len(r) <= maxQueueSize {
		return r
	}
	elemsToRemove := len(r) - maxQueueSize
	return r[elemsToRemove:]
}

var _ trace.SpanExporter = (*SpanCollector)(nil)
var _ SpanSource = (*SpanCollector)(nil)
