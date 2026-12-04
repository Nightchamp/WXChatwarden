// Runtime: group entries - startup, sync, pending groups, auto-registration and history backfill (runtime.py).
package cw

import (
	"fmt"
	"strings"

	"wxchatwarden/bot/internal/store"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pystr"
)

func (r *Runtime) v317BackfillRawWechatHistory() error {
	if v317RawWechatBackfillDone() {
		return nil
	}
	snap, err := r.db.Snapshot(false, nil, false, false)
	if err != nil {
		return err
	}
	stats := map[string]BackfillStats{}
	var order []string
	for _, cfg := range r.groups {
		resolved, err := r.db.ResolveGroup(cfg, snap)
		if err != nil {
			if !isRuntimeErr(err) || cfg["pending"] != true {
				return err
			}
			pyrt.Log(fmt.Sprintf("[v3.38-pending-group] group=%s raw_backfill=skipped state=waiting reason=%s", pyrt.Repr(pyrt.CfgString(cfg, "name")), pyrt.ErrName(err)))
			continue
		}
		chat := resolved.ChatName
		target, err := r.db.MaxLocalID(resolved, snap)
		if err != nil {
			return err
		}
		var cursor int64
		var events []*store.Event
		for cursor < target {
			batch, err := r.db.EventsAfter(resolved, cursor, snap, 500)
			if err != nil {
				return err
			}
			if len(batch) == 0 {
				return pyrt.NewErr("RuntimeError", "v3.17 raw history backfill stalled for %s at local_id=%d target=%d", pyrt.Repr(chat), cursor, target)
			}
			events = append(events, batch...)
			next := int64(0)
			for _, ev := range batch {
				next = max(next, ev.LocalID)
			}
			if next <= cursor {
				return pyrt.NewErr("RuntimeError", "v3.17 raw history backfill made no progress for %s at local_id=%d", pyrt.Repr(chat), cursor)
			}
			cursor = next
		}
		st, err := v317ReplaceGroupMemoryFromEvents(chat, events)
		if err != nil {
			return err
		}
		if _, seen := stats[chat]; !seen {
			order = append(order, chat)
		}
		stats[chat] = st
		pyrt.Log(fmt.Sprintf("[v3.17-user-memory] raw_backfill_group=yes group=%s scanned=%d remembered=%d users=%d max_local_id=%d",
			pyrt.Repr(chat), st.Scanned, st.Remembered, st.Users, target))
	}
	if err := v317FinishRawWechatBackfill(stats); err != nil {
		return err
	}
	var scanned, remembered, users int
	for _, st := range stats {
		scanned += st.Scanned
		remembered += st.Remembered
		users += st.Users
	}
	pyrt.Log(fmt.Sprintf("[v3.17-user-memory] raw_backfill_v2=yes groups=%d scanned=%d remembered=%d users_sum=%d source=raw-wechat-msg-tables",
		len(stats), scanned, remembered, users))
	return nil
}

func (r *Runtime) autoRegisterGroups(snap *store.Snapshot, reason string) (int, error) {
	joined, err := r.db.CurrentJoinedChatrooms(snap.Names)
	if err != nil {
		return 0, err
	}
	configured := map[string]pyrt.GroupCfg{}
	for _, cfg := range r.groups {
		if u := pystr.Strip(pyrt.CfgString(cfg, "chat_username")); u != "" {
			configured[u] = cfg
		}
	}
	initialized, err := r.state.AutoGroupRegistryInitialized()
	if err != nil {
		return 0, err
	}
	if !initialized {
		baseline := map[string]string{}
		for k, v := range joined {
			baseline[k] = v
		}
		for u, cfg := range configured {
			if _, ok := baseline[u]; !ok {
				baseline[u] = pystr.Strip(pyrt.CfgString(cfg, "name"))
			}
		}
		if _, err := r.state.RememberChatrooms(baseline); err != nil {
			return 0, err
		}
		if err := r.state.MarkAutoGroupRegistryInitialized(); err != nil {
			return 0, err
		}
		pyrt.Log(fmt.Sprintf("[v3.127-auto-group-register] state=baseline reason=%s joined=%d configured=%d remembered=%d auto_registered=0",
			reason, len(joined), len(configured), len(baseline)))
		return 0, nil
	}
	seen, err := r.state.SeenChatrooms()
	if err != nil {
		return 0, err
	}
	configuredSeen := map[string]string{}
	for u, cfg := range configured {
		if _, ok := seen[u]; !ok {
			configuredSeen[u] = pystr.Strip(pyrt.CfgString(cfg, "name"))
		}
	}
	if len(configuredSeen) > 0 {
		if _, err := r.state.RememberChatrooms(configuredSeen); err != nil {
			return 0, err
		}
		for k, v := range configuredSeen {
			seen[k] = v
		}
	}
	created := 0
	for _, u := range pyrt.SortedKeys(joined) {
		if _, ok := seen[u]; ok {
			continue
		}
		if _, ok := configured[u]; ok {
			continue
		}
		display := pystr.Strip(joined[u])
		if display == "" {
			pyrt.Log(fmt.Sprintf("[v3.127-auto-group-register] chatroom=%s state=waiting-title reason=%s", pyrt.Repr(u), reason))
			continue
		}
		res, err := autoRegisterGroupConfig(u, display)
		if err != nil {
			pyrt.Log(fmt.Sprintf("[v3.127-auto-group-register] chatroom=%s title=%s state=register-error reason=%s error=%s: %s",
				pyrt.Repr(u), pyrt.Repr(display), reason, pyrt.ErrName(err), err.Error()))
			continue
		}
		if _, err := r.state.RememberChatrooms(map[string]string{u: display}); err != nil {
			return created, err
		}
		seen[u] = display
		if res.Created {
			created++
			pyrt.Log(fmt.Sprintf("[v3.127-auto-group-register] chatroom=%s title=%s logical_name=%s state=registered reason=%s pending=yes",
				pyrt.Repr(u), pyrt.Repr(display), pyrt.Repr(pyrt.CfgString(res.Group, "name")), reason))
		} else {
			pyrt.Log(fmt.Sprintf("[v3.127-auto-group-register] chatroom=%s title=%s state=already-configured", pyrt.Repr(u), pyrt.Repr(display)))
		}
	}
	return created, nil
}

func (r *Runtime) backfillGroupHistory(e *groupEntry, resolved *store.ResolvedGroup, snap *store.Snapshot, target int64) error {
	start := e.cursor
	var res BackfillResult
	if target <= start {
		return nil
	}
	cursor := start
	for cursor < target {
		batch, err := r.db.EventsAfter(resolved, cursor, snap, 500)
		if err != nil {
			return err
		}
		var eligible []*store.Event
		for _, ev := range batch {
			if cursor < ev.LocalID && ev.LocalID <= target {
				eligible = append(eligible, ev)
			}
		}
		if len(eligible) == 0 {
			return pyrt.NewErr("RuntimeError", "history-only backfill made no progress for %s at local_id=%d target=%d", pyrt.Repr(resolved.ChatName), cursor, target)
		}
		st, err := backfillGroupHistoryEvents(resolved.ChatName, resolved.ChatUsername, eligible)
		if err != nil {
			return err
		}
		res.Scanned += st.Scanned
		res.Inserted += st.Inserted
		res.Duplicates += st.Duplicates
		res.BotSkipped += st.BotSkipped
		next := int64(0)
		for _, ev := range eligible {
			next = max(next, ev.LocalID)
		}
		if next <= cursor {
			return pyrt.NewErr("RuntimeError", "history-only backfill cursor did not advance for %s at local_id=%d", pyrt.Repr(resolved.ChatName), cursor)
		}
		cursor = next
	}
	pyrt.Log(fmt.Sprintf("[v3.95-history-only-backfill] group=%s from=%d to=%d scanned=%d inserted=%d duplicates=%d bot_skipped=%d "+
		"route=no replay=no vision=no reach=no imagegen=no proactive=no",
		pyrt.Repr(resolved.ChatName), start, target, res.Scanned, res.Inserted, res.Duplicates, res.BotSkipped))
	return nil
}

func (r *Runtime) filterHistoryOnlyEvents(resolved *store.ResolvedGroup, events []*store.Event) ([]*store.Event, error) {
	if len(events) == 0 {
		return events, nil
	}
	ids := make([]int64, len(events))
	for i, ev := range events {
		ids[i] = ev.LocalID
	}
	seen, err := historyBackfillSeenLocalIDs(resolved.ChatUsername, ids)
	if err != nil {
		return nil, err
	}
	if len(seen) == 0 {
		return events, nil
	}
	var filtered []*store.Event
	for _, ev := range events {
		if !seen[ev.LocalID] {
			filtered = append(filtered, ev)
		}
	}
	pyrt.Log(fmt.Sprintf("[v3.95-history-only-backfill] group=%s live_dispatch_suppressed=%d reason=already-history-only",
		pyrt.Repr(resolved.ChatName), len(events)-len(filtered)))
	return filtered, nil
}

type entryOpts struct {
	includeLatest  bool
	cursorOverride *int64
	skipCheckpoint bool
	skipReady      bool
}

func (r *Runtime) newEntry(cfg pyrt.GroupCfg, snap *store.Snapshot, reason string, opt entryOpts) (*groupEntry, error) {
	resolved, err := r.db.ResolveGroup(cfg, snap)
	if err != nil {
		return nil, err
	}
	maxID, err := r.db.MaxLocalID(resolved, snap)
	if err != nil {
		return nil, err
	}
	cursor := maxID
	if opt.cursorOverride != nil {
		cursor = *opt.cursorOverride
	} else if opt.includeLatest && maxID > 0 {
		cursor = max(0, maxID-1)
	}
	worker := NewGroupWorker(resolved, r.images, nil, r.selfWxid(), r.ownerWxidOr())
	title := resolved.ChatName
	if v, ok := snap.Names[resolved.ChatUsername]; ok {
		title = v
	}
	updateGroupUITitle(resolved.ChatName, pystr.Strip(pyrt.OrStr(title, resolved.ChatName)))
	if !opt.skipCheckpoint {
		if err := r.state.SetCheckpoint(resolved.ChatName, resolved.ChatUsername, resolved.TableName, cursor); err != nil {
			return nil, err
		}
	}
	if !opt.skipReady {
		pyrt.Log(fmt.Sprintf("group=%s ready reason=%s; chatroom=%s; table=%s; checkpoint_local_id=%d",
			pyrt.Repr(resolved.ChatName), reason, pyrt.Repr(resolved.ChatUsername), pyrt.Repr(resolved.TableName), cursor))
	}
	return &groupEntry{resolved: resolved, cursor: cursor, worker: worker}, nil
}

func (r *Runtime) startupEntry(cfg pyrt.GroupCfg, snap *store.Snapshot) (*groupEntry, error) {
	chat := pyrt.CfgString(cfg, "name")
	if groupMuted(chat) {
		e, err := r.newEntry(cfg, snap, "startup-muted-baseline", entryOpts{})
		if err != nil {
			return nil, err
		}
		e.muted = true
		return e, nil
	}
	cp, err := r.state.GetCheckpoint(chat)
	if err != nil {
		return nil, err
	}
	if cp == nil {
		return r.newEntry(cfg, snap, "startup-baseline", entryOpts{includeLatest: cfg["pending"] == true})
	}
	resolved, err := r.db.ResolveGroup(cfg, snap)
	if err != nil {
		return nil, err
	}
	same := cp.ChatUsername == resolved.ChatUsername && cp.TableName == resolved.TableName
	target, err := r.db.MaxLocalID(resolved, snap)
	if err != nil {
		return nil, err
	}
	previous := cp.LastLocalID
	if !same || previous < 0 || previous > target {
		why := "checkpoint-ahead"
		if !same {
			why = "identity-change"
		}
		pyrt.Log(fmt.Sprintf("[v3.139-cold-start-backfill] group=%s recovered=no reason=%s checkpoint=%d target=%d", pyrt.Repr(chat), why, previous, target))
		return r.newEntry(cfg, snap, "startup-baseline", entryOpts{})
	}
	e, err := r.newEntry(cfg, snap, "startup-recovery", entryOpts{cursorOverride: &previous, skipCheckpoint: true, skipReady: true})
	if err != nil {
		return nil, err
	}
	if target > previous {
		if err := r.backfillGroupHistory(e, resolved, snap, target); err != nil {
			e.worker.Stop()
			return nil, err
		}
	}
	e.cursor = target
	e.resolved = resolved
	if err := r.state.SetCheckpoint(chat, resolved.ChatUsername, resolved.TableName, target); err != nil {
		return nil, err
	}
	pyrt.Log(fmt.Sprintf("[v3.139-cold-start-backfill] group=%s recovered=yes from=%d to=%d route=no replay=no", pyrt.Repr(chat), previous, target))
	pyrt.Log(fmt.Sprintf("group=%s ready reason=startup-recovered; chatroom=%s; table=%s; checkpoint_local_id=%d",
		pyrt.Repr(chat), pyrt.Repr(resolved.ChatUsername), pyrt.Repr(resolved.TableName), target))
	return e, nil
}

func (r *Runtime) logStartupReadiness() {
	ready := 0
	for _, cfg := range r.groups {
		chat := pyrt.CfgString(cfg, "name")
		e := r.entry(chat)
		if e == nil {
			status := "missing"
			if r.waitingPending[chat] {
				status = "waiting-pending"
			}
			pyrt.Log(fmt.Sprintf("[v3.139-startup-ready] group=%s status=%s", pyrt.Repr(chat), status))
			continue
		}
		ready++
		pyrt.Log(fmt.Sprintf("[v3.139-startup-ready] group=%s status=ready chatroom=%s table=%s checkpoint_local_id=%d",
			pyrt.Repr(chat), pyrt.Repr(e.resolved.ChatUsername), pyrt.Repr(e.resolved.TableName), e.cursor))
	}
	pyrt.Log(fmt.Sprintf("[v3.139-startup-ready] summary ready=%d configured=%d waiting_pending=%d complete=%s",
		ready, len(r.groups), len(r.waitingPending), pyrt.YesNo(ready == len(r.groups))))
}

// syncGroups is Runtime.sync_groups.
func (r *Runtime) syncGroups(snap *store.Snapshot, reason string, rebaseline bool) error {
	wanted := map[string]pyrt.GroupCfg{}
	var wantedOrder []string
	for _, cfg := range r.groups {
		name := pyrt.CfgString(cfg, "name")
		if _, ok := wanted[name]; !ok {
			wantedOrder = append(wantedOrder, name)
		}
		wanted[name] = cfg
	}
	for name := range r.waitingPending {
		if _, ok := wanted[name]; !ok {
			delete(r.waitingPending, name)
		}
	}
	for _, name := range r.entryNames() {
		if _, ok := wanted[name]; ok {
			continue
		}
		e := r.popEntry(name)
		e.worker.Stop()
		clearGroupUITitle(name)
		if err := r.state.DeleteGroup(name); err != nil {
			return err
		}
		pyrt.Log(fmt.Sprintf("group=%s removed from v3 runtime", pyrt.Repr(name)))
	}
	for _, name := range wantedOrder {
		cfg := wanted[name]
		e := r.entry(name)
		if e == nil {
			if cfg["pending"] == true {
				if _, err := r.db.ResolveGroup(cfg, snap); err != nil {
					if !isRuntimeErr(err) {
						return err
					}
					r.waitingPending[name] = true
					pyrt.Log(fmt.Sprintf("[v3.38-pending-group] group=%s state=waiting runtime_healthy=yes reason=%s", pyrt.Repr(name), pyrt.ErrName(err)))
					continue
				}
			}
			var ne *groupEntry
			var err error
			if reason == "startup-baseline" {
				ne, err = r.startupEntry(cfg, snap)
			} else {
				cp, cerr := r.state.GetCheckpoint(name)
				if cerr != nil {
					return cerr
				}
				ne, err = r.newEntry(cfg, snap, reason, entryOpts{includeLatest: cfg["pending"] == true && cp == nil})
			}
			if err != nil {
				return err
			}
			r.setEntry(name, ne)
			delete(r.waitingPending, name)
			continue
		}
		resolved, err := r.db.ResolveGroup(cfg, snap)
		if err != nil {
			return err
		}
		if resolved.ChatUsername != e.resolved.ChatUsername || resolved.TableName != e.resolved.TableName {
			e.worker.Stop()
			ne, err := r.newEntry(cfg, snap, "identity-change", entryOpts{})
			if err != nil {
				return err
			}
			r.setEntry(name, ne)
			continue
		}
		e.resolved = resolved
		e.worker.Update(resolved, nil)
		if rebaseline {
			cursor, err := r.db.MaxLocalID(resolved, snap)
			if err != nil {
				return err
			}
			if err := r.backfillGroupHistory(e, resolved, snap, cursor); err != nil {
				return err
			}
			e.cursor = cursor
			if err := r.state.SetCheckpoint(name, resolved.ChatUsername, resolved.TableName, cursor); err != nil {
				return err
			}
			pyrt.Log(fmt.Sprintf("group=%s re-baselined safely; checkpoint_local_id=%d", pyrt.Repr(name), cursor))
		}
	}
	return nil
}

func tableMissing(err error) bool {
	t := err.Error()
	return strings.Contains(t, "message table ") && strings.Contains(t, "not found in keyed shards")
}

// syncPendingGroups is Runtime.sync_pending_groups.
func (r *Runtime) syncPendingGroups(snap *store.Snapshot, reason string) (int, error) {
	if len(r.waitingPending) == 0 {
		return 0, nil
	}
	pendingByName := map[string]pyrt.GroupCfg{}
	for _, cfg := range r.groups {
		if cfg["pending"] == true {
			pendingByName[pyrt.CfgString(cfg, "name")] = cfg
		}
	}
	activated := 0
	for _, name := range pyrt.SortedKeys(r.waitingPending) {
		cfg, ok := pendingByName[name]
		if !ok || r.entry(name) != nil {
			delete(r.waitingPending, name)
			continue
		}
		candidate := snap
		if _, err := r.db.ResolveGroup(cfg, candidate); err != nil {
			if !isRuntimeErr(err) {
				return activated, err
			}
			t := pyrt.Monotonic()
			if tableMissing(err) {
				if t < r.tableRefreshAfter[name] {
					continue
				}
				r.tableRefreshAfter[name] = t + 5.0
				candidate, err = r.db.Snapshot(false, nil, false, true)
				if err != nil {
					return activated, err
				}
				if _, err := r.db.ResolveGroup(cfg, candidate); err != nil {
					if !isRuntimeErr(err) {
						return activated, err
					}
					continue
				}
			} else {
				if t < r.nameRefreshAfter[name] {
					continue
				}
				interval, ok := r.nameRefreshInterval[name]
				if !ok {
					interval = 5.0
				}
				r.nameRefreshAfter[name] = t + interval
				r.nameRefreshInterval[name] = pyrt.MinF(60.0, pyrt.MaxF(5.0, interval*2.0))
				candidate, err = r.db.Snapshot(true, nil, false, false)
				if err != nil {
					return activated, err
				}
				if _, rerr := r.db.ResolveGroup(cfg, candidate); rerr != nil {
					if !isRuntimeErr(rerr) {
						return activated, rerr
					}
					if !tableMissing(rerr) || t < r.tableRefreshAfter[name] {
						continue
					}
					r.tableRefreshAfter[name] = t + 5.0
					candidate, err = r.db.Snapshot(true, nil, false, true)
					if err != nil {
						return activated, err
					}
					if _, err := r.db.ResolveGroup(cfg, candidate); err != nil {
						if !isRuntimeErr(err) {
							return activated, err
						}
						continue
					}
				}
			}
		}
		e, err := r.newEntry(cfg, candidate, reason, entryOpts{includeLatest: true})
		if err != nil {
			return activated, err
		}
		r.setEntry(name, e)
		delete(r.waitingPending, name)
		delete(r.tableRefreshAfter, name)
		delete(r.nameRefreshAfter, name)
		delete(r.nameRefreshInterval, name)
		activated++
		pyrt.Log(fmt.Sprintf("[v3.38-pending-group] group=%s state=bound chatroom=%s checkpoint_local_id=%d latest_message_replay=yes older_history_replay=no",
			pyrt.Repr(name), pyrt.Repr(e.resolved.ChatUsername), e.cursor))
	}
	return activated, nil
}
