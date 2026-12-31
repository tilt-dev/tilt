package store

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type stallAction struct{}

func (stallAction) Action() {}

type numberedAction int

func (numberedAction) Action() {}

// A store whose loop is stuck in a reducer until release is called.
func newStalledStore(t *testing.T, reduce Reducer, subs ...Subscriber) (st *Store, release func(), done chan error) {
	t.Helper()
	started := make(chan struct{})
	stall := make(chan struct{})
	st = NewStore(func(ctx context.Context, s *EngineState, a Action) {
		if _, ok := a.(stallAction); ok {
			close(started)
			<-stall
		}
		reduce(ctx, s, a)
	}, false)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	for _, sub := range subs {
		require.NoError(t, st.AddSubscriber(ctx, sub))
	}
	done = make(chan error, 1)
	go func() { done <- st.Loop(ctx) }()
	st.Dispatch(stallAction{})
	<-started
	return st, func() { close(stall) }, done
}

func TestDispatchWhileLoopIsStalled(t *testing.T) {
	const count = 10_000
	reduced := make(chan numberedAction, count)
	st, release, _ := newStalledStore(t, func(_ context.Context, _ *EngineState, a Action) {
		if n, ok := a.(numberedAction); ok {
			reduced <- n
		}
	})

	before := runtime.NumGoroutine()
	for i := range count {
		st.Dispatch(numberedAction(i))
	}
	require.Less(t, runtime.NumGoroutine()-before, 100, "goroutines started by %d dispatches", count)

	release()
	for i := range count {
		select {
		case n := <-reduced:
			require.Equal(t, numberedAction(i), n)
		case <-time.After(10 * time.Second):
			t.Fatalf("action %d was never reduced", i)
		}
	}
}
