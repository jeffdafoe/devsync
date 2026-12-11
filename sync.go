package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type change struct {
	at      time.Time
	created bool
}

type job struct {
	rel     string
	created bool
}

type logEntry struct {
	Seq  int    `json:"seq"`
	Time string `json:"time"`
	Kind string `json:"kind"` // up, info, warn, error
	Text string `json:"text"`
}

const maxLog = 500

// stableConnect is how long a connection must hold to end an outage. A
// shorter one is the same outage flapping, so it shows no new dialog.
const stableConnect = 60 * time.Second

const outageTitle = "devsync – server not reachable"

// App holds the sync state. Changes move through three stages:
// changes (waiting for the change delay) -> dirty (ready to upload) ->
// inFlight (a worker has it). A file that fails because the connection
// dropped goes back to dirty, so nothing is lost while the server is down.
type App struct {
	cfg   *Config
	match *matcher
	git   *gitModes

	mu       sync.Mutex
	changes  map[string]change
	dirty    map[string]bool // value: created, so a new folder gets a tree sync
	inFlight map[string]bool
	needFull bool
	checking bool
	paused   bool

	state       string // connecting, connected, offline
	reason      string
	retryAt     time.Time
	outageShown bool
	warnOpen    bool // the outage dialog is on screen

	checkDone  int
	checkTotal int
	filesDone  int
	bytesDone  int64
	batchStart time.Time
	batchFiles int
	batchBytes int64
	uploaded   int
	errorCount int
	errorLog   []logEntry
	execFixed  int

	gitIndexChanged bool
	gitIndexAt      time.Time

	// Deletes: removals wait for the change delay, removalsReady wait for a
	// connection, review waits for a click, approved waits for the session.
	removals      map[string]time.Time
	removalsReady map[string]bool
	review        map[string]bool
	reviewDirs    map[string]bool
	reviewSource  string
	approvedFiles []string
	approvedDirs  []string
	staleFiles    []string
	staleDirs     []string
	deleting      bool
	deleteDone    int
	deleteTotal   int
	deleted       int

	log    []logEntry
	logSeq int

	// Local links the watcher skipped, so each is logged only once.
	linksSkipped map[string]bool

	sess *session // the live connection, for the transfer screen
	xfer transferState
	hwnd uintptr // main window, owner of shell dialogs

	wake     chan struct{}
	retryNow chan struct{}
}

func newApp(cfg *Config) *App {
	return &App{
		cfg:      cfg,
		match:    newMatcher(cfg),
		git:      newGitModes(cfg.LocalDir),
		changes:  map[string]change{},
		dirty:    map[string]bool{},
		inFlight: map[string]bool{},
		state:    "connecting",

		removals:      map[string]time.Time{},
		removalsReady: map[string]bool{},
		review:        map[string]bool{},
		reviewDirs:    map[string]bool{},

		linksSkipped: map[string]bool{},

		wake:     make(chan struct{}, 1),
		retryNow: make(chan struct{}, 1),
	}
}

func (a *App) start() {
	events := make(chan fsEvent, 4096)
	overflow := make(chan struct{}, 1)
	a.needFull = a.cfg.SyncOnStart
	if _, err := a.git.reload(); err != nil {
		a.addLog("warn", "Cannot read file modes from git; +x is not set: %v", err)
	} else {
		a.addLog("info", "git index: %d executable files, %d symlinks", a.git.count(), a.git.symlinkCount())
	}
	go watchTree(a.cfg.LocalDir, events, overflow, func(err error) {
		a.addLog("error", "Folder watch failed: %v", err)
	})
	go a.eventLoop(events, overflow)
	go a.debounceLoop()
	go a.connLoop()
}

func (a *App) addLog(kind, format string, args ...any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.addLogLocked(kind, format, args...)
}

func (a *App) addLogLocked(kind, format string, args ...any) {
	a.logSeq++
	a.log = append(a.log, logEntry{
		Seq:  a.logSeq,
		Time: time.Now().Format("15:04:05"),
		Kind: kind,
		Text: fmt.Sprintf(format, args...),
	})
	if len(a.log) > maxLog {
		a.log = a.log[len(a.log)-maxLog:]
	}
	// Errors are kept apart: in a big batch they scroll out of the log.
	if kind == "error" {
		a.errorCount++
		a.errorLog = append(a.errorLog, a.log[len(a.log)-1])
		if len(a.errorLog) > maxLog {
			a.errorLog = a.errorLog[len(a.errorLog)-maxLog:]
		}
	}
}

func (a *App) errorList() []logEntry {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]logEntry(nil), a.errorLog...)
}

func (a *App) clearErrors() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.errorCount = 0
	a.errorLog = nil
}

func (a *App) localPath(rel string) string {
	return filepath.Join(a.cfg.LocalDir, filepath.FromSlash(rel))
}

func (a *App) remotePath(rel string) string {
	return path.Join(a.cfg.RemoteDir, rel)
}

func joinRel(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

func (a *App) eventLoop(events <-chan fsEvent, overflow <-chan struct{}) {
	for {
		select {
		case ev := <-events:
			// .git is excluded from upload, but a new index can change
			// which files are executable.
			if strings.EqualFold(ev.rel, ".git/index") {
				a.mu.Lock()
				a.gitIndexChanged = true
				a.gitIndexAt = time.Now()
				a.mu.Unlock()
				continue
			}
			if a.match.eventExcluded(ev.rel) {
				continue
			}
			if ev.removed {
				if a.cfg.DeleteEnabled {
					a.mu.Lock()
					a.removals[ev.rel] = time.Now()
					a.mu.Unlock()
				}
				continue
			}
			a.mu.Lock()
			c := a.changes[ev.rel]
			c.at = time.Now()
			c.created = c.created || ev.created
			a.changes[ev.rel] = c
			a.mu.Unlock()
		case <-overflow:
			a.mu.Lock()
			a.needFull = true
			a.addLogLocked("warn", "Too many changes at once; a full sync will run")
			a.mu.Unlock()
			signal(a.wake)
		}
	}
}

// debounceLoop waits until a path has been quiet for the change delay. IDE
// safe-write temp files are usually gone by then and are skipped.
func (a *App) debounceLoop() {
	delay := time.Duration(a.cfg.ChangeDelayMs) * time.Millisecond
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for range ticker.C {
		now := time.Now()
		var ripe []job
		a.mu.Lock()
		// One git command can write the index several times.
		if a.gitIndexChanged && now.Sub(a.gitIndexAt) >= time.Second {
			a.gitIndexChanged = false
			go a.reloadGitModes()
		}
		for rel, c := range a.changes {
			if now.Sub(c.at) >= delay {
				delete(a.changes, rel)
				ripe = append(ripe, job{rel: rel, created: c.created})
			}
		}
		ripeRemovals := a.ripeRemovalsLocked(now, delay)
		a.mu.Unlock()

		// A safe-write or a quick rename back brings the path back; only
		// paths still gone are deleted.
		var gone []string
		for _, rel := range ripeRemovals {
			if localMissing(a.localPath(rel)) {
				gone = append(gone, rel)
			}
		}
		if len(gone) > 0 {
			a.requeueRemovals(gone)
			signal(a.wake)
		}
		if len(ripe) == 0 {
			continue
		}

		var ready []job
		for _, j := range ripe {
			// Lstat, not Stat: a link to a folder must not read as a folder.
			// processOne skips links.
			fi, err := os.Lstat(a.localPath(j.rel))
			if err != nil {
				continue
			}
			// A folder "modified" event only means its contents changed;
			// the files inside get their own events.
			if fi.IsDir() && !j.created {
				continue
			}
			ready = append(ready, j)
		}
		if len(ready) == 0 {
			continue
		}
		a.mu.Lock()
		for _, j := range ready {
			a.dirty[j.rel] = a.dirty[j.rel] || j.created
		}
		a.mu.Unlock()
		signal(a.wake)
	}
}

// reloadGitModes reads the git index again. Files that became executable
// (for example after "git update-index --chmod=+x") are queued, so the
// upload sets +x on the server.
func (a *App) reloadGitModes() {
	added, err := a.git.reload()
	if err != nil {
		a.addLog("warn", "Cannot read file modes from git: %v", err)
		return
	}
	var queue []string
	for _, rel := range added {
		if a.match.excluded(rel, false) {
			continue
		}
		if _, err := os.Stat(a.localPath(rel)); err != nil {
			continue
		}
		queue = append(queue, rel)
	}
	if len(queue) == 0 {
		return
	}
	a.mu.Lock()
	for _, rel := range queue {
		a.dirty[rel] = a.dirty[rel] || false
	}
	a.addLogLocked("info", "git index: %d files became executable", len(queue))
	a.mu.Unlock()
	signal(a.wake)
}

func (a *App) connLoop() {
	backoff := time.Second
	for {
		a.mu.Lock()
		a.state = "connecting"
		a.mu.Unlock()

		s, err := dial(a.cfg)
		if err != nil {
			a.connectFailed(err, backoff)
			select {
			case <-time.After(backoff):
			case <-a.retryNow:
			}
			backoff *= 2
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
			continue
		}
		backoff = time.Second
		a.connected()
		go a.endOutageAfter(s)
		go s.keepalive(time.Duration(a.cfg.KeepaliveSeconds)*time.Second, time.Duration(a.cfg.KeepaliveTimeoutSeconds)*time.Second)
		a.mu.Lock()
		a.sess = s
		a.mu.Unlock()
		a.runSession(s)
		a.mu.Lock()
		a.sess = nil
		a.mu.Unlock()
		a.addLog("warn", "Connection lost: %v", s.failReason())
	}
}

// connectFailed shows one dialog per outage, and never a second while one is
// on screen. A drop that reconnects on the first try (a short network blip)
// shows no dialog. The outage ends only after a connection holds for
// stableConnect (see endOutageAfter).
func (a *App) connectFailed(err error, wait time.Duration) {
	a.mu.Lock()
	a.state = "offline"
	a.reason = err.Error()
	a.retryAt = time.Now().Add(wait)
	a.addLogLocked("warn", "Cannot connect: %v", err)
	show := !a.outageShown && !a.warnOpen
	a.outageShown = true
	if show {
		a.warnOpen = true
	}
	pending := len(a.dirty) + len(a.changes)
	a.mu.Unlock()

	if show {
		text := fmt.Sprintf("Cannot reach %s.\n\n%v\n\n", a.cfg.Host, err)
		if pending > 0 {
			text += fmt.Sprintf("%d changes are waiting. ", pending)
		}
		text += "Changes are kept and upload when the server is back.\n\nThis message does not show again until the connection has been back for a minute."
		go func() {
			showWarning(outageTitle, text)
			a.mu.Lock()
			a.warnOpen = false
			a.mu.Unlock()
		}()
	}
}

func (a *App) connected() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.state = "connected"
	a.reason = ""
	a.addLogLocked("info", "Connected to %s", a.cfg.Host)
	if a.outageShown {
		a.addLogLocked("info", "Server is back; %d changes waiting", len(a.dirty)+len(a.changes))
	}
}

// endOutageAfter ends the outage once s has held for stableConnect, and
// closes the dialog if it is still on screen.
func (a *App) endOutageAfter(s *session) {
	select {
	case <-s.dead:
		return
	case <-time.After(stableConnect):
	}
	a.mu.Lock()
	if !a.outageShown {
		a.mu.Unlock()
		return
	}
	a.outageShown = false
	open := a.warnOpen
	a.addLogLocked("info", "Connection held for %s; outage over", stableConnect)
	a.mu.Unlock()
	if open {
		closeWarning(outageTitle)
	}
}

func (a *App) runSession(s *session) {
	jobs := make(chan job)
	var wg sync.WaitGroup
	for i := 0; i < a.cfg.ParallelUploads; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				a.process(s, j)
			}
		}()
	}
	defer func() {
		close(jobs)
		wg.Wait()
	}()

	for {
		if s.isDead() {
			return
		}
		if a.takeFullSync() {
			if err := a.fullSync(s); err != nil {
				a.mu.Lock()
				a.needFull = true
				a.mu.Unlock()
				s.fail(err)
				return
			}
			continue
		}
		if files, dirs := a.takeApproved(); len(files) > 0 || len(dirs) > 0 {
			// Check again: a file may be back in main since the review.
			files, dirs, err := a.deletable(files, dirs, nil)
			if err != nil {
				a.addLog("error", "Deletes skipped, cannot check .gitignore: %v", err)
				continue
			}
			if err := a.executeDeletes(s, files, dirs); err != nil {
				s.fail(err)
				return
			}
			continue
		}
		if paths := a.takeRemovals(); len(paths) > 0 {
			if err := a.processRemovals(s, paths); err != nil {
				a.requeueRemovals(paths)
				s.fail(err)
				return
			}
			continue
		}
		batch := a.takeDirty()
		if len(batch) == 0 {
			select {
			case <-a.wake:
			case <-s.dead:
				return
			}
			continue
		}
		for i, j := range batch {
			select {
			case jobs <- j:
			case <-s.dead:
				a.requeue(batch[i:])
				return
			}
		}
	}
}

func (a *App) takeFullSync() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.needFull || a.paused {
		return false
	}
	a.needFull = false
	return true
}

func (a *App) takeDirty() []job {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.paused {
		return nil
	}
	var batch []job
	for rel, created := range a.dirty {
		if a.inFlight[rel] {
			// Sent again after the current upload of this path ends.
			continue
		}
		delete(a.dirty, rel)
		a.inFlight[rel] = true
		batch = append(batch, job{rel: rel, created: created})
	}
	if len(batch) > 0 && a.batchStart.IsZero() {
		a.batchStart = time.Now()
	}
	return batch
}

func (a *App) requeue(jobs []job) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, j := range jobs {
		delete(a.inFlight, j.rel)
		a.dirty[j.rel] = a.dirty[j.rel] || j.created
	}
}

func (a *App) addBytes(n int64) {
	a.mu.Lock()
	a.bytesDone += n
	a.mu.Unlock()
}

func (a *App) process(s *session, j job) {
	err := a.processOne(s, j)
	lost := err != nil && !isFileError(s, err)

	a.mu.Lock()
	delete(a.inFlight, j.rel)
	if lost {
		a.dirty[j.rel] = a.dirty[j.rel] || j.created
	} else {
		a.filesDone++
		if err != nil {
			a.addLogLocked("error", "%s: %v", j.rel, err)
		}
	}
	a.finishBatchLocked()
	a.mu.Unlock()

	if lost {
		s.fail(err)
	}
	signal(a.wake)
}

func (a *App) finishBatchLocked() {
	if len(a.dirty) > 0 || len(a.inFlight) > 0 || a.batchStart.IsZero() {
		return
	}
	if a.batchFiles > 0 {
		took := time.Since(a.batchStart).Round(100 * time.Millisecond)
		a.addLogLocked("info", "Uploaded %d files (%s) in %s", a.batchFiles, formatBytes(a.batchBytes), took)
	}
	a.batchStart = time.Time{}
	a.filesDone = 0
	a.bytesDone = 0
	a.batchFiles = 0
	a.batchBytes = 0
}

func (a *App) processOne(s *session, j job) error {
	// Lstat, not Stat: Stat follows a link, so a file link would upload the
	// file it points to, which can be outside LocalDir. Full sync skips links
	// too (its walk uses lstat), so the watcher does the same.
	//
	// Limit: this skips a link at the queued path at the time of the check.
	// Lstat still follows a link or junction in a parent folder, and the
	// path can change between this check and the later read or walk.
	fi, err := os.Lstat(a.localPath(j.rel))
	if err != nil {
		// Gone before upload, for example an IDE temp file.
		return nil
	}
	// This check comes before the git symlink case on purpose: syncSymlink
	// reads the file, and on a real link that read follows the link.
	//
	// A junction is not caught here: Lstat gives it ModeIrregular, without
	// ModeDir, so it is not walked as a folder and the IsRegular check below
	// skips it. ModeIrregular is not tested here because Go also sets it on
	// other reparse points, for example OneDrive placeholder files and
	// folders; those folders keep ModeDir and are walked as before.
	if fi.Mode()&os.ModeSymlink != 0 {
		a.mu.Lock()
		if !a.linksSkipped[j.rel] {
			a.linksSkipped[j.rel] = true
			a.addLogLocked("info", "%s: symlink, not uploaded", j.rel)
		}
		a.mu.Unlock()
		return nil
	}
	if fi.IsDir() {
		if a.match.excluded(j.rel, true) {
			return nil
		}
		if err := s.ensureDir(a.remotePath(j.rel)); err != nil {
			return err
		}
		// A folder moved or copied in raises one event for the folder only.
		if j.created {
			return a.compareTree(s, j.rel, false)
		}
		return nil
	}
	if a.match.excluded(j.rel, false) || !fi.Mode().IsRegular() {
		return nil
	}
	if a.cfg.SkipGitSymlinks && a.git.isSymlink(j.rel) {
		return a.syncSymlink(s, j.rel)
	}

	setExec, err := s.upload(a.localPath(j.rel), a.remotePath(j.rel), a.match.isText(j.rel), a.git.isExec(j.rel), fi.ModTime(), a.cfg.PreserveTime, a.addBytes)
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.uploaded++
	a.batchFiles++
	a.batchBytes += fi.Size()
	if setExec {
		a.execFixed++
		a.addLogLocked("up", "%s (+x)", j.rel)
	} else {
		a.addLogLocked("up", "%s", j.rel)
	}
	a.mu.Unlock()
	return nil
}

// syncSymlink handles a path that git stores as a symlink. The local file
// holds the target; it is never uploaded.
func (a *App) syncSymlink(s *session, rel string) error {
	if !a.cfg.CreateSymlinks {
		return nil
	}
	data, err := os.ReadFile(a.localPath(rel))
	if err != nil {
		return localError{err}
	}
	target := strings.TrimSpace(string(data))
	if target == "" {
		return nil
	}
	created, err := s.ensureSymlink(a.remotePath(rel), target, a.cfg.RemoteDir, a.cfg.SymlinkAllowedTargets)
	// A refused target is a warning, not an error: the rest of the sync goes
	// on, and the next full sync reports it again while git still has it.
	var refused symlinkRefused
	if errors.As(err, &refused) {
		a.addLog("warn", "%s -> %s: symlink not created: %v", rel, target, refused)
		return nil
	}
	if err != nil {
		return err
	}
	if created {
		a.addLog("up", "%s -> %s (symlink created)", rel, target)
	}
	return nil
}

func (a *App) fullSync(s *session) error {
	a.addLog("info", "Full sync: checking folders")
	start := time.Now()
	a.mu.Lock()
	execBefore := a.execFixed
	a.staleFiles, a.staleDirs = nil, nil
	a.mu.Unlock()
	if err := a.compareTree(s, "", true); err != nil {
		return err
	}
	a.mu.Lock()
	queued := len(a.dirty)
	a.addLogLocked("info", "Full sync checked %d folders in %s; %d files to upload, %d files set +x",
		a.checkTotal, time.Since(start).Round(100*time.Millisecond), queued, a.execFixed-execBefore)
	a.mu.Unlock()
	if a.cfg.DeleteEnabled {
		if err := a.findStale(s); err != nil {
			return err
		}
	}
	return nil
}

// compareTree queues every local file under rootRel that is missing on the
// server or newer than the server copy. This is the WinSCP "synchronize
// remote" rule with default options: compare by modification time only.
func (a *App) compareTree(s *session, rootRel string, full bool) error {
	var dirs []string
	filepath.WalkDir(a.localPath(rootRel), func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(a.cfg.LocalDir, p)
		rel = filepath.ToSlash(rel)
		if rel == "." {
			rel = ""
		}
		if rel != "" && a.match.excluded(rel, true) {
			return filepath.SkipDir
		}
		dirs = append(dirs, rel)
		return nil
	})

	if full {
		a.mu.Lock()
		a.checking = true
		a.checkDone = 0
		a.checkTotal = len(dirs)
		a.mu.Unlock()
		defer func() {
			a.mu.Lock()
			a.checking = false
			a.mu.Unlock()
		}()
	}

	work := make(chan string)
	var wg sync.WaitGroup
	for i := 0; i < a.cfg.ParallelChecks; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for rel := range work {
				err := a.compareDir(s, rel, full)
				if err != nil {
					if isFileError(s, err) {
						a.addLog("error", "%s: %v", a.remotePath(rel), err)
					} else {
						s.fail(err)
					}
				}
				if full {
					a.mu.Lock()
					a.checkDone++
					a.mu.Unlock()
				}
			}
		}()
	}
	for _, rel := range dirs {
		if s.isDead() {
			break
		}
		work <- rel
	}
	close(work)
	wg.Wait()

	if s.isDead() {
		return errors.New("connection lost during check")
	}
	return nil
}

// compareDir queues uploads for one folder. With findStale it also collects
// server entries that the local folder does not have.
func (a *App) compareDir(s *session, rel string, findStale bool) error {
	remoteDir := a.remotePath(rel)
	remote := map[string]os.FileInfo{}
	entries, err := s.sftp.ReadDir(remoteDir)
	if errors.Is(err, os.ErrNotExist) {
		if err := s.ensureDir(remoteDir); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else {
		s.dirs.Store(remoteDir, true)
		for _, e := range entries {
			remote[e.Name()] = e
		}
	}

	local, err := os.ReadDir(a.localPath(rel))
	if err != nil {
		return nil
	}

	if findStale && a.cfg.DeleteEnabled && len(remote) > 0 {
		localNames := map[string]bool{}
		for _, e := range local {
			localNames[strings.ToLower(e.Name())] = true
		}
		var files, dirs []string
		for name, r := range remote {
			if localNames[strings.ToLower(name)] {
				continue
			}
			childRel := joinRel(rel, name)
			if r.IsDir() {
				if a.inDeleteArea(childRel, true) {
					dirs = append(dirs, childRel)
				}
			} else if a.inDeleteArea(childRel, false) {
				files = append(files, childRel)
			}
		}
		if len(files) > 0 || len(dirs) > 0 {
			a.mu.Lock()
			a.staleFiles = append(a.staleFiles, files...)
			a.staleDirs = append(a.staleDirs, dirs...)
			a.mu.Unlock()
		}
	}

	var need []string
	for _, e := range local {
		if e.IsDir() {
			continue
		}
		childRel := joinRel(rel, e.Name())
		if a.match.excluded(childRel, false) {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		r, ok := remote[e.Name()]
		// A git symlink is never compared by time; it is only created when
		// the server has nothing at that path.
		if a.cfg.SkipGitSymlinks && a.git.isSymlink(childRel) {
			if !ok && a.cfg.CreateSymlinks {
				need = append(need, childRel)
			}
			continue
		}
		// SFTP times have one-second precision.
		if !ok || info.ModTime().Unix() > r.ModTime().Unix() {
			need = append(need, childRel)
			continue
		}
		// Up to date, but the server copy may have lost +x.
		if a.git.isExec(childRel) {
			changed, err := s.addExec(path.Join(remoteDir, e.Name()), r.Mode())
			if err != nil {
				if !isFileError(s, err) {
					return err
				}
				a.addLog("error", "%s: chmod +x: %v", childRel, err)
			} else if changed {
				a.mu.Lock()
				a.execFixed++
				a.addLogLocked("up", "%s (+x only)", childRel)
				a.mu.Unlock()
			}
		}
	}
	if len(need) == 0 {
		return nil
	}
	a.mu.Lock()
	for _, n := range need {
		a.dirty[n] = a.dirty[n] || false
	}
	a.mu.Unlock()
	signal(a.wake)
	return nil
}

func (a *App) setPaused(p bool) {
	a.mu.Lock()
	a.paused = p
	if p {
		a.addLogLocked("info", "Paused")
	} else {
		a.addLogLocked("info", "Resumed")
	}
	a.mu.Unlock()
	signal(a.wake)
}

func (a *App) requestFullSync() {
	a.mu.Lock()
	a.needFull = true
	a.mu.Unlock()
	signal(a.wake)
}

func (a *App) reconnectNow() {
	signal(a.retryNow)
}

type Snapshot struct {
	State      string `json:"state"`
	Reason     string `json:"reason"`
	RetryIn    int    `json:"retryIn"`
	Paused     bool   `json:"paused"`
	Checking   bool   `json:"checking"`
	FullQueued bool   `json:"fullQueued"`
	CheckDone  int    `json:"checkDone"`
	CheckTotal int    `json:"checkTotal"`
	FilesDone  int    `json:"filesDone"`
	FilesTotal int    `json:"filesTotal"`
	BytesDone  int64  `json:"bytesDone"`
	Pending    int    `json:"pending"`
	Uploaded   int    `json:"uploaded"`
	Errors     int    `json:"errors"`

	DeleteEnabled bool   `json:"deleteEnabled"`
	Deleting      bool   `json:"deleting"`
	DeleteDone    int    `json:"deleteDone"`
	DeleteTotal   int    `json:"deleteTotal"`
	Deleted       int    `json:"deleted"`
	ReviewCount   int    `json:"reviewCount"`
	ReviewDirs    int    `json:"reviewDirs"`
	ReviewSource  string `json:"reviewSource"`

	Xfer xferSnapshot `json:"xfer"`

	// Filled by the UI push loop, not by App.snapshot.
	Update updateStatus `json:"update"`

	Host      string     `json:"host"`
	LocalDir  string     `json:"localDir"`
	RemoteDir string     `json:"remoteDir"`
	Log       []logEntry `json:"log"`
}

// snapshot returns the state for the UI, with log entries after seq since.
func (a *App) snapshot(since int) Snapshot {
	a.mu.Lock()
	defer a.mu.Unlock()
	snap := Snapshot{
		State:      a.state,
		Reason:     a.reason,
		Paused:     a.paused,
		Checking:   a.checking,
		FullQueued: a.needFull,
		CheckDone:  a.checkDone,
		CheckTotal: a.checkTotal,
		FilesDone:  a.filesDone,
		FilesTotal: a.filesDone + len(a.dirty) + len(a.inFlight),
		BytesDone:  a.bytesDone,
		Pending:    len(a.dirty) + len(a.inFlight) + len(a.changes),
		Uploaded:   a.uploaded,
		Errors:     a.errorCount,

		DeleteEnabled: a.cfg.DeleteEnabled,
		Deleting:      a.deleting,
		DeleteDone:    a.deleteDone,
		DeleteTotal:   a.deleteTotal,
		Deleted:       a.deleted,
		ReviewCount:   len(a.review),
		ReviewDirs:    len(a.reviewDirs),
		ReviewSource:  a.reviewSource,

		Xfer: a.xferSnapshotLocked(),

		Host:      a.cfg.Host,
		LocalDir:  a.cfg.LocalDir,
		RemoteDir: a.cfg.RemoteDir,
	}
	if a.state == "offline" {
		wait := time.Until(a.retryAt)
		if wait > 0 {
			snap.RetryIn = int(wait.Seconds()) + 1
		}
	}
	for _, e := range a.log {
		if e.Seq > since {
			snap.Log = append(snap.Log, e)
		}
	}
	return snap
}

func formatBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
