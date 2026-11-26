package protocol

import (
	"encoding/json"
	"io"
	"sort"
)

// Rewrite says which edits the upstream request needs.
type Rewrite struct {
	Model        string // replace the model value (alias → upstream id); "" = keep
	IncludeUsage bool   // make sure stream_options.include_usage is true (P1-7)
}

type edit struct {
	at, end int    // replace body[at:end]; at == end inserts
	text    []byte // new bytes
}

// Apply is Pieces as one slice; with nothing to change it returns the original body without a copy.
func (c *Chat) Apply(r Rewrite) []byte {
	e := c.Edit()
	e.Rewrite(r)
	return e.Build().Bytes()
}

// Editor collects edits of a request. Nothing is decoded or re-encoded: members the gateway does not
// touch, unknown ones included, keep their exact bytes.
type Editor struct {
	c     *Chat
	edits []edit
	drop  map[int]bool
}

// Edit starts an edit of the request.
func (c *Chat) Edit() *Editor { return &Editor{c: c} }

// Rewrite adds the edits every channel needs.
func (e *Editor) Rewrite(r Rewrite) {
	c := e.c
	if r.Model != "" && r.Model != c.Model {
		q, _ := json.Marshal(r.Model)
		e.edits = append(e.edits, edit{c.ModelSpan.Start, c.ModelSpan.End, q})
	}
	if r.IncludeUsage && c.Stream && !c.IncludeUsage {
		switch {
		case c.IncludeUsageSpan.Present(): // "include_usage": false → true
			e.edits = append(e.edits, edit{c.IncludeUsageSpan.Start, c.IncludeUsageSpan.End, []byte("true")})
		case c.StreamOptions.Present(): // stream_options without include_usage: add it first
			sep := ","
			if c.StreamOptionsKeys == 0 {
				sep = ""
			}
			e.edits = append(e.edits, edit{c.StreamOptionsOpen, c.StreamOptionsOpen, []byte(`"include_usage":true` + sep)})
		case c.StreamOptionsNull.Present(): // "stream_options": null → the object, in place
			e.edits = append(e.edits, edit{c.StreamOptionsNull.Start, c.StreamOptionsNull.End, []byte(`{"include_usage":true}`)})
		default: // no stream_options: add the member before the closing brace
			e.Add("stream_options", []byte(`{"include_usage":true}`))
		}
	}
}

// Set replaces member i's value with JSON text.
func (e *Editor) Set(i int, json []byte) {
	m := e.c.members[i]
	e.edits = append(e.edits, edit{int(m.ValStart), int(m.ValEnd), json})
}

// Rename replaces member i's key.
func (e *Editor) Rename(i int, key string) {
	m := e.c.members[i]
	q, _ := json.Marshal(key)
	e.edits = append(e.edits, edit{int(m.KeyStart), int(m.KeyEnd), q})
}

// Drop removes member i.
func (e *Editor) Drop(i int) {
	if e.drop == nil {
		e.drop = map[int]bool{}
	}
	e.drop[i] = true
}

// Add appends a member. The body always has members (model, messages), so a comma is always right.
func (e *Editor) Add(key string, json []byte) {
	q := make([]byte, 0, len(key)+len(json)+4)
	q = append(q, ',', '"')
	q = append(q, key...)
	q = append(q, '"', ':')
	e.edits = append(e.edits, edit{e.c.Close, e.c.Close, append(q, json...)})
}

// PrependMessage puts a message (a JSON object) first in messages, which is never empty after parsing.
func (e *Editor) PrependMessage(msg []byte) {
	i, n := e.c.Find("messages")
	if n != 1 {
		return
	}
	at := int(e.c.members[i].ValStart) + 1 // after '['
	e.edits = append(e.edits, edit{at, at, append(append([]byte{}, msg...), ',')})
}

// Build returns the edited body as pieces of the original and the new texts.
func (e *Editor) Build() Pieces {
	c := e.c
	var p Pieces
	if len(e.edits) == 0 && len(e.drop) == 0 {
		p.add(c.Body)
		return p
	}
	sort.SliceStable(e.edits, func(i, j int) bool { return e.edits[i].at < e.edits[j].at })
	next := 0
	emit := func(a, b int) { // c.Body[a:b] with the edits that fall inside it
		for ; next < len(e.edits) && e.edits[next].at < a; next++ { // edits of dropped members
		}
		for ; next < len(e.edits) && e.edits[next].at < b; next++ {
			ed := e.edits[next]
			p.add(c.Body[a:ed.at])
			p.add(ed.text)
			a = ed.end
		}
		p.add(c.Body[a:b])
	}
	if len(e.drop) == 0 {
		emit(0, len(c.Body))
		return p
	}
	m := c.members
	emit(0, int(m[0].KeyStart))
	first := true
	for i := 0; i < len(m); i++ {
		if e.drop[i] {
			continue
		}
		j := i
		for j+1 < len(m) && !e.drop[j+1] {
			j++
		}
		if !first {
			p.add(comma)
		}
		first = false
		emit(int(m[i].KeyStart), int(m[j].ValEnd))
		i = j
	}
	emit(int(m[len(m)-1].ValEnd), len(c.Body))
	return p
}

var comma = []byte(",")

// Pieces is a body made of slices that are never copied together: parts of the received body and a few
// short new texts. It is read into the connection as it is sent, and can be read again for a retry.
type Pieces struct {
	parts [][]byte
	n     int
}

// Whole is a body of one piece.
func Whole(b []byte) Pieces { return Pieces{parts: [][]byte{b}, n: len(b)} }

func (p *Pieces) add(b []byte) {
	if len(b) == 0 {
		return
	}
	if p.parts == nil {
		p.parts = make([][]byte, 0, 8)
	}
	p.parts = append(p.parts, b)
	p.n += len(b)
}

// Len is the number of bytes.
func (p Pieces) Len() int { return p.n }

// Bytes joins the pieces; a single piece is returned as it is.
func (p Pieces) Bytes() []byte {
	if len(p.parts) == 1 {
		return p.parts[0]
	}
	out := make([]byte, 0, p.n)
	for _, b := range p.parts {
		out = append(out, b...)
	}
	return out
}

// Reader reads the body from the start; each call is independent.
func (p Pieces) Reader() io.Reader { return &piecesReader{parts: p.parts} }

type piecesReader struct {
	parts [][]byte
	off   int
}

func (r *piecesReader) Read(b []byte) (n int, err error) {
	for n < len(b) && len(r.parts) > 0 {
		k := copy(b[n:], r.parts[0][r.off:])
		n += k
		if r.off += k; r.off == len(r.parts[0]) {
			r.parts, r.off = r.parts[1:], 0
		}
	}
	if n == 0 && len(r.parts) == 0 {
		return 0, io.EOF
	}
	return n, nil
}
