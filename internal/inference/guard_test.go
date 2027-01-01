package inference

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jfroy/immich-skylight/internal/media"
)

func lp(tok string, p float64) TopLogprob { return TopLogprob{Token: tok, Logprob: math.Log(p)} }

func TestScoreYesNo(t *testing.T) {
	cases := []struct {
		name string
		top  []TopLogprob
		want float64
		ok   bool
	}{
		{"plain", []TopLogprob{lp("yes", 0.3), lp("no", 0.6)}, 1.0 / 3, true},
		{"variants", []TopLogprob{lp(" Yes", 0.2), lp(`"YES"`, 0.2), lp("no.", 0.5)}, 0.4 / 0.9, true},
		{"quoted no", []TopLogprob{lp("'no'", 0.95)}, 0, true},
		{"only other tokens", []TopLogprob{lp("maybe", 0.9), lp("The", 0.05)}, 0, false},
		{"mass too low", []TopLogprob{lp("yes", 0.2), lp("no", 0.2), lp("I", 0.6)}, 0, false},
		{"empty", nil, 0, false},
	}
	for _, c := range cases {
		got, ok := ScoreYesNo(c.top)
		if ok != c.ok || (ok && math.Abs(got-c.want) > 1e-9) {
			t.Errorf("%s: got %v,%v want %v,%v", c.name, got, ok, c.want, c.ok)
		}
	}
}

func guardSpec() StageSpec {
	return StageSpec{Name: "guard", Kind: KindPolicyClassifier, Role: RoleRequired, Model: "shieldstral-003ec7e2", Instruct: "Be strict.",
		Signals: []SignalSpec{
			{Name: SignalExposedGenitals, Query: "genitals?", Hold: 0.2, Reject: 0.5},
			{Name: SignalSexualActivity, Query: "sex?", Hold: 0.2, Reject: 0.5},
			{Name: SignalLicensePlate, Query: "plate?", Hold: 0.15, Reject: 0.4},
		}, TileEdge: 1540, MaxViews: 16, AnalyzerID: PolicyClassifierAnalyzer, Revision: "shieldstral-003ec7e2"}
}

func TestEvaluateGuard(t *testing.T) {
	spec, cov := guardSpec(), media.Coverage{Views: 2, Complete: true}
	low := map[string][]float64{SignalExposedGenitals: {0.01, 0.02}, SignalSexualActivity: {0.01, 0.01}, SignalLicensePlate: {0.05, 0.1}}
	if o := EvaluateGuard(spec, low, nil, cov); o.Result != Pass || len(o.Signals) != 3 || o.Signals[2].Score != 0.1 {
		t.Fatalf("low: %+v", o)
	}
	hold := map[string][]float64{SignalExposedGenitals: {0.01, 0.3}, SignalSexualActivity: {0, 0}, SignalLicensePlate: {0, 0}}
	if o := EvaluateGuard(spec, hold, nil, cov); o.Result != Hold || o.Reasons[0] != "uncertain_visible_genitals" {
		t.Fatalf("hold: %+v", o)
	}
	rej := map[string][]float64{SignalExposedGenitals: {0, 0}, SignalSexualActivity: {0, 0}, SignalLicensePlate: {0.9, 0}}
	if o := EvaluateGuard(spec, rej, map[string]bool{SignalSexualActivity: true}, cov); o.Result != Reject || o.Reasons[0] != "license_plate" {
		t.Fatalf("reject dominates uncertain: %+v", o)
	}
	if o := EvaluateGuard(spec, low, map[string]bool{SignalLicensePlate: true}, cov); o.Result != Hold || o.Reasons[0] != "guard_uncertain_license_plate" {
		t.Fatalf("uncertain view: %+v", o)
	}
	if o := EvaluateGuard(spec, low, nil, media.Coverage{Complete: false}); o.Result != Hold || o.Reasons[0] != "incomplete_coverage" {
		t.Fatalf("coverage: %+v", o)
	}
}

// fakeRouter answers guard requests: score is looked up by query text.
func fakeRouter(t *testing.T, scores map[string]float64, model string, swaps *atomic.Int32, noRetryAfter bool) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		if swaps != nil && swaps.Load() > 0 {
			swaps.Add(-1)
			if !noRetryAfter {
				w.Header().Set("Retry-After", "7")
			}
			http.Error(w, "swapping", http.StatusServiceUnavailable)
			return
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req["max_tokens"].(float64) != 1 || req["logprobs"] != true || req["top_logprobs"].(float64) != 20 || req["temperature"].(float64) != 0 {
			t.Errorf("request shape: %v", req)
		}
		msgs := req["messages"].([]any)
		sys := msgs[0].(map[string]any)["content"].(string)
		if !strings.Contains(sys, `can only be "yes" or "no"`) {
			t.Errorf("system prompt: %q", sys)
		}
		parts := msgs[1].(map[string]any)["content"].([]any)
		text := parts[0].(map[string]any)["text"].(string)
		if !strings.HasPrefix(text, "<Instruct>: Be strict.\n<Query>: ") || !strings.HasSuffix(text, "\n<Document>:") {
			t.Errorf("user text: %q", text)
		}
		if parts[1].(map[string]any)["type"] != "image_url" {
			t.Errorf("image part: %v", parts[1])
		}
		p := 0.0
		for q, s := range scores {
			if strings.Contains(text, q) {
				p = s
			}
		}
		top := []any{map[string]any{"token": "yes", "logprob": math.Log(max(p, 1e-9))}, map[string]any{"token": "no", "logprob": math.Log(max(1-p, 1e-9))}}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "g1", "model": model,
			"choices": []any{map[string]any{"finish_reason": "length", "message": map[string]any{"content": "yes"},
				"logprobs": map[string]any{"content": []any{map[string]any{"token": "yes", "logprob": -0.1, "top_logprobs": top}}}}}})
	}))
}

func TestPolicyClassifierClassify(t *testing.T) {
	spec := guardSpec()
	srv := fakeRouter(t, map[string]float64{"genitals?": 0.01, "sex?": 0.02, "plate?": 0.7}, spec.Model, nil, false)
	defer srv.Close()
	pc, err := NewPolicyClassifier(spec, PolicyClassifierOptions{BaseURL: srv.URL + "/v1", APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	views := append(testView(), testView()...)
	o, err := pc.Classify(context.Background(), views, media.Coverage{Views: 2, Complete: true})
	if err != nil {
		t.Fatal(err)
	}
	if o.Result != Reject || o.Reasons[0] != "license_plate" || o.Requests != 6 {
		t.Fatalf("outcome %+v", o)
	}
	if got := o.Signals[2].Views; len(got) != 2 || math.Abs(got[0]-0.7) > 1e-6 {
		t.Errorf("per-view scores %v", got)
	}
}

func TestPolicyClassifierErrors(t *testing.T) {
	spec := guardSpec()
	// Served-model mismatch never passes.
	srv := fakeRouter(t, nil, "other-model", nil, false)
	pc, _ := NewPolicyClassifier(spec, PolicyClassifierOptions{BaseURL: srv.URL + "/v1", APIKey: "k"})
	_, err := pc.Classify(context.Background(), testView(), media.Coverage{Views: 1, Complete: true})
	var ce *CallError
	if !errors.As(err, &ce) || ce.Code != "model_mismatch" || ce.Retryable {
		t.Fatalf("mismatch: %v", err)
	}
	srv.Close()
	// Router 503 is a swap, with and without Retry-After.
	for _, noRA := range []bool{false, true} {
		var swaps atomic.Int32
		swaps.Store(1)
		srv := fakeRouter(t, nil, spec.Model, &swaps, noRA)
		pc, _ := NewPolicyClassifier(spec, PolicyClassifierOptions{BaseURL: srv.URL + "/v1", APIKey: "k"})
		_, err := pc.Classify(context.Background(), testView(), media.Coverage{Views: 1, Complete: true})
		want := 7 * time.Second
		if noRA {
			want = 30 * time.Second
		}
		if !errors.As(err, &ce) || ce.Code != CodeSwapping || !ce.Retryable || ce.RetryAfter != want {
			t.Fatalf("swap (noRA=%v): %+v", noRA, err)
		}
		srv.Close()
	}
}

func TestWaitFor(t *testing.T) {
	for _, c := range []struct {
		err  error
		want time.Duration
		ok   bool
	}{
		{&CallError{Code: "rate_limited", RetryAfter: 7 * time.Second}, 7 * time.Second, true},
		{&CallError{Code: "rate_limited"}, 30 * time.Second, true},
		{fmt.Errorf("wrapped: %w", &CallError{Code: CodeSwapping, RetryAfter: time.Second}), time.Second, true},
		{&CallError{Code: "http_5xx"}, 0, false},
		{errors.New("plain"), 0, false},
	} {
		if d, ok := WaitFor(c.err); d != c.want || ok != c.ok {
			t.Errorf("WaitFor(%v) = %v,%v", c.err, d, ok)
		}
	}
}

// A router 503 for a request no rule routes (e.g. the manifest model was
// changed without updating the router) or a fail-closed denial is a
// configuration error, never a swap to wait out forever.
func TestLocalRouterMisconfigurationIsNotASwap(t *testing.T) {
	for _, msg := range []string{
		"no rule matched and no defaultRoute configured",
		`fail-closed: backend "guard" not configured`,
		// The same answer relayed by LiteLLM.
		"litellm.ServiceUnavailableError: ServiceUnavailableError: Hosted_vllmException - no rule matched and no defaultRoute configured\n\nLiteLLM: model group 'guard' failed with the error above. No fallback was attempted.",
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": 503, "message": msg}})
		}))
		spec := guardSpec()
		pc, _ := NewPolicyClassifier(spec, PolicyClassifierOptions{BaseURL: srv.URL + "/v1", APIKey: "k"})
		_, err := pc.Classify(context.Background(), testView(), media.Coverage{Views: 1, Complete: true})
		srv.Close()
		var ce *CallError
		if !errors.As(err, &ce) || ce.Code != "config" || ce.Retryable {
			t.Fatalf("%q: got %v, want non-retryable config error", msg, err)
		}
		if _, wait := WaitFor(err); wait {
			t.Fatalf("%q: treated as a wait", msg)
		}
	}
}

// Every guard call goes to the configured gateway with its key, and forbids
// the gateway from answering with a fallback model: photos reach only the
// requested model.
func TestPolicyClassifierUsesGatewayKeyWithoutFallbacks(t *testing.T) {
	spec := guardSpec()
	var auth, path string
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth, path = r.Header.Get("Authorization"), r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&body)
		http.Error(w, "no", http.StatusUnauthorized)
	}))
	defer srv.Close()
	pc, err := NewPolicyClassifier(spec, PolicyClassifierOptions{BaseURL: srv.URL + "/v1", APIKey: "sk-virtual"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = pc.Classify(context.Background(), testView(), media.Coverage{Views: 1, Complete: true})
	var ce *CallError
	if !errors.As(err, &ce) || ce.Code != "auth" || ce.Retryable {
		t.Fatalf("rejected key: %v", err)
	}
	if auth != "Bearer sk-virtual" || path != "/v1/chat/completions" {
		t.Errorf("auth %q, path %q", auth, path)
	}
	if body["disable_fallbacks"] != true {
		t.Errorf("disable_fallbacks = %v", body["disable_fallbacks"])
	}
}

// LiteLLM relays the router's Retry-After under its own header name.
func TestSwapWaitReadsGatewayRelayedRetryAfter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("llm_provider-retry-after", "5")
		http.Error(w, "model pool activation did not complete within the request budget; retry", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	pc, err := NewPolicyClassifier(guardSpec(), PolicyClassifierOptions{BaseURL: srv.URL, APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = pc.Classify(context.Background(), testView(), media.Coverage{Views: 1, Complete: true})
	if d, wait := WaitFor(err); !wait || d != 5*time.Second {
		t.Fatalf("wait %v %v (%v), want 5s", d, wait, err)
	}
}
