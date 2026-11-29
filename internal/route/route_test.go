package route

import (
	"reflect"
	"testing"
	"time"
)

func TestOrdered(t *testing.T) {
	rows := []Row{{Feasible: false}, {Feasible: true}, {Feasible: false}, {Feasible: true}}
	if got := Ordered(0, rows); !reflect.DeepEqual(got, []int{1, 3}) {
		t.Fatal(got)
	}
}

func TestRoundRobin(t *testing.T) {
	p := NewRoundRobin()
	rows := []Row{{Feasible: true}, {Feasible: true}, {Feasible: true}}
	want := [][]int{{0, 1, 2}, {1, 2, 0}, {2, 0, 1}, {0, 1, 2}}
	for i, w := range want {
		got, ok := Apply(p, 0, rows)
		if !ok || !reflect.DeepEqual(got, w) {
			t.Fatalf("call %d: got %v (ok=%v), want %v", i, got, ok, w)
		}
	}
	// Skips infeasible rows while still rotating across remaining feasible ones.
	partial := []Row{{Feasible: false}, {Feasible: true}, {Feasible: true}}
	g1, _ := Apply(p, 0, partial)
	g2, _ := Apply(p, 0, partial)
	if reflect.DeepEqual(g1, g2) || len(g1) != 2 || len(g2) != 2 {
		t.Fatalf("partial rotation: %v then %v", g1, g2)
	}
}

// Whatever a policy returns, only feasible rows come out, each once.
func TestApplyKeepsThePromises(t *testing.T) {
	rows := []Row{{Feasible: true}, {Feasible: false}, {Feasible: true}}
	for name, c := range map[string]struct {
		p    Policy
		want []int
		ok   bool
	}{
		"ordered":    {Ordered, []int{0, 2}, true},
		"reversed":   {func(uint64, []Row) []int { return []int{2, 1, 0} }, []int{2, 0}, true},
		"duplicates": {func(uint64, []Row) []int { return []int{2, 2, 0, 2} }, []int{2, 0}, true},
		"nothing":    {func(uint64, []Row) []int { return nil }, nil, true},
		"infeasible": {func(uint64, []Row) []int { return []int{1} }, nil, true},
		"outside":    {func(uint64, []Row) []int { return []int{7} }, []int{0, 2}, false},
		"negative":   {func(uint64, []Row) []int { return []int{-1} }, []int{0, 2}, false},
		"panic":      {func(uint64, []Row) []int { panic("x") }, []int{0, 2}, false},
		"nil policy": {nil, []int{0, 2}, false},
	} {
		got, ok := Apply(c.p, 0, rows)
		if ok != c.ok || len(got) != len(c.want) || len(got) > 0 && !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v %v", name, got, ok)
		}
	}
}

func TestEarliest(t *testing.T) {
	a, b := time.Unix(10, 0), time.Unix(20, 0)
	if got := Earliest([]Row{{Until: b}, {}, {Until: a}}); !got.Equal(a) {
		t.Fatal(got)
	}
	if !Earliest(nil).IsZero() {
		t.Fatal("empty")
	}
}

func BenchmarkDecide10(b *testing.B) {
	rows := make([]Row, 10)
	for i := range rows {
		rows[i].Feasible = i%2 == 0
	}
	b.ReportAllocs()
	for b.Loop() {
		Apply(Ordered, 0, rows)
	}
}
