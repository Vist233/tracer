package route

import (
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func rowsOf(ids ...string) []Row {
	rows := make([]Row, len(ids))
	for i, id := range ids {
		rows[i] = Row{Channel: id, Feasible: true}
	}
	return rows
}

func keys(n int) []uint64 {
	out := make([]uint64, n)
	for i := range out {
		out[i] = SessionKey([]byte(fmt.Sprintf("session-%d", i)), nil)
	}
	return out
}

// One conversation always gets the same order, whatever happens between its turns (other conversations,
// other keys), and it is the full feasible set, each once.
func TestAffinityIsStable(t *testing.T) {
	p := NewAffinity()
	rows := rowsOf("opencode", "commandcode", "deepseek")
	for _, k := range keys(200) {
		first, ok := Apply(p, k, rows)
		if !ok || len(first) != 3 {
			t.Fatalf("key %x: %v %v", k, first, ok)
		}
		for range 5 {
			Apply(p, k^1, rows) // other conversations in between
			if again, _ := Apply(p, k, rows); !reflect.DeepEqual(again, first) {
				t.Fatalf("key %x: %v then %v", k, first, again)
			}
		}
	}
}

// The order does not depend on the order of rows in the table, only on the channels' names: two gateways
// with the routes written differently, or a reload that reorders them, keep every conversation in place.
func TestAffinityIgnoresTheTableOrder(t *testing.T) {
	p := NewAffinity()
	a := rowsOf("x", "y", "z")
	b := rowsOf("z", "x", "y")
	for _, k := range keys(100) {
		oa, _ := Apply(p, k, a)
		ob, _ := Apply(p, k, b)
		for i := range oa {
			if a[oa[i]].Channel != b[ob[i]].Channel {
				t.Fatalf("key %x: %v vs %v", k, oa, ob)
			}
		}
	}
}

// A resting channel moves only its own conversations, each to its own second choice, and they come back
// when it is open again; nobody else moves.
func TestARestMovesOnlyThatChannelsConversations(t *testing.T) {
	p := NewAffinity()
	open := rowsOf("a", "b", "c", "d")
	resting := rowsOf("a", "b", "c", "d")
	resting[1].Feasible = false
	moved := 0
	for _, k := range keys(2000) {
		before, _ := Apply(p, k, open)
		during, _ := Apply(p, k, resting)
		after, _ := Apply(p, k, open)
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("key %x did not come back: %v then %v", k, before, after)
		}
		want := slices.DeleteFunc(slices.Clone(before), func(i int) bool { return i == 1 })
		if !reflect.DeepEqual(during, want) {
			t.Fatalf("key %x while b rests: %v, want %v", k, during, want)
		}
		if before[0] == 1 {
			moved++
		}
	}
	if moved == 0 {
		t.Fatal("no conversation preferred b")
	}
}

// Adding a channel moves only the conversations that now prefer it (about 1/n of them), not all of them.
func TestAddingAChannelMovesFew(t *testing.T) {
	p := NewAffinity()
	three, four := rowsOf("a", "b", "c"), rowsOf("a", "b", "c", "d")
	ks := keys(4000)
	moved := 0
	for _, k := range ks {
		o3, _ := Apply(p, k, three)
		o4, _ := Apply(p, k, four)
		if four[o4[0]].Channel != three[o3[0]].Channel {
			if four[o4[0]].Channel != "d" {
				t.Fatalf("key %x moved from %s to %s, not to the new channel", k, three[o3[0]].Channel, four[o4[0]].Channel)
			}
			moved++
		}
	}
	if share := float64(moved) / float64(len(ks)); share < 0.2 || share > 0.3 {
		t.Fatalf("%.2f of conversations moved, want about 0.25", share)
	}
}

// Many conversations spread evenly: each of n channels is home to about 1/n of them (here within 15%).
func TestAffinitySpreadsConversations(t *testing.T) {
	p := NewAffinity()
	for _, n := range []int{2, 3, 5, 8} {
		ids := make([]string, n)
		for i := range ids {
			ids[i] = fmt.Sprintf("ch%d", i)
		}
		rows := rowsOf(ids...)
		count := make([]int, n)
		const conv = 20000
		for _, k := range keys(conv) {
			o, _ := Apply(p, k, rows)
			count[o[0]]++
		}
		want := float64(conv) / float64(n)
		for i, c := range count {
			if math.Abs(float64(c)-want)/want > 0.15 {
				t.Fatalf("%d channels: channel %d is home to %d, want about %.0f (%v)", n, i, c, want, count)
			}
		}
	}
}

// Requests without a conversation key are spread like round robin.
func TestAffinityWithoutAKeyRotates(t *testing.T) {
	p := NewAffinity()
	rows := rowsOf("a", "b", "c")
	seen := map[int]int{}
	for range 9 {
		o, _ := Apply(p, 0, rows)
		seen[o[0]]++
	}
	if seen[0] != 3 || seen[1] != 3 || seen[2] != 3 {
		t.Fatal(seen)
	}
}

func TestSessionKey(t *testing.T) {
	if SessionKey(nil, nil) != 0 {
		t.Fatal("nothing gives no key")
	}
	a, b := SessionKey([]byte("s1"), nil), SessionKey([]byte("s2"), nil)
	if a == 0 || b == 0 || a == b || a != SessionKey([]byte("s1"), nil) {
		t.Fatal(a, b)
	}
	// An explicit id and an opening with the same bytes are different domains.
	if SessionKey([]byte("x"), nil) == SessionKey(nil, []byte("x")) {
		t.Fatal("domains collide")
	}
	// A long opening: the same system prompt with different first user messages gives different keys, and
	// a change in the middle beyond the sampled bytes still changes the key through the length.
	system := strings.Repeat("s", 40<<10)
	o1, o2 := system+"user one", system+"user two"
	if SessionKey(nil, []byte(o1)) == SessionKey(nil, []byte(o2)) {
		t.Fatal("different first messages after a long system prompt share a key")
	}
	if k1, k2 := SessionKey(nil, []byte(o1)), SessionKey(nil, []byte(system+"user one")); k1 != k2 {
		t.Fatal("unstable")
	}
}

// The key and the score are pinned: several gateways (and versions) must place a conversation the same way.
func TestScoreIsPinned(t *testing.T) {
	k := SessionKey([]byte("pinned"), nil)
	got := fmt.Sprintf("%016x %016x", k, Score(k, "deepseek"))
	if want := "d322fa5b0ca5b41c 0b27117ec8bd516f"; got != want {
		t.Fatalf("got %s, want %s: changing these moves every conversation to another channel", got, want)
	}
}

func BenchmarkSessionKeyOpening64K(b *testing.B) {
	opening := []byte(strings.Repeat("x", 64<<10))
	b.SetBytes(int64(len(opening)))
	for b.Loop() {
		SessionKey(nil, opening)
	}
}

func BenchmarkAffinity3(b *testing.B) {
	p := NewAffinity()
	rows := rowsOf("opencode", "commandcode", "deepseek")
	k := SessionKey([]byte("s"), nil)
	b.ReportAllocs()
	for b.Loop() {
		Apply(p, k, rows)
	}
}
