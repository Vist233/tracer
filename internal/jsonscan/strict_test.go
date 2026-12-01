package jsonscan

import (
	"errors"
	"strings"
	"testing"
)

func TestDecodeStrictRefusesUnknownFieldsAndTrailingData(t *testing.T) {
	type T struct {
		A int `json:"a"`
	}
	for _, c := range []struct {
		in string
		ok bool
	}{
		{`{"a":1}`, true},
		{"  {\"a\":1}\n", true},
		{`{"a":1,"b":2}`, false},
		{`{"a":1}}`, false},
		{`{"a":1}]`, false},
		{`{"a":1} {"a":2}`, false},
		{`{"a":1} x`, false},
		{``, false},
	} {
		var v T
		err := DecodeStrict(strings.NewReader(c.in), &v)
		if (err == nil) != c.ok {
			t.Errorf("%q: err = %v, want ok=%v", c.in, err, c.ok)
		}
	}
	var v T
	if err := DecodeStrict(strings.NewReader(`{"a":1}}`), &v); !errors.Is(err, ErrTrailing) {
		t.Fatalf("stray brace: %v", err)
	}
}
