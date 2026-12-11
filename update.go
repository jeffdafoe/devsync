package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	// checksums.txt holds "<sha256 hex>  devsync.exe".
	updateExeAsset       = "devsync.exe"
	updateChecksumsAsset = "checksums.txt"

	// maxChecksumsSize and maxExeSize cap how much of each download is read.
	// The real files are about 100 bytes and about 10 MB.
	maxChecksumsSize = 1 << 20
	maxExeSize       = 200 << 20

	updateCheckEvery = 24 * time.Hour
)

// updateAPIBase is a variable so the tests can point it at a local fake
// server. Production code never changes it.
var updateAPIBase = "https://api.github.com"

// updateStatus is what the page shows. Available is the newer version, or ""
// when there is none.
//
// Installing is true during the download. Restarting is true from the moment
// the new exe is in place until this process ends, so the page keeps the
// button off and says what is going on for the whole time.
type updateStatus struct {
	Available  string `json:"available"`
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
	mu           sync.Mutex
	status       updateStatus
	exeURL       string
	checksumsURL string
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
// than this build and has both files.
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
	u.mu.Lock()
	isNew := u.status.Available != latest
	u.status.Available = latest
	u.exeURL = exeURL
	u.checksumsURL = checksumsURL
	u.mu.Unlock()
	if isNew {
		u.log("info", "Version %s is available (this is %s)", latest, Version)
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
	if u.status.Available == "" || u.status.Installing || u.status.Restarting {
		u.mu.Unlock()
		return errors.New("no update to install")
	}
	u.status.Installing = true
	u.status.Error = ""
	version := u.status.Available
	exeURL := u.exeURL
	checksumsURL := u.checksumsURL
	u.mu.Unlock()

	u.log("info", "Downloading version %s", version)
	err := downloadAndReplace(u.exe, exeURL, checksumsURL)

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

// downloadAndReplace downloads the new exe next to the running one, checks
// its SHA-256 against the release's checksums.txt, and only then swaps the
// two files.
func downloadAndReplace(exe, exeURL, checksumsURL string) error {
	client := &http.Client{Timeout: 5 * time.Minute}

	// The small file first: a release with no usable entry fails before the
	// big download.
	want, err := fetchExpectedDigest(client, checksumsURL)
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

// fetchExpectedDigest downloads checksums.txt and returns the SHA-256 listed
// for devsync.exe.
func fetchExpectedDigest(client *http.Client, checksumsURL string) ([]byte, error) {
	resp, err := client.Get(checksumsURL)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", updateChecksumsAsset, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download %s returned %d", updateChecksumsAsset, resp.StatusCode)
	}
	// Read one byte past the cap: io.LimitReader just stops at the limit, so
	// without the extra byte an oversized file would look complete and a
	// conflicting entry after the cut would go unseen.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxChecksumsSize+1))
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", updateChecksumsAsset, err)
	}
	if len(body) > maxChecksumsSize {
		return nil, fmt.Errorf("%s is larger than %d bytes", updateChecksumsAsset, maxChecksumsSize)
	}
	return parseChecksums(body, updateExeAsset)
}

// parseChecksums finds name in a checksums.txt body. Each line is
// "<sha256 hex>  <file name>" (the sha256sum format; a leading "*" on the
// name marks binary mode and is ignored). It fails when the file has no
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
