// Message store: where the reader reports the names it learns (db_reader.py
// calls core.update_name_map and friends directly).
package store

import "sync"

// NameSink receives the contact names, group nicknames and group member
// lists the reader learns, so the rest of the bot can label senders. The
// bot installs it at start; until then the updates are dropped.
type NameSink struct {
	Names            func(names map[string]string)
	GroupMemberNames func(chatName string, names map[string]string)
	GroupMemberIDs   func(chatName string, wxids []string)
}

var (
	nameSinkMu sync.RWMutex
	nameSinkFn NameSink
)

// SetNameSink installs the receiver of name updates.
func SetNameSink(s NameSink) {
	nameSinkMu.Lock()
	nameSinkFn = s
	nameSinkMu.Unlock()
}

func currentNameSink() NameSink {
	nameSinkMu.RLock()
	defer nameSinkMu.RUnlock()
	return nameSinkFn
}

func noteNames(names map[string]string) {
	if f := currentNameSink().Names; f != nil {
		f(names)
	}
}

func noteGroupMemberNames(chatName string, names map[string]string) {
	if f := currentNameSink().GroupMemberNames; f != nil {
		f(chatName, names)
	}
}

func noteGroupMemberIDs(chatName string, wxids []string) {
	if f := currentNameSink().GroupMemberIDs; f != nil {
		f(chatName, wxids)
	}
}
