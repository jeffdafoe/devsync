package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRemoteDelete(t *testing.T) {
	s := memSession(t)
	a := testApp(t, s)
	for _, d := range []string{"/srv/x/a/b", "/srv/x/empty"} {
		if err := s.sftp.MkdirAll(d); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"/srv/x/a/one.txt", "/srv/x/a/b/two.txt", "/srv/x/top.txt", "/srv/x/keep.txt"} {
		w, err := s.sftp.Create(f)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte("data"))
		w.Close()
	}

	p, err := a.planDelete(deleteRequest{Remote: true, Dir: "/srv/x", Names: []string{"a", "empty", "top.txt"}})
	if err != nil {
		t.Fatal(err)
	}
	if p.Files != 3 || p.Dirs != 3 {
		t.Fatalf("plan: %d files, %d folders; want 3, 3", p.Files, p.Dirs)
	}
	if err := a.startDelete(p.ID); err != nil {
		t.Fatal(err)
	}
	waitTransfer(t, a)
	if errs := errorTexts(a); len(errs) > 0 {
		t.Fatalf("delete errors: %v", errs)
	}
	got, err := a.listRemote("/srv/x", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Entries) != 1 || got.Entries[0].Name != "keep.txt" {
		t.Fatalf("left on server: %v", got.Entries)
	}
	if text := lastLog(a).Text; !strings.Contains(text, "3 files and 3 folders removed") {
		t.Fatalf("summary: %q", text)
	}
	if err := a.startDelete(p.ID); err == nil {
		t.Fatal("a used plan was started again")
	}
}

func TestRemoteProtected(t *testing.T) {
	a := testApp(t, memSession(t))
	a.cfg.RemoteDir = "/srv/www/main"
	a.cfg.DeleteProtect = []string{"lib/local/", `deploy\`}
	cases := map[string]bool{
		"/":                            true,
		"/srv":                         true,
		"/srv/www/main":                true,
		"/srv/www/main/lib":            true, // holds lib/local
		"/srv/www/main/lib/local":      true,
		"/srv/www/main/Lib/Local/x.pm": true,
		"/srv/www/main/deploy/certs":   true,
		"/srv/www/main/lib/php":        false,
		"/srv/www/main/lib/localx":     false,
		"/srv/www/mainx":               false,
		"/home/someone/scratch":        false,
	}
	for p, want := range cases {
		if got := a.remoteProtected(p) != ""; got != want {
			t.Errorf("%s: protected %v, want %v", p, got, want)
		}
	}
}

func TestRemoteDeleteRefusedIsLogged(t *testing.T) {
	a := testApp(t, memSession(t))
	a.cfg.DeleteProtect = []string{"lib/local/"}
	if _, err := a.planDelete(deleteRequest{Remote: true, Dir: "/srv/lib", Names: []string{"local"}}); err == nil {
		t.Fatal("protected path was planned")
	}
	if e := lastLog(a); e.Kind != "warn" || !strings.Contains(e.Text, "refused") {
		t.Fatalf("log: %+v", e)
	}
}

func TestLocalProtected(t *testing.T) {
	a := testApp(t, memSession(t))
	a.cfg.LocalDir = `C:\work\dev\main`
	cases := map[string]bool{
		`C:\`:                   true,
		`C:\work`:               true,
		`c:\work\dev\MAIN`:      true,
		`C:\work\dev\main\app`:  false,
		`C:\work\dev\mainx`:     false,
		`C:\temp\something.txt`: false,
	}
	for p, want := range cases {
		if got := a.localProtected(p) != ""; got != want {
			t.Errorf("%s: protected %v, want %v", p, got, want)
		}
	}
}

func TestLocalDeletePlanCounts(t *testing.T) {
	a := testApp(t, memSession(t))
	dir := filepath.Join(a.cfg.LocalDir, "work")
	writeFile(t, filepath.Join(dir, "d", "e", "f.txt"), "12345", time.Now())
	writeFile(t, filepath.Join(dir, "g.txt"), "1", time.Now())
	p, err := a.planDelete(deleteRequest{Remote: false, Dir: dir, Names: []string{"d", "g.txt"}})
	if err != nil {
		t.Fatal(err)
	}
	if p.Files != 2 || p.Dirs != 2 || p.Bytes != 6 {
		t.Fatalf("plan: %d files, %d folders, %d bytes; want 2, 2, 6", p.Files, p.Dirs, p.Bytes)
	}
}

// TestRecycle moves real files to the Recycle Bin, so it runs only when
// DEVSYNC_RECYCLE_TEST=1.
func TestRecycle(t *testing.T) {
	if os.Getenv("DEVSYNC_RECYCLE_TEST") != "1" {
		t.Skip("set DEVSYNC_RECYCLE_TEST=1 to move test files to the Recycle Bin")
	}
	dir := t.TempDir()
	one := filepath.Join(dir, "devsync-recycle-test-1.txt")
	two := filepath.Join(dir, "devsync recycle test folder")
	keep := filepath.Join(dir, "devsync-recycle-keep.txt")
	writeFile(t, one, "1", time.Now())
	writeFile(t, filepath.Join(two, "inner.txt"), "2", time.Now())
	writeFile(t, keep, "3", time.Now())

	aborted, err := recycle(0, []string{one, two})
	if err != nil || aborted {
		t.Fatalf("recycle: aborted %v, err %v", aborted, err)
	}
	for _, p := range []string{one, two} {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s still there: %v", p, err)
		}
	}
	if _, err := os.Lstat(keep); err != nil {
		t.Errorf("unselected file is gone: %v", err)
	}
}
