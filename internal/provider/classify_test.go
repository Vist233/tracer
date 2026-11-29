package provider

import (
	"math"
	"net/http"
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)

// Bodies marked live were recorded from the real APIs on 2026-11-25 (ids removed).
func TestClassify(t *testing.T) {
	h := func(kv ...string) http.Header {
		x := http.Header{}
		for i := 0; i < len(kv); i += 2 {
			x.Set(kv[i], kv[i+1])
		}
		return x
	}
	in := func(d time.Duration) time.Time { return now.Add(d) }
	for _, c := range []struct {
		name   string
		f      Failure
		kind   Kind
		scope  Scope
		retry  time.Time
		profil string
	}{
		{"live deepseek wrong key", Failure{Status: 401, Body: []byte(`{"error":{"message":"Authentication Fails, Your api key: ****0000 is invalid","type":"authentication_error","code":"invalid_request_error"}}`)}, Auth, ScopeChannel, time.Time{}, ""},
		{"live deepseek wrong model", Failure{Status: 400, Body: []byte(`{"error":{"message":"The supported API model names are deepseek-flash, but you passed x.","type":"invalid_request_error","code":"invalid_request_error"}}`)}, Client, ScopeNone, time.Time{}, ""},
		{"live deepseek wrong parameter", Failure{Status: 422, Body: []byte(`{"error":{"message":"max_tokens: invalid value","type":"invalid_request_error","code":"invalid_request_error"}}`)}, Client, ScopeNone, time.Time{}, ""},
		{"live command code wrong key", Failure{Status: 401, Body: []byte(`{"error":{"message":"Invalid 'Authorization' header or token.","type":"authentication_error","code":"UNAUTHORIZED"}}`)}, Auth, ScopeChannel, time.Time{}, "commandcode"},
		{"live command code unknown model", Failure{Status: 400, Body: []byte(`{"error":{"message":"Model \"x\" is not supported on this endpoint.","type":"invalid_request_error","param":"model","code":"unsupported_model"}}`)}, Config, ScopeModel, time.Time{}, "commandcode"},
		{"live command code nested error", Failure{Status: 400, Body: []byte(`{"error":{"message":"{\"error\":{\"message\":\"temperature must be a number between 0 and 2.\",\"code\":\"invalid_temperature\"}}","type":"invalid_request_error","code":"invalid_request"}}`)}, Client, ScopeNone, time.Time{}, "commandcode"},
		{"live opencode plan missing", Failure{Status: 403, Body: []byte(`{"type":"error","error":{"type":"EntitlementError","message":"OpenCode Go subscription required."}}`)}, Auth, ScopeChannel, time.Time{}, ""},
		{"live opencode free limit", Failure{Status: 429, Body: []byte(`{"type":"error","error":{"type":"FreeUsageLimitError","message":"Free usage limit reached."}}`)}, Plan, ScopeChannel, time.Time{}, ""},
		{"documented command code content policy", Failure{Status: 403, Body: []byte(`{"error":{"code":"content_policy_refused","message":"m"}}`)}, Client, ScopeNone, time.Time{}, "commandcode"},
		{"documented command code model down", Failure{Status: 502, Body: []byte(`{"error":{"code":"model_temporarily_unavailable","message":"m"}}`)}, Overload, ScopeModel, time.Time{}, "commandcode"},
		{"documented command code plan too small", Failure{Status: 403, Body: []byte(`{"error":{"code":"upgrade_required","message":"m"}}`)}, Auth, ScopeChannel, time.Time{}, "commandcode"},
		{"command code window, words of its CLI", Failure{Status: 429, Body: []byte(`{"error":{"message":"You've reached your 5-hour usage limit. Resets in 2h 41m (3:00 PM).","type":"rate_limit_error"}}`)}, Plan, ScopeChannel, in(2*time.Hour + 41*time.Minute), "commandcode"},
		{"window in a header (opencode client)", Failure{Status: 429, Header: h("Retry-After", "61722"), Body: []byte(`{"error":{"type":"GoUsageLimitError","message":"m"}}`)}, Plan, ScopeChannel, in(61722 * time.Second), ""},
		{"rate that is back in hours is a window", Failure{Status: 429, Header: h("Retry-After", "7200")}, Plan, ScopeChannel, in(2 * time.Hour), ""},
		{"resetsAt, the latest of two windows", Failure{Status: 429, Body: []byte(`{"error":{"message":"usage limit","rolling":{"resetsAt":"2026-11-25T13:00:00Z"},"weekly":{"resetsAt":"2026-11-30T00:00:00.000Z"}}}`)}, Plan, ScopeChannel, time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC), ""},
		{"resetAt in milliseconds", Failure{Status: 429, Body: []byte(`{"error":{"message":"usage limit","resetAt":1795615200000}}`)}, Plan, ScopeChannel, time.UnixMilli(1795615200000), ""},
		{"plain 429", Failure{Status: 429}, Rate, ScopeModel, time.Time{}, ""},
		{"per minute, called a quota", Failure{Status: 429, Body: []byte(`{"error":{"message":"quota: too many tokens per minute, try again in 33s"}}`)}, Rate, ScopeModel, in(33 * time.Second), ""},
		{"seconds in a header", Failure{Status: 429, Header: h("Retry-After", "7")}, Rate, ScopeModel, in(7 * time.Second), ""},
		{"milliseconds in a header", Failure{Status: 429, Header: h("Retry-After-Ms", "250")}, Rate, ScopeModel, in(250 * time.Millisecond), ""},
		{"date in a header", Failure{Status: 503, Header: h("Retry-After", "Wed, 25 Nov 2026 12:05:00 GMT")}, Overload, ScopeModel, in(5 * time.Minute), ""},
		{"a past time is ignored", Failure{Status: 429, Header: h("Retry-After", "Wed, 25 Nov 2020 12:05:00 GMT")}, Rate, ScopeModel, time.Time{}, ""},
		{"an absurd time is ignored", Failure{Status: 429, Header: h("Retry-After", "99999999999999")}, Rate, ScopeModel, time.Time{}, ""},
		{"negative is ignored", Failure{Status: 429, Header: h("Retry-After", "-5")}, Rate, ScopeModel, time.Time{}, ""},
		{"overload believed for an hour only", Failure{Status: 503, Header: h("Retry-After", "7200")}, Overload, ScopeModel, time.Time{}, ""},
		{"no money", Failure{Status: 402, Body: []byte(`{"error":{"message":"Insufficient Balance"}}`)}, Money, ScopeChannel, time.Time{}, ""},
		{"no money as 429", Failure{Status: 429, Body: []byte(`{"error":{"message":"insufficient balance"}}`)}, Money, ScopeChannel, time.Time{}, ""},
		{"error inside a 200", Failure{Status: 200, Body: []byte(`{"error":{"message":"Rate limit reached on tokens per min (TPM)","type":"rate_limit_exceeded"}}`)}, Rate, ScopeModel, time.Time{}, ""},
		{"unknown error inside a 200", Failure{Status: 200, Body: []byte(`{"error":"boom"}`)}, Overload, ScopeModel, time.Time{}, ""},
		{"html from a proxy", Failure{Status: 502, Body: []byte(`<html>`)}, Overload, ScopeModel, time.Time{}, ""},
		{"redirect", Failure{Status: 302}, Overload, ScopeModel, time.Time{}, ""},
		{"no response", Failure{}, Overload, ScopeChannel, time.Time{}, ""},
		{"cut", Failure{Status: 200, Started: true}, Cut, ScopeModel, time.Time{}, ""},
		{"BUG-25: a limit after keep-alive began", Failure{Status: 429, Started: true, Header: h("Retry-After", "7")}, Rate, ScopeModel, in(7 * time.Second), ""},
		{"BUG-25: no money after keep-alive began", Failure{Status: 402, Started: true}, Money, ScopeChannel, time.Time{}, ""},
		{"BUG-25: an error event in a stream", Failure{Status: 200, Started: true, Body: []byte(`{"error":{"message":"You've reached your 5-hour usage limit. Resets in 2h","type":"rate_limit_error"}}`)}, Plan, ScopeChannel, in(2 * time.Hour), ""},
		{"not found", Failure{Status: 404}, Config, ScopeModel, time.Time{}, ""},
		{"too large", Failure{Status: 413}, Client, ScopeNone, time.Time{}, ""},
	} {
		p := builtin(t, "openai")
		if c.profil != "" {
			p = builtin(t, c.profil)
		}
		v := p.Classify(c.f, now)
		if v.Kind != c.kind || v.Scope != c.scope || !v.RetryAt.Equal(c.retry) {
			t.Errorf("%s: %v scope %d retry %v, want %v %d %v", c.name, v.Kind, v.Scope, v.RetryAt, c.kind, c.scope, c.retry)
		}
	}
}

func builtin(t testing.TB, name string) *Profile {
	t.Helper()
	p, err := Builtin(name)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestWordsTime(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"Resets in 2h 41m (3:00 PM)": 2*time.Hour + 41*time.Minute, "try again in 6 hours": 6 * time.Hour, "Please retry after 33s": 33 * time.Second,
		"resets in 1 day, 2 hours and 3 minutes": 26*time.Hour + 3*time.Minute, "retry in 1.5 s": 1500 * time.Millisecond,
		"resets at 2026-11-25T14:00:00Z": 2 * time.Hour, "resets in soon": 0, "in 5 minutes": 0, "resets in 5 apples": 0,
	} {
		got := wordsTime([]byte(in), now)
		if want == 0 && !got.IsZero() || want != 0 && got.Sub(now) != want {
			t.Errorf("%q → %v, want %v", in, got, want)
		}
	}
}

func TestRestUntil(t *testing.T) {
	at := now.Add(time.Hour)
	if got := (Verdict{Kind: Plan, Scope: ScopeChannel, RetryAt: at}).RestUntil(now, 0, 0.5, false); got.Before(at) || got.After(at.Add(time.Second)) {
		t.Errorf("named time %v", got)
	}
	last := time.Duration(0)
	for i := range 9 {
		d := (Verdict{Kind: Money, Scope: ScopeChannel}).RestUntil(now, i, 0, false).Sub(now)
		if d < last || d > 168*time.Hour {
			t.Errorf("money rest %d: %v after %v", i, d, last)
		}
		last = d
	}
	for _, k := range []Kind{OK, Client} {
		if !(Verdict{Kind: k, Scope: ScopeChannel}).RestUntil(now, 0, 0, false).IsZero() {
			t.Errorf("%v must not rest anything", k)
		}
	}
	for _, k := range []Kind{Overload, Cut} { // BUG-28, BUG-30
		v := Verdict{Kind: k, Scope: ScopeModel}
		if d := v.RestUntil(now, 0, 0.99, false).Sub(now); d < 30*time.Second || d > 36*time.Second {
			t.Errorf("%v with another place: %v", k, d)
		}
		if d := v.RestUntil(now, 0, 0.99, true).Sub(now); d < 5*time.Second || d > 6*time.Second {
			t.Errorf("%v alone: %v", k, d)
		}
	}
}

func TestMessageUnwraps(t *testing.T) {
	if m := Message([]byte(`{"error":{"message":"{\"error\":{\"message\":\"inner\"}}"}}`)); m != "inner" {
		t.Errorf("%q", m)
	}
	if m := Message([]byte(`{"error":"plain"}`)); m != "plain" {
		t.Errorf("%q", m)
	}
}

// FuzzClassify: never panics, every time is in the future and bounded, a rest never ends before it starts.
func FuzzClassify(f *testing.F) {
	f.Add(429, "60", []byte(`{"error":{"message":"Resets in 2h 41m","resetAt":1795615200000}}`), false, 0.5)
	f.Add(400, "", []byte(strings.Repeat(`{"error":`, 200)), false, 0.0)
	f.Add(0, "x", []byte(`{"error":{"message":"{\"error\":{\"message\":\"{}\"}}"}}`), true, 0.9)
	f.Add(400, "", []byte(`{"error":{"message":"You have insufficient credits to make this request.","type":"invalid_request_error","code":"BAD_REQUEST"}}`), false, 0.1) // OP-6, live
	f.Add(400, "", []byte(`{"error":{"message":"{\"error\":{\"message\":\"账户余额不足\"}}","code":"invalid_request"}}`), false, 0.2)
	f.Fuzz(func(t *testing.T, status int, retry string, body []byte, started bool, rnd float64) {
		if math.IsNaN(rnd) || rnd < 0 || rnd >= 1 {
			rnd = 0
		}
		for _, name := range []string{"openai", "commandcode"} {
			p, _ := Builtin(name)
			v := p.Classify(Failure{Status: status, Header: http.Header{"Retry-After": {retry}}, Body: body, Started: started}, now)
			if !v.RetryAt.IsZero() && (!v.RetryAt.After(now) || v.RetryAt.Sub(now) > maxWindow) {
				t.Fatalf("retry at %v", v.RetryAt)
			}
			if u := v.RestUntil(now, 3, rnd, false); !u.IsZero() && !u.After(now) {
				t.Fatalf("rest until %v", u)
			}
			_ = v.Kind.String()
			// OP-6: an error whose words name an empty account is money, whatever status carries it, unless the
			// profile's own rules or a model refusal said otherwise first.
			e := readError(body[:min(len(body), maxScan)])
			words := strings.ToLower(e.message + " " + e.typ + " " + e.code)
			if v.Kind != Money && v.Kind != Config && v.Kind != Cut && status != 0 && !matchesRule(p, status, e, body) {
				for _, w := range noMoney {
					if strings.Contains(words, w) {
						t.Fatalf("status %d, words %q name an empty account: got %v", status, words, v.Kind)
					}
				}
			}
		}
	})
}

func matchesRule(p *Profile, status int, e apiError, body []byte) bool {
	for _, r := range p.Errors {
		if r.matches(status, e, body[:min(len(body), maxScan)]) {
			return true
		}
	}
	return false
}

// OP-6: Command Code refuses an empty account with a 400 (recorded live on 2026-11-29). A money refusal is money
// whatever status carries it; every other 400 stays the client's.
func TestOP6AMoneyRefusalAsA400IsMoney(t *testing.T) {
	for _, c := range []struct {
		name   string
		f      Failure
		kind   Kind
		profil string
	}{
		{"live command code out of credits", Failure{Status: 400, Body: []byte(`{"error":{"message":"You have insufficient credits to make this request. Please purchase more credits to continue using the service.","type":"invalid_request_error","code":"BAD_REQUEST"}}`)}, Money, "commandcode"},
		{"the same on another profile", Failure{Status: 400, Body: []byte(`{"error":{"message":"You have insufficient credits to make this request."}}`)}, Money, ""},
		{"balance as 403", Failure{Status: 403, Body: []byte(`{"error":{"message":"Insufficient balance"}}`)}, Money, ""},
		{"funds as 400", Failure{Status: 400, Body: []byte(`{"error":{"message":"insufficient funds in your account"}}`)}, Money, ""},
		{"account in arrears", Failure{Status: 400, Body: []byte(`{"error":{"message":"account is in arrears"}}`)}, Money, ""},
		{"Chinese balance words", Failure{Status: 400, Body: []byte(`{"error":{"message":"账户余额不足，请充值"}}`)}, Money, ""},
		{"Chinese arrears", Failure{Status: 400, Body: []byte(`{"error":{"message":"您的账户已欠费"}}`)}, Money, ""},
		{"inside a 200 as invalid_request", Failure{Status: 200, Body: []byte(`{"error":{"message":"insufficient credits","code":"invalid_request"}}`)}, Money, ""},
		{"an error event mid-stream", Failure{Status: 200, Started: true, Body: []byte(`{"error":{"message":"You have insufficient credits to make this request."}}`)}, Money, ""},
		{"an ordinary 400 stays the client's", Failure{Status: 400, Body: []byte(`{"error":{"message":"max_tokens is too large for the remaining context","code":"BAD_REQUEST"}}`)}, Client, "commandcode"},
		{"balance alone is not money", Failure{Status: 400, Body: []byte(`{"error":{"message":"logit_bias: balance the weights between -100 and 100"}}`)}, Client, ""},
		{"insufficient alone is not money", Failure{Status: 400, Body: []byte(`{"error":{"message":"insufficient context for tool_choice"}}`)}, Client, ""},
	} {
		p := builtin(t, "openai")
		if c.profil != "" {
			p = builtin(t, c.profil)
		}
		v := p.Classify(c.f, now)
		want := Verdict{Kind: c.kind}
		if c.kind == Money {
			want.Scope = ScopeChannel
		}
		if v.Kind != want.Kind || v.Scope != want.Scope {
			t.Errorf("%s: %v scope %d, want %v %d", c.name, v.Kind, v.Scope, want.Kind, want.Scope)
		}
	}
}
