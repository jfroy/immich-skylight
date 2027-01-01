package recommend

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/jfroy/immich-skylight/internal/inference"
)

// EvalLabel is a private, rights-reviewed expected outcome for one asset.
type EvalLabel struct {
	AssetID  string            `json:"asset_id"`
	Expected map[string]string `json:"expected"` // category -> present|absent
	Eligible *bool             `json:"eligible,omitempty"`
}

func loadEvalLabels(path string) (map[string]EvalLabel, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f struct {
		Version string      `json:"version"`
		Items   []EvalLabel `json:"items"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("labels file: %w", err)
	}
	out := map[string]EvalLabel{}
	for _, it := range f.Items {
		out[it.AssetID] = it
	}
	return out, nil
}

type evalRow struct {
	Label  EvalLabel
	Stages []inference.StageOutcome
}

// EvalCategory counts one category's outcomes for a profile.
type EvalCategory struct {
	Positives       int `json:"positives"`
	Negatives       int `json:"negatives"`
	Misses          int `json:"misses"`           // expected present, profile passed
	FalseExclusions int `json:"false_exclusions"` // expected absent, profile rejected
	Holds           int `json:"holds"`
}

// EvalProfile summarizes one architecture profile.
type EvalProfile struct {
	Profile    string                   `json:"profile"`
	Eligible   int                      `json:"eligible"`
	Rejected   int                      `json:"rejected"`
	Held       int                      `json:"held"`
	Errors     int                      `json:"errors"`
	Categories map[string]*EvalCategory `json:"categories"`
}

// EvalReport compares single-VLM and cascade decisions on the same
// labeled cases. Small samples establish nothing by themselves: the report
// states its size and never claims calibrated accuracy.
type EvalReport struct {
	Samples  int           `json:"samples"`
	Profiles []EvalProfile `json:"profiles"`
	Notes    []string      `json:"notes"`
}

func buildEvalReport(rows []evalRow, required []string, vlmStage string) EvalReport {
	rep := EvalReport{Samples: len(rows), Notes: []string{
		"Shadow and screening stages ran on every case (parallel evaluation mode); decisions were not recorded.",
		"Errors across models may be correlated; do not multiply miss rates. Promote thresholds only after reviewing per-category misses with sufficient sample sizes.",
	}}
	profiles := []struct {
		name     string
		required []string
	}{{"single-vlm", []string{vlmStage}}, {"configured", required}}
	for _, pr := range profiles {
		ep := EvalProfile{Profile: pr.name, Categories: map[string]*EvalCategory{}}
		for _, r := range rows {
			fused := inference.Fuse(r.Stages, pr.required)
			switch fused.Result {
			case inference.Pass:
				ep.Eligible++
			case inference.Reject:
				ep.Rejected++
			case inference.Hold:
				ep.Held++
			default:
				ep.Errors++
			}
			for cat, want := range r.Label.Expected {
				c := ep.Categories[cat]
				if c == nil {
					c = &EvalCategory{}
					ep.Categories[cat] = c
				}
				flagged := false
				for _, reason := range fused.Reasons {
					if reason == cat || reason == "uncertain_"+cat {
						flagged = true
					}
				}
				switch want {
				case "present":
					c.Positives++
					if fused.Result == inference.Pass {
						c.Misses++
					}
				case "absent":
					c.Negatives++
					if fused.Result == inference.Reject && flagged {
						c.FalseExclusions++
					}
				}
				if fused.Result == inference.Hold && flagged {
					c.Holds++
				}
			}
		}
		rep.Profiles = append(rep.Profiles, ep)
	}
	return rep
}
