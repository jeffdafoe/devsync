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
	for _, p := range []string{from, to} {
		if why := a.remoteProtected(p); why != "" {
			a.addLog("warn", "Manual rename refused: %s %s", p, why)
			return fmt.Errorf("not renamed: %s %s; use PuTTY for it", p, why)
		}
	}
	if _, err := s.sftp.Lstat(from); err != nil {
		return err
	}
	if _, err := s.sftp.Lstat(to); err == nil {
		return fmt.Errorf("%s already exists", to)
	}
	if err := s.sftp.Rename(from, to); err != nil {
		return err
	}
	s.forgetDirs(from)
	a.addLog("info", "Renamed on the server %s to %s", from, newName)
	return nil
}
