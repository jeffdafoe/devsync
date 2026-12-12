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

	paths   []string // the selected items, full paths
	files   []string // remote: everything that is not a folder, symlinks too
	dirs    []string // remote: folders, parents first
	realDir string   // remote: Dir with server symlinks resolved, when planned
}

// plannedReal is where typed, a path in the plan, was on the server when the
// plan was made. Below Dir the plan holds no symlinked folders (the walk does
// not follow symlinks), so it is Dir's resolved path with the rest added.
func (p *deletePlan) plannedReal(typed string) string {
	return path.Join(p.realDir, strings.TrimPrefix(typed, p.Dir))
}

// deleteRefused is the reason recheckDelete gives for stopping one server
// delete. The connection is fine: only that path is skipped.
type deleteRefused string

func (e deleteRefused) Error() string { return string(e) }

// recheckDelete runs right before each server delete, manual or automatic
// (issue #27). The Never delete check at plan or review time ran on the paths
// as they were then, and the delete can come minutes later. An SFTP remove
// follows symlinks in the folders above the file, so a folder above it that
// was turned into a symlink in between (by a less-privileged writer inside the
// remote tree, or a deploy that repoints a link) would send the delete
// somewhere else, maybe into a Never delete path, under the same name.
//
// So the folder that holds typed is resolved now, the resolved path is checked
// against the Never delete rules in g (brought up to date first, see
// refreshGuard), and it is returned: the caller deletes
// by that path, not by typed. The last part is not resolved: a symlink is
// removed itself, not what it points at. When want is not "", it is the
// resolved path the plan saw, and any other answer now refuses the delete.
//
// A few milliseconds remain between the resolve and the delete: SFTP has no
// way to remove a file relative to an open folder. The resolved parent has no
// symlinks in it, so a swap would have to land in exactly that time. That
// holds where the server's REALPATH resolves symlinks, as OpenSSH's does; the
// plan-time check in resolveForDelete depends on the same.
func (a *App) recheckDelete(s *session, g realGuard, typed, want string) (string, error) {
	g, err := a.refreshGuard(s, g)
	if err != nil {
		return "", err
	}
	parent, err := realPath(s, path.Dir(typed))
	if err != nil {
		return "", err
	}
	real := path.Join(parent, path.Base(typed))
	if want != "" && real != want {
		return "", deleteRefused(fmt.Sprintf("(on the server now %s, planned as %s) changed on the server since the check", real, want))
	}
	if why := a.realProtected(g, real); why != "" {
		return "", deleteRefused(fmt.Sprintf("(on the server %s) %s", real, why))
	}
	return real, nil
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
	// dangling are server entries a Never delete path names that pointed at
	// nothing when found. They protect nothing yet, but refreshGuard watches
	// them: once one resolves, the Never delete paths are searched again.
	dangling []string
}

type realProtect struct {
	name string // as written in Never delete
	at   string // the server entry the rule names, as found under root
	real string // where it is on the server
}

// refreshGuard brings g up to date for one delete. A run or a batch can take
// minutes, and a Never delete path that is a symlink can be pointed elsewhere
// in that time, so recheckDelete does not trust the targets found at its
// start. Resolving the remote folder and each protected or dangling entry
// again costs one round trip each. When the remote folder now resolves
// elsewhere, or a dangling entry now resolves, the Never delete paths are
// searched for again in full. An error, other than an entry that points at
// nothing, refuses the delete.
//
// Not seen until then: a new entry made during the run whose name matches a
// Never delete path in another case. Making one needs write access to the
// folder that holds the Never delete path.
func (a *App) refreshGuard(s *session, g realGuard) (realGuard, error) {
	// recheckDelete does not use g.dir, so the remote folder stands in.
	again := func() (realGuard, error) { return a.resolveForDelete(s, a.cfg.RemoteDir) }
	root, err := realPath(s, a.cfg.RemoteDir)
	if err != nil {
		return g, err
	}
	if root != g.root {
		return again()
	}
	for _, d := range g.dangling {
		_, err := realPath(s, d)
		if err == nil {
			return again()
		}
		if !errors.Is(err, os.ErrNotExist) {
			return g, err
		}
	}
	fresh := g
	fresh.protect = make([]realProtect, 0, len(g.protect))
	fresh.dangling = append([]string(nil), g.dangling...)
	for _, p := range g.protect {
		real, err := realPath(s, p.at)
		// As in protectedTargets: a symlink that points at nothing protects
		// nothing more, until it points somewhere again.
		if errors.Is(err, os.ErrNotExist) {
			fresh.dangling = append(fresh.dangling, p.at)
			continue
		}
		if err != nil {
			return g, err
		}
		p.real = real
		fresh.protect = append(fresh.protect, p)
	}
	return fresh, nil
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
		targets, dangling, err := protectedTargets(s, g.root, path.Clean(p))
		if err != nil {
			return g, err
		}
		for _, t := range targets {
			t.name = p
			g.protect = append(g.protect, t)
		}
		g.dangling = append(g.dangling, dangling...)
	}
	return g, nil
}

// protectedTargets returns where the server entries that the Never delete
// path p names are on the server. Never delete ignores case, so each part of p
// is matched against the folder's entries without case, and every match
// counts: a case-sensitive server can hold both "Storage" and "storage". A
// path that is not on the server is skipped: it cannot be reached by another
// name, and the check on the typed path still covers it. Entries on the way
// that point at nothing are returned in dangling.
func protectedTargets(s *session, root, p string) (targets []realProtect, dangling []string, err error) {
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
				return nil, nil, fmt.Errorf("cannot list %s on the server: %w", dir, err)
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
						dangling = append(dangling, full)
						continue
					}
					if err != nil {
						return nil, nil, fmt.Errorf("cannot check %s on the server: %w", full, err)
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
	for _, f := range found {
		real, err := realPath(s, f)
		// A symlink that points at nothing protects nothing more.
		if errors.Is(err, os.ErrNotExist) {
			dangling = append(dangling, f)
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		targets = append(targets, realProtect{at: f, real: real})
	}
	return targets, dangling, nil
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
	p.realDir = g.dir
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
	// The Never delete paths are resolved again for the run, not taken from
	// the plan: a Never delete symlink, or the remote folder, can have been
	// pointed elsewhere since the confirm dialog.
	g, err := a.resolveForDelete(s, p.Dir)
	if err != nil {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.xfer = transferState{nextID: a.xfer.nextID}
		a.addLogLocked("warn", "Manual delete refused in %s: %v; nothing deleted", p.Dir, err)
		return
	}

	var mu sync.Mutex
	var lost error
	failed := 0
	refused := 0
	removedFiles := 0
	removedDirs := 0
	// recheck resolves target right before its delete and returns the path
	// to delete by, or "" when the delete is refused (logged and counted).
	recheck := func(target string) (string, error) {
		real, err := a.recheckDelete(s, g, target, p.plannedReal(target))
		var why deleteRefused
		if errors.As(err, &why) {
			a.addLog("warn", "Manual delete refused: %s %s", target, why)
			mu.Lock()
			refused++
			mu.Unlock()
			return "", nil
		}
		return real, err
	}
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
				real, err := recheck(f)
				if err == nil && real == "" {
					step()
					continue
				}
				if err == nil {
					err = s.sftp.Remove(real)
				}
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
		real, err := recheck(d)
		if err == nil && real == "" {
			step()
			continue
		}
		if err == nil {
			err = s.sftp.RemoveDirectory(real)
		}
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
	if refused > 0 {
		text += fmt.Sprintf(", %d refused", refused)
	}
	left := len(p.files) + len(p.dirs) - removedFiles - removedDirs - failed - refused
	if lost != nil {
		a.addLogLocked("warn", "%s; stopped, connection lost (%v), %d not deleted", text, lost, left)
		return
	}
	if cancelled && left > 0 {
		a.addLogLocked("warn", "%s; cancelled, %d not deleted", text, left)
		return
	}
	if refused > 0 {
		a.addLogLocked("warn", "%s", text)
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
