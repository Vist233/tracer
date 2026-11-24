package protocol

import (
	"encoding/json"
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

// Apply returns the body to send upstream. With nothing to change it returns the original slice
// (no copy). Otherwise it copies the body once, splicing the edits at the positions recorded by
// ParseChat: a value is replaced where its key exists, a member is inserted before the closing
// brace where it does not. Nothing is decoded or re-encoded, so fields the gateway does not know
// (tools, new parameters) and number formats pass through exactly.
func (c *Chat) Apply(r Rewrite) []byte {
	var edits []edit
	if r.Model != "" && r.Model != c.Model {
		q, _ := json.Marshal(r.Model)
		edits = append(edits, edit{c.ModelSpan.Start, c.ModelSpan.End, q})
	}
	if r.IncludeUsage && c.Stream && !c.IncludeUsage {
		switch {
		case c.IncludeUsageSpan.Present(): // "include_usage": false → true
			edits = append(edits, edit{c.IncludeUsageSpan.Start, c.IncludeUsageSpan.End, []byte("true")})
		case c.StreamOptions.Present(): // stream_options without include_usage: add it first
			sep := ","
			if c.StreamOptionsKeys == 0 {
				sep = ""
			}
			edits = append(edits, edit{c.StreamOptionsOpen, c.StreamOptionsOpen, []byte(`"include_usage":true` + sep)})
		case c.StreamOptionsNull.Present(): // "stream_options": null → the object, in place
			edits = append(edits, edit{c.StreamOptionsNull.Start, c.StreamOptionsNull.End, []byte(`{"include_usage":true}`)})
		default: // no stream_options: add the member before the closing brace
			edits = append(edits, edit{c.Close, c.Close, []byte(`,"stream_options":{"include_usage":true}`)})
		}
	}
	if len(edits) == 0 {
		return c.Body
	}
	sort.Slice(edits, func(i, j int) bool { return edits[i].at < edits[j].at })
	size := len(c.Body)
	for _, e := range edits {
		size += len(e.text) - (e.end - e.at)
	}
	out := make([]byte, 0, size)
	pos := 0
	for _, e := range edits {
		out = append(out, c.Body[pos:e.at]...)
		out = append(out, e.text...)
		pos = e.end
	}
	return append(out, c.Body[pos:]...)
}
