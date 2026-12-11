package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Config mirrors a WinSCP workspace with "Keep remote directory up to date".
// The exclude and text mask defaults are the WinSCP defaults.
type Config struct {
	Host                    string   `json:"host"`
	Port                    int      `json:"port"`
	User                    string   `json:"user"`
	LocalDir                string   `json:"localDir"`
	RemoteDir               string   `json:"remoteDir"`
	Exclude                 []string `json:"exclude"`
	TextMask                []string `json:"textMask"`
	ChangeDelayMs           int      `json:"changeDelayMs"`
	SyncOnStart             bool     `json:"syncOnStart"`
	PreserveTime            bool     `json:"preserveTime"`
	ParallelUploads         int      `json:"parallelUploads"`
	ParallelChecks          int      `json:"parallelChecks"`
	KeepaliveSeconds        int      `json:"keepaliveSeconds"`
	KeepaliveTimeoutSeconds int      `json:"keepaliveTimeoutSeconds"`
	KnownHosts              string   `json:"knownHosts"`

	// Git symlinks (mode 120000) are text files on Windows that hold the
	// target. Uploading one writes that text through the server symlink into
	// the target file.
	SkipGitSymlinks bool `json:"skipGitSymlinks"`
	CreateSymlinks  bool `json:"createSymlinks"`
	// SymlinkAllowedTargets lists server folders outside RemoteDir that a
	// symlink devsync creates may point into. An entry is an absolute server
	// path and covers itself and everything under it. It is matched against
	// the target path resolved from the link's folder (see
	// checkSymlinkTarget), so a relative and an absolute target for the same
	// place both match. Symlinks already on the server are not checked.
	SymlinkAllowedTargets []string `json:"symlinkAllowedTargets"`

	// Deletes on the server. A server file is deleted only when it is under
	// one of DeleteDirs (top-level folders), main does not have it, it is not
	// under DeleteProtect, and (with ProtectGitignored) main's .gitignore does
	// not match it.
	DeleteEnabled     bool     `json:"deleteEnabled"`
	DeleteDirs        []string `json:"deleteDirs"`
	DeleteRootFiles   bool     `json:"deleteRootFiles"`
	ProtectGitignored bool     `json:"protectGitignored"`
	DeleteProtect     []string `json:"deleteProtect"`
	DeleteConfirmOver int      `json:"deleteConfirmOver"`

	// CheckUpdates looks for a newer release at start and once per day. A
	// found release is only offered; a click installs it.
	CheckUpdates bool `json:"checkUpdates"`
}

func defaultConfig() *Config {
	return &Config{
		// Host, User, LocalDir and RemoteDir have no defaults. The first run
		// opens Settings to ask for them.
		Port:    22,
		Exclude: []string{"composer.lock", ".git/", "vendor/", "node_modules/"},
		TextMask: []string{
			"*.*html", "*.htm", "*.txt", "*.php", "*.php3", "*.cgi", "*.c", "*.cpp", "*.h",
			"*.pas", "*.bas", "*.tex", "*.pl", "*.js", ".htaccess", "*.xtml", "*.css",
			"*.cfg", "*.ini", "*.sh", "*.xml", "*.xcgi",
		},
		ChangeDelayMs:           500,
		SyncOnStart:             true,
		PreserveTime:            true,
		ParallelUploads:         4,
		ParallelChecks:          8,
		KeepaliveSeconds:        5,
		KeepaliveTimeoutSeconds: 15,
		SkipGitSymlinks:         true,
		CreateSymlinks:          true,
		CheckUpdates:            true,
		// Delete settings have no defaults: deletes stay off until the
		// config file turns them on.
	}
}

// errNoConfig is the problem loadConfig reports on the first run.
var errNoConfig = errors.New("no config file yet")

// loadConfig reads the config file. Fields missing from an older file keep
// their defaults.
//
// It separates two kinds of failure. A file that is missing, or that holds
// values that cannot work, comes back as problem together with the config as
// far as it was read: main then opens Settings so the user can fix it. Only a
// file that cannot be read or parsed is err, because then there is nothing
// safe to show in the form.
func loadConfig(file string) (cfg *Config, problem error, err error) {
	cfg = defaultConfig()
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return cfg, errNoConfig, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if err := json.Unmarshal(data, cfg); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", file, err)
	}
	return cfg, normalizeConfig(cfg), nil
}

func saveConfig(file string, cfg *Config) error {
	out, err := json.MarshalIndent(cfg, "", "    ")
	if err != nil {
		return err
	}
	return os.WriteFile(file, out, 0o644)
}

// normalizeConfig fills zero values with defaults and rejects values that
// cannot work.
func normalizeConfig(cfg *Config) error {
	cfg.Host = strings.TrimSpace(cfg.Host)
	cfg.User = strings.TrimSpace(cfg.User)
	if cfg.Port == 0 {
		cfg.Port = 22
	}
	if cfg.Port < 1 || cfg.Port > 65535 {
		return fmt.Errorf("port must be 1 to 65535: %d", cfg.Port)
	}
	if cfg.ChangeDelayMs <= 0 {
		cfg.ChangeDelayMs = 500
	}
	if cfg.ParallelUploads < 1 {
		cfg.ParallelUploads = 1
	}
	if cfg.ParallelChecks < 1 {
		cfg.ParallelChecks = 1
	}
	if cfg.KeepaliveSeconds < 1 {
		cfg.KeepaliveSeconds = 5
	}
	if cfg.KeepaliveTimeoutSeconds < 1 {
		cfg.KeepaliveTimeoutSeconds = 15
	}
	if cfg.DeleteConfirmOver < 0 {
		cfg.DeleteConfirmOver = 0
	}
	if cfg.KnownHosts == "" {
		home, _ := os.UserHomeDir()
		cfg.KnownHosts = filepath.Join(home, ".ssh", "known_hosts")
	}
	cfg.Exclude = cleanList(cfg.Exclude)
	cfg.TextMask = cleanList(cfg.TextMask)
	cfg.DeleteProtect = cleanList(cfg.DeleteProtect)
	var dirs []string
	for _, d := range cleanList(cfg.DeleteDirs) {
		d = strings.Trim(d, "/\\")
		if d != "" && !strings.ContainsAny(d, "/\\") {
			dirs = append(dirs, d)
		}
	}
	cfg.DeleteDirs = dirs
	var allowed []string
	for _, a := range cleanList(cfg.SymlinkAllowedTargets) {
		if !path.IsAbs(a) {
			return fmt.Errorf("allowed symlink target must be an absolute server path: %q", a)
		}
		// Cleaning /srv/a/../b to /srv/b would guess: if a is a symlink on
		// the server, the server reads it differently. Ask for the path itself.
		if strings.Contains(a+"/", "/../") {
			return fmt.Errorf("allowed symlink target cannot contain ..: %q", a)
		}
		a = path.Clean(a)
		// "/" would allow every target and turn the check off unnoticed.
		if a == "/" {
			return errors.New("allowed symlink target cannot be /")
		}
		allowed = append(allowed, a)
	}
	cfg.SymlinkAllowedTargets = allowed

	if cfg.Host == "" || cfg.User == "" {
		return errors.New("host and user are required")
	}
	if !path.IsAbs(cfg.RemoteDir) {
		return fmt.Errorf("remote folder must be an absolute path: %q", cfg.RemoteDir)
	}
	cfg.RemoteDir = path.Clean(cfg.RemoteDir)
	if cfg.RemoteDir == "/" {
		return errors.New("remote folder cannot be /")
	}
	// filepath.Clean turns "" into ".", which exists, so check before it.
	if !filepath.IsAbs(strings.TrimSpace(cfg.LocalDir)) {
		return fmt.Errorf("local folder must be a full path: %q", cfg.LocalDir)
	}
	cfg.LocalDir = filepath.Clean(strings.TrimSpace(cfg.LocalDir))
	if fi, err := os.Stat(cfg.LocalDir); err != nil || !fi.IsDir() {
		return fmt.Errorf("local folder does not exist: %s", cfg.LocalDir)
	}
	return nil
}

func cleanList(in []string) []string {
	var out []string
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// matcher applies WinSCP-style masks. A mask with a trailing slash matches a
// folder name at any depth; any other mask matches a file name at any depth.
// Matching is case-insensitive, as in WinSCP on Windows.
type matcher struct {
	fileMasks []string
	dirMasks  []string
	textMasks []string
}

func newMatcher(cfg *Config) *matcher {
	m := &matcher{}
	for _, mask := range cfg.Exclude {
		mask = strings.ToLower(strings.TrimSpace(mask))
		if mask == "" {
			continue
		}
		if strings.HasSuffix(mask, "/") {
			m.dirMasks = append(m.dirMasks, strings.TrimSuffix(mask, "/"))
		} else {
			m.fileMasks = append(m.fileMasks, mask)
		}
	}
	m.fileMasks = append(m.fileMasks, "*"+downloadSuffix)
	for _, mask := range cfg.TextMask {
		mask = strings.ToLower(strings.TrimSpace(mask))
		if mask != "" {
			m.textMasks = append(m.textMasks, mask)
		}
	}
	return m
}

func matchAny(masks []string, name string) bool {
	name = strings.ToLower(name)
	for _, mask := range masks {
		if ok, _ := path.Match(mask, name); ok {
			return true
		}
	}
	return false
}

// excluded reports whether rel (slash separated, relative to the root) is
// excluded, when the caller knows whether it is a folder.
func (m *matcher) excluded(rel string, isDir bool) bool {
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		last := i == len(parts)-1
		if !last || isDir {
			if matchAny(m.dirMasks, part) {
				return true
			}
		} else if matchAny(m.fileMasks, part) {
			return true
		}
	}
	return false
}

// eventExcluded is the cheap check for watcher events, where the type of the
// last path part is not known yet.
func (m *matcher) eventExcluded(rel string) bool {
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		if matchAny(m.dirMasks, part) {
			return true
		}
		if i == len(parts)-1 && matchAny(m.fileMasks, part) {
			return true
		}
	}
	return false
}

func (m *matcher) isText(rel string) bool {
	return matchAny(m.textMasks, path.Base(rel))
}
