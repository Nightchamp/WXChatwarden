package cw

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"wxchatwarden/bot/internal/pyrt"
	"wxchatwarden/bot/internal/store"
)

var stickerJPEG = []byte{0xff, 0xd8, 0xff, 0xe0, 'd', 'e', 'm', 'o'}

func stickerMD5(n int) string { return fmt.Sprintf("%032x", n) }

func stickerEvent(n int) *store.Event {
	return &store.Event{LocalType: 47, LocalID: int64(n), RawContent: `<msg><emoji md5="` + stickerMD5(n) + `"/></msg>`}
}

// stickerCache is a pipeline on empty folders with the given retention.
func stickerCache(t *testing.T, days int) (*EmoticonPipeline, *syncLog) {
	t.Helper()
	logs := &syncLog{}
	oldDays, oldOut, oldPruned := EMOTICON_CACHE_MAX_AGE_DAYS, pyrt.LogOutput, emoticonCachePruned
	EMOTICON_CACHE_MAX_AGE_DAYS, pyrt.LogOutput, emoticonCachePruned = days, logs.add, time.Time{}
	t.Cleanup(func() {
		EMOTICON_CACHE_MAX_AGE_DAYS, pyrt.LogOutput, emoticonCachePruned = oldDays, oldOut, oldPruned
	})
	t.Setenv("CW_RUST_ACCEL", "")
	dir := t.TempDir()
	return NewEmoticonPipeline(filepath.Join(dir, "cache"), filepath.Join(dir, "runtime")), logs
}

type syncLog struct {
	mu   sync.Mutex
	text strings.Builder
}

func (l *syncLog) add(line string) { l.mu.Lock(); l.text.WriteString(line); l.mu.Unlock() }
func (l *syncLog) String() string  { l.mu.Lock(); defer l.mu.Unlock(); return l.text.String() }

func putSticker(t *testing.T, path string, days int) time.Time {
	t.Helper()
	if err := os.WriteFile(path, stickerJPEG, 0o600); err != nil {
		t.Fatal(err)
	}
	when := time.Now().AddDate(0, 0, -days).Truncate(time.Second)
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatal(err)
	}
	return when
}

func modTime(t *testing.T, path string) time.Time {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.ModTime()
}

func TestEmoticonCacheIsKeptForeverByDefault(t *testing.T) {
	if n := emoticonCacheDays(pyrt.EnvIntLoose("CW_TEST_UNSET_EMOTICON_DAYS", 0)); n != 0 {
		t.Fatalf("default = %d days", n)
	}
	p, logs := stickerCache(t, 0)
	path := p.cachePath(stickerMD5(1), "static")
	when := putSticker(t, path, 4000)
	// Workers do not wait for each other while nothing can be removed.
	emoticonCacheMu.Lock()
	defer emoticonCacheMu.Unlock()
	if err := p.writeCache(p.cachePath(stickerMD5(2), "static"), stickerJPEG); err != nil {
		t.Fatal(err)
	}
	lease, err := p.DecodeEvent(stickerEvent(1))
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(lease); !bytes.Equal(data, stickerJPEG) {
		t.Fatalf("lease = %q", data)
	}
	if got := modTime(t, path); !got.Equal(when) {
		t.Fatalf("a hit changed the file time to %v", got)
	}
	if !emoticonCachePruned.IsZero() || strings.Contains(logs.String(), "cache_gc") {
		t.Fatal("a clean-up ran while the setting is off")
	}
	if !strings.Contains(logs.String(), "source=cache cache_hit=yes") {
		t.Fatalf("log = %q", logs.String())
	}
}

func TestEmoticonCacheDays(t *testing.T) {
	for raw, want := range map[string]int{"60": 60, "0": 0, "-5": 0, "many": 0, "": 0, "999999999": 36500} {
		t.Setenv("CW_TEST_EMOTICON_DAYS", raw)
		if got := emoticonCacheDays(pyrt.EnvIntLoose("CW_TEST_EMOTICON_DAYS", 0)); got != want {
			t.Errorf("%q = %d, want %d", raw, got, want)
		}
	}
	// The longest retention must not wrap around into the future.
	if cutoff := time.Now().AddDate(0, 0, -36500); !cutoff.Before(time.Now()) {
		t.Fatal(cutoff)
	}
}

func TestEmoticonCachePruneRemovesOnlyItsOwnOldFiles(t *testing.T) {
	p, logs := stickerCache(t, 60)
	md5 := stickerMD5(1)
	in := func(name string) string { return filepath.Join(p.CacheDir, name) }
	gone := []string{md5 + "-v3103-static.jpg", md5 + "-v3103-rust1-dynamic.jpg", md5 + ".jpg",
		md5 + "-v3103-static.jpg.tmp-0123abcd"}
	for _, name := range gone {
		putSticker(t, in(name), 61)
	}
	stay := []string{stickerMD5(2) + "-v3103-static.jpg", "notes.jpg", md5 + ".png", "x" + md5 + ".jpg",
		md5 + "-v3103-static.jpg.bak", md5 + "-backup.jpg", md5 + "-original.jpg", md5 + "-v3103.jpg",
		md5 + "-v3103-large.jpg", md5 + "-static.jpg", md5 + ".jpg.tmp-copy"}
	putSticker(t, in(stay[0]), 59)
	for _, name := range stay[1:] {
		putSticker(t, in(name), 400)
	}
	folder, link := stickerMD5(3)+".jpg", stickerMD5(4)+".jpg"
	if err := os.Mkdir(in(folder), 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().AddDate(-1, 0, 0)
	os.Chtimes(in(folder), old, old)
	stay = append(stay, folder)
	outside := filepath.Join(t.TempDir(), "outside.jpg")
	putSticker(t, outside, 400)
	if err := os.Symlink(outside, in(link)); err == nil {
		stay = append(stay, link)
	}
	p.pruneCache(time.Now().AddDate(0, 0, -60))
	for _, name := range gone {
		if _, err := os.Lstat(in(name)); !os.IsNotExist(err) {
			t.Errorf("%s is still there", name)
		}
	}
	for _, name := range stay {
		if _, err := os.Lstat(in(name)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := os.Stat(outside); err != nil {
		t.Error(err)
	}
	want := fmt.Sprintf("[v3.12-emoticon] cache_gc removed=4 freed_bytes=%d failed=0", 4*len(stickerJPEG))
	if !strings.Contains(logs.String(), want) {
		t.Errorf("log = %q", logs.String())
	}
}

func TestEmoticonCacheUseKeepsASticker(t *testing.T) {
	p, _ := stickerCache(t, 60)
	emoticonCachePruned = time.Now() // no clean-up from DecodeEvent here
	used, idle := p.cachePath(stickerMD5(1), "dynamic"), p.cachePath(stickerMD5(2), "static")
	putSticker(t, used, 400)
	putSticker(t, idle, 400)
	lease, err := p.DecodeEvent(stickerEvent(1))
	if err != nil {
		t.Fatal(err)
	}
	p.pruneCache(time.Now().AddDate(0, 0, -60))
	if _, err := os.Stat(used); err != nil {
		t.Error("a sticker in use was removed")
	}
	if _, err := os.Stat(idle); !os.IsNotExist(err) {
		t.Error("an unused sticker stayed")
	}
	// A lease outlives its cache file.
	p.pruneCache(time.Now().Add(time.Hour))
	if _, err := os.Stat(used); !os.IsNotExist(err) {
		t.Error("cache file stayed")
	}
	if data, _ := os.ReadFile(lease); !bytes.Equal(data, stickerJPEG) {
		t.Errorf("lease = %q", data)
	}
}

// A file of another user: its time cannot be set, but a copy replaces it.
func TestEmoticonCacheUseCountsWhenTheTimeCannotBeSet(t *testing.T) {
	p, logs := stickerCache(t, 60)
	emoticonCachePruned = time.Now()
	old := emoticonChtimes
	emoticonChtimes = func(string, time.Time, time.Time) error { return os.ErrPermission }
	t.Cleanup(func() { emoticonChtimes = old })
	path := p.cachePath(stickerMD5(1), "static")
	putSticker(t, path, 400)
	lease, err := p.DecodeEvent(stickerEvent(1))
	if err != nil {
		t.Fatal(err)
	}
	p.pruneCache(time.Now().AddDate(0, 0, -60))
	for _, file := range []string{path, lease} {
		if data, _ := os.ReadFile(file); !bytes.Equal(data, stickerJPEG) {
			t.Errorf("%s = %q", file, data)
		}
	}
	if strings.Contains(logs.String(), "cache_touch=failed") {
		t.Errorf("log = %q", logs.String())
	}
}

// Neither the time nor a copy can be written, yet files can be removed, as
// on a full disk.
func TestEmoticonCacheUseIsRememberedWhenNothingCanBeWritten(t *testing.T) {
	if os.Geteuid() == 0 || runtime.GOOS == "windows" {
		t.Skip("needs folder permissions that apply")
	}
	p, logs := stickerCache(t, 60)
	emoticonCachePruned = time.Now()
	old := emoticonChtimes
	emoticonChtimes = func(string, time.Time, time.Time) error { return os.ErrPermission }
	t.Cleanup(func() { emoticonChtimes = old })
	path := p.cachePath(stickerMD5(1), "static")
	exists := func() bool { _, err := os.Stat(path); return err == nil }
	use := func() {
		t.Helper()
		os.Chmod(p.CacheDir, 0o500)
		defer os.Chmod(p.CacheDir, 0o700)
		if _, err := p.DecodeEvent(stickerEvent(1)); err != nil {
			t.Fatal(err)
		}
	}
	putSticker(t, path, 400)
	use()
	if !strings.Contains(logs.String(), "cache_touch=failed") {
		t.Errorf("log = %q", logs.String())
	}
	p.pruneCache(time.Now().AddDate(0, 0, -60))
	if !exists() {
		t.Fatal("a sticker just used was removed")
	}
	// The remembered use expires like any other.
	p.pruneCache(time.Now().Add(time.Hour))
	if exists() || len(emoticonCacheUsed) != 0 {
		t.Fatalf("exists=%v remembered=%d", exists(), len(emoticonCacheUsed))
	}
	// A later refresh that works replaces the remembered use.
	putSticker(t, path, 400)
	use()
	emoticonChtimes = old
	if _, err := p.DecodeEvent(stickerEvent(1)); err != nil {
		t.Fatal(err)
	}
	if len(emoticonCacheUsed) != 0 || time.Since(modTime(t, path)) > time.Hour {
		t.Fatal("the refresh did not take over")
	}
}

func TestEmoticonCacheIsPrunedInTheBackgroundOncePerInterval(t *testing.T) {
	p, logs := stickerCache(t, 60)
	putSticker(t, p.cachePath(stickerMD5(1), "static"), 0)
	idle := p.cachePath(stickerMD5(2), "static")
	putSticker(t, idle, 400)
	decode := func() {
		t.Helper()
		if _, err := p.DecodeEvent(stickerEvent(1)); err != nil {
			t.Fatal(err)
		}
	}
	waitLog := func(runs int) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); strings.Count(logs.String(), "cache_gc removed=1") < runs; {
			if time.Now().After(end) {
				t.Fatalf("no clean-up number %d", runs)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	decode()
	waitLog(1)
	putSticker(t, idle, 400)
	first := emoticonCachePruned
	decode()
	if !emoticonCachePruned.Equal(first) {
		t.Fatal("cleaned up again within the interval")
	}
	if _, err := os.Stat(idle); err != nil {
		t.Fatal(err)
	}
	emoticonCacheMu.Lock()
	emoticonCachePruned = first.Add(-emoticonCachePruneEvery)
	emoticonCacheMu.Unlock()
	decode()
	waitLog(2)
}

// A sticker about to expire is either leased or already gone, never lost
// halfway; both workers and the clean-up share the folder.
func TestEmoticonCacheLeaseAndPruneDoNotRace(t *testing.T) {
	p, _ := stickerCache(t, 60)
	const stickers = 200
	for n := range stickers {
		putSticker(t, p.cachePath(stickerMD5(n), "static"), 400)
	}
	cutoff := time.Now().AddDate(0, 0, -60)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() { defer wg.Done(); p.pruneCache(cutoff) }()
	}
	for w := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := range stickers {
				lease, _, err := p.leaseCached(stickerMD5(n), stickerEvent(n*10+w))
				if err != nil {
					t.Errorf("lease of a cached sticker failed: %v", err)
				}
				if lease == "" {
					continue
				}
				if _, err := os.Stat(p.cachePath(stickerMD5(n), "static")); err != nil {
					t.Errorf("a leased sticker was removed: %v", err)
				}
			}
		}()
	}
	wg.Wait()
}
