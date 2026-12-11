package main

import (
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pkg/sftp"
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

// linkLister adds symlink resolution to RealPath on the in-memory server,
// which otherwise returns the path as given, existing or not. OpenSSH resolves symlinks there,
// and the delete guard depends on it. RealPath of fail is an error.
type linkLister struct {
	memLister
	fail string
}

type memLister interface {
	sftp.FileLister
	sftp.LstatFileLister
	sftp.ReadlinkFileLister
}

func (l linkLister) RealPath(p string) (string, error) {
	if p == l.fail {
		return "", os.ErrPermission
	}
	out := "/"
	parts := strings.Split(strings.Trim(path.Clean(p), "/"), "/")
	for hops := 0; len(parts) > 0; {
		next := path.Join(out, parts[0])
		parts = parts[1:]
		target, err := l.Readlink(next)
		if err != nil {
			out = next
			continue
		}
		if hops++; hops > 10 {
			return "", errors.New("too many symlinks")
		}
		if !path.IsAbs(target) {
			target = path.Join(out, target)
		}
		parts = append(strings.Split(strings.Trim(target, "/"), "/"), parts...)
		out = "/"
	}
	// Like OpenSSH, a path that is not there is an error.
	if _, err := l.Lstat(sftp.NewRequest("Lstat", out)); err != nil {
		return "", err
	}
	return out, nil
}

func linkSession(t *testing.T, fail string) *session {
	t.Helper()
	h := sftp.InMemHandler()
	h.FileList = linkLister{memLister: h.FileList.(memLister), fail: fail}
	return memSessionWith(t, h)
}

// A folder opened through a server symlink must not get around Never delete
// (issue #19): the check also runs on the resolved path.
func TestRemoteDeleteThroughSymlink(t *testing.T) {
	s := linkSession(t, "")
	a := testApp(t, s)
	a.cfg.RemoteDir = "/srv/main"
	a.cfg.DeleteProtect = []string{"storage/"}
	if err := s.sftp.MkdirAll("/srv/main/storage/app/public"); err != nil {
		t.Fatal(err)
	}
	if err := s.sftp.MkdirAll("/srv/main/public"); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"/srv/main/storage/app/public/photo.jpg", "/srv/main/public/index.php"} {
		w, err := s.sftp.Create(f)
		if err != nil {
			t.Fatal(err)
		}
		w.Close()
	}
	if err := s.sftp.Symlink("/srv/main/storage/app/public", "/srv/main/public/storage"); err != nil {
		t.Fatal(err)
	}

	_, err := a.planDelete(deleteRequest{Remote: true, Dir: "/srv/main/public/storage", Names: []string{"photo.jpg"}})
	if err == nil || !strings.Contains(err.Error(), "Never delete") {
		t.Fatalf("delete inside a symlink to a protected folder: err %v", err)
	}
	if _, err := s.sftp.Lstat("/srv/main/storage/app/public/photo.jpg"); err != nil {
		t.Fatalf("protected file is gone: %v", err)
	}

	// The symlink itself is not under Never delete: it is removed, and what
	// it points at stays.
	p, err := a.planDelete(deleteRequest{Remote: true, Dir: "/srv/main/public", Names: []string{"storage"}})
	if err != nil {
		t.Fatalf("delete of the symlink itself: %v", err)
	}
	if p.Files != 1 || p.Dirs != 0 {
		t.Fatalf("plan: %d files, %d folders; want 1, 0", p.Files, p.Dirs)
	}
	if err := a.startDelete(p.ID); err != nil {
		t.Fatal(err)
	}
	waitTransfer(t, a)
	if _, err := s.sftp.Lstat("/srv/main/public/storage"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("symlink still there: %v", err)
	}
	if _, err := s.sftp.Lstat("/srv/main/storage/app/public/photo.jpg"); err != nil {
		t.Fatalf("symlink target is gone: %v", err)
	}
}

// A remote folder that is itself a symlink still matches its Never delete
// paths when they are reached by the resolved path.
func TestRemoteDeleteSymlinkedRemoteDir(t *testing.T) {
	s := linkSession(t, "")
	a := testApp(t, s)
	a.cfg.RemoteDir = "/srv/main"
	a.cfg.DeleteProtect = []string{"lib/"}
	for _, d := range []string{"/data/main/lib", "/srv"} {
		if err := s.sftp.MkdirAll(d); err != nil {
			t.Fatal(err)
		}
	}
	w, err := s.sftp.Create("/data/main/lib/core.php")
	if err != nil {
		t.Fatal(err)
	}
	w.Close()
	if err := s.sftp.Symlink("/data/main", "/srv/main"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.planDelete(deleteRequest{Remote: true, Dir: "/data/main/lib", Names: []string{"core.php"}}); err == nil {
		t.Fatal("protected file reached by the resolved remote folder was planned")
	}
}

func TestRemoteDeleteRealPathFailRefuses(t *testing.T) {
	// The shown folder, then the remote folder, cannot be resolved.
	for _, fail := range []string{"/srv/x", "/srv"} {
		s := linkSession(t, fail)
		a := testApp(t, s)
		if err := s.sftp.MkdirAll("/srv/x"); err != nil {
			t.Fatal(err)
		}
		w, err := s.sftp.Create("/srv/x/a.txt")
		if err != nil {
			t.Fatal(err)
		}
		w.Close()
		if _, err := a.planDelete(deleteRequest{Remote: true, Dir: "/srv/x", Names: []string{"a.txt"}}); err == nil {
			t.Fatalf("%s unresolved: delete was planned", fail)
		}
		if e := lastLog(a); e.Kind != "warn" || !strings.Contains(e.Text, "cannot resolve "+fail) {
			t.Fatalf("%s unresolved: log %+v", fail, e)
		}
	}
}

// A Never delete path that is itself a symlink protects what it points at,
// also when that is reached by another name.
func TestRemoteDeleteProtectedSymlinkAlias(t *testing.T) {
	s := linkSession(t, "")
	a := testApp(t, s)
	a.cfg.RemoteDir = "/srv/main"
	a.cfg.DeleteProtect = []string{"storage/"}
	for _, d := range []string{"/srv/main/shared", "/srv/main/public"} {
		if err := s.sftp.MkdirAll(d); err != nil {
			t.Fatal(err)
		}
	}
	w, err := s.sftp.Create("/srv/main/shared/photo.jpg")
	if err != nil {
		t.Fatal(err)
	}
	w.Close()
	for _, link := range []string{"/srv/main/storage", "/srv/main/public/storage"} {
		if err := s.sftp.Symlink("/srv/main/shared", link); err != nil {
			t.Fatal(err)
		}
	}
	for _, req := range []deleteRequest{
		{Remote: true, Dir: "/srv/main/public/storage", Names: []string{"photo.jpg"}},
		{Remote: true, Dir: "/srv/main/shared", Names: []string{"photo.jpg"}},
		{Remote: true, Dir: "/srv/main", Names: []string{"shared"}},
	} {
		if _, err := a.planDelete(req); err == nil || !strings.Contains(err.Error(), "Never delete path storage/") {
			t.Errorf("%s %v: err %v", req.Dir, req.Names, err)
		}
	}
	// Never delete ignores case: a rule written "STORAGE" still finds the
	// link named "storage" on the server and protects its target.
	a.cfg.DeleteProtect = []string{"STORAGE"}
	if _, err := a.planDelete(deleteRequest{Remote: true, Dir: "/srv/main/shared", Names: []string{"photo.jpg"}}); err == nil || !strings.Contains(err.Error(), "Never delete path STORAGE/") {
		t.Errorf("rule in other case: err %v", err)
	}
	// Both spellings can exist on a case-sensitive server; each is protected.
	if err := s.sftp.MkdirAll("/srv/main/other"); err != nil {
		t.Fatal(err)
	}
	if err := s.sftp.Symlink("/srv/main/other", "/srv/main/Storage"); err != nil {
		t.Fatal(err)
	}
	a.cfg.DeleteProtect = []string{"storage/"}
	if _, err := a.planDelete(deleteRequest{Remote: true, Dir: "/srv/main", Names: []string{"other"}}); err == nil || !strings.Contains(err.Error(), "Never delete path storage/") {
		t.Errorf("second spelling: err %v", err)
	}
	// A nested rule follows a symlinked folder in the middle: "Storage" leads
	// to /srv/main/other, where "Cache" is.
	if err := s.sftp.MkdirAll("/srv/main/other/Cache"); err != nil {
		t.Fatal(err)
	}
	if err := s.sftp.Symlink("/srv/main/other/Cache", "/srv/main/public/cache"); err != nil {
		t.Fatal(err)
	}
	w, err = s.sftp.Create("/srv/main/other/Cache/page.html")
	if err != nil {
		t.Fatal(err)
	}
	w.Close()
	a.cfg.DeleteProtect = []string{"storage/cache/"}
	if _, err := a.planDelete(deleteRequest{Remote: true, Dir: "/srv/main/public/cache", Names: []string{"page.html"}}); err == nil || !strings.Contains(err.Error(), "Never delete path storage/cache/") {
		t.Errorf("nested rule through a symlinked folder: err %v", err)
	}
	// A rule for a path that is not on the server, or for a symlink that
	// points at nothing, does not stop other deletes.
	if err := s.sftp.Symlink("/nowhere", "/srv/main/dangling"); err != nil {
		t.Fatal(err)
	}
	a.cfg.DeleteProtect = []string{"storage/", "missing/deeper", "dangling"}

	// The second link is not a Never delete path: it is only unlinked.
	if _, err := a.planDelete(deleteRequest{Remote: true, Dir: "/srv/main/public", Names: []string{"storage"}}); err != nil {
		t.Errorf("delete of the unprotected link: %v", err)
	}
}

// The remote folder is resolved for every plan, so a deployment symlink
// pointed at a new release is seen.
func TestRemoteDeleteRepointedRemoteDir(t *testing.T) {
	s := linkSession(t, "")
	a := testApp(t, s)
	a.cfg.RemoteDir = "/srv/main"
	a.cfg.DeleteProtect = []string{"lib/"}
	for _, d := range []string{"/data/r1/tmp", "/data/r2/lib", "/srv"} {
		if err := s.sftp.MkdirAll(d); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"/data/r1/tmp/a.txt", "/data/r2/lib/core.php"} {
		w, err := s.sftp.Create(f)
		if err != nil {
			t.Fatal(err)
		}
		w.Close()
	}
	if err := s.sftp.Symlink("/data/r1", "/srv/main"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.planDelete(deleteRequest{Remote: true, Dir: "/data/r1/tmp", Names: []string{"a.txt"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.sftp.Remove("/srv/main"); err != nil {
		t.Fatal(err)
	}
	if err := s.sftp.Symlink("/data/r2", "/srv/main"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.planDelete(deleteRequest{Remote: true, Dir: "/data/r2/lib", Names: []string{"core.php"}}); err == nil {
		t.Fatal("protected file in the new release was planned")
	}
}

// A watched deletion of only folders is held when the limit is 0, which the
// settings describe as "always ask" (issue #19). Above 0 the limit counts
// files, so the same batch goes ahead.
func TestWatchFolderOnlyDeleteHold(t *testing.T) {
	for _, limit := range []int{0, 5} {
		s := memSession(t)
		a := testApp(t, s)
		a.cfg.DeleteEnabled = true
		a.cfg.DeleteDirs = []string{"app"}
		a.cfg.ProtectGitignored = false
		a.cfg.DeleteConfirmOver = limit
		if err := s.sftp.MkdirAll("/srv/app/old"); err != nil {
			t.Fatal(err)
		}
		if err := a.deleteOrReview(s, nil, []string{"app/old"}, nil, "watch"); err != nil {
			t.Fatal(err)
		}
		_, statErr := s.sftp.Lstat("/srv/app/old")
		a.mu.Lock()
		held := a.reviewDirs["app/old"]
		a.mu.Unlock()
		if limit == 0 {
			if !held || statErr != nil {
				t.Errorf("limit 0: held %v, stat %v; want held and still on the server", held, statErr)
			}
			if text := lastLog(a).Text; !strings.Contains(text, "1 empty folder to remove") {
				t.Errorf("limit 0: log %q", text)
			}
			continue
		}
		if held || !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("limit %d: held %v, stat %v; want removed", limit, held, statErr)
		}
	}
}
