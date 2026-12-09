// SPDX-License-Identifier: Apache-2.0

//go:build unix

package cmd

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// The cache is read without following a link and without waiting on a FIFO:
// whatever sits at its path that is not a regular file is no cache, and
// costs the command no time.
func TestCacheThatIsNoRegularFileIsStale(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	target := filepath.Join(dir, "elsewhere.json")
	if err := os.WriteFile(target, []byte(cacheJSON(now, "v99.0.0")), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "fifo.json")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{link, fifo} {
		done := make(chan [2]bool, 1)
		go func() {
			_, known, fresh := readUpdateCache(path, now)
			done <- [2]bool{known, fresh}
		}()
		select {
		case got := <-done:
			if got != [2]bool{false, false} {
				t.Errorf("%s: known %v, fresh %v", filepath.Base(path), got[0], got[1])
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: reading the cache blocked", filepath.Base(path))
		}
	}
}

// The first check replaces a link at the cache path with the cache file; it
// does not write through it.
func TestCacheWriteDoesNotFollowALink(t *testing.T) {
	countedRelease(t, "v99.0.0")
	usageGateway(t, func() { waitForBackgroundCheck(t) })
	n := newNoticeRun(t)
	target := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.WriteFile(target, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(n.cachePath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, n.cachePath()); err != nil {
		t.Fatal(err)
	}
	n.run(t, "", usageArgs...)
	if got, _ := os.ReadFile(target); string(got) != "untouched" {
		t.Errorf("the link's target was written: %q", got)
	}
	if info, err := os.Lstat(n.cachePath()); err != nil || !info.Mode().IsRegular() {
		t.Errorf("the cache path is not a regular file: %v (err %v)", info.Mode(), err)
	}
	if c := n.cache(t); c.Latest != "v99.0.0" {
		t.Errorf("cache = %+v", c)
	}
}
