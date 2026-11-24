package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
)

func (h *handler) metrics(w http.ResponseWriter, _ *http.Request) {
	b := h.b
	st := b.Stats()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	lbl := fmt.Sprintf(`{model_name=%q}`, b.Model)
	gauge := func(name, help string, v float64) {
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s gauge\n%s%s %g\n", name, help, name, name, lbl, v)
	}
	counter := func(name, help string, v uint64) {
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s counter\n%s%s %d\n", name, help, name, name, lbl, v)
	}
	// Names follow vLLM's metrics, so the gateway scrapes the mock and vLLM the same way.
	gauge("vllm:num_requests_running", "Number of requests in model execution batches.", float64(st.Running))
	gauge("vllm:num_requests_waiting", "Number of requests waiting to be processed.", float64(st.Waiting))
	gauge("vllm:kv_cache_usage_perc", "KV-cache usage. 1 means 100 percent usage.", st.KVUsage)
	counter("vllm:prefix_cache_queries_total", "Prefix cache queries, in tokens.", st.PrefixQueryTokens)
	counter("vllm:prefix_cache_hits_total", "Prefix cache hits, in tokens.", st.PrefixHitTokens)
	counter("vllm:prompt_tokens_total", "Number of prefill tokens processed.", st.PromptTokens)
	counter("vllm:generation_tokens_total", "Number of generation tokens processed.", st.GenerationTokens)
	// Mock-only counters, for checking the gateway (cancellation, faults).
	counter("mock_requests_total", "HTTP chat requests received.", b.requests.Load())
	counter("mock_requests_finished_total", "Requests that produced their last token.", st.Finished)
	counter("mock_requests_cancelled_total", "Requests cancelled by the client.", b.httpCancelled.Load())
	counter("mock_engine_cancelled_total", "Requests removed from the engine by cancellation.", st.Cancelled)
	counter("mock_engine_steps_total", "Engine steps executed.", st.Steps)
	fmt.Fprintf(w, "# HELP mock_faults_total Injected faults.\n# TYPE mock_faults_total counter\n")
	for i, name := range faultNames {
		fmt.Fprintf(w, "mock_faults_total{model_name=%q,kind=%q} %d\n", b.Model, name, b.faultCounts[i].Load())
	}
}

// AdminHandler controls all backends: GET/POST /mock/faults?backend=N (all when omitted), GET /mock/stats.
func AdminHandler(backends []*Backend) http.Handler {
	mux := http.NewServeMux()
	pick := func(r *http.Request) ([]*Backend, error) {
		q := r.URL.Query().Get("backend")
		if q == "" {
			return backends, nil
		}
		i, err := strconv.Atoi(q)
		if err != nil || i < 0 || i >= len(backends) {
			return nil, fmt.Errorf("backend must be 0..%d", len(backends)-1)
		}
		return backends[i : i+1], nil
	}
	mux.HandleFunc("GET /mock/faults", func(w http.ResponseWriter, r *http.Request) {
		bs, err := pick(r)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
			return
		}
		out := make([]Faults, len(bs))
		for i, b := range bs {
			out[i] = *b.faults.Load()
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("POST /mock/faults", func(w http.ResponseWriter, r *http.Request) {
		bs, err := pick(r)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
			return
		}
		var f Faults
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&f); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
			return
		}
		for _, b := range bs {
			b.faults.Store(&f)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /mock/stats", func(w http.ResponseWriter, _ *http.Request) {
		type row struct {
			Backend   int    `json:"backend"`
			Profile   string `json:"profile"`
			Requests  uint64 `json:"requests"`
			Cancelled uint64 `json:"cancelled"`
			Engine    any    `json:"engine"`
		}
		out := make([]row, len(backends))
		for i, b := range backends {
			out[i] = row{i, b.Profile().Name, b.requests.Load(), b.httpCancelled.Load(), b.Stats()}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	})
	return mux
}
