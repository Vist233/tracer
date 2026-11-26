package telemetry

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A day file that cannot be opened loses that line, counted as a write error, and the next line tries again:
// a passing disk problem does not stop the log for the rest of the day.
func TestRequestLogOpenFailureIsCountedAndRetried(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := t.TempDir()
	reg := NewRegistry()
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	l, err := NewRequestLog(dir, 16, 14, func() time.Time { return now }, reg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	errs := reg.Counter("tracer_request_log_write_errors_total", "")
	l.Write([]byte(`{"n":1}`))
	for t0 := time.Now(); errs.Value() == 0; time.Sleep(5 * time.Millisecond) {
		if time.Since(t0) > 2*time.Second {
			t.Fatal("an open failure was not counted")
		}
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	l.Write([]byte(`{"n":2}`))
	l.Close()
	b, err := os.ReadFile(filepath.Join(dir, "requests-2026-11-26.jsonl"))
	if err != nil || strings.TrimSpace(string(b)) != `{"n":2}` {
		t.Fatalf("after the disk came back: %q %v", b, err)
	}
	if w := reg.Counter("tracer_request_log_lines_total", "").Value(); w != 1 || errs.Value() != 1 {
		t.Fatalf("written %d, errors %d; want 1 and 1", w, errs.Value())
	}
}
