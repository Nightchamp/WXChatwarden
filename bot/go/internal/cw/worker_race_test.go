package cw

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"wxchatwarden/bot/internal/store"

	"wxchatwarden/bot/internal/pyrt"
)

// TestPersonalityPersistRace changes the personality while other goroutines
// read the group config the way the worker, the follow-up gate and the
// runtime do. Run with -race: writing into the shared map used to race.
func TestPersonalityPersistRace(t *testing.T) {
	dir := t.TempDir()
	oldGroups, oldDB := GROUPS_FILE, DB_FILE
	defer func() { GROUPS_FILE, DB_FILE = oldGroups, oldDB; resetStateDB() }()
	resetScenarioState(dir)
	groups := `{"version": 1, "groups": [{"name": "测试群A", "enabled": true, "chat_username": "20000000001@chatroom", "personality": "原人格"}]}`
	if err := os.WriteFile(filepath.Join(dir, "groups.json"), []byte(groups), 0o644); err != nil {
		t.Fatal(err)
	}
	oldLoops := startWorkerLoops
	startWorkerLoops = false
	defer func() { startWorkerLoops = oldLoops }()
	cfg := pyrt.GroupCfg{"name": "测试群A", "enabled": true, "chat_username": "20000000001@chatroom", "personality": "原人格"}
	resolved := &store.ResolvedGroup{ChatName: "测试群A", ChatUsername: "20000000001@chatroom", TableName: "Msg_demo", GroupCfg: cfg}
	w := NewGroupWorker(resolved, nil, nil, "wxid_demo_bot", "wxid_demo_owner")
	defer w.setStopped()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				_ = w.cfg()["muted"]
				_ = pyrt.CopyMap(w.cfg())
				_ = resolved.GroupCfg["personality"] // the runtime's copy
			}
		}()
	}
	for i := 0; i < 20; i++ {
		value := "新人格"
		if _, err := w.v3109PersistPersonality(&value, false); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
	if got := pyrt.CfgString(w.cfg(), "personality"); got != "新人格" {
		t.Fatalf("personality = %q", got)
	}
	if got := pyrt.CfgString(w.cfg(), "default_personality"); got != "原人格" {
		t.Fatalf("default_personality = %q", got)
	}
}
