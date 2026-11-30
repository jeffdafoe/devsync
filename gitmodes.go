package main

import (
	"bytes"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/windows"
)

// gitModes holds the paths that git records as executable (mode 100755) and
// as symlinks (mode 120000). NTFS has no execute bit, and with
// core.symlinks=false a symlink is checked out as a text file that holds the
// target, so the git index is the only source for both.
type gitModes struct {
	root string

	mu       sync.RWMutex
	exec     map[string]bool // lower-case slash paths
	symlinks map[string]bool // lower-case slash paths
}

func newGitModes(root string) *gitModes {
	return &gitModes{root: root, exec: map[string]bool{}, symlinks: map[string]bool{}}
}

// reload reads the index again and returns the paths that became executable
// since the last load. The first load returns none.
func (g *gitModes) reload() ([]string, error) {
	cmd := exec.Command("git", "-C", g.root, "ls-files", "-s", "-z")
	// devsync has no console, so without this each git run flashes a window.
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-files: %w", err)
	}

	next := map[string]bool{}
	links := map[string]bool{}
	var paths []string
	for _, entry := range bytes.Split(out, []byte{0}) {
		// "<mode> <object> <stage>\t<path>"
		meta, p, ok := bytes.Cut(entry, []byte{'\t'})
		if !ok {
			continue
		}
		key := strings.ToLower(string(p))
		if bytes.HasPrefix(meta, []byte("120000 ")) {
			links[key] = true
			continue
		}
		if !bytes.HasPrefix(meta, []byte("100755 ")) {
			continue
		}
		next[key] = true
		paths = append(paths, string(p))
	}

	g.mu.Lock()
	prev := g.exec
	first := len(prev) == 0
	g.exec = next
	g.symlinks = links
	g.mu.Unlock()

	if first {
		return nil, nil
	}
	var added []string
	for _, p := range paths {
		if !prev[strings.ToLower(p)] {
			added = append(added, p)
		}
	}
	return added, nil
}

// checkIgnored returns the paths that main's .gitignore rules match.
// --no-index tests the rules only, so a file still in the index (deleted but
// not committed) is judged like any other path.
func (g *gitModes) checkIgnored(paths []string) (map[string]bool, error) {
	cmd := exec.Command("git", "-C", g.root, "check-ignore", "--no-index", "-z", "--stdin")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	cmd.Stdin = strings.NewReader(strings.Join(paths, "\x00") + "\x00")
	out, err := cmd.Output()
	ignored := map[string]bool{}
	if err != nil {
		// Exit code 1 means no path matched.
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return ignored, nil
		}
		return nil, fmt.Errorf("git check-ignore: %w", err)
	}
	for _, p := range bytes.Split(out, []byte{0}) {
		if len(p) > 0 {
			ignored[string(p)] = true
		}
	}
	return ignored, nil
}

func (g *gitModes) isExec(rel string) bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.exec[strings.ToLower(rel)]
}

func (g *gitModes) isSymlink(rel string) bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.symlinks[strings.ToLower(rel)]
}

func (g *gitModes) symlinkCount() int {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return len(g.symlinks)
}

func (g *gitModes) count() int {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return len(g.exec)
}
