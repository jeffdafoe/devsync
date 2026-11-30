package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLocalRenameAndMkdir(t *testing.T) {
	a := testApp(t, memSession(t))
	dir := filepath.Join(a.cfg.LocalDir, "work")
	writeFile(t, filepath.Join(dir, "a.txt"), "a", time.Now())
	writeFile(t, filepath.Join(dir, "b.txt"), "b", time.Now())

	if err := a.makeDir(false, dir, "newdir"); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(dir, "newdir")); err != nil || !fi.IsDir() {
		t.Fatalf("folder not made: %v", err)
	}
	if err := a.makeDir(false, dir, "newdir"); err == nil {
		t.Error("made a folder that exists")
	}

	// os.Rename would replace b.txt; renameItem must refuse.
	if err := a.renameItem(false, dir, "a.txt", "b.txt"); err == nil {
		t.Fatal("rename replaced an existing file")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "b.txt")); string(b) != "b" {
		t.Fatalf("b.txt changed: %q", b)
	}
	if err := a.renameItem(false, dir, "a.txt", "A.txt"); err != nil {
		t.Fatalf("case-only rename: %v", err)
	}
	entries, _ := os.ReadDir(dir)
	found := false
	for _, e := range entries {
		if e.Name() == "A.txt" {
			found = true
		}
	}
	if !found {
		t.Error("case-only rename did not change the case")
	}
	if err := a.renameItem(false, dir, "A.txt", "c.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "c.txt")); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][2]string{{"c.txt", "c.txt"}, {"c.txt", "x/y"}, {"c.txt", ""}, {"missing", "z"}} {
		if err := a.renameItem(false, dir, bad[0], bad[1]); err == nil {
			t.Errorf("rename %q to %q accepted", bad[0], bad[1])
		}
	}
}

func TestRemoteRenameAndMkdir(t *testing.T) {
	s := memSession(t)
	a := testApp(t, s)
	a.cfg.DeleteProtect = []string{"keep/"}
	if err := s.sftp.MkdirAll("/srv/x/sub/deep"); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"/srv/x/one.txt", "/srv/x/two.txt"} {
		w, err := s.sftp.Create(f)
		if err != nil {
			t.Fatal(err)
		}
		w.Close()
	}

	if err := a.makeDir(true, "/srv/x", "made"); err != nil {
		t.Fatal(err)
	}
	if err := a.makeDir(true, "/srv/x", "made"); err == nil {
		t.Error("made a folder that exists")
	}
	if err := a.renameItem(true, "/srv/x", "one.txt", "two.txt"); err == nil {
		t.Error("rename replaced an existing file")
	}

	// The sync cache knows sub and sub/deep; after the rename it must not.
	s.dirs.Store("/srv/x/sub", true)
	s.dirs.Store("/srv/x/sub/deep", true)
	s.dirs.Store("/srv/x/subway", true)
	if err := a.renameItem(true, "/srv/x", "sub", "moved"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.dirs.Load("/srv/x/sub"); ok {
		t.Error("cache still has the old folder")
	}
	if _, ok := s.dirs.Load("/srv/x/sub/deep"); ok {
		t.Error("cache still has a folder under the old folder")
	}
	if _, ok := s.dirs.Load("/srv/x/subway"); !ok {
		t.Error("cache lost a folder with a similar name")
	}
	if _, err := s.sftp.Stat("/srv/x/moved/deep"); err != nil {
		t.Fatalf("renamed folder: %v", err)
	}

	// Protect rules apply to both names.
	if err := s.sftp.MkdirAll("/srv/keep"); err != nil {
		t.Fatal(err)
	}
	if err := a.renameItem(true, "/srv", "keep", "kept"); err == nil {
		t.Error("renamed a Never delete path")
	}
	if err := a.renameItem(true, "/srv/x", "made", "../keep"); err == nil {
		t.Error("accepted a name with a slash")
	}
}

func TestRemoteDeleteForgetsDirs(t *testing.T) {
	s := memSession(t)
	a := testApp(t, s)
	if err := s.sftp.MkdirAll("/srv/gone/inner"); err != nil {
		t.Fatal(err)
	}
	s.dirs.Store("/srv/gone", true)
	s.dirs.Store("/srv/gone/inner", true)
	p, err := a.planDelete(deleteRequest{Remote: true, Dir: "/srv", Names: []string{"gone"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.startDelete(p.ID); err != nil {
		t.Fatal(err)
	}
	waitTransfer(t, a)
	for _, d := range []string{"/srv/gone", "/srv/gone/inner"} {
		if _, ok := s.dirs.Load(d); ok {
			t.Errorf("cache still has %s", d)
		}
	}
}
