package main

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Updates come from the GitHub releases of this project and from nowhere else.
//
//	Check     reads the list of releases. Nothing about the person is sent.
//	download  fetches the zip and compares it with the SHA-256 that GitHub
//	          recorded when the zip was uploaded.
//	swap      puts the new program in place of the old one and keeps the old one
//	          until the new one has started.
//
// Whoever can publish a release in this repository can send a program to
// everyone who updates, so its GitHub account needs two-factor login.

const (
	updateRepo   = "MS-kitchN/cs2-demo-extractor"
	releasesPage = "https://github.com/" + updateRepo + "/releases"
	maxUpdate    = 100 << 20
	exeName      = "CS2 Demo Extractor.exe"
)

var updateAPI = "https://api.github.com" // replaced in tests

// The version is read from the name of the zip and not from the release's tag,
// which is typed by hand: "v1.10" for 1.1.0 would look newer than 1.2.0.
var assetRe = regexp.MustCompile(`^cs2-demo-extractor-v(\d+\.\d+\.\d+)\.zip$`)

// Update is what the window shows.
type Update struct {
	Version  string  `json:"version"` // newer version, "" if there is none
	Notes    string  `json:"notes"`
	Stage    string  `json:"stage"` // "", checking, downloading, installing
	Progress float64 `json:"progress"`
	Checked  bool    `json:"checked"`
	Error    string  `json:"error"`
}

type Updater struct {
	changed func()
	restart chan string // receives the program to hand over to
	http    *http.Client

	mu     sync.Mutex
	st     Update
	url    string
	digest string
	size   int64
}

func NewUpdater(changed func()) *Updater {
	u := &Updater{changed: changed, restart: make(chan string, 1)}
	u.http = &http.Client{CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if len(via) > 5 || !fromGitHub(r.URL) {
			return errors.New("the download was sent somewhere other than GitHub")
		}
		return nil
	}}
	return u
}

func fromGitHub(u *url.URL) bool {
	if api, err := url.Parse(updateAPI); err == nil && u.Scheme == api.Scheme && u.Host == api.Host {
		return true
	}
	return u.Scheme == "https" && (u.Host == "github.com" || strings.HasSuffix(u.Host, ".githubusercontent.com"))
}

func (u *Updater) State() Update { u.mu.Lock(); defer u.mu.Unlock(); return u.st }

func (u *Updater) set(fn func(*Update)) {
	u.mu.Lock()
	fn(&u.st)
	u.mu.Unlock()
	u.changed()
}

// newer compares versions number by number, so 1.10.0 is newer than 1.9.0.
func newer(a, b string) bool {
	x, y := strings.Split(a, "."), strings.Split(b, ".")
	for i := range max(len(x), len(y)) {
		var m, n int
		if i < len(x) {
			m, _ = strconv.Atoi(x[i])
		}
		if i < len(y) {
			n, _ = strconv.Atoi(y[i])
		}
		if m != n {
			return m > n
		}
	}
	return false
}

func (u *Updater) get(ctx context.Context, addr string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", addr, nil)
	if err != nil {
		return nil, err
	}
	if !fromGitHub(req.URL) {
		return nil, errors.New("updates only come from GitHub")
	}
	req.Header.Set("User-Agent", "cs2-demo-extractor/"+version)
	res, err := u.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("can't reach GitHub: %w", err)
	}
	return res, nil
}

// Check looks for a newer release.
func (u *Updater) Check(ctx context.Context) error {
	u.mu.Lock()
	if u.st.Stage != "" {
		u.mu.Unlock()
		return nil
	}
	u.st = Update{Stage: "checking"}
	u.mu.Unlock()
	u.changed()
	err := u.check(ctx)
	u.set(func(s *Update) {
		s.Stage, s.Checked = "", err == nil
		if err != nil {
			s.Error = err.Error()
		}
	})
	return err
}

func (u *Updater) check(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	res, err := u.get(ctx, updateAPI+"/repos/"+updateRepo+"/releases?per_page=20")
	if err != nil {
		return err
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case 200:
	case 404:
		return errors.New("the project isn't public on GitHub")
	case 403, 429:
		return errors.New("GitHub is limiting requests, try again in an hour")
	default:
		return fmt.Errorf("GitHub answered with error %d", res.StatusCode)
	}
	var list []struct {
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
		Body       string `json:"body"`
		Assets     []struct {
			Name   string `json:"name"`
			URL    string `json:"browser_download_url"`
			Digest string `json:"digest"`
			Size   int64  `json:"size"`
			State  string `json:"state"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(&list); err != nil {
		return errors.New("GitHub's answer couldn't be read")
	}
	best := version
	for _, r := range list {
		if r.Draft || r.Prerelease {
			continue
		}
		for _, a := range r.Assets {
			m := assetRe.FindStringSubmatch(a.Name)
			if m == nil || a.State == "starter" || !newer(m[1], best) {
				continue
			}
			best = m[1]
			u.mu.Lock()
			u.st.Version, u.st.Notes = m[1], strings.TrimSpace(r.Body)
			u.url, u.digest, u.size = a.URL, a.Digest, a.Size
			u.mu.Unlock()
		}
	}
	return nil
}

// Install downloads, checks and swaps in the new version. The caller then
// restarts the app through the restart channel.
func (u *Updater) Install(ctx context.Context, exe string) error {
	u.mu.Lock()
	want, addr, digest, size := u.st.Version, u.url, u.digest, u.size
	if u.st.Stage != "" || want == "" {
		u.mu.Unlock()
		return errors.New("there is no update to install")
	}
	u.st.Stage, u.st.Progress, u.st.Error = "downloading", 0, ""
	u.mu.Unlock()
	u.changed()

	fresh := exe + ".new.exe"
	err := func() error {
		data, err := u.download(ctx, addr, digest, size)
		if err != nil {
			return err
		}
		u.set(func(s *Update) { s.Stage, s.Progress = "installing", 1 })
		prog, err := unzipProgram(data)
		if err != nil {
			return err
		}
		if err := os.WriteFile(fresh, prog, 0o755); err != nil {
			return errors.New("can't write to the folder the app is in. Download the new version from GitHub instead")
		}
		// The new program has to start on this PC and be the version it claims.
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, fresh, "-version").Output()
		if err != nil {
			return errors.New("the new version doesn't start on this PC, so nothing was changed. An antivirus program may have stopped it")
		}
		if got := strings.TrimSpace(string(out)); got != want {
			return fmt.Errorf("the download calls itself version %q instead of %s, so nothing was changed", got, want)
		}
		return swap(exe, fresh)
	}()
	if err != nil {
		os.Remove(fresh)
		u.set(func(s *Update) { s.Stage, s.Error = "", err.Error() })
		return err
	}
	u.restart <- exe
	return nil
}

func (u *Updater) download(ctx context.Context, addr, digest string, size int64) ([]byte, error) {
	sum, ok := strings.CutPrefix(digest, "sha256:")
	if !ok || len(sum) != 64 {
		return nil, errors.New("GitHub gave no checksum for this release, so it can't be verified")
	}
	if size <= 0 || size > maxUpdate {
		return nil, errors.New("this release has an unexpected size")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	res, err := u.get(ctx, addr)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, fmt.Errorf("GitHub answered with error %d", res.StatusCode)
	}
	data := make([]byte, 0, size)
	buf := make([]byte, 128<<10)
	last := time.Now()
	for {
		n, err := res.Body.Read(buf)
		data = append(data, buf[:n]...)
		if int64(len(data)) > size {
			return nil, errors.New("the download is larger than announced")
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, errors.New("the download was interrupted, try again")
		}
		if time.Since(last) > 200*time.Millisecond {
			last = time.Now()
			u.set(func(s *Update) { s.Progress = float64(len(data)) / float64(size) })
		}
	}
	got := sha256.Sum256(data)
	if !strings.EqualFold(hex.EncodeToString(got[:]), sum) {
		return nil, errors.New("the download is damaged or was changed (checksum differs), so nothing was installed")
	}
	return data, nil
}

func unzipProgram(data []byte) ([]byte, error) {
	bad := errors.New("the release doesn't hold the program where it should be")
	z, err := zip.NewReader(strings.NewReader(string(data)), int64(len(data)))
	if err != nil {
		return nil, bad
	}
	for _, f := range z.File {
		if path.Base(f.Name) != exeName || f.UncompressedSize64 > maxUpdate {
			continue
		}
		r, err := f.Open()
		if err != nil {
			return nil, bad
		}
		defer r.Close()
		b, err := io.ReadAll(io.LimitReader(r, maxUpdate+1))
		if err != nil || len(b) > maxUpdate {
			return nil, bad
		}
		return b, nil
	}
	return nil, bad
}

func oldName(exe string) string { return exe + ".old" }

// swap works while the program runs: Windows lets a running .exe be renamed, but
// not replaced or deleted.
func swap(exe, fresh string) error {
	old := oldName(exe)
	os.Remove(old)
	if err := os.Rename(exe, old); err != nil {
		return errors.New("Windows doesn't let the app replace itself here. Download the new version from GitHub instead")
	}
	if err := os.Rename(fresh, exe); err != nil {
		if back := os.Rename(old, exe); back != nil {
			return fmt.Errorf("the update failed halfway. Rename %q back to %q by hand", filepath.Base(old), filepath.Base(exe))
		}
		return errors.New("the new version couldn't be put in place, the old one is still there")
	}
	return nil
}

// unswap goes back to the old program.
func unswap(exe string) error {
	if _, err := os.Stat(oldName(exe)); err != nil {
		return err
	}
	bad := exe + ".failed"
	os.Remove(bad)
	if err := os.Rename(exe, bad); err != nil {
		return err
	}
	defer os.Remove(bad)
	return os.Rename(oldName(exe), exe)
}

// forgetOld deletes the previous version once it has ended.
func forgetOld(exe string) {
	for range 40 {
		if err := os.Remove(oldName(exe)); err == nil || os.IsNotExist(err) {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// InstallUpdate runs in the background, its progress is part of the state.
func (e *Engine) InstallUpdate() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return err
	}
	if _, err := e.begin("update"); err != nil {
		return err
	}
	go func() {
		// Stay busy after a success: the app is about to restart.
		if err := e.update.Install(context.Background(), exe); err != nil {
			e.end()
		}
	}()
	return nil
}
