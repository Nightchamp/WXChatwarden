// Message store: direct read-only queries against the live store (db_reader.py).
package store

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pyre"
	"wxchatwarden/bot/internal/pystr"
)

var safeMessageTableRe = pyre.MustCompile(`Msg_[0-9a-fA-F]{32}`)

func v330SafeMessageTable(table string) (string, error) {
	v := pystr.Strip(table)
	if safeMessageTableRe.FullMatch(v) == nil {
		return "", errors.New("unsafe message table name")
	}
	return v, nil
}

func (db *MessageDb) v369PlaintextJSONQuery(relKey, query string) ([]map[string]any, error) {
	path := db.backend.Path(relKey)
	if path == "" {
		return nil, errors.New("WAL-aware store file unavailable")
	}
	conn, err := pyrt.OpenSQLite(path)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	rows, err := conn.Query(strings.TrimRight(pystr.RStrip(query), ";"))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	var out []map[string]any
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		row := map[string]any{}
		for i, c := range cols {
			row[c] = vals[i]
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (db *MessageDb) v369MessageJSONQuery(relKey, query string) ([]map[string]any, error) {
	if db.backend.HasWalTail(relKey) {
		return db.v369PlaintextJSONQuery(relKey, query)
	}
	return db.backend.DirectQuery(relKey, query, 5.0)
}

func AnyInt(v any) (int64, bool) {
	switch x := v.(type) {
	case nil:
		return 0, true
	case int64:
		return x, true
	case int:
		return int64(x), true
	case float64:
		return int64(x), true
	case string:
		if x == "" {
			return 0, true
		}
		n, ok := pystr.Atoi(x)
		return int64(n), ok
	case []byte:
		n, ok := pystr.Atoi(string(x))
		return int64(n), ok
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	}
	return 0, false
}

func AnyStr(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []byte:
		return string(x)
	}
	return fmt.Sprint(v)
}

// deltaRow is one message row as read from a shard.
type deltaRow struct {
	localID, serverID, localType, createTime, realSenderID int64
	content                                                Body
	ct                                                     int64
	source                                                 Body
	sourceCT                                               int64
}

func (db *MessageDb) v330DirectRowsAfter(meta *DBMeta, table string, cursor int64, limit int) ([]deltaRow, error) {
	table, err := v330SafeMessageTable(table)
	if err != nil {
		return nil, err
	}
	rows, err := db.v369MessageJSONQuery(meta.RelKey, fmt.Sprintf(
		"SELECT local_id, server_id, local_type, create_time, "+
			"real_sender_id, hex(message_content) AS content_hex, "+
			"WCDB_CT_message_content AS content_ct, "+
			"hex(source) AS source_hex, WCDB_CT_source AS source_ct "+
			"FROM [%s] WHERE local_id > %d ORDER BY local_id ASC LIMIT %d",
		table, cursor, pyrt.MaxI(1, pyrt.MinI(200, limit))))
	if err != nil {
		return nil, err
	}
	var out []deltaRow
	for _, row := range rows {
		var r deltaRow
		var ok [7]bool
		r.localID, ok[0] = AnyInt(row["local_id"])
		r.serverID, ok[1] = AnyInt(row["server_id"])
		r.localType, ok[2] = AnyInt(row["local_type"])
		r.createTime, ok[3] = AnyInt(row["create_time"])
		r.realSenderID, ok[4] = AnyInt(row["real_sender_id"])
		content, err1 := hex.DecodeString(AnyStr(row["content_hex"]))
		r.ct, ok[5] = AnyInt(row["content_ct"])
		source, err2 := hex.DecodeString(AnyStr(row["source_hex"]))
		r.sourceCT, ok[6] = AnyInt(row["source_ct"])
		bad := err1 != nil || err2 != nil
		for _, o := range ok {
			bad = bad || !o
		}
		if bad {
			continue
		}
		r.content = Body{Bytes: content, IsBlob: true}
		r.source = Body{Bytes: source, IsBlob: true}
		out = append(out, r)
	}
	return out, nil
}

func (db *MessageDb) v330DirectSenderUsername(meta *DBMeta, realSenderID int64) (string, error) {
	if realSenderID <= 0 {
		return "", nil
	}
	rows, err := db.v369MessageJSONQuery(meta.RelKey, fmt.Sprintf("SELECT user_name FROM Name2Id WHERE rowid=%d LIMIT 1", realSenderID))
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "", nil
	}
	username := pystr.Strip(AnyStr(rows[0]["user_name"]))
	if username != "" && meta.IDToUsername != nil {
		meta.setIDUser(realSenderID, username)
	}
	return username, nil
}

// V354DirectGroupImageByServerID is
// MessageDb.v354_direct_group_image_by_server_id.
func (db *MessageDb) V354DirectGroupImageByServerID(chatName, chatUsername, tableName string, serverID int64) *Event {
	if !db.DirectQueryEnabled || serverID <= 0 {
		return nil
	}
	table, err := v330SafeMessageTable(tableName)
	if err != nil {
		return nil
	}
	chatName = pystr.Strip(chatName)
	chatUsername = pystr.Strip(chatUsername)
	if chatName == "" || !strings.Contains(chatUsername, "@chatroom") {
		return nil
	}
	type match struct {
		relKey                               string
		localID, svrid, createTime, senderID int64
	}
	var matches []match
	for _, relKey := range db.NumericMsgKeys() {
		rows, err := db.v369MessageJSONQuery(relKey, fmt.Sprintf(
			"SELECT local_id, server_id, local_type, create_time, real_sender_id FROM [%s] "+
				"WHERE server_id=%d AND local_type=3 ORDER BY local_id DESC LIMIT 2", table, serverID))
		if err != nil {
			continue
		}
		for _, row := range rows {
			localID, ok1 := AnyInt(row["local_id"])
			svrid, ok2 := AnyInt(row["server_id"])
			lt, ok3 := AnyInt(row["local_type"])
			ct, ok4 := AnyInt(row["create_time"])
			sid, ok5 := AnyInt(row["real_sender_id"])
			if !(ok1 && ok2 && ok3 && ok4 && ok5) {
				continue
			}
			if localID <= 0 || svrid != serverID || lt != 3 {
				continue
			}
			matches = append(matches, match{relKey, localID, svrid, ct, sid})
		}
	}
	if len(matches) != 1 {
		return nil
	}
	m := matches[0]
	desc := &DBMeta{RelKey: m.relKey, IDToUsername: map[int64]string{}}
	sender, err := db.v330DirectSenderUsername(desc, m.senderID)
	if err != nil {
		sender = ""
	}
	return &Event{
		ChatName: chatName, ChatUsername: chatUsername, TableName: table, SourceDB: m.relKey,
		LocalID: m.localID, ServerID: m.svrid, LocalType: 3, MsgType: "图片", Timestamp: m.createTime,
		SenderUsername: sender, Text: "[图片]", IsImage: true, HasIsImage: true,
	}
}
