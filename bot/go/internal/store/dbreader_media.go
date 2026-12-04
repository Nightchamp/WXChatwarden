// Message store: event lookup by local id, message resources and voice data (db_reader.py).
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pystr"
)

// ErrVoiceMediaNotFound is db_reader.VoiceMediaNotFound.
type ErrVoiceMediaNotFound struct{ msg string }

func (e *ErrVoiceMediaNotFound) Error() string  { return e.msg }
func (e *ErrVoiceMediaNotFound) PyName() string { return "VoiceMediaNotFound" }

// EventByLocalID is MessageDb.event_by_local_id.
func (db *MessageDb) EventByLocalID(cfg pyrt.GroupCfg, localID int64, snap *Snapshot) (*Event, error) {
	if snap == nil {
		s, err := db.Snapshot(true, nil, false, false)
		if err != nil {
			return nil, err
		}
		snap = s
	}
	resolved, err := db.ResolveGroup(cfg, snap)
	if err != nil {
		return nil, err
	}
	table := resolved.TableName
	for _, m := range snap.DBs {
		if !m.Tables[table] {
			continue
		}
		conn, err := pyrt.OpenSQLite(m.Path())
		if err != nil {
			return nil, err
		}
		var lid, serverID, localType, createTime, sender, ct, sct sql.NullInt64
		var content, source any
		err = conn.QueryRow("SELECT local_id, server_id, local_type, create_time, real_sender_id, "+
			"message_content, WCDB_CT_message_content, source, WCDB_CT_source FROM ["+table+"] WHERE local_id=? LIMIT 1", localID).
			Scan(&lid, &serverID, &localType, &createTime, &sender, &content, &ct, &source, &sct)
		conn.Close()
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		r := deltaRow{localID: lid.Int64, serverID: serverID.Int64, localType: localType.Int64, createTime: createTime.Int64,
			realSenderID: sender.Int64, content: BodyOf(content), ct: ct.Int64, source: BodyOf(source), sourceCT: sct.Int64}
		decoded, ok := DecompressContent(r.content, r.ct)
		if !ok {
			decoded = ""
		}
		senderFromContent, text := db.FormatMessageText(r.localType, decoded, true, true)
		senderUsername := m.IDUser(r.realSenderID)
		if senderUsername == "" && strings.HasPrefix(senderFromContent, "wxid_") {
			senderUsername = senderFromContent
		}
		return &Event{
			ChatName: resolved.ChatName, ChatUsername: resolved.ChatUsername, TableName: table, SourceDB: m.RelKey,
			LocalID: r.localID, ServerID: r.serverID, LocalType: r.localType, MsgType: FormatMsgType(r.localType),
			Timestamp: r.createTime, SenderUsername: senderUsername,
			SenderDisplay:  db.GroupMemberDisplay(resolved.ChatUsername, senderUsername, snap.Names),
			BotDisplayName: db.GroupMemberDisplay(resolved.ChatUsername, db.AccountWxid(), snap.Names),
			Text:           text, RawContent: decoded,
			MentionedWxids: v313MentionsFromSource(r.source, r.sourceCT),
		}, nil
	}
	return nil, pyrt.NewErr("RuntimeError", "group=%s local_id=%d not found", pyrt.Repr(pyrt.CfgString(cfg, "name")), localID)
}

// ResourceKey is MessageDb.resource_key.
func (db *MessageDb) ResourceKey() (string, error) {
	db.keysMu.Lock()
	cached := db.resourceKeyCache
	db.keysMu.Unlock()
	if cached != "" {
		return cached, nil
	}
	key := db.backend.FindRelKey("message_resource.db")
	if key != "" {
		db.keysMu.Lock()
		db.resourceKeyCache = key
		db.keysMu.Unlock()
		pyrt.Log("message_resource.db located")
		return key, nil
	}
	return "", errors.New("message_resource.db not found")
}

// VoiceKeys is MessageDb.voice_keys.
func (db *MessageDb) VoiceKeys() []string {
	db.keysMu.Lock()
	if db.voiceKeysLoaded {
		out := append([]string(nil), db.voiceKeysCache...)
		db.keysMu.Unlock()
		return out
	}
	db.keysMu.Unlock()
	keys := db.backend.MediaShards()
	db.keysMu.Lock()
	db.voiceKeysCache = keys
	db.voiceKeysLoaded = true
	db.keysMu.Unlock()
	if len(keys) > 0 {
		pyrt.Log(fmt.Sprintf("voice media store ready; shards=%d", len(keys)))
	}
	return append([]string(nil), keys...)
}

// VoiceDataForEvent is MessageDb.voice_data_for_event.
func (db *MessageDb) VoiceDataForEvent(ev *Event) ([]byte, error) {
	base, _ := splitLocalType(ev.LocalType)
	if base != 34 {
		return nil, pyrt.NewErr("ValueError", "event is not a voice message")
	}
	chatUsername := pystr.Strip(ev.ChatUsername)
	if chatUsername == "" || ev.LocalID <= 0 {
		return nil, pyrt.NewErr("ValueError", "voice identity is incomplete")
	}
	keys := db.VoiceKeys()
	if len(keys) == 0 {
		return nil, errors.New("voice media store not found")
	}
	for _, key := range keys {
		path := db.backend.Path(key)
		if path == "" {
			continue
		}
		payload, found, err := func() ([]byte, bool, error) {
			conn, err := pyrt.OpenSQLite(path)
			if err != nil {
				return nil, false, err
			}
			defer conn.Close()
			var chatRow int64
			err = conn.QueryRow("SELECT rowid FROM Name2Id WHERE user_name=? ORDER BY rowid DESC LIMIT 1", chatUsername).Scan(&chatRow)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, false, nil
			}
			if err != nil {
				return nil, false, err
			}
			params := []any{chatRow, ev.LocalID}
			where := "chat_name_id=? AND local_id=?"
			if ev.ServerID != 0 {
				where += " AND svr_id=?"
				params = append(params, ev.ServerID)
			}
			if ev.Timestamp != 0 {
				where += " AND create_time=?"
				params = append(params, ev.Timestamp)
			}
			rows, err := conn.Query("SELECT voice_data, data_index FROM VoiceInfo WHERE "+where+" ORDER BY CAST(data_index AS INTEGER), rowid", params...)
			if err != nil {
				return nil, false, err
			}
			defer rows.Close()
			var chunks []byte
			n := 0
			for rows.Next() {
				var data, idx any
				if err := rows.Scan(&data, &idx); err != nil {
					return nil, false, err
				}
				b, ok := data.([]byte)
				if !ok {
					return nil, false, errors.New("voice media row is not binary")
				}
				chunks = append(chunks, b...)
				n++
			}
			if n == 0 {
				return nil, false, nil
			}
			return chunks, true, nil
		}()
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		if !(len(payload) > 0 && len(payload) <= 2*1024*1024) {
			return nil, errors.New("voice media payload outside budget")
		}
		return payload, nil
	}
	return nil, &ErrVoiceMediaNotFound{msg: fmt.Sprintf("voice media not found for chat=%s local_id=%d", pyrt.Repr(chatUsername), ev.LocalID)}
}

// ResourceDBPath is MessageDb.resource_db_path.
func (db *MessageDb) ResourceDBPath() (string, error) {
	key, err := db.ResourceKey()
	if err != nil {
		return "", err
	}
	path := db.backend.Path(key)
	if path == "" {
		return "", errors.New("message_resource.db is not readable")
	}
	return path, nil
}
