package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestErrorStringPiecesWholeAndModelList(t *testing.T) {
	pe := InvalidRequest("bad field", "model")
	if got := pe.Error(); !strings.Contains(got, "bad field") || !strings.Contains(got, CodeInvalidRequest) {
		t.Fatalf("Error() = %q", got)
	}
	p := Whole([]byte(`{"a":1}`))
	if p.Len() != 7 || string(p.Bytes()) != `{"a":1}` {
		t.Fatalf("Whole: len=%d bytes=%q", p.Len(), p.Bytes())
	}
	out := ModelList([]string{"b", "a"}, 1700000000, "tracer")
	var parsed struct {
		Object string `json:"object"`
		Data   []struct {
			ID      string `json:"id"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("ModelList invalid JSON: %v %s", err, out)
	}
	if parsed.Object != "list" || len(parsed.Data) != 2 || parsed.Data[0].OwnedBy != "tracer" {
		t.Fatalf("ModelList: %+v", parsed)
	}
}
