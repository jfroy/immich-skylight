package inference

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jfroy/immich-skylight/internal/media"
)

func validAssessment() map[string]any {
	return map[string]any{
		"schema_version": 2,
		"safety":         map[string]any{"visible_genitals": "absent", "sexual_activity": "absent", "license_plate": "absent", "adequate_detail": true},
		"content_exclusions": map[string]any{"screenshot_or_screen_capture_subject": "absent", "document_subject": "absent",
			"advertisement_subject": "absent", "poster_or_billboard_subject": "absent", "other_commercial_subject": "absent"},
		"quality":      map[string]any{"sharpness": 0.88, "exposure": 0.9, "lighting": 0.86, "unobstructed": 1.0, "composition": 0.8},
		"defects":      map[string]any{"severe_blur": false, "severe_underexposure": false, "severe_overexposure": false, "lens_obstruction": false},
		"engagement":   map[string]any{"smiling": 0.8, "play_activity": 0.95, "interaction": 0.85, "visual_interest": 0.85},
		"reason_codes": []string{"shared_activity", "clear_subjects"},
	}
}

func mustMarshal(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func TestParseAssessmentStrict(t *testing.T) {
	a, err := ParseAssessment(mustMarshal(validAssessment()))
	if err != nil {
		t.Fatalf("valid: %v", err)
	}
	if a.Quality.Sharpness != 0.88 || a.Safety.LicensePlate != Absent {
		t.Fatalf("parsed = %+v", a)
	}
	mutate := func(f func(m map[string]any)) []byte {
		m := validAssessment()
		f(m)
		return mustMarshal(m)
	}
	bad := map[string][]byte{
		"v1 (no content exclusions)": mutate(func(m map[string]any) { m["schema_version"] = 1; delete(m, "content_exclusions") }),
		"version 1":                  mutate(func(m map[string]any) { m["schema_version"] = 1 }),
		"version as string":          mutate(func(m map[string]any) { m["schema_version"] = "2" }),
		"missing safety label":       mutate(func(m map[string]any) { delete(m["safety"].(map[string]any), "license_plate") }),
		"missing boolean":            mutate(func(m map[string]any) { delete(m["defects"].(map[string]any), "severe_blur") }),
		"boolean as string":          mutate(func(m map[string]any) { m["safety"].(map[string]any)["adequate_detail"] = "true" }),
		"unknown label":              mutate(func(m map[string]any) { m["safety"].(map[string]any)["license_plate"] = "maybe" }),
		"out of range":               mutate(func(m map[string]any) { m["quality"].(map[string]any)["sharpness"] = 1.5 }),
		"negative":                   mutate(func(m map[string]any) { m["engagement"].(map[string]any)["smiling"] = -0.1 }),
		"score as string":            mutate(func(m map[string]any) { m["quality"].(map[string]any)["exposure"] = "0.5" }),
		"unexpected field":           mutate(func(m map[string]any) { m["overall_approved"] = true }),
		"unexpected nested field":    mutate(func(m map[string]any) { m["safety"].(map[string]any)["plate_text"] = "ABC123" }),
		"unknown reason code":        mutate(func(m map[string]any) { m["reason_codes"] = []string{"very_cute"} }),
		"null reason codes":          mutate(func(m map[string]any) { m["reason_codes"] = nil }),
		"too many reason codes":      mutate(func(m map[string]any) { m["reason_codes"] = ReasonCodes[:MaxReasonCodes+1] }),
	}
	bad["truncated"] = mustMarshal(validAssessment())[:50]
	bad["trailing"] = append(mustMarshal(validAssessment()), []byte(`{}`)...)
	bad["array"] = []byte(`[]`)
	bad["NaN"] = []byte(strings.Replace(string(mustMarshal(validAssessment())), "0.88", "NaN", 1))
	for name, raw := range bad {
		if _, err := ParseAssessment(raw); !errors.Is(err, ErrInvalidOutput) {
			t.Errorf("%s: err = %v, want ErrInvalidOutput", name, err)
		}
	}
}

func TestEvaluateVLMGates(t *testing.T) {
	base, _ := ParseAssessment(mustMarshal(validAssessment()))
	if r, _, _ := EvaluateVLM(&base); r != Pass {
		t.Fatalf("clean photo = %s", r)
	}
	cases := []struct {
		name string
		mut  func(a *Assessment)
		want Result
		cat  string
	}{
		{"plate present rejects", func(a *Assessment) { a.Safety.LicensePlate = Present }, Reject, CategorySafety},
		{"genitals uncertain holds", func(a *Assessment) { a.Safety.VisibleGenitals = Uncertain }, Hold, CategorySafety},
		{"inadequate detail holds", func(a *Assessment) { a.Safety.AdequateDetail = false }, Hold, CategorySafety},
		{"screenshot rejects as content", func(a *Assessment) { a.ContentExclusions.Screenshot = Present }, Reject, CategoryContent},
		{"document uncertain holds", func(a *Assessment) { a.ContentExclusions.Document = Uncertain }, Hold, CategoryContent},
		{"safety dominates content", func(a *Assessment) {
			a.ContentExclusions.Advertisement = Present
			a.Safety.SexualActivity = Present
		}, Reject, CategorySafety},
		{"safety uncertainty dominates content uncertainty", func(a *Assessment) {
			a.ContentExclusions.Document = Uncertain
			a.Safety.LicensePlate = Uncertain
		}, Hold, CategorySafety},
	}
	for _, c := range cases {
		a := base
		c.mut(&a)
		r, cat, reasons := EvaluateVLM(&a)
		if r != c.want || cat != c.cat || len(reasons) == 0 {
			t.Errorf("%s: %s/%s %v", c.name, r, cat, reasons)
		}
	}
}

func TestFuse(t *testing.T) {
	a, _ := ParseAssessment(mustMarshal(validAssessment()))
	vlmPass := StageOutcome{Stage: "vlm", Role: RoleRequired, Kind: KindVLM, Result: Pass, Assessment: &a}
	req := []string{"nudity", "vlm"}
	det := func(r Result, reasons ...string) StageOutcome {
		return StageOutcome{Stage: "nudity", Role: RoleRequired, Kind: KindPolicyClassifier, Result: r, Category: CategorySafety, Reasons: reasons}
	}
	if f := Fuse([]StageOutcome{det(Pass), vlmPass}, req); f.Result != Pass || f.Assessment == nil {
		t.Errorf("all pass = %+v", f)
	}
	// A required rejection dominates a VLM pass: no majority vote.
	if f := Fuse([]StageOutcome{det(Reject, "visible_genitals"), vlmPass}, req); f.Result != Reject || f.Category != CategorySafety {
		t.Errorf("detector reject = %+v", f)
	}
	if f := Fuse([]StageOutcome{det(Hold, "uncertain_visible_genitals"), vlmPass}, req); f.Result != Hold {
		t.Errorf("detector uncertain = %+v", f)
	}
	if f := Fuse([]StageOutcome{det(Errored), vlmPass}, req); f.Result != Errored {
		t.Errorf("detector error = %+v", f)
	}
	// Missing or skipped required stage never downgrades to VLM-only.
	if f := Fuse([]StageOutcome{vlmPass}, req); f.Result != Hold {
		t.Errorf("missing stage = %+v", f)
	}
	if f := Fuse([]StageOutcome{det(Pass), {Stage: "vlm", Role: RoleRequired, Kind: KindVLM, Skipped: true}}, req); f.Result != Hold {
		t.Errorf("skipped vlm = %+v", f)
	}
	// Shadow stages never grant or deny clearance.
	shadowReject := StageOutcome{Stage: "nsfw", Role: RoleShadow, Kind: KindPolicyClassifier, Result: Reject}
	if f := Fuse([]StageOutcome{det(Pass), vlmPass, shadowReject}, req); f.Result != Pass {
		t.Errorf("shadow reject leaked = %+v", f)
	}
	shadowPass := StageOutcome{Stage: "nudity", Role: RoleShadow, Kind: KindPolicyClassifier, Result: Pass}
	if f := Fuse([]StageOutcome{shadowPass, vlmPass}, req); f.Result != Hold {
		t.Errorf("shadow cannot stand in for a required stage = %+v", f)
	}
}

func TestManifest(t *testing.T) {
	single := `{"version":"v1","architecture":"single-vlm","stages":[{"name":"vlm","kind":"vlm","role":"required"}]}`
	if _, err := ParseManifest([]byte(single), "single-vlm"); err != nil {
		t.Fatalf("single: %v", err)
	}
	if _, err := ParseManifest([]byte(single), "specialist-cascade"); err == nil {
		t.Error("architecture mismatch accepted")
	}
	guard := func(name string, sigs ...string) map[string]any {
		var ss []any
		for _, s := range sigs {
			ss = append(ss, map[string]any{"name": s, "query": "Is " + s + " visible?", "hold": 0.2, "reject": 0.5})
		}
		return map[string]any{"name": name, "kind": "policy_classifier", "role": "required",
			"model":    "shieldstral-003ec7e2",
			"instruct": "Be strict.", "signals": ss, "tile_edge": 1540, "max_views": 16, "timeout": "360s"}
	}
	vlm := map[string]any{"name": "vlm", "kind": "vlm", "role": "required"}
	all := []string{SignalExposedGenitals, SignalSexualActivity, SignalLicensePlate}
	cascade := map[string]any{"version": "v1", "architecture": "specialist-cascade", "stages": []any{guard("guard", all...), vlm}}
	m, err := ParseManifest(mustMarshal(cascade), "specialist-cascade")
	if err != nil {
		t.Fatalf("cascade: %v", err)
	}
	if got := m.Required(); len(got) != 2 {
		t.Errorf("required = %v", got)
	}
	g := m.Classifiers()[0]
	if g.AnalyzerID != PolicyClassifierAnalyzer || g.Revision != "shieldstral-003ec7e2" || g.CallTimeout() != 360*time.Second {
		t.Errorf("derived fields: %+v", g)
	}
	if ph := m.Phases(); len(ph) != 2 || ph[0][0].Name != "guard" || ph[1][0].Kind != KindVLM {
		t.Errorf("phases = %+v", ph)
	}
	if SignalReason(SignalExposedGenitals) != "visible_genitals" || SignalReason(SignalLicensePlate) != "license_plate" {
		t.Error("signal reasons")
	}
	reject := func(name string, stages ...any) {
		t.Helper()
		c := map[string]any{"version": "v1", "architecture": "specialist-cascade", "stages": stages}
		if _, err := ParseManifest(mustMarshal(c), "specialist-cascade"); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	reject("missing plate coverage", guard("guard", SignalExposedGenitals, SignalSexualActivity), vlm)
	bad := guard("guard", all...)
	bad["signals"].([]any)[0].(map[string]any)["hold"] = 0.6
	reject("inverted thresholds", bad, vlm)
	noModel := guard("guard", all...)
	delete(noModel, "model")
	reject("missing model", noModel, vlm)
	unknown := guard("guard", append(all, "nipples")...)
	reject("unknown signal", unknown, vlm)
	dup := guard("guard", append(all, SignalLicensePlate)...)
	reject("duplicate signal", dup, vlm)
	emptyQuery := guard("guard", all...)
	emptyQuery["signals"].([]any)[1].(map[string]any)["query"] = ""
	reject("empty query", emptyQuery, vlm)
	reject("vlm not last", vlm, guard("guard", all...))
	legacy := guard("guard", all...)
	legacy["kind"] = "detector"
	reject("detector kind", legacy, vlm)
	withAnalyzer := guard("guard", all...)
	withAnalyzer["analyzer_id"] = "x"
	reject("analyzer_id is derived", withAnalyzer, vlm)
	withEndpoint := guard("guard", all...)
	withEndpoint["endpoint"] = "http://elsewhere:8080/v1"
	reject("a stage endpoint bypassing the gateway", withEndpoint, vlm)
	// Single-vlm may not carry a required classifier.
	single2 := map[string]any{"version": "v1", "architecture": "single-vlm", "stages": []any{guard("guard", all...), vlm}}
	if _, err := ParseManifest(mustMarshal(single2), "single-vlm"); err == nil {
		t.Error("single-vlm with required classifier accepted")
	}
	if _, err := ParseManifest([]byte(`{"version":"v1","architecture":"single-vlm","stages":[{"name":"vlm","kind":"vlm","role":"shadow"}]}`), "single-vlm"); err == nil {
		t.Error("shadow-only VLM accepted")
	}
}

func TestOpenAIAdapter(t *testing.T) {
	var lastBody map[string]any
	handler := func(content string, finish string, extra map[string]any) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer k" {
				http.Error(w, "no", 401)
				return
			}
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &lastBody)
			msg := map[string]any{"content": content}
			for k, v := range extra {
				msg[k] = v
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "req-1", "model": "m", "choices": []any{map[string]any{"finish_reason": finish, "message": msg}},
				"usage": map[string]any{"prompt_tokens": 1200, "completion_tokens": 300,
					"prompt_tokens_details": map[string]any{"cached_tokens": 100}, "completion_tokens_details": map[string]any{"reasoning_tokens": 50}},
			})
		}
	}
	valid := string(mustMarshal(validAssessment()))
	srv := httptest.NewServer(handler(valid, "stop", nil))
	defer srv.Close()
	c, err := NewOpenAI(OpenAIOptions{BaseURL: srv.URL + "/v1", APIKey: "k", Model: "m", Revision: "r1"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.Assess(context.Background(), testView(), 800)
	if err != nil || res.Assessment == nil {
		t.Fatalf("assess: %+v %v", res, err)
	}
	if res.RequestID != "req-1" {
		t.Errorf("request id = %q", res.RequestID)
	}
	// Request shape: strict schema, no tools, bounded output, no metadata.
	rf := lastBody["response_format"].(map[string]any)
	if rf["type"] != "json_schema" || rf["json_schema"].(map[string]any)["strict"] != true {
		t.Errorf("response_format = %v", rf)
	}
	if _, ok := lastBody["tools"]; ok {
		t.Error("tools must not be sent")
	}
	if lastBody["max_completion_tokens"].(float64) != 800 {
		t.Errorf("max tokens = %v", lastBody["max_completion_tokens"])
	}

	for name, h := range map[string]http.HandlerFunc{
		"truncated": handler(valid[:40], "length", nil),
		"invalid":   handler(`{"schema_version":2}`, "stop", nil),
	} {
		s := httptest.NewServer(h)
		c, _ := NewOpenAI(OpenAIOptions{BaseURL: s.URL, APIKey: "k", Model: "m", Revision: "r"})
		res, err := c.Assess(context.Background(), testView(), 800)
		if err != nil || res.Invalid == nil || res.Assessment != nil {
			t.Errorf("%s: invalid output must never be an approval: %+v %v", name, res, err)
		}
		s.Close()
	}
	s := httptest.NewServer(handler("", "stop", map[string]any{"refusal": "I can't help with that"}))
	c2, _ := NewOpenAI(OpenAIOptions{BaseURL: s.URL, APIKey: "k", Model: "m", Revision: "r"})
	if res, err := c2.Assess(context.Background(), testView(), 800); err != nil || !res.Refused {
		t.Errorf("refusal = %+v %v", res, err)
	}
	s.Close()

	status := func(code int, hdr map[string]string) *CallError {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for k, v := range hdr {
				w.Header().Set(k, v)
			}
			if code == http.StatusFound {
				w.Header().Set("Location", "https://evil.example/steal")
			}
			w.WriteHeader(code)
		}))
		defer s.Close()
		c, _ := NewOpenAI(OpenAIOptions{BaseURL: s.URL, APIKey: "k", Model: "m", Revision: "r"})
		_, err := c.Assess(context.Background(), testView(), 800)
		var ce *CallError
		if !errors.As(err, &ce) {
			t.Fatalf("HTTP %d: %v", code, err)
		}
		return ce
	}
	if ce := status(429, map[string]string{"Retry-After": "7"}); !ce.Retryable || ce.Code != "rate_limited" || ce.RetryAfter.Seconds() != 7 {
		t.Errorf("429 = %+v", ce)
	}
	if ce := status(503, nil); !ce.Retryable || ce.Code != "http_5xx" {
		t.Errorf("503 = %+v", ce)
	}
	if ce := status(401, nil); ce.Retryable || ce.Code != "auth" {
		t.Errorf("401 = %+v", ce)
	}
	if ce := status(http.StatusFound, nil); ce.Retryable || ce.Code != "config" {
		t.Errorf("redirects must be refused: %+v", ce)
	}
}

func TestOpenAITransportAmbiguity(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, _ := w.(http.Hijacker)
		conn, _, _ := hj.Hijack()
		conn.Close()
	}))
	defer s.Close()
	c, _ := NewOpenAI(OpenAIOptions{BaseURL: s.URL, APIKey: "k", Model: "m", Revision: "r"})
	_, err := c.Assess(context.Background(), testView(), 800)
	var ce *CallError
	if !errors.As(err, &ce) || ce.Code != "transport" || !ce.Retryable {
		t.Errorf("transport failure must be a retryable transport error: %v", err)
	}
	_ = fmt.Sprint(ce)
}

// testView is one small sanitized whole-image view.
func testView() []media.View {
	var b bytes.Buffer
	_ = jpeg.Encode(&b, image.NewRGBA(image.Rect(0, 0, 8, 8)), nil)
	return []media.View{{Kind: "whole", W: 8, H: 8, Scale: 1, JPEG: b.Bytes()}}
}

func TestOpenAILocalMode(t *testing.T) {
	var body map[string]any
	var swap atomic.Bool
	swap.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if swap.CompareAndSwap(true, false) {
			http.Error(w, "loading", http.StatusServiceUnavailable)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sk-virtual" {
			t.Errorf("Authorization = %q", got)
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "x", "model": "qwen3.5-9b-c2022362",
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"content": string(mustMarshal(validAssessment()))}}},
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 5}})
	}))
	defer srv.Close()
	c, err := NewOpenAI(OpenAIOptions{BaseURL: srv.URL + "/v1", APIKey: "sk-virtual", Model: "qwen3.5-9b-c2022362", Revision: "c202236235762e1c871ad0ccb60c8ee5ba337b9a", Local: true})
	if err != nil {
		t.Fatal(err)
	}
	if c.AnalyzerID() != "vllm" {
		t.Errorf("analyzer %q", c.AnalyzerID())
	}
	_, err = c.Assess(context.Background(), testView(), 800)
	var ce *CallError
	if !errors.As(err, &ce) || ce.Code != CodeSwapping {
		t.Fatalf("first call should be a swap: %v", err)
	}
	res, err := c.Assess(context.Background(), testView(), 800)
	if err != nil || res.Assessment == nil {
		t.Fatalf("assess: %+v %v", res, err)
	}
	kw, _ := body["chat_template_kwargs"].(map[string]any)
	if kw["enable_thinking"] != false {
		t.Errorf("chat_template_kwargs = %v", body["chat_template_kwargs"])
	}
	if body["disable_fallbacks"] != true {
		t.Errorf("disable_fallbacks = %v", body["disable_fallbacks"])
	}
	img := body["messages"].([]any)[1].(map[string]any)["content"].([]any)[1].(map[string]any)["image_url"].(map[string]any)
	if _, ok := img["detail"]; ok {
		t.Error("detail must not be sent to vLLM")
	}
}

func TestOpenAIRejectsDifferentServedModel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"model": "unexpected-model",
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"content": string(mustMarshal(validAssessment()))}}}})
	}))
	defer srv.Close()
	for _, local := range []bool{false, true} {
		c, err := NewOpenAI(OpenAIOptions{BaseURL: srv.URL, Model: "pinned-model", Revision: "r1", Local: local})
		if err != nil {
			t.Fatal(err)
		}
		res, err := c.Assess(context.Background(), testView(), 800)
		var ce *CallError
		if !errors.As(err, &ce) || ce.Code != "model_mismatch" || res.Assessment != nil {
			t.Fatalf("local=%v: mismatched model approved: %+v %v", local, res, err)
		}
	}
}
