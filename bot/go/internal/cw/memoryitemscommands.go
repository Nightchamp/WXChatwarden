// Memory items (v3.214): what a member can ask about their own memory.
//
// Any member, in a group, with an explicit @ to the bot:
//   - "忘掉我…" / "别记我…" forgets the items about themself that match the
//     words, removes matching raw notes, and keeps the words so the same fact
//     is not learned again;
//   - "别记我" / "忘掉关于我的一切" stops remembering them: their items,
//     document and raw notes are deleted and nothing new is recorded;
//   - "可以记我了" undoes that.
//
// A command only ever touches the sender's own wxid. Owner-pinned facts are
// the owner's and stay. Forgotten items are deleted, not archived, and the
// journal keeps no text for them.
package cw

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"wxchatwarden/bot/internal/store"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pyre"
	"wxchatwarden/bot/internal/pystr"
)

var (
	_V3214_OPTOUT_RE = pyre.MustCompile(`^(?:请|麻烦)?\s*(?:以后)?\s*(?:别|不要|不用)再?(?:记|记住)(?:关于)?我(?:的(?:事|东西|信息|画像))?(?:了|啦|吧)?[。.！!～~]*$` +
		`|^(?:请|麻烦)?\s*(?:忘掉|忘记|忘了|删掉|删除|清空)(?:关于)?我的(?:一切|所有(?:事|信息|记忆)?|画像|全部(?:记忆)?|记忆)(?:吧)?[。.！!～~]*$` +
		`|^忘了我吧[。.！!～~]*$`)
	_V3214_OPTIN_RE  = pyre.MustCompile(`^(?:请|麻烦)?\s*(?:可以|又可以|重新|恢复|继续)(?:开始)?(?:记|记住)我(?:了|吧|啦)?[。.！!～~]*$`)
	_V3214_FORGET_RE = pyre.MustCompile(`^(?:请|麻烦)?\s*(?:忘掉|忘记|忘了|别记|不要记|不用记)住?[，,：:\s]*(?P<body>我.{1,60})$`, pyre.S)
	// Words that say "about me" rather than what to forget.
	v3214ForgetFillerRe = pyre.MustCompile(`我(?:之前|以前|刚才|上次)?(?:说过?|提过?|讲过?)?的?|这件事|那件事|这条|那条|这个|那个|的事|事情|相关的?|关于|一下|吧|了`)
)

// v3214MemoryCommand classifies a member's text: "optout", "optin",
// "forget" (with the words to forget) or "".
func v3214MemoryCommand(text string) (string, string) {
	value := pystr.Strip(_V3172_LEAD_MENTIONS.SubN("", pystr.Strip(text), 1))
	switch {
	case _V3214_OPTOUT_RE.Match(value) != nil:
		return "optout", ""
	case _V3214_OPTIN_RE.Match(value) != nil:
		return "optin", ""
	}
	if m := _V3214_FORGET_RE.Match(value); m != nil {
		body := pystr.Strip(m.Named("body"))
		// "忘了我刚才说什么吗？" asks a question, and "忘掉我刚才说的，换成蓝色"
		// takes back a chat turn; neither is about stored memory.
		if v3214ForgetNotMemoryRe.Has(body) {
			return "", ""
		}
		return "forget", body
	}
	return "", ""
}

// Any edit wording anywhere in the body ("…换成红色", "改为", "重新来") marks a
// correction of a chat turn, whatever punctuation precedes it.
var v3214ForgetNotMemoryRe = pyre.MustCompile(`刚才|刚刚|上一句|这句|[？?吗呢]|换成|换为|换个|改成|改为|改一下|变成|重新|再来|再说一遍`)

// v3214CommandSender returns the sender a memory command may act for: only a
// plain-text, non-quoting message that structurally @-mentions this bot,
// from a sender proven by the database (never one parsed from content).
func v3214CommandSender(ev *store.Event, botWxid, text string) (string, bool) {
	if ev == nil || ev.LocalType != 1 || strings.Contains(text, "↳ 回复") || pystr.Strip(botWxid) == "" {
		return "", false
	}
	mentioned := false
	for _, w := range ev.MentionedWxids {
		if pystr.Strip(w) == pystr.Strip(botWxid) {
			mentioned = true
		}
	}
	trusted := pystr.Strip(ev.DBSenderWxid)
	if !mentioned || trusted == "" || trusted != pystr.Strip(ev.SenderUsername) {
		return "", false
	}
	return v317SenderWxid("dbwxid:" + trusted), true
}

func v3214ForgetTerms(body string) []string {
	return v3214Terms(v3214ForgetFillerRe.Sub(" ", body))
}

// v3214DeleteSubject removes all items of one subject (owner clear). It is a
// no-op when the tables were never created.
func v3214DeleteSubject(q dbq, scope, subject, reason string) error {
	if !v3214TablesExist(q) {
		return nil
	}
	res, err := q.Exec("DELETE FROM v3214_memory_items WHERE scope=? AND subject=?", scope, subject)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return v3214Journal(q, scope, subject, 0, "delete_all", reason, fmt.Sprintf("%d", n))
	}
	return nil
}

// v3214Forget deletes a member's items matching terms (shared items, and
// relation items of the group the request came from only, so a reply never
// shows another group's relation), the matching raw v3.17 notes, and every
// leftover copy: the journal text of those items and the stored document's
// earlier versions. It records the terms so the fact is not learned again,
// and returns the texts it removed.
func v3214ForgetLocked(wxid, chat string, terms []string) ([]string, error) {
	lock := mdSubjectLock("member", wxid)
	lock.Lock()
	defer lock.Unlock()
	need := v3214Need(terms)
	var removed []string
	if _, err := mdDB(); err != nil {
		return nil, err
	}
	mdDocLock.Lock()
	defer mdDocLock.Unlock()
	err := stateTx(func(tx dbq) error {
		if err := v3214EnsureSchema(tx); err != nil {
			return err
		}
		now := pyrt.Now()
		entry, err := func() (*MemoryDoc, error) {
			row := tx.QueryRow("SELECT doc, cursor_id, updated_at, attempted_at, fail_count FROM v3172_memory_doc WHERE scope='member' AND subject=?", wxid)
			d, err := scanMemoryDoc(row, nil)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, nil // no document yet
			}
			return d, err
		}()
		if err != nil {
			return err
		}
		// Seed first, so a fact that so far lives only in the v3.172
		// document can be forgotten too.
		if _, err := v3214SeedFromDoc(tx, "member", wxid, entry, now); err != nil {
			return err
		}
		items, err := v3214LoadItems(tx, "member", wxid)
		if err != nil {
			return err
		}
		for _, it := range items {
			if v3214Hits(terms, it.Text) < need || (!v3214SharedKind(it) && it.Chat != chat) {
				// An item that stays may still quote the forgotten message.
				if it.Quote != "" && v3214Hits(terms, it.Quote) >= need {
					if _, err := tx.Exec("UPDATE v3214_memory_items SET quote='' WHERE id=?", it.ID); err != nil {
						return err
					}
				}
				continue
			}
			if _, err := tx.Exec("DELETE FROM v3214_memory_items WHERE id=?", it.ID); err != nil {
				return err
			}
			if _, err := tx.Exec("UPDATE v3214_memory_journal SET detail='' WHERE scope='member' AND subject=? AND item_id=?", wxid, it.ID); err != nil {
				return err
			}
			if err := v3214Journal(tx, "member", wxid, it.ID, "forget", "member_request", ""); err != nil {
				return err
			}
			if it.Status == "active" {
				removed = append(removed, it.Text)
			}
		}
		if err := v3214ForgetGroupCopies(tx, wxid, terms, need); err != nil {
			return err
		}
		if err := v3214ForgetRaw(tx, wxid, terms, need); err != nil {
			return err
		}
		if err := v3214ScrubSnapshots(tx, wxid, terms, need); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO v3214_memory_suppress (scope, subject, terms, created_at) VALUES ('member', ?, ?, ?)",
			wxid, strings.Join(terms, " "), now); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM v3214_memory_suppress WHERE scope='member' AND subject=? AND id NOT IN "+
			"(SELECT id FROM v3214_memory_suppress WHERE scope='member' AND subject=? ORDER BY id DESC LIMIT ?)",
			wxid, wxid, v3214SuppressKeepMax); err != nil {
			return err
		}
		if entry == nil {
			return nil
		}
		active, err := v3214LoadItems(tx, "member", wxid, "active")
		if err != nil {
			return err
		}
		// Rewrite in place and drop the kept earlier versions, which may
		// still hold the forgotten text (mdStoreSuccessTx would keep them).
		_, err = tx.Exec("UPDATE v3172_memory_doc SET doc=?, history_json='[]', updated_at=? WHERE scope='member' AND subject=?",
			v3214RenderMember(active, "", now), now, wxid)
		return err
	})
	return removed, err
}

// v3214ForgetRaw drops matching v3.17 facts and recent lines of a member in
// every group.
func v3214ForgetRaw(tx dbq, wxid string, terms []string, need int) error {
	type row struct{ chat, recent, facts string }
	rows, err := tx.Query("SELECT chat, recent_json, facts_json FROM v317_user_memory WHERE sender_wxid=?", wxid)
	if err != nil {
		return err
	}
	var all []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.chat, &r.recent, &r.facts); err != nil {
			rows.Close()
			return err
		}
		all = append(all, r)
	}
	rows.Close()
	keep := func(list []string) []string {
		out := []string{}
		for _, s := range list {
			if v3214Hits(terms, s) < need {
				out = append(out, s)
			}
		}
		return out
	}
	for _, r := range all {
		if _, err := tx.Exec("UPDATE v317_user_memory SET recent_json=?, facts_json=? WHERE chat=? AND sender_wxid=?",
			dumpsList(keep(_v317_parse_list(r.recent))), dumpsList(keep(_v317_parse_list(r.facts))), r.chat, wxid); err != nil {
			return err
		}
	}
	return nil
}

// v3214SetOptout turns remembering a member off (on=true) or back on.
func v3214SetOptoutLocked(wxid string, on bool) error {
	lock := mdSubjectLock("member", wxid)
	lock.Lock()
	defer lock.Unlock()
	if _, err := mdDB(); err != nil {
		return err
	}
	mdDocLock.Lock()
	defer mdDocLock.Unlock()
	err := stateTx(func(tx dbq) error {
		if err := v3214EnsureSchema(tx); err != nil {
			return err
		}
		if !on {
			if _, err := tx.Exec("UPDATE v3214_memory_optout SET since=? WHERE wxid=?", pyrt.Now()+v3214OptinGrace, wxid); err != nil {
				return err
			}
			// Start learning after the newest stored message, so neither the
			// erased facts nor what was said while opted out come back.
			if _, err := tx.Exec("INSERT INTO v3172_memory_doc (scope, subject, doc, cursor_id, updated_at) "+
				"VALUES ('member', ?, '', (SELECT COALESCE(MAX(id), 0) FROM group_messages), ?) "+
				"ON CONFLICT(scope, subject) DO UPDATE SET doc='', history_json='[]', cursor_id=excluded.cursor_id, updated_at=excluded.updated_at",
				wxid, pyrt.Now()); err != nil {
				return err
			}
			return v3214Journal(tx, "member", wxid, 0, "optin", "member_request", "")
		}
		if _, err := tx.Exec("INSERT OR REPLACE INTO v3214_memory_optout (wxid, created_at, since) VALUES (?, ?, 0)", wxid, pyrt.Now()); err != nil {
			return err
		}
		// No text of the deleted items stays in the journal.
		if _, err := tx.Exec("UPDATE v3214_memory_journal SET detail='' WHERE scope='member' AND subject=?", wxid); err != nil {
			return err
		}
		if err := v3214DeleteSubject(tx, "member", wxid, "member_optout"); err != nil {
			return err
		}
		// Group items resting on the member's lines go as well, with the
		// documents they appear in.
		if err := v3214ForgetGroupCopies(tx, wxid, nil, 0); err != nil {
			return err
		}
		if err := v3214ScrubSnapshots(tx, wxid, nil, 0); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM v3172_memory_doc WHERE scope='member' AND subject=?", wxid); err != nil {
			return err
		}
		// Raw notes go too; owner-pinned facts are the owner's and stay.
		if _, err := tx.Exec("UPDATE v317_user_memory SET recent_json='[]', facts_json='[]' WHERE sender_wxid=?", wxid); err != nil {
			return err
		}
		return v3214Journal(tx, "member", wxid, 0, "optout", "member_request", "")
	})
	return err
}

// v3214HandleMemoryCommand runs a member's own memory command. Like a
// profile request it needs an explicit @ and runs on the text lane.
func (w *GroupWorker) v3214HandleMemoryCommand(ev *store.Event, explicit bool, text string) (bool, error) {
	if !explicit || !v3214Enabled() {
		return false, nil
	}
	action, body := v3214MemoryCommand(text)
	if action == "" {
		return false, nil
	}
	// A nickname-only address, a quote or an unproven sender is ordinary chat.
	wxid, ok := v3214CommandSender(ev, w.botWxid, text)
	if !ok {
		return false, nil
	}
	name := pyrt.Repr(w.chatName)
	sender := wxid
	localID := ev.LocalID
	memberHash := pyrt.Sha256hex(sender)[:10]
	logf := func(format string, args ...any) {
		pyrt.Log(fmt.Sprintf("[v3.214-memory-command] group=%s local_id=%d member_hash=%s action=%s ", name, localID, memberHash, action) +
			fmt.Sprintf(format, args...))
	}
	run := runJob(func(isCurrent func() bool) error {
		if wxid == "" {
			return w.sendFixed("暂时没法处理你的记忆")
		}
		switch action {
		case "optout":
			if err := v3214SetOptout(wxid, true); err != nil {
				logf("failed=yes error=%s", pyrt.ErrName(err))
				return w.sendFixed("没处理成功，稍后再试")
			}
			logf("changed=yes")
			return w.sendFixed("好，关于你的记忆已经清掉，以后也不再记你了。想恢复就说“可以记我了”")
		case "optin":
			if !v3214OptedOutRead(wxid) {
				logf("changed=no")
				return w.sendFixed("我本来就会记住你说过的事")
			}
			if err := v3214SetOptout(wxid, false); err != nil {
				logf("failed=yes error=%s", pyrt.ErrName(err))
				return w.sendFixed("没处理成功，稍后再试")
			}
			logf("changed=yes")
			return w.sendFixed("好，以后会重新记住你")
		}
		if _v317_is_sensitive_text(body) {
			// Never stored in the first place; keeping the words for the
			// forget list would store them now.
			logf("sensitive=yes")
			return w.sendFixed("这类敏感信息我本来就不会记录")
		}
		terms := v3214ForgetTerms(body)
		if len(terms) == 0 {
			logf("terms=0")
			return w.sendFixed("要我忘掉什么？说具体一点，比如“忘掉我喜欢猫”")
		}
		removed, err := v3214Forget(wxid, w.chatName, terms)
		if err != nil {
			logf("failed=yes error=%s", pyrt.ErrName(err))
			return w.sendFixed("没处理成功，稍后再试")
		}
		logf("terms=%d removed=%d", len(terms), len(removed))
		if len(removed) == 0 {
			return w.sendFixed("没找到相关的记忆。以后也不会再记这件事")
		}
		// The reply never repeats the text: it is saved to group history.
		return w.sendFixed(fmt.Sprintf("好，已忘掉 %d 条相关的记忆，以后也不会再记", len(removed)))
	})
	submitted, _ := w.replyDispatcher.Submit(&ReplyJob{Lane: "text", SenderKey: "__memory_command__:" + pyrt.OrStr(sender, "unknown"), LocalID: localID, Run: run})
	logf("detected=yes queued=%s", pyrt.YesNo(submitted))
	return true, nil
}

// v3214Forget is v3214ForgetLocked as a guarded state write.
func v3214Forget(wxid, chat string, terms []string) ([]string, error) {
	var removed []string
	err := v3214StateWrite(func() error {
		var err error
		removed, err = v3214ForgetLocked(wxid, chat, terms)
		return err
	})
	return removed, err
}

// v3214SetOptout is v3214SetOptoutLocked as a guarded state write.
func v3214SetOptout(wxid string, on bool) error {
	return v3214StateWrite(func() error { return v3214SetOptoutLocked(wxid, on) })
}

// v3214ForgetGroupCopies cleans group items that cite this member's own lines
// (any of them, not just the first): an item saying the forgotten thing is
// deleted, and its quote is blanked when that matches. With no terms (an
// opt-out) every group item resting on the member's lines is deleted. Each group touched
// gets its stored document re-rendered without kept earlier versions, so
// neither the prompt fallback nor a later legacy seed brings the fact back.
func v3214ForgetGroupCopies(tx dbq, wxid string, terms []string, need int) error {
	rows, err := tx.Query("SELECT id, subject, text, quote, senders FROM v3214_memory_items WHERE scope='group'")
	if err != nil {
		return err
	}
	type hit struct {
		id            int64
		subject       string
		delete, blank bool
	}
	var hits []hit
	for rows.Next() {
		var id int64
		var subject, text, quote, senders string
		if err := rows.Scan(&id, &subject, &text, &quote, &senders); err != nil {
			rows.Close()
			return err
		}
		if !slices.Contains(strings.Fields(senders), wxid) {
			continue // does not rest on this member's lines
		}
		h := hit{id: id, subject: subject}
		if terms == nil || v3214Hits(terms, text) >= need {
			h.delete = true
		} else if quote != "" && v3214Hits(terms, quote) >= need {
			h.blank = true
		}
		if h.delete || h.blank {
			hits = append(hits, h)
		}
	}
	rows.Close()
	groups := map[string]bool{}
	for _, h := range hits {
		groups[h.subject] = true
		if h.blank {
			if _, err := tx.Exec("UPDATE v3214_memory_items SET quote='' WHERE id=?", h.id); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.Exec("DELETE FROM v3214_memory_items WHERE id=?", h.id); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE v3214_memory_journal SET detail='' WHERE scope='group' AND item_id=?", h.id); err != nil {
			return err
		}
		if err := v3214Journal(tx, "group", h.subject, h.id, "forget", "member_request", ""); err != nil {
			return err
		}
	}
	now := pyrt.Now()
	for group := range groups {
		active, err := v3214LoadItems(tx, "group", group, "active")
		if err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE v3172_memory_doc SET doc=?, history_json='[]', updated_at=? WHERE scope='group' AND subject=?",
			v3214RenderGroup(active, now), now, group); err != nil {
			return err
		}
	}
	return nil
}

// v3214ScrubSnapshots removes a member's withdrawn lines from the stored
// v3.40 group snapshots: all their lines on opting out (terms nil), or the
// lines matching a forget request, in every group; see v3214ScrubSnapshot.
// Owner-set group settings are kept.
func v3214ScrubSnapshots(tx dbq, wxid string, terms []string, need int) error {
	rows, err := tx.Query("SELECT chat, memories_json FROM v340_group_memory")
	if err != nil {
		return err
	}
	type snap struct{ chat, raw string }
	var all []snap
	for rows.Next() {
		var chat, raw sql.NullString
		if err := rows.Scan(&chat, &raw); err != nil {
			rows.Close()
			return err
		}
		all = append(all, snap{chat.String, raw.String})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, s := range all {
		changed := false
		var kept []GroupMemory
		for _, m := range _v340_parse_memories(s.raw) {
			if m.Manual {
				kept = append(kept, m)
				continue
			}
			nm, keep, touched := v3214ScrubSnapshot(m, wxid, terms, need)
			changed = changed || touched
			if keep {
				kept = append(kept, nm)
			}
		}
		if !changed {
			continue
		}
		if _, err := tx.Exec("UPDATE v340_group_memory SET memories_json=?, updated_at=? WHERE chat=?",
			dumpsMemories(kept), pyrt.Now(), s.chat); err != nil {
			return err
		}
	}
	return nil
}

// v3214ScrubSnapshot applies one member's withdrawal to one stored snapshot.
// It removes only that member's lines (all of them on opting out, matching
// ones on forgetting) and never deletes or rewrites what anyone else said.
// The title is handled by who wrote it:
//   - recorded author (snapshots written since v3.214): the member's own
//     withdrawn title is replaced by the first remaining line; anyone
//     else's is left alone;
//   - unknown author (older snapshots): replaced only when one of the
//     member's lines is clearly its source and no remaining line is;
//     when that cannot be told, the title is only marked hidden, so no one
//     else's words are rewritten (the member's may then stay stored, never
//     shown).
//
// The snapshot goes when no line is left. Its id is recomputed from what is
// left, so a later identical snapshot is still recognised as a duplicate.
func v3214ScrubSnapshot(m GroupMemory, wxid string, terms []string, need int) (GroupMemory, bool, bool) {
	titleHit := terms == nil || v3214Hits(terms, m.Anchor) >= need
	var msgs []GroupMemoryMessage
	removed, mineStrict, mineMaybe, otherStrict := false, false, false, false
	for _, x := range m.Messages {
		mine := _v317_sender_wxid(x.Sender) == wxid
		if mine {
			mineStrict = mineStrict || v340TitleLine(m.Anchor, x.Text)
			mineMaybe = mineMaybe || v340MaybeTitleLine(m.Anchor, x.Text)
			if terms == nil || v3214Hits(terms, x.Text) >= need {
				removed = true
				continue
			}
		}
		msgs = append(msgs, x)
	}
	for _, x := range msgs {
		if _v317_sender_wxid(x.Sender) != wxid && v340TitleLine(m.Anchor, x.Text) {
			otherStrict = true
		}
	}
	retitle, hide := false, false
	if titleHit {
		if m.AnchorSender != "" {
			retitle = _v317_sender_wxid(m.AnchorSender) == wxid
		} else if mineStrict && !otherStrict {
			retitle = true
		} else if mineStrict || mineMaybe {
			hide = !m.TitleHidden
		}
	}
	if !removed && !retitle && !hide {
		return m, true, false
	}
	if len(msgs) == 0 {
		return m, false, true
	}
	if retitle {
		m.Anchor = pystr.Head(msgs[0].Text, _V340_ANCHOR_MAX_CHARS)
		m.AnchorSender = msgs[0].Sender
		m.TitleHidden = false
	}
	if hide {
		m.TitleHidden = true
	}
	if item := _v340_item_from_messages(msgs, m.Anchor, m.At); item != nil {
		m.ID = item.ID
	}
	m.Messages = msgs
	return m, true, true
}
