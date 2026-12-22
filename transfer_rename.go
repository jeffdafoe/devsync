package main

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// New folder and rename on the transfer screen. A rename stays in its folder
// and never replaces anything: os.Rename on Windows would silently replace
// an existing file, so the target is checked first.

func (a *App) checkIdle() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.xfer.active {
		return errors.New("a transfer is running")
	}
	return nil
}

// forgetDirs drops dir and the folders under it from the cache of folders
// known to exist, so sync creates them again when it needs them.
func (s *session) forgetDirs(dir string) {
	s.dirs.Range(func(k, _ any) bool {
		d := k.(string)
		if d == dir || strings.HasPrefix(d, dir+"/") {
			s.dirs.Delete(d)
		}
		return true
	})
}

func (a *App) makeDir(remote bool, dir, name string) error {
	if err := checkNames([]string{name}); err != nil {
		return err
	}
	if err := a.checkIdle(); err != nil {
		return err
	}
	if !remote {
		dir, err := cleanLocalDir(a.cfg.LocalDir, dir, "")
		if err != nil {
			return err
		}
		full := filepath.Join(dir, name)
		if err := os.Mkdir(full, 0o755); err != nil {
			return err
		}
		a.addLog("info", "New folder %s", full)
		return nil
	}
	s, err := a.liveSession()
	if err != nil {
		return err
	}
	dir, err = cleanRemoteDir(a.cfg.RemoteDir, dir, "")
	if err != nil {
		return err
	}
	full := path.Join(dir, name)
	if _, err := s.sftp.Lstat(full); err == nil {
		return fmt.Errorf("%s already exists", full)
	}
	if err := s.sftp.Mkdir(full); err != nil {
		return err
	}
	a.addLog("info", "New folder on the server %s", full)
	return nil
}

func (a *App) renameItem(remote bool, dir, oldName, newName string) error {
	if err := checkNames([]string{oldName, newName}); err != nil {
		return err
	}
	if oldName == newName {
		return errors.New("the name did not change")
	}
	if err := a.checkIdle(); err != nil {
		return err
	}
	if !remote {
		return a.renameLocal(dir, oldName, newName)
	}
	return a.renameRemote(dir, oldName, newName)
}

func (a *App) renameLocal(dir, oldName, newName string) error {
	dir, err := cleanLocalDir(a.cfg.LocalDir, dir, "")
	if err != nil {
		return err
	}
	from := filepath.Join(dir, oldName)
	to := filepath.Join(dir, newName)
	if why := a.localProtected(from); why != "" {
		return fmt.Errorf("not renamed: %s %s", from, why)
	}
	if _, err := os.Lstat(from); err != nil {
		return err
	}
	// Windows names ignore case, so a change of case only finds the file
	// itself; that rename is allowed.
	if !strings.EqualFold(oldName, newName) {
		if _, err := os.Lstat(to); err == nil {
			return fmt.Errorf("%s already exists", to)
		}
	}
	if err := os.Rename(from, to); err != nil {
		return err
	}
	a.addLog("info", "Renamed %s to %s", from, newName)
	return nil
}

func (a *App) renameRemote(dir, oldName, newName string) error {
	s, err := a.liveSession()
	if err != nil {
		return err
	}
	dir, err = cleanRemoteDir(a.cfg.RemoteDir, dir, "")
	if err != nil {
		return err
	}
	from := path.Join(dir, oldName)
	to := path.Join(dir, newName)
	// As for a delete: a folder opened through a server symlink has a typed
	// path outside a Never delete path while its contents are inside it, so
	// the check also runs on the resolved paths. The names themselves are not
	// resolved: renaming a symlink renames the link, not what it points at.
	g, err := a.resolveForDelete(s, dir)
	if err != nil {
		a.addLog("warn", "Manual rename refused in %s: %v", dir, err)
		return fmt.Errorf("not renamed: %v; use PuTTY for it", err)
	}
	realFrom := path.Join(g.dir, oldName)
	realTo := path.Join(g.dir, newName)
	for _, p := range []struct{ typed, real string }{{from, realFrom}, {to, realTo}} {
		if why := a.remoteProtected(p.typed); why != "" {
			a.addLog("warn", "Manual rename refused: %s %s", p.typed, why)
			return fmt.Errorf("not renamed: %s %s; use PuTTY for it", p.typed, why)
		}
		if why := a.realProtected(g, p.real); why != "" {
			a.addLog("warn", "Manual rename refused: %s (on the server %s) %s", p.typed, p.real, why)
			return fmt.Errorf("not renamed: %s (on the server %s) %s; use PuTTY for it", p.typed, p.real, why)
		}
	}
	// By the resolved paths, so a symlink in dir that is pointed elsewhere
	// after the check does not redirect the rename. As with a delete, a change
	// on the resolved path itself in the few milliseconds left is not caught.
	if _, err := s.sftp.Lstat(realFrom); err != nil {
		return err
	}
	if _, err := s.sftp.Lstat(realTo); err == nil {
		return fmt.Errorf("%s already exists", to)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := s.sftp.Rename(realFrom, realTo); err != nil {
		return err
	}
	if g.dir == dir {
		s.forgetDirs(from)
	} else {
		// Renamed through a symlink: the cache can hold the folder under
		// another path, so all of it goes. Sync fills it again.
		s.dirs.Clear()
	}
	a.addLog("info", "Renamed on the server %s to %s", from, newName)
	return nil
}
