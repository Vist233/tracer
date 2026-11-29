// Package admin is the REST API through which the owner and the owner's agents change accounts, keys and prices,
// and read them, the ledger, usage and the running channels (D-33, D-59). It listens only on the loopback admin
// address and wants a bearer token. A new key is generated here and shown once, in the answer to its creation;
// afterwards only its prefix exists outside the client.
package admin

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/Vist233/tracer/internal/auth"
	"github.com/Vist233/tracer/internal/reqctx"
	"github.com/Vist233/tracer/internal/store"
)

const actor = "admin" // one token today; the audit names who once there are several

// Channel is one configured channel as the running gateway sees it now: never its address or key.
type Channel struct {
	ID          string            `json:"id"`
	GrantedOnly bool              `json:"granted_only"`
	Models      map[string]string `json:"models"` // public name → the channel's own model
	Places      []Place           `json:"places"` // the whole channel first, then each model it has served
}

// Place is the capacity state of a channel or of one model on it (named by the channel's own model). A place
// whose rest is over keeps RestUntil until a probe succeeds; it is resting only while RestUntil is ahead. The
// capacity package also keeps a spent counter, left out: nothing fills it; the money
// spent per model is in GET /admin/usage.
type Place struct {
	Model     string     `json:"model"` // "" = the whole channel
	Inflight  int64      `json:"inflight"`
	Requests  uint64     `json:"requests"`
	RestUntil *time.Time `json:"rest_until,omitempty"`
	// RestReason is why the place rests: auth or money (fix the channel's key or account), rate or plan (the
	// provider's limits), overload or cut (the provider is struggling), config (a mapping the provider refuses).
	RestReason string `json:"rest_reason,omitempty"`
	Resting    bool   `json:"resting"`
}

// Handler serves the admin API. token "" refuses everything. channels reads the running gateway's channels
// (nil: none).
func Handler(st *store.Store, token string, channels func() []Channel) http.Handler {
	a := &api{st: st, channels: channels}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /admin/accounts", a.createAccount)
	mux.HandleFunc("GET /admin/accounts", a.accounts)
	mux.HandleFunc("POST /admin/accounts/{id}/credit", a.credit)
	mux.HandleFunc("POST /admin/accounts/{id}/debit", a.debit)
	mux.HandleFunc("GET /admin/accounts/{id}/entries", a.entries)
	mux.HandleFunc("GET /admin/usage", a.usage)
	mux.HandleFunc("GET /admin/channels", a.listChannels)
	mux.HandleFunc("POST /admin/users", a.registerUser)
	mux.HandleFunc("POST /admin/keys", a.createKey)
	mux.HandleFunc("GET /admin/keys", a.keys)
	mux.HandleFunc("POST /admin/keys/{id}/revoke", a.revokeKey)
	mux.HandleFunc("POST /admin/prices", a.addPrice)
	mux.HandleFunc("GET /admin/prices", a.prices)
	mux.HandleFunc("GET /admin/audit", a.audit)
	want := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			fail(w, http.StatusUnauthorized, "admin token required")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		mux.ServeHTTP(w, r)
	})
}

type api struct {
	st       *store.Store
	channels func() []Channel
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, msg string) {
	reply(w, status, map[string]any{"error": map[string]string{"message": msg}})
}

// failStore tells the owner what was wrong in the store's own words.
func failStore(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		fail(w, http.StatusNotFound, "not found")
	case errors.Is(err, store.ErrConflict):
		fail(w, http.StatusConflict, "already exists")
	case errors.Is(err, store.ErrRefused):
		fail(w, http.StatusBadRequest, err.Error())
	default:
		fail(w, http.StatusInternalServerError, "store error")
	}
}

func read(w http.ResponseWriter, r *http.Request, v any) bool {
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		fail(w, http.StatusBadRequest, "bad JSON: "+err.Error())
		return false
	}
	if _, err := d.Token(); err != io.EOF {
		fail(w, http.StatusBadRequest, "bad JSON: unexpected data after JSON object")
		return false
	}
	return true
}

func (a *api) createAccount(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name  string `json:"name"`
		Owner bool   `json:"owner"`
	}
	if !read(w, r, &in) {
		return
	}
	if in.Name == "" {
		fail(w, http.StatusBadRequest, "name is required")
		return
	}
	id, err := a.st.CreateAccount(r.Context(), actor, in.Name, in.Owner)
	if err != nil {
		failStore(w, err)
		return
	}
	reply(w, http.StatusCreated, map[string]int64{"id": id})
}

func (a *api) credit(w http.ResponseWriter, r *http.Request) {
	a.adjust(w, r, "credited_micro_usd", a.st.Credit)
}

// debit takes money away; at most what is free (balance − held), else 400 with what is free (store.Debit).
func (a *api) debit(w http.ResponseWriter, r *http.Request) {
	a.adjust(w, r, "debited_micro_usd", a.st.Debit)
}

// adjust is a credit or a debit: the same body, the same id rules (R4).
func (a *api) adjust(w http.ResponseWriter, r *http.Request, done string,
	write func(ctx context.Context, actor string, account, amount int64, note, id string) error) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in struct {
		Amount int64  `json:"amount_micro_usd"`
		Note   string `json:"note"`
		ID     string `json:"id"` // optional: the same id again changes nothing (a retry after a lost answer)
	}
	if !read(w, r, &in) {
		return
	}
	if in.Amount <= 0 {
		fail(w, http.StatusBadRequest, "amount_micro_usd must be positive")
		return
	}
	if err := write(r.Context(), actor, id, in.Amount, in.Note, in.ID); err != nil {
		failStore(w, err)
		return
	}
	reply(w, http.StatusOK, map[string]any{"id": id, done: in.Amount})
}

func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		fail(w, http.StatusBadRequest, "id must be a number")
		return 0, false
	}
	return id, true
}

// number reads an optional query number in [lo, hi]; def when absent.
func number(w http.ResponseWriter, r *http.Request, name string, def, lo, hi int64) (int64, bool) {
	s := r.URL.Query().Get(name)
	if s == "" {
		return def, true
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v < lo || v > hi {
		fail(w, http.StatusBadRequest, fmt.Sprintf("%s must be %d to %d", name, lo, hi))
		return 0, false
	}
	return v, true
}

// entries is one account's ledger, newest first; the next page is ?before= the last id.
func (a *api) entries(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	limit, ok := number(w, r, "limit", 100, 1, 1000)
	if !ok {
		return
	}
	before, ok := number(w, r, "before", 0, 1, math.MaxInt64)
	if !ok {
		return
	}
	out, err := a.st.Entries(r.Context(), id, before, int(limit))
	if err != nil {
		failStore(w, err)
		return
	}
	reply(w, http.StatusOK, out)
}

// usage totals charges per model: ?account= (default every account), ?since= RFC 3339 (default ever).
func (a *api) usage(w http.ResponseWriter, r *http.Request) {
	account, ok := number(w, r, "account", 0, 1, math.MaxInt64)
	if !ok {
		return
	}
	var since time.Time
	if s := r.URL.Query().Get("since"); s != "" {
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			fail(w, http.StatusBadRequest, "since must be an RFC 3339 time")
			return
		}
		since = t
	}
	out, err := a.st.Usage(r.Context(), account, since)
	if err != nil {
		failStore(w, err)
		return
	}
	reply(w, http.StatusOK, out)
}

func (a *api) prices(w http.ResponseWriter, r *http.Request) {
	out, err := a.st.Prices(r.Context())
	if err != nil {
		failStore(w, err)
		return
	}
	reply(w, http.StatusOK, out)
}

func (a *api) listChannels(w http.ResponseWriter, _ *http.Request) {
	out := []Channel{}
	if a.channels != nil {
		out = append(out, a.channels()...)
	}
	reply(w, http.StatusOK, out)
}

func (a *api) accounts(w http.ResponseWriter, r *http.Request) {
	out, err := a.st.Accounts(r.Context())
	if err != nil {
		failStore(w, err)
		return
	}
	reply(w, http.StatusOK, out)
}

func (a *api) createKey(w http.ResponseWriter, r *http.Request) {
	var in store.NewKey
	if !read(w, r, &in) {
		return
	}
	if in.AccountID <= 0 {
		fail(w, http.StatusBadRequest, "account_id is required")
		return
	}
	var obj map[string]any
	if in.Limits != nil && json.Unmarshal(in.Limits, &obj) != nil {
		fail(w, http.StatusBadRequest, "limits must be a JSON object")
		return
	}
	if _, err := reqctx.ParseLimits(in.Limits); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	key, hash, prefix := auth.Generate()
	id, err := a.st.CreateKey(r.Context(), actor, hash, prefix, in)
	if err != nil {
		failStore(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	reply(w, http.StatusCreated, map[string]any{"id": id, "prefix": prefix, "key": key,
		"note": "shown once; only its hash is stored"})
}

// registerUser is a whole registration in one call: an account, its opening balance and its key (shown once).
// Every limit is the owner's choice and optional; with none, only the account's money holds the key back.
func (a *api) registerUser(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name     string          `json:"name"`
		Owner    bool            `json:"owner"`
		Credit   int64           `json:"credit_micro_usd"`
		KeyName  string          `json:"key_name"`
		Limits   json.RawMessage `json:"limits"`
		Models   []string        `json:"models"`
		Channels []string        `json:"channels"`
		Expires  *time.Time      `json:"expires_at"`
	}
	if !read(w, r, &in) {
		return
	}
	if in.Name == "" {
		fail(w, http.StatusBadRequest, "name is required")
		return
	}
	if in.Credit < 0 {
		fail(w, http.StatusBadRequest, "credit_micro_usd must not be negative")
		return
	}
	var obj map[string]any
	if in.Limits != nil && json.Unmarshal(in.Limits, &obj) != nil {
		fail(w, http.StatusBadRequest, "limits must be a JSON object")
		return
	}
	if _, err := reqctx.ParseLimits(in.Limits); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	key, hash, prefix := auth.Generate()
	u, err := a.st.RegisterUser(r.Context(), actor, hash, prefix, store.NewUser{Name: in.Name, Owner: in.Owner, Credit: in.Credit,
		Key: store.NewKey{Name: in.KeyName, Models: in.Models, Channels: in.Channels, Limits: in.Limits, Expires: in.Expires}})
	if err != nil {
		failStore(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	reply(w, http.StatusCreated, map[string]any{"account_id": u.AccountID, "key_id": u.KeyID, "balance_micro_usd": u.Balance,
		"prefix": prefix, "key": key, "note": "shown once; only its hash is stored"})
}

func (a *api) keys(w http.ResponseWriter, r *http.Request) {
	account, ok := number(w, r, "account_id", 0, 1, math.MaxInt64)
	if !ok {
		return
	}
	out, err := a.st.Keys(r.Context(), account)
	if err != nil {
		failStore(w, err)
		return
	}
	reply(w, http.StatusOK, out)
}

func (a *api) revokeKey(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		fail(w, http.StatusBadRequest, "id must be a number")
		return
	}
	if err := a.st.RevokeKey(r.Context(), actor, id); err != nil {
		failStore(w, err)
		return
	}
	reply(w, http.StatusOK, map[string]any{"id": id, "revoked": true, "note": "stops within one key reload"})
}

func (a *api) addPrice(w http.ResponseWriter, r *http.Request) {
	var in store.NewPrice
	if !read(w, r, &in) {
		return
	}
	if in.Model == "" {
		fail(w, http.StatusBadRequest, "model is required")
		return
	}
	id, err := a.st.AddPrice(r.Context(), actor, in)
	if err != nil {
		failStore(w, err)
		return
	}
	reply(w, http.StatusCreated, map[string]int64{"id": id})
}

func (a *api) audit(w http.ResponseWriter, r *http.Request) {
	limit := 100
	if s := r.URL.Query().Get("limit"); s != "" {
		v, err := strconv.Atoi(s)
		if err != nil || v < 1 || v > 10000 {
			fail(w, http.StatusBadRequest, "limit must be 1 to 10000")
			return
		}
		limit = v
	}
	out, err := a.st.Audit(r.Context(), limit)
	if err != nil {
		failStore(w, err)
		return
	}
	reply(w, http.StatusOK, out)
}
