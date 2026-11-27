package reqctx

import (
	"strings"
	"testing"
)

// A key's limits are read once per snapshot; anything the parser does not understand is refused, so a typo
// never silently means "no limit" (the caller then leaves the key out, R-d).
func TestParseLimitsReadsAndRefuses(t *testing.T) {
	for _, in := range []string{"", "  ", "{}", "null"} {
		if l, err := ParseLimits([]byte(in)); err != nil || l.RPM != 0 || l.TPM != 0 || l.Concurrency != 0 || l.Models != nil {
			t.Errorf("%q: %+v %v, want no limit", in, l, err)
		}
	}
	l, err := ParseLimits([]byte(`{"rpm":60,"tpm":100000,"concurrency":5,"models":{"m":{"rpm":10,"tpm":1}}}`))
	if err != nil || l.RPM != 60 || l.TPM != 100000 || l.Concurrency != 5 || l.Models["m"].RPM != 10 || l.Models["m"].TPM != 1 {
		t.Fatalf("%+v %v", l, err)
	}
	for _, c := range []struct{ in, want string }{
		{`{"rmp":60}`, "unknown field"},
		{`{"rpm":-1}`, "negative"},
		{`{"tpm":-1}`, "negative"},
		{`{"concurrency":-1}`, "negative"},
		{`{"rpm":1.5}`, "limits"},
		{`{"rpm":"60"}`, "limits"},
		{`[1]`, "limits"},
		{`{"models":{"":{"rpm":1}}}`, "empty model name"},
		{`{"models":{"m":{"rpm":-1}}}`, `model "m"`},
		{`{"models":{"m":{"models":{}}}}`, "models cannot have models"},
		{`{"models":{"m":{"models":{"n":{"rpm":1}}}}}`, "models cannot have models"},
		{`{"models":{"m":{"concurrency":-2}}}`, "negative"},
	} {
		l, err := ParseLimits([]byte(c.in))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.in, err, c.want)
		}
		if l.RPM != 0 || l.Models != nil {
			t.Errorf("%s: a refused parse returned limits %+v", c.in, l)
		}
	}
}

// BUG-89: ParseLimits stopped after the first JSON value and ignored trailing data.
func TestBUG89ParseLimitsRejectsTrailingData(t *testing.T) {
	for _, in := range []string{`{"rpm":10}}`, `{"rpm":10}{"rpm":20}`, `{"rpm":10} trailing`, `null {}`} {
		if _, err := ParseLimits([]byte(in)); err == nil {
			t.Errorf("ParseLimits accepted trailing data: %s", in)
		}
	}
}
