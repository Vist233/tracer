// Package admin is the REST API through which the owner and the owner's agents change accounts, keys and prices
// (D-33). It listens only on the loopback admin address and wants a bearer token. A new key is generated here
// and shown once, in the answer to its creation; afterwards only its prefix exists outside the client.
package admin

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/jackc/pgx/v5/pgconn"

	"llmgateway/internal/store"
)

const actor = "admin" // one token today; the audit names who once there are several

// Handler serves the admin API. token "" refuses everything.
func Handler(st *store.Store, token string) http.Handler {
	a := &api{st: st}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /admin/accounts", a.createAccount)
	mux.HandleFunc("GET /admin/accounts", a.accounts)
	mux.HandleFunc("POST /admin/accounts/{id}/credit", a.credit)
	mux.HandleFunc("POST /admin/keys", a.createKey)
	mux.HandleFunc("GET /admin/keys", a.keys)
	mux.HandleFunc("POST /admin/keys/{id}/revoke", a.revokeKey)
	mux.HandleFunc("POST /admin/prices", a.addPrice)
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

type api struct{ st *store.Store }

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, msg string) {
	reply(w, status, map[string]any{"error": map[string]string{"message": msg}})
}

// failStore tells the owner what was wrong without the database's internals.
func failStore(w http.ResponseWriter, err error) {
	var pg *pgconn.PgError
	switch {
	case errors.Is(err, store.ErrNotFound):
		fail(w, http.StatusNotFound, "not found")
	case errors.As(err, &pg) && pg.Code == "23505":
		fail(w, http.StatusConflict, "already exists")
	case errors.As(err, &pg) && (pg.Code == "23503" || pg.Code == "23514" || len(pg.Code) == 5 && pg.Code[:2] == "22"):
		fail(w, http.StatusBadRequest, "refused by the database: "+pg.Message)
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
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		fail(w, http.StatusBadRequest, "id must be a number")
		return
	}
	var in struct {
		Amount int64  `json:"amount_micro_usd"`
		Note   string `json:"note"`
	}
	if !read(w, r, &in) {
		return
	}
	if in.Amount <= 0 {
		fail(w, http.StatusBadRequest, "amount_micro_usd must be positive")
		return
	}
	if err := a.st.Credit(r.Context(), actor, id, in.Amount, in.Note); err != nil {
		failStore(w, err)
		return
	}
	reply(w, http.StatusOK, map[string]any{"id": id, "credited_micro_usd": in.Amount})
}

func (a *api) accounts(w http.ResponseWriter, r *http.Request) {
	out, err := a.st.Accounts(r.Context())
	if err != nil {
		failStore(w, err)
		return
	}
	reply(w, http.StatusOK, out)
}

// Generate returns a new key: "sk-" and 43 base64url characters (256 random bits), its SHA-256 and its prefix.
func Generate() (key string, hash [32]byte, prefix string) {
	var b [32]byte
	_, _ = rand.Read(b[:])
	key = "sk-" + base64.RawURLEncoding.EncodeToString(b[:])
	return key, sha256.Sum256([]byte(key)), key[:8]
}

func (a *api) createKey(w http.ResponseWriter, r *http.Request) {
	var in store.NewKey
	if !read(w, r, &in) {
		return
	}
	if in.AccountID == 0 {
		fail(w, http.StatusBadRequest, "account_id is required")
		return
	}
	if in.Limits != nil && !json.Valid(in.Limits) {
		fail(w, http.StatusBadRequest, "limits must be a JSON object")
		return
	}
	key, hash, prefix := Generate()
	id, err := a.st.CreateKey(r.Context(), actor, hash, prefix, in)
	if err != nil {
		failStore(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	reply(w, http.StatusCreated, map[string]any{"id": id, "prefix": prefix, "key": key,
		"note": "shown once; only its hash is stored"})
}

func (a *api) keys(w http.ResponseWriter, r *http.Request) {
	var account int64
	if s := r.URL.Query().Get("account_id"); s != "" {
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			fail(w, http.StatusBadRequest, "account_id must be a number")
			return
		}
		account = v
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
