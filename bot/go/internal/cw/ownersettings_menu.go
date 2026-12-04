// Owner settings: channel labels for the "/设置 模型" menu, optionally
// described by the deployment in CW_MODEL_MENU_FILE (owner_settings.py).
package cw

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"wxchatwarden/bot/internal/pyrt"
)

// loadModelMenu reads the optional menu description; a missing or broken
// file means the built-in labels.
func loadModelMenu() map[string]any {
	path := pyrt.Strip(pyrt.EnvStr("CW_MODEL_MENU_FILE", ""))
	if path == "" {
		return map[string]any{}
	}
	raw, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(raw) {
		return map[string]any{}
	}
	if !menuTokensOK(raw) {
		return map[string]any{}
	}
	// Exactly one JSON value, as Python's json.loads requires.
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var data, extra any
	if err := dec.Decode(&data); err != nil || dec.Decode(&extra) != io.EOF {
		return map[string]any{}
	}
	m, ok := data.(map[string]any)
	if !ok {
		return map[string]any{}
	}
	return m
}

// menuMaxDepth is owner_settings._MENU_MAX_DEPTH.
const menuMaxDepth = 64

// menuTokensOK walks every token before duplicate keys collapse: no
// nesting beyond menuMaxDepth and no U+FFFD in any key or string.
// encoding/json reads a lone surrogate escape as U+FFFD, which Python
// keeps as a surrogate; both bots refuse such a menu.
func menuTokensOK(raw []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	depth := 0
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return true
		}
		if err != nil {
			return false
		}
		switch v := tok.(type) {
		case json.Delim:
			if v == '{' || v == '[' {
				if depth++; depth > menuMaxDepth {
					return false
				}
			} else {
				depth--
			}
		case string:
			if strings.ContainsRune(v, utf8.RuneError) {
				return false
			}
		}
	}
}

var modelMenu map[string]any

func menuStr(key, def string) string {
	if s, ok := modelMenu[key].(string); ok && s != "" {
		return s
	}
	return def
}

func menuMap(key string) map[string]string {
	out := map[string]string{}
	if m, ok := modelMenu[key].(map[string]any); ok {
		for k, v := range m {
			if s, ok := v.(string); ok {
				out[k] = s
			}
		}
	}
	return out
}

func menuList(key string) []any {
	l, _ := modelMenu[key].([]any)
	return l
}

// menuInt accepts only a JSON integer, like Python's type(value) is int.
// It stays 64-bit on every platform, as Python's int does.
func menuInt(v any, def int64) int64 {
	if n, ok := v.(json.Number); ok {
		if i, err := strconv.ParseInt(string(n), 10, 64); err == nil {
			return i
		}
	}
	return def
}

func menuStrings(v any, n int) ([]string, bool) {
	l, ok := v.([]any)
	if !ok || len(l) != n {
		return nil, false
	}
	out := make([]string, n)
	for i, x := range l {
		s, ok := x.(string)
		if !ok {
			return nil, false
		}
		out[i] = s
	}
	return out, true
}

type menuPrefixEntry struct {
	prefix, text string
	rank         int64
}

func menuEntries(key, textKey string) []menuPrefixEntry {
	var out []menuPrefixEntry
	for _, item := range menuList(key) {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		prefix, ok1 := m["prefix"].(string)
		text, ok2 := m[textKey].(string)
		if ok1 && ok2 {
			out = append(out, menuPrefixEntry{prefix: prefix, text: text, rank: menuInt(m["rank"], 0)})
		}
	}
	return out
}

var (
	MODEL_MENU_DEFAULT     string
	MODEL_MENU_SEARCH_HINT string
	menuRoutedPrefix       string
	menuSourceNames        map[string]string
	menuSourceOrder        []string
	menuPrefixNames        map[string]string
	menuPairNames          map[[2]string]string
	menuDirectLabels       []menuPrefixEntry
	menuNotes              []menuPrefixEntry
	menuUnsourced          string
	menuNoPrefix           string
	menuSourceTTL          float64
	modelSourcesMu         sync.Mutex
	modelSourcesAt         *float64
	modelSourcesByID       = map[string][2]string{}
)

// configureModelMenu installs a menu description and forgets live sources.
func configureModelMenu(menu map[string]any) {
	modelMenu = menu
	MODEL_MENU_DEFAULT = menuStr("default_model", "网关默认模型")
	MODEL_MENU_SEARCH_HINT = menuStr("search_hint", "按渠道前缀搜")
	menuRoutedPrefix = menuStr("routed_prefix", "")
	menuSourceNames = menuMap("source_names")
	menuSourceOrder = nil
	for _, v := range menuList("source_order") {
		if s, ok := v.(string); ok {
			menuSourceOrder = append(menuSourceOrder, s)
		}
	}
	menuPrefixNames = menuMap("prefix_names")
	menuPairNames = map[[2]string]string{}
	for _, item := range menuList("source_prefix_names") {
		if s, ok := menuStrings(item, 3); ok {
			menuPairNames[[2]string{s[0], s[1]}] = s[2]
		}
	}
	menuDirectLabels = menuEntries("direct_labels", "label")
	menuNotes = menuEntries("notes", "note")
	menuUnsourced = menuStr("unsourced_label", "其他")
	menuNoPrefix = menuStr("no_prefix_label", "无前缀")
	menuSourceTTL = float64(menuInt(modelMenu["source_ttl_seconds"], 300))
	modelSourcesMu.Lock()
	modelSourcesAt, modelSourcesByID = nil, map[string][2]string{}
	modelSourcesMu.Unlock()
}

func init() { configureModelMenu(loadModelMenu()) }

// rememberModelSources keeps the latest (source, prefix) per routed id; an
// empty result keeps the old one.
func rememberModelSources(items []map[string]any) bool {
	if menuRoutedPrefix == "" {
		return false
	}
	found := map[string][2]string{}
	for _, item := range items {
		mid := pyStrOr(item["id"])
		source, ok := item["source"].(string)
		if strings.HasPrefix(mid, menuRoutedPrefix) && ok && source != "" {
			found[modelBaseID(mid)] = [2]string{source, pyStrOr(item["prefix"])}
		}
	}
	if len(found) > 0 {
		at := pyrt.Monotonic()
		modelSourcesMu.Lock()
		modelSourcesByID, modelSourcesAt = found, &at
		modelSourcesMu.Unlock()
	}
	return len(found) > 0
}

// refreshModelSources refreshes at most every source_ttl_seconds; failures
// keep the snapshot.
func refreshModelSources(loader func() ([]map[string]any, error)) {
	if menuRoutedPrefix == "" {
		return
	}
	modelSourcesMu.Lock()
	at := modelSourcesAt
	modelSourcesMu.Unlock()
	if at != nil && pyrt.Monotonic()-*at < menuSourceTTL {
		return
	}
	defer func() { _ = recover() }()
	if items, err := loader(); err == nil {
		rememberModelSources(items)
	}
}

func routedRawPrefix(modelID string) string {
	rest := strings.TrimPrefix(modelBaseID(modelID), menuRoutedPrefix)
	head, _, found := strings.Cut(rest, "/")
	if !found {
		return ""
	}
	return head
}

// modelChannel is owner_settings.model_channel: (rank, channel label).
func modelChannel(modelID string) (int64, string) {
	if menuRoutedPrefix == "" || !strings.HasPrefix(modelID, menuRoutedPrefix) {
		for _, e := range menuDirectLabels {
			if strings.HasPrefix(modelID, e.prefix) {
				return e.rank, e.text
			}
		}
		base := modelBaseID(modelID)
		if !strings.Contains(base, "/") {
			return 0, "默认渠道"
		}
		ch, _, _ := strings.Cut(base, "/")
		return 10, ch
	}
	modelSourcesMu.Lock()
	hit, ok := modelSourcesByID[modelBaseID(modelID)]
	modelSourcesMu.Unlock()
	source, prefix := "", routedRawPrefix(modelID)
	if ok {
		source, prefix = hit[0], hit[1]
	}
	name := menuNoPrefix
	if prefix != "" {
		name = prefix
		if n := menuPrefixNames[prefix]; n != "" {
			name = n
		}
		if n := menuPairNames[[2]string{source, prefix}]; ok && n != "" {
			name = n
		}
	}
	if !ok {
		return 90, menuUnsourced + " · " + name
	}
	rank := 10 + len(menuSourceOrder)
	for i, s := range menuSourceOrder {
		if s == source {
			rank = 10 + i
			break
		}
	}
	label := source
	if n, found := menuSourceNames[source]; found {
		label = n
	}
	return int64(rank), label + " · " + name
}

// modelNote is owner_settings._model_note: a hint for ids that alias
// another listed route.
func modelNote(modelID string) string {
	for _, e := range menuNotes {
		if strings.HasPrefix(modelID, e.prefix) {
			return e.text
		}
	}
	return ""
}
