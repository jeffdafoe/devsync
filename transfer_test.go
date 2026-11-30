package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pkg/sftp"
)

// memSession is a session on pkg/sftp's in-memory server, so the transfer
// code runs without a real host.
func memSession(t *testing.T) *session {
	t.Helper()
	cr, sw := io.Pipe()
	sr, cw := io.Pipe()
	srv := sftp.NewRequestServer(struct {
		io.Reader
		io.WriteCloser
	}{sr, sw}, sftp.InMemHandler())
	go srv.Serve()
	c, err := sftp.NewClientPipe(cr, cw)
	if err != nil {
		t.Fatal(err)
	}
	// The client's reader ends only when the server side of the pipe closes.
	t.Cleanup(func() {
		srv.Close()
		cr.Close()
		c.Close()
	})
	return &session{sftp: c, dead: make(chan struct{})}
}

func testApp(t *testing.T, s *session) *App {
	t.Helper()
	cfg := defaultConfig()
	cfg.LocalDir = t.TempDir()
	cfg.RemoteDir = "/srv"
	cfg.ParallelUploads = 2
	a := newApp(cfg)
	a.sess = s
	return a
}

func writeFile(t *testing.T, p, text string, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func waitTransfer(t *testing.T, a *App) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		a.mu.Lock()
		active := a.xfer.active
		a.mu.Unlock()
		if !active {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("transfer did not end")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func lastLog(a *App) logEntry {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.log[len(a.log)-1]
}

func errorTexts(a *App) []string {
	var out []string
	for _, e := range a.errorList() {
		out = append(out, e.Text)
	}
	return out
}

func TestUploadThenDownload(t *testing.T) {
	s := memSession(t)
	a := testApp(t, s)
	mtime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	src := filepath.Join(a.cfg.LocalDir, "src")
	writeFile(t, filepath.Join(src, "app", "a.php"), "line1\r\nline2\r\n", mtime)
	writeFile(t, filepath.Join(src, "app", "img.bin"), "x\r\ny", mtime)
	writeFile(t, filepath.Join(src, "top.txt"), "top", mtime)
	if err := os.MkdirAll(filepath.Join(src, "app", "empty"), 0o755); err != nil {
		t.Fatal(err)
	}

	p, err := a.planTransfer(transferRequest{Upload: true, SrcDir: src, Names: []string{"app", "top.txt"}, DstDir: "/srv/dst"})
	if err != nil {
		t.Fatal(err)
	}
	if p.Files != 3 || p.Existing != 0 {
		t.Fatalf("plan: %d files, %d existing; want 3, 0", p.Files, p.Existing)
	}
	if err := a.startTransfer(p.ID, true); err != nil {
		t.Fatal(err)
	}
	waitTransfer(t, a)
	if errs := errorTexts(a); len(errs) > 0 {
		t.Fatalf("upload errors: %v", errs)
	}

	got, err := a.listRemote("/srv/dst/app", "")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range got.Entries {
		names = append(names, e.Name)
	}
	if strings.Join(names, ",") != "empty,a.php,img.bin" {
		t.Fatalf("remote listing: %v", names)
	}
	if got.Parent != "/srv/dst" {
		t.Fatalf("parent: %q", got.Parent)
	}

	// Text mask converts CRLF; other files are sent as they are.
	readRemote := func(p string) string {
		f, err := s.sftp.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		b, _ := io.ReadAll(f)
		return string(b)
	}
	if got := readRemote("/srv/dst/app/a.php"); got != "line1\nline2\n" {
		t.Fatalf("a.php on server: %q", got)
	}
	if got := readRemote("/srv/dst/app/img.bin"); got != "x\r\ny" {
		t.Fatalf("img.bin on server: %q", got)
	}

	// A second upload finds all three files.
	p, err = a.planTransfer(transferRequest{Upload: true, SrcDir: src, Names: []string{"app", "top.txt"}, DstDir: "/srv/dst"})
	if err != nil {
		t.Fatal(err)
	}
	if p.Existing != 3 || len(p.Samples) != 3 {
		t.Fatalf("second plan: %d existing, %d samples; want 3, 3", p.Existing, len(p.Samples))
	}
	if err := a.startTransfer(p.ID, false); err != nil {
		t.Fatal(err)
	}
	waitTransfer(t, a)
	if text := lastLog(a).Text; !strings.Contains(text, ": 0 files") || !strings.Contains(text, "3 files already there skipped") {
		t.Fatalf("skip summary: %q", text)
	}

	// Download the folder back to a new local folder.
	out := filepath.Join(a.cfg.LocalDir, "out")
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(out, "app", "a.php"), "old", time.Now())
	p, err = a.planTransfer(transferRequest{Upload: false, SrcDir: "/srv/dst", Names: []string{"app"}, DstDir: out})
	if err != nil {
		t.Fatal(err)
	}
	if p.Files != 2 || p.Existing != 1 {
		t.Fatalf("download plan: %d files, %d existing; want 2, 1", p.Files, p.Existing)
	}
	if err := a.startTransfer(p.ID, true); err != nil {
		t.Fatal(err)
	}
	waitTransfer(t, a)
	if errs := errorTexts(a); len(errs) > 0 {
		t.Fatalf("download errors: %v", errs)
	}
	b, err := os.ReadFile(filepath.Join(out, "app", "a.php"))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "line1\nline2\n" {
		t.Fatalf("downloaded a.php: %q", b)
	}
	if fi, err := os.Stat(filepath.Join(out, "app", "empty")); err != nil || !fi.IsDir() {
		t.Fatalf("empty folder not downloaded: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, "app", "a.php"+downloadSuffix)); !os.IsNotExist(err) {
		t.Fatalf("temp file left behind: %v", err)
	}
}

func TestStalePlanRefused(t *testing.T) {
	a := testApp(t, memSession(t))
	writeFile(t, filepath.Join(a.cfg.LocalDir, "f.txt"), "x", time.Now())
	p1, err := a.planTransfer(transferRequest{Upload: true, SrcDir: a.cfg.LocalDir, Names: []string{"f.txt"}, DstDir: "/srv"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.planTransfer(transferRequest{Upload: true, SrcDir: a.cfg.LocalDir, Names: []string{"f.txt"}, DstDir: "/srv"}); err != nil {
		t.Fatal(err)
	}
	if err := a.startTransfer(p1.ID, true); err == nil {
		t.Fatal("an old plan was started")
	}
}

func TestCheckNames(t *testing.T) {
	for _, bad := range [][]string{nil, {""}, {"."}, {".."}, {"a/b"}, {`a\b`}} {
		if checkNames(bad) == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if err := checkNames([]string{"a.txt", "dir"}); err != nil {
		t.Error(err)
	}
}

func TestCleanDirs(t *testing.T) {
	if d, err := cleanRemoteDir("/var/git", "", ""); err != nil || d != "/var/git" {
		t.Errorf("default remote: %q %v", d, err)
	}
	if d, err := cleanRemoteDir("/var/git", "/a/b/", ".."); err != nil || d != "/a" {
		t.Errorf("remote up: %q %v", d, err)
	}
	if _, err := cleanRemoteDir("/var/git", "relative", ""); err == nil {
		t.Error("relative remote path accepted")
	}
	if _, err := cleanLocalDir(`C:\x`, `relative`, ""); err == nil {
		t.Error("relative local path accepted")
	}
	if d, err := cleanLocalDir(`C:\x`, `C:\`, "temp"); err != nil || d != `C:\temp` {
		t.Errorf("local join: %q %v", d, err)
	}
}

func TestMatcherExcludesDownloadTemp(t *testing.T) {
	m := newMatcher(defaultConfig())
	if !m.eventExcluded("app/a.php" + downloadSuffix) {
		t.Error("watcher would upload a download temp file")
	}
	if m.eventExcluded("app/a.php") {
		t.Error("a normal file is excluded")
	}
}
