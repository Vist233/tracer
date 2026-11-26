package auth

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"llmgateway/internal/reqctx"
)

var t0 = time.Unix(1_800_000_000, 0)

func key(i int) string { return fmt.Sprintf("sk-%043d", i) }

func hdr(v string) http.Header { return http.Header{"Authorization": {v}} }

func table(n int, expires time.Time) *Keys {
	k := &Keys{}
	es := make([]Entry, n)
	for i := range es {
		es[i] = Entry{Hash: sha256.Sum256([]byte(key(i))), Expires: expires, Who: reqctx.Principal{KeyID: int64(i), AccountID: 7}}
	}
	k.Load(es)
	return k
}

func TestGenerateMakesKeysThatWhoAccepts(t *testing.T) {
	key, hash, prefix := Generate()
	k := &Keys{}
	k.Load([]Entry{{Hash: hash, Who: reqctx.Principal{KeyID: 9}}})
	if w, pe := k.Who(hdr("Bearer "+key), t0); pe != nil || w.KeyID != 9 || len(key) != KeyLen || prefix != key[:8] {
		t.Fatalf("%q %v", key, pe)
	}
	if k2, _, _ := Generate(); k2 == key {
		t.Fatal("two equal keys")
	}
}

func TestWho(t *testing.T) {
	k := table(3, time.Time{})
	if w, pe := k.Who(hdr("Bearer "+key(2)), t0); pe != nil || w.KeyID != 2 || w.AccountID != 7 {
		t.Fatalf("%+v %v", w, pe)
	}
	for _, h := range []string{"", key(2), "bearer " + key(2), "Bearer " + key(9), "Bearer " + key(2) + "x", "Bearer " + strings.Replace(key(2), "sk-", "pk-", 1), "Bearer  " + key(2)} {
		if w, pe := k.Who(hdr(h), t0); pe == nil || w != nil || pe.Status != 401 || pe.Code != "invalid_api_key" {
			t.Errorf("%q: %+v %v", h, w, pe)
		}
	}
	if _, pe := (&Keys{}).Who(hdr("Bearer "+key(0)), t0); pe == nil {
		t.Fatal("an empty table let somebody in")
	}
}

// A key that expires between two reloads is refused at its expiry, not at the next reload.
func TestExpiryIsCheckedPerRequest(t *testing.T) {
	k := table(1, t0.Add(time.Minute))
	if _, pe := k.Who(hdr("Bearer "+key(0)), t0.Add(59*time.Second)); pe != nil {
		t.Fatal("refused before expiry")
	}
	if _, pe := k.Who(hdr("Bearer "+key(0)), t0.Add(time.Minute)); pe == nil {
		t.Fatal("accepted at expiry")
	}
}

// Reloads while requests look keys up: no lock, no torn table (race detector), a revoked key stops working.
func TestReloadUnderLoad(t *testing.T) {
	k := table(100, time.Time{})
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, pe := k.Who(hdr("Bearer "+key(1)), t0); pe != nil {
					t.Error("key 1 refused during a reload")
					return
				}
				k.Who(hdr("Bearer "+key(50)), t0)
			}
		}()
	}
	for i := range 200 {
		n := 100
		if i%2 == 1 {
			n = 2 // key 50 revoked, key 1 kept
		}
		k.Load(table(n, time.Time{}).export())
	}
	close(stop)
	wg.Wait()
	k.Load(table(2, time.Time{}).export())
	if _, pe := k.Who(hdr("Bearer "+key(50)), t0); pe == nil {
		t.Fatal("a revoked key works")
	}
}

func (k *Keys) export() []Entry {
	var out []Entry
	for h, e := range *k.tab.Load() {
		out = append(out, Entry{Hash: h, Expires: e.expires, Who: *e.who})
	}
	return out
}

// BenchmarkWho is the whole cost on the request path: header, SHA-256, one map lookup, 10,000 keys.
func BenchmarkWho(b *testing.B) {
	k := table(10000, time.Time{})
	h := hdr("Bearer " + key(4242))
	for b.Loop() {
		if _, pe := k.Who(h, t0); pe != nil {
			b.Fatal(pe)
		}
	}
}

func BenchmarkWhoWrongKey(b *testing.B) {
	k := table(10000, time.Time{})
	h := hdr("Bearer " + key(99999))
	for b.Loop() {
		k.Who(h, t0)
	}
}

// BenchmarkTableMemory reports the bytes held per key in the table.
func BenchmarkTableMemory(b *testing.B) {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	k := table(10000, time.Time{})
	runtime.GC()
	runtime.ReadMemStats(&after)
	for b.Loop() {
	}
	b.ReportMetric(float64(after.HeapAlloc-before.HeapAlloc)/10000, "heldB/key")
	runtime.KeepAlive(k)
}

func TestSaltIsPerAccountAndStable(t *testing.T) {
	a, b := Salt(1), Salt(2)
	if a == b || len(a) != 8 || Salt(1) != a {
		t.Fatalf("salts %q %q", a, b)
	}
}
