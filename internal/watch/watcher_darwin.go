package watch

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/pkg/errors"

	"github.com/tilt-dev/fsnotify"
	"github.com/tilt-dev/tilt/pkg/logger"

	"github.com/fsnotify/fsevents"
)

// Limits the memory used by darwinNotify.sent.
const maxSent = 50000

// A file watcher optimized for Darwin.
// Uses FSEvents to avoid the terrible perf characteristics of kqueue.
type darwinNotify struct {
	stream *fsevents.EventStream
	events chan FileEvent
	errors chan error
	stop   chan struct{}

	// Whether loop() was started.
	running bool

	pathsWereWatching map[string]interface{}
	ignore            PathMatcher
	logger            logger.Logger

	// When the watcher started, and when it last sent each path. Used to find
	// changes that we haven't sent.
	started time.Time
	sent    map[string]time.Time
}

// Reads from the stream into an unbounded buffer. FSEvents drops events if we
// don't keep up, so a slow consumer or a rescan must not block the stream.
func (d *darwinNotify) buffer(in <-chan []fsevents.Event) <-chan []fsevents.Event {
	out := make(chan []fsevents.Event)
	go func() {
		var pending [][]fsevents.Event
		for {
			var send chan<- []fsevents.Event
			var next []fsevents.Event
			if len(pending) > 0 {
				send, next = out, pending[0]
			}
			select {
			case <-d.stop:
				return
			case batch := <-in:
				pending = append(pending, batch)
			case send <- next:
				pending[0] = nil
				pending = pending[1:]
			}
		}
	}()
	return out
}

func (d *darwinNotify) loop(batches <-chan []fsevents.Event) {
	// Close() leaves this to us, because closing the channel while we're
	// sending an error would panic.
	defer close(d.errors)

	for {
		select {
		case <-d.stop:
			return
		case events := <-batches:
			overflow := false
			for _, e := range events {
				e.Path = filepath.Join("/", e.Path)

				// FSEvents dropped some events under this path.
				if e.Flags&fsevents.MustScanSubDirs != 0 {
					overflow = overflow || !d.shouldSkipDir(e.Path)
					continue
				}

				_, isPathWereWatching := d.pathsWereWatching[e.Path]
				isDir := e.Flags&fsevents.ItemIsDir == fsevents.ItemIsDir
				if isDir && isPathWereWatching {
					// For consistency with Linux and Windows, don't fire any events
					// for directories that we're watching -- only their contents.
					continue
				}

				// On MacOS, modifying a directory entry fires Created | InodeMetaMod
				// Ignore these events, mod time modifications shouldnt trigger copies.
				if isDir && (e.Flags&fsevents.ItemInodeMetaMod) == fsevents.ItemInodeMetaMod {
					continue
				}

				if !d.shouldNotify(e.Path) {
					continue
				}

				if !d.send(e.Path) {
					return
				}
			}

			if overflow && !d.handleOverflow() {
				return
			}
		}
	}
}

// Returns false if the watcher was closed.
func (d *darwinNotify) send(path string) bool {
	// Read the clock first, so that a change made while we're sending counts
	// as a new change.
	now := time.Now()
	select {
	case d.events <- NewFileEvent(path):
	case <-d.stop:
		return false
	}

	if d.sent == nil || len(d.sent) >= maxSent {
		// Forgetting what we sent is safe: a rescan may send it again.
		d.sent = make(map[string]time.Time)
	}
	d.sent[path] = now
	return true
}

// FSEvents doesn't say which events it dropped, so look through every watched
// path for changes that we haven't sent. Sending unchanged files too would be
// simpler, but it makes live updates fall back to full rebuilds.
//
// We can't find deleted files this way, or the files in a directory that was
// moved here, so report the overflow as well.
//
// Returns false if the watcher was closed.
func (d *darwinNotify) handleOverflow() bool {
	for _, root := range d.stream.Paths {
		// FSEvents reports real paths, and WalkDir doesn't follow a symlink.
		if realRoot, err := filepath.EvalSymlinks(root); err == nil {
			root = realRoot
		}

		closed := false
		_ = filepath.WalkDir(root, func(path string, info fs.DirEntry, err error) error {
			if err != nil {
				if !os.IsNotExist(err) {
					d.logger.Infof("Error rescanning path %q: %v", path, err)
				}
				return nil
			}

			if info.IsDir() {
				if path != root && d.shouldSkipDir(path) {
					return filepath.SkipDir
				}
				return nil
			}

			changed, ok := changeTime(info)
			if !ok || changed.Before(d.started) || !changed.After(d.sent[path]) || !d.shouldNotify(path) {
				return nil
			}

			if !d.send(path) {
				closed = true
				return filepath.SkipAll
			}
			return nil
		})
		if closed {
			return false
		}
	}

	select {
	case d.errors <- fsnotify.ErrEventOverflow:
		return true
	case <-d.stop:
		return false
	}
}

// Uses ctime, because tools like tar and cp -p set mtime to an old time.
// Returns false if we can't read it, usually because the file was deleted.
func changeTime(info fs.DirEntry) (time.Time, bool) {
	fi, err := info.Info()
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(fi.Sys().(*syscall.Stat_t).Ctimespec.Unix()), true
}

func (d *darwinNotify) shouldNotify(path string) bool {
	ignore, err := d.ignore.Matches(path)
	if err != nil {
		d.logger.Infof("Error matching path %q: %v", path, err)
		return true
	}
	return !ignore
}

func (d *darwinNotify) shouldSkipDir(path string) bool {
	skip, err := d.ignore.MatchesEntireDir(path)
	if err != nil {
		d.logger.Infof("Error matching path %q: %v", path, err)
		return false
	}
	return skip
}

// Add a path to be watched. Should only be called during initialization.
func (d *darwinNotify) initAdd(name string) {
	d.stream.Paths = append(d.stream.Paths, name)

	if d.pathsWereWatching == nil {
		d.pathsWereWatching = make(map[string]interface{})
	}
	d.pathsWereWatching[name] = struct{}{}
}

func (d *darwinNotify) Start() error {
	if len(d.stream.Paths) == 0 {
		return nil
	}

	numberOfWatches.Add(int64(len(d.stream.Paths)))

	d.started = time.Now()
	if err := d.stream.Start(); err != nil {
		return err
	}

	d.running = true
	go d.loop(d.buffer(d.stream.Events))

	return nil
}

func (d *darwinNotify) Close() error {
	numberOfWatches.Add(int64(-len(d.stream.Paths)))

	d.stream.Stop()
	close(d.stop)
	if !d.running {
		// Usually loop() closes this.
		close(d.errors)
	}

	return nil
}

func (d *darwinNotify) Events() chan FileEvent {
	return d.events
}

func (d *darwinNotify) Errors() chan error {
	return d.errors
}

func newWatcher(paths []string, ignore PathMatcher, l logger.Logger) (*darwinNotify, error) {
	dw := &darwinNotify{
		ignore: ignore,
		logger: l,
		stream: &fsevents.EventStream{
			Latency: 1 * time.Millisecond,
			Flags:   fsevents.FileEvents,
			// NOTE(dmiller): this corresponds to the `sinceWhen` parameter in FSEventStreamCreate
			// https://developer.apple.com/documentation/coreservices/1443980-fseventstreamcreate
			EventID: fsevents.LatestEventID(),
		},
		events: make(chan FileEvent),
		errors: make(chan error),
		stop:   make(chan struct{}),
	}

	paths = dedupePathsForRecursiveWatcher(paths)
	for _, path := range paths {
		path, err := filepath.Abs(path)
		if err != nil {
			return nil, errors.Wrap(err, "newWatcher")
		}
		dw.initAdd(path)
	}

	return dw, nil
}

var _ Notify = &darwinNotify{}
