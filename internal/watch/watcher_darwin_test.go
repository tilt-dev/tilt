//go:build darwin

package watch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fsnotify/fsevents"
	"github.com/fsnotify/fsnotify"
	"github.com/stretchr/testify/require"

	"github.com/tilt-dev/tilt/internal/testutils/tempdir"
	"github.com/tilt-dev/tilt/pkg/logger"
)

// TestMustScanSubDirs verifies that when the kernel sends an FSEvents overflow
// (MustScanSubDirs), it is surfaced as a FileEvent with Overflow() == true.
//
// To trigger the overflow, we build the watcher with NoDefer (aggressive
// delivery) and hold the events channel unread while hammering the watched
// directory with concurrent writes. The blocked consumer causes the FSEvents
// callback to stall, which saturates the kernel's delivery path and eventually
// causes it to drop events and send MustScanSubDirs.
func TestMustScanSubDirs(t *testing.T) {
	td := tempdir.NewTempDirFixture(t)
	root := td.Path()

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

	// Hammer the watched directory with concurrent writes without reading from
	// dw.events, which will eventually cause the kernel to send MustScanSubDirs.
	const numFiles = 1000
	paths := make([]string, numFiles)
	for i := range paths {
		p := filepath.Join(root, fmt.Sprintf("file%d.txt", i))
		require.NoError(t, os.WriteFile(p, []byte("init"), 0644))
		paths[i] = p
	}

	// Now drain dw.events, looking for the overflow event.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		select {
		case event := <-dw.events:
			fmt.Printf("got event: %s\n", event.Path())
			continue
		case err := <-dw.errors:
			if errors.Is(err, fsnotify.ErrEventOverflow) {
				// Success!
				return
			}
			t.Fatal(err)
		case <-ctx.Done():
			t.Fatal("kernel did not send MustScanSubDirs within timeout")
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
