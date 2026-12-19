package update

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/mod/semver"

	"github.com/wandering-compiler/w17ctl/internal/core"
)

// The release this command installs comes from GitHub, fetched and checked
// here, in this process. It used to download install.sh and run it with
// sh: whoever controlled the installer's host ran code on every machine
// that updated, whatever the checks inside the script said. Now nothing
// downloaded is executed before it is verified, and the installer stays
// what it is for — a first install, where there is no w17ctl yet.

// releaseRepo is the repository w17ctl is released from.
const releaseRepo = "wandering-compiler/w17ctl"

// The hosts a release is read from; variables so the tests can serve one.
var (
	githubURL = "https://github.com"
	apiURL    = "https://api.github.com"
)

// httpClient fetches over HTTPS only: a redirect to plain HTTP is refused, so
// what arrives came from where it was asked for. Tests replace it.
var httpClient = &http.Client{
	Timeout: 2 * time.Minute,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" && !insecureForTests {
			return fmt.Errorf("refusing a redirect to %s: not https", req.URL.Redacted())
		}
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		return nil
	},
}

// insecureForTests lets the test servers speak plain HTTP.
var insecureForTests bool

// maxBinary bounds the binary extracted from an archive.
const maxBinary = 512 << 20

// runInstaller resolves and installs a release, taking the installer's own
// arguments: --dir DIR, --version TAG, --pre, --print-version (which prints
// the release that would be installed, on stdout, and changes nothing).
func runInstaller(args []string) (string, error) {
	var dir, version string
	pre, printOnly := false, false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--dir", "--version":
			if i+1 >= len(args) {
				return "", fmt.Errorf("%s needs a value", args[i])
			}
			if args[i] == "--dir" {
				dir = args[i+1]
			} else {
				version = args[i+1]
			}
			i++
		case "--pre":
			pre = true
		case "--print-version":
			printOnly = true
		default:
			return "", fmt.Errorf("unknown option %s", args[i])
		}
	}
	tag, err := resolveRelease(version, pre)
	if err != nil {
		return "", err
	}
	if printOnly {
		return tag + "\n", nil
	}
	// Never back down unasked: a resolver led astray (a stale listing, a
	// tampered answer) must not install an older build, which may be the
	// one a later release fixed. --version says it on purpose.
	if version == "" && semver.IsValid(core.Version) && semver.Compare(tag, core.Version) < 0 {
		return "", fmt.Errorf("the newest release found is %s, older than this binary (%s) — refusing to downgrade; pass --version %s to install it anyway", tag, core.Version, tag)
	}
	if dir == "" {
		return "", errors.New("no directory to install into")
	}
	if err := installRelease(tag, dir); err != nil {
		return "", err
	}
	return tag + "\n", nil
}

// resolveRelease is the release to install: version itself (a tag), the
// newest release of any kind with pre, else the newest stable one.
func resolveRelease(version string, pre bool) (string, error) {
	switch {
	case version != "":
		if !semver.IsValid(version) {
			return "", fmt.Errorf("--version %q is not a release tag (vMAJOR.MINOR.PATCH[-PRE])", version)
		}
		return version, nil
	case pre:
		return newestRelease()
	}
	return latestStable()
}

// latestStable reads GitHub's /releases/latest redirect: the newest stable
// release (prereleases never are), with no API call and so no rate limit.
func latestStable() (string, error) {
	req, err := http.NewRequest(http.MethodHead, githubURL+"/"+releaseRepo+"/releases/latest", nil)
	if err != nil {
		return "", err
	}
	c := *httpClient
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Do(req)
	if err != nil {
		return "", fmt.Errorf("resolve the latest release: %w", err)
	}
	_ = resp.Body.Close()
	loc := resp.Header.Get("Location")
	i := strings.LastIndex(loc, "/tag/")
	if i < 0 {
		return "", errors.New("no stable release yet — use --pre for the newest prerelease, or --version vX.Y.Z-rc.N for a specific one")
	}
	tag := loc[i+len("/tag/"):]
	if !semver.IsValid(tag) {
		return "", fmt.Errorf("the latest release's tag %q is not a version", tag)
	}
	return tag, nil
}

// newestRelease is the highest release of any kind by semver. Never the API's
// first row: the list is ordered by creation, and on 2026-09-08 its first row
// was v0.1.0-rc.9 while rc.10 existed — the older build, which shipped a
// defect the newer one fixed. semver orders rc.10 above rc.9 and a release
// above its prereleases. GITHUB_TOKEN, when set, lifts the API's
// per-address limit; a token the API refuses falls back to no token.
func newestRelease() (string, error) {
	url := apiURL + "/repos/" + releaseRepo + "/releases?per_page=100"
	body, err := apiGet(url, os.Getenv("GITHUB_TOKEN"))
	if err != nil && os.Getenv("GITHUB_TOKEN") != "" {
		body, err = apiGet(url, "")
	}
	if err != nil {
		return "", fmt.Errorf("list the releases: %w", err)
	}
	var releases []struct {
		Tag   string `json:"tag_name"`
		Draft bool   `json:"draft"`
	}
	if err := json.Unmarshal(body, &releases); err != nil {
		return "", fmt.Errorf("list the releases: %w", err)
	}
	newest := ""
	for _, r := range releases {
		if r.Draft || !semver.IsValid(r.Tag) {
			continue
		}
		if newest == "" || semver.Compare(r.Tag, newest) > 0 {
			newest = r.Tag
		}
	}
	if newest == "" {
		return "", errors.New("no releases found")
	}
	return newest, nil
}

func apiGet(url, token string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 8<<20))
}

// installRelease downloads tag's archive for this platform and its
// SHA256SUMS, checks the archive against them — not optional, and no flag
// skips it — and replaces dir/w17ctl with the binary inside, atomically.
func installRelease(tag, dir string) error {
	asset := fmt.Sprintf("w17ctl_%s_%s_%s.tar.gz", tag, runtime.GOOS, runtime.GOARCH)
	base := githubURL + "/" + releaseRepo + "/releases/download/" + tag + "/"
	fmt.Fprintf(os.Stderr, "update: fetching %s (%s)\n", asset, tag)
	archive, err := fetch(base + asset)
	if err != nil {
		return err
	}
	sums, err := fetch(base + "SHA256SUMS")
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "update: verifying checksum\n")
	want, err := sumFor(sums, asset)
	if err != nil {
		return err
	}
	got := sha256.Sum256(archive)
	if hex.EncodeToString(got[:]) != want {
		return fmt.Errorf("%s does not match the release's SHA256SUMS — refusing to install", asset)
	}
	bin, err := binaryFrom(archive)
	if err != nil {
		return fmt.Errorf("%s: %w", asset, err)
	}
	return replaceBinary(dir, bin)
}

// fetch downloads url, up to five times: GitHub's release downloads fail now
// and then on their own (an HTTP 618 for a second).
func fetch(url string) ([]byte, error) {
	var last error
	for n := 1; n <= 5; n++ {
		if n > 1 {
			fmt.Fprintf(os.Stderr, "update: download failed, retrying (%d/4)\n", n-1)
			time.Sleep(retryDelay(n))
		}
		resp, err := httpClient.Get(url) //nolint:noctx // bounded by the client's timeout
		if err != nil {
			last = err
			continue
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxBinary))
		_ = resp.Body.Close()
		if err == nil && resp.StatusCode == http.StatusOK {
			return body, nil
		}
		last = fmt.Errorf("%s", resp.Status)
		if err != nil {
			last = err
		}
	}
	return nil, fmt.Errorf("could not download %s: %w", url, last)
}

// retryDelay is the wait before attempt n; the tests shorten it.
var retryDelay = func(n int) time.Duration { return time.Duration(n*2) * time.Second }

// sumFor is asset's SHA-256 in a SHA256SUMS file (`<hex>  <name>` lines).
func sumFor(sums []byte, asset string) (string, error) {
	sc := bufio.NewScanner(strings.NewReader(string(sums)))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && strings.TrimPrefix(f[1], "*") == asset && len(f[0]) == 64 {
			return strings.ToLower(f[0]), nil
		}
	}
	return "", fmt.Errorf("the release's SHA256SUMS has no line for %s — refusing to install unverified", asset)
}

// binaryFrom is the w17ctl entry of a .tar.gz archive.
func binaryFrom(archive []byte) ([]byte, error) {
	gz, err := gzip.NewReader(strings.NewReader(string(archive)))
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil, errors.New("no w17ctl binary in the archive")
		}
		if err != nil {
			return nil, err
		}
		if h.Typeflag != tar.TypeReg || filepath.Clean(h.Name) != "w17ctl" {
			continue
		}
		return io.ReadAll(io.LimitReader(tr, maxBinary))
	}
}

// replaceBinary writes bin beside dir/w17ctl and renames it over: a running
// w17ctl keeps its old file, and a failure leaves the old binary in place.
func replaceBinary(dir string, bin []byte) error {
	tmp, err := os.CreateTemp(dir, ".w17ctl.new-*")
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("%s is not writable — run `sudo w17ctl update --dir %s`, or pass --dir to install elsewhere", dir, dir)
		}
		return err
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if _, err := tmp.Write(bin); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(name, 0o755); err != nil { //nolint:gosec // G302: an executable
		return err
	}
	if err := os.Rename(name, filepath.Join(dir, "w17ctl")); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "update: installed %s\n", filepath.Join(dir, "w17ctl"))
	return nil
}
