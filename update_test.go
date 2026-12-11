package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// fakeRelease serves the GitHub "latest release" call and the two files.
// checksums == "" leaves checksums.txt out of the release.
func fakeRelease(t *testing.T, tag string, exe []byte, checksums string) {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/" + updateRepo + "/releases/latest":
			rel := githubRelease{TagName: tag, Assets: []githubAsset{
				{Name: updateExeAsset, BrowserDownloadURL: srv.URL + "/dl/devsync.exe"},
			}}
			if checksums != "" {
				rel.Assets = append(rel.Assets, githubAsset{Name: updateChecksumsAsset, BrowserDownloadURL: srv.URL + "/dl/checksums.txt"})
			}
			json.NewEncoder(w).Encode(rel)
		case "/dl/devsync.exe":
			w.Write(exe)
		case "/dl/checksums.txt":
			w.Write([]byte(checksums))
		default:
			http.NotFound(w, r)
		}
	}))
	oldBase := updateAPIBase
	updateAPIBase = srv.URL
	t.Cleanup(func() {
		updateAPIBase = oldBase
		srv.Close()
	})
}

func setVersion(t *testing.T, v string) {
	t.Helper()
	old := Version
	Version = v
	t.Cleanup(func() { Version = old })
}

// testUpdater has a stand-in "running exe" in a temp folder.
func testUpdater(t *testing.T) *updater {
	t.Helper()
	exe := filepath.Join(t.TempDir(), "devsync.exe")
	if err := os.WriteFile(exe, []byte("old exe"), 0o644); err != nil {
		t.Fatal(err)
	}
	return &updater{exe: exe, log: func(string, string, ...any) {}}
}

func checksumLine(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]) + "  " + updateExeAsset + "\n"
}

func readFile(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestVersionNewer(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"1.0.1", "1.0.0", true},
		{"1.1.0", "1.0.9", true},
		{"2.0.0", "1.9.9", true},
		{"1.0.10", "1.0.9", true},
		{"1.0.0", "1.0.0", false},
		{"1.0.0", "1.0.1", false},
		{"1.1.0", "1.1.0-rc1", true},
		{"1.1.0-rc1", "1.1.0", false},
		{"1.0.0", "1.1.0-rc1", false},
		{"banana", "1.0.0", false},
		{"1.0", "0.9.0", false},
		{"1.0.1", "dev", false},
	}
	for _, c := range cases {
		if got := versionNewer(c.a, c.b); got != c.want {
			t.Errorf("versionNewer(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestUpdateInstall(t *testing.T) {
	setVersion(t, "1.0.0")
	newExe := []byte("new exe")
	fakeRelease(t, "v1.1.0", newExe, checksumLine(newExe))
	u := testUpdater(t)

	if err := u.check(); err != nil {
		t.Fatal(err)
	}
	if got := u.snapshot().Available; got != "1.1.0" {
		t.Fatalf("available %q", got)
	}
	if err := u.install(); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, u.exe); got != "new exe" {
		t.Fatalf("exe holds %q", got)
	}
	if got := readFile(t, oldExePath(u.exe)); got != "old exe" {
		t.Fatalf("old exe holds %q", got)
	}
	if _, err := os.Stat(u.exe + ".new"); !os.IsNotExist(err) {
		t.Fatalf("download file left behind: %v", err)
	}
	// From here until the process ends the page shows "Restarting" and a
	// second click must not start a second install.
	if st := u.snapshot(); !st.Restarting || st.Installing || st.Error != "" {
		t.Fatalf("status after install: %+v", st)
	}
	if err := u.install(); err == nil {
		t.Fatal("a second install ran while the restart was pending")
	}
	u.restartFailed(os.ErrPermission)
	if st := u.snapshot(); st.Restarting || st.Error == "" {
		t.Fatalf("status after a failed restart: %+v", st)
	}
}

func TestUpdateNotOfferedWhenCurrent(t *testing.T) {
	for _, running := range []string{"1.1.0", "1.2.0"} {
		setVersion(t, running)
		fakeRelease(t, "v1.1.0", []byte("x"), checksumLine([]byte("x")))
		u := testUpdater(t)
		if err := u.check(); err != nil {
			t.Fatal(err)
		}
		if got := u.snapshot().Available; got != "" {
			t.Errorf("running %s: offered %q", running, got)
		}
		if err := u.install(); err == nil {
			t.Errorf("running %s: install ran with nothing offered", running)
		}
	}
}

// An older or equal "latest" release must be refused before any download, and
// so must a tag that the release workflow cannot have made.
func TestUpdateRefusesNotNewerWithoutDownload(t *testing.T) {
	cases := []struct {
		running, tag string
		wantErr      bool
	}{
		{"1.1.0", "v1.0.9", false},
		{"1.1.0", "v1.1.0", false},
		{"1.1.0", "v1.1.0-rc1", false},
		{"1.1.0", "1.2.0", true},
		{"1.1.0", "v1.2", false},
		{"1.1.0", "vbanana", false},
	}
	for _, c := range cases {
		t.Run(c.running+" to "+c.tag, func(t *testing.T) {
			setVersion(t, c.running)
			// The server handles each request on its own goroutine, so the
			// counter is atomic.
			var downloads atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/repos/"+updateRepo+"/releases/latest" {
					downloads.Add(1)
					http.NotFound(w, r)
					return
				}
				json.NewEncoder(w).Encode(githubRelease{TagName: c.tag, Assets: []githubAsset{
					{Name: updateExeAsset, BrowserDownloadURL: "http://" + r.Host + "/dl/devsync.exe"},
					{Name: updateChecksumsAsset, BrowserDownloadURL: "http://" + r.Host + "/dl/checksums.txt"},
				}})
			}))
			oldBase := updateAPIBase
			updateAPIBase = srv.URL
			t.Cleanup(func() {
				updateAPIBase = oldBase
				srv.Close()
			})

			u := testUpdater(t)
			err := u.check()
			if (err != nil) != c.wantErr {
				t.Errorf("check err %v", err)
			}
			if got := u.snapshot().Available; got != "" {
				t.Errorf("offered %q", got)
			}
			if err := u.install(); err == nil {
				t.Error("install ran")
			}
			if n := downloads.Load(); n != 0 {
				t.Errorf("%d downloads", n)
			}
			if got := readFile(t, u.exe); got != "old exe" {
				t.Errorf("exe holds %q", got)
			}
		})
	}
}

func TestUpdateNeedsChecksums(t *testing.T) {
	setVersion(t, "1.0.0")
	fakeRelease(t, "v1.1.0", []byte("new exe"), "")
	u := testUpdater(t)
	if err := u.check(); err == nil {
		t.Fatal("a release without checksums.txt was accepted")
	}
	if got := u.snapshot().Available; got != "" {
		t.Fatalf("offered %q", got)
	}
}

func TestUpdateChecksumMismatchKeepsExe(t *testing.T) {
	setVersion(t, "1.0.0")
	fakeRelease(t, "v1.1.0", []byte("tampered exe"), checksumLine([]byte("new exe")))
	u := testUpdater(t)
	if err := u.check(); err != nil {
		t.Fatal(err)
	}
	err := u.install()
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("err: %v", err)
	}
	if got := readFile(t, u.exe); got != "old exe" {
		t.Fatalf("exe holds %q", got)
	}
	if _, err := os.Stat(u.exe + ".new"); !os.IsNotExist(err) {
		t.Fatalf("download file left behind: %v", err)
	}
	st := u.snapshot()
	if st.Installing || st.Error == "" || st.Available != "1.1.0" {
		t.Fatalf("status: %+v", st)
	}
}

func TestParseChecksums(t *testing.T) {
	good := strings.Repeat("ab", 32)
	other := strings.Repeat("cd", 32)
	cases := []struct {
		name, body string
		ok         bool
	}{
		{"plain", good + "  devsync.exe\n", true},
		{"binary marker", good + " *devsync.exe\r\n", true},
		{"same entry twice", good + "  devsync.exe\n" + good + "  devsync.exe\n", true},
		{"conflict", good + "  devsync.exe\n" + other + "  devsync.exe\n", false},
		{"other file only", good + "  other.exe\n", false},
		{"short digest", "abcd  devsync.exe\n", false},
		{"empty", "", false},
	}
	for _, c := range cases {
		_, err := parseChecksums([]byte(c.body), updateExeAsset)
		if (err == nil) != c.ok {
			t.Errorf("%s: err %v", c.name, err)
		}
	}
}
