package protocol

import (
	"net/http/httptest"
	"testing"
)

func TestErrorJSONGolden(t *testing.T) {
	cases := []struct {
		err  *Error
		want string
	}{
		{InvalidRequest("messages is required", "messages"),
			`{"error":{"message":"messages is required","type":"invalid_request_error","param":"messages","code":"invalid_request"}}`},
		{RequestTooLarge(8000000),
			`{"error":{"message":"request body exceeds 8000000 bytes","type":"invalid_request_error","param":null,"code":"request_too_large"}}`},
		{Overloaded("too many open requests", 1),
			`{"error":{"message":"too many open requests","type":"server_error","param":null,"code":"overloaded"}}`},
		{&Error{Status: 429, Code: CodeRateLimited, Message: "slow down"},
			`{"error":{"message":"slow down","type":"rate_limit_error","param":null,"code":"rate_limited"}}`},
		{NotFound(`/x"<y>`),
			`{"error":{"message":"unknown path \"/x\\\"\u003cy\u003e\"","type":"invalid_request_error","param":null,"code":"not_found"}}`},
	}
	for _, tc := range cases {
		if got := string(tc.err.JSON()); got != tc.want {
			t.Errorf("got  %s\nwant %s", got, tc.want)
		}
	}
}

func TestWriteError(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteError(rec, Overloaded("draining", 5))
	if rec.Code != 503 || rec.Header().Get("Retry-After") != "5" || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("status %d headers %v", rec.Code, rec.Header())
	}
}
