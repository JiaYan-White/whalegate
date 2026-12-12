package gateway

import (
	"errors"
	"strings"
	"testing"

	"whalegate/internal/upstream"
)

func TestExplainUpstream(t *testing.T) {
	cases := []struct {
		name     string
		platform string
		ue       *upstream.UpstreamError
		wantCode string
		wantWord string
	}{
		{
			name:     "rate limited",
			platform: "pollinations",
			ue:       &upstream.UpstreamError{Status: 429, Body: `{"error":"slow down"}`},
			wantCode: "upstream_rate_limited",
			wantWord: "pollinations",
		},
		{
			name:     "quota",
			platform: "kilo",
			ue:       &upstream.UpstreamError{Status: 402, Body: `{}`},
			wantCode: "upstream_quota",
			wantWord: "免费模型",
		},
		{
			name:     "auth",
			platform: "nvidia",
			ue:       &upstream.UpstreamError{Status: 401, Body: `{"error":"bad key"}`},
			wantCode: "upstream_auth",
			wantWord: "控制台",
		},
		{
			name:     "model gone",
			platform: "kilo",
			ue:       &upstream.UpstreamError{Status: 404, Body: `{"error":"unavailable_model"}`},
			wantCode: "model_unavailable",
			wantWord: "/v1/models",
		},
		{
			name:     "needs login is checked before generic 5xx",
			platform: "kilo",
			ue:       &upstream.UpstreamError{Status: 200, Body: `{"error":"PAID_MODEL_AUTH_REQUIRED"}`},
			wantCode: "model_requires_login",
			wantWord: "登录",
		},
		{
			name:     "upstream 500",
			platform: "pollinations",
			ue:       &upstream.UpstreamError{Status: 503, Body: `{"status":503}`},
			wantCode: "upstream_broken",
			wantWord: "503",
		},
		{
			name:     "transport failure",
			platform: "pollinations",
			ue:       &upstream.UpstreamError{Err: errors.New("dial tcp: timeout")},
			wantCode: "upstream_unreachable",
			wantWord: "网络",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, msg := explainUpstream(c.platform, c.ue)
			if code != c.wantCode {
				t.Fatalf("code = %q, want %q (msg=%q)", code, c.wantCode, msg)
			}
			if !strings.Contains(msg, c.wantWord) {
				t.Fatalf("message %q does not mention %q", msg, c.wantWord)
			}
			if !strings.Contains(msg, "建议") {
				t.Fatalf("message %q gives no advice", msg)
			}
		})
	}
}

// The raw upstream body is what makes a report debuggable, but it must not
// swallow the message: a 5 KB HTML error page should be clipped.
func TestExplainUpstreamClipsRawBody(t *testing.T) {
	long := strings.Repeat("x", 5000)
	_, msg := explainUpstream("p", &upstream.UpstreamError{Status: 500, Body: long})
	if len([]rune(msg)) > rawSnippetMax+400 {
		t.Fatalf("message not clipped: %d runes", len([]rune(msg)))
	}
	if !strings.Contains(msg, "…") {
		t.Fatal("clipped snippet should be marked with an ellipsis")
	}
}

func TestExplainUpstreamEmptyPlatform(t *testing.T) {
	code, msg := explainUpstream("", &upstream.UpstreamError{Status: 429})
	if code != "upstream_rate_limited" {
		t.Fatalf("code = %q", code)
	}
	if strings.Contains(msg, "  ") || strings.Contains(msg, "该平台限流") == false {
		t.Fatalf("empty platform should read naturally, got %q", msg)
	}
}

func TestStreamErrorTextHasCodePrefix(t *testing.T) {
	s := &Server{}
	got := s.streamErrorText("p", &upstream.UpstreamError{Status: 429})
	if !strings.HasPrefix(got, "upstream_rate_limited: ") {
		t.Fatalf("got %q", got)
	}
	got = s.streamErrorText("p", errors.New("boom"))
	if !strings.HasPrefix(got, "gateway_error: ") {
		t.Fatalf("got %q", got)
	}
}

func TestItoa(t *testing.T) {
	for _, c := range []struct {
		in   int
		want string
	}{
		{0, "0"}, {7, "7"}, {429, "429"}, {-3, "-3"},
	} {
		if got := itoa(c.in); got != c.want {
			t.Fatalf("itoa(%d) = %q, want %q", c.in, got, c.want)
		}
	}
}
