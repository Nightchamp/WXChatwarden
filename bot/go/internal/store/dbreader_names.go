// Message store: where the reader reports the names it learns (db_reader.py
// calls core.update_name_map and friends directly).
package store

// NameSink receives the contact names, group nicknames and group member
// lists the reader learns, so the rest of the bot can label senders. The bot
// passes it to NewMessageDb; a nil callback drops that kind of update.
type NameSink struct {
	Names            func(names map[string]string)
	GroupMemberNames func(chatName string, names map[string]string)
	GroupMemberIDs   func(chatName string, wxids []string)
}

func (db *MessageDb) noteNames(names map[string]string) {
	if f := db.sink.Names; f != nil {
		f(names)
	}
}

func (db *MessageDb) noteGroupMemberNames(chatName string, names map[string]string) {
	if f := db.sink.GroupMemberNames; f != nil {
		f(chatName, names)
	}
}

func (db *MessageDb) noteGroupMemberIDs(chatName string, wxids []string) {
	if f := db.sink.GroupMemberIDs; f != nil {
		f(chatName, wxids)
	}
}
