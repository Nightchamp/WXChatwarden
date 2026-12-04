// Package etree is a small ElementTree work-alike for the XML the bot reads
// from message bodies. It follows Python's xml.etree.ElementTree for the
// parts the bot uses: fromstring, find/findall/findtext with "tag", "a/b"
// and ".//tag" paths, iter, text, tail and attributes.
package etree

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"strings"
)

// Element is one XML element.
type Element struct {
	Tag      string
	Attrib   map[string]string
	Text     string
	HasText  bool
	Tail     string
	Children []*Element
}

// ErrParse is returned for input Python's parser would reject.
var ErrParse = errors.New("etree: parse error")

// FromString parses a complete document like ET.fromstring.
func FromString(s string) (*Element, error) {
	dec := xml.NewDecoder(strings.NewReader(s))
	dec.Strict = true
	dec.CharsetReader = func(label string, input io.Reader) (io.Reader, error) {
		switch strings.ToLower(label) {
		case "utf-8", "utf8", "us-ascii", "ascii":
			return input, nil
		}
		return nil, ErrParse
	}
	var stack []*Element
	var root *Element
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, ErrParse
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if root != nil && len(stack) == 0 {
				return nil, ErrParse // junk after document element
			}
			el := &Element{Tag: name(t.Name), Attrib: map[string]string{}}
			for _, a := range t.Attr {
				if a.Name.Space == "xmlns" || (a.Name.Space == "" && a.Name.Local == "xmlns") {
					continue
				}
				el.Attrib[name(a.Name)] = a.Value
			}
			if len(stack) > 0 {
				parent := stack[len(stack)-1]
				parent.Children = append(parent.Children, el)
			} else {
				root = el
			}
			stack = append(stack, el)
		case xml.EndElement:
			if len(stack) == 0 {
				return nil, ErrParse
			}
			stack = stack[:len(stack)-1]
		case xml.CharData:
			text := string(t)
			if len(stack) == 0 {
				if strings.TrimSpace(text) != "" {
					return nil, ErrParse
				}
				continue
			}
			cur := stack[len(stack)-1]
			if n := len(cur.Children); n > 0 {
				cur.Children[n-1].Tail += text
			} else {
				cur.Text += text
				cur.HasText = true
			}
		case xml.Directive:
			return nil, ErrParse
		}
	}
	if root == nil || len(stack) != 0 {
		return nil, ErrParse
	}
	return root, nil
}

func name(n xml.Name) string {
	if n.Space != "" {
		return "{" + n.Space + "}" + n.Local
	}
	return n.Local
}

// Get is element.get(key).
func (e *Element) Get(key string) string { return e.Attrib[key] }

// Iter is element.iter(): the element and every descendant in document
// order.
func (e *Element) Iter() []*Element {
	out := []*Element{e}
	for _, c := range e.Children {
		out = append(out, c.Iter()...)
	}
	return out
}

// IterTag is element.iter(tag).
func (e *Element) IterTag(tag string) []*Element {
	var out []*Element
	for _, el := range e.Iter() {
		if el.Tag == tag {
			out = append(out, el)
		}
	}
	return out
}

// FindAll is element.findall(path).
func (e *Element) FindAll(path string) []*Element {
	steps, descendant := parsePath(path)
	if len(steps) == 0 {
		return nil
	}
	current := []*Element{e}
	for i, step := range steps {
		var next []*Element
		for _, el := range current {
			if i == 0 && descendant {
				for _, d := range el.Iter()[1:] {
					if match(d, step) {
						next = append(next, d)
					}
				}
				continue
			}
			for _, c := range el.Children {
				if match(c, step) {
					next = append(next, c)
				}
			}
		}
		current = dedupe(next)
	}
	return current
}

// Find is element.find(path); nil when there is no match.
func (e *Element) Find(path string) *Element {
	all := e.FindAll(path)
	if len(all) == 0 {
		return nil
	}
	return all[0]
}

// FindText is element.findtext(path): ok is false where Python returns
// None; an element without text gives "" and true.
func (e *Element) FindText(path string) (string, bool) {
	el := e.Find(path)
	if el == nil {
		return "", false
	}
	return el.Text, true
}

// Text0 is element.findtext(path) or "".
func (e *Element) Text0(path string) string {
	t, _ := e.FindText(path)
	return t
}

func match(el *Element, step string) bool { return step == "*" || el.Tag == step }

func parsePath(path string) ([]string, bool) {
	path = strings.TrimSpace(path)
	descendant := false
	switch {
	case strings.HasPrefix(path, ".//"):
		descendant = true
		path = path[3:]
	case strings.HasPrefix(path, "./"):
		path = path[2:]
	}
	var steps []string
	for _, s := range strings.Split(path, "/") {
		if s != "" && s != "." {
			steps = append(steps, s)
		}
	}
	return steps, descendant
}

func dedupe(in []*Element) []*Element {
	seen := map[*Element]bool{}
	out := in[:0]
	for _, el := range in {
		if !seen[el] {
			seen[el] = true
			out = append(out, el)
		}
	}
	return out
}

// ToString serializes an element like ET.tostring(el, encoding="unicode").
func ToString(e *Element) string {
	var b bytes.Buffer
	write(&b, e)
	return b.String()
}

func write(b *bytes.Buffer, e *Element) {
	b.WriteByte('<')
	b.WriteString(e.Tag)
	for k, v := range e.Attrib {
		b.WriteString(" " + k + "=\"")
		xml.EscapeText(b, []byte(v))
		b.WriteByte('"')
	}
	if !e.HasText && len(e.Children) == 0 {
		b.WriteString(" />")
	} else {
		b.WriteByte('>')
		xml.EscapeText(b, []byte(e.Text))
		for _, c := range e.Children {
			write(b, c)
		}
		b.WriteString("</" + e.Tag + ">")
	}
	xml.EscapeText(b, []byte(e.Tail))
}
