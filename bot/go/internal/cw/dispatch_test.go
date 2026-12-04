package cw

import (
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestReplyDispatcherSenderIsolation(t *testing.T) {
	d, err := NewReplyDispatcher("t", 8, map[string]int{"text": 2, "vision": 1}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Stop()
	var mu sync.Mutex
	active := map[string]int{}
	var maxSame int32
	var done sync.WaitGroup
	block := make(chan struct{})
	job := func(sender string, lane string) *ReplyJob {
		done.Add(1)
		return &ReplyJob{Lane: lane, SenderKey: sender, Run: func(isCurrent func() bool) {
			mu.Lock()
			active[sender]++
			if active[sender] > 1 {
				atomic.StoreInt32(&maxSame, 1)
			}
			mu.Unlock()
			<-block
			mu.Lock()
			active[sender]--
			mu.Unlock()
		}, Cleanup: func() { done.Done() }}
	}
	for _, j := range []*ReplyJob{job("a", "text"), job("a", "vision"), job("b", "text"), job("c", "vision")} {
		if ok, err := d.Submit(j); !ok || err != nil {
			t.Fatalf("submit refused: %v %v", ok, err)
		}
	}
	time.Sleep(100 * time.Millisecond)
	close(block)
	done.Wait()
	if maxSame != 0 {
		t.Fatal("one sender ran two jobs at once")
	}
}

func TestReplyDispatcherBoundsAndStop(t *testing.T) {
	d, _ := NewReplyDispatcher("t", 2, map[string]int{"text": 1}, nil, nil)
	block := make(chan struct{})
	var cleaned int32
	mk := func(s string) *ReplyJob {
		return &ReplyJob{Lane: "text", SenderKey: s, Run: func(func() bool) { <-block },
			Cleanup: func() { atomic.AddInt32(&cleaned, 1) }}
	}
	ok1, _ := d.Submit(mk("a"))
	ok2, _ := d.Submit(mk("b"))
	ok3, _ := d.Submit(mk("c"))
	if !ok1 || !ok2 || ok3 {
		t.Fatalf("bounds: %v %v %v", ok1, ok2, ok3)
	}
	if _, err := d.Submit(&ReplyJob{Lane: "x", SenderKey: "a"}); err == nil {
		t.Fatal("unknown lane accepted")
	}
	time.Sleep(50 * time.Millisecond)
	d.Stop()
	close(block)
	time.Sleep(50 * time.Millisecond)
	if atomic.LoadInt32(&cleaned) != 2 {
		t.Fatalf("cleanup count %d", cleaned)
	}
	if ok, _ := d.Submit(mk("d")); ok {
		t.Fatal("submit after stop accepted")
	}
}

func TestStateStore(t *testing.T) {
	s, err := NewStateStore(filepath.Join(t.TempDir(), "s.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if n, _ := s.RememberChatrooms(map[string]string{" 20000000001@chatroom ": " 测试群 ", "": "x"}); n != 1 {
		t.Fatalf("remember n=%d", n)
	}
	seen, _ := s.SeenChatrooms()
	if seen["20000000001@chatroom"] != "测试群" {
		t.Fatalf("seen=%v", seen)
	}
	if ok, _ := s.AutoGroupRegistryInitialized(); ok {
		t.Fatal("initialized too early")
	}
	s.MarkAutoGroupRegistryInitialized()
	if ok, _ := s.AutoGroupRegistryInitialized(); !ok {
		t.Fatal("not initialized")
	}
	s.SetCheckpoint("测试群", "20000000001@chatroom", "Msg_x", 41)
	s.SetCheckpoint("测试群", "20000000001@chatroom", "Msg_x", 42)
	c, _ := s.GetCheckpoint("测试群")
	if c == nil || c.LastLocalID != 42 {
		t.Fatalf("checkpoint=%v", c)
	}
	s.DeleteGroup("测试群")
	if c, _ := s.GetCheckpoint("测试群"); c != nil {
		t.Fatal("not deleted")
	}
}
