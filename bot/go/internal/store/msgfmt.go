// Port of bot/chatwarden/msgfmt.py.
package store

import (
	"database/sql"
	"fmt"
	"strings"

	"wxchatwarden/bot/internal/pyrt"

	"github.com/klauspost/compress/zstd"

	"wxchatwarden/bot/internal/etree"
	"wxchatwarden/bot/internal/pyre"
	"wxchatwarden/bot/internal/pystr"
)

const (
	_ZSTD_COMPRESSED = 4
	_XML_MAX_CHARS   = 20000
)

var (
	_XML_FORBIDDEN = pyre.MustCompile(`<!DOCTYPE|<!ENTITY`, pyre.I)
	_SPACES        = pyre.MustCompile(`\s+`)
	_TAGS          = pyre.MustCompile(`<[^>]+>`)
)

var _TYPE_LABELS = map[int]string{
	1:     "文本",
	3:     "图片",
	34:    "语音",
	42:    "名片",
	43:    "视频",
	47:    "表情",
	48:    "位置",
	49:    "链接/文件",
	50:    "通话",
	10000: "系统",
	10002: "撤回",
}

var _PLACEHOLDERS = map[int]string{
	3:  "[图片]",
	43: "[视频]",
	34: "[语音]",
	47: "[表情]",
}

var _CALL_STATUS = map[string]string{
	"Canceled":             "已取消",
	"Line busy":            "对方忙线",
	"Call not answered":    "未接听",
	"Call wasn't answered": "未接听",
}

var _MINI_PROGRAM_TYPES = map[int]bool{33: true, 36: true, 44: true}

// SplitType is msgfmt.split_type.
func SplitType(value int64) (int64, int64) {
	if value > 0xFFFFFFFF {
		return value & 0xFFFFFFFF, value >> 32
	}
	return value, 0
}

// FormatMsgType is msgfmt.format_msg_type.
func FormatMsgType(value int64) string {
	base, _ := SplitType(value)
	if label, ok := _TYPE_LABELS[int(base)]; ok && int64(int(base)) == base {
		return label
	}
	return fmt.Sprintf("type=%d", value)
}

var zstdDecoder, _ = zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))

// Body is a stored message body as SQLite returned it: TEXT or BLOB.
type Body struct {
	Text   string
	Bytes  []byte
	IsBlob bool
	Null   bool
}

func BodyOf(v any) Body {
	switch x := v.(type) {
	case nil:
		return Body{Null: true}
	case string:
		return Body{Text: x}
	case []byte:
		return Body{Bytes: x, IsBlob: true}
	default:
		return Body{Text: fmt.Sprint(x)}
	}
}

// DecompressContent is msgfmt.decompress_content; ok is false for None.
func DecompressContent(content Body, compression int64) (string, bool) {
	if content.Null {
		return "", false
	}
	if content.IsBlob {
		if compression == _ZSTD_COMPRESSED {
			raw, err := zstdDecoder.DecodeAll(content.Bytes, nil)
			if err != nil {
				return "", false
			}
			return pystr.ValidUTF8(raw), true
		}
		return pystr.ValidUTF8(content.Bytes), true
	}
	return content.Text, true
}

// loadName2IDMaps is msgfmt.load_name2id_maps.
func loadName2IDMaps(conn *sql.DB) map[int64]string {
	mapping := map[int64]string{}
	rows, err := conn.Query("SELECT rowid, user_name FROM Name2Id")
	if err != nil {
		return mapping
	}
	defer rows.Close()
	for rows.Next() {
		var rowid int64
		var username sql.NullString
		if rows.Scan(&rowid, &username) != nil {
			continue
		}
		if username.String != "" {
			mapping[rowid] = username.String
		}
	}
	return mapping
}

func _squash(text string) string {
	if text == "" {
		return ""
	}
	return pystr.Strip(_SPACES.Sub(" ", text))
}

func _xml_root(content string) *etree.Element {
	if content == "" || pystr.Len(content) > _XML_MAX_CHARS || _XML_FORBIDDEN.Has(content) {
		return nil
	}
	root, err := etree.FromString(content)
	if err != nil {
		return nil
	}
	return root
}

func _to_int(value string, fallback int64) int64 {
	if n, ok := pystr.Atoi(value); ok {
		return int64(n)
	}
	return fallback
}

func _app_text(content string, localType int64) (string, bool) {
	if content == "" || !strings.Contains(content, "<appmsg") {
		return "", false
	}
	root := _xml_root(content)
	if root == nil {
		return "", false
	}
	app := root.Find(".//appmsg")
	if app == nil {
		return "", false
	}
	_, subType := SplitType(localType)
	title := _squash(app.Text0("title"))
	kind := _to_int(pystr.Strip(app.Text0("type")), subType)

	if kind == 57 {
		quoted := ""
		quotedFrom := ""
		if ref := app.Find(".//refermsg"); ref != nil {
			quotedFrom = pystr.Strip(ref.Text0("displayname"))
			quoted = _squash(_TAGS.Sub("", ref.Text0("content")))
		}
		if pystr.Len(quoted) > 160 {
			quoted = pystr.Head(quoted, 160) + "..."
		}
		text := pyrt.OrStr(title, "[引用消息]")
		if quoted != "" {
			lead := "回复: "
			if quotedFrom != "" {
				lead = "回复 " + quotedFrom + ": "
			}
			text += "\n  ↳ " + lead + quoted
		}
		return text, true
	}
	label := "[链接/文件]"
	switch {
	case kind == 6:
		label = "[文件]"
	case kind == 5:
		label = "[链接]"
	case _MINI_PROGRAM_TYPES[int(kind)]:
		label = "[小程序]"
	}
	if title != "" {
		return label + " " + title, true
	}
	return label, true
}

func _call_text(content string) (string, bool) {
	if content == "" || !strings.Contains(content, "<voip") {
		return "", false
	}
	root := _xml_root(content)
	if root == nil {
		return "[通话]", true
	}
	status := _squash(root.Text0(".//msg"))
	if status == "" {
		return "[通话]", true
	}
	if strings.HasPrefix(status, "Duration:") {
		length := pystr.Strip(pystr.SplitN(status, ":", 1)[1])
		if length != "" {
			return "[通话] 通话时长 " + length, true
		}
		return "[通话]", true
	}
	if v, ok := _CALL_STATUS[status]; ok {
		return "[通话] " + v, true
	}
	return "[通话] " + status, true
}

// formatMessageTextBase is msgfmt.format_message_text: it returns the group
// sender prefix and the display text. content is the decoded body text;
// isBytes marks a body that could not be decoded to text.
func formatMessageTextBase(localType int64, content string, present bool, isBytes bool, isGroup bool) (string, string) {
	sender := ""
	text := ""
	switch {
	case !present:
		text = ""
	case isBytes:
		text = "(二进制内容)"
	default:
		text = content
		if isGroup && strings.Contains(content, ":\n") {
			parts := strings.SplitN(content, ":\n", 2)
			sender, text = parts[0], parts[1]
		}
	}

	base, _ := SplitType(localType)
	if p, ok := _PLACEHOLDERS[int(base)]; ok {
		return sender, p
	}
	switch base {
	case 1:
		return sender, text
	case 50:
		if t, ok := _call_text(text); ok && t != "" {
			return sender, t
		}
		return sender, "[通话]"
	case 49:
		if t, ok := _app_text(text, localType); ok && t != "" {
			return sender, t
		}
		return sender, "[链接/文件]"
	case 10000:
		if present && !isBytes && strings.Contains(content, "revokemsg") {
			if root := _xml_root(content); root != nil {
				if revoked := root.Text0(".//content"); revoked != "" {
					return "", "[撤回] " + revoked
				}
			}
		}
		label := FormatMsgType(localType)
		if text != "" {
			return sender, "[" + label + "] " + text
		}
		return sender, "[" + label + "]"
	case 10002:
		if text != "" {
			return "", "[撤回] " + text
		}
		return "", "[撤回]"
	}
	label := FormatMsgType(localType)
	if text != "" {
		return sender, "[" + label + "] " + text
	}
	return sender, "[" + label + "]"
}

// loadContactNames is msgfmt.load_contact_names.
func loadContactNames(path string) (map[string]string, error) {
	conn, err := pyrt.OpenSQLite(path)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	names := map[string]string{}
	var order []string
	rows, err := conn.Query("SELECT username, nick_name, remark FROM contact")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var username, nick, remark sql.NullString
		if err := rows.Scan(&username, &nick, &remark); err != nil {
			rows.Close()
			return nil, err
		}
		if _, seen := names[username.String]; !seen {
			order = append(order, username.String)
		}
		names[username.String] = pyrt.OrStr(pyrt.OrStr(remark.String, nick.String), username.String)
	}
	rows.Close()

	for _, username := range order {
		if !strings.Contains(username, "@chatroom") || names[username] != username {
			continue
		}
		var roomID int64
		if conn.QueryRow("SELECT id FROM contact WHERE username = ?", username).Scan(&roomID) != nil {
			continue
		}
		var memberIDs []any
		mrows, err := conn.Query("SELECT member_id FROM chatroom_member WHERE room_id = ?", roomID)
		if err != nil {
			continue
		}
		for mrows.Next() {
			var id int64
			if mrows.Scan(&id) == nil {
				memberIDs = append(memberIDs, id)
			}
		}
		mrows.Close()
		if len(memberIDs) == 0 {
			continue
		}
		marks := strings.TrimSuffix(strings.Repeat("?,", len(memberIDs)), ",")
		members, err := conn.Query("SELECT username, nick_name, remark FROM contact WHERE id IN ("+marks+")", memberIDs...)
		if err != nil {
			continue
		}
		var shown []string
		for members.Next() {
			var u, n, r sql.NullString
			if members.Scan(&u, &n, &r) != nil {
				continue
			}
			if len(shown) < 5 {
				shown = append(shown, pystr.Head(pyrt.OrStr(pyrt.OrStr(r.String, n.String), u.String), 10))
			}
		}
		members.Close()
		names[username] = strings.Join(shown, "、") + fmt.Sprintf(" (%d人)", len(memberIDs))
	}
	return names, nil
}
