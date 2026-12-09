// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"

	"github.com/scrape-do/sdo-cli/internal/version"
	"github.com/spf13/cobra"
)

// The automatic release notice. After a command that called the Scrape.do
// API, sdo may print two lines on stderr saying that a newer release exists.
// What it knows comes from the question `sdo version --check` asks
// (latestRelease, in versioncheck.go: anonymous, no redirects, bounded),
// asked at most once in 24 hours and in the background, so that no command
// waits for it. Nothing on this path reads the Scrape.do token, and nothing
// from GitHub's answer is printed or stored but a validated release tag.
// SECURITY.md describes this behaviour to users; keep the two in step.

const (
	// noUpdateCheckEnv turns the release notice off when set to anything
	// but the empty string.
	noUpdateCheckEnv = "SDO_NO_UPDATE_CHECK"

	// updateCheckInterval is the least time between two requests.
	updateCheckInterval = 24 * time.Hour

	// maxUpdateCache bounds what is read from the cache file, which holds a
	// timestamp and a tag.
	maxUpdateCache = 1 << 10

	// updateExitGrace is the longest the end of a command waits for the
	// background check to let go of the cache file. The request is cancelled
	// first, so it is never time spent waiting for the network.
	updateExitGrace = 100 * time.Millisecond
)

// noticeCommands are the top-level commands a release notice may follow: the
// ones that call the Scrape.do API for a person at a terminal. The others are
// left out on purpose: `mcp serve` speaks JSON-RPC to a host and may contact
// nothing but Scrape.do; the output of `completion` is evaluated by a shell,
// and the hidden completion requests run on every TAB; `help` and `version`
// (which has --check) contact nothing; `auth` handles the token and stays
// offline. A new command gets no notice until it is listed here, and
// TestNoticeCommands fails until it is classified.
var noticeCommands = map[string]bool{
	"scrape": true, "plugin": true, "jobs": true, "account": true, "usage": true,
}

// noticeApplies reports whether cmd is a command a release notice may follow.
func noticeApplies(cmd *cobra.Command) bool {
	if cmd.HasSubCommands() { // a group run bare prints its help
		return false
	}
	top := cmd
	for top.HasParent() && top.Parent().HasParent() {
		top = top.Parent()
	}
	return noticeCommands[top.Name()]
}

// updateCache is the cache file: when the last check was started, and the
// tag of the newest release a check has found ("" before the first answer).
type updateCache struct {
	CheckedAt time.Time `json:"checked_at"`
	Latest    string    `json:"latest"`
}

// readUpdateCache returns the newest release the cache file names (known is
// false when it names none) and whether the last check is less than 24 hours
// old. A file that is missing, unreadable, not a regular file, too large, not
// the expected JSON, dated in the future, or that names anything but a final
// release tag is no cache at all: stale, and never an error.
func readUpdateCache(path string, now time.Time) (latest semver, known, fresh bool) {
	f, err := os.OpenFile(path, os.O_RDONLY|openNoFollow, 0)
	if err != nil {
		return semver{}, false, false
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return semver{}, false, false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxUpdateCache+1))
	var c updateCache
	if err != nil || len(data) > maxUpdateCache || json.Unmarshal(data, &c) != nil {
		return semver{}, false, false
	}
	if c.Latest != "" {
		if latest, known = parseReleaseTag(c.Latest); !known {
			return semver{}, false, false
		}
	}
	age := now.Sub(c.CheckedAt)
	return latest, known, age >= 0 && age < updateCheckInterval
}

// writeUpdateCache replaces the cache file. Its directory is created with
// mode 0700, and the file is written whole, with mode 0600, to a temporary
// file that is renamed over it.
func writeUpdateCache(path string, checkedAt time.Time, latest string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, _ := json.Marshal(updateCache{CheckedAt: checkedAt.UTC(), Latest: latest}) // a time and a string always encode
	return writeFileAtomic(path, append(data, '\n'))
}

// updateCheck is the release notice's part in one invocation: what the cache
// knew when the command started and, when the cache was stale, the check
// running in the background.
type updateCheck struct {
	current semver // this binary
	latest  semver // the newest release known so far
	known   bool

	cancel context.CancelFunc // abandons the background check's request
	answer <-chan semver      // its answer, then closed; nil when the cache was fresh
}

// startUpdateCheck decides, as cmd is about to run, whether this invocation
// takes part in the release notice. It returns nil when it does not, and
// then nothing is read, written, sent or printed. Otherwise it reads the
// cache and, when the last check is 24 hours old or older, starts one in the
// background.
func (a *app) startUpdateCheck(cmd *cobra.Command, stderr io.Writer) *updateCheck {
	if os.Getenv(noUpdateCheckEnv) != "" {
		return nil
	}
	if _, ci := os.LookupEnv("CI"); ci {
		return nil
	}
	current, release := a.releaseVersion()
	if !release || !noticeApplies(cmd) || !a.onTerminal(stderr) {
		return nil
	}
	dir, err := a.userCacheDir()
	if err != nil { // nowhere to remember a check, so none is made
		return nil
	}
	path := filepath.Join(dir, "sdo", "update-check.json")
	u := &updateCheck{current: current}
	var fresh bool
	if u.latest, u.known, fresh = readUpdateCache(path, time.Now()); fresh {
		return u
	}
	tag := ""
	if u.known {
		tag = "v" + u.latest.String()
	}
	ctx, cancel := context.WithCancel(context.Background())
	answer := make(chan semver, 1)
	u.cancel, u.answer = cancel, answer
	go refreshUpdateCache(ctx, path, tag, answer)
	return u
}

// refreshUpdateCache is the background check. It first records the attempt in
// the cache, keeping the release already known, so that the next request is
// 24 hours away whatever becomes of this one: an answer, a failure, or a
// command that ends first. When that cannot be written, nothing is sent. An
// answer is written to the cache before it is handed over, so the end of the
// command never interrupts a write.
func refreshUpdateCache(ctx context.Context, path, known string, answer chan<- semver) {
	defer close(answer)
	if writeUpdateCache(path, time.Now(), known) != nil {
		return
	}
	latest, err := latestRelease(ctx)
	if err != nil {
		return
	}
	_ = writeUpdateCache(path, time.Now(), "v"+latest.String())
	answer <- latest
}

// finish ends the check as the command ends. It returns the newest release
// known and whether that is newer than this binary. A background check still
// waiting for GitHub is abandoned: its request is cancelled, and what the
// cache knew stands. The wait that follows is for the check to let go of the
// cache file, and updateExitGrace bounds it.
func (u *updateCheck) finish() (latest semver, newer bool) {
	if u == nil {
		return semver{}, false
	}
	if u.answer != nil {
		u.cancel()
		select {
		case v, ok := <-u.answer:
			if ok {
				u.latest, u.known = v, true
			}
		case <-time.After(updateExitGrace):
		}
	}
	return u.latest, u.known && compareVersions(u.current, u.latest) < 0
}

// releaseNotice is what follows a command when a newer release is known:
// both versions and how to upgrade. The versions are numbers and dots (see
// semver.String), never text from the network or from the cache file.
func releaseNotice(current, latest semver, exe string) string {
	return fmt.Sprintf("\nA new release of sdo is available: %s → %s\n%s\n", current, latest, upgradeHint(exe, latest))
}

// upgradeHint names the upgrade command of the package manager that
// installed the binary at exe, when the path gives it away: Homebrew keeps
// the binary under <prefix>/Cellar/sdo/, Scoop under <root>\apps\sdo\.
// Otherwise it is the release's page.
func upgradeHint(exe string, latest semver) string {
	p := strings.ReplaceAll(exe, `\`, "/")
	switch {
	case strings.Contains(p, "/Cellar/sdo/"):
		return "To upgrade, run: brew upgrade scrape-do/tap/sdo"
	case strings.Contains(strings.ToLower(p), "/scoop/apps/sdo/"):
		return "To upgrade, run: scoop update sdo"
	}
	return "https://github.com/scrape-do/sdo-cli/releases/tag/v" + latest.String()
}

// executablePath is where this binary is, with symbolic links resolved
// (Homebrew runs it through a link in <prefix>/bin), or "" when the system
// cannot say.
func (a *app) executablePath() string {
	exe, err := a.executable()
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return exe
}

// releaseVersion returns the CLI's version when this binary is a release
// build: one whose module version, as the Go toolchain stamped it, is the
// tag of version.CLI. That holds for the release archives, so for Homebrew
// and Scoop, and for `go install ...@vX.Y.Z`. A build from a working tree
// carries "(devel)", a pseudo-version or a "+dirty" suffix instead: it is
// somebody's development build, and it neither checks nor is told.
func (a *app) releaseVersion() (semver, bool) {
	if a.buildVersion != "v"+version.CLI {
		return semver{}, false
	}
	return parseVersion(version.CLI)
}

// moduleVersion is the version the Go toolchain recorded for the CLI's own
// module when it built this binary, or "" when it recorded none.
func moduleVersion(info *debug.BuildInfo, ok bool) string {
	if !ok {
		return ""
	}
	return info.Main.Version
}

// onTerminal reports whether w is a terminal.
func (a *app) onTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	return ok && a.isTerminal(int(f.Fd()))
}
