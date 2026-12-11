package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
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

// fakeRelease serves the GitHub "latest release" call and the release files.
// checksums == "" leaves checksums.txt out of the release, and sig == nil
// leaves out checksums.txt.sig. It returns the count of exe downloads.
func fakeRelease(t *testing.T, tag string, exe []byte, checksums string, sig []byte) *atomic.Int32 {
	t.Helper()
	// The server handles each request on its own goroutine, so the counter is
	// atomic.
	var exeDownloads atomic.Int32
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
			if sig != nil {
				rel.Assets = append(rel.Assets, githubAsset{Name: updateSignatureAsset, BrowserDownloadURL: srv.URL + "/dl/checksums.txt.sig"})
			}
			json.NewEncoder(w).Encode(rel)
		case "/dl/devsync.exe":
			exeDownloads.Add(1)
			w.Write(exe)
		case "/dl/checksums.txt":
			w.Write([]byte(checksums))
		case "/dl/checksums.txt.sig":
			w.Write(sig)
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
	return &exeDownloads
}

// testSigningKey makes a throwaway key pair, makes the updater verify with
// its public half for the rest of the test, and returns the private half.
func testSigningKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	old := releaseVerifyKey
	releaseVerifyKey = pub
	t.Cleanup(func() { releaseVerifyKey = old })
	return priv
}

// releaseSums is checksums.txt as release.yml writes it for exe and tag.
func releaseSums(tag string, exe []byte) string {
	return releaseHeaderPrefix + tag + "\n" + checksumLine(exe)
}

// signedRelease serves a release of exe whose checksums.txt is signed with a
// throwaway key that the updater trusts.
func signedRelease(t *testing.T, tag string, exe []byte) *atomic.Int32 {
	t.Helper()
	priv := testSigningKey(t)
	sums := releaseSums(tag, exe)
	return fakeRelease(t, tag, exe, sums, ed25519.Sign(priv, []byte(sums)))
}

// assertExeUnchanged checks that a refused update left the running exe as it
// was and left no download or renamed exe behind.
func assertExeUnchanged(t *testing.T, u *updater) {
	t.Helper()
	if got := readFile(t, u.exe); got != "old exe" {
		t.Errorf("exe holds %q", got)
	}
	for _, leftover := range []string{u.exe + ".new", oldExePath(u.exe)} {
		if _, err := os.Stat(leftover); !os.IsNotExist(err) {
			t.Errorf("%s left behind: %v", leftover, err)
		}
	}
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
	signedRelease(t, "v1.1.0", []byte("new exe"))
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
		signedRelease(t, "v1.1.0", []byte("x"))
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
	fakeRelease(t, "v1.1.0", []byte("new exe"), "", nil)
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
	priv := testSigningKey(t)
	sums := releaseSums("v1.1.0", []byte("new exe"))
	fakeRelease(t, "v1.1.0", []byte("tampered exe"), sums, ed25519.Sign(priv, []byte(sums)))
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

// The committed release-ed25519.pub must parse to the release key. A file
// that does not parse would make every build refuse every update.
func TestEmbeddedReleaseKey(t *testing.T) {
	const want = "K3Q1/t0kGMcae7fDJEBNnjmaOVmqSilEiXLpb559dDc="
	key := parseReleaseKey(releasePublicKeyPEM)
	if got := base64.StdEncoding.EncodeToString(key); got != want {
		t.Fatalf("embedded release key is %q, want %q", got, want)
	}
	if !bytes.Equal(releaseVerifyKey, key) {
		t.Fatal("releaseVerifyKey is not the embedded key")
	}
}

// A release without checksums.txt.sig is shown with the reason, but cannot
// be installed and nothing is downloaded.
func TestUpdateUnsignedReleaseBlocked(t *testing.T) {
	setVersion(t, "1.0.0")
	testSigningKey(t)
	newExe := []byte("new exe")
	exeDownloads := fakeRelease(t, "v1.1.0", newExe, checksumLine(newExe), nil)
	u := testUpdater(t)
	if err := u.check(); err != nil {
		t.Fatal(err)
	}
	st := u.snapshot()
	if st.Available != "1.1.0" || !strings.Contains(st.Blocked, "no signature") {
		t.Fatalf("status: %+v", st)
	}
	if err := u.install(); err == nil {
		t.Fatal("an unsigned release was installed")
	}
	if n := exeDownloads.Load(); n != 0 {
		t.Errorf("%d exe downloads", n)
	}
	assertExeUnchanged(t, u)
}

// Every signature that does not verify over the exact checksums.txt bytes is
// refused before the exe is downloaded, and the running exe stays.
func TestUpdateBadSignatureKeepsExe(t *testing.T) {
	newExe := []byte("new exe")
	sums := releaseSums("v1.1.0", newExe)
	evilExe := []byte("evil exe")
	evilSums := releaseSums("v1.1.0", evilExe)
	cases := []struct {
		name string
		// release returns the checksums.txt and checksums.txt.sig to serve.
		// trusted is the key the updater verifies with.
		release func(trusted ed25519.PrivateKey) (string, []byte)
		wantErr string
	}{
		{"wrong key", func(ed25519.PrivateKey) (string, []byte) {
			_, other, _ := ed25519.GenerateKey(rand.Reader)
			return sums, ed25519.Sign(other, []byte(sums))
		}, "does not verify"},
		{"tampered signature", func(k ed25519.PrivateKey) (string, []byte) {
			sig := ed25519.Sign(k, []byte(sums))
			sig[10] ^= 1
			return sums, sig
		}, "does not verify"},
		{"truncated signature", func(k ed25519.PrivateKey) (string, []byte) {
			return sums, ed25519.Sign(k, []byte(sums))[:ed25519.SignatureSize-1]
		}, "63 bytes"},
		{"empty signature", func(ed25519.PrivateKey) (string, []byte) {
			return sums, []byte{}
		}, "0 bytes"},
		{"signature with extra bytes", func(k ed25519.PrivateKey) (string, []byte) {
			return sums, append(ed25519.Sign(k, []byte(sums)), 0)
		}, "65 bytes"},
		// The attack the signature is for: someone with write access
		// publishes their own exe with a matching checksums.txt and reuses
		// the signature of a real release.
		{"checksums changed after signing", func(k ed25519.PrivateKey) (string, []byte) {
			return evilSums, ed25519.Sign(k, []byte(sums))
		}, "does not verify"},
		{"one byte added to checksums", func(k ed25519.PrivateKey) (string, []byte) {
			return sums + "\n", ed25519.Sign(k, []byte(sums))
		}, "does not verify"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setVersion(t, "1.0.0")
			trusted := testSigningKey(t)
			served, sig := c.release(trusted)
			// The served exe always matches the served checksums.txt, so
			// only the signature can refuse the release.
			exe := newExe
			if served == evilSums {
				exe = evilExe
			}
			exeDownloads := fakeRelease(t, "v1.1.0", exe, served, sig)
			u := testUpdater(t)
			if err := u.check(); err != nil {
				t.Fatal(err)
			}
			if st := u.snapshot(); st.Available != "1.1.0" || st.Blocked != "" {
				t.Fatalf("status after check: %+v", st)
			}
			err := u.install()
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("err %v, want one with %q", err, c.wantErr)
			}
			if n := exeDownloads.Load(); n != 0 {
				t.Errorf("%d exe downloads", n)
			}
			assertExeUnchanged(t, u)
			if st := u.snapshot(); st.Installing || st.Restarting || st.Error == "" {
				t.Errorf("status after install: %+v", st)
			}
		})
	}
}

// A validly signed checksums.txt that does not name exactly this release is
// refused before the exe is downloaded. The first case is the replay: an
// older signed release published again under a newer tag.
func TestUpdateReleaseHeader(t *testing.T) {
	exe := []byte("old signed exe")
	entry := checksumLine(exe)
	cases := []struct{ name, sums string }{
		{"older release under a newer tag", releaseHeaderPrefix + "v1.0.9\n" + entry},
		{"no header", entry},
		{"header twice", releaseHeaderPrefix + "v1.1.0\n" + releaseHeaderPrefix + "v1.1.0\n" + entry},
		{"two tags", releaseHeaderPrefix + "v1.1.0\n" + releaseHeaderPrefix + "v1.0.9\n" + entry},
		{"another project", "# llm-memory-api release v1.1.0\n" + entry},
		{"tag without v", releaseHeaderPrefix + "1.1.0\n" + entry},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setVersion(t, "1.0.0")
			priv := testSigningKey(t)
			exeDownloads := fakeRelease(t, "v1.1.0", exe, c.sums, ed25519.Sign(priv, []byte(c.sums)))
			u := testUpdater(t)
			if err := u.check(); err != nil {
				t.Fatal(err)
			}
			err := u.install()
			if err == nil || !strings.Contains(err.Error(), updateChecksumsAsset) {
				t.Fatalf("err %v", err)
			}
			if n := exeDownloads.Load(); n != 0 {
				t.Errorf("%d exe downloads", n)
			}
			assertExeUnchanged(t, u)
		})
	}
}

// A build whose embedded key does not parse refuses every release instead of
// panicking.
func TestUpdateWithoutReleaseKeyRefuses(t *testing.T) {
	setVersion(t, "1.0.0")
	signedRelease(t, "v1.1.0", []byte("new exe"))
	releaseVerifyKey = nil // signedRelease's cleanup puts the real key back
	u := testUpdater(t)
	if err := u.check(); err != nil {
		t.Fatal(err)
	}
	err := u.install()
	if err == nil || !strings.Contains(err.Error(), "no valid release key") {
		t.Fatalf("err %v", err)
	}
	assertExeUnchanged(t, u)
}

func TestParseChecksums(t *testing.T) {
	good := strings.Repeat("ab", 32)
	other := strings.Repeat("cd", 32)
	cases := []struct {
		name, body string
		ok         bool
	}{
		{"plain", good + "  devsync.exe\n", true},
		{"with header", releaseHeaderPrefix + "v1.2.3\n" + good + " *devsync.exe\n", true},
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
