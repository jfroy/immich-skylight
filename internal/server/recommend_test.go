package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

var errFull = errors.New("full")

func TestRecommendWebhook(t *testing.T) {
	var got []string
	fail := error(nil)
	srv := New(Options{Addr: ":0", Registry: prometheus.NewRegistry(), WebhookSecret: "s3cret",
		OnArrival: func(_ context.Context, id string) error {
			if fail != nil {
				return fail
			}
			got = append(got, id)
			return nil
		},
		IsOverloaded: func(err error) bool { return errors.Is(err, errFull) },
	})
	do := func(secret, ctype, body string) int {
		r := httptest.NewRequest(http.MethodPost, "/webhook/recommend", strings.NewReader(body))
		if secret != "" {
			r.Header.Set(WebhookHeader, secret)
		}
		if ctype != "" {
			r.Header.Set("Content-Type", ctype)
		}
		w := httptest.NewRecorder()
		srv.Handler.ServeHTTP(w, r)
		return w.Code
	}
	id := "0B2A4C3D-1111-4AAA-8BBB-000000000001"
	ok := `{"type":"AssetV1","trigger":"AssetCreate","data":{"asset":{"id":"` + id + `","originalPath":"https://evil/x.jpg"}}}`
	for name, c := range map[string]struct {
		secret, ctype, body string
		want                int
	}{
		"wrong secret":      {"nope", "application/json", ok, 403},
		"not json":          {"s3cret", "text/plain", ok, 400},
		"malformed":         {"s3cret", "application/json", `{"type":`, 400},
		"trailing data":     {"s3cret", "application/json", ok + ok, 400},
		"bad trigger":       {"s3cret", "application/json", strings.Replace(ok, "AssetCreate", "UserDeleted", 1), 400},
		"bad type":          {"s3cret", "application/json", strings.Replace(ok, "AssetV1", "Album", 1), 400},
		"bad uuid":          {"s3cret", "application/json", strings.Replace(ok, id, "../../etc", 1), 400},
		"too large":         {"s3cret", "application/json", `{"type":"AssetV1","pad":"` + strings.Repeat("x", 70<<10) + `"}`, 413},
		"tag event ignored": {"s3cret", "application/json", strings.Replace(ok, "AssetCreate", "AssetTagged", 1), 202},
	} {
		if code := do(c.secret, c.ctype, c.body); code != c.want {
			t.Errorf("%s: %d, want %d", name, code, c.want)
		}
	}
	if len(got) != 0 {
		t.Fatalf("invalid or ignored events were recorded: %v", got)
	}
	if code := do("s3cret", "application/json; charset=utf-8", ok); code != 202 {
		t.Fatalf("valid event: %d", code)
	}
	if len(got) != 1 || got[0] != strings.ToLower(id) {
		t.Fatalf("recorded %v", got)
	}
	fail = errFull
	if code := do("s3cret", "application/json", ok); code != 429 {
		t.Errorf("overload: %d", code)
	}
	fail = errors.New("disk I/O error")
	if code := do("s3cret", "application/json", ok); code != 503 {
		t.Errorf("storage failure: %d", code)
	}
	// The legacy nudge endpoint is preserved.
	r := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader("{}"))
	r.Header.Set(WebhookHeader, "s3cret")
	w := httptest.NewRecorder()
	srv.Handler.ServeHTTP(w, r)
	if w.Code != 202 {
		t.Errorf("legacy webhook: %d", w.Code)
	}
}
