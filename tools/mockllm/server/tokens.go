package server

import (
	"encoding/json"
	"hash/fnv"
	"strings"
)

// Token counting is deterministic and dependency-free (D-38): ⌈UTF-8 bytes ÷ 4⌉ per text, plus a
// fixed overhead per message for the chat template. Usage reported by the mock is exact by
// definition, so billing can be checked against it.
const perMessageTokens = 4

func countTokens(text string) int { return (len(text) + 3) / 4 }

type chatMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	Name       string          `json:"name,omitempty"`
}

// messageText extracts the text of a message: a string, or an array of parts with "text".
// Tool calls count as their JSON text.
func messageText(m chatMessage) string {
	var b strings.Builder
	if len(m.Content) > 0 {
		var s string
		if json.Unmarshal(m.Content, &s) == nil {
			b.WriteString(s)
		} else {
			var parts []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			if json.Unmarshal(m.Content, &parts) == nil {
				for _, p := range parts {
					b.WriteString(p.Text)
				}
			}
		}
	}
	if len(m.ToolCalls) > 0 {
		b.Write(m.ToolCalls)
	}
	return b.String()
}

// prompt renders the messages like a chat template would, so identical prefixes give identical
// bytes (and therefore identical prefix-cache blocks), and returns its token count.
func prompt(msgs []chatMessage) (text string, tokens int) {
	var b strings.Builder
	for _, m := range msgs {
		b.WriteString("<|")
		b.WriteString(m.Role)
		b.WriteString("|>")
		b.WriteString(messageText(m))
		tokens += perMessageTokens
	}
	text = b.String()
	return text, tokens + countTokens(text)
}

// blockHashes returns one cumulative hash per full block of blockSize tokens (4 bytes per token).
func blockHashes(text string, blockSize int) []uint64 {
	if blockSize <= 0 {
		return nil
	}
	step := blockSize * 4
	n := len(text) / step
	if n == 0 {
		return nil
	}
	out := make([]uint64, n)
	h := fnv.New64a()
	for i := range n {
		h.Write([]byte(text[i*step : (i+1)*step]))
		out[i] = h.Sum64()
	}
	return out
}

// Output text: every token is exactly 4 bytes, so countTokens(output) == completion tokens.
var words = [...]string{" ant", " bee", " cat", " dog", " elk", " fox", " gnu", " hen",
	" imp", " jay", " kea", " owl", " moa", " yak", " pug", " emu"}

func tokenText(i int) string { return words[i%len(words)] }
