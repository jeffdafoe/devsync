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

// Deletes from the transfer screen. Local deletes go to the Recycle Bin.
// Server deletes cannot be undone, so they are refused where DeleteProtect
// would stop a sync delete, and for the remote folder and the folders above it.

type deleteRequest struct {
	Remote bool     `json:"remote"`
	Dir    string   `json:"dir"`
	Names  []string `json:"names"`
}

type deletePlan struct {
	ID     int      `json:"id"`
	Remote bool     `json:"remote"`
	Dir    string   `json:"dir"`
	Names  []string `json:"names"`
	Files  int      `json:"files"`
	Dirs   int      `json:"dirs"`
	Bytes  int64    `json:"bytes"`

	paths []string // the selected items, full paths
	files []string // remote: everything that is not a folder, symlinks too
	dirs  []string // remote: folders, parents first
}

// remoteProtected says why full may not be deleted, or "" when it may.
func (a *App) remoteProtected(full string) string {
	return a.protectedUnder(full, a.cfg.RemoteDir)
}

// protectedUnder is remoteProtected with the remote folder given as root, so
// the same rules can run on paths with server symlinks resolved.
func (a *App) protectedUnder(full, root string) string {
	if full == "/" || full == root || strings.HasPrefix(root, full+"/") {
		return "is the remote folder or holds it"
	}
	rel, ok := strings.CutPrefix(full, root+"/")
	if !ok {
		return ""
	}
	lower := strings.ToLower(rel)
	for _, p := range a.cfg.DeleteProtect {
		p = strings.ToLower(strings.Trim(strings.ReplaceAll(p, `\`, "/"), "/"))
		if p == "" {
			continue
		}
		if lower == p || strings.HasPrefix(lower, p+"/") {
			return "is under the Never delete path " + p + "/"
		}
		if strings.HasPrefix(p, lower+"/") {
			return "holds the Never delete path " + p + "/"
		}
	}
	return ""
}

// realGuard holds the server paths of one delete plan with symlinks
// resolved. The file panel follows server symlinks, so a folder opened
// through one has a typed path outside a Never delete path while its contents
// are inside it, and a Never delete path that is itself a symlink can be
// reached by another name. The check therefore also runs on resolved paths.
// Local deletes need no such step: they never follow links.
type realGuard struct {
	dir     string // the folder shown in the panel
	root    string // the remote folder
	protect []realProtect
}

type realProtect struct {
	name string // as written in Never delete
	real string // where it is on the server
}

// resolveForDelete resolves the paths for one plan. It runs for every plan,
// not once per connection: the remote folder can be a deployment symlink that
// is pointed at a new release between deletes.
func (a *App) resolveForDelete(s *session, dir string) (realGuard, error) {
	var g realGuard
	var err error
	if g.root, err = realPath(s, a.cfg.RemoteDir); err != nil {
		return g, err
	}
	g.dir = g.root
	if dir != a.cfg.RemoteDir {
		if g.dir, err = realPath(s, dir); err != nil {
			return g, err
		}
	}
	for _, p := range a.cfg.DeleteProtect {
		p = strings.Trim(strings.ReplaceAll(p, `\`, "/"), "/")
		if p == "" {
			continue
		}
		reals, err := protectedTargets(s, g.root, path.Clean(p))
		if err != nil {
			return g, err
		}
		for _, real := range reals {
			g.protect = append(g.protect, realProtect{name: p, real: real})
		}
	}
	return g, nil
}

// protectedTargets returns where the server entries that the Never delete
// path p names are on the server. Never delete ignores case, so each part of p
// is matched against the folder's entries without case, and every match
// counts: a case-sensitive server can hold both "Storage" and "storage". A
// path that is not on the server is skipped: it cannot be reached by another
// name, and the check on the typed path still covers it.
func protectedTargets(s *session, root, p string) ([]string, error) {
	// Lowercased like the typed-path rules (not strings.EqualFold, which
	// differs for some Unicode names), so both checks match the same names.
	parts := strings.Split(strings.ToLower(p), "/")
	found := []string{root}
	for i, part := range parts {
		last := i == len(parts)-1
		var next []string
		for _, dir := range found {
			entries, err := s.sftp.ReadDir(dir)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("cannot list %s on the server: %w", dir, err)
			}
			for _, e := range entries {
				if strings.ToLower(e.Name()) != part {
					continue
				}
				full := path.Join(dir, e.Name())
				// Only folders, or symlinks to folders, lead on to the next part.
				if !last && !e.IsDir() {
					if e.Mode()&os.ModeSymlink == 0 {
						continue
					}
					fi, err := s.sftp.Stat(full)
					if errors.Is(err, os.ErrNotExist) {
						continue
					}
					if err != nil {
						return nil, fmt.Errorf("cannot check %s on the server: %w", full, err)
					}
					if !fi.IsDir() {
						continue
					}
				}
				next = append(next, full)
			}
		}
		found = next
	}
	var reals []string
	for _, f := range found {
		real, err := realPath(s, f)
		// A symlink that points at nothing protects nothing more.
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		reals = append(reals, real)
	}
	return reals, nil
}

func realPath(s *session, p string) (string, error) {
	real, err := s.sftp.RealPath(p)
	if err != nil {
		return "", fmt.Errorf("cannot resolve %s on the server: %w", p, err)
	}
	return path.Clean(real), nil
}

// realProtected says why real, a resolved path, may not be deleted, or "" when it
// may. Like the Never delete rules on typed paths, case is ignored.
func (a *App) realProtected(g realGuard, real string) string {
	if why := a.protectedUnder(real, g.root); why != "" {
		return why
	}
	lower := strings.ToLower(real)
	for _, p := range g.protect {
		lp := strings.ToLower(p.real)
		if lower == lp || lp == "/" || strings.HasPrefix(lower, lp+"/") {
			return "is under the Never delete path " + p.name + "/ (on the server " + p.real + ")"
		}
		if strings.HasPrefix(lp, lower+"/") {
			return "holds the Never delete path " + p.name + "/ (on the server " + p.real + ")"
		}
	}
	return ""
}

func (a *App) localProtected(full string) string {
	root := strings.ToLower(a.cfg.LocalDir)
	lower := strings.ToLower(full)
	if filepath.Dir(full) == full || lower == root || strings.HasPrefix(root, lower+`\`) {
		return "is the local folder, a drive, or holds the local folder"
	}
	return ""
}

func (a *App) planDelete(req deleteRequest) (*deletePlan, error) {
	if err := checkNames(req.Names); err != nil {
		return nil, err
	}
	a.mu.Lock()
	busy := a.xfer.active
	a.mu.Unlock()
	if busy {
		return nil, fmt.Errorf("a transfer is running")
	}

	p := &deletePlan{Remote: req.Remote, Names: req.Names}
	if req.Remote {
		if err := a.walkRemoteDelete(p, req.Dir); err != nil {
			return nil, err
		}
	} else if err := a.walkLocalDelete(p, req.Dir); err != nil {
		return nil, err
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.xfer.active {
		return nil, fmt.Errorf("a transfer is running")
	}
	a.xfer.nextID++
	p.ID = a.xfer.nextID
	a.xfer.delPlan = p
	return p, nil
}

func (a *App) walkRemoteDelete(p *deletePlan, reqDir string) error {
	s, err := a.liveSession()
	if err != nil {
		return err
	}
	dir, err := cleanRemoteDir(a.cfg.RemoteDir, reqDir, "")
	if err != nil {
		return err
	}
	p.Dir = dir
	g, err := a.resolveForDelete(s, dir)
	if err != nil {
		// Without the resolved paths the Never delete check cannot be
		// trusted, so the delete is refused.
		a.addLog("warn", "Manual delete refused in %s: %v", dir, err)
		return fmt.Errorf("not deleted: %v; use PuTTY for it", err)
	}
	for _, name := range p.Names {
		full := path.Join(dir, name)
		if why := a.remoteProtected(full); why != "" {
			a.addLog("warn", "Manual delete refused: %s %s", full, why)
			return fmt.Errorf("not deleted: %s %s; use PuTTY for it", full, why)
		}
		// The selected name itself is not resolved: a selected symlink is
		// removed itself, not what it points at.
		real := path.Join(g.dir, name)
		if why := a.realProtected(g, real); why != "" {
			a.addLog("warn", "Manual delete refused: %s (on the server %s) %s", full, real, why)
			return fmt.Errorf("not deleted: %s (on the server %s) %s; use PuTTY for it", full, real, why)
		}
		p.paths = append(p.paths, full)
		fi, err := s.sftp.Lstat(full)
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			p.files = append(p.files, full)
			p.Files++
			p.Bytes += fi.Size()
			continue
		}
		w := s.sftp.Walk(full)
		for w.Step() {
			if err := w.Err(); err != nil {
				return err
			}
			st := w.Stat()
			if st.IsDir() {
				p.dirs = append(p.dirs, w.Path())
				p.Dirs++
				continue
			}
			p.files = append(p.files, w.Path())
			p.Files++
			p.Bytes += st.Size()
		}
	}
	return nil
}

func (a *App) walkLocalDelete(p *deletePlan, reqDir string) error {
	dir, err := cleanLocalDir(a.cfg.LocalDir, reqDir, "")
	if err != nil {
		return err
	}
	p.Dir = dir
	for _, name := range p.Names {
		full := filepath.Join(dir, name)
		if why := a.localProtected(full); why != "" {
			a.addLog("warn", "Manual delete refused: %s %s", full, why)
			return fmt.Errorf("not deleted: %s %s", full, why)
		}
		p.paths = append(p.paths, full)
		fi, err := os.Lstat(full)
		if err != nil {
			return err
		}
		// A junction or symlink is removed itself, never what it points at.
		if fi.Mode().Type() != fs.ModeDir {
			p.Files++
			p.Bytes += fi.Size()
			continue
		}
		err = filepath.WalkDir(full, func(q string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.Type() == fs.ModeDir {
				p.Dirs++
				return nil
			}
			if d.IsDir() {
				p.Files++
				return filepath.SkipDir
			}
			p.Files++
			if info, err := d.Info(); err == nil {
				p.Bytes += info.Size()
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (a *App) startDelete(id int) error {
	a.mu.Lock()
	p := a.xfer.delPlan
	a.mu.Unlock()
	if p == nil || p.ID != id {
		return fmt.Errorf("the selection changed; delete again")
	}
	var s *session
	if p.Remote {
		var err error
		if s, err = a.liveSession(); err != nil {
			return err
		}
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.xfer.delPlan != p {
		return fmt.Errorf("the selection changed; delete again")
	}
	if a.xfer.active {
		return fmt.Errorf("a transfer is running")
	}
	a.xfer.delPlan = nil
	a.xfer.active = true
	a.xfer.cancel = false
	a.xfer.done = 0
	a.xfer.bytes = 0
	a.xfer.totalBytes = 0
	if p.Remote {
		a.xfer.kind = "delete-remote"
		a.xfer.total = len(p.files) + len(p.dirs)
		go a.runRemoteDelete(s, p)
	} else {
		a.xfer.kind = "delete-local"
		a.xfer.total = len(p.paths)
		go a.runLocalDelete(p)
	}
	return nil
}

func (a *App) runRemoteDelete(s *session, p *deletePlan) {
	start := time.Now()
	var mu sync.Mutex
	var lost error
	failed := 0
	removedFiles := 0
	removedDirs := 0
	stop := func(target string, err error) bool {
		if isFileError(s, err) {
			a.addLog("error", "Manual delete: %s: %v", target, err)
			mu.Lock()
			failed++
			mu.Unlock()
			return false
		}
		mu.Lock()
		if lost == nil {
			lost = err
		}
		mu.Unlock()
		s.fail(err)
		return true
	}
	step := func() {
		a.mu.Lock()
		a.xfer.done++
		a.mu.Unlock()
	}

	work := make(chan string)
	var wg sync.WaitGroup
	for i := 0; i < a.cfg.ParallelUploads; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for f := range work {
				err := s.sftp.Remove(f)
				step()
				if err != nil {
					stop(f, err)
					continue
				}
				a.addLog("del", "%s", f)
				mu.Lock()
				removedFiles++
				mu.Unlock()
			}
		}()
	}
	for _, f := range p.files {
		if a.xferCancelled() || s.isDead() {
			break
		}
		work <- f
	}
	close(work)
	wg.Wait()

	// Reversed, the walk order has every folder after the folders inside it.
	for i := len(p.dirs) - 1; i >= 0; i-- {
		if a.xferCancelled() || s.isDead() {
			break
		}
		d := p.dirs[i]
		err := s.sftp.RemoveDirectory(d)
		s.forgetDirs(d)
		step()
		if err != nil {
			if stop(d, err) {
				break
			}
			continue
		}
		a.addLog("del", "%s/", d)
		removedDirs++
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	cancelled := a.xfer.cancel
	a.xfer = transferState{nextID: a.xfer.nextID}

	text := fmt.Sprintf("Manual delete on the server in %s: %s and %s removed in %s", p.Dir,
		countOf(removedFiles, "file"), countOf(removedDirs, "folder"), time.Since(start).Round(100*time.Millisecond))
	if failed > 0 {
		text += fmt.Sprintf(", %d failed", failed)
	}
	left := len(p.files) + len(p.dirs) - removedFiles - removedDirs - failed
	if lost != nil {
		a.addLogLocked("warn", "%s; stopped, connection lost (%v), %d not deleted", text, lost, left)
		return
	}
	if cancelled && left > 0 {
		a.addLogLocked("warn", "%s; cancelled, %d not deleted", text, left)
		return
	}
	a.addLogLocked("info", "%s", text)
}

func (a *App) runLocalDelete(p *deletePlan) {
	start := time.Now()
	aborted, err := recycle(a.hwnd, p.paths)

	// The shell moves the whole list in one call, so the result is per
	// list: check each path to see what is gone.
	var gone, left []string
	for _, full := range p.paths {
		if localMissing(full) {
			gone = append(gone, full)
		} else {
			left = append(left, full)
		}
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	a.xfer = transferState{nextID: a.xfer.nextID}
	for _, full := range gone {
		a.addLogLocked("del", "%s (Recycle Bin)", full)
	}
	if err != nil {
		a.addLogLocked("error", "Manual delete in %s: %v", p.Dir, err)
	}
	text := fmt.Sprintf("Manual delete in %s: %s moved to the Recycle Bin in %s", p.Dir,
		countOf(len(gone), "item"), time.Since(start).Round(100*time.Millisecond))
	if len(left) > 0 {
		reason := "failed"
		if aborted {
			reason = "cancelled"
		}
		a.addLogLocked("warn", "%s; %s, %s not deleted", text, reason, countOf(len(left), "item"))
		return
	}
	a.addLogLocked("info", "%s", text)
}
