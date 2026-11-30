package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, text string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "devsync.json")
	if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestLoadConfigFirstRun(t *testing.T) {
	file := filepath.Join(t.TempDir(), "devsync.json")
	cfg, problem, err := loadConfig(file)
	if err != nil || !errors.Is(problem, errNoConfig) {
		t.Fatalf("problem %v, err %v", problem, err)
	}
	if cfg == nil || cfg.Port != 22 || len(cfg.Exclude) == 0 {
		t.Fatalf("defaults not returned: %+v", cfg)
	}
	// Only a save from Settings writes the file.
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the first run wrote the file: %v", err)
	}
}

func TestLoadConfigProblemKeepsValues(t *testing.T) {
	file := writeConfig(t, `{"host": "dev.example.com", "user": ""}`)
	cfg, problem, err := loadConfig(file)
	if err != nil || problem == nil || errors.Is(problem, errNoConfig) {
		t.Fatalf("problem %v, err %v", problem, err)
	}
	if cfg.Host != "dev.example.com" {
		t.Fatalf("host lost: %q", cfg.Host)
	}
}

func TestLoadConfigBadJSONIsFatal(t *testing.T) {
	file := writeConfig(t, `{"host": `)
	if cfg, problem, err := loadConfig(file); err == nil || cfg != nil || problem != nil {
		t.Fatalf("cfg %v, problem %v, err %v", cfg, problem, err)
	}
}

func TestLoadConfigGood(t *testing.T) {
	dir := t.TempDir()
	text := `{"host": "dev.example.com", "user": "me", "localDir": ` + jsonString(dir) + `, "remoteDir": "/srv/www/main/"}`
	cfg, problem, err := loadConfig(writeConfig(t, text))
	if err != nil || problem != nil {
		t.Fatalf("problem %v, err %v", problem, err)
	}
	if cfg.RemoteDir != "/srv/www/main" || cfg.LocalDir != filepath.Clean(dir) {
		t.Fatalf("not normalized: %q %q", cfg.RemoteDir, cfg.LocalDir)
	}
}

func TestNormalizeConfigLocalDir(t *testing.T) {
	for _, dir := range []string{"", "  ", "relative"} {
		cfg := defaultConfig()
		cfg.Host = "dev.example.com"
		cfg.User = "me"
		cfg.RemoteDir = "/srv/www/main"
		cfg.LocalDir = dir
		if err := normalizeConfig(cfg); err == nil || !strings.Contains(err.Error(), "local folder") {
			t.Errorf("%q: %v", dir, err)
		}
	}
}

func jsonString(s string) string {
	return `"` + strings.ReplaceAll(s, `\`, `\\`) + `"`
}
