package modelcheck

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/dgrieser/nickpit/internal/config"
)

func TestCapabilityCacheRoundTripAndNormalizeBaseURL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "model-capabilities.json")
	capability := config.ModelCapabilities{
		Model:        " test-model ",
		Compatible:   true,
		Response:     true,
		Tools:        true,
		JSONResponse: new(true),
		Reasoning:    config.ReasoningCapabilities{Traces: true, Efforts: []string{"high"}},
	}

	if err := WriteCachedCapability(path, "https://example.invalid/v1/", "fp1", capability, time.Unix(100, 0)); err != nil {
		t.Fatal(err)
	}
	got, ok, err := ReadCachedCapability(path, "https://example.invalid/v1", "test-model", "fp1")
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("expected cached capability")
	}
	if got.Model != "test-model" || !got.Compatible || !got.Response || !got.Tools {
		t.Fatalf("capability = %#v", got)
	}
	if got.JSONResponse == nil || !*got.JSONResponse {
		t.Fatalf("json response = %v, want true", got.JSONResponse)
	}
	if got.Reasoning.Efforts[0] != "high" {
		t.Fatalf("efforts = %#v", got.Reasoning.Efforts)
	}
}

func TestCapabilityCacheReplacesMatchingModelAndBaseURL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "model-capabilities.json")
	first := config.ModelCapabilities{Model: "model", Response: true, Reasoning: config.ReasoningCapabilities{Efforts: []string{"high"}}}
	second := config.ModelCapabilities{Model: "model", Response: true, Reasoning: config.ReasoningCapabilities{Efforts: []string{"low"}}}

	if err := WriteCachedCapability(path, "https://example.invalid/v1", "fp1", first, time.Unix(100, 0)); err != nil {
		t.Fatal(err)
	}
	if err := WriteCachedCapability(path, "https://example.invalid/v1/", "fp1", second, time.Unix(200, 0)); err != nil {
		t.Fatal(err)
	}
	got, ok, err := ReadCachedCapability(path, "https://example.invalid/v1", "model", "fp1")
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("expected cached capability")
	}
	if len(got.Reasoning.Efforts) != 1 || got.Reasoning.Efforts[0] != "low" {
		t.Fatalf("efforts = %#v, want replacement", got.Reasoning.Efforts)
	}
}

func TestCapabilityCacheMissingFile(t *testing.T) {
	_, ok, err := ReadCachedCapability(filepath.Join(t.TempDir(), "missing.json"), "https://example.invalid/v1", "model", "fp1")
	if ok {
		t.Fatal("missing cache should not return capability")
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("error = %v, want os.ErrNotExist", err)
	}
}

func TestCapabilityCacheRecoversAfterMalformedFile(t *testing.T) {
	for _, contents := range []string{
		`{"entries":[`,
		`{"entries":"invalid"}`,
		`{"entries":[{"detected_at":"not a timestamp"}]}`,
		`{"entries":[{"detected_at":123}]}`,
	} {
		path := filepath.Join(t.TempDir(), "model-capabilities.json")
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		const url = "https://example.invalid/v1"
		if _, _, err := ReadCachedCapability(path, url, "model", "fp"); err == nil {
			t.Fatalf("expected read error for %q", contents)
		}
		capability := config.ModelCapabilities{Model: "model", Response: true}
		if err := WriteCachedCapability(path, url, "fp", capability, time.Unix(100, 0)); err != nil {
			t.Errorf("replacing %q: %v", contents, err)
			continue
		}
		got, ok, err := ReadCachedCapability(path, url, "model", "fp")
		if err != nil || !ok || !got.Response {
			t.Fatalf("after replacing %q: got %+v, ok=%t, err=%v", contents, got, ok, err)
		}
	}
}

func TestCapabilityCachePreservesFilesystemErrors(t *testing.T) {
	dir := t.TempDir()
	err := WriteCachedCapability(dir, "https://example.invalid/v1", "fp", config.ModelCapabilities{Model: "model"}, time.Now())
	if _, ok := errors.AsType[*os.PathError](err); !ok {
		t.Fatalf("writing to a directory: got %v, want filesystem error", err)
	}
}

func TestCapabilityCacheConcurrentWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "model-capabilities.json")
	const url = "https://example.invalid/v1"
	models := []string{"primary", "small"}
	var wg sync.WaitGroup
	for _, model := range models {
		wg.Go(func() {
			capability := config.ModelCapabilities{Model: model, Response: true}
			if err := WriteCachedCapability(path, url, "fp", capability, time.Unix(100, 0)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for _, model := range models {
		if _, ok, err := ReadCachedCapability(path, url, model, "fp"); err != nil || !ok {
			t.Errorf("reading %s: ok=%t, err=%v", model, ok, err)
		}
	}
}

func TestCapabilityCacheKeysOnSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "model-capabilities.json")
	url := "https://example.invalid/v1"
	high := config.ModelCapabilities{Model: "model", Response: true, Reasoning: config.ReasoningCapabilities{Efforts: []string{"high"}}}
	low := config.ModelCapabilities{Model: "model", Response: true, Reasoning: config.ReasoningCapabilities{Efforts: []string{"low"}}}

	// Same (base_url, model), different settings fingerprints → two coexisting entries.
	if err := WriteCachedCapability(path, url, "fpA", high, time.Unix(100, 0)); err != nil {
		t.Fatal(err)
	}
	if err := WriteCachedCapability(path, url, "fpB", low, time.Unix(200, 0)); err != nil {
		t.Fatal(err)
	}

	gotA, ok, err := ReadCachedCapability(path, url, "model", "fpA")
	if err != nil || !ok {
		t.Fatalf("fpA read: ok=%v err=%v", ok, err)
	}
	if len(gotA.Reasoning.Efforts) != 1 || gotA.Reasoning.Efforts[0] != "high" {
		t.Fatalf("fpA efforts = %#v, want [high]", gotA.Reasoning.Efforts)
	}
	gotB, ok, err := ReadCachedCapability(path, url, "model", "fpB")
	if err != nil || !ok {
		t.Fatalf("fpB read: ok=%v err=%v", ok, err)
	}
	if len(gotB.Reasoning.Efforts) != 1 || gotB.Reasoning.Efforts[0] != "low" {
		t.Fatalf("fpB efforts = %#v, want [low]", gotB.Reasoning.Efforts)
	}
	// An unseen fingerprint misses even though (base_url, model) match.
	if _, ok, err := ReadCachedCapability(path, url, "model", "fpC"); err != nil || ok {
		t.Fatalf("fpC read: ok=%v err=%v, want miss", ok, err)
	}
}

func TestCapabilityCacheLegacyEntryMissesFingerprint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "model-capabilities.json")
	url := "https://example.invalid/v1"
	cap := config.ModelCapabilities{Model: "model", Response: true, Reasoning: config.ReasoningCapabilities{Efforts: []string{"high"}}}

	// A legacy entry written before settings awareness has an empty fingerprint.
	if err := WriteCachedCapability(path, url, "", cap, time.Unix(100, 0)); err != nil {
		t.Fatal(err)
	}
	// A real (non-empty) fingerprint never matches it → re-probe after upgrade.
	if _, ok, err := ReadCachedCapability(path, url, "model", "fpReal"); err != nil || ok {
		t.Fatalf("legacy read with fingerprint: ok=%v err=%v, want miss", ok, err)
	}
	// The legacy entry is still addressable with the empty fingerprint.
	if _, ok, err := ReadCachedCapability(path, url, "model", ""); err != nil || !ok {
		t.Fatalf("legacy read with empty fingerprint: ok=%v err=%v, want hit", ok, err)
	}
}

func TestFindProfileCapabilityForUsesModelOnly(t *testing.T) {
	profile := config.Profile{
		Model:   "model",
		BaseURL: "https://example.invalid/v1",
		SupportedModels: []config.ModelCapabilities{{
			Model:      "model",
			Compatible: true,
			Reasoning:  config.ReasoningCapabilities{Efforts: []string{"high"}},
		}},
	}
	got, ok := FindProfileCapabilityFor(profile, profile.Model)
	if !ok {
		t.Fatal("expected profile capability")
	}
	if got.Model != "model" {
		t.Fatalf("model = %q", got.Model)
	}
	if _, ok := FindProfileCapabilityFor(profile, "other-model"); ok {
		t.Fatal("unexpected capability for undeclared model")
	}
}

func TestResultFromCapabilityCarriesOptionalErrors(t *testing.T) {
	tests := []struct {
		name      string
		value     *bool
		wantError string
	}{
		{name: "never probed", value: nil, wantError: ""},
		{name: "supported", value: new(true), wantError: ""},
		{name: "unsupported", value: new(false), wantError: "reported unsupported by provider profile/cache"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			capability := config.ModelCapabilities{
				Model:        "m",
				Response:     true,
				JSONResponse: cloneBoolPtr(tc.value),
				JSONSchema:   cloneBoolPtr(tc.value),
			}
			result := ResultFromCapability(capability, false)
			if got := result.ConfiguredJSONOutput().Error; got != tc.wantError {
				t.Fatalf("json output error = %q, want %q", got, tc.wantError)
			}
			if got := result.ConfiguredJSONSchema().Error; got != tc.wantError {
				t.Fatalf("json schema error = %q, want %q", got, tc.wantError)
			}
		})
	}
}

func TestCapabilityRoundTripsToolsJSONSchema(t *testing.T) {
	suppressed := false
	capability := config.ModelCapabilities{
		Model:           "m",
		Response:        true,
		Tools:           true,
		JSONSchema:      new(true),
		JSONResponse:    new(true),
		ToolsJSONSchema: &suppressed,
		Reasoning:       config.ReasoningCapabilities{Efforts: []string{"high"}},
	}
	result := ResultFromCapability(capability, false)
	combined := result.ConfiguredToolsJSONSchema()
	if combined.Skipped || combined.Status != StatusFailed {
		t.Fatalf("combined probe = %+v, want failed from cached capability", combined)
	}
	back := CapabilityFromResult(result)
	if back.ToolsJSONSchema == nil || *back.ToolsJSONSchema {
		t.Fatalf("round-tripped ToolsJSONSchema = %v, want false", back.ToolsJSONSchema)
	}

	capability.ToolsJSONSchema = nil
	result = ResultFromCapability(capability, false)
	if combined := result.ConfiguredToolsJSONSchema(); !combined.Skipped {
		t.Fatalf("combined probe = %+v, want skipped for legacy capability", combined)
	}
	if back := CapabilityFromResult(result); back.ToolsJSONSchema != nil {
		t.Fatalf("round-tripped legacy ToolsJSONSchema = %v, want nil", back.ToolsJSONSchema)
	}
}

func TestCapabilityNeedsReprobe(t *testing.T) {
	legacy := config.ModelCapabilities{Tools: true, JSONSchema: new(true)}
	if !CapabilityNeedsReprobe(legacy) {
		t.Fatal("legacy tools+json_schema capability must re-probe")
	}
	probed := legacy
	probed.ToolsJSONSchema = new(true)
	if CapabilityNeedsReprobe(probed) {
		t.Fatal("probed capability must not re-probe")
	}
	noSchema := config.ModelCapabilities{Tools: true}
	if CapabilityNeedsReprobe(noSchema) {
		t.Fatal("capability without json_schema must not re-probe")
	}
	noTools := config.ModelCapabilities{JSONSchema: new(true)}
	if CapabilityNeedsReprobe(noTools) {
		t.Fatal("capability without tools must not re-probe")
	}
}
