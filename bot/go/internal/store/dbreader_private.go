// Message store: session.db, private sessions, private events and group UI routes (db_reader.py).
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pystr"
)

func (db *MessageDb) v310SessionKey() string {
	db.keysMu.Lock()
	defer db.keysMu.Unlock()
	if db.sessionKeyLoaded {
		return db.sessionKeyCache
	}
	key := db.backend.FindRelKey("session/session.db")
	db.sessionKeyLoaded = true
	db.sessionKeyCache = key
	return key
}

func (db *MessageDb) v310SessionDBPath() string {
	key := db.v310SessionKey()
	if key == "" {
		return ""
	}
	return db.backend.Path(key)
}

// V3128GroupUIRoute is MessageDb.v3128_group_ui_route.
func (db *MessageDb) V3128GroupUIRoute(chatUsername, uiTitle string) (*GroupRoute, error) {
	chatUsername = pystr.Strip(chatUsername)
	uiTitle = pystr.Strip(uiTitle)
	if chatUsername == "" || !strings.Contains(chatUsername, "@chatroom") {
		return nil, errors.New("v3.128 exact group route requires chatroom username")
	}
	if uiTitle == "" {
		return nil, errors.New("v3.128 exact group route requires current UI title")
	}
	sessionPath := db.v310SessionDBPath()
	contactPath := db.contactDBPath()
	if sessionPath == "" || contactPath == "" {
		return nil, errors.New("v3.128 exact group route DB unavailable")
	}
	cconn, err := pyrt.OpenSQLite(contactPath)
	if err != nil {
		return nil, err
	}
	var sameTitle []any
	rows, err := cconn.Query("SELECT username FROM contact WHERE username LIKE '%@chatroom' AND delete_flag=0 AND nick_name=?", uiTitle)
	if err != nil {
		cconn.Close()
		return nil, err
	}
	for rows.Next() {
		var u sql.NullString
		if rows.Scan(&u) == nil && pystr.Strip(u.String) != "" {
			sameTitle = append(sameTitle, pystr.Strip(u.String))
		}
	}
	rows.Close()
	cconn.Close()

	sconn, err := pyrt.OpenSQLite(sessionPath)
	if err != nil {
		return nil, err
	}
	defer sconn.Close()
	sameSessions := map[string]bool{}
	if len(sameTitle) > 0 {
		marks := strings.TrimSuffix(strings.Repeat("?,", len(sameTitle)), ",")
		lrows, err := sconn.Query("SELECT username FROM SessionTable WHERE username IN ("+marks+") AND is_hidden=0", sameTitle...)
		if err != nil {
			return nil, err
		}
		for lrows.Next() {
			var u sql.NullString
			if lrows.Scan(&u) == nil && pystr.Strip(u.String) != "" {
				sameSessions[pystr.Strip(u.String)] = true
			}
		}
		lrows.Close()
	}
	var unread, lastTS, lastLocal, lastType, lastSub, status, hidden sql.NullInt64
	var summary any
	var lastSender sql.NullString
	err = sconn.QueryRow("SELECT unread_count, summary, last_sender_display_name, "+
		"last_timestamp, last_msg_locald_id, last_msg_type, "+
		"last_msg_sub_type, status, is_hidden FROM SessionTable WHERE username=?", chatUsername).
		Scan(&unread, &summary, &lastSender, &lastTS, &lastLocal, &lastType, &lastSub, &status, &hidden)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, pyrt.NewErr("RuntimeError", "v3.128 exact group route session missing: %s", pyrt.Repr(chatUsername))
	}
	if err != nil {
		return nil, err
	}
	if hidden.Int64 != 0 {
		return nil, pyrt.NewErr("RuntimeError", "v3.128 exact group route session hidden: %s", pyrt.Repr(chatUsername))
	}
	summaryText := ""
	switch x := summary.(type) {
	case []byte:
		summaryText, _ = DecompressContent(Body{Bytes: x, IsBlob: true}, 4)
	case string:
		summaryText = x
	case nil:
	default:
		summaryText = fmt.Sprint(x)
	}
	same := make([]string, 0, len(sameSessions))
	for k := range sameSessions {
		same = append(same, k)
	}
	sort.Strings(same)
	return &GroupRoute{
		ChatUsername:          chatUsername,
		UITitle:               uiTitle,
		DuplicateTitle:        len(sameSessions) > 1,
		SameTitleUsernames:    same,
		UnreadCount:           unread.Int64,
		Summary:               pystr.Strip(summaryText),
		LastSenderDisplayName: pystr.Strip(lastSender.String),
		LastTimestamp:         lastTS.Int64,
		LastLocalID:           lastLocal.Int64,
		LastMsgType:           lastType.Int64,
		LastMsgSubType:        lastSub.Int64,
		Status:                status.Int64,
	}, nil
}

// V310PrivateSessions is MessageDb.v310_private_sessions.
func (db *MessageDb) V310PrivateSessions(snap *Snapshot) (map[string]PrivateSession, error) {
	path := db.v310SessionDBPath()
	if path == "" {
		return nil, errors.New("v3.10 session/session.db not found")
	}
	names := snap.Names
	stampKey := ""
	if st, err := os.Stat(path); err == nil {
		stampKey = fmt.Sprintf("%s|%d|%d|%s", path, st.ModTime().UnixNano(), st.Size(), db.AccountWxid())
	}
	if stampKey != "" && db.privateSessionsMemo != nil && db.privateSessionsMemo.stamp == stampKey && db.privateSessionsMemo.namesGen == snap.NamesGen {
		out := make(map[string]PrivateSession, len(db.privateSessionsMemo.out))
		for k, v := range db.privateSessionsMemo.out {
			out[k] = v
		}
		return out, nil
	}
	conn, err := pyrt.OpenSQLite(path)
	if err != nil {
		return nil, err
	}
	rows, err := conn.Query("SELECT username, unread_count, summary, last_timestamp, last_msg_type, last_msg_sender " +
		"FROM SessionTable WHERE last_timestamp > 0 ORDER BY last_timestamp DESC")
	if err != nil {
		conn.Close()
		return nil, err
	}
	out := map[string]PrivateSession{}
	for rows.Next() {
		var username, sender sql.NullString
		var unread, ts, msgType sql.NullInt64
		var summary any
		if err := rows.Scan(&username, &unread, &summary, &ts, &msgType, &sender); err != nil {
			rows.Close()
			conn.Close()
			return nil, err
		}
		u := pystr.Strip(username.String)
		if !strings.HasPrefix(u, "wxid_") || strings.Contains(u, "@chatroom") || u == db.AccountWxid() {
			continue
		}
		summaryText := ""
		switch x := summary.(type) {
		case []byte:
			summaryText, _ = DecompressContent(Body{Bytes: x, IsBlob: true}, 4)
		case string:
			summaryText = x
		case nil:
		default:
			summaryText = fmt.Sprint(x)
		}
		digest := pyrt.Sha256hex(summaryText)[:16]
		s := pystr.Strip(sender.String)
		display, ok := names[u]
		if !ok {
			display = u
		}
		out[u] = PrivateSession{
			Username:      u,
			DisplayName:   pystr.Strip(pyrt.OrStr(display, u)),
			Unread:        unread.Int64,
			LastTimestamp: ts.Int64,
			LastMsgType:   msgType.Int64,
			LastMsgSender: s,
			Signature:     [4]string{fmt.Sprint(ts.Int64), fmt.Sprint(msgType.Int64), s, digest},
		}
	}
	rows.Close()
	conn.Close()
	if stampKey != "" {
		memo := make(map[string]PrivateSession, len(out))
		for k, v := range out {
			memo[k] = v
		}
		db.privateSessionsMemo = &privateSessionsMemo{stamp: stampKey, namesGen: snap.NamesGen, out: memo}
	}
	return out, nil
}

// V310ResolvePrivate is MessageDb.v310_resolve_private.
func (db *MessageDb) V310ResolvePrivate(username string, snap *Snapshot) (*ResolvedPrivate, error) {
	username = pystr.Strip(username)
	if !strings.HasPrefix(username, "wxid_") || strings.Contains(username, "@chatroom") || username == db.AccountWxid() {
		return nil, errors.New("v3.10 private username rejected")
	}
	display := pystr.Strip(snap.Names[username])
	table := "Msg_" + pyrt.Md5hex(username)
	var tables []PrivateTable
	for _, m := range snap.DBs {
		if !m.Tables[table] {
			continue
		}
		tables = append(tables, PrivateTable{Path: m.Path(), RelKey: m.RelKey, IDToUsername: m.IDToUsername, meta: m})
	}
	if len(tables) == 0 {
		return nil, pyrt.NewErr("RuntimeError", "private message table %s not found", pyrt.Repr(table))
	}
	var duplicates []string
	if display != "" {
		for other, otherDisplay := range snap.Names {
			other = pystr.Strip(other)
			if strings.HasPrefix(other, "wxid_") && !strings.Contains(other, "@chatroom") && pystr.Strip(otherDisplay) == display {
				duplicates = append(duplicates, other)
			}
		}
	}
	uniq := map[string]bool{}
	for _, d := range duplicates {
		uniq[d] = true
	}
	sendSafe := display != "" && display != username && len(uniq) == 1 && len(duplicates) > 0 && duplicates[0] == username
	reason := "ok"
	if display == "" || display == username {
		reason = "display-name-unresolved"
	} else if !sendSafe {
		reason = "display-name-not-unique"
	}
	return &ResolvedPrivate{
		ChatName:       pyrt.OrStr(display, username),
		ChatUsername:   username,
		TableName:      table,
		MessageTables:  tables,
		SendSafe:       sendSafe,
		SendSafeReason: reason,
	}, nil
}

type privateRows struct {
	relKey string
	idMap  map[int64]string
	meta   *DBMeta
	rows   []deltaRow
}

func (db *MessageDb) v310DecodePrivateRows(resolved *ResolvedPrivate, rowsByDB []privateRows, snap *Snapshot) []*Event {
	names := snap.Names
	type key struct {
		kind   string
		svrid  int64
		relKey string
		local  int64
	}
	byKey := map[key]*Event{}
	var order []key
	for _, rb := range rowsByDB {
		for _, r := range rb.rows {
			decoded, ok := DecompressContent(r.content, r.ct)
			if !ok {
				decoded = ""
			}
			text := ""
			func() {
				defer func() {
					if recover() != nil {
						text = ""
					}
				}()
				_, text = db.FormatMessageText(r.localType, decoded, true, false)
			}()
			var sender string
			if rb.meta != nil {
				sender = pystr.Strip(rb.meta.IDUser(r.realSenderID))
			} else {
				sender = pystr.Strip(rb.idMap[r.realSenderID])
			}
			trusted := ""
			if r.realSenderID > 0 && r.serverID > 0 {
				trusted = sender
			}
			display := ""
			if sender != "" {
				display = sender
				if v, ok := names[sender]; ok {
					display = v
				}
			}
			msgType := FormatMsgType(r.localType)
			ev := &Event{
				ChatName: resolved.ChatName, ChatUsername: resolved.ChatUsername, TableName: resolved.TableName,
				SourceDB: rb.relKey, LocalID: r.localID, ServerID: r.serverID, LocalType: r.localType,
				MsgType: msgType, Timestamp: r.createTime, SenderUsername: sender, DBSenderWxid: trusted,
				SenderDisplay: display, Text: text, RawContent: decoded,
				IsImage: r.localType == 3 || msgType == "图片", HasIsImage: true,
			}
			k := key{kind: "local", relKey: ev.SourceDB, local: ev.LocalID}
			if ev.ServerID != 0 {
				k = key{kind: "svrid", svrid: ev.ServerID}
			}
			if _, ok := byKey[k]; !ok {
				order = append(order, k)
			}
			byKey[k] = ev
		}
	}
	events := make([]*Event, 0, len(order))
	for _, k := range order {
		events = append(events, byKey[k])
	}
	sort.SliceStable(events, func(i, j int) bool {
		if events[i].Timestamp != events[j].Timestamp {
			return events[i].Timestamp < events[j].Timestamp
		}
		return events[i].LocalID < events[j].LocalID
	})
	return events
}

func (db *MessageDb) queryPrivateRows(path, query string, arg int64) ([]deltaRow, error) {
	conn, err := pyrt.OpenSQLite(path)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	rows, err := conn.Query(query, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []deltaRow
	for rows.Next() {
		var localID, serverID, localType, createTime, sender, ct sql.NullInt64
		var content any
		if err := rows.Scan(&localID, &serverID, &localType, &createTime, &sender, &content, &ct); err != nil {
			return nil, err
		}
		out = append(out, deltaRow{localID: localID.Int64, serverID: serverID.Int64, localType: localType.Int64,
			createTime: createTime.Int64, realSenderID: sender.Int64, content: BodyOf(content), ct: ct.Int64})
	}
	return out, rows.Err()
}

// V310PrivateEventBySvrid is MessageDb.v310_private_event_by_svrid.
func (db *MessageDb) V310PrivateEventBySvrid(resolved *ResolvedPrivate, target int64, snap *Snapshot) (*Event, error) {
	if target <= 0 {
		return nil, nil
	}
	var rowsByDB []privateRows
	for _, t := range resolved.MessageTables {
		rows, err := db.queryPrivateRows(t.Path, "SELECT local_id, server_id, local_type, create_time, real_sender_id, "+
			"message_content, WCDB_CT_message_content FROM ["+resolved.TableName+"] "+
			"WHERE server_id=? ORDER BY local_id DESC LIMIT 4", target)
		if err != nil {
			return nil, err
		}
		rowsByDB = append(rowsByDB, privateRows{relKey: t.RelKey, idMap: t.IDToUsername, meta: t.meta, rows: rows})
	}
	var matches []*Event
	for _, ev := range db.v310DecodePrivateRows(resolved, rowsByDB, snap) {
		if ev.ServerID == target {
			matches = append(matches, ev)
		}
	}
	if len(matches) != 1 {
		return nil, nil
	}
	return matches[0], nil
}

// V310PrivateEventsSince is MessageDb.v310_private_events_since.
func (db *MessageDb) V310PrivateEventsSince(resolved *ResolvedPrivate, previousTimestamp int64, snap *Snapshot, limit int) ([]*Event, error) {
	var rowsByDB []privateRows
	for _, t := range resolved.MessageTables {
		rows, err := db.readDeltaRows(t.Path, resolved.TableName, previousTimestamp, limit, false)
		if err != nil {
			return nil, err
		}
		rowsByDB = append(rowsByDB, privateRows{relKey: t.RelKey, idMap: t.IDToUsername, meta: t.meta, rows: rows})
	}
	return db.v310DecodePrivateRows(resolved, rowsByDB, snap), nil
}

// V310PrivateLatestAt is MessageDb.v310_private_latest_at.
func (db *MessageDb) V310PrivateLatestAt(resolved *ResolvedPrivate, timestamp int64, snap *Snapshot) ([]*Event, error) {
	var rowsByDB []privateRows
	for _, t := range resolved.MessageTables {
		rows, err := db.queryPrivateRows(t.Path, "SELECT local_id, server_id, local_type, create_time, real_sender_id, "+
			"message_content, WCDB_CT_message_content FROM ["+resolved.TableName+"] "+
			"WHERE create_time = ? ORDER BY local_id DESC LIMIT 1", timestamp)
		if err != nil {
			return nil, err
		}
		rowsByDB = append(rowsByDB, privateRows{relKey: t.RelKey, idMap: t.IDToUsername, meta: t.meta, rows: rows})
	}
	events := db.v310DecodePrivateRows(resolved, rowsByDB, snap)
	if len(events) == 0 {
		return nil, nil
	}
	return events[len(events)-1:], nil
}
