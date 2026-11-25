package experiment

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"loadgen/load"
	"loadgen/report"
	"loadgen/workload"
)

func spec() Spec {
	return Spec{Name: "t", Mock: Mock{Profile: "instant"}, Rates: []float64{1, 2}, Repeats: 2,
		Workload: workload.Spec{Workload: "fixed", DurationS: 10}, Variants: []Variant{{Name: "a"}, {Name: "b", Direct: true}}}
}

func TestSweepRunsEverythingOnceAndRotates(t *testing.T) {
	var order []string
	exec := func(_ context.Context, _ Spec, v Variant, rate float64, rep int) (Run, []load.Result, error) {
		order = append(order, v.Name)
		return Run{Variant: v.Name, Rate: rate, Repeat: rep, Summary: report.Summary{Valid: true, Counted: 1, Classes: map[string]int{"ok": 1}}}, nil, nil
	}
	dir := t.TempDir()
	runs, err := Do(context.Background(), spec(), dir, "abc", exec, func(string) {})
	if err != nil || len(runs) != 8 {
		t.Fatalf("%v %d", err, len(runs))
	}
	if strings.Join(order, "") != "abbaabba" {
		t.Fatalf("order %v", order)
	}
	for _, f := range []string{"spec.json", "commit.txt", "runs.json", "table.md"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Error(err)
		}
	}
	b, _ := os.ReadFile(filepath.Join(dir, "spec.json"))
	if _, err := ReadSpec(b); err != nil {
		t.Errorf("the saved spec cannot be run again: %v", err)
	}
}

func TestAFailedRunKeepsTheEarlierOnes(t *testing.T) {
	n := 0
	exec := func(context.Context, Spec, Variant, float64, int) (Run, []load.Result, error) {
		if n++; n == 3 {
			return Run{}, nil, errors.New("boom")
		}
		return Run{Variant: "a"}, nil, nil
	}
	dir := t.TempDir()
	if _, err := Do(context.Background(), spec(), dir, "", exec, func(string) {}); err == nil {
		t.Fatal("no error")
	}
	var saved []Run
	b, _ := os.ReadFile(filepath.Join(dir, "runs.json"))
	if json.Unmarshal(b, &saved) != nil || len(saved) != 2 {
		t.Fatalf("saved %d runs", len(saved))
	}
}

func TestCapacitySearch(t *testing.T) {
	limit := 37.0
	at := func(rate float64) (Run, error) {
		g := 1.0
		if rate > limit {
			g = 0.5
		}
		return Run{Summary: report.Summary{Valid: true, GoodRatio: g}}, nil
	}
	out, err := search(Capacity{Lo: 1, Hi: 1000, Good: 0.95, Steps: 12}, at)
	if err != nil || !strings.Contains(out, "36.") && !strings.Contains(out, "37 ") {
		t.Fatalf("%v %s", err, out)
	}
	limit = 0.5
	if _, err := search(Capacity{Lo: 1, Hi: 1000, Good: 0.95, Steps: 3}, at); err == nil {
		t.Fatal("a failing lower bound must be reported")
	}
	if _, err := search(Capacity{Lo: 1, Hi: 10, Good: 0.9, Steps: 3}, func(float64) (Run, error) { return Run{}, nil }); err == nil {
		t.Fatal("an invalid run must not move the search")
	}
}

func TestMerge(t *testing.T) {
	base := map[string]any{"a": map[string]any{"x": 1, "y": 2}, "b": 1}
	got := merge(base, map[string]any{"a": map[string]any{"y": 3}, "b": map[string]any{"z": 1}})
	want := map[string]any{"a": map[string]any{"x": 1, "y": 3}, "b": map[string]any{"z": 1}}
	if !reflect.DeepEqual(got, want) || base["a"].(map[string]any)["y"] != 2 {
		t.Fatalf("%v (base %v)", got, base)
	}
}

func TestSpecErrors(t *testing.T) {
	ok := spec()
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, f := range map[string]func(*Spec){
		"duplicate": func(s *Spec) { s.Variants[1].Name = "a" },
		"rates":     func(s *Spec) { s.Rates = nil },
		"repeats":   func(s *Spec) { s.Repeats = 0 },
		"warmup":    func(s *Spec) { s.WarmupS = 10 },
		"capacity":  func(s *Spec) { s.Capacity = &Capacity{Lo: 1, Hi: 2, Good: 1, Steps: 1} },
		"direct":    func(s *Spec) { s.Variants[1].Config = map[string]any{} },
	} {
		s := spec()
		f(&s)
		if s.Validate() == nil {
			t.Errorf("accepted %s", name)
		}
	}
	if _, err := ReadSpec([]byte(`{"nmae":"x"}`)); err == nil {
		t.Error("accepted an unknown field")
	}
}

func TestParseMetrics(t *testing.T) {
	m := parseMetrics("# HELP a b\na 1.5\nb{c=\"d\"} 2\nbad x\n")
	if m["a"] != 1.5 || m[`b{c="d"}`] != 2 || len(m) != 2 {
		t.Fatal(m)
	}
}

func TestExpectations(t *testing.T) {
	s := Spec{Expect: map[string]Expect{"v": {MinOK: 0.9, MaxUpstream: 1.5}}}
	run := func(ok, all int, sent uint64, valid bool) []Run {
		return []Run{{Variant: "v", Sent: []uint64{sent}, Summary: report.Summary{Counted: all, Valid: valid, Classes: map[string]int{load.OK: ok}}}, {Variant: "other"}}
	}
	if err := s.check(run(95, 100, 120, true)); err != nil {
		t.Error(err)
	}
	for i, r := range [][]Run{run(80, 100, 100, true), run(95, 100, 200, true), run(95, 100, 100, false), nil} {
		if s.check(r) == nil {
			t.Errorf("case %d passed", i)
		}
	}
}
