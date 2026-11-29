package protocol

import "testing"

func opening(t *testing.T, body string) string {
	t.Helper()
	c, perr := ParseChat([]byte(body))
	if perr != nil {
		t.Fatal(perr)
	}
	if !c.Opening.Present() {
		return ""
	}
	return body[c.Opening.Start:c.Opening.End]
}

// The opening is the messages up to and including the first user message: every later turn of the same
// conversation repeats it byte for byte, so it identifies the conversation.
func TestTheOpeningIsRepeatedByEveryTurn(t *testing.T) {
	turn1 := `{"model":"m","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"task A"}]}`
	turn2 := `{"model":"m","stream":true,"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"task A"},{"role":"assistant","content":"ok"},{"role":"user","content":"more"}]}`
	other := `{"model":"m","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"task B"}]}`
	o1, o2, o3 := opening(t, turn1), opening(t, turn2), opening(t, other)
	if o1 == "" || o1 != o2 {
		t.Fatalf("turns differ: %q vs %q", o1, o2)
	}
	if o1 == o3 {
		t.Fatalf("different conversations share an opening: %q", o1)
	}
	if want := `{"role":"system","content":"be brief"},{"role":"user","content":"task A"}`; o1 != want {
		t.Fatalf("opening %q, want %q", o1, want)
	}
}

// Without a system message the opening is the first user message alone; without any user message there
// is none.
func TestOpeningEdges(t *testing.T) {
	if got := opening(t, `{"model":"m","messages":[ {"role":"user","content":"hi"} ,{"role":"assistant","content":"x"}]}`); got != `{"role":"user","content":"hi"}` {
		t.Fatalf("%q", got)
	}
	if got := opening(t, `{"model":"m","messages":[{"role":"system","content":"s"}]}`); got != "" {
		t.Fatalf("no user message: %q", got)
	}
}
