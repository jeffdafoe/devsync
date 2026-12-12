package main

import (
	"errors"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"time"
)

// Deletes reach the server two ways:
//   - watch: a file or folder disappears from main while devsync runs. After
//     the change delay, the server copy is deleted, or held for review when
//     the batch has more than DeleteConfirmOver files (at 0, always).
//   - full sync: server files that main does not have are always held for
//     review, never deleted without a click.
// Every path passes deletable() again right before the delete, so a file
// restored in main between review and approval is not deleted.

// inDeleteArea applies the folder rules: the top-level folder is on the
// delete list (or root files are allowed), the path is not excluded, and it
// is not under a protected path.
func (a *App) inDeleteArea(rel string, isDir bool) bool {
	if !a.cfg.DeleteEnabled {
		return false
	}
	top, _, nested := strings.Cut(rel, "/")
	if !nested && !isDir {
		if !a.cfg.DeleteRootFiles {
			return false
		}
	} else {
		listed := false
		for _, d := range a.cfg.DeleteDirs {
			if strings.EqualFold(d, top) {
				listed = true
				break
			}
		}
		if !listed {
			return false
		}
	}
	if a.match.excluded(rel, isDir) {
		return false
	}
	lower := strings.ToLower(rel)
	for _, p := range a.cfg.DeleteProtect {
		p = strings.ToLower(strings.Trim(strings.ReplaceAll(p, `\`, "/"), "/"))
		if lower == p || strings.HasPrefix(lower, p+"/") {
			return false
		}
	}
	return true
}

func localMissing(p string) bool {
	_, err := os.Lstat(p)
	return errors.Is(err, fs.ErrNotExist)
}

// deletable keeps the files and folders that may be deleted now. Windows
// paths are not case-sensitive, so a server file that differs from a main
// file only in case counts as present and is kept. A folder is kept only when
// nothing that stays on the server is inside it: every file or folder that is
// not deleted (protected, ignored, still in main, or in keep) blocks all the
// folders above it.
func (a *App) deletable(files, dirs, keep []string) ([]string, []string, error) {
	var candFiles, candDirs []string
	blocked := map[string]bool{}
	block := func(rel string) {
		for p := rel; p != "." && p != "/" && p != ""; p = path.Dir(p) {
			blocked[p] = true
		}
	}
	for _, rel := range keep {
		block(rel)
	}
	for _, rel := range files {
		if a.inDeleteArea(rel, false) && localMissing(a.localPath(rel)) {
			candFiles = append(candFiles, rel)
		} else {
			block(path.Dir(rel))
		}
	}
	for _, rel := range dirs {
		if a.inDeleteArea(rel, true) && localMissing(a.localPath(rel)) {
			candDirs = append(candDirs, rel)
		} else {
			block(rel)
		}
	}

	if a.cfg.ProtectGitignored && len(candFiles)+len(candDirs) > 0 {
		// A trailing slash tells git the path is a folder, so folder-only
		// rules such as "dist/" match.
		query := append([]string(nil), candFiles...)
		for _, d := range candDirs {
			query = append(query, d+"/")
		}
		ignored, err := a.git.checkIgnored(query)
		if err != nil {
			return nil, nil, err
		}
		kept := candFiles[:0]
		for _, rel := range candFiles {
			if ignored[rel] {
				block(path.Dir(rel))
			} else {
				kept = append(kept, rel)
			}
		}
		candFiles = kept
		for _, d := range candDirs {
			if ignored[d+"/"] {
				block(d)
			}
		}
	}

	var outDirs []string
	for _, d := range candDirs {
		if !blocked[d] {
			outDirs = append(outDirs, d)
		}
	}
	return candFiles, outDirs, nil
}

// listRemoteTree lists the files and folders under a server folder. Folders
// outside the delete area are not entered; they are returned in skipped,
// because they stay on the server and keep their parents from being removed.
func (a *App) listRemoteTree(s *session, rel string) (files, dirs, skipped []string, err error) {
	w := s.sftp.Walk(a.remotePath(rel))
	for w.Step() {
		if err := w.Err(); err != nil {
			if isFileError(s, err) {
				continue
			}
			return nil, nil, nil, err
		}
		r := strings.TrimPrefix(w.Path(), a.cfg.RemoteDir+"/")
		if w.Stat().IsDir() {
			if !a.inDeleteArea(r, true) {
				skipped = append(skipped, r)
				w.SkipDir()
				continue
			}
			dirs = append(dirs, r)
		} else {
			files = append(files, r)
		}
	}
	return files, dirs, skipped, nil
}

// processRemovals handles paths that disappeared from main. A removed folder
// raises one event, so its server contents are listed here.
func (a *App) processRemovals(s *session, paths []string) error {
	var files, dirs, keep []string
	for _, rel := range paths {
		fi, err := s.sftp.Lstat(a.remotePath(rel))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			if isFileError(s, err) {
				a.addLog("error", "%s: %v", rel, err)
				continue
			}
			return err
		}
		if !fi.IsDir() {
			files = append(files, rel)
			continue
		}
		if !a.inDeleteArea(rel, true) {
			continue
		}
		f, d, k, err := a.listRemoteTree(s, rel)
		if err != nil {
			return err
		}
		files = append(files, f...)
		dirs = append(dirs, d...)
		keep = append(keep, k...)
	}
	return a.deleteOrReview(s, files, dirs, keep, "watch")
}

func (a *App) deleteOrReview(s *session, files, dirs, keep []string, source string) error {
	files, dirs, err := a.deletable(files, dirs, keep)
	if err != nil {
		a.addLog("error", "Deletes skipped, cannot check .gitignore: %v", err)
		return nil
	}
	if len(files) == 0 && len(dirs) == 0 {
		return nil
	}

	a.mu.Lock()
	// The limit counts files. 0 means always ask, so a batch of only
	// (empty) folders is held too; above 0, such a batch goes ahead.
	hold := source != "watch" || len(files) > a.cfg.DeleteConfirmOver ||
		(a.cfg.DeleteConfirmOver == 0 && len(dirs) > 0)
	if hold {
		if len(a.review) == 0 && len(a.reviewDirs) == 0 {
			a.reviewSource = source
		} else if a.reviewSource != source {
			a.reviewSource = "watch and full sync"
		}
		for _, f := range files {
			a.review[f] = true
		}
		for _, d := range dirs {
			a.reviewDirs[d] = true
		}
		if len(a.review) > 0 {
			a.addLogLocked("warn", "%d files to delete on the server are waiting for review", len(a.review))
		} else {
			a.addLogLocked("warn", "%s to remove on the server waiting for review", countOf(len(a.reviewDirs), "empty folder"))
		}
	}
	a.mu.Unlock()
	if hold {
		return nil
	}
	return a.executeDeletes(s, files, dirs)
}

// executeDeletes deletes files, then removes folders that are empty and that
// main does not have, deepest first. Paths not done when the connection drops
// go back to the removal queue and are checked again after the reconnect.
func (a *App) executeDeletes(s *session, files, dirs []string) error {
	if len(files) == 0 && len(dirs) == 0 {
		return nil
	}
	// inDeleteArea checked the typed paths only. Each delete below is checked
	// again on its resolved path right before it runs (recheckDelete), so a
	// folder that is a server symlink into a Never delete path, or that became
	// one after the check, cannot carry the delete there (issue #27).
	g, err := a.resolveForDelete(s, a.cfg.RemoteDir)
	if err != nil {
		if !isFileError(s, err) {
			// Connection trouble: keep the paths for after the reconnect.
			a.mu.Lock()
			for _, rel := range append(append([]string(nil), files...), dirs...) {
				a.removalsReady[rel] = true
			}
			a.mu.Unlock()
			return err
		}
		a.addLog("error", "Deletes refused, the Never delete check cannot run: %v", err)
		return nil
	}
	// refuse logs a delete that recheckDelete stopped.
	refuse := func(rel string, why deleteRefused) {
		a.addLog("warn", "%s: delete refused: %s", rel, why)
	}

	if len(files) > 0 {
		a.mu.Lock()
		a.deleting = true
		a.deleteDone = 0
		a.deleteTotal = len(files)
		a.mu.Unlock()
		defer func() {
			a.mu.Lock()
			a.deleting = false
			a.mu.Unlock()
		}()
	}

	work := make(chan string)
	var wg sync.WaitGroup
	var undoneMu sync.Mutex
	var undone []string
	count := 0
	for i := 0; i < a.cfg.ParallelUploads; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for rel := range work {
				real, err := a.recheckDelete(s, g, a.remotePath(rel), "")
				var why deleteRefused
				if errors.As(err, &why) {
					refuse(rel, why)
					a.mu.Lock()
					a.deleteDone++
					a.mu.Unlock()
					continue
				}
				if err == nil {
					err = s.sftp.Remove(real)
				}
				if err != nil && !errors.Is(err, os.ErrNotExist) && !isFileError(s, err) {
					s.fail(err)
					undoneMu.Lock()
					undone = append(undone, rel)
					undoneMu.Unlock()
					continue
				}
				a.mu.Lock()
				a.deleteDone++
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					a.addLogLocked("error", "%s: delete: %v", rel, err)
				} else {
					a.deleted++
					count++
					a.addLogLocked("del", "%s", rel)
				}
				a.mu.Unlock()
			}
		}()
	}
	sent := 0
	for _, rel := range files {
		if s.isDead() {
			break
		}
		work <- rel
		sent++
	}
	close(work)
	wg.Wait()

	if s.isDead() {
		a.mu.Lock()
		for _, rel := range append(undone, files[sent:]...) {
			a.removalsReady[rel] = true
		}
		for _, rel := range dirs {
			a.removalsReady[rel] = true
		}
		a.mu.Unlock()
		return errors.New("connection lost during deletes")
	}

	folders := map[string]bool{}
	for _, d := range dirs {
		folders[d] = true
	}
	for _, f := range files {
		for p := path.Dir(f); p != "." && p != "/"; p = path.Dir(p) {
			folders[p] = true
		}
	}
	var order []string
	for d := range folders {
		if a.inDeleteArea(d, true) && localMissing(a.localPath(d)) {
			order = append(order, d)
		}
	}
	sort.Slice(order, func(i, j int) bool {
		return strings.Count(order[i], "/") > strings.Count(order[j], "/")
	})
	removed := 0
	for _, d := range order {
		remote := a.remotePath(d)
		real, err := a.recheckDelete(s, g, remote, "")
		var why deleteRefused
		if errors.As(err, &why) {
			refuse(d, why)
			continue
		}
		if err == nil {
			err = s.sftp.RemoveDirectory(real)
		}
		if err != nil {
			// Not empty, or already gone: both are fine.
			if !isFileError(s, err) {
				s.fail(err)
				return err
			}
			continue
		}
		removed++
		s.dirs.Range(func(k, _ any) bool {
			if k == remote || strings.HasPrefix(k.(string), remote+"/") {
				s.dirs.Delete(k)
			}
			return true
		})
		a.addLog("del", "%s/", d)
	}
	if count > 0 || removed > 0 {
		a.addLog("info", "Deleted %d files and %d folders on the server", count, removed)
	}
	return nil
}

func (a *App) takeRemovals() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.paused || len(a.removalsReady) == 0 {
		return nil
	}
	var paths []string
	for rel := range a.removalsReady {
		paths = append(paths, rel)
	}
	a.removalsReady = map[string]bool{}
	return paths
}

func (a *App) requeueRemovals(paths []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, rel := range paths {
		a.removalsReady[rel] = true
	}
}

func (a *App) takeApproved() ([]string, []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.paused {
		return nil, nil
	}
	files, dirs := a.approvedFiles, a.approvedDirs
	a.approvedFiles, a.approvedDirs = nil, nil
	return files, dirs
}

// reviewList returns the held files, then the held folders with a slash.
func (a *App) reviewList() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var files, dirs []string
	for f := range a.review {
		files = append(files, f)
	}
	for d := range a.reviewDirs {
		dirs = append(dirs, d+"/")
	}
	sort.Strings(files)
	sort.Strings(dirs)
	return append(files, dirs...)
}

func (a *App) approveDeletes() {
	a.mu.Lock()
	for f := range a.review {
		a.approvedFiles = append(a.approvedFiles, f)
	}
	for d := range a.reviewDirs {
		a.approvedDirs = append(a.approvedDirs, d)
	}
	a.addLogLocked("info", "Approved %d deletes", len(a.review))
	a.review = map[string]bool{}
	a.reviewDirs = map[string]bool{}
	a.reviewSource = ""
	a.mu.Unlock()
	signal(a.wake)
}

func (a *App) discardDeletes() {
	a.mu.Lock()
	a.addLogLocked("info", "Discarded %d deletes; the next full sync finds them again", len(a.review))
	a.review = map[string]bool{}
	a.reviewDirs = map[string]bool{}
	a.reviewSource = ""
	a.mu.Unlock()
}

// findStale takes the server-only paths that compareDir collected during a
// full sync, lists the server-only folders, and holds the result for review.
func (a *App) findStale(s *session) error {
	a.mu.Lock()
	files, dirs := a.staleFiles, a.staleDirs
	a.staleFiles, a.staleDirs = nil, nil
	a.mu.Unlock()

	var allDirs, keep []string
	for _, d := range dirs {
		f, sub, k, err := a.listRemoteTree(s, d)
		if err != nil {
			return err
		}
		files = append(files, f...)
		allDirs = append(allDirs, sub...)
		keep = append(keep, k...)
	}
	return a.deleteOrReview(s, files, allDirs, keep, "full sync")
}

// ripeRemovalsLocked returns the removed paths that have been quiet for the
// change delay. The caller holds a.mu.
func (a *App) ripeRemovalsLocked(now time.Time, delay time.Duration) []string {
	var ripe []string
	for rel, at := range a.removals {
		if now.Sub(at) >= delay {
			delete(a.removals, rel)
			ripe = append(ripe, rel)
		}
	}
	return ripe
}
