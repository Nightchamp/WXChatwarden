// Runtime: private chat polling and baselines (runtime.py).
package cw

import (
	"fmt"
	"strings"

	"wxchatwarden/bot/internal/store"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pystr"
)

func (r *Runtime) baselinePrivate(snap *store.Snapshot, reason string) error {
	if !r.privateEnabled {
		return nil
	}
	sessions, err := r.db.V310PrivateSessions(snap)
	if err != nil {
		return err
	}
	catchErr(func() error { notePrivateSessions(sessions); return nil })
	r.privateState = map[string]privateMark{}
	for u, item := range sessions {
		r.privateState[u] = privateMark{item.Signature, item.LastTimestamp}
	}
	r.privateEmptyEdges = map[string]privateEdge{}
	pyrt.Log(fmt.Sprintf("[v3.10-private] baseline reason=%s sessions=%d replay=no", reason, len(r.privateState)))
	return nil
}

func (r *Runtime) privateWorkerFor(resolved *store.ResolvedPrivate) *PrivateWorker {
	w := r.privateWorkers[resolved.ChatUsername]
	if w == nil {
		w = NewPrivateWorker(resolved, r.images, nil, r.selfWxid())
		w.GroupWorkerLookup = r.groupWorker
		r.privateWorkers[resolved.ChatUsername] = w
	} else if err := w.Update(resolved, nil); err != nil {
		panic(err)
	}
	return w
}

// pollPrivate is _v310_poll_private.
func (r *Runtime) pollPrivate(snap *store.Snapshot) (int, error) {
	if !r.privateEnabled {
		return 0, nil
	}
	t := pyrt.Monotonic()
	if t-r.privateLastPoll < r.privatePollSeconds {
		return 0, nil
	}
	r.privateLastPoll = t
	sessions, err := r.db.V310PrivateSessions(snap)
	if err != nil {
		return 0, err
	}
	catchErr(func() error { notePrivateSessions(sessions); return nil })
	total := 0
	wallNow := pyrt.Now()
	refreshed := false
	for _, username := range pyrt.SortedKeys(sessions) {
		item := sessions[username]
		previous, hasPrev := r.privateState[username]
		var previousTimestamp int64
		sameSecond := false
		if !hasPrev {
			if wallNow-float64(item.LastTimestamp) > 30.0 {
				r.privateState[username] = privateMark{item.Signature, item.LastTimestamp}
				delete(r.privateEmptyEdges, username)
				continue
			}
			previousTimestamp = item.LastTimestamp - 1
		} else {
			if item.Signature == previous.signature {
				continue
			}
			previousTimestamp = previous.lastTimestamp
			sameSecond = item.LastTimestamp == previousTimestamp
		}
		if r.db.DirectQueryEnabled() && !refreshed {
			s, err := r.db.Snapshot(false, nil, false, true)
			if err != nil {
				return total, err
			}
			snap = s
			refreshed = true
		}
		var resolved *store.ResolvedPrivate
		var events []*store.Event
		err := catchErr(func() error {
			var err error
			resolved, err = r.db.V310ResolvePrivate(username, snap)
			if err != nil {
				return err
			}
			if sameSecond {
				events, err = r.db.V310PrivateLatestAt(resolved, item.LastTimestamp, snap)
			} else {
				events, err = r.db.V310PrivateEventsSince(resolved, previousTimestamp, snap, 100)
			}
			return err
		})
		if err != nil {
			pyrt.Log(fmt.Sprintf("[v3.10-private] peer=%s read_error=%s: %s", pyrt.Repr(username), pyrt.ErrName(err), err.Error()))
			r.privateState[username] = privateMark{item.Signature, item.LastTimestamp}
			delete(r.privateEmptyEdges, username)
			continue
		}
		edgeTS := item.LastTimestamp
		visible := false
		for _, ev := range events {
			if ev.Timestamp >= edgeTS {
				visible = true
				break
			}
		}
		if !visible {
			firstSeen, attempts := t, 1
			if edge, ok := r.privateEmptyEdges[username]; ok && edge.signature == item.Signature {
				firstSeen = edge.firstSeen
				if firstSeen == 0 {
					firstSeen = t
				}
				attempts = edge.attempts + 1
			}
			age := pyrt.MaxF(0, t-firstSeen)
			if age < r.privateEdgeGrace {
				r.privateEmptyEdges[username] = privateEdge{item.Signature, firstSeen, attempts}
				if attempts == 1 {
					pyrt.Log(fmt.Sprintf("[v3.59-private-edge] peer=%s session_changed=yes message_edge=not-visible checkpoint=deferred", pyrt.Repr(username)))
				}
				continue
			}
			r.privateState[username] = privateMark{item.Signature, item.LastTimestamp}
			delete(r.privateEmptyEdges, username)
			pyrt.Log(fmt.Sprintf("[v3.59-private-edge] peer=%s session_changed=yes message_edge=not-visible checkpoint=baselined age=%.2fs", pyrt.Repr(username), age))
			continue
		}
		delete(r.privateEmptyEdges, username)
		r.privateState[username] = privateMark{item.Signature, item.LastTimestamp}
		if !resolved.SendSafe {
			pyrt.Log(fmt.Sprintf("[v3.10-private] peer=%s chat=%s reply_suppressed=yes reason=%s", pyrt.Repr(username), pyrt.Repr(resolved.ChatName), resolved.SendSafeReason))
			continue
		}
		var incoming []*store.Event
		for _, ev := range events {
			if ev.SenderUsername != username {
				continue
			}
			text := pystr.Strip(ev.Text)
			raw := ev.RawContent
			isQuote := strings.Contains(raw, "<refermsg>") && strings.Contains(raw, "<svrid>")
			isText := ev.LocalType == 1 && text != ""
			if !(isText || ev.IsImage || isQuote || ev.LocalType == 47) {
				continue
			}
			incoming = append(incoming, ev)
		}
		if len(incoming) == 0 {
			continue
		}
		w := r.privateWorkerFor(resolved)
		for _, ev := range incoming {
			w.Put(ev)
			total++
		}
		pyrt.Log(fmt.Sprintf("[v3.10-private] chat=%s peer=%s new_incoming=%d worker_q=%d", pyrt.Repr(resolved.ChatName), pyrt.Repr(username), len(incoming), w.q.Len()))
	}
	return total, nil
}
