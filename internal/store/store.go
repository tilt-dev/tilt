package store

import (
	"context"
	"sync"
	"time"

	"github.com/davecgh/go-spew/spew"
	"gopkg.in/d4l3k/messagediff.v1"

	"github.com/tilt-dev/tilt/pkg/logger"
	"github.com/tilt-dev/tilt/pkg/model"
)

// Allow actions to batch together a bit.
const actionBatchWindow = time.Millisecond

// Read-only store
type RStore interface {
	Dispatch(action Action)
	RLockState() EngineState
	RUnlockState()
	StateMutex() *sync.RWMutex
}

// A central state store, modeled after the Reactive programming UX pattern.
// Terminology is borrowed liberally from Redux. These docs in particular are helpful:
// https://redux.js.org/introduction/threeprinciples
// https://redux.js.org/basics
type Store struct {
	sleeper     Sleeper
	state       *EngineState
	subscribers *subscriberList
	actionQueue *actionQueue
	actionCh    chan []Action
	loopDone    chan struct{}
	mu          sync.Mutex
	stateMu     sync.RWMutex
	reduce      Reducer
	logActions  bool

	// TODO(nick): Define Subscribers and Reducers.
	// The actionChan is an intermediate representation to make the transition easier.
}

func NewStore(reducer Reducer, logActions LogActionsFlag) *Store {
	return &Store{
		sleeper:     DefaultSleeper(),
		state:       NewState(),
		reduce:      reducer,
		actionQueue: &actionQueue{},
		actionCh:    make(chan []Action),
		loopDone:    make(chan struct{}),
		subscribers: &subscriberList{},
		logActions:  bool(logActions),
	}
}

// Returns a Store with a fake reducer that saves observed actions and makes
// them available via the return value `getActions`.
//
// Tests should only use this if they:
// 1) want to test the Store itself, or
// 2) want to test subscribers with the particular async behavior of a real Store
// Otherwise, use NewTestingStore().
func NewStoreWithFakeReducer() (st *Store, getActions func() []Action) {
	var mu sync.Mutex
	actions := []Action{}
	reducer := Reducer(func(ctx context.Context, s *EngineState, action Action) {
		mu.Lock()
		defer mu.Unlock()
		actions = append(actions, action)

		errorAction, isErrorAction := action.(ErrorAction)
		if isErrorAction {
			s.FatalError = errorAction.Error
		}
	})

	getActions = func() []Action {
		mu.Lock()
		defer mu.Unlock()
		return append([]Action{}, actions...)
	}
	return NewStore(reducer, false), getActions
}

func (s *Store) StateMutex() *sync.RWMutex {
	return &s.stateMu
}

func (s *Store) AddSubscriber(ctx context.Context, sub Subscriber) error {
	return s.subscribers.Add(ctx, s, sub)
}

func (s *Store) RemoveSubscriber(ctx context.Context, sub Subscriber) error {
	return s.subscribers.Remove(ctx, sub)
}

// Sends messages to all the subscribers asynchronously.
func (s *Store) NotifySubscribers(ctx context.Context, summary ChangeSummary) {
	s.subscribers.NotifyAll(ctx, s, summary)
}

// TODO(nick): Clone the state to ensure it's not mutated.
// For now, we use RW locks to simulate the same behavior, but the
// onus is on the caller to RUnlockState.
func (s *Store) RLockState() EngineState {
	s.stateMu.RLock()
	return *(s.state)
}

func (s *Store) RUnlockState() {
	s.stateMu.RUnlock()
}

func (s *Store) LockMutableStateForTesting() *EngineState {
	s.stateMu.Lock()
	return s.state
}

func (s *Store) UnlockMutableState() {
	s.stateMu.Unlock()
}

// Dispatch queues an action for the store loop.
// Actions dispatched after the loop exits are dropped.
func (s *Store) Dispatch(action Action) {
	select {
	case <-s.loopDone:
		releaseMarkers([]Action{action})
		return
	default:
	}
	if s.actionQueue.add(action) {
		go s.drainActions()
	}
}

func (s *Store) SetUpSubscribersForTesting(ctx context.Context) error {
	return s.subscribers.SetUp(ctx, s)
}

// Loop processes actions until the context is done or the engine finishes.
// Call it at most once.
func (s *Store) Loop(ctx context.Context) error {
	err := s.subscribers.SetUp(ctx, s)
	if err != nil {
		close(s.loopDone)
		return err
	}
	defer s.subscribers.TeardownAll(context.Background())
	// Before the teardown, because it waits for programs that may still log.
	defer close(s.loopDone)

	// Set up a defer handler, and make sure to unlock the state
	// if the control loop is interrupted by a panic.
	hasStateLock := false
	defer func() {
		if hasStateLock {
			s.stateMu.Unlock()
		}
	}()

	for {
		summary := ChangeSummary{}

		select {
		case <-ctx.Done():
			return ctx.Err()

		case actions := <-s.actionCh:
			s.stateMu.Lock()
			hasStateLock = true

			logCheckpoint := s.state.LogStore.Checkpoint()
			onlyMarkers := true

			for _, action := range actions {
				if marker, ok := action.(streamMarker); ok {
					close(marker.reached)
					continue
				}
				onlyMarkers = false

				var oldState EngineState
				if s.logActions {
					oldState = s.cheapCopyState()
				}

				s.reduce(ctx, s.state, action)

				if summarizer, ok := action.(Summarizer); ok {
					summarizer.Summarize(&summary)
				} else {
					summary.Legacy = true
				}

				if s.logActions {
					newState := s.cheapCopyState()
					action := action
					go func() {
						diff, equal := messagediff.PrettyDiff(oldState, newState)
						if !equal {
							logger.Get(ctx).Infof("action %T:\n%s\ncaused state change:\n%s\n", action, spew.Sdump(action), diff)
						}
					}()
				}
			}

			// if one of the actions logged, but didn't report it via Summarizer,
			// include it in the summary anyway
			if logCheckpoint != s.state.LogStore.Checkpoint() {
				summary.Log = true
			}

			s.stateMu.Unlock()
			hasStateLock = false

			if onlyMarkers {
				continue
			}
		}

		// Subscribers
		done, err := s.maybeFinished()
		if done {
			return err
		}
		s.NotifySubscribers(ctx, summary)
	}
}

func (s *Store) maybeFinished() (bool, error) {
	state := s.RLockState()
	defer s.RUnlockState()

	if state.FatalError == context.Canceled {
		return true, state.FatalError
	}

	if state.UserExited {
		return true, nil
	}

	if state.PanicExited != nil {
		return true, state.PanicExited
	}

	if state.FatalError != nil && state.TerminalMode != TerminalModeHUD {
		return true, state.FatalError
	}

	if state.ExitSignal {
		return true, state.ExitError
	}

	return false, nil
}

func (s *Store) drainActions() {
	s.sleeper.Sleep(context.Background(), actionBatchWindow)

	// The mutex here ensures that the actions appear on the channel in-order.
	// Otherwise, two drains can interleave badly.
	s.mu.Lock()
	defer s.mu.Unlock()

	actions := s.actionQueue.drain()
	if len(actions) > 0 {
		select {
		case s.actionCh <- actions:
		case <-s.loopDone:
			releaseMarkers(actions)
		}
	}
}

// Tells streams that nothing is left to wait for: their output was reduced, or
// it never will be.
func releaseMarkers(actions []Action) {
	for _, action := range actions {
		if marker, ok := action.(streamMarker); ok {
			close(marker.reached)
		}
	}
}

type Action interface {
	Action()
}

type actionQueue struct {
	actions []Action
	mu      sync.Mutex
}

// Returns true if the queue was empty. Otherwise, whoever filled it has
// already started a drain that will pick up this action too.
func (q *actionQueue) add(action Action) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.actions = append(q.actions, action)
	return len(q.actions) == 1
}

func (q *actionQueue) drain() []Action {
	q.mu.Lock()
	defer q.mu.Unlock()
	result := q.actions
	q.actions = nil
	return result
}

type LogActionsFlag bool

// This does a partial deep copy for the purposes of comparison
// i.e., it ensures fields that will be useful in action logging get copied
// some fields might not be copied and might still point to the same instance as s.state
// and thus might reflect changes that happened as part of the current action or any future action
func (s *Store) cheapCopyState() EngineState {
	ret := *s.state
	targets := ret.ManifestTargets
	ret.ManifestTargets = make(map[model.ManifestName]*ManifestTarget)
	for k, v := range targets {
		ms := *(v.State)
		target := &ManifestTarget{
			Manifest: v.Manifest,
			State:    &ms,
		}

		ret.ManifestTargets[k] = target
	}
	return ret
}
