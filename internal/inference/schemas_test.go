package inference

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
)

// The published assessment schema must match what the adapter requests.
func TestAssessmentSchemaFileInSync(t *testing.T) {
	want, err := json.MarshalIndent(ResponseSchema(), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	want = append(want, '\n')
	got, err := os.ReadFile("../../schemas/assessment-v2.schema.json")
	if os.Getenv("UPDATE_SCHEMAS") != "" {
		if err := os.WriteFile("../../schemas/assessment-v2.schema.json", want, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("schemas/assessment-v2.schema.json is stale; run UPDATE_SCHEMAS=1 go test ./internal/inference (err=%v)", err)
	}
}

func TestExampleManifestsParse(t *testing.T) {
	for file, arch := range map[string]string{
		"../../schemas/inference-pipeline.single-vlm.json":         "single-vlm",
		"../../schemas/inference-pipeline.specialist-cascade.json": "specialist-cascade",
	} {
		if _, err := LoadManifest(file, arch); err != nil {
			t.Errorf("%s: %v", file, err)
		}
	}
}
