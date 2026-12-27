// Optional expiry of the converted stickers in v312-emoticon-cache.
package cw

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"wxchatwarden/bot/internal/pyrt"
	"wxchatwarden/bot/internal/store"
)

// EMOTICON_CACHE_MAX_AGE_DAYS is how long an unused converted sticker is
// kept; 0 keeps it forever.
var EMOTICON_CACHE_MAX_AGE_DAYS = emoticonCacheDays(pyrt.EnvIntLoose("CW_EMOTICON_CACHE_MAX_AGE_DAYS", 0))

func emoticonCacheDays(n int) int { return pyrt.MinI(36500, pyrt.MaxI(0, n)) }

const emoticonCachePruneEvery = 6 * time.Hour

// emoticonCacheFileRe matches what this cache has ever written: names as in
// cachePath, the bare <md5>.jpg of the first version and writes cut short by
// a crash.
var emoticonCacheFileRe = regexp.MustCompile(
	`^[0-9a-f]{32}(?:-v[0-9]+(?:-rust[0-9]+)?-(?:static|dynamic))?\.jpg(?:\.tmp-[0-9a-f]{8})?$`)

var (
	// emoticonCacheMu keeps a file from being removed between its lookup and
	// its lease. The group and private workers share one cache folder.
	emoticonCacheMu     sync.Mutex
	emoticonCachePruned time.Time
	// emoticonCacheUsed holds the last use of files whose time could not be
	// refreshed, for example on a full disk. Guarded by emoticonCacheMu.
	emoticonCacheUsed = map[string]time.Time{}

	emoticonChtimes = os.Chtimes // replaced by tests
)

// lockEmoticonCache returns the unlock. Without expiry nothing is removed, so
// the workers need not wait for each other.
func lockEmoticonCache() func() {
	if EMOTICON_CACHE_MAX_AGE_DAYS <= 0 {
		return func() {}
	}
	emoticonCacheMu.Lock()
	return emoticonCacheMu.Unlock
}

// leaseCached leases a sticker that is in the cache; lease is "" if it is
// not. With expiry on, the lease counts as use.
func (p *EmoticonPipeline) leaseCached(md5v string, ev *store.Event) (lease, mode string, err error) {
	defer lockEmoticonCache()()
	cache, mode := p.cachedVisual(md5v)
	if cache == "" {
		return "", "", nil
	}
	if EMOTICON_CACHE_MAX_AGE_DAYS > 0 {
		if err := touchEmoticon(cache); err != nil {
			pyrt.Log("[v3.12-emoticon] cache_touch=failed error=" + pyrt.ErrName(err))
		}
	}
	lease, err = p.lease(cache, md5v, ev)
	return lease, mode, err
}

// touchEmoticon marks a cached sticker as used now. The time of a file owned
// by another user cannot be set, but a copy can take its place. If that fails
// too, the use is remembered until the bot restarts.
func touchEmoticon(path string) error {
	now := time.Now()
	err := emoticonChtimes(path, now, now)
	if err != nil {
		var data []byte
		if data, err = os.ReadFile(path); err == nil {
			err = atomicBytes(path, data)
		}
	}
	if err != nil {
		emoticonCacheUsed[path] = now
		return err
	}
	delete(emoticonCacheUsed, path)
	return nil
}

func (p *EmoticonPipeline) writeCache(path string, data []byte) error {
	defer lockEmoticonCache()()
	return atomicBytes(path, data)
}

// maybePruneCache starts a clean-up if one is due, without delaying the reply
// that is being prepared.
func (p *EmoticonPipeline) maybePruneCache() {
	if EMOTICON_CACHE_MAX_AGE_DAYS <= 0 {
		return
	}
	now := time.Now()
	emoticonCacheMu.Lock()
	due := emoticonCachePruned.IsZero() || now.Sub(emoticonCachePruned) >= emoticonCachePruneEvery
	if due {
		emoticonCachePruned = now
	}
	emoticonCacheMu.Unlock()
	if due {
		go p.pruneCache(now.AddDate(0, 0, -EMOTICON_CACHE_MAX_AGE_DAYS))
	}
}

// pruneCache removes the stickers last used before cutoff. One that is needed
// again is fetched and converted like a new one.
func (p *EmoticonPipeline) pruneCache(cutoff time.Time) {
	entries, err := os.ReadDir(p.CacheDir)
	if err != nil {
		pyrt.Log("[v3.12-emoticon] cache_gc=failed error=" + pyrt.ErrName(err))
		return
	}
	removed, failed, freed := 0, 0, int64(0)
	for _, e := range entries {
		if !emoticonCacheFileRe.MatchString(e.Name()) {
			continue
		}
		size, err := removeStaleEmoticon(filepath.Join(p.CacheDir, e.Name()), cutoff)
		if err != nil {
			failed++
		} else if size >= 0 {
			removed++
			freed += size
		}
	}
	if removed > 0 || failed > 0 {
		pyrt.Log(fmt.Sprintf("[v3.12-emoticon] cache_gc removed=%d freed_bytes=%d failed=%d", removed, freed, failed))
	}
}

// removeStaleEmoticon returns the size of the removed file, or -1 if it stays.
func removeStaleEmoticon(path string, cutoff time.Time) (int64, error) {
	emoticonCacheMu.Lock()
	defer emoticonCacheMu.Unlock()
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return -1, nil
	}
	if err != nil {
		return -1, err
	}
	if !info.Mode().IsRegular() || !info.ModTime().Before(cutoff) {
		return -1, nil
	}
	if used, ok := emoticonCacheUsed[path]; ok && !used.Before(cutoff) {
		return -1, nil
	}
	if err := os.Remove(path); err != nil {
		return -1, err
	}
	delete(emoticonCacheUsed, path)
	return info.Size(), nil
}
