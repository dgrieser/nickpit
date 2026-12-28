package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestBuiltInProfilesNameABuiltInProvider(t *testing.T) {
	cfg := DefaultConfig()
	for _, entry := range defaultProfiles {
		provider, ok := cfg.Providers[entry.profile.Provider]
		if !ok {
			t.Fatalf("profile %q names provider %q, which is not built in", entry.name, entry.profile.Provider)
		}
		profile := cfg.Profiles[entry.name]
		if profile.BaseURL != provider.BaseURL || profile.BaseURL == "" {
			t.Fatalf("profile %q base url = %q, want its provider's %q", entry.name, profile.BaseURL, provider.BaseURL)
		}
		if profile.APIKey != provider.APIKey {
			t.Fatalf("profile %q api key = %q, want its provider's %q", entry.name, profile.APIKey, provider.APIKey)
		}
		if len(profile.SupportedModels) != len(provider.Models) {
			t.Fatalf("profile %q knows %d models, its provider %d", entry.name, len(profile.SupportedModels), len(provider.Models))
		}
	}
}

func TestLoadConfigRequiresProvider(t *testing.T) {
	t.Setenv("NICKPIT_BASE_URL", "http://localhost:10000/v1")
	path := writeConfig(t, `
profiles:
  custom:
    model: some-model
`)
	_, profile, err := Load(path, Overrides{Profile: "custom"})
	if !errors.Is(err, ErrNoProvider) {
		t.Fatalf("error = %v, want ErrNoProvider", err)
	}
	if !IsMissingLLMEndpoint(err) {
		t.Fatal("a missing provider must leave the profile usable for commands without an LLM")
	}
	if !strings.Contains(err.Error(), `"custom"`) {
		t.Fatalf("error = %v, want it to name the profile", err)
	}
	if profile.Model != "some-model" || profile.DiffFormat == "" {
		t.Fatalf("profile = %+v, want it normalized", profile)
	}
}

func TestLoadConfigRejectsUnknownProvider(t *testing.T) {
	tests := []struct {
		name    string
		config  string
		wantErr string
	}{
		{
			name: "profile",
			config: `
profiles:
  custom:
    provider: nowhere
    model: some-model
`,
			wantErr: `provider "nowhere" not found`,
		},
		{
			name: "small",
			config: `
profiles:
  custom:
    provider: mittwald
    model: some-model
    small:
      provider: nowhere
`,
			wantErr: `small.provider "nowhere" not found`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := Load(writeConfig(t, tc.config), Overrides{Profile: "custom"})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want %q", err, tc.wantErr)
			}
			if IsMissingLLMEndpoint(err) {
				t.Fatal("a provider that does not exist is a configuration error, not a missing endpoint")
			}
		})
	}
}

// A profile with a broken provider must not keep the other profiles from
// loading.
func TestLoadConfigIgnoresUnknownProviderOfOtherProfiles(t *testing.T) {
	path := writeConfig(t, `
profiles:
  broken:
    provider: nowhere
    model: some-model
`)
	if _, _, err := Load(path, Overrides{Profile: "mittwald"}); err != nil {
		t.Fatal(err)
	}
}

func TestLoadConfigMergesProviders(t *testing.T) {
	builtIn := DefaultConfig().Providers["mittwald"]
	tests := []struct {
		name       string
		provider   string
		wantURL    string
		wantKey    string
		wantModels []string
	}{
		{
			name:       "another key keeps the endpoint and the models",
			provider:   `api_key: my-key`,
			wantURL:    builtIn.BaseURL,
			wantKey:    "my-key",
			wantModels: []string{"DeepSeek-V4.1-Flash-1017", "Qwen3.8-27B-NVFP4", "Qwen3.6-35B-A3B-FP8"},
		},
		{
			name:       "the same endpoint keeps the models",
			provider:   `base_url: ` + builtIn.BaseURL + `/`,
			wantURL:    builtIn.BaseURL + "/",
			wantKey:    "resolved",
			wantModels: []string{"DeepSeek-V4.1-Flash-1017", "Qwen3.8-27B-NVFP4", "Qwen3.6-35B-A3B-FP8"},
		},
		{
			name:     "another endpoint drops the models",
			provider: `base_url: https://llm.example/v1`,
			wantURL:  "https://llm.example/v1",
			wantKey:  "resolved",
		},
		{
			name: "models merge by name",
			provider: `models:
      - model: Qwen3.8-27B-NVFP4
        default_effort: low
      - model: new-model
        default_effort: high`,
			wantURL:    builtIn.BaseURL,
			wantKey:    "resolved",
			wantModels: []string{"DeepSeek-V4.1-Flash-1017", "Qwen3.8-27B-NVFP4", "Qwen3.6-35B-A3B-FP8", "new-model"},
		},
		{
			name:     "an empty list forgets the built-in models",
			provider: `models: []`,
			wantURL:  builtIn.BaseURL,
			wantKey:  "resolved",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MITTWALD_LLM_API_KEY", "resolved")
			path := writeConfig(t, "providers:\n  mittwald:\n    "+tc.provider+"\n")
			_, profile, err := Load(path, Overrides{Profile: "mittwald"})
			if err != nil {
				t.Fatal(err)
			}
			if profile.BaseURL != tc.wantURL || profile.APIKey != tc.wantKey {
				t.Fatalf("endpoint = %q/%q, want %q/%q", profile.BaseURL, profile.APIKey, tc.wantURL, tc.wantKey)
			}
			var models []string
			for _, known := range profile.SupportedModels {
				models = append(models, known.Model)
			}
			if strings.Join(models, ",") != strings.Join(tc.wantModels, ",") {
				t.Fatalf("models = %v, want %v", models, tc.wantModels)
			}
		})
	}
}

// An entry of the file replaces the built-in entry of that model as a whole.
func TestLoadConfigProviderModelReplacesBuiltInEntry(t *testing.T) {
	path := writeConfig(t, `
providers:
  mittwald:
    models:
      - model: Qwen3.8-27B-NVFP4
        default_effort: low
        settings:
          - temperature: 0.3
`)
	_, profile, err := Load(path, Overrides{Profile: "mittwald", Model: "Qwen3.8-27B-NVFP4"})
	if err != nil {
		t.Fatal(err)
	}
	if profile.ReasoningEffort != "low" {
		t.Fatalf("effort = %q, want the entry's default low", profile.ReasoningEffort)
	}
	assertRequestSettings(t, "replaced entry", profile, requestSettings{Model: "Qwen3.8-27B-NVFP4", ReasoningEffort: "low", Temperature: new(0.3)})
}

// The provider a small model names gives it the endpoint, the key and the known
// settings; nothing of the primary provider carries over.
func TestSmallProviderBindsItsOwnProvider(t *testing.T) {
	t.Setenv("MITTWALD_LLM_API_KEY", "mittwald-key")
	path := writeConfig(t, `
providers:
  local:
    base_url: http://localhost:10000/v1
    api_key: local-key
    models:
      - model: Qwen3.8-27B-NVFP4
        default_effort: high
        settings:
          - temperature: 0.1
  keyless:
    base_url: http://localhost:11434/v1
profiles:
  split:
    provider: local
    model: Qwen3.8-27B-NVFP4
    small:
      provider: mittwald
      model: Qwen3.8-27B-NVFP4
      reasoning_effort: none
  local-small:
    provider: mittwald
    model: DeepSeek-V4.1-Flash-1017
    small:
      provider: keyless
      model: tiny
  same:
    provider: local
    model: Qwen3.8-27B-NVFP4
    small:
      provider: local
      model: tiny
`)

	_, split, err := Load(path, Overrides{Profile: "split"})
	if err != nil {
		t.Fatal(err)
	}
	assertRequestSettings(t, "primary", split, requestSettings{Model: "Qwen3.8-27B-NVFP4", ReasoningEffort: "high", Temperature: new(0.1)})
	small := EffectiveSmallProfile(split)
	if small.Provider != "mittwald" || small.BaseURL != DefaultConfig().Providers["mittwald"].BaseURL || small.APIKey != "mittwald-key" {
		t.Fatalf("small endpoint = %q %q/%q", small.Provider, small.BaseURL, small.APIKey)
	}
	// The settings mittwald knows for the model with thinking off, not the ones
	// the local provider knows for the same model name.
	assertRequestSettings(t, "small", small, requestSettings{
		Model:             "Qwen3.8-27B-NVFP4",
		ReasoningEffort:   "none",
		Temperature:       new(0.7),
		TopP:              new(0.8),
		TopK:              new(20),
		MinP:              new(0.0),
		PresencePenalty:   new(1.5),
		RepetitionPenalty: new(1.0),
		ExtraBody:         thinkingOff,
	})

	// A provider without a key stays without one: the primary key is not sent
	// to it.
	_, localSmall, err := Load(path, Overrides{Profile: "local-small"})
	if err != nil {
		t.Fatal(err)
	}
	small = EffectiveSmallProfile(localSmall)
	if small.BaseURL != "http://localhost:11434/v1" || small.APIKey != "" {
		t.Fatalf("keyless small endpoint = %q/%q, want no key", small.BaseURL, small.APIKey)
	}
	if len(small.SupportedModels) != 0 {
		t.Fatalf("small knows %d models of the primary provider", len(small.SupportedModels))
	}

	// Naming the profile's own provider is the same as naming none.
	_, same, err := Load(path, Overrides{Profile: "same"})
	if err != nil {
		t.Fatal(err)
	}
	small = EffectiveSmallProfile(same)
	if small.BaseURL != "http://localhost:10000/v1" || small.APIKey != "local-key" || len(small.SupportedModels) != 1 {
		t.Fatalf("small on the profile's provider = %q/%q with %d models", small.BaseURL, small.APIKey, len(small.SupportedModels))
	}
}

func TestProviderSelection(t *testing.T) {
	const config = `
providers:
  one:
    base_url: http://one.example/v1
    api_key: one-key
  two:
    base_url: http://two.example/v1
    api_key: two-key
  three:
    base_url: http://three.example/v1
    api_key: three-key
profiles:
  custom:
    provider: one
    model: some-model
    small:
      provider: two
`
	tests := []struct {
		name      string
		env       map[string]string
		overrides Overrides
		want      string
		wantSmall string
	}{
		{name: "profile", want: "http://one.example/v1", wantSmall: "http://two.example/v1"},
		{
			name:      "environment",
			env:       map[string]string{"NICKPIT_PROVIDER": "three", "NICKPIT_SMALL_PROVIDER": "one"},
			want:      "http://three.example/v1",
			wantSmall: "http://one.example/v1",
		},
		{
			name:      "flags outrank the environment",
			env:       map[string]string{"NICKPIT_PROVIDER": "three", "NICKPIT_SMALL_PROVIDER": "one"},
			overrides: Overrides{Provider: "two", Small: SmallModelConfig{Provider: "three"}},
			want:      "http://two.example/v1",
			wantSmall: "http://three.example/v1",
		},
		{
			name:      "a small provider of the profile outlasts another primary one",
			overrides: Overrides{Provider: "three"},
			want:      "http://three.example/v1",
			wantSmall: "http://two.example/v1",
		},
		{
			name:      "a base url overrides the selected provider's",
			overrides: Overrides{Provider: "three", BaseURL: "http://flag.example/v1"},
			want:      "http://flag.example/v1",
			wantSmall: "http://two.example/v1",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for name, value := range tc.env {
				t.Setenv(name, value)
			}
			tc.overrides.Profile = "custom"
			_, profile, err := Load(writeConfig(t, config), tc.overrides)
			if err != nil {
				t.Fatal(err)
			}
			if profile.BaseURL != tc.want {
				t.Fatalf("base url = %q, want %q", profile.BaseURL, tc.want)
			}
			if got := EffectiveSmallProfile(profile).BaseURL; got != tc.wantSmall {
				t.Fatalf("small base url = %q, want %q", got, tc.wantSmall)
			}
		})
	}
}

// An api_key written empty in the file is a choice; it must not fall back to
// the built-in env reference.
func TestLoadConfigMarksConfiguredProviderAPIKey(t *testing.T) {
	t.Setenv("MITTWALD_LLM_API_KEY", "resolved")
	path := writeConfig(t, `
providers:
  mittwald:
    api_key: ""
`)
	_, profile, err := Load(path, Overrides{Profile: "mittwald"})
	if err != nil {
		t.Fatal(err)
	}
	if profile.APIKey != "" || !profile.APIKeyConfigured {
		t.Fatalf("api key = %q configured=%v, want an empty configured key", profile.APIKey, profile.APIKeyConfigured)
	}
}

func TestLoadRejectsEmptyNormalizedEndpoints(t *testing.T) {
	path := writeConfig(t, `
providers:
  missing:
    base_url: " /// "
profiles:
  primary:
    provider: missing
    model: model
  split:
    provider: mittwald
    model: model
    small:
      provider: missing
      model: small-model
`)
	for _, tt := range []struct {
		profile string
		want    error
	}{
		{"primary", ErrNoBaseURL},
		{"split", ErrNoSmallBaseURL},
	} {
		_, _, err := Load(path, Overrides{Profile: tt.profile})
		if !errors.Is(err, tt.want) {
			t.Errorf("%s: got %v, want %v", tt.profile, err, tt.want)
		}
	}
}

// A small model on a provider without an endpoint cannot send a request. That
// is a missing LLM endpoint like the profile's own, reported when the config is
// loaded rather than by a malformed request URL.
func TestLoadConfigRejectsSmallProviderWithoutBaseURL(t *testing.T) {
	const config = `
providers:
  local:
    base_url: http://localhost:10000/v1
  empty:
    api_key: some-key
profiles:
  custom:
    provider: local
    model: some-model
    small:
      provider: empty
      model: small-model
`
	_, _, err := Load(writeConfig(t, config), Overrides{Profile: "custom"})
	if !errors.Is(err, ErrNoSmallBaseURL) || !IsMissingLLMEndpoint(err) {
		t.Fatalf("error = %v, want ErrNoSmallBaseURL", err)
	}
	if !strings.Contains(err.Error(), `"empty"`) {
		t.Fatalf("error = %v, want it to name the provider", err)
	}

	// A base URL for the run fills the gap, with a key for that host.
	_, profile, err := Load(writeConfig(t, config), Overrides{
		Profile: "custom",
		Small:   SmallModelConfig{BaseURL: "https://llm.example/v1", APIKey: "run-key"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if small := EffectiveSmallProfile(profile); small.BaseURL != "https://llm.example/v1" || small.APIKey != "run-key" {
		t.Fatalf("small endpoint = %q/%q", small.BaseURL, small.APIKey)
	}
}

// A key written through a YAML merge key or an alias is written: an empty
// api_key that arrives that way clears the built-in key, so it cannot reach the
// endpoint the provider was moved to. The same holds for a profile's budgets.
func TestLoadConfigMarksKeysWrittenThroughAnchors(t *testing.T) {
	t.Setenv("MITTWALD_LLM_API_KEY", "resolved")
	path := writeConfig(t, `
x-keyless: &keyless
  api_key: ""
x-budget: &budget
  max_tool_calls: 0
providers:
  mittwald:
    <<: *keyless
    base_url: https://other.example/v1
profiles:
  mittwald:
    <<: *budget
`)
	_, profile, err := Load(path, Overrides{Profile: "mittwald"})
	if err != nil {
		t.Fatal(err)
	}
	if profile.BaseURL != "https://other.example/v1" || profile.APIKey != "" || !profile.APIKeyConfigured {
		t.Fatalf("endpoint = %q/%q configured=%v, want an empty configured key", profile.BaseURL, profile.APIKey, profile.APIKeyConfigured)
	}
	if profile.MaxToolCalls != 0 || !profile.MaxToolCallsConfigured {
		t.Fatalf("max tool calls = %d configured=%v, want a configured 0", profile.MaxToolCalls, profile.MaxToolCallsConfigured)
	}
}
