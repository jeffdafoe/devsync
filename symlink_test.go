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

// memLister is what the in-memory server's lister offers. Wrapping it in an
// interface with only FileLister would hide Lstat and Readlink.
type memLister interface {
	sftp.FileLister
	sftp.LstatFileLister
	sftp.ReadlinkFileLister
}

// realPathLister makes REALPATH follow symlinks for the paths in real, as a
// real server does. The in-memory server only cleans the path text.
type realPathLister struct {
	memLister
	real map[string]string
}

func (l realPathLister) RealPath(p string) (string, error) {
	if r, ok := l.real[p]; ok {
		return r, nil
	}
	return path.Clean(p), nil
}

func symlinkSession(t *testing.T, real map[string]string) *session {
	t.Helper()
	h := sftp.InMemHandler()
	h.FileList = realPathLister{h.FileList.(memLister), real}
	s := memSessionWith(t, h)
	if err := s.sftp.MkdirAll("/srv"); err != nil {
		t.Fatal(err)
	}
	return s
}

// gitLink writes the local file that git checks out for a symlink on Windows
// and runs syncSymlink on it.
func gitLink(t *testing.T, a *App, s *session, rel, target string) {
	t.Helper()
	writeFile(t, a.localPath(rel), target+"\n", time.Now())
	if err := a.syncSymlink(s, rel); err != nil {
		t.Fatalf("%s: %v", rel, err)
	}
}

func wantLink(t *testing.T, s *session, remote, target string) {
	t.Helper()
	got, err := s.sftp.ReadLink(remote)
	if err != nil {
		t.Fatalf("%s: not created: %v", remote, err)
	}
	if got != target {
		t.Fatalf("%s -> %q, want %q", remote, got, target)
	}
}

func wantRefused(t *testing.T, a *App, s *session, remote string) {
	t.Helper()
	if _, err := s.sftp.Lstat(remote); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s: created, or other error: %v", remote, err)
	}
	if e := lastLog(a); e.Kind != "warn" || !strings.Contains(e.Text, "symlink not created") {
		t.Fatalf("no warning: %+v", e)
	}
}

func TestSymlinkAbsoluteTargetRefused(t *testing.T) {
	s := symlinkSession(t, nil)
	a := testApp(t, s)
	gitLink(t, a, s, "keys", "/home/user/.ssh/authorized_keys")
	wantRefused(t, a, s, "/srv/keys")
	if !strings.Contains(lastLog(a).Text, "/home/user/.ssh/authorized_keys") {
		t.Errorf("warning does not name the resolved path: %s", lastLog(a).Text)
	}
}

func TestSymlinkEscapeRefused(t *testing.T) {
	s := symlinkSession(t, nil)
	a := testApp(t, s)
	gitLink(t, a, s, "a/up", "../../etc/passwd")
	wantRefused(t, a, s, "/srv/a/up")
	// The remote folder's own name does not make a sibling folder inside it.
	gitLink(t, a, s, "sibling", "../srv2/x")
	wantRefused(t, a, s, "/srv/sibling")
}

func TestSymlinkInTreeCreated(t *testing.T) {
	s := symlinkSession(t, nil)
	a := testApp(t, s)
	gitLink(t, a, s, "a/b/lib", "../../lib/x.php")
	wantLink(t, s, "/srv/a/b/lib", "../../lib/x.php")
	gitLink(t, a, s, "same", "./a")
	wantLink(t, s, "/srv/same", "./a")
	gitLink(t, a, s, "abs", "/srv/a/b")
	wantLink(t, s, "/srv/abs", "/srv/a/b")
	// A target that is itself a link inside the tree.
	gitLink(t, a, s, "via", "abs/lib")
	wantLink(t, s, "/srv/via", "abs/lib")
	for _, e := range a.log {
		if e.Kind == "warn" {
			t.Errorf("unexpected warning: %s", e.Text)
		}
	}
}

func TestSymlinkAllowedTargetCreated(t *testing.T) {
	s := symlinkSession(t, nil)
	a := testApp(t, s)
	a.cfg.SymlinkAllowedTargets = []string{"/opt/shared"}
	gitLink(t, a, s, "abs", "/opt/shared/storage")
	wantLink(t, s, "/srv/abs", "/opt/shared/storage")
	gitLink(t, a, s, "rel", "../opt/shared")
	wantLink(t, s, "/srv/rel", "../opt/shared")
	// The match is on whole path parts.
	gitLink(t, a, s, "other", "/opt/shared2")
	wantRefused(t, a, s, "/srv/other")
}

// The server resolves ".." after following symlinks. With y -> . the target
// y/.. cleans to the remote folder but reaches the folder above it.
func TestSymlinkDotDotAfterNameRefused(t *testing.T) {
	s := symlinkSession(t, nil)
	a := testApp(t, s)
	gitLink(t, a, s, "y", ".")
	wantLink(t, s, "/srv/y", ".")
	gitLink(t, a, s, "x", "y/..")
	wantRefused(t, a, s, "/srv/x")
	// The allow-list does not help: the resolved path is not known.
	a.cfg.SymlinkAllowedTargets = []string{"/"}
	gitLink(t, a, s, "x", "y/../srv")
	wantRefused(t, a, s, "/srv/x")
}

// A folder of the link can be an old server symlink: git had d -> . and later
// made d a folder, but devsync keeps the server link. Then d/x -> .. reaches
// the folder above the remote folder, though the path text says /srv.
func TestSymlinkFromLinkedFolderRefused(t *testing.T) {
	s := symlinkSession(t, nil)
	a := testApp(t, s)
	if err := s.sftp.Symlink(".", "/srv/d"); err != nil {
		t.Fatal(err)
	}
	gitLink(t, a, s, "d/x", "..")
	wantRefused(t, a, s, "/srv/x")
	gitLink(t, a, s, "d/e/x", "../lib")
	wantRefused(t, a, s, "/srv/e/x")
	// Without "..", the target stays under the linked folder, where uploads
	// go anyway.
	gitLink(t, a, s, "d/y", "lib")
	wantLink(t, s, "/srv/y", "lib") // the test server stores it through d
	// The same link in a plain folder stays in the tree.
	gitLink(t, a, s, "p/x", "..")
	wantLink(t, s, "/srv/p/x", "..")
}

// A remote folder that is a symlink, such as a "current" release link,
// accepts targets written with either path.
func TestSymlinkRemoteDirIsLink(t *testing.T) {
	s := symlinkSession(t, map[string]string{"/srv": "/data/release5"})
	if err := s.sftp.MkdirAll("/data/release5"); err != nil {
		t.Fatal(err)
	}
	a := testApp(t, s)
	gitLink(t, a, s, "a/up", "../lib")
	wantLink(t, s, "/srv/a/up", "../lib")
	gitLink(t, a, s, "abs", "/srv/lib")
	wantLink(t, s, "/srv/abs", "/srv/lib")
	gitLink(t, a, s, "a/out", "../../release4")
	wantRefused(t, a, s, "/srv/a/out")
}

// A server whose REALPATH only cleans the text leaves a symlinked remote
// folder, or a symlinked folder above it, unresolved. A climb above the
// remote folder would then start from the wrong parent, and an allow-list
// entry for the text path would approve a folder the server does not use.
func TestSymlinkAboveUnresolvedRootRefused(t *testing.T) {
	cases := []struct {
		name      string
		link      string // server symlink to /data/releases/5
		remoteDir string
		physical  string // where remoteDir really is
		stored    string // where the test server keeps remoteDir/shared
		// The test server cannot create a file below a symlinked folder
		// above remoteDir, so that case checks only the refusal.
		create bool
	}{
		{"remote folder", "/www/current", "/www/current", "/data/releases/5", "/data/releases/5/shared", true},
		{"folder above", "/www", "/www/site", "/data/releases/5/site", "/data/releases/5/site/shared", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setup := func(real map[string]string) (*App, *session) {
				s := symlinkSession(t, real)
				for _, dir := range []string{"/data/releases/5", path.Dir(c.link)} {
					if err := s.sftp.MkdirAll(dir); err != nil {
						t.Fatal(err)
					}
				}
				if err := s.sftp.Symlink("/data/releases/5", c.link); err != nil {
					t.Fatal(err)
				}
				a := testApp(t, s)
				a.cfg.RemoteDir = c.remoteDir
				return a, s
			}

			// Text-only REALPATH: the entry matches only the text path.
			a, s := setup(nil)
			a.cfg.SymlinkAllowedTargets = []string{path.Join(path.Dir(c.remoteDir), "shared")}
			gitLink(t, a, s, "shared", "../shared")
			wantRefused(t, a, s, c.stored)

			if !c.create {
				return
			}
			// A REALPATH that follows links gives the physical parent.
			a, s = setup(map[string]string{c.remoteDir: c.physical})
			a.cfg.SymlinkAllowedTargets = []string{path.Join(path.Dir(c.physical), "shared")}
			gitLink(t, a, s, "shared", "../shared")
			wantLink(t, s, c.stored, "../shared")
		})
	}
}

// An existing server symlink is left as it is, whatever its target.
func TestSymlinkExistingLeftAlone(t *testing.T) {
	s := symlinkSession(t, nil)
	a := testApp(t, s)
	if err := s.sftp.Symlink("/etc/hosts", "/srv/old"); err != nil {
		t.Fatal(err)
	}
	gitLink(t, a, s, "old", "/etc/passwd")
	wantLink(t, s, "/srv/old", "/etc/hosts")
	if len(a.log) != 0 {
		t.Errorf("unexpected log: %+v", a.log)
	}
}

func TestDotDotAfterName(t *testing.T) {
	cases := map[string]bool{
		"..":          false,
		"../../lib":   false,
		"./../lib":    false,
		"lib/x":       false,
		"/srv/lib":    false,
		"/../etc":     false,
		"a/..":        true,
		"a/../b":      true,
		"../a/../b":   true,
		"/srv/../etc": true,
		"a/./../b":    true,
	}
	for target, want := range cases {
		if got := dotDotAfterName(target); got != want {
			t.Errorf("%q: %v, want %v", target, got, want)
		}
	}
}

func TestLoadConfigSymlinkAllowedTargets(t *testing.T) {
	dir := t.TempDir()
	base := `"host": "dev.example.com", "user": "me", "localDir": ` + jsonString(dir) + `, "remoteDir": "/srv/www"`
	cfg, problem, err := loadConfig(writeConfig(t, `{`+base+`, "symlinkAllowedTargets": [" /opt/shared/ ", "", "/srv//b/."]}`))
	if err != nil || problem != nil {
		t.Fatalf("problem %v, err %v", problem, err)
	}
	want := []string{"/opt/shared", "/srv/b"}
	if strings.Join(cfg.SymlinkAllowedTargets, ",") != strings.Join(want, ",") {
		t.Fatalf("not normalized: %q", cfg.SymlinkAllowedTargets)
	}

	file := filepath.Join(t.TempDir(), "devsync.json")
	if err := saveConfig(file, cfg); err != nil {
		t.Fatal(err)
	}
	again, problem, err := loadConfig(file)
	if err != nil || problem != nil {
		t.Fatalf("problem %v, err %v", problem, err)
	}
	if strings.Join(again.SymlinkAllowedTargets, ",") != strings.Join(want, ",") {
		t.Fatalf("lost on save: %q", again.SymlinkAllowedTargets)
	}

	for _, bad := range []string{`"shared"`, `"/"`, `"/opt/.."`, `"/srv/a/../b"`, `"/../opt"`} {
		_, problem, err := loadConfig(writeConfig(t, `{`+base+`, "symlinkAllowedTargets": [`+bad+`]}`))
		if err != nil || problem == nil || !strings.Contains(problem.Error(), "symlink target") {
			t.Errorf("%s: problem %v, err %v", bad, problem, err)
		}
	}

	cfg, _, _ = loadConfig(writeConfig(t, `{`+base+`}`))
	if len(cfg.SymlinkAllowedTargets) != 0 {
		t.Errorf("default not empty: %q", cfg.SymlinkAllowedTargets)
	}
}
