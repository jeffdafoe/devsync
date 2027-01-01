package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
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
// leaves out checksums.txt.sig. The release also has a good
// checksums.txt.mldsa.sig, by a throwaway key that the updater trusts for the
// rest of the test. It returns the count of exe downloads.
func fakeRelease(t *testing.T, tag string, exe []byte, checksums string, sig []byte) *atomic.Int32 {
	t.Helper()
	return fakeReleaseWithMLDSA(t, tag, exe, checksums, sig, signMLDSA)
}

// signMLDSA signs as `openssl pkeyutl -sign -rawin` does: no context string.
func signMLDSA(key *mldsa.PrivateKey, message []byte) []byte {
	sig, err := key.Sign(nil, message, &mldsa.Options{})
	if err != nil {
		panic(err)
	}
	return sig
}

func newMLDSAKey(t *testing.T, params mldsa.Parameters) *mldsa.PrivateKey {
	t.Helper()
	key, err := mldsa.GenerateKey(params)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// fakeReleaseWithMLDSA is fakeRelease with the ML-DSA-87 signature that sign
// makes. trusted is the key that the updater trusts. A nil result leaves
// checksums.txt.mldsa.sig out of the release.
func fakeReleaseWithMLDSA(t *testing.T, tag string, exe []byte, checksums string, sig []byte,
	sign func(trusted *mldsa.PrivateKey, checksums []byte) []byte) *atomic.Int32 {
	t.Helper()
	trusted := newMLDSAKey(t, mldsa.MLDSA87())
	oldKeys := mldsaVerifyKeys
	mldsaVerifyKeys = []*mldsa.PublicKey{trusted.PublicKey()}
	t.Cleanup(func() { mldsaVerifyKeys = oldKeys })
	mldsaSig := sign(trusted, []byte(checksums))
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
			if mldsaSig != nil {
				rel.Assets = append(rel.Assets, githubAsset{Name: updateMLDSASignatureAsset, BrowserDownloadURL: srv.URL + "/dl/checksums.txt.mldsa.sig"})
			}
			json.NewEncoder(w).Encode(rel)
		case "/dl/devsync.exe":
			exeDownloads.Add(1)
			w.Write(exe)
		case "/dl/checksums.txt":
			w.Write([]byte(checksums))
		case "/dl/checksums.txt.sig":
			w.Write(sig)
		case "/dl/checksums.txt.mldsa.sig":
			w.Write(mldsaSig)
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

// testReleaseKeys makes two throwaway key pairs, a signing key and a backup
// key, makes the updater trust their public halves for the rest of the test,
// and returns the private halves.
func testReleaseKeys(t *testing.T) (signing, backup ed25519.PrivateKey) {
	t.Helper()
	signingPub, signing, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	backupPub, backup, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	old := releaseVerifyKeys
	releaseVerifyKeys = []ed25519.PublicKey{signingPub, backupPub}
	t.Cleanup(func() { releaseVerifyKeys = old })
	return signing, backup
}

// testSigningKey is testReleaseKeys for a test that needs only the signing
// key.
func testSigningKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	signing, _ := testReleaseKeys(t)
	return signing
}

// publicKeyPEM is pub as a key file, the format of release-ed25519.pub.
func publicKeyPEM(t *testing.T, pub any) []byte {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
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

// The fingerprints of the Ed25519 keys: the raw 32-byte public key in base64.
// They are written here a second time on purpose. A key file that changes
// without a change here fails the test below. The llm-memory-api repository
// has the same keys.
//
// The maintainer makes the backup key and nobody else sees its private half.
// Take its fingerprint from the maintainer, not from the key file.
const (
	signingKeyFingerprint = "K3Q1/t0kGMcae7fDJEBNnjmaOVmqSilEiXLpb559dDc="
	backupKeyFingerprint  = "ewkcNYKazqLkemunSTVSHL5ESd857a2zEesBQeS+nRM="
)

// The fingerprints of the ML-DSA-87 keys: the SHA-256 of the public key in DER
// form, in base64, because the key itself has 2592 bytes. The same rules hold.
// An empty one is a key that the maintainer has not given yet.
const (
	mldsaSigningKeyFingerprint = "m70D0e8fR/2N/cqMffOv+RSdjXxGHfbZjivWhiQd/wA="
	mldsaBackupKeyFingerprint  = "PXdBzjZn5l7U/BEb8jM9Mk2o2AAkSKPC3eysvcLCtII="
)

// This is the release check: CI and release.yml run it, so nothing merges or
// ships while a key file is damaged, holds a placeholder or a test key, is
// not the key named above, or is not named here at all. It also checks that
// the README gives each file the same fingerprint.
func TestReleaseKeysAreTheRealOnes(t *testing.T) {
	want := map[string]string{
		"release-ed25519.pub":        signingKeyFingerprint,
		"release-ed25519-backup.pub": backupKeyFingerprint,
		"release-mldsa87.pub":        mldsaSigningKeyFingerprint,
		"release-mldsa87-backup.pub": mldsaBackupKeyFingerprint,
	}
	readme := readFile(t, "README.md")
	entries, err := releaseKeyFiles.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(want) || len(releaseVerifyKeys) != 2 || len(mldsaVerifyKeys) != 2 {
		t.Errorf("%d key files, %d trusted Ed25519 keys and %d trusted ML-DSA-87 keys, want %d, 2 and 2", len(entries), len(releaseVerifyKeys), len(mldsaVerifyKeys), len(want))
	}
	seen := map[string]bool{}
	for _, entry := range entries {
		name := entry.Name()
		fingerprint, known := want[name]
		if !known {
			t.Errorf("%s is trusted, but this test does not name it", name)
			continue
		}
		if fingerprint == "" {
			t.Errorf("%s: the real key is not in yet. Put its public half in the file, and the fingerprint the maintainer gives in this test and the README", name)
			continue
		}
		if seen[fingerprint] {
			t.Errorf("%s: the same key twice; the backup must be another key", name)
		}
		seen[fingerprint] = true
		embedded, err := releaseKeyFiles.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		// The whole file is compared, not only the key in it, so nothing
		// else can hide in a key file.
		var got string
		var key any
		if strings.HasPrefix(name, "release-ed25519") {
			if pub := parseReleaseKey(embedded); pub != nil {
				key, got = pub, base64.StdEncoding.EncodeToString(pub)
			}
		} else if keys := parseMLDSAReleaseKeys(embedded); len(keys) == 1 {
			der, err := x509.MarshalPKIXPublicKey(keys[0])
			if err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(der)
			key, got = keys[0], base64.StdEncoding.EncodeToString(sum[:])
		}
		if got != fingerprint {
			t.Errorf("%s holds the key %q, want %s", name, got, fingerprint)
		} else if !bytes.Equal(embedded, publicKeyPEM(t, key)) {
			t.Errorf("%s holds more than its key", name)
		}
		if row := "| `" + name + "` | `" + fingerprint + "` |"; !strings.Contains(readme, row) {
			t.Errorf("README.md has no table row with %s", row)
		}
		if n := strings.Count(readme, "| `"+name+"` |"); n != 1 {
			t.Errorf("README.md has %d table rows for %s, want 1", n, name)
		}
	}
}

// In each case the Ed25519 signature is good, so only the ML-DSA check can
// refuse the release. This is somebody who can forge Ed25519. A release
// without the file is not offered; the others are refused before the exe is
// downloaded.
func TestUpdateNeedsAGoodMLDSASignature(t *testing.T) {
	type signer = func(trusted *mldsa.PrivateKey, checksums []byte) []byte
	cases := []struct {
		name        string
		sign        signer
		wantBlocked bool
		wantErr     string
	}{
		{"no such file", func(*mldsa.PrivateKey, []byte) []byte { return nil }, true, "no update to install"},
		{"another key", func(_ *mldsa.PrivateKey, sums []byte) []byte {
			return signMLDSA(newMLDSAKey(t, mldsa.MLDSA87()), sums)
		}, false, "checksums.txt.mldsa.sig does not verify"},
		{"another release", func(trusted *mldsa.PrivateKey, _ []byte) []byte {
			return signMLDSA(trusted, []byte(releaseSums("v1.0.9", []byte("new exe"))))
		}, false, "checksums.txt.mldsa.sig does not verify"},
		{"made with a context string", func(trusted *mldsa.PrivateKey, sums []byte) []byte {
			sig, err := trusted.Sign(nil, sums, &mldsa.Options{Context: "other"})
			if err != nil {
				panic(err)
			}
			return sig
		}, false, "checksums.txt.mldsa.sig does not verify"},
		{"one bit changed", func(trusted *mldsa.PrivateKey, sums []byte) []byte {
			sig := signMLDSA(trusted, sums)
			sig[100] ^= 1
			return sig
		}, false, "checksums.txt.mldsa.sig does not verify"},
		{"ML-DSA-65", func(_ *mldsa.PrivateKey, sums []byte) []byte {
			return signMLDSA(newMLDSAKey(t, mldsa.MLDSA65()), sums)
		}, false, "checksums.txt.mldsa.sig is 3309 bytes, not 4627"},
		{"empty", func(*mldsa.PrivateKey, []byte) []byte { return []byte{} }, false, "checksums.txt.mldsa.sig is 0 bytes"},
		{"over the size cap", func(trusted *mldsa.PrivateKey, sums []byte) []byte {
			return bytes.Repeat(signMLDSA(trusted, sums), 2)
		}, false, "checksums.txt.mldsa.sig is larger than 8192 bytes"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setVersion(t, "1.0.0")
			exe := []byte("new exe")
			sums := releaseSums("v1.1.0", exe)
			exeDownloads := fakeReleaseWithMLDSA(t, "v1.1.0", exe, sums, ed25519.Sign(testSigningKey(t), []byte(sums)), c.sign)
			u := testUpdater(t)
			if err := u.check(); err != nil {
				t.Fatal(err)
			}
			if st := u.snapshot(); st.Available != "1.1.0" || (st.Blocked != "") != c.wantBlocked {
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
		})
	}
}

// A file that holds no ML-DSA-87 key trusts nobody and does not stop the good
// key next to it. With no good key, every signature is refused.
func TestUnusableMLDSAKeyFiles(t *testing.T) {
	good := newMLDSAKey(t, mldsa.MLDSA87())
	goodPEM := publicKeyPEM(t, good.PublicKey())
	edPub, _, _ := ed25519.GenerateKey(rand.Reader)
	sums := []byte("sums")
	old := mldsaVerifyKeys
	t.Cleanup(func() { mldsaVerifyKeys = old })
	for name, bad := range map[string][]byte{
		"placeholder": []byte("NOT A KEY\n"),
		"truncated":   goodPEM[:len(goodPEM)/2],
		"Ed25519":     publicKeyPEM(t, edPub),
		"ML-DSA-65":   publicKeyPEM(t, newMLDSAKey(t, mldsa.MLDSA65()).PublicKey()),
	} {
		mldsaVerifyKeys = parseMLDSAReleaseKeys(bad, goodPEM)
		if err := verifyChecksumsMLDSASignature(sums, signMLDSA(good, sums)); err != nil || len(mldsaVerifyKeys) != 1 {
			t.Errorf("%s: %d keys trusted, %v", name, len(mldsaVerifyKeys), err)
		}
		mldsaVerifyKeys = parseMLDSAReleaseKeys(bad)
		if err := verifyChecksumsMLDSASignature(sums, signMLDSA(good, sums)); err == nil || !strings.Contains(err.Error(), "no valid ML-DSA-87 release key") {
			t.Errorf("%s alone: err %v", name, err)
		}
	}
}

// scripts/sign-release.sh signs with OpenSSL, so what OpenSSL writes must be
// what the updater reads. The files are from OpenSSL 4.1 and a throwaway key.
func TestMLDSASignatureMadeByOpenSSL(t *testing.T) {
	old := mldsaVerifyKeys
	t.Cleanup(func() { mldsaVerifyKeys = old })
	mldsaVerifyKeys = parseMLDSAReleaseKeys([]byte(readFile(t, "testdata/openssl-mldsa87.pub")))
	sums := []byte(readFile(t, "testdata/openssl-checksums.txt"))
	sig := []byte(readFile(t, "testdata/openssl-checksums.txt.mldsa.sig"))
	if err := verifyChecksumsMLDSASignature(sums, sig); err != nil {
		t.Error(err)
	}
	if err := verifyChecksumsMLDSASignature(append(sums, '\n'), sig); err == nil {
		t.Error("the signature was accepted for other bytes")
	}
}

// The backup key is as good as the signing key: this is the release that
// replaces a lost or stolen signing key.
func TestUpdateInstallSignedByBackupKey(t *testing.T) {
	setVersion(t, "1.0.0")
	_, backup := testReleaseKeys(t)
	sums := releaseSums("v1.1.0", []byte("new exe"))
	fakeRelease(t, "v1.1.0", []byte("new exe"), sums, ed25519.Sign(backup, []byte(sums)))
	u := testUpdater(t)
	if err := u.check(); err != nil {
		t.Fatal(err)
	}
	if err := u.install(); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, u.exe); got != "new exe" {
		t.Fatalf("exe holds %q", got)
	}
}

// One key file that is not a key trusts nobody and does not stop the good
// key next to it.
func TestOneUnusableKeyFile(t *testing.T) {
	goodPub, good, _ := ed25519.GenerateKey(rand.Reader)
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	goodPEM := publicKeyPEM(t, goodPub)
	sums := []byte(releaseSums("v1.1.0", []byte("new exe")))
	cases := map[string][]byte{
		"empty":       {},
		"placeholder": []byte("NOT A KEY. The backup key goes here.\n"),
		"truncated":   goodPEM[:len(goodPEM)/2],
		"changed":     bytes.Replace(goodPEM, []byte("MCow"), []byte("MCox"), 1),
	}
	old := releaseVerifyKeys
	t.Cleanup(func() { releaseVerifyKeys = old })
	for name, bad := range cases {
		t.Run(name, func(t *testing.T) {
			for _, files := range [][][]byte{{bad, goodPEM}, {goodPEM, bad}} {
				releaseVerifyKeys = parseReleaseKeys(files...)
				if len(releaseVerifyKeys) != 1 {
					t.Fatalf("%d keys trusted, want 1", len(releaseVerifyKeys))
				}
				if err := verifyChecksumsSignature(sums, ed25519.Sign(good, sums)); err != nil {
					t.Errorf("the good key is refused: %v", err)
				}
				if err := verifyChecksumsSignature(sums, ed25519.Sign(other, sums)); err == nil {
					t.Error("an unknown key is accepted")
				}
			}
			releaseVerifyKeys = parseReleaseKeys(bad, bad)
			if err := verifyChecksumsSignature(sums, ed25519.Sign(good, sums)); err == nil {
				t.Error("a build with no usable key accepts a signature")
			}
		})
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
	// backup is the backup key of the case that runs, set before its release
	// function is called.
	var backup ed25519.PrivateKey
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
		{"tampered backup signature", func(ed25519.PrivateKey) (string, []byte) {
			sig := ed25519.Sign(backup, []byte(sums))
			sig[40] ^= 1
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
		{"signature of another release, by the backup key", func(ed25519.PrivateKey) (string, []byte) {
			return sums, ed25519.Sign(backup, []byte(releaseSums("v1.0.9", newExe)))
		}, "does not verify"},
		{"one byte added to checksums", func(k ed25519.PrivateKey) (string, []byte) {
			return sums + "\n", ed25519.Sign(k, []byte(sums))
		}, "does not verify"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setVersion(t, "1.0.0")
			var trusted ed25519.PrivateKey
			trusted, backup = testReleaseKeys(t)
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

// A build with no embedded key that parses refuses every release instead of
// panicking.
func TestUpdateWithoutReleaseKeyRefuses(t *testing.T) {
	setVersion(t, "1.0.0")
	signedRelease(t, "v1.1.0", []byte("new exe"))
	releaseVerifyKeys = nil // signedRelease's cleanup puts the real keys back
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
