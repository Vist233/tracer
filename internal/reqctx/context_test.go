package reqctx

import (
	"testing"
	"time"
)

func TestFinalizersRunInReverseOnce(t *testing.T) {
	rc := New("id", time.Now())
	var order []int
	for i := 1; i <= 3; i++ {
		rc.OnFinish(func(*RequestContext) { order = append(order, i) })
	}
	rc.Finish()
	rc.Finish()
	if len(order) != 3 || order[0] != 3 || order[1] != 2 || order[2] != 1 {
		t.Fatalf("order = %v", order)
	}
}

func TestPanickingFinalizerDoesNotSkipOthers(t *testing.T) {
	rc := New("id", time.Now())
	ran := 0
	rc.OnFinish(func(*RequestContext) { ran++ })
	rc.OnFinish(func(*RequestContext) { panic("boom") })
	rc.OnFinish(func(*RequestContext) { ran++ })
	defer func() {
		if p := recover(); p != "boom" {
			t.Fatalf("panic = %v", p)
		}
		if ran != 2 {
			t.Fatalf("ran = %d, want 2", ran)
		}
	}()
	rc.Finish()
}

func TestMarksAndDerived(t *testing.T) {
	start := time.Now()
	var m Marks
	m.Start = start
	m.Set(Recv, start) // same instant still counts as reached
	m.Set(ClContent, start.Add(200*time.Millisecond))
	m.Set(ClLast, start.Add(200*time.Millisecond+99*10*time.Millisecond))
	if d, ok := m.TTFT(); !ok || d != 200*time.Millisecond-1 {
		t.Fatalf("TTFT = %v %v", d, ok)
	}
	if d, ok := m.TPOT(100); !ok || d != 10*time.Millisecond {
		t.Fatalf("TPOT = %v %v", d, ok)
	}
	if _, ok := m.QueueWait(); ok {
		t.Fatal("QueueWait reported without marks")
	}
	if Done.String() != "done" || NumMarks.String() != "unknown" {
		t.Fatal("mark names")
	}
}
