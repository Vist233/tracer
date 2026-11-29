// Package provider knows how one provider spells things: how a request must look (profile.go) and what
// its failures mean (this file). Both are pure functions of their arguments: no clock, no network,
// no state. Nothing else in the gateway knows a provider's name.
package provider

import (
	"bytes"
	"encoding/json"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Kind is what a failure means for the next step.
type Kind uint8

const (
	OK       Kind = iota
	Client        // the request itself is wrong: tell the client, try nowhere else
	Auth          // our credentials are refused
	Config        // the channel does not serve the model we mapped
	Money         // our account has no money left
	Rate          // a short limit: per second, per minute, concurrency
	Plan          // a plan's window is used up
	Overload      // the provider cannot answer now, or cannot be reached
	Cut           // the answer broke without a word after the client received something: not retried, but it counts (BUG-28)
)

func (k Kind) String() string {
	return [...]string{"ok", "client", "auth", "config", "money", "rate", "plan", "overload", "cut"}[k]
}

// parseKind is the inverse of String for profile files.
func parseKind(s string) (Kind, bool) {
	for k := OK; k <= Cut; k++ {
		if k.String() == s {
			return k, true
		}
	}
	return OK, false
}

// Retryable reports whether another channel may serve the request.
func (k Kind) Retryable() bool { return k != OK && k != Client && k != Cut }

// Scope is what must rest.
type Scope uint8

const (
	ScopeNone    Scope = iota
	ScopeModel         // this model on this channel
	ScopeChannel       // the whole channel
)

// Failure is what came back from a failed attempt. Status 0 means no response (connect error, timeout).
type Failure struct {
	Status int
	Header http.Header
	Body   []byte // bounded by the caller
	// Started: the client has already received something, so nothing else may be tried. What the provider said
	// still counts: a limit that arrives after keep-alive began is a limit (BUG-25).
	Started bool
}

// Verdict is the meaning of a failure. RetryAt is zero when the provider named no (believable) time.
type Verdict struct {
	Kind    Kind
	Scope   Scope
	RetryAt time.Time
}

const maxScan = 64 << 10 // bytes of an error body that are looked at

// Classify says what a failure means. The profile's own rules come first, then the general ones.
func (p *Profile) Classify(f Failure, now time.Time) Verdict {
	if f.Started && f.Status < 400 && len(f.Body) == 0 {
		return Verdict{Kind: Cut, Scope: ScopeModel} // it broke and said nothing
	}
	if f.Status == 0 {
		return Verdict{Kind: Overload, Scope: ScopeChannel}
	}
	body := f.Body[:min(len(f.Body), maxScan)]
	e := readError(body)
	v := p.kind(f, e, body)
	if v.Kind != Client && v.Kind != OK {
		v.RetryAt = resetTime(f.Header, e.doc, body, v.Kind, now)
		if v.Kind == Rate && v.RetryAt.Sub(now) > 10*time.Minute {
			v.Kind, v.Scope = Plan, ScopeChannel // a limit that is back in hours is a window, whatever it is called
		}
	}
	return v
}

func (p *Profile) kind(f Failure, e apiError, body []byte) Verdict {
	for _, r := range p.Errors {
		if r.matches(f.Status, e, body) {
			return Verdict{Kind: r.kind, Scope: r.scope}
		}
	}
	words := strings.ToLower(e.message + " " + e.typ + " " + e.code)
	has := func(ws ...string) bool {
		for _, w := range ws {
			if strings.Contains(words, w) {
				return true
			}
		}
		return false
	}
	status := f.Status
	if status < 400 { // an error object inside a success: read as the status it stands for
		switch {
		case has("rate_limit", "rate limit", "too many requests", "usage limit", "usagelimit"):
			status = http.StatusTooManyRequests
		case has("invalid_request"):
			status = http.StatusBadRequest
		default:
			status = http.StatusBadGateway
		}
	}
	switch {
	case status == http.StatusNotFound, has("unsupported_model", "model_not_found", "model not found"):
		return Verdict{Kind: Config, Scope: ScopeModel}
	case status == http.StatusPaymentRequired, has(noMoney...):
		// Money is money whatever status carries it: Command Code refuses an empty account with a 400 (OP-6).
		return Verdict{Kind: Money, Scope: ScopeChannel}
	case status == http.StatusUnauthorized, status == http.StatusForbidden:
		return Verdict{Kind: Auth, Scope: ScopeChannel}
	case status == http.StatusTooManyRequests:
		switch {
		case has("insufficient", "balance", "arrear", "credit exhausted", "credits exhausted"):
			return Verdict{Kind: Money, Scope: ScopeChannel}
		case has("per minute", "per second", "rpm", "tpm", "concurren"):
			return Verdict{Kind: Rate, Scope: ScopeModel}
		case has("usage limit", "usagelimit", "quota", "5-hour", "five-hour", "weekly", "monthly", "daily", "per day"):
			return Verdict{Kind: Plan, Scope: ScopeChannel}
		}
		return Verdict{Kind: Rate, Scope: ScopeModel}
	case status == http.StatusRequestTimeout, status >= 500:
		return Verdict{Kind: Overload, Scope: ScopeModel}
	case status >= 400:
		return Verdict{Kind: Client}
	}
	return Verdict{Kind: Overload, Scope: ScopeModel} // a redirect or another surprise
}

// noMoney names an empty account in any status. Phrases, not single words: "balance" or "insufficient" alone
// appear in ordinary request errors, and a client error read as money would rest a working channel for half an
// hour. The 429 branch keeps its wider list: there the status already says the request was fine.
var noMoney = []string{"insufficient credit", "insufficient balance", "insufficient fund", "out of credit",
	"credit exhausted", "credits exhausted", "in arrears", "余额不足", "欠费"}

// apiError is the OpenAI-style error object, from wherever the provider puts it.
type apiError struct {
	message, typ, code string
	doc                any // the whole JSON document, nil when it is not JSON
}

func readError(body []byte) apiError {
	var e apiError
	if json.Unmarshal(bytes.TrimSpace(body), &e.doc) != nil {
		e.doc = nil
		return e
	}
	m, _ := e.doc.(map[string]any)
	o, ok := m["error"].(map[string]any)
	if !ok {
		o = m
		if s, isStr := m["error"].(string); isStr {
			e.message = s
		}
	}
	str := func(k string) string {
		switch v := o[k].(type) {
		case string:
			return v
		case float64:
			return strconv.FormatFloat(v, 'f', -1, 64)
		}
		return ""
	}
	if s := str("message"); s != "" {
		e.message = s
	}
	e.typ, e.code = str("type"), str("code")
	if s := strings.TrimSpace(e.message); strings.HasPrefix(s, "{") { // an error inside an error's text (Command Code)
		if in := readErrorFlat(s); in.message != "" {
			e.message = in.message
			if e.code == "" || e.code == "invalid_request" {
				e.code = in.code
			}
		}
	}
	return e
}

// readErrorFlat reads one nested level only, so a hostile body cannot make it recurse.
func readErrorFlat(s string) (e apiError) {
	var v struct {
		Error struct {
			Message string `json:"message"`
			Code    any    `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(s), &v) == nil {
		e.message = v.Error.Message
		e.code, _ = v.Error.Code.(string)
	}
	return e
}

// Message is the text of an error body for a client, unwrapped; empty when there is none.
func Message(body []byte) string { return readError(body[:min(len(body), maxScan)]).message }

// How far a provider's time is believed. A header on a short limit for an hour; a window for eight days
// (a week and a margin). Anything else falls back to the default rest.
const (
	maxShort  = time.Hour
	maxWindow = 8 * 24 * time.Hour
)

// resetTime finds when the provider says it will answer again: header, then JSON field, then words.
func resetTime(h http.Header, doc any, body []byte, k Kind, now time.Time) time.Time {
	limit := maxShort
	if k == Plan || k == Money || k == Rate {
		limit = maxWindow // a Rate with a far time becomes a Plan in Classify
	}
	ok := func(t time.Time) bool { return t.After(now) && t.Sub(now) <= limit }
	for _, f := range []func() time.Time{
		func() time.Time { return headerTime(h, now) },
		func() time.Time { return jsonTime(doc, now, 0) },
		func() time.Time { return wordsTime(body[:min(len(body), 4<<10)], now) },
	} {
		if t := f(); ok(t) {
			return t
		}
	}
	return time.Time{}
}

func headerTime(h http.Header, now time.Time) time.Time {
	if v, err := strconv.ParseFloat(h.Get("Retry-After-Ms"), 64); err == nil && v > 0 {
		return now.Add(millis(v))
	}
	v := h.Get("Retry-After")
	if s, err := strconv.ParseFloat(v, 64); err == nil && s > 0 {
		return now.Add(seconds(s))
	}
	if t, err := http.ParseTime(v); err == nil {
		return t
	}
	return time.Time{}
}

var atKeys = map[string]bool{"resetsat": true, "resetat": true, "resets_at": true, "reset_at": true, "reset_time": true}
var inKeys = map[string]bool{"resetsin": true, "resets_in": true, "resets_in_seconds": true, "retry_after": true, "retryafter": true, "retry_after_seconds": true}

// jsonTime looks for a reset field anywhere in the first levels of the document. Of several windows the
// latest blocks, so the latest wins.
func jsonTime(v any, now time.Time, depth int) time.Time {
	var best time.Time
	keep := func(t time.Time) {
		if t.After(best) {
			best = t
		}
	}
	if depth > 4 {
		return best
	}
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			lk := strings.ToLower(k)
			switch {
			case atKeys[lk]:
				keep(instant(e))
			case inKeys[lk]:
				if s, ok := e.(float64); ok && s > 0 {
					keep(now.Add(seconds(s)))
				}
			default:
				keep(jsonTime(e, now, depth+1))
			}
		}
	case []any:
		for i, e := range x {
			if i < 16 {
				keep(jsonTime(e, now, depth+1))
			}
		}
	}
	return best
}

// instant reads an ISO time or a Unix time in seconds or milliseconds.
func instant(v any) time.Time {
	switch x := v.(type) {
	case string:
		if t, err := time.Parse(time.RFC3339, x); err == nil {
			return t
		}
	case float64:
		switch {
		case x > 1e11 && x < 1e14:
			return time.UnixMilli(int64(x))
		case x > 1e9 && x < 1e11:
			return time.Unix(int64(x), 0)
		}
	}
	return time.Time{}
}

var (
	inWords  = regexp.MustCompile(`(?i)(?:resets?|try again|retry|available|back) (?:again )?(?:in|after) ((?:\d{1,6}(?:\.\d{1,3})?\s*(?:days?|d|hours?|hrs?|h|minutes?|mins?|m|seconds?|secs?|s)\b[ ,]*(?:and )?){1,4})`)
	oneUnit  = regexp.MustCompile(`(?i)(\d{1,6}(?:\.\d{1,3})?)\s*(d|h|m|s)`)
	isoWords = regexp.MustCompile(`(?i)resets? (?:at|on) (\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?(?:Z|[+-]\d{2}:\d{2}))`)
)

func wordsTime(body []byte, now time.Time) time.Time {
	if m := isoWords.FindSubmatch(body); m != nil {
		if t, err := time.Parse(time.RFC3339, string(m[1])); err == nil {
			return t
		}
	}
	m := inWords.FindSubmatch(body)
	if m == nil {
		return time.Time{}
	}
	var d time.Duration
	for _, u := range oneUnit.FindAllSubmatch(m[1], -1) {
		n, _ := strconv.ParseFloat(string(u[1]), 64)
		unit := map[byte]float64{'d': 86400, 'h': 3600, 'm': 60, 's': 1}[u[2][0]|0x20]
		d += seconds(n * unit)
	}
	if d <= 0 {
		return time.Time{}
	}
	return now.Add(d)
}

// seconds and millis convert without overflowing on absurd values.
func seconds(s float64) time.Duration {
	if math.IsNaN(s) || s > 1e9 {
		return 1e9 * time.Second
	}
	return time.Duration(s * float64(time.Second))
}

func millis(ms float64) time.Duration { return seconds(ms / 1000) }

// Rests used when the provider names no time. Constants on purpose: a setting would need a fact the
// gateway cannot observe.
var moneyLadder = [...]time.Duration{30 * time.Minute, 2 * time.Hour, 8 * time.Hour, 24 * time.Hour, 72 * time.Hour, 168 * time.Hour}

// RestUntil is how long what the verdict names must rest. fails counts the failures in a row before this
// one; rnd in [0,1) spreads short rests so that waiting clients do not come back together. alone: no other
// place could take the request, so resting refuses everybody; a guessed rest is then short, because one
// request every few seconds to a provider that is down costs nothing and one that is well again is found
// within seconds instead of half a minute (BUG-30).
func (v Verdict) RestUntil(now time.Time, fails int, rnd float64, alone bool) time.Time {
	if v.Scope == ScopeNone || v.Kind == OK || v.Kind == Client {
		return time.Time{}
	}
	if !v.RetryAt.IsZero() {
		return v.RetryAt.Add(time.Duration(rnd * float64(time.Second))) // never before the named time
	}
	switch v.Kind {
	case Rate:
		return now.Add(time.Minute + time.Duration(rnd*float64(12*time.Second)))
	case Plan:
		return now.Add(15 * time.Minute)
	case Money:
		return now.Add(moneyLadder[min(max(fails, 0), len(moneyLadder)-1)])
	case Overload, Cut:
		if alone {
			return now.Add(5*time.Second + time.Duration(rnd*float64(time.Second)))
		}
		return now.Add(30*time.Second + time.Duration(rnd*float64(6*time.Second)))
	default: // Auth, Config: someone has to fix it; one probe every ten minutes notices
		return now.Add(10 * time.Minute)
	}
}
