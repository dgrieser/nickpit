package workflow

import "testing"

func TestUpdateSpecIsBuiltInOnly(t *testing.T) {
	spec := UpdateSpec()
	if spec.Name != "Review update" || len(spec.Steps) != 3 {
		t.Fatalf("unexpected update spec: %+v", spec)
	}
	for i, kind := range []string{"update", StepVerdict, StepSummarize} {
		if spec.Steps[i].Type != kind {
			t.Fatalf("stage %d: got %s, want %s", i, spec.Steps[i].Type, kind)
		}
	}
	// The built-in workflows name no model: every stage runs on the profile's.
	for i, step := range spec.Steps {
		if step.Config != nil && step.Config.Model != nil {
			t.Fatalf("stage %d names model %q", i, *step.Config.Model)
		}
	}
	if err := spec.Validate(); err == nil {
		t.Fatal("update workflow must not be accepted as a public review spec")
	}
	spec.Steps[2].Type = "changed"
	if UpdateSpec().Steps[2].Type != StepSummarize {
		t.Fatal("caller mutation changed the built-in workflow")
	}
}
