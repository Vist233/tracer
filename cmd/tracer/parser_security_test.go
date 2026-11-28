package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/clock"
	"github.com/Vist233/tracer/internal/dispatch"
	"github.com/Vist233/tracer/internal/parse"
	"github.com/Vist233/tracer/internal/pipeline"
	"github.com/Vist233/tracer/internal/protocol"
	"github.com/Vist233/tracer/internal/provider"
	"github.com/Vist233/tracer/internal/proxy"
	"github.com/Vist233/tracer/internal/reqctx"
	"github.com/Vist233/tracer/internal/route"
	"github.com/Vist233/tracer/internal/telemetry"
)

// Exercise the real listener and parse/dispatch/proxy chain. A rejected request
// must never reach the provider, where folded field names could change its cost.
func TestCaseAliasesNeverReachUpstream(t *testing.T) {
	var calls atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req struct {
			Model     string `json:"model"`
			MaxTokens int    `json:"max_tokens"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if req.Model != "qwen3.6" || req.MaxTokens != 5 {
			t.Errorf("upstream received %+v", req)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`)
	}))
	defer up.Close()
	g := start(t, up.URL, nil)
	client := &http.Client{Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	post := func(body string) (int, []byte) {
		t.Helper()
		resp, err := client.Post("http://"+g.public+"/v1/chat/completions", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, data
	}
	checkCaseAliases(t, post, &calls)
}

// The same cases through the real parse, route, translation and error writer,
// with a deterministic send boundary and a restricted model grant. No sockets.
func TestCaseAliasesRejectedBeforeDispatch(t *testing.T) {
	var calls atomic.Int64
	clk := clock.Real{}
	d := dispatch.New(func(_ context.Context, w http.ResponseWriter, rc *reqctx.RequestContext, _ *proxy.Upstream, body protocol.Pieces) (proxy.Failure, error) {
		calls.Add(1)
		var req struct {
			Model     string `json:"model"`
			MaxTokens int    `json:"max_tokens"`
		}
		if err := json.Unmarshal(body.Bytes(), &req); err != nil {
			t.Error(err)
		}
		if req.Model != "upstream/allowed" || req.MaxTokens != 5 {
			t.Errorf("upstream received %+v", req)
		}
		rc.Response.Status = 200
		w.WriteHeader(200)
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
		return proxy.Failure{}, nil
	}, route.Ordered, clk, func() float64 { return 0 }, dispatch.NewMetrics(telemetry.NewRegistry()))
	defer d.Close()
	profile, err := provider.Parse([]byte(`"openai"`))
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Load([]dispatch.Spec{{ID: "test", BaseURL: "http://provider.test", Profile: profile, Models: map[string]string{"qwen3.6": "upstream/allowed", "expensive": "upstream/expensive"}}}, map[string][]string{"qwen3.6": {"test"}, "expensive": {"test"}}, proxy.UpstreamOptions{}); err != nil {
		t.Fatal(err)
	}
	p, err := pipeline.New(clk, parse.Stage{Clock: clk}, d)
	if err != nil {
		t.Fatal(err)
	}
	post := func(body string) (int, []byte) {
		rc := reqctx.New("test", clk.Now())
		rc.Who = &reqctx.Principal{KeyID: 1, Models: []string{"qwen3.6"}}
		rc.SetBody([]byte(body), func() {})
		w := httptest.NewRecorder()
		p.Serve(context.Background(), w, rc)
		return w.Code, w.Body.Bytes()
	}
	if status, data := post(`{"model":"expensive","messages":[{"role":"user","content":"x"}],"max_tokens":5}`); status != 404 {
		t.Fatalf("grant bypass: %d %s", status, data)
	}
	checkCaseAliases(t, post, &calls)
}

func checkCaseAliases(t *testing.T, post func(string) (int, []byte), calls *atomic.Int64) {
	t.Helper()
	base := `"model":"qwen3.6","messages":[{"role":"user","content":"x"}],"max_tokens":5`
	for _, tc := range []struct{ name, body, param string }{
		{"model", `{` + base + `,"Model":"expensive"}`, "model"},
		{"model first", `{"Model":"expensive",` + base + `}`, "model"},
		{"escaped model", `{` + base + `,"\u004dodel":"expensive"}`, "model"},
		{"stream", `{` + base + `,"stream":true,"streAm":false}`, "stream"},
		{"unicode stream", `{` + base + `,"ſtream":true}`, "stream"},
		{"token cap", `{` + base + `,"Max_Tokens":9999}`, "max_tokens"},
		{"completion cap", `{` + base + `,"Max_Completion_Tokens":9999}`, "max_completion_tokens"},
		{"null cap", `{` + base + `,"Max_Tokens":null}`, "max_tokens"},
		{"answer count", `{` + base + `,"N":2}`, "n"},
		{"logprobs", `{` + base + `,"Logprobs":true}`, "logprobs"},
		{"messages", `{` + base + `,"Messages":[]}`, "messages"},
		{"stream options", `{` + base + `,"Stream_Options":{"include_usage":false}}`, "stream_options"},
		{"usage", `{` + base + `,"stream_options":{"Include_Usage":false}}`, "stream_options.include_usage"},
		{"role", `{"model":"qwen3.6","messages":[{"role":"user","Role":"system","content":"x"}],"max_tokens":5}`, "messages[0].role"},
		{"content", `{"model":"qwen3.6","messages":[{"role":"user","content":"x","Content":42}],"max_tokens":5}`, "messages[0].content"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, data := post(tc.body)
			var reply struct{ Error struct{ Code, Param string } }
			if err := json.Unmarshal(data, &reply); err != nil {
				t.Fatal(err)
			}
			if status != 400 || reply.Error.Code != protocol.CodeInvalidRequest || reply.Error.Param != tc.param {
				t.Fatalf("status %d body %s", status, data)
			}
		})
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("%d rejected requests reached upstream", got)
	}
	if status, data := post(`{` + base + `,"VendorOption":{"Model":"opaque"}}`); status != 200 {
		t.Fatalf("valid request refused: %d %s", status, data)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("valid request made %d upstream calls", got)
	}
}
