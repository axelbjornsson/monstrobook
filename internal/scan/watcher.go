package scan

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"

	"monstrobook/internal/cronspec"
	"monstrobook/internal/db"
	"monstrobook/internal/events"
	"monstrobook/internal/ids"
)

// Timing of the watcher (Watcher.js:20,67,259,233). Tests shorten these.
var (
	watcherPendingDelay  = 10 * time.Second // quiet period after the last event before a batch is scanned
	watcherFilePoll      = 3 * time.Second  // poll interval of a file that is still being written
	watcherRenameTimeout = 2 * time.Second  // rename detection delay on fsnotify events before queuing
)

const watcherMaxPolls = 200 // 600 s with the default poll

// fileUpdate is one changed path, as the watcher queues it.
type fileUpdate struct {
	path, relPath, folderID, libraryID string
}

type watchedFolder struct{ id, path string }

type watchedLibrary struct {
	id, name string
	folders  []watchedFolder
}

// batch is the queued updates of one quiet period with their task.
type batch struct {
	updates []fileUpdate
	task    events.Task
}

// libPending holds the debounced updates and task for a single library.
type libPending struct {
	pending    []fileUpdate
	pendingSet map[string]struct{} // O(1) dedup for pending
	being      map[string]bool     // files still being written
	timer      *time.Timer
	seq        uint64
	task       *events.Task
}

type fsTimerKey struct {
	libraryID, path string
}

type fsTimerEntry struct {
	timer *time.Timer
	seq   uint64
}

// watcher debounces file events into batches and scans them one at a time.
type watcher struct {
	s   *Scanner
	ctx context.Context

	mu       sync.Mutex // guards the fields below
	libs     map[string]watchedLibrary
	byLib    map[string]*libPending
	fsTimers map[fsTimerKey]fsTimerEntry // fsnotify events waiting out watcherRenameTimeout
	fsSeq    uint64

	queue   chan struct{} // wakes the worker; the batches wait in waiting
	waiting []batch
}

func (s *Scanner) newWatcher(ctx context.Context) *watcher {
	return &watcher{
		s:        s,
		ctx:      ctx,
		libs:     map[string]watchedLibrary{},
		byLib:    map[string]*libPending{},
		fsTimers: map[fsTimerKey]fsTimerEntry{},
		queue:    make(chan struct{}, 1),
	}
}

// afterFunc schedules fn after d, tracked in s.wg so Scanner.Close waits for
// any in-flight callback. Returns nil when the scanner is closed.
func (w *watcher) afterFunc(d time.Duration, fn func()) *time.Timer {
	if !w.s.addTask() {
		return nil
	}
	return time.AfterFunc(d, func() {
		defer w.s.wg.Done()
		if w.ctx.Err() != nil {
			return
		}
		fn()
	})
}

func (w *watcher) stopTimer(t *time.Timer) {
	if t != nil && t.Stop() {
		w.s.wg.Done()
	}
}

// scheduleFS holds a filesystem event for watcherRenameTimeout before queuing
// it, matching upstream Watcher.js renameDetection/renameTimeout so short-lived
// or paired events (such as hard-delete or rename) do not emit task_started
// immediately. Direct POST /api/watcher/update calls bypass this via onFile.
func (w *watcher) scheduleFS(libraryID, path, kind string) {
	if watcherRenameTimeout <= 0 {
		w.onFile(libraryID, path, kind)
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ctx.Err() != nil {
		return
	}
	key := fsTimerKey{libraryID: libraryID, path: path}
	if prev, ok := w.fsTimers[key]; ok {
		w.stopTimer(prev.timer)
		delete(w.fsTimers, key)
	}
	w.fsSeq++
	seq := w.fsSeq
	timer := w.afterFunc(watcherRenameTimeout, func() {
		w.mu.Lock()
		entry, ok := w.fsTimers[key]
		stale := !ok || entry.seq != seq || w.ctx.Err() != nil
		if !stale {
			delete(w.fsTimers, key)
		}
		w.mu.Unlock()
		if !stale {
			w.onFile(libraryID, path, kind)
		}
	})
	if timer != nil {
		w.fsTimers[key] = fsTimerEntry{timer: timer, seq: seq}
	}
}

// onFile queues a changed path of the library; kind is "added", "deleted" or
// "renamed". Paths outside the library's folders and ignored names are dropped.
func (w *watcher) onFile(libraryID, path, kind string) {
	slog.Debug("watcher: file event", "kind", kind, "path", path)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ctx.Err() != nil {
		return
	}
	if !w.addUpdate(libraryID, path) {
		return
	}
	lp := w.byLib[libraryID]
	if kind == "added" && lp != nil && !lp.being[path] && w.s.addTask() {
		lp.being[path] = true
		go func() {
			defer w.s.wg.Done()
			w.waitForFile(libraryID, path)
		}()
	}
}

// waitForFile polls the mtime until it stops changing.
func (w *watcher) waitForFile(libraryID, path string) {
	var last int64
	for loop := 0; ; loop++ {
		if loop >= watcherMaxPolls {
			w.mu.Lock()
			if lp := w.byLib[libraryID]; lp != nil {
				lp.pending = slices.DeleteFunc(lp.pending, func(u fileUpdate) bool { return u.path == path })
				delete(lp.being, path)
			}
			w.mu.Unlock()
			slog.Warn("watcher: waiting for file timed out", "path", path)
			return
		}
		var mtime int64
		if info, err := os.Stat(path); err == nil {
			mtime = info.ModTime().UnixMilli()
		}
		if mtime == last {
			w.mu.Lock()
			if lp := w.byLib[libraryID]; lp != nil {
				delete(lp.being, path)
			}
			w.mu.Unlock()
			return
		}
		poll := time.NewTimer(watcherFilePoll)
		select {
		case <-w.ctx.Done():
			poll.Stop()
			return
		case <-poll.C:
		}
		last = mtime
	}
}

// addUpdate queues the path; the caller holds mu.
func (w *watcher) addUpdate(libraryID, path string) bool {
	lib, ok := w.libs[libraryID]
	if !ok {
		return false
	}
	lp := w.byLib[libraryID]
	if lp != nil {
		if _, dup := lp.pendingSet[path]; dup {
			return false
		}
	}
	for _, f := range lib.folders {
		if path != f.path && !strings.HasPrefix(path, strings.TrimSuffix(f.path, "/")+"/") {
			continue
		}
		rel := strings.Replace(path, f.path, "", 1)
		if ignoredPath(strings.TrimPrefix(rel, "/")) {
			return false
		}
		if lp == nil {
			lp = &libPending{
				pendingSet: map[string]struct{}{},
				being:      map[string]bool{},
			}
			w.byLib[libraryID] = lp
		}
		w.stopTimer(lp.timer)
		lp.seq++
		seq := lp.seq
		timer := w.afterFunc(watcherPendingDelay, func() { w.fire(libraryID, seq) })
		if timer == nil {
			lp.timer = nil
			return false
		}
		lp.timer = timer
		if lp.task == nil {
			task := newWatcherTask(lib.id, lib.name)
			lp.task = &task
			w.s.emit.TaskStarted(task)
		}
		lp.pending = append(lp.pending, fileUpdate{path: path, relPath: rel, folderID: f.id, libraryID: libraryID})
		lp.pendingSet[path] = struct{}{}
		return true
	}
	return false
}

func newWatcherTask(libraryID, name string) events.Task {
	t := events.NewTask(ids.Must(), "watcher-scan", scanTaskData{LibraryID: libraryID, LibraryName: name}).
		Titled(fmt.Sprintf("Scanning file changes in %q", name), "MessageTaskScanningFileChanges", []string{name})
	t.ShowSuccess = true
	return t
}

// fire hands the pending updates of libraryID to the worker once no file is in flight.
func (w *watcher) fire(libraryID string, seq uint64) {
	w.mu.Lock()
	if w.ctx.Err() != nil {
		w.mu.Unlock()
		return
	}
	lp := w.byLib[libraryID]
	if lp == nil || lp.seq != seq {
		w.mu.Unlock()
		return
	}
	lp.timer = nil
	for _, u := range lp.pending {
		if lp.being[u.path] {
			lp.seq++
			nextSeq := lp.seq
			lp.timer = w.afterFunc(watcherPendingDelay, func() { w.fire(libraryID, nextSeq) })
			w.mu.Unlock()
			return
		}
	}
	updates, task := lp.pending, lp.task
	delete(w.byLib, libraryID)
	if task != nil && len(updates) > 0 {
		w.waiting = append(w.waiting, batch{updates, *task})
		w.mu.Unlock()
		select {
		case w.queue <- struct{}{}:
		default:
		}
		return
	}
	w.mu.Unlock()
	if task != nil {
		w.s.emit.TaskFinished(task.Described("No files to scan", "MessageTaskNoFilesToScan").Finished())
	}
}

// work scans the queued batches one at a time, in the order they were queued.
func (w *watcher) work() {
	defer func() {
		w.mu.Lock()
		var pendingTasks []events.Task
		for _, lp := range w.byLib {
			w.stopTimer(lp.timer)
			lp.timer = nil
			if lp.task != nil {
				pendingTasks = append(pendingTasks, *lp.task)
			}
		}
		clear(w.byLib)
		for _, entry := range w.fsTimers {
			w.stopTimer(entry.timer)
		}
		clear(w.fsTimers)
		rem := w.waiting
		w.waiting = nil
		w.mu.Unlock()
		for _, pt := range pendingTasks {
			w.s.emit.TaskFinished(pt.Described("Task canceled by user", "MessageTaskCanceledByUser").Finished())
		}
		for _, b := range rem {
			w.s.emit.TaskFinished(b.task.Described("Task canceled by user", "MessageTaskCanceledByUser").Finished())
		}
	}()
	for {
		select {
		case <-w.ctx.Done():
			return
		case <-w.queue:
		}
		for {
			if w.ctx.Err() != nil {
				return
			}
			w.mu.Lock()
			if len(w.waiting) == 0 {
				w.mu.Unlock()
				break
			}
			next := w.waiting[0]
			w.waiting = w.waiting[1:]
			w.mu.Unlock()
			w.s.scanBatch(w.ctx, next)
		}
	}
}

// scanBatch rescans the folders one batch touched, one library folder at a
// time (LibraryScanner.scanFilesChanged), and finishes the batch's task.
func (s *Scanner) scanBatch(ctx context.Context, b batch) {
	var order []string
	byFolder := map[string][]fileUpdate{}
	for _, u := range b.updates {
		if _, ok := byFolder[u.folderID]; !ok {
			order = append(order, u.folderID)
		}
		byFolder[u.folderID] = append(byFolder[u.folderID], u)
	}
	var res scanResults
	var removedCount int
	for _, folderID := range order {
		updates := byFolder[folderID]
		libraryID := updates[0].libraryID
		runCtx, end, err := s.beginWait(ctx, libraryID)
		if err != nil {
			break // the watcher stopped
		}
		rels := make([]string, len(updates))
		for i, u := range updates {
			rels[i] = u.relPath
		}
		changes, err := s.scanFolderUpdates(runCtx, libraryID, folderID, rels)
		end()
		if err != nil {
			slog.Error("scanning file updates failed", "library", libraryID, "folder", folderID, "updates", len(updates), "error", err)
			continue
		}
		changed := false
		for _, c := range changes {
			switch c {
			case added:
				res.Added++
			case updated:
				res.Updated++
			case removed:
				removedCount++
			default:
				continue
			}
			changed = true
		}
		if changed {
			s.filters.Invalidate(libraryID)
		}
	}
	res.Removed = &removedCount
	res.Text, res.Elapsed = changesText(res.Added, res.Updated, removedCount), time.Now().UnixMilli()-b.task.StartedAt
	s.emit.TaskFinished(withResults(b.task, res).Finished())
}

// UpdateWatchedPath queues one watcher notification (kind "add", "unlink" or
// "rename", as POST /api/watcher/update validates it). A path outside the
// library's watched folders is dropped.
func (s *Scanner) UpdateWatchedPath(libraryID, watchedPath, kind string) {
	s.mu.Lock()
	w := s.watch
	s.mu.Unlock()
	if w != nil {
		w.onFile(libraryID, filepath.ToSlash(filepath.Clean(watchedPath)), map[string]string{"add": "added", "unlink": "deleted", "rename": "renamed"}[kind])
	}
}

// UpdateWatchedPathRename queues removal of oldPath alongside the rename of
// watchedPath. Paths outside the library's watched folders are dropped.
func (s *Scanner) UpdateWatchedPathRename(libraryID, watchedPath, oldPath string) {
	s.mu.Lock()
	w := s.watch
	s.mu.Unlock()
	if w == nil {
		return
	}
	if oldPath != "" {
		w.onFile(libraryID, filepath.ToSlash(filepath.Clean(oldPath)), "deleted")
	}
	w.onFile(libraryID, filepath.ToSlash(filepath.Clean(watchedPath)), "renamed")
}

// IgnoreDir suppresses fsnotify watcher events for dir and its descendants
// until the returned closure is called. Nested calls are reference-counted,
// and the returned closure is idempotent.
func (s *Scanner) IgnoreDir(dir string) func() {
	if dir == "" {
		return func() {}
	}
	clean := filepath.Clean(dir)
	s.ignoreMu.Lock()
	if s.ignoredDirs == nil {
		s.ignoredDirs = map[string]int{}
	}
	s.ignoredDirs[clean]++
	s.ignoreMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			s.ignoreMu.Lock()
			defer s.ignoreMu.Unlock()
			if n := s.ignoredDirs[clean]; n <= 1 {
				delete(s.ignoredDirs, clean)
			} else {
				s.ignoredDirs[clean] = n - 1
			}
		})
	}
}

func (s *Scanner) isDirIgnored(path string) bool {
	clean := filepath.Clean(path)
	s.ignoreMu.Lock()
	defer s.ignoreMu.Unlock()
	for dir := range s.ignoredDirs {
		if clean == dir || strings.HasPrefix(clean, dir+string(filepath.Separator)) || dir == string(filepath.Separator) {
			return true
		}
	}
	return false
}

type libWatcher struct {
	wl         watchedLibrary
	roots      []string
	incomplete bool
	cancel     context.CancelFunc
	done       chan struct{}
}

func (lw *libWatcher) stop() {
	lw.cancel()
	<-lw.done
}

type desiredLib struct {
	wl    watchedLibrary
	roots []string
}

type desiredCron struct {
	name, spec string
}

// Start watches the library folders and runs the cron schedules until Close or
// Refresh. A folder that cannot be watched and a library cron that does not
// parse are logged and skipped.
func (s *Scanner) Start(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	return s.startLocked(ctx, false)
}

func (s *Scanner) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *Scanner) loadDesiredState(ctx context.Context) (desiredWatch map[string]desiredLib, desiredCrons map[string]desiredCron, disableAll bool, disabledLibs map[string]string, err error) {
	var rows []db.Library
	if err := s.db.Select(ctx, &rows, `SELECT * FROM libraries`); err != nil {
		return nil, nil, false, nil, err
	}
	disableAll = s.settings.Server().ScannerDisableWatcher
	desiredWatch = map[string]desiredLib{}
	desiredCrons = map[string]desiredCron{}
	disabledLibs = map[string]string{}
	for _, row := range rows {
		lib := s.libraryOf(row)
		if spec := strings.TrimSpace(lib.cron); spec != "" {
			desiredCrons[lib.id] = desiredCron{name: lib.name, spec: spec}
		}
		if disableAll || lib.disableWatcher {
			if !disableAll {
				disabledLibs[lib.id] = lib.name
			}
			continue
		}
		folders, err := s.folders(ctx, lib.id)
		if err != nil {
			return nil, nil, false, nil, err
		}
		wl := watchedLibrary{id: lib.id, name: lib.name}
		roots := make([]string, 0, len(folders))
		for _, f := range folders {
			root := filepath.Clean(db.Val(f.Path))
			wl.folders = append(wl.folders, watchedFolder{id: f.ID, path: filepath.ToSlash(root)})
			roots = append(roots, root)
		}
		desiredWatch[lib.id] = desiredLib{wl: wl, roots: roots}
	}
	return desiredWatch, desiredCrons, disableAll, disabledLibs, nil
}

func (s *Scanner) startLocked(ctx context.Context, ignoreClosed bool) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		if ignoreClosed {
			return nil
		}
		return errors.New("scan: scanner closed")
	}
	if s.stop != nil {
		s.mu.Unlock()
		return errors.New("scan: already started")
	}
	base := s.baseCtx()
	s.mu.Unlock()

	desiredWatch, desiredCrons, disableAll, disabledLibs, err := s.loadDesiredState(ctx)
	if err != nil {
		return err
	}

	runCtx, cancel := context.WithCancel(base)
	w := s.newWatcher(runCtx)

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		cancel()
		if ignoreClosed {
			return nil
		}
		return errors.New("scan: scanner closed")
	}
	s.wg.Add(1)
	s.stop = cancel
	s.watch = w
	s.mu.Unlock()

	go func() {
		defer s.wg.Done()
		w.work()
	}()

	if disableAll {
		slog.Info("watcher disabled")
	} else {
		for _, name := range disabledLibs {
			slog.Info("watcher disabled", "library", name)
		}
	}
	s.watchDis = disableAll

	if err := s.applyWatchersLocked(w, desiredWatch, true); err != nil {
		for id, lw := range s.libWatchers {
			lw.stop()
			delete(s.libWatchers, id)
		}
		s.mu.Lock()
		stop := s.stop
		s.stop = nil
		s.watch = nil
		s.mu.Unlock()
		if stop != nil {
			stop()
		}
		return err
	}
	s.applyCronsLocked(desiredCrons)
	return nil
}

func (s *Scanner) reconcileLocked(ctx context.Context) error {
	desiredWatch, desiredCrons, disableAll, disabledLibs, err := s.loadDesiredState(ctx)
	if err != nil {
		return err
	}
	if s.isClosed() {
		return nil
	}
	if disableAll && !s.watchDis {
		slog.Info("watcher disabled")
	} else if !disableAll {
		for id, name := range disabledLibs {
			if _, wasWatching := s.libWatchers[id]; wasWatching {
				slog.Info("watcher disabled", "library", name)
			}
		}
	}
	s.watchDis = disableAll

	s.mu.Lock()
	w := s.watch
	s.mu.Unlock()
	if w != nil {
		_ = s.applyWatchersLocked(w, desiredWatch, false)
	}
	s.applyCronsLocked(desiredCrons)
	return nil
}

func (s *Scanner) applyWatchersLocked(w *watcher, desired map[string]desiredLib, isStart bool) error {
	if s.libWatchers == nil {
		s.libWatchers = map[string]*libWatcher{}
	}
	for id, lw := range s.libWatchers {
		want, ok := desired[id]
		if !ok || lw.incomplete || !slices.Equal(lw.wl.folders, want.wl.folders) {
			lw.stop()
			delete(s.libWatchers, id)
		}
	}

	w.mu.Lock()
	for id := range w.libs {
		if _, ok := desired[id]; !ok {
			delete(w.libs, id)
		}
	}
	for id, want := range desired {
		w.libs[id] = want.wl
	}
	w.mu.Unlock()

	for id, want := range desired {
		if lw, ok := s.libWatchers[id]; ok {
			lw.wl = want.wl
			continue
		}
		if s.isClosed() || w.ctx.Err() != nil {
			return nil
		}
		fsw, err := fsnotify.NewWatcher()
		if err != nil {
			if isStart {
				return err
			}
			slog.Error("creating watcher failed", "library", want.wl.name, "error", err)
			continue
		}
		incomplete := false
		for _, root := range want.roots {
			if err := watchDirs(fsw, root, root); err != nil {
				slog.Error("watching folder failed", "folder", root, "error", err)
				incomplete = true
			}
		}
		lwCtx, lwCancel := context.WithCancel(w.ctx)
		lw := &libWatcher{wl: want.wl, roots: want.roots, incomplete: incomplete, cancel: lwCancel, done: make(chan struct{})}
		s.libWatchers[id] = lw
		go func(libID string, roots []string) {
			defer close(lw.done)
			w.loop(lwCtx, fsw, libID, roots)
		}(id, want.roots)
	}
	return nil
}

func (s *Scanner) applyCronsLocked(desired map[string]desiredCron) {
	desiredSpecs := make(map[string]string, len(desired))
	for id, c := range desired {
		desiredSpecs[id] = c.spec
	}
	if maps.Equal(s.cronSpecs, desiredSpecs) && (s.crons != nil || len(desiredSpecs) == 0) {
		return
	}
	if s.crons != nil {
		<-s.crons.Stop().Done()
		s.crons = nil
	}
	s.cronSpecs = desiredSpecs
	if len(desired) == 0 || s.isClosed() {
		return
	}
	crons := cronspec.New()
	base := s.baseCtx()
	for id, c := range desired {
		libID := id
		if _, err := crons.AddFunc(c.spec, func() {
			if base.Err() != nil {
				return
			}
			if !s.addTask() {
				return
			}
			go func() {
				defer s.wg.Done()
				s.scheduled(base, libID)
			}()
		}); err != nil {
			slog.Error("library scan schedule skipped", "library", c.name, "cron", c.spec, "error", err)
		}
	}
	if s.isClosed() {
		return
	}
	crons.Start()
	s.crons = crons
}

func (s *Scanner) scheduled(ctx context.Context, libraryID string) {
	if _, err := s.Scan(ctx, libraryID, false); err != nil {
		slog.Error("scheduled library scan failed", "library", libraryID, "error", err)
	}
}

// Refresh reloads the folders and schedules without starting a scan, updating
// only the watchers and cron schedules that changed.
func (s *Scanner) Refresh(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	started := s.watch != nil
	s.mu.Unlock()
	if !started {
		return s.startLocked(ctx, true)
	}
	return s.reconcileLocked(ctx)
}

// watchDirs watches every directory under from that a scan would not ignore.
func watchDirs(fsw *fsnotify.Watcher, root, from string) error {
	return filepath.WalkDir(from, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			if p == root || !errors.Is(err, os.ErrNotExist) {
				return err
			}
			return nil // vanished child entries are not worth failing for
		}
		if !d.IsDir() {
			return nil
		}
		if rel, _ := filepath.Rel(root, p); p != root && ignoredPath(rel) {
			return filepath.SkipDir
		}
		if _, err := os.Lstat(filepath.Join(p, ".ignore")); err == nil {
			return filepath.SkipDir
		}
		if err := fsw.Add(p); err != nil {
			if p == root || !errors.Is(err, os.ErrNotExist) {
				slog.Warn("[FolderWatcher] watch dir failed", "path", p, "error", err)
			}
		}
		return nil
	})
}

// loop feeds file system events for one library to the watcher until ctx ends.
func (w *watcher) loop(ctx context.Context, fsw *fsnotify.Watcher, libraryID string, roots []string) {
	defer fsw.Close()
	rootOf := func(p string) string {
		for _, root := range roots {
			if p == root || strings.HasPrefix(p, root+string(os.PathSeparator)) {
				return root
			}
		}
		return ""
	}
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-fsw.Events:
			if !ok {
				return
			}
			root := rootOf(ev.Name)
			if root == "" {
				continue
			}
			evPath := filepath.Clean(ev.Name)
			switch {
			case ev.Has(fsnotify.Create):
				// Files inside a directory that appeared before its watch was
				// registered produce no events of their own.
				if info, err := os.Stat(ev.Name); err == nil && info.IsDir() {
					_ = watchDirs(fsw, root, ev.Name) // best effort, like the initial watch
					if w.s.isDirIgnored(evPath) {
						continue
					}
					_ = filepath.WalkDir(ev.Name, func(p string, d os.DirEntry, err error) error {
						if err != nil {
							return nil
						}
						if d.IsDir() {
							if w.s.isDirIgnored(filepath.Clean(p)) {
								return filepath.SkipDir
							}
							return nil
						}
						if !w.s.isDirIgnored(filepath.Clean(p)) {
							w.scheduleFS(libraryID, filepath.ToSlash(p), "added")
						}
						return nil
					})
				} else if !w.s.isDirIgnored(evPath) {
					w.scheduleFS(libraryID, filepath.ToSlash(ev.Name), "added")
				}
			case ev.Has(fsnotify.Remove) || ev.Has(fsnotify.Rename):
				// Writes and chmods are ignored, as upstream does (Watcher.js:64-66).
				if !w.s.isDirIgnored(evPath) {
					w.scheduleFS(libraryID, filepath.ToSlash(ev.Name), "deleted")
				}
			}
		case err, ok := <-fsw.Errors:
			if !ok {
				return
			}
			slog.Error("watcher error", "error", err)
		}
	}
}
