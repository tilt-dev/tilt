//go:build darwin

package watch

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fsnotify/fsevents"
	"github.com/stretchr/testify/require"

	"github.com/tilt-dev/fsnotify"
	"github.com/tilt-dev/tilt/internal/testutils/tempdir"
	"github.com/tilt-dev/tilt/pkg/logger"
)

// TestMustScanSubDirs verifies, against real FSEvents, that an overflow
// (MustScanSubDirs) is surfaced as ErrEventOverflow, and that the files whose
// events were dropped still arrive.
//
// To trigger the overflow, we start the stream with NoDefer (aggressive
// delivery) and hold it unread while hammering the watched directory with
// writes. This stalls the FSEvents callback, which eventually causes FSEvents
// to drop events and send MustScanSubDirs. Start() would keep reading the
// stream, so we start the watcher by hand, after the writes.
func TestMustScanSubDirs(t *testing.T) {
	root := tempdir.NewTempDirFixture(t).Path()
	dw := &darwinNotify{
		ignore: EmptyMatcher{},
		logger: logger.NewTestLogger(bytes.NewBuffer(nil)),
		stream: &fsevents.EventStream{
			Latency: 0,
			Flags:   fsevents.FileEvents | fsevents.NoDefer,
			EventID: fsevents.LatestEventID(),
		},
		events:  make(chan FileEvent),
		errors:  make(chan error),
		stop:    make(chan struct{}),
		running: true,
		started: time.Now(),
	}
	dw.initAdd(root)
	numberOfWatches.Add(int64(len(dw.stream.Paths))) // Close subtracts this.
	require.NoError(t, dw.stream.Start())
	defer dw.Close()

	want := writeFiles(t, root, "file", 1000)
	go dw.loop(dw.buffer(dw.stream.Events))

	seen := map[string]bool{}
	overflowed := false
	deadline := time.After(10 * time.Second)
	for !overflowed || len(seen) < len(want) {
		select {
		case e := <-dw.events:
			if filepath.Dir(e.Path()) == root {
				seen[e.Path()] = true
			}
		case err := <-dw.errors:
			require.ErrorIs(t, err, fsnotify.ErrEventOverflow)
			overflowed = true
		case <-deadline:
			t.Fatalf("saw %d of %d files, overflow reported: %v", len(seen), len(want), overflowed)
		}
	}
}

// TestBlockedConsumerLosesNoEvents verifies, against real FSEvents, that every
// file written while the consumer is blocked still arrives.
//
// The watcher is built with NoDefer (aggressive delivery) and the events
// channel is held unread while many files are written. A watcher that stalls
// the FSEvents callback here makes FSEvents drop events and send
// MustScanSubDirs.
func TestBlockedConsumerLosesNoEvents(t *testing.T) {
	root := tempdir.NewTempDirFixture(t).Path()
	dw := &darwinNotify{
		ignore: EmptyMatcher{},
		logger: logger.NewTestLogger(bytes.NewBuffer(nil)),
		stream: &fsevents.EventStream{
			Latency: 0,
			Flags:   fsevents.FileEvents | fsevents.NoDefer,
			EventID: fsevents.LatestEventID(),
		},
		events: make(chan FileEvent),
		errors: make(chan error),
		stop:   make(chan struct{}),
	}
	dw.initAdd(root)
	require.NoError(t, dw.Start())
	defer dw.Close()

	want := writeFiles(t, root, "file", 1000)
	seen := map[string]bool{}
	deadline := time.After(10 * time.Second)
	for len(seen) < len(want) {
		select {
		case e := <-dw.events:
			if filepath.Dir(e.Path()) == root {
				seen[e.Path()] = true
			}
		case <-dw.errors:
		case <-deadline:
			t.Fatalf("saw %d of %d files", len(seen), len(want))
		}
	}
}

func TestRescanSendsOnlyChangedFiles(t *testing.T) {
	root := tempdir.NewTempDirFixture(t).Path()
	writeFiles(t, root, "old", 10)
	f := newFakeStream(t, EmptyMatcher{}, root)

	want := writeFiles(t, root, "new", 10)
	f.flag(root)
	require.ElementsMatch(t, want, f.untilOverflow())
}

// cp -p, tar and rsync -t write new contents under an old mtime.
func TestRescanSendsChangedFileWithOldMtime(t *testing.T) {
	root := tempdir.NewTempDirFixture(t).Path()
	f := newFakeStream(t, EmptyMatcher{}, root)

	want := writeFiles(t, root, "a", 1)
	lastYear := time.Now().AddDate(-1, 0, 0)
	require.NoError(t, os.Chtimes(want[0], lastYear, lastYear))
	f.flag(root)
	require.Equal(t, want, f.untilOverflow())
}

// Sending a file again can trigger a needless rebuild. But if the file changed
// again, we must send it, or we lose the change.
func TestRescanSendsFileAgainOnlyIfChanged(t *testing.T) {
	root := tempdir.NewTempDirFixture(t).Path()
	f := newFakeStream(t, EmptyMatcher{}, root)

	untouched := writeFiles(t, root, "untouched", 1)[0]
	rewritten := writeFiles(t, root, "rewritten", 1)[0]
	f.batch(modified(untouched), modified(rewritten))
	require.Equal(t, []string{untouched, rewritten}, f.next(2))

	require.NoError(t, os.WriteFile(rewritten, []byte("y"), 0644))
	f.flag(root)
	require.Equal(t, []string{rewritten}, f.untilOverflow())
}

func TestRescanCoversEveryWatchedPath(t *testing.T) {
	top := tempdir.NewTempDirFixture(t).Path()
	a, b := filepath.Join(top, "a"), filepath.Join(top, "b")
	require.NoError(t, os.Mkdir(a, 0755))
	require.NoError(t, os.Mkdir(b, 0755))
	f := newFakeStream(t, EmptyMatcher{}, a, b)

	want := append(writeFiles(t, a, "f", 2), writeFiles(t, b, "f", 2)...)
	f.batch(dropped(a), dropped(b))
	require.ElementsMatch(t, want, f.untilOverflow())
}

// FSEvents may flag something inside the watched path, or a parent.
func TestDropFlagLocation(t *testing.T) {
	for _, tc := range []struct{ name, watch, flag string }{
		{"subdir of watched dir", "watched", "watched/sub"},
		{"parent of watched dir", "watched", "."},
		{"watched file", "watched/sub/f0.txt", "watched/sub/f0.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			top := tempdir.NewTempDirFixture(t).Path()
			sub := filepath.Join(top, "watched", "sub")
			unwatched := filepath.Join(top, "unwatched")
			require.NoError(t, os.MkdirAll(sub, 0755))
			require.NoError(t, os.MkdirAll(unwatched, 0755))
			f := newFakeStream(t, EmptyMatcher{}, filepath.Join(top, tc.watch))

			want := writeFiles(t, sub, "f", 1)
			writeFiles(t, unwatched, "f", 1)
			f.flag(filepath.Join(top, tc.flag))
			require.Equal(t, want, f.untilOverflow())
		})
	}
}

// FSEvents follows a symlink to a watched dir, and reports the real paths.
func TestRescanFollowsSymlinkToWatchedDir(t *testing.T) {
	top := tempdir.NewTempDirFixture(t).Path()
	real, link := filepath.Join(top, "real"), filepath.Join(top, "link")
	require.NoError(t, os.Mkdir(real, 0755))
	require.NoError(t, os.Symlink(real, link))
	f := newFakeStream(t, EmptyMatcher{}, link)

	want := writeFiles(t, real, "f", 1)
	f.flag(real)
	require.Equal(t, want, f.untilOverflow())
}

func TestRescanSkipsIgnoredPaths(t *testing.T) {
	root := tempdir.NewTempDirFixture(t).Path()
	ignored := filepath.Join(root, "ignored")
	f := newFakeStream(t, prefixMatcher(ignored), root)

	keep := writeFiles(t, root, "keep", 1)
	require.NoError(t, os.MkdirAll(filepath.Join(ignored, "sub"), 0755))
	writeFiles(t, ignored, "a", 1)
	writeFiles(t, filepath.Join(ignored, "sub"), "b", 1)
	writeFiles(t, root, "ignored", 1) // root/ignored0.txt: matched as a file, not a dir

	f.flag(root)
	require.Equal(t, keep, f.untilOverflow())
}

func TestDroppedEventsUnderIgnoredDirAreNotReported(t *testing.T) {
	root := tempdir.NewTempDirFixture(t).Path()
	ignored := filepath.Join(root, "ignored")
	require.NoError(t, os.MkdirAll(ignored, 0755))
	f := newFakeStream(t, prefixMatcher(ignored), root)

	writeFiles(t, ignored, "a", 3)
	f.flag(ignored)
	// Batches are handled in order, so if this arrives first, the flagged batch
	// produced no event and no error. It isn't on disk, so no rescan finds it.
	marker := filepath.Join(root, "marker")
	f.batch(modified(marker))
	require.Equal(t, []string{marker}, f.next(1))
}

// A rescan can't find deleted files, so the overflow must still be reported,
// and the watcher must keep working.
func TestWatchedDirDeletedDuringDrop(t *testing.T) {
	root := filepath.Join(tempdir.NewTempDirFixture(t).Path(), "root")
	require.NoError(t, os.Mkdir(root, 0755))
	writeFiles(t, root, "f", 3)
	f := newFakeStream(t, EmptyMatcher{}, root)

	require.NoError(t, os.RemoveAll(root))
	f.flag(root)
	require.Empty(t, f.untilOverflow())

	require.NoError(t, os.Mkdir(root, 0755))
	recreated := writeFiles(t, root, "g", 1)
	f.batch(modified(recreated[0]))
	require.Equal(t, recreated, f.next(1))
}

// Close must stop a watcher that is blocked on an unread channel, and close
// Errors, which is how the controller learns that the watcher is done.
func TestCloseWhileBlocked(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files int
	}{
		{"sending an event", 2},
		{"reporting an overflow", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := tempdir.NewTempDirFixture(t).Path()
			f := newFakeStream(t, EmptyMatcher{}, root)
			writeFiles(t, root, "f", tc.files)
			f.flag(root)
			f.next(1)
			// Let the watcher reach its next send. If it hasn't, the test is
			// weaker but still passes.
			time.Sleep(50 * time.Millisecond)

			f.close()
			select {
			case _, ok := <-f.dw.Errors():
				require.False(t, ok, "got an error after Close")
			case <-time.After(5 * time.Second):
				t.Fatal("Errors was not closed")
			}
		})
	}
}

// With nothing to watch, Start does nothing, but Close must still close Errors.
func TestCloseWithNoPaths(t *testing.T) {
	dw, err := newWatcher(nil, EmptyMatcher{}, logger.NewTestLogger(bytes.NewBuffer(nil)))
	require.NoError(t, err)
	require.NoError(t, dw.Start())
	require.NoError(t, dw.Close())
	select {
	case _, ok := <-dw.Errors():
		require.False(t, ok)
	case <-time.After(5 * time.Second):
		t.Fatal("Errors was not closed")
	}
}

// FSEvents drops events if we don't keep up, so a slow consumer must not block
// the stream.
func TestSlowConsumerDoesNotBlockStream(t *testing.T) {
	root := tempdir.NewTempDirFixture(t).Path()
	f := newFakeStream(t, EmptyMatcher{}, root)

	var want []string
	for i := 0; i < 100; i++ {
		want = append(want, filepath.Join(root, fmt.Sprintf("f%d", i)))
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, p := range want {
			f.batch(modified(p))
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a slow consumer blocked the stream")
	}
	require.Equal(t, want, f.next(100))
}

// fakeStream drives a watcher with made-up FSEvents batches, so that tests
// choose exactly which events are dropped.
type fakeStream struct {
	t     *testing.T
	dw    *darwinNotify
	in    chan []fsevents.Event
	close func()
}

func newFakeStream(t *testing.T, ignore PathMatcher, paths ...string) *fakeStream {
	dw, err := newWatcher(paths, ignore, logger.NewTestLogger(bytes.NewBuffer(nil)))
	require.NoError(t, err)
	// Start without the real stream.
	numberOfWatches.Add(int64(len(dw.stream.Paths)))
	dw.started = time.Now()
	dw.running = true
	in := make(chan []fsevents.Event)
	go dw.loop(dw.buffer(in))

	f := &fakeStream{t: t, dw: dw, in: in}
	f.close = sync.OnceFunc(func() { require.NoError(t, dw.Close()) })
	t.Cleanup(f.close)
	return f
}

func modified(path string) fsevents.Event {
	return fsevents.Event{Path: path, Flags: fsevents.ItemModified | fsevents.ItemIsFile}
}

func dropped(path string) fsevents.Event {
	return fsevents.Event{Path: path, Flags: fsevents.MustScanSubDirs | fsevents.UserDropped}
}

func (f *fakeStream) batch(events ...fsevents.Event) {
	f.in <- events
}

func (f *fakeStream) flag(path string) {
	f.batch(dropped(path))
}

// next reads n events, failing on an error or a timeout.
func (f *fakeStream) next(n int) []string {
	f.t.Helper()
	var got []string
	for len(got) < n {
		select {
		case e := <-f.dw.Events():
			got = append(got, e.Path())
		case err := <-f.dw.Errors():
			f.t.Fatalf("unexpected error %v; events so far %v", err, got)
		case <-time.After(5 * time.Second):
			f.t.Fatalf("timed out; events so far %v", got)
		}
	}
	return got
}

// untilOverflow reads events until the overflow error, which the watcher
// sends after its rescan.
func (f *fakeStream) untilOverflow() []string {
	f.t.Helper()
	var got []string
	for {
		select {
		case e := <-f.dw.Events():
			got = append(got, e.Path())
		case err := <-f.dw.Errors():
			require.ErrorIs(f.t, err, fsnotify.ErrEventOverflow)
			return got
		case <-time.After(5 * time.Second):
			f.t.Fatalf("no overflow error; events so far %v", got)
		}
	}
}

func writeFiles(t *testing.T, dir, prefix string, n int) []string {
	t.Helper()
	var paths []string
	for i := 0; i < n; i++ {
		p := filepath.Join(dir, fmt.Sprintf("%s%d.txt", prefix, i))
		require.NoError(t, os.WriteFile(p, []byte("x"), 0644))
		paths = append(paths, p)
	}
	return paths
}

type prefixMatcher string

func (m prefixMatcher) Matches(f string) (bool, error) {
	return strings.HasPrefix(f, string(m)), nil
}
func (m prefixMatcher) MatchesEntireDir(f string) (bool, error) { return m.Matches(f) }
