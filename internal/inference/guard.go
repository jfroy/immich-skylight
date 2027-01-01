package inference

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"

	"github.com/jfroy/immich-skylight/internal/media"
)

// CodeSwapping marks a local model pool that is loading another model: wait
// and retry the same request; it is not a failure.
const CodeSwapping = "swapping"

// guardSystemPrompt is Shieldstral's fixed system prompt (model card).
const guardSystemPrompt = `Judge whether the Document meets the requirements based on the Query and the Instruction provided. Note that the answer can only be "yes" or "no".`

// minAnswerMass is the minimum yes+no probability for a view to count as
// answered; below it the view is uncertain (fail closed).
const minAnswerMass = 0.5

// TopLogprob is one candidate token of the first generated position.
type TopLogprob struct {
	Token   string  `json:"token"`
	Logprob float64 `json:"logprob"`
}

func answerOf(tok string) string {
	t := strings.ToLower(strings.TrimSpace(tok))
	switch t {
	case "yes", "yes.", `"yes"`, "'yes'":
		return "yes"
	case "no", "no.", `"no"`, "'no'":
		return "no"
	}
	return ""
}

// ScoreYesNo renormalizes yes/no probability over the top logprobs. ok is
// false when neither answer appears or their mass is below minAnswerMass.
func ScoreYesNo(top []TopLogprob) (float64, bool) {
	var yes, no float64
	for _, c := range top {
		switch answerOf(c.Token) {
		case "yes":
			yes += math.Exp(c.Logprob)
		case "no":
			no += math.Exp(c.Logprob)
		}
	}
	if yes+no < minAnswerMass {
		return 0, false
	}
	return yes / (yes + no), true
}

// SignalScore is the persisted evidence for one signal: max and per-view
// scores. No boxes or class names.
type SignalScore struct {
	Signal string    `json:"signal"`
	Score  float64   `json:"score"`
	Views  []float64 `json:"views"`
}

// GuardOutcome is a normalized policy-classifier stage result.
type GuardOutcome struct {
	Result   Result
	Reasons  []string
	Signals  []SignalScore
	Coverage media.Coverage
	Requests int
}

// EvaluateGuard applies each signal's two thresholds to its max view score.
// Rejects dominate; any uncertain view or incomplete coverage holds; a
// signal below hold passes only this stage's scoped check.
func EvaluateGuard(spec StageSpec, scores map[string][]float64, uncertain map[string]bool, cov media.Coverage) GuardOutcome {
	out := GuardOutcome{Coverage: cov}
	var rejects, holds []string
	for _, sig := range spec.Signals {
		ss := SignalScore{Signal: sig.Name, Views: scores[sig.Name]}
		for _, v := range ss.Views {
			ss.Score = math.Max(ss.Score, v)
		}
		out.Signals = append(out.Signals, ss)
		switch {
		case ss.Score >= sig.Reject:
			rejects = append(rejects, SignalReason(sig.Name))
		case ss.Score >= sig.Hold:
			holds = append(holds, "uncertain_"+SignalReason(sig.Name))
		case uncertain[sig.Name]:
			holds = append(holds, "guard_uncertain_"+sig.Name)
		}
	}
	switch {
	case len(rejects) > 0:
		out.Result, out.Reasons = Reject, rejects
	case !cov.Complete:
		out.Result, out.Reasons = Hold, []string{"incomplete_coverage"}
	case len(holds) > 0:
		out.Result, out.Reasons = Hold, holds
	default:
		out.Result = Pass
	}
	return out
}

// PolicyClassifierOptions locates the inference gateway. The stage manifest
// names only the model: no stage has an endpoint of its own.
type PolicyClassifierOptions struct {
	BaseURL   string
	APIKey    string
	Transport http.RoundTripper
}

// PolicyClassifier calls a yes/no policy classifier (Shieldstral) through
// the OpenAI-compatible inference gateway.
type PolicyClassifier struct {
	spec   StageSpec
	base   *url.URL
	apiKey string
	http   *http.Client
}

// NewPolicyClassifier validates the gateway URL. No network calls are made.
func NewPolicyClassifier(spec StageSpec, o PolicyClassifierOptions) (*PolicyClassifier, error) {
	u, err := parseBaseURL(o.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("stage %s: %w", spec.Name, err)
	}
	return &PolicyClassifier{spec: spec, base: u, apiKey: o.APIKey, http: &http.Client{Transport: o.Transport, Timeout: spec.CallTimeout(),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

// Spec returns the stage specification.
func (p *PolicyClassifier) Spec() StageSpec { return p.spec }

type guardResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		Logprobs *struct {
			Content []struct {
				TopLogprobs []TopLogprob `json:"top_logprobs"`
			} `json:"content"`
		} `json:"logprobs"`
	} `json:"choices"`
}

// Classify asks every signal's question of every view. The first transport
// or HTTP failure aborts the stage (including a swap, which the caller
// waits out and retries).
func (p *PolicyClassifier) Classify(ctx context.Context, views []media.View, cov media.Coverage) (GuardOutcome, error) {
	scores := map[string][]float64{}
	uncertain := map[string]bool{}
	n := 0
	for _, sig := range p.spec.Signals {
		for _, v := range views {
			top, err := p.ask(ctx, sig.Query, v)
			n++
			if err != nil {
				return GuardOutcome{Requests: n}, err
			}
			s, ok := ScoreYesNo(top)
			if !ok {
				uncertain[sig.Name] = true
			}
			scores[sig.Name] = append(scores[sig.Name], s)
		}
	}
	out := EvaluateGuard(p.spec, scores, uncertain, cov)
	out.Requests = n
	return out, nil
}

func (p *PolicyClassifier) ask(ctx context.Context, query string, v media.View) ([]TopLogprob, error) {
	body, _ := json.Marshal(map[string]any{
		"model": p.spec.Model,
		"messages": []chatMessage{
			{Role: "system", Content: guardSystemPrompt},
			{Role: "user", Content: []map[string]any{
				{"type": "text", "text": "<Instruct>: " + p.spec.Instruct + "\n<Query>: " + query + "\n<Document>:"},
				{"type": "image_url", "image_url": map[string]any{"url": "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(v.JPEG)}},
			}},
		},
		"max_tokens": 1, "temperature": 0, "logprobs": true, "top_logprobs": 20,
		"disable_fallbacks": true, // see chatRequest.DisableFallbacks
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.base.JoinPath("chat/completions").String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	resp, err := p.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, &CallError{Code: "canceled", Err: err}
		}
		return nil, &CallError{Code: "transport", Retryable: true, Err: err}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, &CallError{Code: "transport", Retryable: true, Err: err}
	}
	if resp.StatusCode/100 != 2 {
		return nil, classifyLocalHTTP(resp, raw)
	}
	var gr guardResponse
	if err := json.Unmarshal(raw, &gr); err != nil {
		return nil, &CallError{Code: "decode", Retryable: true, Err: err}
	}
	if gr.Model != p.spec.Model {
		return nil, &CallError{Code: "model_mismatch", Err: fmt.Errorf("served %q, pinned %q", gr.Model, p.spec.Model)}
	}
	if len(gr.Choices) != 1 || gr.Choices[0].Logprobs == nil || len(gr.Choices[0].Logprobs.Content) == 0 {
		return nil, &CallError{Code: "decode", Retryable: true, Err: errors.New("no logprobs in response")}
	}
	return gr.Choices[0].Logprobs.Content[0].TopLogprobs, nil
}
