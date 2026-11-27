package reqctx

import (
	"context"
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

func TestResponseStartedWhoKeepAndReleaseBody(t *testing.T) {
	rc := New("id", time.Now())
	if rc.Response.Started() {
		t.Fatal("fresh response reported started")
	}
	rc.Response.Status = 200
	if !rc.Response.Started() {
		t.Fatal("response with status 200 not started")
	}
	if WhoFrom(context.Background()) != nil {
		t.Fatal("empty context had principal")
	}
	p := &Principal{KeyID: 7, AccountID: 3}
	if got := WhoFrom(WithWho(context.Background(), p)); got != p {
		t.Fatalf("WhoFrom = %v, want %v", got, p)
	}
	// Keep is a no-op when Capture <= 0.
	rc.Keep([]byte("ignored"))
	if len(rc.Answer) != 0 || rc.AnswerCut {
		t.Fatalf("Keep with Capture=0 stored %q cut=%v", rc.Answer, rc.AnswerCut)
	}
	rc.Capture = 5
	rc.Keep([]byte("abc"))
	rc.Keep([]byte("de"))
	if string(rc.Answer) != "abcde" || rc.AnswerCut {
		t.Fatalf("exact boundary: %q cut=%v", rc.Answer, rc.AnswerCut)
	}
	rc.Keep([]byte("f"))
	if string(rc.Answer) != "abcde" || !rc.AnswerCut {
		t.Fatalf("overflow: %q cut=%v", rc.Answer, rc.AnswerCut)
	}
	// SetBody + ReleaseBody invokes OnBody and release exactly once.
	var onBodyCalls, releaseCalls int
	rc.OnBody = func(_ *RequestContext, b []byte) {
		onBodyCalls++
		if string(b) != "payload" {
			t.Errorf("OnBody got %q", b)
		}
	}
	rc.SetBody([]byte("payload"), func() { releaseCalls++ })
	rc.ReleaseBody()
	rc.ReleaseBody()
	if onBodyCalls != 1 || releaseCalls != 1 || rc.Body != nil {
		t.Fatalf("onBody=%d release=%d body=%v", onBodyCalls, releaseCalls, rc.Body)
	}
}
