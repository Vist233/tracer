package protocol

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
	"unicode"
)

// TestCorpusShareGPT runs every ShareGPT conversation through the request path's parsing: each one
// becomes a real chat request body, which must parse, agree with encoding/json, and survive the
// usage rewrite. It needs the dataset (not in the repository) and is skipped without it:
//
//	TRACER_DATASET_DIR=<dir containing sharegpt/ShareGPT_V3_unfiltered_cleaned_split.json> make corpus
//
// Only aggregate statistics are printed; no conversation text leaves the test.
func TestCorpusShareGPT(t *testing.T) {
	dir := os.Getenv("TRACER_DATASET_DIR")
	if dir == "" {
		t.Skip("TRACER_DATASET_DIR not set")
	}
	f, err := os.Open(filepath.Join(dir, "sharegpt", "ShareGPT_V3_unfiltered_cleaned_split.json"))
	if err != nil {
		t.Skipf("dataset not available: %v", err)
	}
	defer f.Close()

	dec := json.NewDecoder(f)
	if _, err := dec.Token(); err != nil { // '['
		t.Fatal(err)
	}
	roles := map[string]string{"human": "user", "user": "user", "gpt": "assistant", "chatgpt": "assistant", "bing": "assistant", "bard": "assistant", "system": "system"}
	var sizes []int
	var parseTime time.Duration
	var totalBytes, cjk, skipped int
	for dec.More() {
		var conv struct {
			Conversations []struct{ From, Value string } `json:"conversations"`
		}
		if err := dec.Decode(&conv); err != nil {
			t.Fatal(err)
		}
		type msg struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		}
		var msgs []msg
		hasCJK := false
		for _, m := range conv.Conversations {
			r, ok := roles[m.From]
			if !ok {
				continue
			}
			msgs = append(msgs, msg{r, m.Value})
			if !hasCJK {
				for _, ch := range m.Value {
					if unicode.Is(unicode.Han, ch) {
						hasCJK = true
						break
					}
				}
			}
		}
		if len(msgs) == 0 {
			skipped++
			continue
		}
		body, _ := json.Marshal(map[string]any{"model": "qwen", "messages": msgs, "stream": true})

		t0 := time.Now()
		c, perr := ParseChat(body)
		parseTime += time.Since(t0)
		if perr != nil {
			t.Fatalf("conversation %d rejected: %v", len(sizes), perr)
		}
		if c.Model != "qwen" || c.Messages != len(msgs) || !c.Stream {
			t.Fatalf("conversation %d: fields differ: %+v", len(sizes), c)
		}
		out := c.Apply(Rewrite{IncludeUsage: true})
		if c2, err := ParseChat(out); err != nil || !c2.IncludeUsage || !json.Valid(out) {
			t.Fatalf("conversation %d: rewrite broken: %v", len(sizes), err)
		}
		sizes = append(sizes, len(body))
		totalBytes += len(body)
		if hasCJK {
			cjk++
		}
	}
	slices.Sort(sizes)
	p := func(q float64) int { return sizes[int(q*float64(len(sizes)-1))] }
	t.Logf("requests %d (skipped %d empty); with Chinese characters %.1f%%", len(sizes), skipped, 100*float64(cjk)/float64(len(sizes)))
	t.Logf("body bytes p50 %d, p90 %d, p99 %d, max %d", p(0.5), p(0.9), p(0.99), sizes[len(sizes)-1])
	t.Logf("ParseChat total %v over %d MB: %.0f MB/s", parseTime.Round(time.Millisecond), totalBytes>>20, float64(totalBytes)/parseTime.Seconds()/1e6)
}
