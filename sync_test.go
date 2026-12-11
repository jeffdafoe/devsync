package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// makeLink creates a symlink, or skips the test when Windows refuses
// because the user lacks the symlink privilege.
func makeLink(t *testing.T, target, link string) {
	t.Helper()
	err := os.Symlink(target, link)
	if err == nil {
		return
	}
	// ERROR_PRIVILEGE_NOT_HELD: Windows allows symlinks only with Developer
	// Mode on or from an elevated (admin) process.
	if runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(1314)) {
		t.Skipf("cannot create a symlink; turn on Developer Mode or run as admin: %v", err)
	}
	t.Fatal(err)
}

func remoteExists(t *testing.T, s *session, p string) bool {
	t.Helper()
	_, err := s.sftp.Lstat(p)
	if err == nil {
		return true
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lstat %s: %v", p, err)
	}
	return false
}

func countLogs(a *App, text string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, e := range a.log {
		if strings.Contains(e.Text, text) {
			n++
		}
	}
	return n
}

// The watcher must not upload what a local link points to: the target can
// be outside LocalDir.
func TestProcessOneSkipsLinks(t *testing.T) {
	s := memSession(t)
	a := testApp(t, s)
	mtime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "secret.txt"), "secret", mtime)
	writeFile(t, filepath.Join(a.cfg.LocalDir, "plain.txt"), "plain", mtime)
	makeLink(t, filepath.Join(outside, "secret.txt"), filepath.Join(a.cfg.LocalDir, "filelink.txt"))
	makeLink(t, outside, filepath.Join(a.cfg.LocalDir, "dirlink"))

	jobs := []job{
		{rel: "plain.txt"},
		{rel: "filelink.txt"},
		{rel: "dirlink", created: true},
	}
	// Twice: a link is logged on the first pass only.
	for range 2 {
		for _, j := range jobs {
			if err := a.processOne(s, j); err != nil {
				t.Fatalf("%s: %v", j.rel, err)
			}
		}
	}

	if !remoteExists(t, s, "/srv/plain.txt") {
		t.Fatal("regular file was not uploaded")
	}
	for _, p := range []string{"/srv/filelink.txt", "/srv/dirlink", "/srv/dirlink/secret.txt"} {
		if remoteExists(t, s, p) {
			t.Errorf("%s was uploaded through a local link", p)
		}
	}
	for _, rel := range []string{"filelink.txt", "dirlink"} {
		if n := countLogs(a, rel+": symlink, not uploaded"); n != 1 {
			t.Errorf("%s: logged %d times, want 1", rel, n)
		}
	}
}

// A path git stores as a symlink can be checked out as a real link
// (core.symlinks=true). syncSymlink reads the local file to get the target,
// and on a real link that read returns the content of the file it points
// to. A real git-tracked link must not be read through, uploaded, or have
// its target's content logged.
func TestProcessOneSkipsRealGitSymlink(t *testing.T) {
	s := memSession(t)
	a := testApp(t, s)
	if !a.cfg.SkipGitSymlinks || !a.cfg.CreateSymlinks {
		t.Fatal("test needs SkipGitSymlinks and CreateSymlinks on")
	}
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "secret.txt"), "secret-content", time.Now())
	makeLink(t, filepath.Join(outside, "secret.txt"), filepath.Join(a.cfg.LocalDir, "gitlink"))
	a.git.mu.Lock()
	a.git.symlinks["gitlink"] = true
	a.git.mu.Unlock()

	if err := a.processOne(s, job{rel: "gitlink"}); err != nil {
		t.Fatal(err)
	}
	if remoteExists(t, s, "/srv/gitlink") {
		t.Error("/srv/gitlink was created from a real local link")
	}
	if n := countLogs(a, "secret-content"); n != 0 {
		t.Error("the link target's content appears in the log")
	}
}

// A junction needs no privilege on Windows, so this case always runs there.
// Lstat reports it as ModeIrregular, not as a folder, so it is not walked.
func TestProcessOneSkipsJunction(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("junctions are Windows only")
	}
	s := memSession(t)
	a := testApp(t, s)
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "secret.txt"), "secret", time.Now())
	junction := filepath.Join(a.cfg.LocalDir, "junction")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", junction, outside).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J: %v: %s", err, out)
	}

	if err := a.processOne(s, job{rel: "junction", created: true}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/srv/junction", "/srv/junction/secret.txt"} {
		if remoteExists(t, s, p) {
			t.Errorf("%s was uploaded through a junction", p)
		}
	}
}
