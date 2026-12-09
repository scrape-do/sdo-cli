// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scrape-do/sdo-cli/internal/version"
	"github.com/spf13/cobra"
)

// noticeRun is one invocation set up so that the release notice may appear: a
// release build, outside CI, with stderr on a terminal, a cache directory of
// its own and a plain executable path. A test changes the one thing it is
// about.
type noticeRun struct {
	cacheDir string // what os.UserCacheDir answers
	cacheErr error
	build    string // the module version stamped into the binary
	exe      string // what os.Executable answers
	exeErr   error
	stderr   string // "terminal", "file" (a file that is no terminal) or "pipe"
}

func newNoticeRun(t *testing.T) *noticeRun {
	t.Helper()
	return &noticeRun{
		cacheDir: t.TempDir(),
		build:    "v" + version.CLI,
		exe:      filepath.Join(t.TempDir(), "bin", "sdo"),
		stderr:   "terminal",
	}
}

func (n *noticeRun) cachePath() string {
	return filepath.Join(n.cacheDir, "sdo", "update-check.json")
}

func (n *noticeRun) app() *app {
	a := newApp()
	a.buildVersion = n.build
	a.userCacheDir = func() (string, error) { return n.cacheDir, n.cacheErr }
	a.executable = func() (string, error) { return n.exe, n.exeErr }
	return a
}

// run runs the CLI the way main does, with stderr as the test asked for it.
func (n *noticeRun) run(t *testing.T, stdin string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	a := n.app()
	var out bytes.Buffer
	if n.stderr == "pipe" {
		var errBuf bytes.Buffer
		code = a.run(args, strings.NewReader(stdin), &out, &errBuf)
		return out.String(), errBuf.String(), code
	}
	f, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	a.isTerminal = func(fd int) bool { return n.stderr == "terminal" && fd == int(f.Fd()) }
	code = a.run(args, strings.NewReader(stdin), &out, f)
	errOut, _ := os.ReadFile(f.Name())
	return out.String(), string(errOut), code
}

// seed writes content as the cache file.
func (n *noticeRun) seed(t *testing.T, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(n.cachePath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(n.cachePath(), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// cache reads the cache file back, failing the test when it is not the JSON
// the CLI writes.
func (n *noticeRun) cache(t *testing.T) updateCache {
	t.Helper()
	data, err := os.ReadFile(n.cachePath())
	if err != nil {
		t.Fatalf("no cache file: %v", err)
	}
	var c updateCache
	if err := json.Unmarshal(data, &c); err != nil || !bytes.HasSuffix(data, []byte("}\n")) {
		t.Fatalf("cache file %q: %v", data, err)
	}
	return c
}

// files lists every file under the cache directory with its content.
func (n *noticeRun) files(t *testing.T) map[string]string {
	t.Helper()
	found := map[string]string{}
	filepath.Walk(n.cacheDir, func(path string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() {
			data, _ := os.ReadFile(path)
			found[path] = string(data)
		}
		return nil
	})
	return found
}

func cacheJSON(checkedAt time.Time, latest string) string {
	data, _ := json.Marshal(updateCache{CheckedAt: checkedAt, Latest: latest})
	return string(data) + "\n"
}

// noticeText is the notice for latest with the given second line.
func noticeText(latest, hint string) string {
	return "\nA new release of sdo is available: " + version.CLI + " → " + latest + "\n" + hint + "\n"
}

func releasePage(latest string) string {
	return "https://github.com/scrape-do/sdo-cli/releases/tag/v" + latest
}

const (
	brewHint  = "To upgrade, run: brew upgrade scrape-do/tap/sdo"
	scoopHint = "To upgrade, run: scoop update sdo"
)

// countedRelease serves tag as the latest release and counts the requests.
func countedRelease(t *testing.T, tag string) *atomic.Int32 {
	t.Helper()
	var hits atomic.Int32
	fakeGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		releaseJSON(tag)(w, r)
	})
	return &hits
}

const usageBody = `{"IsActive":true,"ConcurrentRequest":5,"MaxMonthlyRequest":1000,` +
	`"RemainingConcurrentRequest":5,"RemainingMonthlyRequest":900}`

// usageGateway makes `sdo usage` succeed. before, when given, runs before the
// gateway answers: it is where a test holds the command until the background
// check is where the test wants it.
func usageGateway(t *testing.T, before func()) {
	t.Helper()
	logGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if before != nil {
			before()
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, usageBody)
	})
}

var usageArgs = []string{"--token", "t", "usage"}

// waitForBackgroundCheck returns once the background check is over: it has
// answered, failed or been abandoned, and has let go of the cache file. It
// looks for the goroutine startUpdateCheck created in the goroutine dump,
// which needs no hook in the CLI and, unlike polling the cache file, cannot
// get in the way of the rename that replaces it (on Windows an open file
// cannot be renamed over). Call it from a gateway handler: the command is
// then past startUpdateCheck itself.
func waitForBackgroundCheck(t *testing.T) {
	buf := make([]byte, 4<<20)
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(time.Millisecond) {
		if !bytes.Contains(buf[:runtime.Stack(buf, true)], []byte("cmd.(*app).startUpdateCheck")) {
			return
		}
		if time.Now().After(deadline) {
			t.Error("the background check is still running")
			return
		}
	}
}

// A cache younger than 24 hours answers alone: nothing is asked, nothing is
// written, and the newer release it names is announced on stderr.
func TestNoticeComesFromAFreshCache(t *testing.T) {
	hits := countedRelease(t, "v98.0.0")
	usageGateway(t, nil)
	n := newNoticeRun(t)
	seeded := cacheJSON(time.Now().Add(-23*time.Hour), "v99.0.0")
	n.seed(t, seeded)
	out, errOut, code := n.run(t, "", usageArgs...)
	if code != exitOK || !strings.Contains(out, `"IsActive": true`) {
		t.Errorf("exit %d, stdout %q", code, out)
	}
	if want := noticeText("99.0.0", releasePage("99.0.0")); errOut != want {
		t.Errorf("stderr = %q, want %q", errOut, want)
	}
	if hits.Load() != 0 {
		t.Errorf("GitHub was asked %d times with a fresh cache", hits.Load())
	}
	if got := n.files(t); len(got) != 1 || got[n.cachePath()] != seeded {
		t.Errorf("the cache directory changed: %q", got)
	}
}

// Only a release newer than this binary is news.
func TestNoticeOnlyForANewerRelease(t *testing.T) {
	hits := countedRelease(t, "v99.0.0")
	usageGateway(t, nil)
	for _, latest := range []string{"v" + version.CLI, "v0.0.1", ""} {
		n := newNoticeRun(t)
		n.seed(t, cacheJSON(time.Now().Add(-time.Hour), latest))
		if _, errOut, code := n.run(t, "", usageArgs...); code != exitOK || errOut != "" {
			t.Errorf("cached %q: exit %d, stderr %q", latest, code, errOut)
		}
	}
	if hits.Load() != 0 {
		t.Errorf("GitHub was asked %d times", hits.Load())
	}
}

func TestFinishComparesBySemVer(t *testing.T) {
	for _, tc := range []struct {
		current, latest string
		newer           bool
	}{
		{"0.3.2", "0.3.3", true},
		{"0.3.2", "0.4.0", true},
		{"0.9.0", "0.10.0", true},
		{"0.4.0-rc.1", "0.4.0", true},
		{"0.3.2", "0.3.2", false},
		{"0.10.0", "0.9.0", false},
		{"0.4.0-rc.1", "0.3.9", false},
		{"1.0.0", "0.99.99", false},
	} {
		current, _ := parseVersion(tc.current)
		latest, _ := parseVersion(tc.latest)
		got, newer := (&updateCheck{current: current, latest: latest, known: true}).finish()
		if newer != tc.newer || got.String() != tc.latest {
			t.Errorf("%s -> %s: newer = %v (latest %s), want %v", tc.current, tc.latest, newer, got, tc.newer)
		}
	}
	latest, _ := parseVersion("9.9.9")
	if _, newer := (&updateCheck{latest: latest}).finish(); newer {
		t.Error("a release that is not known was announced")
	}
	if _, newer := (*updateCheck)(nil).finish(); newer {
		t.Error("an invocation without a check announced a release")
	}
}

// Only the tag of a final release passes, from GitHub or from the cache.
func TestParseReleaseTag(t *testing.T) {
	for tag, want := range map[string]string{
		"v0.4.0":    "0.4.0",
		"v10.20.30": "10.20.30",
	} {
		if v, ok := parseReleaseTag(tag); !ok || v.String() != want {
			t.Errorf("parseReleaseTag(%q) = %v, %v", tag, v, ok)
		}
	}
	for _, tag := range []string{
		"", "v", "0.4.0", "V0.4.0", "v0.4", "v0.4.0.1", "v0.4.0-rc.1", "v0.4.0+build", "v01.4.0", "v0.4.x",
		"v0.4.0\n", " v0.4.0", "v99999999999999999999.0.0", "latest", "\x1b[31mv0.4.0",
	} {
		if v, ok := parseReleaseTag(tag); ok {
			t.Errorf("parseReleaseTag(%q) = %v, want it refused", tag, v)
		}
	}
}

func TestReadUpdateCache(t *testing.T) {
	now := time.Now()
	path := filepath.Join(t.TempDir(), "update-check.json")
	for _, tc := range []struct {
		name, content string
		latest        string // "" when none is known
		fresh         bool
	}{
		{"just checked", cacheJSON(now, "v1.2.3"), "1.2.3", true},
		{"almost a day old", cacheJSON(now.Add(-24*time.Hour+time.Minute), "v1.2.3"), "1.2.3", true},
		{"a day old", cacheJSON(now.Add(-24*time.Hour), "v1.2.3"), "1.2.3", false},
		{"a week old", cacheJSON(now.Add(-7*24*time.Hour), "v1.2.3"), "1.2.3", false},
		{"from the future", cacheJSON(now.Add(time.Minute), "v1.2.3"), "1.2.3", false},
		{"an attempt without an answer", cacheJSON(now, ""), "", true},
		{"other fields", `{"checked_at":"` + now.Format(time.RFC3339) + `","latest":"v1.2.3","more":[1]}`, "1.2.3", true},
		{"empty", "", "", false},
		{"null", "null", "", false},
		{"not JSON", "v1.2.3", "", false},
		{"another shape", `["v1.2.3"]`, "", false},
		{"a time that is none", `{"checked_at":"yesterday","latest":"v1.2.3"}`, "", false},
		{"a tag that is a number", `{"checked_at":"` + now.Format(time.RFC3339) + `","latest":123}`, "", false},
		{"a pre-release", cacheJSON(now, "v1.2.3-rc.1"), "", false},
		{"no v", cacheJSON(now, "1.2.3"), "", false},
		{"an escape sequence", cacheJSON(now, "\x1b[31mv1.2.3"), "", false},
		{"too large", strings.TrimSuffix(cacheJSON(now, "v1.2.3"), "}\n") + strings.Repeat(" ", maxUpdateCache) + "}", "", false},
	} {
		if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
			t.Fatal(err)
		}
		latest, known, fresh := readUpdateCache(path, now)
		if known != (tc.latest != "") || (known && latest.String() != tc.latest) || fresh != tc.fresh {
			t.Errorf("%s: latest %v, known %v, fresh %v", tc.name, latest, known, fresh)
		}
	}
	if _, known, fresh := readUpdateCache(filepath.Join(t.TempDir(), "absent.json"), now); known || fresh {
		t.Error("a missing cache file was read")
	}
	if _, known, fresh := readUpdateCache(t.TempDir(), now); known || fresh {
		t.Error("a directory was read as a cache file")
	}
}

// A cache that is missing, old or unusable means one check in the background;
// when it ends before the command does, the notice names what it found and
// the cache holds it.
func TestStaleCacheIsRefreshedInTheBackground(t *testing.T) {
	now := time.Now()
	for name, content := range map[string]string{
		"missing":            "",
		"a day old":          cacheJSON(now.Add(-24*time.Hour), "v0.0.1"),
		"old and newer":      cacheJSON(now.Add(-48*time.Hour), "v98.0.0"),
		"from the future":    cacheJSON(now.Add(48*time.Hour), "v98.0.0"),
		"not JSON":           "garbage",
		"another shape":      `{"checked_at":12,"latest":["v98.0.0"]}`,
		"a pre-release":      cacheJSON(now, "v98.0.0-rc.1"),
		"an escape sequence": cacheJSON(now, "\x1b[31mv98.0.0"),
		"too large":          `{"latest":"v98.0.0","pad":"` + strings.Repeat("a", maxUpdateCache) + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			hits := countedRelease(t, "v99.0.0")
			usageGateway(t, func() { waitForBackgroundCheck(t) })
			n := newNoticeRun(t)
			if content != "" {
				n.seed(t, content)
			}
			out, errOut, code := n.run(t, "", usageArgs...)
			if code != exitOK || !strings.Contains(out, `"IsActive": true`) {
				t.Errorf("exit %d, stdout %q", code, out)
			}
			if want := noticeText("99.0.0", releasePage("99.0.0")); errOut != want {
				t.Errorf("stderr = %q, want %q", errOut, want)
			}
			if hits.Load() != 1 {
				t.Errorf("GitHub was asked %d times, want once", hits.Load())
			}
			c := n.cache(t)
			if age := time.Since(c.CheckedAt); c.Latest != "v99.0.0" || age < 0 || age > time.Minute {
				t.Errorf("cache = %+v", c)
			}
			if got := n.files(t); len(got) != 1 {
				t.Errorf("files left in the cache directory: %q", got)
			}
		})
	}
}

// The cache is the CLI's own: a 0700 directory, a 0600 file.
func TestCacheFileModes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no POSIX permission bits")
	}
	countedRelease(t, "v99.0.0")
	usageGateway(t, func() { waitForBackgroundCheck(t) })
	n := newNoticeRun(t)
	n.cacheDir = filepath.Join(n.cacheDir, "not", "there", "yet")
	n.run(t, "", usageArgs...)
	for path, want := range map[string]os.FileMode{
		filepath.Dir(n.cachePath()): os.ModeDir | 0o700,
		n.cachePath():               0o600,
	} {
		info, err := os.Stat(path)
		if err != nil || info.Mode() != want {
			t.Errorf("%s: mode %v (err %v), want %v", path, info.Mode(), err, want)
		}
	}
}

// One request in 24 hours: a second command inside that time asks nothing, and
// a command after it asks again.
func TestAtMostOneRequestIn24Hours(t *testing.T) {
	hits := countedRelease(t, "v99.0.0")
	usageGateway(t, func() { waitForBackgroundCheck(t) })
	n := newNoticeRun(t)
	want := noticeText("99.0.0", releasePage("99.0.0"))
	for i := 0; i < 3; i++ {
		if _, errOut, code := n.run(t, "", usageArgs...); code != exitOK || errOut != want {
			t.Errorf("run %d: exit %d, stderr %q", i, code, errOut)
		}
		if hits.Load() != 1 {
			t.Fatalf("run %d: GitHub was asked %d times, want once", i, hits.Load())
		}
	}
	n.seed(t, cacheJSON(time.Now().Add(-25*time.Hour), "v99.0.0"))
	n.run(t, "", usageArgs...)
	if hits.Load() != 2 {
		t.Errorf("GitHub was asked %d times after 25 hours, want twice", hits.Load())
	}
}

// A check that fails still counts: the attempt is recorded, the release
// already known stands, nothing from the response is printed, and nothing is
// asked again for 24 hours.
func TestFailedCheckIsNotRepeated(t *testing.T) {
	const planted = "PLANTED-RESPONSE-TEXT"
	for name, handler := range map[string]http.HandlerFunc{
		"server error": func(w http.ResponseWriter, r *http.Request) { http.Error(w, planted, http.StatusInternalServerError) },
		"rate limit":   func(w http.ResponseWriter, r *http.Request) { http.Error(w, planted, http.StatusForbidden) },
		"redirect":     func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/"+planted, http.StatusFound) },
		"pre-release":  releaseJSON("v100.0.0-" + planted),
		"not JSON":     func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, planted) },
		"too large": func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, `{"tag_name":"v100.0.0","pad":"`+strings.Repeat("a", maxReleaseBody)+`"}`)
		},
	} {
		for _, known := range []string{"", "v99.0.0"} {
			t.Run(name+" knowing "+known, func(t *testing.T) {
				var hits atomic.Int32
				fakeGitHub(t, func(w http.ResponseWriter, r *http.Request) {
					hits.Add(1)
					handler(w, r)
				})
				usageGateway(t, func() { waitForBackgroundCheck(t) })
				n := newNoticeRun(t)
				want := ""
				if known != "" {
					n.seed(t, cacheJSON(time.Now().Add(-30*time.Hour), known))
					want = noticeText("99.0.0", releasePage("99.0.0"))
				}
				for i := 0; i < 2; i++ {
					out, errOut, code := n.run(t, "", usageArgs...)
					if code != exitOK || !strings.Contains(out, `"IsActive": true`) || errOut != want {
						t.Errorf("run %d: exit %d, stdout %q, stderr %q, want %q", i, code, out, errOut, want)
					}
				}
				if hits.Load() != 1 {
					t.Errorf("GitHub was asked %d times, want once", hits.Load())
				}
				c := n.cache(t)
				if age := time.Since(c.CheckedAt); c.Latest != known || age < 0 || age > time.Minute {
					t.Errorf("cache = %+v, want the attempt recorded and %q kept", c, known)
				}
				if got := n.files(t); strings.Contains(fmt.Sprint(got), planted) {
					t.Errorf("response text reached the cache: %q", got)
				}
			})
		}
	}
}

// A server that never answers costs the command nothing: when the command is
// done the request is abandoned, and the notice is what the cache knew. The
// attempt still counts for 24 hours.
func TestHangingGitHubDoesNotDelayTheCommand(t *testing.T) {
	var hits atomic.Int32
	release := make(chan struct{})
	fakeGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	t.Cleanup(func() { close(release) }) // runs before the server closes
	saved := versionCheckTimeout
	versionCheckTimeout = 5 * time.Minute // waiting for it would fail the test
	t.Cleanup(func() { versionCheckTimeout = saved })
	// The command ends only once the request is in GitHub's hands.
	usageGateway(t, func() {
		for deadline := time.Now().Add(30 * time.Second); hits.Load() == 0; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Error("GitHub was never asked")
				return
			}
		}
	})

	for _, known := range []string{"", "v99.0.0"} {
		hits.Store(0)
		n := newNoticeRun(t)
		want := ""
		if known != "" {
			n.seed(t, cacheJSON(time.Now().Add(-30*time.Hour), known))
			want = noticeText("99.0.0", releasePage("99.0.0"))
		}
		for i := 0; i < 2; i++ {
			start := time.Now()
			out, errOut, code := n.run(t, "", usageArgs...)
			if elapsed := time.Since(start); elapsed > 20*time.Second {
				t.Errorf("knowing %q, run %d: the command took %v", known, i, elapsed)
			}
			if code != exitOK || !strings.Contains(out, `"IsActive": true`) || errOut != want {
				t.Errorf("knowing %q, run %d: exit %d, stdout %q, stderr %q", known, i, code, out, errOut)
			}
		}
		if hits.Load() != 1 {
			t.Errorf("knowing %q: GitHub was asked %d times, want once", known, hits.Load())
		}
		if c := n.cache(t); c.Latest != known || time.Since(c.CheckedAt) > time.Minute {
			t.Errorf("knowing %q: cache = %+v", known, c)
		}
	}
}

// GitHub out of reach is no error either (TestMain points the check at a dead
// address).
func TestUnreachableGitHubIsSilent(t *testing.T) {
	usageGateway(t, func() { waitForBackgroundCheck(t) })
	n := newNoticeRun(t)
	out, errOut, code := n.run(t, "", usageArgs...)
	if code != exitOK || !strings.Contains(out, `"IsActive": true`) || errOut != "" {
		t.Errorf("exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	if c := n.cache(t); c.Latest != "" || time.Since(c.CheckedAt) > time.Minute {
		t.Errorf("cache = %+v, want the attempt recorded", c)
	}
}

// finish gives a check that will not end no more than updateExitGrace.
func TestFinishDoesNotWaitForAStuckCheck(t *testing.T) {
	current, _ := parseVersion("1.0.0")
	cached, _ := parseVersion("2.0.0")
	cancelled := false
	u := &updateCheck{
		current: current, latest: cached, known: true,
		cancel: func() { cancelled = true },
		answer: make(chan semver), // never answers, never closes
	}
	start := time.Now()
	latest, newer := u.finish()
	if elapsed := time.Since(start); elapsed < updateExitGrace/2 || elapsed > 20*time.Second {
		t.Errorf("finish took %v, want about %v", elapsed, updateExitGrace)
	}
	if !cancelled || !newer || latest.String() != "2.0.0" {
		t.Errorf("cancelled %v, newer %v, latest %v; want the cached release", cancelled, newer, latest)
	}
	if updateExitGrace > 250*time.Millisecond {
		t.Errorf("updateExitGrace = %v: the end of a command must not wait that long", updateExitGrace)
	}
}

// Where the attempt cannot be recorded, none is made: without a cache there
// would be one request per command.
func TestNoRequestWithoutAWritableCache(t *testing.T) {
	t.Run("the cache directory is a file", func(t *testing.T) {
		hits := countedRelease(t, "v99.0.0")
		usageGateway(t, func() { waitForBackgroundCheck(t) })
		n := newNoticeRun(t)
		n.cacheDir = filepath.Join(n.cacheDir, "file")
		if err := os.WriteFile(n.cacheDir, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, errOut, code := n.run(t, "", usageArgs...)
		if code != exitOK || errOut != "" || hits.Load() != 0 {
			t.Errorf("exit %d, stderr %q, GitHub asked %d times", code, errOut, hits.Load())
		}
	})
	t.Run("the cache file is a directory", func(t *testing.T) {
		hits := countedRelease(t, "v99.0.0")
		usageGateway(t, func() { waitForBackgroundCheck(t) })
		n := newNoticeRun(t)
		if err := os.MkdirAll(n.cachePath(), 0o700); err != nil {
			t.Fatal(err)
		}
		_, errOut, code := n.run(t, "", usageArgs...)
		if code != exitOK || errOut != "" || hits.Load() != 0 {
			t.Errorf("exit %d, stderr %q, GitHub asked %d times", code, errOut, hits.Load())
		}
		if entries, _ := os.ReadDir(filepath.Dir(n.cachePath())); len(entries) != 1 {
			t.Errorf("a temporary file was left behind: %v", entries)
		}
	})
}

// Every condition that turns the notice off turns all of it off: no request,
// no cache file touched, nothing printed, whether or not a newer release is
// already in the cache.
func TestNoticeIsSkipped(t *testing.T) {
	type skip struct {
		name   string
		env    [2]string // a variable to set, and its value
		change func(*noticeRun)
		args   []string // default: `sdo usage`
		stdin  string
		asked  int32 // requests the command itself makes to GitHub
	}
	cases := []skip{
		{name: "SDO_NO_UPDATE_CHECK=1", env: [2]string{"SDO_NO_UPDATE_CHECK", "1"}},
		{name: "SDO_NO_UPDATE_CHECK=0", env: [2]string{"SDO_NO_UPDATE_CHECK", "0"}},
		{name: "CI=true", env: [2]string{"CI", "true"}},
		{name: "CI set to nothing", env: [2]string{"CI", ""}},
		{name: "stderr is a file", change: func(n *noticeRun) { n.stderr = "file" }},
		{name: "stderr is a pipe", change: func(n *noticeRun) { n.stderr = "pipe" }},
		{name: "a build without a version", change: func(n *noticeRun) { n.build = "" }},
		{name: "a development build", change: func(n *noticeRun) { n.build = "(devel)" }},
		{name: "a build from a commit", change: func(n *noticeRun) { n.build = "v0.3.3-0.20261209101010-0123456789ab" }},
		{name: "a build from a modified tree", change: func(n *noticeRun) { n.build = "v" + version.CLI + "+dirty" }},
		{name: "another version's build", change: func(n *noticeRun) { n.build = "v99.0.0" }},
		{name: "no cache directory", change: func(n *noticeRun) { n.cacheErr = errors.New("neither $XDG_CACHE_HOME nor $HOME are defined") }},
		{name: "mcp serve", args: []string{"--token", "t", "mcp", "serve"},
			stdin: `{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "\n"},
		{name: "completion", args: []string{"completion", "bash"}},
		{name: "a completion request", args: []string{"__complete", "usa"}},
		{name: "help", args: []string{"help"}},
		{name: "help for a command", args: []string{"help", "usage"}},
		{name: "--help", args: []string{"usage", "--help"}},
		{name: "a group's help", args: []string{"jobs"}},
		{name: "no command", args: []string{}},
		{name: "version", args: []string{"version"}},
		{name: "version --check", args: []string{"version", "--check"}, asked: 1},
		{name: "--version", args: []string{"--version"}},
		{name: "auth status", args: []string{"auth", "status"}},
		{name: "auth login", args: []string{"auth", "login"}, stdin: "token-from-stdin\n"},
	}
	for _, c := range cases {
		for _, cached := range []string{"", "v99.0.0"} {
			t.Run(c.name+" knowing "+cached, func(t *testing.T) {
				withConfigFile(t)
				hits := countedRelease(t, "v99.0.0")
				usageGateway(t, nil)
				if c.env[0] != "" {
					t.Setenv(c.env[0], c.env[1])
				}
				n := newNoticeRun(t)
				if c.change != nil {
					c.change(n)
				}
				if cached != "" {
					n.seed(t, cacheJSON(time.Now().Add(-time.Hour), cached))
				}
				args := c.args
				if args == nil {
					args = usageArgs
				}
				before := n.files(t)
				_, errOut, code := n.run(t, c.stdin, args...)
				if code != exitOK {
					t.Errorf("exit %d, stderr %q", code, errOut)
				}
				if strings.Contains(errOut, "new release") {
					t.Errorf("a notice was printed: %q", errOut)
				}
				if hits.Load() != c.asked {
					t.Errorf("GitHub was asked %d times, want %d", hits.Load(), c.asked)
				}
				if after := n.files(t); fmt.Sprint(after) != fmt.Sprint(before) {
					t.Errorf("the cache changed: %q, was %q", after, before)
				}
			})
		}
	}
}

// SDO_NO_UPDATE_CHECK set to nothing is not set.
func TestEmptyNoUpdateCheckDoesNotSkip(t *testing.T) {
	t.Setenv("SDO_NO_UPDATE_CHECK", "")
	usageGateway(t, nil)
	n := newNoticeRun(t)
	n.seed(t, cacheJSON(time.Now(), "v99.0.0"))
	if _, errOut, _ := n.run(t, "", usageArgs...); errOut != noticeText("99.0.0", releasePage("99.0.0")) {
		t.Errorf("stderr = %q", errOut)
	}
}

// Every command is classified: a notice may follow the ones that call the
// Scrape.do API for a person, and no other. A new command fails here until
// it is added to one side.
func TestNoticeCommands(t *testing.T) {
	want := map[string]bool{
		"sdo scrape":             true,
		"sdo plugin":             true,
		"sdo jobs create":        true,
		"sdo jobs create-plugin": true,
		"sdo jobs status":        true,
		"sdo jobs result":        true,
		"sdo jobs list":          true,
		"sdo jobs cancel":        true,
		"sdo account":            true,
		"sdo usage":              true,

		"sdo":                       false,
		"sdo jobs":                  false,
		"sdo auth":                  false,
		"sdo auth login":            false,
		"sdo auth status":           false,
		"sdo mcp":                   false,
		"sdo mcp serve":             false,
		"sdo version":               false,
		"sdo help":                  false,
		"sdo completion":            false,
		"sdo completion bash":       false,
		"sdo completion zsh":        false,
		"sdo completion fish":       false,
		"sdo completion powershell": false,
	}
	seen := 0
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		seen++
		applies, classified := want[c.CommandPath()]
		if !classified {
			t.Errorf("%q is not classified: may a release notice follow it?", c.CommandPath())
		} else if got := noticeApplies(c); got != applies {
			t.Errorf("noticeApplies(%q) = %v, want %v", c.CommandPath(), got, applies)
		}
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(newApp().rootCmd())
	if seen != len(want) {
		t.Errorf("%d commands walked, %d classified", seen, len(want))
	}
}

func TestUpgradeHint(t *testing.T) {
	latest, _ := parseVersion("1.2.3")
	for exe, want := range map[string]string{
		"/opt/homebrew/Cellar/sdo/0.3.2/bin/sdo":              brewHint,
		"/usr/local/Cellar/sdo/0.3.2/bin/sdo":                 brewHint,
		"/home/linuxbrew/.linuxbrew/Cellar/sdo/0.3.2/bin/sdo": brewHint,
		`C:\Users\me\scoop\apps\sdo\current\sdo.exe`:          scoopHint,
		`C:\Users\me\scoop\apps\sdo\0.3.2\sdo.exe`:            scoopHint,
		`C:\ProgramData\scoop\apps\sdo\current\sdo.exe`:       scoopHint,
		`D:\Scoop\apps\sdo\current\sdo.exe`:                   scoopHint,
		"/opt/homebrew/Cellar/sdo-mcp/0.3.2/bin/sdo-mcp":      releasePage("1.2.3"),
		"/opt/homebrew/bin/sdo":                               releasePage("1.2.3"),
		"/usr/local/bin/sdo":                                  releasePage("1.2.3"),
		"/home/me/go/bin/sdo":                                 releasePage("1.2.3"),
		`C:\Users\me\scoop\apps\sdo-mcp\current\sdo-mcp.exe`:  releasePage("1.2.3"),
		`C:\Users\me\AppData\Local\Programs\sdo\sdo.exe`:      releasePage("1.2.3"),
		"": releasePage("1.2.3"),
	} {
		if got := upgradeHint(exe, latest); got != want {
			t.Errorf("upgradeHint(%q) = %q, want %q", exe, got, want)
		}
	}
}

// The notice's second line follows from where the binary is, links resolved:
// Homebrew runs it through <prefix>/bin/sdo.
func TestNoticeNamesTheUpgradeCommand(t *testing.T) {
	usageGateway(t, nil)
	prefix := t.TempDir()
	cellar := filepath.Join(prefix, "Cellar", "sdo", version.CLI, "bin", "sdo")
	link := filepath.Join(prefix, "bin", "sdo")
	for _, path := range []string{cellar, link} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(cellar, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	linked := os.Symlink(cellar, link) == nil // not everywhere on Windows
	for _, tc := range []struct {
		name string
		set  func(*noticeRun)
		hint string
		skip bool
	}{
		{name: "Homebrew", set: func(n *noticeRun) { n.exe = cellar }, hint: brewHint},
		{name: "Homebrew through its link", set: func(n *noticeRun) { n.exe = link }, hint: brewHint, skip: !linked},
		{name: "Scoop", set: func(n *noticeRun) { n.exe = `C:\Users\me\scoop\apps\sdo\current\sdo.exe` }, hint: scoopHint},
		{name: "elsewhere", set: func(n *noticeRun) {}, hint: releasePage("99.0.0")},
		{name: "unknown", set: func(n *noticeRun) { n.exeErr = errors.New("no executable path") }, hint: releasePage("99.0.0")},
	} {
		if tc.skip {
			continue
		}
		n := newNoticeRun(t)
		tc.set(n)
		n.seed(t, cacheJSON(time.Now(), "v99.0.0"))
		if _, errOut, _ := n.run(t, "", usageArgs...); errOut != noticeText("99.0.0", tc.hint) {
			t.Errorf("%s: stderr = %q, want %q", tc.name, errOut, noticeText("99.0.0", tc.hint))
		}
	}
}

// The background request is the one `sdo version --check` sends: anonymous,
// to the same path, with the same three headers and nothing else. The token
// is in the flag, the environment and the config file, and in none of what
// goes to GitHub or into the cache.
func TestUpdateCheckSendsNoToken(t *testing.T) {
	const secret = "sdo-test-token-0123456789"
	config := withConfigFile(t)
	if err := os.WriteFile(config, []byte(`{"token":"`+secret+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SDO_TOKEN", secret)
	var mu sync.Mutex
	var got *http.Request
	var body []byte
	fakeGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = r.Clone(r.Context())
		body, _ = io.ReadAll(r.Body)
		mu.Unlock()
		releaseJSON("v99.0.0")(w, r)
	})
	usageGateway(t, func() { waitForBackgroundCheck(t) })
	n := newNoticeRun(t)
	_, errOut, code := n.run(t, "", "--token", secret, "usage")
	mu.Lock()
	defer mu.Unlock()
	if code != exitOK || got == nil {
		t.Fatalf("exit %d, stderr %q, request %v", code, errOut, got)
	}
	if got.Method != http.MethodGet || got.URL.Path != "/repos/scrape-do/sdo-cli/releases/latest" ||
		got.URL.RawQuery != "" || len(body) != 0 {
		t.Errorf("request = %s %s with a body of %d bytes", got.Method, got.URL, len(body))
	}
	want := map[string]string{
		"Accept":               "application/vnd.github+json",
		"X-Github-Api-Version": "2022-11-28",
		"User-Agent":           version.UserAgent,
		"Accept-Encoding":      "gzip", // net/http's own
	}
	for k, vs := range got.Header {
		if len(vs) != 1 || vs[0] != want[k] {
			t.Errorf("header %s = %q, want %q", k, vs, want[k])
		}
	}
	if len(got.Header) != len(want) {
		t.Errorf("headers = %v, want exactly %v", got.Header, want)
	}
	for _, text := range []string{fmt.Sprint(got.Header), got.URL.String(), errOut, fmt.Sprint(n.files(t))} {
		if strings.Contains(text, secret) {
			t.Errorf("the token is in %q", text)
		}
	}
}

// The check does not look for a token: it runs to its end where the config
// file cannot be read and no token exists anywhere.
func TestUpdateCheckNeedsNoToken(t *testing.T) {
	t.Setenv("SDO_CONFIG_FILE", t.TempDir()) // a directory: reading it as the config file fails
	hits := countedRelease(t, "v99.0.0")
	n := newNoticeRun(t)
	a := n.app()
	if _, _, err := a.resolveToken(); err == nil {
		t.Fatal("the config file is readable; this test needs it not to be")
	}
	f, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	a.isTerminal = func(int) bool { return true }
	usage, _, err := a.rootCmd().Find([]string{"usage"})
	if err != nil {
		t.Fatal(err)
	}
	u := a.startUpdateCheck(usage, f)
	if u == nil || u.answer == nil {
		t.Fatalf("no check was started: %+v", u)
	}
	if latest, ok := <-u.answer; !ok || latest.String() != "99.0.0" || hits.Load() != 1 {
		t.Errorf("answer %v (%v) after %d requests", latest, ok, hits.Load())
	}
	if _, newer := u.finish(); newer {
		t.Error("the answer was read above; finish has only the cache, which was empty")
	}
}

// The notice is extra lines on stderr after a command that succeeded. Stdout
// and the exit code are those of the same command without it, and a command
// that failed ends with its own error, not with a notice.
func TestNoticeChangesNeitherStdoutNorTheExitCode(t *testing.T) {
	var status int
	var state string
	logGateway(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case status != 0:
			w.WriteHeader(status)
		case strings.HasPrefix(r.URL.Path, "/api/v1/jobs/"):
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"TaskID":"t1","Status":%q,"StatusCode":200,"Content":"partial"}`, state)
		case strings.HasPrefix(r.URL.Path, "/api/v1/"), r.URL.Path == "/info":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, usageBody)
		default:
			w.Header().Set("Scrape.do-Request-Cost", "1")
			io.WriteString(w, "<html>no newline at the end</html>")
		}
	})
	for _, tc := range []struct {
		name   string
		args   []string
		status int
		state  string
		code   int
	}{
		{name: "usage", args: []string{"usage"}, code: exitOK},
		{name: "account", args: []string{"account"}, code: exitOK},
		{name: "scrape", args: []string{"scrape", "https://e.com"}, code: exitOK},
		{name: "plugin", args: []string{"plugin", "google/search", "--param", "q=x"}, code: exitOK},
		{name: "jobs list", args: []string{"jobs", "list"}, code: exitOK},
		{name: "jobs result", args: []string{"jobs", "result", "j1", "t1"}, state: "success", code: exitOK},
		{name: "a pending task", args: []string{"jobs", "result", "j1", "t1"}, state: "pending", code: exitPending},
		{name: "a failed task", args: []string{"jobs", "result", "j1", "t1"}, state: "error", code: exitFailure},
		{name: "a refused token", args: []string{"usage"}, status: http.StatusUnauthorized, code: exitAuth},
		{name: "a gateway error", args: []string{"scrape", "https://e.com"}, status: http.StatusInternalServerError, code: exitFailure},
		{name: "a rejected value", args: []string{"scrape", "https://e.com", "--timeout", "30"}, code: exitUsage},
		{name: "an unknown flag", args: []string{"scrape", "--nope"}, code: exitUsage},
		{name: "a missing argument", args: []string{"scrape"}, code: exitUsage},
	} {
		status, state = tc.status, tc.state
		args := append([]string{"--token", "t"}, tc.args...)
		plain := newNoticeRun(t)
		plain.stderr = "pipe"
		wantOut, wantErr, wantCode := plain.run(t, "", args...)
		if wantCode != tc.code {
			t.Errorf("%s: exit %d without a notice, want %d (stderr %q)", tc.name, wantCode, tc.code, wantErr)
		}
		if wantCode == exitOK {
			wantErr += noticeText("99.0.0", releasePage("99.0.0"))
		}
		n := newNoticeRun(t)
		n.seed(t, cacheJSON(time.Now(), "v99.0.0"))
		out, errOut, code := n.run(t, "", args...)
		if out != wantOut || code != wantCode || errOut != wantErr {
			t.Errorf("%s: exit %d, stdout %q, stderr %q; want exit %d, stdout %q, stderr %q",
				tc.name, code, out, errOut, wantCode, wantOut, wantErr)
		}
	}
}

// A command line that is refused never starts a check: the command did not
// run.
func TestRefusedCommandLineStartsNoCheck(t *testing.T) {
	hits := countedRelease(t, "v99.0.0")
	n := newNoticeRun(t)
	for _, args := range [][]string{{"usage", "extra"}, {"scrape", "--nope"}, {"nope"}, {"jobs", "stauts", "x"}} {
		if _, errOut, code := n.run(t, "", args...); code != exitUsage || strings.Contains(errOut, "new release") {
			t.Errorf("%v: exit %d, stderr %q", args, code, errOut)
		}
	}
	if got := n.files(t); len(got) != 0 || hits.Load() != 0 {
		t.Errorf("cache %q, GitHub asked %d times", got, hits.Load())
	}
}

// The notice is plain text: a blank line, then two lines, no control
// characters.
func TestReleaseNoticeText(t *testing.T) {
	current, _ := parseVersion("0.4.0-rc.1")
	latest, _ := parseVersion("0.4.0")
	got := releaseNotice(current, latest, "/opt/homebrew/Cellar/sdo/0.4.0-rc.1/bin/sdo")
	if want := "\nA new release of sdo is available: 0.4.0-rc.1 → 0.4.0\n" + brewHint + "\n"; got != want {
		t.Errorf("notice = %q, want %q", got, want)
	}
	if terminalSafe(got) != got || strings.Count(got, "\n") != 3 {
		t.Errorf("notice = %q", got)
	}
}

// What the notice learns about the binary comes from the Go toolchain and the
// operating system; a test binary is nobody's release build.
func TestNewAppKnowsTheBinary(t *testing.T) {
	a := newApp()
	if dir, err := a.userCacheDir(); (err == nil) != (dir != "") {
		t.Errorf("userCacheDir = %q, %v", dir, err)
	}
	if exe, err := a.executable(); err != nil || exe == "" || a.executablePath() == "" {
		t.Errorf("executable = %q, %v", exe, err)
	}
	if a.buildVersion != moduleVersion(debug.ReadBuildInfo()) {
		t.Errorf("buildVersion = %q", a.buildVersion)
	}
	if got := moduleVersion(nil, false); got != "" {
		t.Errorf("moduleVersion without build information = %q", got)
	}
	info := &debug.BuildInfo{Main: debug.Module{Path: "github.com/scrape-do/sdo-cli", Version: "v1.2.3"}}
	if got := moduleVersion(info, true); got != "v1.2.3" {
		t.Errorf("moduleVersion = %q", got)
	}
	a.buildVersion = "v" + version.CLI
	if v, ok := a.releaseVersion(); !ok || v.String() != version.CLI {
		t.Errorf("releaseVersion = %v, %v", v, ok)
	}
}
