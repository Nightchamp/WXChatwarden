package store

// Event is one message row as the reader hands it to the workers (the
// Python event dict). Workers attach their own annotations in Extra, as
// the Python code adds keys to the dict.
type Event struct {
	ChatName        string
	ChatUsername    string
	ChatDisplayName string
	TableName       string
	SourceDB        string
	LocalID         int64
	ServerID        int64
	LocalType       int64
	MsgType         string
	Timestamp       int64
	SenderUsername  string
	DBSenderWxid    string // "_db_sender_wxid": trusted provenance only
	SenderDisplay   string
	BotDisplayName  string
	Text            string
	RawContent      string
	MentionedWxids  []string
	IsImage         bool
	IsEmoticon      bool
	HasIsImage      bool

	Extra map[string]any
}

// Get returns an annotation.
func (e *Event) Get(key string) any {
	if e == nil || e.Extra == nil {
		return nil
	}
	return e.Extra[key]
}

// Set stores an annotation.
func (e *Event) Set(key string, value any) {
	if e.Extra == nil {
		e.Extra = map[string]any{}
	}
	e.Extra[key] = value
}

// Del removes an annotation.
func (e *Event) Del(key string) {
	if e.Extra != nil {
		delete(e.Extra, key)
	}
}

// Has reports whether an annotation is present.
func (e *Event) Has(key string) bool {
	if e == nil || e.Extra == nil {
		return false
	}
	_, ok := e.Extra[key]
	return ok
}

// GetString returns a string annotation or "".
func (e *Event) GetString(key string) string {
	s, _ := e.Get(key).(string)
	return s
}

// GetBool returns a bool annotation (Python truthiness of a bool value).
func (e *Event) GetBool(key string) bool {
	b, _ := e.Get(key).(bool)
	return b
}

// Copy is dict(event): a shallow copy with its own annotation map.
func (e *Event) Copy() *Event {
	c := *e
	if e.MentionedWxids != nil {
		c.MentionedWxids = append([]string{}, e.MentionedWxids...)
	}
	if e.Extra != nil {
		c.Extra = make(map[string]any, len(e.Extra))
		for k, v := range e.Extra {
			c.Extra[k] = v
		}
	}
	return &c
}
