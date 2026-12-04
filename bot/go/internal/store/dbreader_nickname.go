// Message store: group member nicknames from contact.db (db_reader.py).
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"unicode/utf8"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pyre"
	"wxchatwarden/bot/internal/pystr"
)

var _V333_GROUP_NICKNAME_ENABLED = pyrt.EnvOn("CW_V333_GROUP_NICKNAME", "1")

// splitLocalType is MessageDb._split_local_type.
func splitLocalType(v int64) (int64, int64) { return SplitType(v) }

func v333ReadVarint(buf []byte, offset int) (uint64, int, error) {
	var value uint64
	shift := uint(0)
	for offset < len(buf) && shift <= 63 {
		b := buf[offset]
		offset++
		value |= uint64(b&0x7F) << shift
		if b&0x80 == 0 {
			return value, offset, nil
		}
		shift += 7
	}
	return 0, offset, errors.New("invalid protobuf varint")
}

type pbField struct {
	no   uint64
	data []byte
}

func v333LengthFields(payload []byte) ([]pbField, error) {
	offset := 0
	var fields []pbField
	for offset < len(payload) {
		key, off, err := v333ReadVarint(payload, offset)
		if err != nil {
			return nil, err
		}
		offset = off
		fieldNo := key >> 3
		wire := key & 7
		if fieldNo <= 0 {
			return nil, errors.New("invalid protobuf field number")
		}
		switch wire {
		case 0:
			_, off, err := v333ReadVarint(payload, offset)
			if err != nil {
				return nil, err
			}
			offset = off
			continue
		case 1:
			offset += 8
		case 2:
			size, off, err := v333ReadVarint(payload, offset)
			if err != nil {
				return nil, err
			}
			offset = off
			end := offset + int(size)
			if size > uint64(len(payload)) || end > len(payload) {
				return nil, errors.New("truncated protobuf field")
			}
			fields = append(fields, pbField{fieldNo, payload[offset:end]})
			offset = end
		case 5:
			offset += 4
		default:
			return nil, fmt.Errorf("unsupported protobuf wire type: %d", wire)
		}
		if offset > len(payload) {
			return nil, errors.New("truncated protobuf payload")
		}
	}
	return fields, nil
}

var spaceRunRe = pyre.MustCompile(`\s+`)

func v333CleanGroupNickname(value string) string {
	value = pystr.Strip(spaceRunRe.Sub(" ", value))
	if value == "" || pystr.Len(value) > 80 {
		return ""
	}
	for _, r := range value {
		if r < 32 {
			return ""
		}
	}
	return value
}

// v333ParseGroupMemberNicknames is
// MessageDb._v333_parse_group_member_nicknames.
func v333ParseGroupMemberNicknames(ext []byte, allowedUsernames map[string]bool) map[string]string {
	allowed := map[string]bool{}
	for v := range allowedUsernames {
		if s := pystr.Strip(v); s != "" {
			allowed[s] = true
		}
	}
	if len(ext) == 0 || len(allowed) == 0 {
		return map[string]string{}
	}
	top, err := v333LengthFields(ext)
	if err != nil {
		return map[string]string{}
	}
	result := map[string]string{}
	for _, f := range top {
		if f.no != 1 {
			continue
		}
		member, err := v333LengthFields(f.data)
		if err != nil {
			continue
		}
		username := ""
		nickname := ""
		for _, mf := range member {
			if mf.no != 1 && mf.no != 2 {
				continue
			}
			if !utf8.Valid(mf.data) {
				continue
			}
			text := string(mf.data)
			if mf.no == 1 {
				username = pystr.Strip(text)
			} else {
				nickname = v333CleanGroupNickname(text)
			}
		}
		if allowed[username] && nickname != "" {
			result[username] = nickname
		}
	}
	return result
}

func (db *MessageDb) contactDBPath() string {
	if p, ok := db.backend.ContactDBPath(); ok {
		return p
	}
	return db.backend.Path("contact/contact.db")
}

func (db *MessageDb) loadGroupMemberNames() (map[string]map[string]string, error) {
	if !_V333_GROUP_NICKNAME_ENABLED {
		return map[string]map[string]string{}, nil
	}
	path := db.contactDBPath()
	if path == "" {
		return map[string]map[string]string{}, nil
	}
	conn, err := pyrt.OpenSQLite(path)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	type room struct {
		id       int64
		username string
		ext      []byte
	}
	var rooms []room
	rows, err := conn.Query("SELECT id, username, ext_buffer FROM chat_room WHERE username LIKE '%@chatroom'")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var r room
		var username sql.NullString
		var ext any
		if err := rows.Scan(&r.id, &username, &ext); err != nil {
			rows.Close()
			return nil, err
		}
		r.username = username.String
		switch x := ext.(type) {
		case []byte:
			r.ext = x
		case string:
			r.ext = []byte(x)
		}
		rooms = append(rooms, r)
	}
	rows.Close()
	membersByRoom := map[int64]map[string]bool{}
	mrows, err := conn.Query("SELECT m.room_id, c.username FROM chatroom_member AS m JOIN contact AS c ON c.id = m.member_id")
	if err != nil {
		return nil, err
	}
	for mrows.Next() {
		var roomID int64
		var member sql.NullString
		if err := mrows.Scan(&roomID, &member); err != nil {
			mrows.Close()
			return nil, err
		}
		m := pystr.Strip(member.String)
		if m == "" {
			continue
		}
		if membersByRoom[roomID] == nil {
			membersByRoom[roomID] = map[string]bool{}
		}
		membersByRoom[roomID][m] = true
	}
	mrows.Close()
	result := map[string]map[string]string{}
	memberIDs := map[string][]string{}
	for _, r := range rooms {
		username := pystr.Strip(r.username)
		if username == "" {
			continue
		}
		members := membersByRoom[r.id]
		result[username] = v333ParseGroupMemberNicknames(r.ext, members)
		ids := make([]string, 0, len(members))
		for m := range members {
			ids = append(ids, m)
		}
		sort.Strings(ids)
		memberIDs[username] = ids
	}
	db.cacheLock.Lock()
	db.v3171MemberIDsByChat = memberIDs
	db.cacheLock.Unlock()
	return result, nil
}

// CurrentJoinedChatrooms is MessageDb.current_joined_chatrooms.
func (db *MessageDb) CurrentJoinedChatrooms(names map[string]string) (map[string]string, error) {
	path := db.contactDBPath()
	if path == "" {
		return map[string]string{}, nil
	}
	if names == nil {
		names = db.Names()
	}
	conn, err := pyrt.OpenSQLite(path)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	rows, err := conn.Query("SELECT c.username, c.nick_name, c.remark FROM contact AS c " +
		"JOIN chat_room AS r ON r.username = c.username " +
		"WHERE c.username LIKE '%@chatroom' " +
		"AND COALESCE(c.delete_flag, 0) = 0 " +
		"AND COALESCE(c.is_in_chat_room, 0) = 1")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := map[string]string{}
	for rows.Next() {
		var username, nick, remark sql.NullString
		if err := rows.Scan(&username, &nick, &remark); err != nil {
			return nil, err
		}
		u := pystr.Strip(username.String)
		if u == "" {
			continue
		}
		result[u] = pystr.Strip(pyrt.OrStr(pyrt.OrStr(names[u], nick.String), remark.String))
	}
	return result, rows.Err()
}

// GroupMemberDisplay is MessageDb.group_member_display.
func (db *MessageDb) GroupMemberDisplay(chatUsername, senderUsername string, names map[string]string) string {
	chatUsername = pystr.Strip(chatUsername)
	senderUsername = pystr.Strip(senderUsername)
	if senderUsername == "" {
		return ""
	}
	db.cacheLock.Lock()
	groupName := pystr.Strip(db.groupMemberNamesByChat[chatUsername][senderUsername])
	db.cacheLock.Unlock()
	if groupName != "" {
		return groupName
	}
	if names == nil {
		names = db.Names()
	}
	v, ok := names[senderUsername]
	if !ok {
		v = senderUsername
	}
	return pystr.Strip(pyrt.OrStr(v, senderUsername))
}
