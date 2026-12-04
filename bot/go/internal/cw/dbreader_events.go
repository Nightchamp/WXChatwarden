// Message store: group delta reads, mentions and event building (db_reader.py).
package cw

import (
	"database/sql"
	"sort"
	"strings"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/etree"
	"wxchatwarden/bot/internal/pyre"
	"wxchatwarden/bot/internal/pystr"
)

var _MENTION_SPLIT_RE = pyre.MustCompile(`[\s,;]+`)

// v313MentionsFromSource is MessageDb._v313_mentions_from_source.
// v313MentionsFromSource never returns nil: like Python's tuple, a
// parsed row always carries a (possibly empty) mention list, and nil
// means the field is absent.
func v313MentionsFromSource(source Body, sourceCT int64) []string {
	decoded, ok := decompressContent(source, sourceCT)
	if !ok {
		return []string{}
	}
	raw := pystr.Strip(decoded)
	if raw == "" {
		return []string{}
	}
	start := strings.Index(raw, "<msgsource")
	if start < 0 {
		return []string{}
	}
	root, err := etree.FromString(raw[start:])
	if err != nil {
		return []string{}
	}
	found := []string{}
	seen := map[string]bool{}
	for _, node := range root.Iter() {
		tag := node.Tag
		if i := strings.LastIndex(tag, "}"); i >= 0 {
			tag = tag[i+1:]
		}
		if strings.ToLower(tag) != "atuserlist" {
			continue
		}
		value := pystr.Strip(node.Text)
		if value == "" {
			continue
		}
		for _, item := range _MENTION_SPLIT_RE.Split(value) {
			wxid := pystr.Strip(item)
			if !strings.HasPrefix(wxid, "wxid_") || seen[wxid] {
				continue
			}
			seen[wxid] = true
			found = append(found, wxid)
		}
	}
	return found
}

func (db *MessageDb) readDeltaRows(path, table string, cursor int64, limit int, group bool) ([]deltaRow, error) {
	metadata := ""
	predicate, order := "create_time", "create_time, local_id"
	if group {
		metadata = ", source, WCDB_CT_source"
		predicate, order = "local_id", "local_id"
	}
	conn, err := pyrt.OpenSQLite(path)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	rows, err := conn.Query("SELECT local_id, server_id, local_type, create_time, real_sender_id, "+
		"message_content, WCDB_CT_message_content"+metadata+" FROM ["+table+"] "+
		"WHERE "+predicate+" > ? ORDER BY "+order+" ASC LIMIT ?", cursor, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []deltaRow
	for rows.Next() {
		var r deltaRow
		var localID, serverID, localType, createTime, sender, ct, sct sql.NullInt64
		var content, source any
		if group {
			err = rows.Scan(&localID, &serverID, &localType, &createTime, &sender, &content, &ct, &source, &sct)
		} else {
			err = rows.Scan(&localID, &serverID, &localType, &createTime, &sender, &content, &ct)
		}
		if err != nil {
			return nil, err
		}
		r.localID, r.serverID, r.localType = localID.Int64, serverID.Int64, localType.Int64
		r.createTime, r.realSenderID, r.ct, r.sourceCT = createTime.Int64, sender.Int64, ct.Int64, sct.Int64
		r.content = bodyOf(content)
		r.source = bodyOf(source)
		if !group {
			r.source = Body{Null: true}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (db *MessageDb) groupEvent(resolvedChatName, chatUsername, table string, meta *DBMeta, r deltaRow, names map[string]string, directUsed bool) *Event {
	decoded, ok := decompressContent(r.content, r.ct)
	if !ok {
		decoded = ""
	}
	senderFromContent, text := db.FormatMessageText(r.localType, decoded, true, true)
	senderUsername := meta.idUser(r.realSenderID)
	if directUsed && senderUsername == "" && r.realSenderID > 0 {
		if u, err := db.v330DirectSenderUsername(meta, r.realSenderID); err == nil {
			senderUsername = u
		}
	}
	trusted := ""
	if r.realSenderID > 0 && r.serverID > 0 {
		trusted = senderUsername
	}
	if senderUsername == "" && strings.HasPrefix(senderFromContent, "wxid_") {
		senderUsername = senderFromContent
	}
	return &Event{
		ChatName:        resolvedChatName,
		ChatUsername:    chatUsername,
		ChatDisplayName: pystr.Strip(names[chatUsername]),
		TableName:       table,
		SourceDB:        meta.RelKey,
		LocalID:         r.localID,
		ServerID:        r.serverID,
		LocalType:       r.localType,
		MsgType:         formatMsgType(r.localType),
		Timestamp:       r.createTime,
		SenderUsername:  senderUsername,
		DBSenderWxid:    trusted,
		SenderDisplay:   db.GroupMemberDisplay(chatUsername, senderUsername, names),
		BotDisplayName:  db.GroupMemberDisplay(chatUsername, db.AccountWxid(), names),
		Text:            text,
		RawContent:      decoded,
		MentionedWxids:  v313MentionsFromSource(r.source, r.sourceCT),
	}
}

// EventsAfter is MessageDb.events_after.
func (db *MessageDb) EventsAfter(resolved *ResolvedGroup, cursor int64, snap *Snapshot, limit int) ([]*Event, error) {
	table := resolved.TableName
	byLocalID := map[int64]*Event{}
	for _, meta := range snap.DBs {
		if !meta.Tables[table] {
			continue
		}
		var rows []deltaRow
		directUsed := false
		if db.directQueryEnabled {
			r, err := db.v330DirectRowsAfter(meta, table, cursor, limit)
			if err == nil {
				rows = r
				directUsed = true
			} else {
				pyrt.Log("[v3.30-direct-query] " +
					"rel_key=" + pyrt.Repr(meta.RelKey) + " " +
					"fallback=yes error=" + pyrt.ErrName(err))
			}
		}
		if !directUsed {
			path := db.backend.Path(meta.RelKey)
			if path == "" {
				continue
			}
			meta.setPath(path)
			r, err := db.readDeltaRows(path, table, cursor, limit, true)
			if err != nil {
				return nil, err
			}
			rows = r
		}
		for _, r := range rows {
			ev := db.groupEvent(resolved.ChatName, resolved.ChatUsername, table, meta, r, snap.Names, directUsed)
			old := byLocalID[ev.LocalID]
			if old == nil || (old.ServerID == 0 && ev.ServerID != 0) {
				byLocalID[ev.LocalID] = ev
			}
		}
	}
	keys := make([]int64, 0, len(byLocalID))
	for k := range byLocalID {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	events := make([]*Event, 0, len(keys))
	updates := map[string]string{}
	for _, k := range keys {
		ev := byLocalID[k]
		events = append(events, ev)
		if ev.SenderUsername != "" && ev.SenderDisplay != "" {
			updates[ev.SenderUsername] = ev.SenderDisplay
		}
	}
	if len(updates) > 0 {
		updateNameMap(updates)
	}
	return events, nil
}
