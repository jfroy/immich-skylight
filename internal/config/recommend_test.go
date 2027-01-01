package config

import (
	"strings"
	"testing"
	"time"
)

const (
	person1 = "0b2a4c3d-1111-4aaa-8bbb-000000000001"
	person2 = "0b2a4c3d-1111-4aaa-8bbb-000000000002"
	readTok = "read-token-0123456789abcdef"
	opTok   = "operator-token-0123456789abcdef"
)

func base(t *testing.T) {
	t.Helper()
	for k, v := range map[string]string{
		"IMMICH_URL": "https://photos.example", "IMMICH_API_KEY": "k", "SKYLIGHT_EMAIL": "e", "SKYLIGHT_PASSWORD": "p",
	} {
		t.Setenv(k, v)
	}
}

func exclusive(t *testing.T) {
	t.Helper()
	base(t)
	for k, v := range map[string]string{
		"RECOMMEND_ENABLED": "true", "IMMICH_FAVORITES": "false", "IMMICH_TAGS": "Skylight/Publish",
		"IMMICH_FRAME_TAG_TEMPLATE": "", "INCLUDE_VIDEOS": "false", "REMOVE_UNSELECTED": "true",
		"RECOMMEND_PERSON_IDS": person1 + "," + strings.ToUpper(person2),
		"CONTROL_READ_TOKEN":   readTok, "CONTROL_WRITE_TOKEN": opTok,
	} {
		t.Setenv(k, v)
	}
}

func TestRecommendDisabledKeepsLegacyDefaults(t *testing.T) {
	base(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Recommend != nil || !c.Favorites || c.FrameTagTemplate == "" {
		t.Fatalf("legacy defaults changed: %+v", c)
	}
}

func TestRecommendExclusiveDefaults(t *testing.T) {
	exclusive(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	r := c.Recommend
	if r == nil || r.Publication != PublicationReview || r.TargetCount != 200 || r.RotationFraction != 0.25 ||
		r.SyncPolicy != SyncExclusive || r.TagMode != TagModeCreate || r.Inference.Enabled() {
		t.Fatalf("defaults: %+v", r)
	}
	if r.PersonIDs[1] != person2 {
		t.Errorf("person IDs not normalized: %v", r.PersonIDs)
	}
}

func expectErr(t *testing.T, env map[string]string, want string) {
	t.Helper()
	for k, v := range env {
		t.Setenv(k, v)
	}
	_, err := Load()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("env %v: err = %v, want containing %q", env, err, want)
	}
}

func TestRecommendValidation(t *testing.T) {
	cases := []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{"RECOMMEND_PERSON_IDS": ""}, "RECOMMEND_PERSON_IDS is required"},
		{map[string]string{"RECOMMEND_PERSON_IDS": "alice"}, "is not a UUID"},
		{map[string]string{"RECOMMEND_PERSON_IDS": person1 + "," + person1}, "listed twice"},
		{map[string]string{"IMMICH_FAVORITES": "true"}, "IMMICH_FAVORITES=false"},
		{map[string]string{"IMMICH_TAGS": "Skylight/Publish,Family"}, "only the publish tag"},
		{map[string]string{"IMMICH_FRAME_TAG_TEMPLATE": "Skylight/{{ .Name }}"}, "IMMICH_FRAME_TAG_TEMPLATE"},
		{map[string]string{"REMOVE_UNSELECTED": "false"}, "REMOVE_UNSELECTED=true"},
		{map[string]string{"INCLUDE_VIDEOS": "true"}, "INCLUDE_VIDEOS=false"},
		{map[string]string{"RECOMMEND_SYNC_POLICY": "additive", "IMMICH_TAGS": "Skylight"}, "would select the candidate tag"},
		{map[string]string{"RECOMMEND_SYNC_POLICY": "additive", "IMMICH_TAGS": "Candidates,Skylight/Publish"}, "would select the candidate tag"},
		{map[string]string{"RECOMMEND_CANDIDATE_TAG": "Skylight/Publish/All"}, "must not be nested"},
		{map[string]string{"RECOMMEND_PUBLISH_TAG": "skylight/candidates", "IMMICH_TAGS": "skylight/candidates"}, "must differ"},
		{map[string]string{"RECOMMEND_ROTATION_FRACTION": "0"}, "RECOMMEND_ROTATION_FRACTION"},
		{map[string]string{"RECOMMEND_ROTATION_FRACTION": "1.5"}, "RECOMMEND_ROTATION_FRACTION"},
		{map[string]string{"RECOMMEND_MIN_QUALITY": "NaN"}, "RECOMMEND_MIN_QUALITY"},
		{map[string]string{"RECOMMEND_TARGET_COUNT": "0"}, "RECOMMEND_TARGET_COUNT"},
		{map[string]string{"RECOMMEND_ENABLED": "yes please"}, "RECOMMEND_ENABLED must be a boolean"},
		{map[string]string{"CONTROL_WRITE_TOKEN": readTok}, "must differ"},
		{map[string]string{"CONTROL_READ_TOKEN": "short"}, "at least 24"},
		{map[string]string{"WEBHOOK_SECRET": opTok}, "WEBHOOK_SECRET must differ"},
		{map[string]string{"CONTROL_HTTP_ADDR": ":8080"}, "must differ from HTTP_ADDR"},
		{map[string]string{"INFERENCE_CLOUD_ESCALATION": "true"}, "not supported"},
		{map[string]string{"INFERENCE_ARCHITECTURE": "single-vlm"}, "requires INFERENCE_PROVIDER"},
	}
	for _, c := range cases {
		t.Run(c.want, func(t *testing.T) {
			exclusive(t)
			expectErr(t, c.env, c.want)
		})
	}
}

func remote(t *testing.T) {
	exclusive(t)
	for k, v := range map[string]string{
		"INFERENCE_PROVIDER": "openai-compatible", "INFERENCE_BASE_URL": "https://api.example/v1", "INFERENCE_API_KEY": "sk",
		"INFERENCE_MODEL": "gpt-4.1-mini-2025-04-14", "INFERENCE_MODEL_REVISION": "2025-04-14",
		"INFERENCE_PIPELINE_FILE": "/config/pipeline.json",
	} {
		t.Setenv(k, v)
	}
}

func TestInferenceRemote(t *testing.T) {
	remote(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	i := c.Recommend.Inference
	if i.Architecture != ArchitectureSingleVLM || i.Provider != ProviderOpenAICompatible || i.Concurrency != 2 {
		t.Fatalf("inference: %+v", i)
	}
	cases := []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{"INFERENCE_MODEL_REVISION": ""}, "not a revision"},
		{map[string]string{"INFERENCE_BASE_URL": "http://gpu.lan:8000/v1"}, "must use https"},
		{map[string]string{"INFERENCE_VLM_MAX_EDGE": "4000"}, "must not exceed RECOMMEND_UPLOAD_MAX_EDGE"},
	}
	for _, c := range cases {
		t.Run(c.want, func(t *testing.T) {
			remote(t)
			expectErr(t, c.env, c.want)
		})
	}
	remote(t)
	t.Setenv("INFERENCE_BASE_URL", "http://gpu.lan:8000/v1")
	t.Setenv("INFERENCE_ALLOW_INSECURE_HTTP", "true")
	if _, err := Load(); err != nil {
		t.Errorf("trusted local HTTP opt-in rejected: %v", err)
	}
}

func TestSelectorReaches(t *testing.T) {
	for _, c := range []struct {
		entry, path string
		want        bool
	}{
		{"Skylight/Candidates", "Skylight/Candidates", true},
		{"skylight", "Skylight/Candidates", true},
		{"Candidates", "Skylight/Candidates", true},
		{"Skylight/Publish", "Skylight/Candidates", false},
		{"Sky", "Skylight/Candidates", false},
		{"Skylight/Cand", "Skylight/Candidates", false},
	} {
		if got := SelectorReaches(c.entry, c.path); got != c.want {
			t.Errorf("SelectorReaches(%q, %q) = %v", c.entry, c.path, got)
		}
	}
}

func local(t *testing.T) {
	remote(t)
	for k, v := range map[string]string{
		"INFERENCE_PROVIDER": "vllm", "INFERENCE_BASE_URL": "http://litellm.litellm.svc.cluster.local:4000/v1", "INFERENCE_ALLOW_INSECURE_HTTP": "true",
		"INFERENCE_API_KEY": "sk", "INFERENCE_MODEL": "qwen3.5-9b-c2022362", "INFERENCE_MODEL_REVISION": "c202236235762e1c871ad0ccb60c8ee5ba337b9a",
		"INFERENCE_ARCHITECTURE": "specialist-cascade", "INFERENCE_TIMEOUT": "420s",
		"INFERENCE_ANALYSIS_WINDOW": "12:00-13:00Z,15:00-16:00Z",
	} {
		t.Setenv(k, v)
	}
}

func TestInferenceLocal(t *testing.T) {
	local(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	i := c.Recommend.Inference
	if !i.Local() || i.BatchSize != 64 || i.BatchDelay != time.Hour || i.BatchTimeout != time.Hour || i.SwapWait != 10*time.Minute || len(i.AnalysisWindow) != 2 {
		t.Fatalf("local: %+v", i)
	}
	for _, c := range []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{"INFERENCE_API_KEY": ""}, "INFERENCE_API_KEY is required"},
		{map[string]string{"INFERENCE_TIMEOUT": "90s"}, "INFERENCE_TIMEOUT must be at least 6m0s"},
		{map[string]string{"INFERENCE_ANALYSIS_WINDOW": "12-13"}, "INFERENCE_ANALYSIS_WINDOW"},
		{map[string]string{"INFERENCE_BATCH_SIZE": "0"}, "INFERENCE_BATCH_SIZE"},
		{map[string]string{"INFERENCE_SWAP_WAIT": "30m", "INFERENCE_BATCH_TIMEOUT": "20m"}, "INFERENCE_SWAP_WAIT must be shorter than INFERENCE_BATCH_TIMEOUT"},
	} {
		t.Run(c.want, func(t *testing.T) {
			local(t)
			expectErr(t, c.env, c.want)
		})
	}
}
