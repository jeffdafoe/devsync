package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// The transfer screen copies files by hand between any local folder and any
// folder on the configured server, on the sync connection. It does not use
// the sync excludes: it copies what is selected. Symlinks are skipped.

// downloadSuffix marks a download in progress. The matcher always excludes
// it, so the watcher never uploads half a file that lands in main.
const downloadSuffix = ".devsync-part"

const maxSamples = 10

type fileEntry struct {
	Name  string `json:"name"`
	Dir   bool   `json:"dir"`
	Link  bool   `json:"link"`
	Size  int64  `json:"size"`
	MTime int64  `json:"mtime"`
}

type listing struct {
	Dir     string      `json:"dir"`
	Parent  string      `json:"parent"`
	Entries []fileEntry `json:"entries"`
}

type transferRequest struct {
	Upload bool     `json:"upload"`
	SrcDir string   `json:"srcDir"`
	Names  []string `json:"names"`
	DstDir string   `json:"dstDir"`
}

type transferItem struct {
	src    string
	dst    string
	size   int64
	mtime  time.Time
	exists bool
}

// transferPlan is the walked selection. It waits in App until the page
// starts it, so the files copied are the files the dialog counted.
type transferPlan struct {
	ID       int      `json:"id"`
	Upload   bool     `json:"upload"`
	DstDir   string   `json:"dstDir"`
	Files    int      `json:"files"`
	Bytes    int64    `json:"bytes"`
	Existing int      `json:"existing"`
	Samples  []string `json:"samples"`
	Links    int      `json:"links"`

	items   []transferItem
	dirs    []string // destination folders, parents first
	refused []string // server paths with names Windows cannot hold safely
}

type transferState struct {
	nextID  int
	plan    *transferPlan
	delPlan *deletePlan

	active     bool
	kind       string // upload, download, delete-remote, delete-local
	cancel     bool
	done       int
	total      int
	bytes      int64
	totalBytes int64
}

type xferSnapshot struct {
	Active     bool   `json:"active"`
	Kind       string `json:"kind"`
	Cancelling bool   `json:"cancelling"`
	Done       int    `json:"done"`
	Total      int    `json:"total"`
	Bytes      int64  `json:"bytes"`
	TotalBytes int64  `json:"totalBytes"`
}

func (a *App) xferSnapshotLocked() xferSnapshot {
	x := a.xfer
	return xferSnapshot{
		Active:     x.active,
		Kind:       x.kind,
		Cancelling: x.active && x.cancel,
		Done:       x.done,
		Total:      x.total,
		Bytes:      x.bytes,
		TotalBytes: x.totalBytes,
	}
}

func (a *App) liveSession() (*session, error) {
	a.mu.Lock()
	s := a.sess
	a.mu.Unlock()
	if s == nil || s.isDead() {
		return nil, fmt.Errorf("not connected to %s", a.cfg.Host)
	}
	return s, nil
}

func cleanLocalDir(def, dir, name string) (string, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		dir = def
	}
	if name != "" {
		dir = filepath.Join(dir, name)
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("enter a full path, for example C:\\temp: %q", dir)
	}
	return filepath.Clean(dir), nil
}

func cleanRemoteDir(def, dir, name string) (string, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		dir = def
	}
	if name != "" {
		dir = path.Join(dir, name)
	}
	if !path.IsAbs(dir) {
		return "", fmt.Errorf("enter a full path that starts with /: %q", dir)
	}
	return path.Clean(dir), nil
}

func sortEntries(entries []fileEntry) {
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Dir != entries[j].Dir {
			return entries[i].Dir
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
}

// entryFor sorts a file into folder, regular file or link. Windows junctions
// and server symlinks both come out as links.
func entryFor(fi os.FileInfo) fileEntry {
	e := fileEntry{Name: fi.Name(), MTime: fi.ModTime().Unix()}
	if fi.Mode()&os.ModeSymlink != 0 {
		e.Link = true
	} else if fi.IsDir() {
		e.Dir = true
	} else if fi.Mode().IsRegular() {
		e.Size = fi.Size()
	} else {
		e.Link = true
	}
	return e
}

func (a *App) listLocal(dir, name string) (listing, error) {
	dir, err := cleanLocalDir(a.cfg.LocalDir, dir, name)
	if err != nil {
		return listing{}, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return listing{}, err
	}
	out := listing{Dir: dir, Entries: []fileEntry{}}
	if p := filepath.Dir(dir); p != dir {
		out.Parent = p
	}
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil {
			continue
		}
		out.Entries = append(out.Entries, entryFor(fi))
	}
	sortEntries(out.Entries)
	return out, nil
}

func (a *App) listRemote(dir, name string) (listing, error) {
	s, err := a.liveSession()
	if err != nil {
		return listing{}, err
	}
	dir, err = cleanRemoteDir(a.cfg.RemoteDir, dir, name)
	if err != nil {
		return listing{}, err
	}
	entries, err := s.sftp.ReadDir(dir)
	if err != nil {
		return listing{}, err
	}
	out := listing{Dir: dir, Entries: []fileEntry{}}
	if p := path.Dir(dir); p != dir {
		out.Parent = p
	}
	for _, fi := range entries {
		out.Entries = append(out.Entries, entryFor(fi))
	}
	sortEntries(out.Entries)
	return out, nil
}

func countOf(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

func checkNames(names []string) error {
	if len(names) == 0 {
		return errors.New("nothing is selected")
	}
	for _, n := range names {
		if n == "" || n == "." || n == ".." || strings.ContainsAny(n, `/\`) {
			return fmt.Errorf("not a file name: %q", n)
		}
	}
	return nil
}

// planTransfer walks the selection and finds which destination files exist.
// Nothing is copied yet.
func (a *App) planTransfer(req transferRequest) (*transferPlan, error) {
	if err := checkNames(req.Names); err != nil {
		return nil, err
	}
	a.mu.Lock()
	busy := a.xfer.active
	a.mu.Unlock()
	if busy {
		return nil, errors.New("a transfer is running")
	}
	s, err := a.liveSession()
	if err != nil {
		return nil, err
	}

	p := &transferPlan{Upload: req.Upload, Samples: []string{}}
	if req.Upload {
		src, err := cleanLocalDir(a.cfg.LocalDir, req.SrcDir, "")
		if err != nil {
			return nil, err
		}
		dst, err := cleanRemoteDir(a.cfg.RemoteDir, req.DstDir, "")
		if err != nil {
			return nil, err
		}
		p.DstDir = dst
		if err := a.walkLocal(p, src, dst, req.Names); err != nil {
			return nil, err
		}
		if err := a.markRemoteExisting(s, p); err != nil {
			return nil, err
		}
	} else {
		src, err := cleanRemoteDir(a.cfg.RemoteDir, req.SrcDir, "")
		if err != nil {
			return nil, err
		}
		dst, err := cleanLocalDir(a.cfg.LocalDir, req.DstDir, "")
		if err != nil {
			return nil, err
		}
		p.DstDir = dst
		if err := walkRemote(s, p, src, dst, req.Names); err != nil {
			return nil, err
		}
		for _, r := range p.refused {
			a.addLog("warn", "Manual download: %s: not a safe local name; skipped", r)
		}
		markLocalExisting(p)
	}

	for _, it := range p.items {
		p.Files++
		p.Bytes += it.size
		if !it.exists {
			continue
		}
		p.Existing++
		if len(p.Samples) < maxSamples {
			p.Samples = append(p.Samples, it.dst)
		}
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.xfer.active {
		return nil, errors.New("a transfer is running")
	}
	a.xfer.nextID++
	p.ID = a.xfer.nextID
	a.xfer.plan = p
	return p, nil
}

func (a *App) walkLocal(p *transferPlan, srcDir, dstDir string, names []string) error {
	for _, name := range names {
		root := filepath.Join(srcDir, name)
		fi, err := os.Lstat(root)
		if err != nil {
			return err
		}
		if fi.Mode().IsRegular() {
			p.items = append(p.items, transferItem{src: root, dst: path.Join(dstDir, name), size: fi.Size(), mtime: fi.ModTime()})
			continue
		}
		if !fi.IsDir() {
			p.Links++
			continue
		}
		err = filepath.WalkDir(root, func(q string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(srcDir, q)
			if err != nil {
				return err
			}
			dst := path.Join(dstDir, filepath.ToSlash(rel))
			if d.IsDir() {
				p.dirs = append(p.dirs, dst)
				return nil
			}
			if !d.Type().IsRegular() {
				p.Links++
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			p.items = append(p.items, transferItem{src: q, dst: dst, size: info.Size(), mtime: info.ModTime()})
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// downloadTarget gives the local path for a server path below srcDir. The
// names come from the server, and \ and : are plain name characters there.
// On Windows, ..\ in a name would put the file outside dstDir, and C:x would
// make an alternate data stream. filepath.Localize refuses those, empty and
// .. elements, and device names such as NUL. A path that is not below srcDir
// is refused too.
func downloadTarget(srcDir, dstDir, remote string) (string, bool) {
	rel, ok := strings.CutPrefix(remote, strings.TrimSuffix(srcDir, "/")+"/")
	if !ok || rel == "." {
		return "", false
	}
	local, err := filepath.Localize(rel)
	if err != nil {
		return "", false
	}
	return filepath.Join(dstDir, local), true
}

// safeName reports whether a name from a server listing is one plain name.
// pkg/sftp keeps only the last element of a listed name, so x/.. arrives as
// "..", and the walker's path.Join steps up one folder before downloadTarget
// sees the path. So the name is checked by itself too.
func safeName(name string) bool {
	if name == "." || strings.Contains(name, "/") {
		return false
	}
	_, err := filepath.Localize(name)
	return err == nil
}

func walkRemote(s *session, p *transferPlan, srcDir, dstDir string, names []string) error {
	for _, name := range names {
		root := path.Join(srcDir, name)
		fi, err := s.sftp.Lstat(root)
		if err != nil {
			return err
		}
		if fi.Mode().IsRegular() {
			dst, ok := downloadTarget(srcDir, dstDir, root)
			if !ok {
				p.refused = append(p.refused, root)
				continue
			}
			p.items = append(p.items, transferItem{src: root, dst: dst, size: fi.Size(), mtime: fi.ModTime()})
			continue
		}
		if !fi.IsDir() {
			p.Links++
			continue
		}
		// The walker uses lstat, so server symlinks are listed, not followed.
		w := s.sftp.Walk(root)
		for w.Step() {
			if err := w.Err(); err != nil {
				return err
			}
			st := w.Stat()
			dst, ok := downloadTarget(srcDir, dstDir, w.Path())
			if !ok || !safeName(st.Name()) {
				p.refused = append(p.refused, w.Path())
				// SkipDir does nothing for a file. A refused folder is not
				// read, so nothing under it is downloaded.
				w.SkipDir()
				continue
			}
			if st.IsDir() {
				p.dirs = append(p.dirs, dst)
				continue
			}
			if !st.Mode().IsRegular() {
				p.Links++
				continue
			}
			p.items = append(p.items, transferItem{src: w.Path(), dst: dst, size: st.Size(), mtime: st.ModTime()})
		}
	}
	return nil
}

// markRemoteExisting reads each destination folder once instead of one stat
// per file.
func (a *App) markRemoteExisting(s *session, p *transferPlan) error {
	byDir := map[string][]int{}
	for i, it := range p.items {
		d := path.Dir(it.dst)
		byDir[d] = append(byDir[d], i)
	}
	dirs := make(chan string)
	var mu sync.Mutex
	var firstErr error
	var wg sync.WaitGroup
	for i := 0; i < a.cfg.ParallelChecks; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for d := range dirs {
				entries, err := s.sftp.ReadDir(d)
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				if err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = fmt.Errorf("%s: %w", d, err)
					}
					mu.Unlock()
					continue
				}
				have := map[string]bool{}
				for _, e := range entries {
					have[e.Name()] = true
				}
				mu.Lock()
				for _, i := range byDir[d] {
					p.items[i].exists = have[path.Base(p.items[i].dst)]
				}
				mu.Unlock()
			}
		}()
	}
	for d := range byDir {
		dirs <- d
	}
	close(dirs)
	wg.Wait()
	return firstErr
}

func markLocalExisting(p *transferPlan) {
	for i := range p.items {
		if _, err := os.Lstat(p.items[i].dst); err == nil {
			p.items[i].exists = true
		}
	}
}

// startTransfer runs the plan the page showed. With overwrite false, files
// that exist at the destination are skipped.
func (a *App) startTransfer(id int, overwrite bool) error {
	s, err := a.liveSession()
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	p := a.xfer.plan
	if p == nil || p.ID != id {
		return errors.New("the selection changed; start the transfer again")
	}
	if a.xfer.active {
		return errors.New("a transfer is running")
	}
	a.xfer.plan = nil

	var items []transferItem
	var bytes int64
	for _, it := range p.items {
		if it.exists && !overwrite {
			continue
		}
		items = append(items, it)
		bytes += it.size
	}
	a.xfer.active = true
	a.xfer.kind = "download"
	if p.Upload {
		a.xfer.kind = "upload"
	}
	a.xfer.cancel = false
	a.xfer.done = 0
	a.xfer.total = len(items)
	a.xfer.bytes = 0
	a.xfer.totalBytes = bytes
	go a.runTransfer(s, p, items, len(p.items)-len(items))
	return nil
}

func (a *App) cancelTransfer() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.xfer.active {
		a.xfer.cancel = true
	}
}

func (a *App) addXferBytes(n int64) {
	a.mu.Lock()
	a.xfer.bytes += n
	a.mu.Unlock()
}

func (a *App) xferCancelled() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.xfer.cancel
}

func (a *App) runTransfer(s *session, p *transferPlan, items []transferItem, skipped int) {
	start := time.Now()
	verb := "download"
	kind := "down"
	if p.Upload {
		verb = "upload"
		kind = "up"
	}

	var mu sync.Mutex
	var lost error
	failed := 0
	sent := 0
	var sentBytes int64
	// stop reports whether the error ends the transfer. A file error is
	// logged and the transfer goes on; anything else is a lost connection.
	stop := func(target string, err error) bool {
		if isFileError(s, err) {
			a.addLog("error", "Manual %s: %s: %v", verb, target, err)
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

	// Folders first, so empty folders are copied too.
	for _, d := range p.dirs {
		if a.xferCancelled() || s.isDead() {
			break
		}
		var err error
		if p.Upload {
			err = s.ensureDir(d)
		} else if e := os.MkdirAll(d, 0o755); e != nil {
			err = localError{e}
		}
		if err != nil && stop(d, err) {
			break
		}
	}

	work := make(chan transferItem)
	var wg sync.WaitGroup
	for i := 0; i < a.cfg.ParallelUploads; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for it := range work {
				var err error
				if p.Upload {
					_, err = s.upload(it.src, it.dst, a.match.isText(it.dst), false, it.mtime, a.cfg.PreserveTime, a.addXferBytes)
				} else {
					err = s.download(it.src, it.dst, it.mtime, a.cfg.PreserveTime, a.addXferBytes)
				}
				a.mu.Lock()
				a.xfer.done++
				a.mu.Unlock()
				if err != nil {
					stop(it.dst, err)
					continue
				}
				a.addLog(kind, "%s", it.dst)
				mu.Lock()
				sent++
				sentBytes += it.size
				mu.Unlock()
			}
		}()
	}
	for _, it := range items {
		if a.xferCancelled() || s.isDead() {
			break
		}
		work <- it
	}
	close(work)
	wg.Wait()

	a.mu.Lock()
	defer a.mu.Unlock()
	cancelled := a.xfer.cancel
	a.xfer = transferState{nextID: a.xfer.nextID}

	text := fmt.Sprintf("Manual %s to %s: %s (%s) in %s", verb, p.DstDir, countOf(sent, "file"), formatBytes(sentBytes), time.Since(start).Round(100*time.Millisecond))
	if skipped > 0 {
		text += fmt.Sprintf(", %s already there skipped", countOf(skipped, "file"))
	}
	if p.Links > 0 {
		text += fmt.Sprintf(", %s skipped", countOf(p.Links, "symlink"))
	}
	if failed > 0 {
		text += fmt.Sprintf(", %d failed", failed)
	}
	notSent := len(items) - sent - failed
	if lost != nil {
		a.addLogLocked("warn", "%s; stopped, connection lost (%v), %s not sent", text, lost, countOf(notSent, "file"))
		return
	}
	if cancelled && notSent > 0 {
		a.addLogLocked("warn", "%s; cancelled, %s not sent", text, countOf(notSent, "file"))
		return
	}
	a.addLogLocked("info", "%s", text)
}

// download writes to a temp file next to the target, then renames it into
// place, so the watcher never sees half a file. The rename replaces a file
// that is already there.
func (s *session) download(remote, local string, mtime time.Time, preserveTime bool, progress func(int64)) error {
	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		return localError{err}
	}
	rf, err := s.sftp.Open(remote)
	if err != nil {
		return err
	}
	defer rf.Close()

	tmp := local + downloadSuffix
	f, err := os.Create(tmp)
	if err != nil {
		return localError{err}
	}
	cw := &countingWriter{w: f, progress: progress}
	_, err = rf.WriteTo(cw)
	if cerr := f.Close(); err == nil && cerr != nil {
		err = localError{cerr}
	}
	if err == nil && preserveTime {
		if e := os.Chtimes(tmp, mtime, mtime); e != nil {
			err = localError{e}
		}
	}
	if err == nil {
		if e := os.Rename(tmp, local); e != nil {
			err = localError{e}
		}
	}
	if err != nil {
		progress(-cw.n)
		os.Remove(tmp)
		return err
	}
	return nil
}

type countingWriter struct {
	w        io.Writer
	n        int64
	progress func(int64)
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	if n > 0 {
		c.n += int64(n)
		c.progress(int64(n))
	}
	if err != nil {
		err = localError{err}
	}
	return n, err
}
