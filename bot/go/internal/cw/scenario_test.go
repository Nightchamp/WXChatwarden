package cw

import (
	"compress/gzip"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pyjson"
)

// The scenario harness replays testdata/scenarios.json and compares the
// result with what the retired Python bot produced (generator:
// bot/go/tools/golden/gen_scenarios.py, removed after v3.214; see git history).

const (
	scenarioFrozenTime = 1796200000.0
	scenarioMonoStart  = 1000.0
)

type scenarioFile struct {
	Name       string           `json:"name"`
	WorkerMode bool             `json:"worker_mode"`
	Groups     json.RawMessage  `json:"groups"`
	Workers    []string         `json:"workers"`
	Admin      scenarioAdmin    `json:"admin"`
	LLM        map[string][]any `json:"llm"`
	Steps      []map[string]any `json:"steps"`
}

type scenarioAdmin struct {
	Models   []any            `json:"models"`
	Policy   map[string]any   `json:"policy"`
	SetModel []map[string]any `json:"set_model"`
}

type scenarioResult struct {
	Steps      []map[string]any            `json:"steps"`
	Logs       []string                    `json:"logs"`
	Requests   []map[string]any            `json:"requests"`
	GroupsJSON string                      `json:"groups_json"`
	DB         map[string][]map[string]any `json:"db"`
}

// fakeGateway mirrors FakeGateway in the retired gen_scenarios.py.
type fakeGateway struct {
	mu       sync.Mutex
	llm      map[string][]any
	admin    scenarioAdmin
	requests []map[string]any
}

func (g *fakeGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	send := func(status int, body any) {
		raw, _ := json.Marshal(body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write(raw)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	path := r.URL.RequestURI()
	if r.Method == "GET" {
		g.requests = append(g.requests, map[string]any{"method": "GET", "path": path, "body": nil})
		switch {
		case strings.HasPrefix(path, "/v1/admin/models"):
			send(200, map[string]any{"ok": true, "items": g.admin.Models})
		case path == "/v1/admin/model-policy":
			send(200, map[string]any{"ok": true, "models": g.admin.Policy})
		default:
			send(404, map[string]any{"error": map[string]any{"kind": "not_found"}})
		}
		return
	}
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	json.Unmarshal(raw, &body)
	var record map[string]any
	json.Unmarshal(raw, &record)
	if _, ok := record["request_id"]; ok {
		record["request_id"] = "<rid>"
	}
	g.requests = append(g.requests, map[string]any{"method": "POST", "path": path, "body": record})
	if path == "/v1/admin/model-policy" {
		entry := map[string]any{"committed": true}
		if len(g.admin.SetModel) > 0 {
			entry, g.admin.SetModel = g.admin.SetModel[0], g.admin.SetModel[1:]
		}
		out := map[string]any{"ok": true}
		for k, v := range entry {
			out[k] = v
		}
		send(200, out)
		return
	}
	if path != "/v1/execute" {
		send(404, map[string]any{"error": map[string]any{"kind": "not_found"}})
		return
	}
	kind, _ := body["task_kind"].(string)
	queue := g.llm[kind]
	if len(queue) == 0 {
		send(503, map[string]any{"error": map[string]any{"kind": "unavailable"}})
		return
	}
	entry := queue[0].(map[string]any)
	g.llm[kind] = queue[1:]
	if status, ok := entry["status"].(float64); ok {
		send(int(status), map[string]any{"error": map[string]any{"kind": pyrt.OrAny(entry["kind"], "upstream")}})
		return
	}
	turn := pyrt.OrAny(entry["session_turn"], 1.0)
	text := pyrt.OrAny(entry["text"], "")
	if _, ok := entry["text"]; ok {
		text = entry["text"]
	}
	reply := map[string]any{"ok": true, "request_id": body["request_id"], "task_kind": body["task_kind"],
		"session_turn": turn, "text": text}
	if s, ok := entry["structured"]; ok {
		reply["structured"] = s
	}
	if extra, ok := entry["extra"].(map[string]any); ok {
		for k, v := range extra {
			reply[k] = v
		}
	}
	send(200, reply)
}

func dumpStateDB(t *testing.T, path string) map[string][]map[string]any {
	db, err := sql.Open("sqlite", pyrt.SqliteDSN(path, 5000, true))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT name FROM sqlite_master WHERE type='table' ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var n string
		rows.Scan(&n)
		tables = append(tables, n)
	}
	rows.Close()
	out := map[string][]map[string]any{}
	for _, table := range tables {
		r, err := db.Query(`SELECT * FROM "` + table + `" ORDER BY rowid`)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := r.Columns()
		list := []map[string]any{}
		for r.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			r.Scan(ptrs...)
			m := map[string]any{}
			for i, c := range cols {
				if b, ok := vals[i].([]byte); ok {
					m[c] = hex.EncodeToString(b)
				} else {
					m[c] = vals[i]
				}
			}
			list = append(list, m)
		}
		r.Close()
		out[table] = list
	}
	return out
}

func resetScenarioState(dir string) {
	resetStateDB()
	DB_FILE = filepath.Join(dir, "bot.sqlite3")
	GROUPS_FILE = filepath.Join(dir, "groups.json")
	_V3170_SETTINGS_CACHE_LOCK.Lock()
	settingsCacheHave, settingsCacheRaw, settingsCacheMtime = false, nil, 0
	_V3170_SETTINGS_CACHE_LOCK.Unlock()
	_NAMES_LOCK.Lock()
	_NAMES = map[string]string{}
	_GROUP_MEMBER_NAMES = map[string]map[string]string{}
	_GROUP_MEMBER_IDS = map[string]map[string]bool{}
	_NAMES_LOCK.Unlock()
	_V3193_PRIVATE_LOCK.Lock()
	_V3193_PRIVATE_PEERS = map[string]int64{}
	_V3193_PRIVATE_LOCK.Unlock()
	_RECENT_CONTEXT_CACHE_LOCK.Lock()
	_RECENT_CONTEXT_CACHE = map[string][]ctxRow{}
	_RECENT_CONTEXT_CACHE_LOCK.Unlock()
	ptInsertsLock.Lock()
	ptInserts = 0
	ptInsertsLock.Unlock()
	ptLastFailLock.Lock()
	ptLastFail = map[string]float64{}
	ptLastFailLock.Unlock()
	_DB_PRIMARY_OWNER_WXID = "wxid_demo_owner"
	_DB_PRIMARY_BOT_WXID = "wxid_demo_bot"
	sinkMu.Lock()
	sinkInst, sinkHave = nil, false
	sinkMu.Unlock()
	_GROUP_UI_TITLES_LOCK.Lock()
	_GROUP_UI_TITLES = map[string]string{}
	_GROUP_UI_PREVIOUS_TITLES = map[string]string{}
	_GROUP_UI_TITLES_LOCK.Unlock()
	recentOutgoingMu.Lock()
	recentOutgoing = map[string]float64{}
	recentOutgoingMu.Unlock()
}

type scenarioWorker struct{}

func (scenarioWorker) RandomPersonality() (string, string, error) {
	return "随机人格全文", "一个随机的人格", nil
}
func (scenarioWorker) OptimizePersonality(raw string) (string, error) {
	return "整理后：" + raw, nil
}

func runScenario(t *testing.T, sc scenarioFile) scenarioResult {
	dir := t.TempDir()
	resetScenarioState(dir)
	t.Cleanup(resetStateDB)
	text := pyjsonIndent2(t, sc.Groups)
	if err := os.WriteFile(GROUPS_FILE, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(dir, "gateway.key")
	os.WriteFile(keyPath, []byte(strings.Repeat("k", 40)), 0o600)

	gw := &fakeGateway{llm: map[string][]any{}, admin: sc.Admin}
	for k, v := range sc.LLM {
		gw.llm[k] = append([]any(nil), v...)
	}
	server := httptest.NewServer(gw)
	defer server.Close()
	oldEpoch, oldToken := _LLM_EPOCH, MODEL_TOKEN
	_LLM_EPOCH, MODEL_TOKEN = strings.Repeat("e", 16), "⟦cw-model-"+strings.Repeat("m", 16)+"⟧"
	defer func() { _LLM_EPOCH, MODEL_TOKEN = oldEpoch, oldToken }()
	oldEndpoint, oldAdmin, oldKey := LLM_ENDPOINT, LLM_ADMIN_BASE, LLM_KEY_FILE
	LLM_ENDPOINT, LLM_ADMIN_BASE, LLM_KEY_FILE = server.URL+"/v1/execute", server.URL, keyPath
	defer func() { LLM_ENDPOINT, LLM_ADMIN_BASE, LLM_KEY_FILE = oldEndpoint, oldAdmin, oldKey }()

	clockT, mono := scenarioFrozenTime, scenarioMonoStart
	oldNow := pyrt.Now
	pyrt.Now = func() float64 { return clockT }
	defer func() { pyrt.Now = oldNow }()
	if sc.WorkerMode {
		oldMono := pyrt.Monotonic
		pyrt.Monotonic = func() float64 { return mono }
		defer func() { pyrt.Monotonic = oldMono }()
		t.Setenv("CW_V392_STATE_DB", DB_FILE)
	}
	oldImageKey := IMAGE_GEN_KEY_FILE
	IMAGE_GEN_KEY_FILE = "/nonexistent/chatwarden-scenario/imagegen_gateway.key"
	defer func() { IMAGE_GEN_KEY_FILE = oldImageKey }()
	t.Setenv("CW_DECISION_SHADOW", "0")
	t.Setenv("CW_MEMORY_DOCS_SCHEDULER", "0")
	t.Setenv("CW_V3226_OWNER_TASK_OPS_ONLY", "0")
	var logBuf strings.Builder
	oldOut := pyrt.LogOutput
	pyrt.LogOutput = func(line string) { logBuf.WriteString(line) }
	defer func() { pyrt.LogOutput = oldOut }()

	workers := pyrt.StrSet(sc.Workers...)
	var replies []string
	settings := NewOwnerSettings(func(s string) { replies = append(replies, s) },
		func(name string) OwnerSettingsWorker {
			if workers[name] {
				return scenarioWorker{}
			}
			return nil
		}, func() float64 { return mono })
	settings.async = func(f func()) { f() }

	h := newWorkerHarness(t, sc.WorkerMode, &clockT, &mono)
	defer h.close()

	var steps []map[string]any
	for _, step := range sc.Steps {
		op := step["op"].(string)
		before := len(replies)
		rec := map[string]any{"op": op}
		switch op {
		case "owner":
			rec["handled"] = settings.Handle(step["text"].(string))
		case "advance":
			s := step["seconds"].(float64)
			clockT += s
			mono += s
		case "names":
			updateNameMap(toStrMap(step["names"]))
		case "members":
			chat := step["chat"].(string)
			updateGroupMemberNameMap(chat, toStrMap(step["names"]))
			updateGroupMemberIDs(chat, toStrSlice(step["ids"]))
		case "save":
			if err := saveMessage(step["chat"].(string), step["sender"].(string), step["content"].(string)); err != nil {
				t.Fatalf("save: %v", err)
			}
		case "group":
			w := h.group(step["chat"].(string))
			ev := h.event(w.cfg(), step["event"].(map[string]any))
			w.dispatchQueued(ev)
			h.pump(w)
		case "private":
			evMap := step["event"].(map[string]any)
			peer := evMap["sender_username"].(string)
			display, _ := step["display"].(string)
			pw := h.private(peer, pyrt.OrStr(display, peer))
			ev := h.event(pyrt.GroupCfg{"name": pw.ChatName(), "chat_username": peer}, evMap)
			h.privateDispatch(pw, ev)
		case "fire":
			h.fire()
		default:
			t.Fatalf("unknown op %s", op)
		}
		rec["replies"] = append([]string{}, replies[before:]...)
		steps = append(steps, rec)
	}
	groupsText, _ := os.ReadFile(GROUPS_FILE)
	logs := strings.Split(strings.TrimSuffix(requestIDRe.ReplaceAllString(logBuf.String(), "request_id=<rid>"), "\n"), "\n")
	if logBuf.Len() == 0 {
		logs = []string{}
	}
	return scenarioResult{Steps: steps, Logs: logs, Requests: gw.requests, GroupsJSON: string(groupsText),
		DB: dumpStateDB(t, DB_FILE)}
}

// pyjsonIndent2 is json.dumps(value, ensure_ascii=False, indent=2) + "\n".
func pyjsonIndent2(t *testing.T, raw json.RawMessage) string {
	v, err := pyjsonLoadsOrdered(raw)
	if err != nil {
		t.Fatal(err)
	}
	return v + "\n"
}

func asJSON(v any) any {
	raw, _ := json.Marshal(v)
	var out any
	json.Unmarshal(raw, &out)
	return out
}

func diffLines(want, got []string) string {
	var b strings.Builder
	n := len(want)
	if len(got) > n {
		n = len(got)
	}
	shown := 0
	for i := 0; i < n && shown < 8; i++ {
		var w, g string
		if i < len(want) {
			w = want[i]
		}
		if i < len(got) {
			g = got[i]
		}
		if w != g {
			fmt.Fprintf(&b, "  line %d\n    want %q\n    got  %q\n", i, w, g)
			shown++
		}
	}
	return b.String()
}

func TestScenarios(t *testing.T) {
	time.Local = pyrt.MustZone("Asia/Shanghai")
	raw, err := os.ReadFile("testdata/scenarios.json")
	if err != nil {
		t.Fatal(err)
	}
	var scenarios []scenarioFile
	if err := json.Unmarshal(raw, &scenarios); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open("testdata/golden_scenarios.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, _ := gzip.NewReader(f)
	goldenRaw, _ := io.ReadAll(zr)
	var golden map[string]scenarioResult
	if err := json.Unmarshal(goldenRaw, &golden); err != nil {
		t.Fatal(err)
	}
	for _, sc := range scenarios {
		t.Run(sc.Name, func(t *testing.T) {
			want, ok := golden[sc.Name]
			if !ok {
				t.Fatalf("no golden result; the recordings are frozen, so test new behaviour in its own Go test")
			}
			got := runScenario(t, sc)
			for i := range want.Steps {
				if i >= len(got.Steps) {
					break
				}
				w, g := asJSON(want.Steps[i]), asJSON(got.Steps[i])
				if !reflect.DeepEqual(w, g) {
					wj, _ := json.MarshalIndent(w, "", " ")
					gj, _ := json.MarshalIndent(g, "", " ")
					t.Errorf("step %d (%v)\nwant %s\ngot  %s", i, sc.Steps[i]["text"], wj, gj)
				}
			}
			if d := diffLines(want.Logs, got.Logs); d != "" {
				t.Errorf("logs differ (%d vs %d lines):\n%s", len(want.Logs), len(got.Logs), d)
			}
			if !reflect.DeepEqual(asJSON(want.Requests), asJSON(got.Requests)) {
				for i := 0; i < len(want.Requests) || i < len(got.Requests); i++ {
					var w, g any
					if i < len(want.Requests) {
						w = asJSON(want.Requests[i])
					}
					if i < len(got.Requests) {
						g = asJSON(got.Requests[i])
					}
					if !reflect.DeepEqual(w, g) {
						wj, _ := json.Marshal(w)
						gj, _ := json.Marshal(g)
						at := 0
						for at < len(wj) && at < len(gj) && wj[at] == gj[at] {
							at++
						}
						from := max(0, at-300)
						t.Errorf("request %d differs at byte %d\nwant …%.700s\ngot  …%.700s", i, at, wj[from:], gj[from:])
						break
					}
				}
			}
			if want.GroupsJSON != got.GroupsJSON {
				t.Errorf("groups.json differs:\n%s", diffLines(strings.Split(want.GroupsJSON, "\n"), strings.Split(got.GroupsJSON, "\n")))
			}
			wantDB, gotDB := asJSON(want.DB).(map[string]any), asJSON(got.DB).(map[string]any)
			var tables []string
			for k := range wantDB {
				tables = append(tables, k)
			}
			for k := range gotDB {
				if _, ok := wantDB[k]; !ok {
					tables = append(tables, k)
				}
			}
			sort.Strings(tables)
			for _, table := range tables {
				if !reflect.DeepEqual(wantDB[table], gotDB[table]) {
					wj, _ := json.Marshal(wantDB[table])
					gj, _ := json.Marshal(gotDB[table])
					t.Errorf("table %s differs\nwant %.1200s\ngot  %.1200s", table, wj, gj)
				}
			}
		})
	}
}

func pyjsonLoadsOrdered(raw []byte) (string, error) {
	v, err := pyjson.Loads(raw)
	if err != nil {
		return "", err
	}
	return pyjson.Dumps(v, pyjson.Options{Indent: 2})
}
