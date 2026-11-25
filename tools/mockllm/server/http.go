package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"mockllm/engine"
)

const maxBodyBytes = 32 << 20

// Options configure the HTTP behaviour shared by all backends.
type Options struct {
	DefaultOutputTokens int    // when the request sets no max_tokens and no mock override
	Seed                uint64 // fault randomness
}

type chatRequest struct {
	Model               string        `json:"model"`
	Messages            []chatMessage `json:"messages"`
	MaxTokens           *int          `json:"max_tokens"`
	MaxCompletionTokens *int          `json:"max_completion_tokens"`
	Stream              bool          `json:"stream"`
	StreamOptions       *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
	// Mock is an extension for tests: exact output length and per-request faults.
	Mock *struct {
		OutputTokens int     `json:"output_tokens"`
		Fault        *Faults `json:"fault"`
	} `json:"mock"`
}

// Handler serves one backend's data plane: /v1/chat/completions, /v1/models, /metrics, /health.
func Handler(b *Backend, opt Options) http.Handler {
	h := &handler{b: b, opt: opt, rnd: rand.New(rand.NewPCG(opt.Seed, uint64(b.Index)+1))}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", h.chat)
	mux.HandleFunc("GET /v1/models", h.models)
	mux.HandleFunc("GET /metrics", h.metrics)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	return mux
}

type handler struct {
	b   *Backend
	opt Options

	mu  sync.Mutex
	rnd *rand.Rand
}

func (h *handler) plan(perRequest *Faults) faultPlan {
	f := *h.b.faults.Load()
	if perRequest != nil {
		f = *perRequest
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return f.plan(h.rnd)
}

func (h *handler) chat(w http.ResponseWriter, r *http.Request) {
	h.b.requests.Add(1)
	var req chatRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, maxBodyBytes)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid JSON body: "+err.Error())
		return
	}
	if len(req.Messages) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "messages must not be empty")
		return
	}
	if req.Model != "" && req.Model != h.b.Model {
		writeError(w, http.StatusNotFound, "model_not_found", fmt.Sprintf("model %q not served here", req.Model))
		return
	}

	var perRequest *Faults
	if req.Mock != nil {
		perRequest = req.Mock.Fault
	}
	fp := h.plan(perRequest)
	if fp.headerDelayMS > 0 {
		select {
		case <-time.After(time.Duration(fp.headerDelayMS) * time.Millisecond):
		case <-r.Context().Done():
			h.b.httpCancelled.Add(1)
			return
		}
	}
	if fp.errorStatus != 0 {
		h.b.faultCounts[faultError].Add(1)
		if fp.RetryAfter != "" {
			w.Header().Set("Retry-After", fp.RetryAfter)
		}
		if fp.ErrorBody != "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(fp.errorStatus)
			_, _ = io.WriteString(w, fp.ErrorBody)
			return
		}
		writeError(w, fp.errorStatus, "mock_fault", "injected error")
		return
	}

	text, inTok := prompt(req.Messages)
	outTok, limited := h.outputTokens(r, &req)
	p := h.b.Profile()
	if p.MaxModelLen > 0 && inTok+outTok > p.MaxModelLen {
		if !limited && inTok < p.MaxModelLen {
			outTok = p.MaxModelLen - inTok // default length shrinks to fit, like an unlimited request
		} else {
			writeError(w, http.StatusBadRequest, "context_length_exceeded",
				fmt.Sprintf("input %d + output %d tokens exceed max model length %d", inTok, outTok, p.MaxModelLen))
			return
		}
	}
	var hashes []uint64
	if p.PrefixCaching {
		hashes = blockHashes(text, p.BlockSize)
	}

	s, err := h.b.submit(r.Context(), inTok, outTok, hashes)
	if errors.Is(err, engine.ErrTooLarge) {
		writeError(w, http.StatusBadRequest, "context_length_exceeded", err.Error())
		return
	}
	if err != nil { // client gone before admission
		h.b.httpCancelled.Add(1)
		return
	}

	finish := "stop"
	if limited {
		finish = "length"
	}
	resp := response{id: fmt.Sprintf("chatcmpl-mock-%d-%d", h.b.Index, s.id), model: h.b.Model,
		created: time.Now().Unix(), in: inTok, out: outTok, finish: finish}
	if req.Stream {
		includeUsage := req.StreamOptions != nil && req.StreamOptions.IncludeUsage
		h.stream(w, r, s, resp, includeUsage, fp)
		return
	}
	h.whole(w, r, s, resp, fp)
}

// outputTokens picks the output length: mock override, header, max_completion_tokens,
// max_tokens, default. limited reports that the client set the limit (finish_reason "length").
func (h *handler) outputTokens(r *http.Request, req *chatRequest) (n int, limited bool) {
	if req.Mock != nil && req.Mock.OutputTokens > 0 {
		return req.Mock.OutputTokens, false
	}
	if v, err := strconv.Atoi(r.Header.Get("X-Mock-Output-Tokens")); err == nil && v > 0 {
		return v, false
	}
	if req.MaxCompletionTokens != nil && *req.MaxCompletionTokens > 0 {
		return *req.MaxCompletionTokens, true
	}
	if req.MaxTokens != nil && *req.MaxTokens > 0 {
		return *req.MaxTokens, true
	}
	return max(1, h.opt.DefaultOutputTokens), false
}

type response struct {
	id, model, finish string
	created           int64
	in, out           int
}

func (h *handler) stream(w http.ResponseWriter, r *http.Request, s *stream, resp response, includeUsage bool, fp faultPlan) {
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	if fp.EarlyMS == 0 {
		w.WriteHeader(http.StatusOK)
	}

	var buf []byte
	usage := func(out int) string {
		return fmt.Sprintf(`{"prompt_tokens":%d,"completion_tokens":%d,"total_tokens":%d,"prompt_tokens_details":{"cached_tokens":%d}}`,
			resp.in, out, resp.in+out, s.cached.Load())
	}
	produced0 := 0 // tokens sent so far, for running usage
	chunk := func(delta string, finish string) {
		buf = buf[:0]
		buf = append(buf, `data: {"id":"`...)
		buf = append(buf, resp.id...)
		buf = append(buf, `","object":"chat.completion.chunk","created":`...)
		buf = strconv.AppendInt(buf, resp.created, 10)
		buf = append(buf, `,"model":"`...)
		buf = append(buf, resp.model...)
		buf = append(buf, `","choices":[{"index":0,"delta":`...)
		buf = append(buf, delta...)
		buf = append(buf, `,"finish_reason":`...)
		if finish == "" {
			buf = append(buf, "null"...)
		} else {
			buf = strconv.AppendQuote(buf, finish)
		}
		buf = append(buf, "}]"...)
		if includeUsage && (fp.UsageEveryEvent && produced0 > 0 || fp.UsageOnFinish && finish != "") {
			buf = append(buf, `,"usage":`...)
			buf = append(buf, usage(produced0)...)
		}
		buf = append(buf, "}\n\n"...)
		_, _ = w.Write(buf)
	}
	role := func() {
		chunk(`{"role":"assistant","content":""}`, "")
		_ = rc.Flush()
	}
	if fp.EarlyMS > 0 {
		if fp.RoleEarly {
			role()
		}
		if !filler(w, r, time.Duration(fp.EarlyMS)*time.Millisecond, ": keep-alive\n\n") {
			h.b.httpCancelled.Add(1)
			h.b.cancel(s.id)
			return
		}
	}
	if fp.EarlyMS == 0 || !fp.RoleEarly {
		role()
	}

	written := 0
	stalled := false
	for {
		select {
		case <-s.notify:
		case <-r.Context().Done():
			h.b.httpCancelled.Add(1)
			h.b.cancel(s.id)
			return
		}
		produced := int(s.produced.Load())
		for written < produced {
			if fp.cutAfter > 0 && written >= fp.cutAfter {
				h.b.faultCounts[faultCut].Add(1)
				h.b.cancel(s.id)
				panic(http.ErrAbortHandler) // drop the connection without a clean end
			}
			if fp.stallAfter > 0 && !stalled && written >= fp.stallAfter {
				stalled = true
				h.b.faultCounts[faultStall].Add(1)
				_ = rc.Flush()
				select {
				case <-time.After(time.Duration(fp.stallMS) * time.Millisecond):
				case <-r.Context().Done():
					h.b.httpCancelled.Add(1)
					h.b.cancel(s.id)
					return
				}
			}
			text := tokenText(written)
			n := 1
			for n < fp.TokensPerEvent && written+n < resp.out && written+n < produced {
				text += tokenText(written + n)
				n++
			}
			finish := ""
			if written+n == resp.out && !fp.NoFinish {
				finish = resp.finish
			}
			produced0 = written + n
			chunk(`{"content":"`+text+`"}`, finish)
			written += n
		}
		if written >= resp.out {
			break
		}
		if err := rc.Flush(); err != nil {
			h.b.httpCancelled.Add(1)
			h.b.cancel(s.id)
			return
		}
	}
	if fp.NoFinish {
		return
	}
	if includeUsage && !fp.UsageEveryEvent && !fp.UsageOnFinish {
		cached := s.cached.Load()
		fmt.Fprintf(w, `data: {"id":%q,"object":"chat.completion.chunk","created":%d,"model":%q,"choices":[],"usage":{"prompt_tokens":%d,"completion_tokens":%d,"total_tokens":%d,"prompt_tokens_details":{"cached_tokens":%d}}}`+"\n\n",
			resp.id, resp.created, resp.model, resp.in, resp.out, resp.in+resp.out, cached)
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	_ = rc.Flush()
}

// filler sends headers at once and then something a parser ignores until d has passed; false if the client left.
func filler(w http.ResponseWriter, r *http.Request, d time.Duration, text string) bool {
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	for end := time.Now().Add(d); time.Now().Before(end); {
		_, _ = io.WriteString(w, text)
		_ = rc.Flush()
		select {
		case <-time.After(min(time.Until(end), 20*time.Millisecond)):
		case <-r.Context().Done():
			return false
		}
	}
	return true
}

func (h *handler) whole(w http.ResponseWriter, r *http.Request, s *stream, resp response, fp faultPlan) {
	if fp.EarlyMS > 0 {
		w.Header().Set("Content-Type", "application/json")
		if !filler(w, r, time.Duration(fp.EarlyMS)*time.Millisecond, "\n") {
			h.b.httpCancelled.Add(1)
			h.b.cancel(s.id)
			return
		}
	}
	for !s.done.Load() {
		select {
		case <-s.notify:
		case <-r.Context().Done():
			h.b.httpCancelled.Add(1)
			h.b.cancel(s.id)
			return
		}
	}
	var text strings.Builder
	text.Grow(resp.out * 4)
	for i := range resp.out {
		text.WriteString(tokenText(i))
	}
	body := map[string]any{
		"id": resp.id, "object": "chat.completion", "created": resp.created, "model": resp.model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": text.String()},
			"finish_reason": resp.finish,
		}},
		"usage": map[string]any{
			"prompt_tokens": resp.in, "completion_tokens": resp.out, "total_tokens": resp.in + resp.out,
			"prompt_tokens_details": map[string]any{"cached_tokens": s.cached.Load()},
		},
	}
	if fp.EarlyMS == 0 {
		w.Header().Set("Content-Type", "application/json")
	}
	_ = json.NewEncoder(w).Encode(body)
}

func (h *handler) models(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"object": "list",
		"data": []any{map[string]any{
			"id": h.b.Model, "object": "model", "created": h.b.start.Unix(), "owned_by": "mockllm",
			"max_model_len": h.b.Profile().MaxModelLen,
		}},
	})
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": msg, "type": code, "code": code},
	})
}
