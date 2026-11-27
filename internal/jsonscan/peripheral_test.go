package jsonscan

import (
	"strings"
	"testing"
)

func TestKindStringResetAndNull(t *testing.T) {
	want := []string{"invalid", "string", "number", "object", "array", "true", "false", "null"}
	for i, w := range want {
		if got := Kind(i).String(); got != w {
			t.Errorf("Kind(%d).String() = %q, want %q", i, got, w)
		}
	}
	s := New([]byte(`{"a":null,"b":1}`))
	if err := s.Object(); err != nil {
		t.Fatal(err)
	}
	k, ok, _, err := s.Key()
	if err != nil || !ok || string(k) != "a" {
		t.Fatalf("key a: %q %v %v", k, ok, err)
	}
	if err := s.Null(); err != nil {
		t.Fatalf("Null: %v", err)
	}
	// Reset reuses the scanner on a new document with invalid null.
	s.Reset([]byte(`null`))
	if err := s.Null(); err != nil {
		t.Fatalf("Reset valid null: %v", err)
	}
	s.Reset([]byte(`nulx`))
	if err := s.Null(); err == nil || !strings.Contains(err.Error(), "invalid JSON") {
		t.Fatalf("invalid null: %v", err)
	}
	s.Reset([]byte(`123`))
	if err := s.Null(); err == nil {
		t.Fatal("Null accepted number")
	}
}
