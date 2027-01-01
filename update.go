package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/sha256"
	"crypto/x509"
	"embed"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Version is set by the release workflow:
//
//	-ldflags "-X main.Version=1.2.3"
//
// A plain `go build` leaves it as "dev". A dev build never checks for
// updates and never replaces itself.
var Version = "dev"

const (
	updateRepo = "jeffdafoe/devsync"

	// The two files that the release workflow attaches to each release.
	// checksums.txt holds a header line that names the release (see
	// releaseHeaderPrefix) and "<sha256 hex>  devsync.exe".
	updateExeAsset       = "devsync.exe"
	updateChecksumsAsset = "checksums.txt"

	// releaseHeaderPrefix starts the line of checksums.txt that names the
	// release: "# devsync release v1.2.3". The signature covers it, so a
	// signed checksums.txt is good only for its own tag: an older signed
	// release published again under a newer tag is refused. The product name
	// stops a checksums.txt that the same key signed for another project.
	// sha256sum -c skips lines that start with "#".
	releaseHeaderPrefix = "# devsync release "

	// updateSignatureAsset is the Ed25519 signature over the exact bytes of
	// checksums.txt, 64 raw bytes. The release workflow does not make it: the
	// maintainer adds it with scripts/sign-release.sh, using a release key
	// that GitHub never has, and only then publishes the release.
	updateSignatureAsset = "checksums.txt.sig"

	// updateMLDSASignatureAsset is the second signature over the same bytes,
	// by ML-DSA-87, which a quantum computer cannot forge either: 4627 raw
	// bytes, with an empty context string, as OpenSSL makes it. Both are
	// required, so breaking one of the two algorithms is not enough. Versions
	// from before it read only updateSignatureAsset, so each release keeps
	// that one and they can still update.
	updateMLDSASignatureAsset = "checksums.txt.mldsa.sig"

	// These cap how much of each download is read. The real files are about
	// 100 bytes, 64 bytes, 4627 bytes and about 10 MB.
	maxChecksumsSize      = 1 << 20
	maxSignatureSize      = 1 << 10
	maxMLDSASignatureSize = 8 << 10
	maxExeSize            = 200 << 20

	updateCheckEvery = 24 * time.Hour
)

// updateAPIBase is a variable so the tests can point it at a local fake
// server. Production code never changes it.
var updateAPIBase = "https://api.github.com"

// releaseKeyFiles holds the public halves of the release keys, each a PEM
// file in the repository. The go:embed line copies every file that matches
// a pattern into the exe at build time.
//
//   - release-ed25519.pub and release-mldsa87.pub are the signing keys.
//   - release-ed25519-backup.pub and release-mldsa87-backup.pub are the backup
//     keys. Their private halves are kept apart from the signing keys and sign
//     only when a signing key is lost or stolen (README, "Change or replace a
//     release key").
//
// scripts/sign-release.sh uses the same patterns, so the updater and the
// script cannot disagree about which keys are trusted. A stray file with
// such a name would be trusted too; TestReleaseKeysAreTheRealOnes names the
// files that may be here.
//
//go:embed release-ed25519*.pub release-mldsa87*.pub
var releaseKeyFiles embed.FS

// releaseVerifyKeys and mldsaVerifyKeys are the trust sets: checksums.txt.sig
// by any one of the first and checksums.txt.mldsa.sig by any one of the second
// are accepted. They are fixed when the exe is built; no flag, setting or file
// on disk adds a key. They are variables so the tests can use keys that they
// make themselves. Production code never changes them.
var (
	releaseVerifyKeys = parseReleaseKeys(embeddedKeyFiles("release-ed25519")...)
	mldsaVerifyKeys   = parseMLDSAReleaseKeys(embeddedKeyFiles("release-mldsa87")...)
)

// embeddedKeyFiles returns the bytes of each embedded key file whose name
// starts with prefix. Reading an embedded file cannot fail in practice; if it
// did, the key would be missing from the set, so nothing extra is trusted.
func embeddedKeyFiles(prefix string) [][]byte {
	var files [][]byte
	entries, _ := releaseKeyFiles.ReadDir(".")
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), prefix) {
			continue
		}
		if data, err := releaseKeyFiles.ReadFile(entry.Name()); err == nil {
			files = append(files, data)
		}
	}
	return files
}

// parseReleaseKeys returns the keys that parse. A file that does not parse
// is never trusted, but it does not stop the other key: a devsync that
// refused everything because of one damaged file could not be repaired by an
// update. TestReleaseKeysAreTheRealOnes stops such a file before it ships.
func parseReleaseKeys(files ...[]byte) []ed25519.PublicKey {
	var keys []ed25519.PublicKey
	for _, data := range files {
		if key := parseReleaseKey(data); key != nil {
			keys = append(keys, key)
		}
	}
	return keys
}

// parseMLDSAReleaseKeys does the same for the ML-DSA-87 keys. The smaller
// ML-DSA-44 and ML-DSA-65 have the same Go type, so the size is checked too.
func parseMLDSAReleaseKeys(files ...[]byte) []*mldsa.PublicKey {
	var keys []*mldsa.PublicKey
	for _, data := range files {
		if key, ok := parsePublicKey(data).(*mldsa.PublicKey); ok && key.Parameters() == mldsa.MLDSA87() {
			keys = append(keys, key)
		}
	}
	return keys
}

// parseReleaseKey reads a PEM "PUBLIC KEY" block that holds an Ed25519 key.
// It returns nil for anything else.
func parseReleaseKey(data []byte) ed25519.PublicKey {
	// A type assertion with ", ok" gives nil instead of a panic when the
	// key is of another type (RSA, ECDSA).
	pub, ok := parsePublicKey(data).(ed25519.PublicKey)
	if !ok {
		return nil
	}
	return pub
}

// parsePublicKey reads a PEM "PUBLIC KEY" block that holds any kind of key. It
// returns nil for anything else.
func parsePublicKey(data []byte) any {
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "PUBLIC KEY" {
		return nil
	}
	key, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil
	}
	return key
}

// updateStatus is what the page shows. Available is the newer version, or ""
// when there is none.
//
// Installing is true during the download. Restarting is true from the moment
// the new exe is in place until this process ends, so the page keeps the
// button off and says what is going on for the whole time.
//
// Blocked says why Available cannot be installed at all (the release has no
// signature). The page shows it in place of the button. It is "" when the
// version can be installed.
type updateStatus struct {
	Available  string `json:"available"`
	Blocked    string `json:"blocked"`
	Installing bool   `json:"installing"`
	Restarting bool   `json:"restarting"`
	Error      string `json:"error"`
}

// updater finds a newer release and, after a click in the page, installs it.
// It never installs by itself.
type updater struct {
	exe string
	// log writes one line to the page's log.
	log func(kind, format string, args ...any)

	// mu guards the fields below. The check runs on its own goroutine and
	// the page reads the status every 250 ms from another one.
	mu                sync.Mutex
	status            updateStatus
	tag               string
	exeURL            string
	checksumsURL      string
	signatureURL      string
	mldsaSignatureURL string
}

type githubRelease struct {
	TagName string        `json:"tag_name"`
	Assets  []githubAsset `json:"assets"`
}

type githubAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

// oldExePath is where the running exe goes during an update. Windows does
// not let a running exe be overwritten or deleted, but it can be renamed.
func oldExePath(exe string) string {
	return strings.TrimSuffix(exe, ".exe") + ".old.exe"
}

// run checks at start and then once per day. It returns at once for a dev
// build.
func (u *updater) run() {
	if Version == "dev" {
		return
	}
	// The exe that the last update renamed. Its process has ended by now.
	os.Remove(oldExePath(u.exe))
	for {
		if err := u.check(); err != nil {
			u.log("warn", "Update check failed: %v", err)
		}
		time.Sleep(updateCheckEvery)
	}
}

// check asks GitHub for the latest release and records it when it is newer
// than this build and has the exe and checksums.txt. A release without
// checksums.txt.sig is recorded as blocked: the page says that it exists and
// why it is not installed.
func (u *updater) check() error {
	rel, err := fetchLatestRelease()
	if err != nil {
		return err
	}
	// Only a strictly newer version is offered: an older or equal "latest"
	// (a release made by mistake, or one made to roll users back to a version
	// with a known hole) is never installed. Release tags start with "v", so
	// a tag without it is refused; the rest goes through versionNewer, which
	// refuses a version that does not parse. The format says nothing about
	// who made the release; that is up to the release workflow and rulesets.
	latest, ok := strings.CutPrefix(rel.TagName, "v")
	if !ok {
		return fmt.Errorf("latest release tag %q does not start with v", rel.TagName)
	}
	if !versionNewer(latest, Version) {
		return nil
	}
	exeURL := findAsset(rel.Assets, updateExeAsset)
	checksumsURL := findAsset(rel.Assets, updateChecksumsAsset)
	// Without checksums.txt there is nothing to verify the exe against, so
	// the release is not offered.
	if exeURL == "" || checksumsURL == "" {
		return fmt.Errorf("release %s does not have %s and %s", rel.TagName, updateExeAsset, updateChecksumsAsset)
	}
	signatureURL := findAsset(rel.Assets, updateSignatureAsset)
	mldsaSignatureURL := findAsset(rel.Assets, updateMLDSASignatureAsset)
	blocked := ""
	if signatureURL == "" {
		blocked = "It has no signature (" + updateSignatureAsset + "). devsync installs only signed releases."
	} else if mldsaSignatureURL == "" {
		blocked = "It has no second signature (" + updateMLDSASignatureAsset + "). devsync installs only releases with both."
	}
	u.mu.Lock()
	isNew := u.status.Available != latest
	u.status.Available = latest
	u.status.Blocked = blocked
	u.tag = rel.TagName
	u.exeURL = exeURL
	u.checksumsURL = checksumsURL
	u.signatureURL = signatureURL
	u.mldsaSignatureURL = mldsaSignatureURL
	u.mu.Unlock()
	if isNew {
		if blocked != "" {
			u.log("warn", "Version %s is out but is not fully signed, so it is not installed (this is %s)", latest, Version)
		} else {
			u.log("info", "Version %s is available (this is %s)", latest, Version)
		}
	}
	return nil
}

func (u *updater) snapshot() updateStatus {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.status
}

// install downloads the release that check found, verifies it and puts it
// in place of the running exe. The caller restarts devsync when it returns
// nil. A failure leaves the running exe where it was.
func (u *updater) install() error {
	u.mu.Lock()
	if u.status.Available == "" || u.status.Blocked != "" || u.status.Installing || u.status.Restarting {
		u.mu.Unlock()
		return errors.New("no update to install")
	}
	u.status.Installing = true
	u.status.Error = ""
	version := u.status.Available
	tag := u.tag
	exeURL := u.exeURL
	checksumsURL := u.checksumsURL
	signatureURL := u.signatureURL
	mldsaSignatureURL := u.mldsaSignatureURL
	u.mu.Unlock()

	u.log("info", "Downloading version %s", version)
	err := downloadAndReplace(u.exe, tag, exeURL, checksumsURL, signatureURL, mldsaSignatureURL)

	u.mu.Lock()
	u.status.Installing = false
	if err != nil {
		u.status.Error = err.Error()
	} else {
		u.status.Restarting = true
	}
	u.mu.Unlock()
	if err != nil {
		u.log("error", "Update failed: %v; this is still version %s", err, Version)
	} else {
		u.log("info", "Version %s is in place. Restarting", version)
	}
	return err
}

// restartFailed is for the case where the new exe is in place but the new
// process could not be started. The next start by hand runs the new version.
func (u *updater) restartFailed(err error) {
	u.mu.Lock()
	u.status.Restarting = false
	u.status.Error = "updated, but cannot restart devsync: " + err.Error() + ". Close devsync and start it again."
	u.mu.Unlock()
	u.log("warn", "Updated, but cannot restart devsync: %v. Close and start it again.", err)
}

func findAsset(assets []githubAsset, name string) string {
	for _, a := range assets {
		if a.Name == name {
			return a.BrowserDownloadURL
		}
	}
	return ""
}

func fetchLatestRelease() (*githubRelease, error) {
	client := &http.Client{Timeout: 15 * time.Second}
	req, err := http.NewRequest("GET", updateAPIBase+"/repos/"+updateRepo+"/releases/latest", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "devsync/"+Version)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub returned %d", resp.StatusCode)
	}
	var rel githubRelease
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&rel); err != nil {
		return nil, err
	}
	return &rel, nil
}

// versionNewer reports whether version a is newer than b. Both are
// "major.minor.patch" with an optional "-suffix" for a pre-release. With the
// same numbers, a release is newer than its pre-release. A version that does
// not parse is never newer, so a strange tag cannot start an update.
func versionNewer(a, b string) bool {
	an, apre, ok := parseVersion(a)
	if !ok {
		return false
	}
	bn, bpre, ok := parseVersion(b)
	if !ok {
		return false
	}
	for i := range an {
		if an[i] != bn[i] {
			return an[i] > bn[i]
		}
	}
	return !apre && bpre
}

func parseVersion(v string) (nums [3]int, pre bool, ok bool) {
	core, _, pre := strings.Cut(v, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return nums, false, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return nums, false, false
		}
		nums[i] = n
	}
	return nums, pre, true
}

// downloadAndReplace checks the release's checksums.txt against its
// signature and its tag, downloads the new exe next to the running one,
// checks the exe's SHA-256 against checksums.txt, and only then swaps the
// two files.
func downloadAndReplace(exe, tag, exeURL, checksumsURL, signatureURL, mldsaSignatureURL string) error {
	client := &http.Client{Timeout: 5 * time.Minute}

	// The small files first: a release with a bad signature, a checksums.txt
	// for another tag or no usable entry fails before the big download.
	want, err := fetchExpectedDigest(client, tag, checksumsURL, signatureURL, mldsaSignatureURL)
	if err != nil {
		return err
	}

	resp, err := client.Get(exeURL)
	if err != nil {
		return fmt.Errorf("download: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download returned %d", resp.StatusCode)
	}

	// The download goes into the exe's own folder, so the rename below stays
	// on one drive and cannot leave half a file at the exe's path.
	newPath := exe + ".new"
	tmp, err := os.Create(newPath)
	if err != nil {
		return fmt.Errorf("create %s: %w", newPath, err)
	}
	// io.MultiWriter sends each byte to the file and to the hasher, so the
	// file is read only once. One byte past the cap shows a too-large file.
	hasher := sha256.New()
	size, err := io.Copy(io.MultiWriter(tmp, hasher), io.LimitReader(resp.Body, maxExeSize+1))
	closeErr := tmp.Close()
	if err == nil {
		err = closeErr
	}
	if err == nil && size > maxExeSize {
		err = fmt.Errorf("%s is larger than %d bytes", updateExeAsset, maxExeSize)
	}
	if err != nil {
		os.Remove(newPath)
		return fmt.Errorf("download: %w", err)
	}
	if got := hasher.Sum(nil); !bytes.Equal(got, want) {
		os.Remove(newPath)
		return fmt.Errorf("checksum mismatch for %s: %s says %s, download is %s",
			updateExeAsset, updateChecksumsAsset, hex.EncodeToString(want), hex.EncodeToString(got))
	}
	return swapExe(exe, newPath)
}

// swapExe moves the running exe aside and the verified download into its
// place. If the second rename fails, the running exe goes back.
func swapExe(exe, newPath string) error {
	old := oldExePath(exe)
	os.Remove(old)
	if err := os.Rename(exe, old); err != nil {
		os.Remove(newPath)
		return fmt.Errorf("rename the running exe: %w", err)
	}
	if err := os.Rename(newPath, exe); err != nil {
		os.Rename(old, exe)
		os.Remove(newPath)
		return fmt.Errorf("put the new exe in place: %w", err)
	}
	return nil
}

// fetchExpectedDigest downloads checksums.txt and its two signatures, checks
// both over the exact bytes of checksums.txt and that checksums.txt names tag,
// and only then returns the SHA-256 listed for devsync.exe.
func fetchExpectedDigest(client *http.Client, tag, checksumsURL, signatureURL, mldsaSignatureURL string) ([]byte, error) {
	if signatureURL == "" {
		return nil, fmt.Errorf("the release has no %s", updateSignatureAsset)
	}
	if mldsaSignatureURL == "" {
		return nil, fmt.Errorf("the release has no %s", updateMLDSASignatureAsset)
	}
	body, err := fetchSmallFile(client, checksumsURL, updateChecksumsAsset, maxChecksumsSize)
	if err != nil {
		return nil, err
	}
	sig, err := fetchSmallFile(client, signatureURL, updateSignatureAsset, maxSignatureSize)
	if err != nil {
		return nil, err
	}
	mldsaSig, err := fetchSmallFile(client, mldsaSignatureURL, updateMLDSASignatureAsset, maxMLDSASignatureSize)
	if err != nil {
		return nil, err
	}
	if err := verifyChecksumsSignature(body, sig); err != nil {
		return nil, err
	}
	if err := verifyChecksumsMLDSASignature(body, mldsaSig); err != nil {
		return nil, err
	}
	if err := checkReleaseHeader(body, tag); err != nil {
		return nil, err
	}
	return parseChecksums(body, updateExeAsset)
}

// checkReleaseHeader checks that checksums.txt has exactly one header line
// and that it names tag, the tag of the release being installed.
func checkReleaseHeader(body []byte, tag string) error {
	var named []string
	for _, line := range strings.Split(string(body), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimRight(line, "\r"), releaseHeaderPrefix); ok {
			named = append(named, rest)
		}
	}
	if len(named) != 1 {
		return fmt.Errorf("%s must have one %q line, and has %d", updateChecksumsAsset, releaseHeaderPrefix+tag, len(named))
	}
	if named[0] != tag {
		return fmt.Errorf("%s is signed for release %q, not %s", updateChecksumsAsset, named[0], tag)
	}
	return nil
}

// fetchSmallFile downloads a release file of at most max bytes.
func fetchSmallFile(client *http.Client, url, name string, max int64) ([]byte, error) {
	resp, err := client.Get(url)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download %s returned %d", name, resp.StatusCode)
	}
	// Read one byte past the cap: io.LimitReader just stops at the limit, so
	// without the extra byte an oversized file would look complete and a
	// conflicting entry after the cut would go unseen.
	body, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", name, err)
	}
	if int64(len(body)) > max {
		return nil, fmt.Errorf("%s is larger than %d bytes", name, max)
	}
	return body, nil
}

// verifyChecksumsSignature checks sig (checksums.txt.sig) against the exact
// bytes of checksums.txt, with each release key. This is what ties a release
// to the maintainer: a release workflow, or anyone else with write access to
// the repository, can publish a checksums.txt, but only the holder of a
// release key's private half can make a signature over it that verifies.
func verifyChecksumsSignature(checksums, sig []byte) error {
	if len(releaseVerifyKeys) == 0 {
		return errors.New("this build has no valid release key, so it cannot check a signature")
	}
	if len(sig) != ed25519.SignatureSize {
		return fmt.Errorf("%s is %d bytes, not %d", updateSignatureAsset, len(sig), ed25519.SignatureSize)
	}
	for _, key := range releaseVerifyKeys {
		if ed25519.Verify(key, checksums, sig) {
			return nil
		}
	}
	return fmt.Errorf("%s does not verify: %s is not signed with a release key that this version trusts", updateSignatureAsset, updateChecksumsAsset)
}

// verifyChecksumsMLDSASignature does the same for checksums.txt.mldsa.sig and
// the ML-DSA-87 release keys.
func verifyChecksumsMLDSASignature(checksums, sig []byte) error {
	if len(mldsaVerifyKeys) == 0 {
		return errors.New("this build has no valid ML-DSA-87 release key, so it cannot check the second signature")
	}
	if want := mldsa.MLDSA87().SignatureSize(); len(sig) != want {
		return fmt.Errorf("%s is %d bytes, not %d", updateMLDSASignatureAsset, len(sig), want)
	}
	for _, key := range mldsaVerifyKeys {
		// nil options mean an empty context string, as OpenSSL signs.
		if mldsa.Verify(key, checksums, sig, nil) == nil {
			return nil
		}
	}
	return fmt.Errorf("%s does not verify: %s is not signed with an ML-DSA-87 release key that this version trusts", updateMLDSASignatureAsset, updateChecksumsAsset)
}

// parseChecksums finds name in a checksums.txt body. Each entry is
// "<sha256 hex>  <file name>" (the sha256sum format; a leading "*" on the
// name marks binary mode and is ignored). Other lines, such as the header,
// are skipped. It fails when the file has no
// entry for name, when the entry is not a SHA-256, or when two entries for
// name disagree.
func parseChecksums(body []byte, name string) ([]byte, error) {
	var found []byte
	for _, line := range strings.Split(string(body), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || strings.TrimPrefix(fields[1], "*") != name {
			continue
		}
		digest, err := hex.DecodeString(fields[0])
		if err != nil || len(digest) != sha256.Size {
			return nil, fmt.Errorf("%s has a malformed entry for %s", updateChecksumsAsset, name)
		}
		if found != nil && !bytes.Equal(found, digest) {
			return nil, fmt.Errorf("%s has conflicting entries for %s", updateChecksumsAsset, name)
		}
		found = digest
	}
	if found == nil {
		return nil, fmt.Errorf("%s has no entry for %s", updateChecksumsAsset, name)
	}
	return found, nil
}
