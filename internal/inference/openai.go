package inference

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jfroy/immich-skylight/internal/media"
)

// CallError is a failed analyzer call.
type CallError struct {
	Code       string // transport|timeout|http_4xx|http_5xx|rate_limited|auth|config|decode
	Status     int
	Retryable  bool
	RetryAfter time.Duration
	Err        error
}

func (e *CallError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("inference call failed (%s, HTTP %d): %v", e.Code, e.Status, e.Err)
	}
	return fmt.Sprintf("inference call failed (%s): %v", e.Code, e.Err)
}

func (e *CallError) Unwrap() error { return e.Err }

// VLMResult is one VLM attempt's outcome.
type VLMResult struct {
	// Assessment is set when output validated.
	Assessment *Assessment
	// Invalid is set when the provider answered but output failed strict
	// validation (retriable, never a content decision).
	Invalid error
	// Refused is true when the model refused; refusals are held, never
	// retried against other providers.
	Refused bool
	// RequestID and Model are provider-reported.
	RequestID string
	Model     string
}

// VLM is a vision-language analyzer.
type VLM interface {
	AnalyzerID() string
	Model() string
	Revision() string
	Assess(ctx context.Context, views []media.View, maxOutputTokens int) (VLMResult, error)
}

// OpenAIOptions configures an OpenAI-compatible chat-completions adapter.
type OpenAIOptions struct {
	BaseURL   string
	APIKey    string
	Model     string
	Revision  string
	Timeout   time.Duration
	Transport http.RoundTripper
	// MaxResponseBytes bounds the response body (default 1 MiB).
	MaxResponseBytes int64
	// Local selects a self-hosted vLLM endpoint behind a model-pool router:
	// thinking is disabled, OpenAI-only fields are omitted, a 503 is a swap.
	Local bool
}

// OpenAI is the first VLM adapter: vision chat completions with inline
// image bytes and strict JSON-schema output. It makes exactly one attempt;
// retries are separate, separately reserved attempts owned by the caller.
type OpenAI struct {
	o    OpenAIOptions
	base *url.URL
	http *http.Client
}

// NewOpenAI validates options. No network calls are made.
func NewOpenAI(o OpenAIOptions) (*OpenAI, error) {
	u, err := url.Parse(strings.TrimRight(o.BaseURL, "/"))
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("inference: invalid base URL %q", o.BaseURL)
	}
	if o.Model == "" || o.Revision == "" {
		return nil, errors.New("inference: model and revision are required")
	}
	if o.MaxResponseBytes == 0 {
		o.MaxResponseBytes = 1 << 20
	}
	if o.Timeout == 0 {
		o.Timeout = 90 * time.Second
	}
	hc := &http.Client{
		Transport: o.Transport,
		Timeout:   o.Timeout,
		// Credentials never cross redirects: refuse them all.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return &OpenAI{o: o, base: u, http: hc}, nil
}

// AnalyzerID names the analyzer in stage evidence.
func (c *OpenAI) AnalyzerID() string {
	if c.o.Local {
		return "vllm"
	}
	return "openai-compatible"
}

// Model returns the configured model.
func (c *OpenAI) Model() string { return c.o.Model }

// Revision returns the operator-managed model revision (cache namespace).
func (c *OpenAI) Revision() string { return c.o.Revision }

type chatRequest struct {
	Model          string        `json:"model"`
	Messages       []chatMessage `json:"messages"`
	ResponseFormat any           `json:"response_format"`
	MaxTokens      int           `json:"max_completion_tokens"`
	Temperature    float64       `json:"temperature"`
	N              int           `json:"n"`
	// ChatTemplateKwargs is a vLLM extension (e.g. disabling thinking).
	ChatTemplateKwargs map[string]any `json:"chat_template_kwargs,omitempty"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

type chatResponse struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Message      struct {
			Content *string `json:"content"`
			Refusal *string `json:"refusal"`
		} `json:"message"`
	} `json:"choices"`
}

// Assess sends the views (whole image first, then tiles) and validates the
// structured result. No names, IDs, filenames, EXIF or GPS are sent: only
// sanitized pixels and the fixed prompt/schema.
func (c *OpenAI) Assess(ctx context.Context, views []media.View, maxOutputTokens int) (VLMResult, error) {
	content := []map[string]any{{"type": "text", "text": fmt.Sprintf("Assess this photo. %d view(s) follow.", len(views))}}
	for _, v := range views {
		img := map[string]any{"url": "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(v.JPEG)}
		if !c.o.Local {
			img["detail"] = "high"
		}
		content = append(content, map[string]any{"type": "image_url", "image_url": img})
	}
	req := chatRequest{
		Model: c.o.Model,
		Messages: []chatMessage{
			{Role: "system", Content: SystemPrompt},
			{Role: "user", Content: content},
		},
		ResponseFormat: map[string]any{"type": "json_schema", "json_schema": map[string]any{
			"name": "photo_assessment_v2", "strict": true, "schema": ResponseSchema(),
		}},
		MaxTokens: maxOutputTokens, Temperature: 0, N: 1,
	}
	if c.o.Local {
		req.ChatTemplateKwargs = map[string]any{"enable_thinking": false}
	}
	body, err := json.Marshal(req)
	if err != nil {
		return VLMResult{}, err
	}
	u := c.base.JoinPath("chat/completions")
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return VLMResult{}, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Accept", "application/json")
	if c.o.APIKey != "" {
		hreq.Header.Set("Authorization", "Bearer "+c.o.APIKey)
	}
	resp, err := c.http.Do(hreq)
	if err != nil {
		code := "transport"
		if errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "Client.Timeout") {
			code = "timeout"
		}
		if ctx.Err() != nil && errors.Is(ctx.Err(), context.Canceled) {
			return VLMResult{}, &CallError{Code: "canceled", Err: err}
		}
		return VLMResult{}, &CallError{Code: code, Retryable: true, Err: err}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, c.o.MaxResponseBytes+1))
	if err != nil {
		return VLMResult{}, &CallError{Code: "transport", Retryable: true, Err: err}
	}
	if int64(len(raw)) > c.o.MaxResponseBytes {
		return VLMResult{}, &CallError{Code: "decode", Retryable: true, Err: errors.New("response exceeds size limit")}
	}
	if resp.StatusCode/100 != 2 {
		if c.o.Local {
			return VLMResult{}, classifyLocalHTTP(resp, raw)
		}
		return VLMResult{}, classifyHTTP(resp, raw)
	}
	var cr chatResponse
	if err := json.Unmarshal(raw, &cr); err != nil {
		return VLMResult{}, &CallError{Code: "decode", Retryable: true, Err: err}
	}
	res := VLMResult{RequestID: cr.ID, Model: cr.Model}
	if cr.Model != c.o.Model {
		return res, &CallError{Code: "model_mismatch", Err: fmt.Errorf("served %q, pinned %q", cr.Model, c.o.Model)}
	}
	if len(cr.Choices) != 1 {
		res.Invalid = fmt.Errorf("%w: expected one choice, got %d", ErrInvalidOutput, len(cr.Choices))
		return res, nil
	}
	ch := cr.Choices[0]
	if ch.Message.Refusal != nil && *ch.Message.Refusal != "" || ch.FinishReason == "content_filter" {
		res.Refused = true
		return res, nil
	}
	if ch.FinishReason != "stop" {
		res.Invalid = fmt.Errorf("%w: finish_reason %q (truncated or incomplete)", ErrInvalidOutput, ch.FinishReason)
		return res, nil
	}
	if ch.Message.Content == nil {
		res.Invalid = fmt.Errorf("%w: empty content", ErrInvalidOutput)
		return res, nil
	}
	a, err := ParseAssessment([]byte(*ch.Message.Content))
	if err != nil {
		res.Invalid = err
		return res, nil
	}
	res.Assessment = &a
	return res, nil
}

func classifyHTTP(resp *http.Response, body []byte) *CallError {
	msg := strings.TrimSpace(string(body))
	if len(msg) > 300 {
		msg = msg[:300]
	}
	e := &CallError{Status: resp.StatusCode, Err: errors.New(msg)}
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		e.Code, e.Retryable = "rate_limited", true
		e.RetryAfter = retryAfter(resp.Header, 0)
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		e.Code = "auth" // configuration: do not retry endlessly
	case resp.StatusCode == http.StatusRequestTimeout:
		e.Code, e.Retryable = "timeout", true
	case resp.StatusCode >= 500:
		e.Code, e.Retryable = "http_5xx", true
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		e.Code = "config" // redirect refused
	default:
		e.Code = "http_4xx"
	}
	return e
}

// CheckModel verifies (free of charge) that the endpoint lists the model.
// Endpoints without GET /models return nil: capability is then proven only
// by a real calibration.
func (c *OpenAI) CheckModel(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base.JoinPath("models").String(), nil)
	if err != nil {
		return err
	}
	if c.o.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.o.APIKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		return nil
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("listing models: HTTP %d", resp.StatusCode)
	}
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out); err != nil {
		return fmt.Errorf("listing models: %w", err)
	}
	for _, m := range out.Data {
		if m.ID == c.o.Model {
			return nil
		}
	}
	return fmt.Errorf("model %q is not offered by %s", c.o.Model, c.base.Host)
}

func retryAfter(h http.Header, def time.Duration) time.Duration {
	if s, err := strconv.Atoi(h.Get("Retry-After")); err == nil && s > 0 {
		return min(time.Duration(s)*time.Second, time.Hour)
	}
	return def
}

// classifyLocalHTTP is classifyHTTP for self-hosted backends behind a model
// pool router, whose 503 means "loading a model": a wait, not a failure.
func classifyLocalHTTP(resp *http.Response, body []byte) *CallError {
	if resp.StatusCode == http.StatusServiceUnavailable && routerMisconfigured(body) {
		msg := strings.TrimSpace(string(body))
		if len(msg) > 300 {
			msg = msg[:300]
		}
		// The router refused to route the request: waiting cannot help.
		return &CallError{Code: "config", Status: resp.StatusCode, Err: errors.New("router: " + msg)}
	}
	if resp.StatusCode == http.StatusServiceUnavailable {
		return &CallError{Code: CodeSwapping, Status: resp.StatusCode, Retryable: true,
			RetryAfter: retryAfter(resp.Header, 30*time.Second), Err: errors.New("model pool swapping")}
	}
	return classifyHTTP(resp, body)
}

// routerMisconfigured recognizes a model-pool router's refusals that no
// amount of waiting fixes: no rule routes the requested model, or a
// fail-closed policy denies the route.
func routerMisconfigured(body []byte) bool {
	b := strings.ToLower(string(body))
	return strings.Contains(b, "no rule matched") || strings.Contains(b, "fail-closed")
}

// WaitFor reports whether err asks the caller to wait and retry the same
// request: a model pool swapping (503) or gateway throttling (429).
func WaitFor(err error) (time.Duration, bool) {
	var ce *CallError
	if !errors.As(err, &ce) || (ce.Code != CodeSwapping && ce.Code != "rate_limited") {
		return 0, false
	}
	if ce.RetryAfter > 0 {
		return ce.RetryAfter, true
	}
	return 30 * time.Second, true
}
