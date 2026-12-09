package config

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/dgrieser/nickpit/internal/config/configtest"
	"github.com/dgrieser/nickpit/internal/model"
)

func TestMain(m *testing.M) {
	configtest.ClearAmbientEnv()
	// A test that loads a config file from before providers migrates it, which
	// keeps the previous version in the cache directory: not the user's.
	cache, err := os.MkdirTemp("", "nickpit-test-cache-")
	if err != nil {
		panic(err)
	}
	_ = os.Setenv("NICKPIT_CACHE_DIR", cache)
	code := m.Run()
	_ = os.RemoveAll(cache)
	os.Exit(code)
}

// sgSources joins the Source of each styleguide spec for concise assertions.
func sgSources(specs []model.StyleGuideSpec) string {
	sources := make([]string, len(specs))
	for i, spec := range specs {
		sources[i] = spec.Source
	}
	return strings.Join(sources, ",")
}

func TestDefaultConfigUsesProviderDefaults(t *testing.T) {
	cfg := DefaultConfig()
	profile := cfg.Profiles[DefaultProfileName]

	if profile.Model != "" {
		t.Fatalf("default profile model should be empty, got %q", profile.Model)
	}
	if profile.BaseURL != "https://openrouter.ai/api/v1" {
		t.Fatalf("base url = %q", profile.BaseURL)
	}
	if profile.MaxToolCalls != 0 {
		t.Fatalf("default max tool calls = %d", profile.MaxToolCalls)
	}
	if profile.MaxDuplicateToolCalls != 0 {
		t.Fatalf("default max duplicate tool calls = %d", profile.MaxDuplicateToolCalls)
	}
	if profile.MaxOutputRetries != 0 {
		t.Fatalf("default max output retries = %d", profile.MaxOutputRetries)
	}
	if profile.MaxReasoningSeconds != 0 {
		t.Fatalf("default max reasoning seconds = %d", profile.MaxReasoningSeconds)
	}
	if profile.MaxRateLimitDelaySeconds != 0 {
		t.Fatalf("default max rate limit delay seconds = %d", profile.MaxRateLimitDelaySeconds)
	}
	if profile.NudgeCount != 0 {
		t.Fatalf("default nudge count = %d", profile.NudgeCount)
	}
	if profile.APIKey != "$OPENROUTER_API_KEY" {
		t.Fatalf("default api key ref = %q", profile.APIKey)
	}
	if profile.GitHubToken != "" {
		t.Fatalf("default github token ref = %q", profile.GitHubToken)
	}
	if profile.GitLabToken != "" {
		t.Fatalf("default gitlab token ref = %q", profile.GitLabToken)
	}
	if profile.GitLabBaseURL != "" {
		t.Fatalf("default gitlab base url ref = %q", profile.GitLabBaseURL)
	}

	mittwald := cfg.Profiles["mittwald"]
	if mittwald.BaseURL != "https://llm.aihosting.mittwald.de/v1" {
		t.Fatalf("mittwald base url = %q", mittwald.BaseURL)
	}
	if mittwald.APIKey != "$MITTWALD_LLM_API_KEY" {
		t.Fatalf("mittwald api key ref = %q", mittwald.APIKey)
	}
	mistral := cfg.Profiles["mistral"]
	if mistral.APIKey != "$MISTRAL_API_KEY" {
		t.Fatalf("mistral api key ref = %q", mistral.APIKey)
	}
}

// requestSettings is the part of a profile that the known settings decide.
type requestSettings struct {
	Model             string
	ReasoningEffort   string
	MaxTokens         *int
	Temperature       *float64
	TopP              *float64
	TopK              *int
	MinP              *float64
	PresencePenalty   *float64
	RepetitionPenalty *float64
	ExtraBody         map[string]any
}

func requestSettingsOf(profile Profile) requestSettings {
	return requestSettings{
		Model:             profile.Model,
		ReasoningEffort:   profile.ReasoningEffort,
		MaxTokens:         profile.MaxTokens,
		Temperature:       profile.Temperature,
		TopP:              profile.TopP,
		TopK:              profile.TopK,
		MinP:              profile.MinP,
		PresencePenalty:   profile.PresencePenalty,
		RepetitionPenalty: profile.RepetitionPenalty,
		ExtraBody:         profile.ExtraBody,
	}
}

func assertRequestSettings(t *testing.T, label string, got Profile, want requestSettings) {
	t.Helper()
	if !reflect.DeepEqual(requestSettingsOf(got), want) {
		t.Errorf("%s settings:\n got %s\nwant %s", label, describeRequestSettings(requestSettingsOf(got)), describeRequestSettings(want))
	}
}

func describeRequestSettings(settings requestSettings) string {
	data, err := json.Marshal(settings)
	if err != nil {
		return err.Error()
	}
	return string(data)
}

var thinkingOff = map[string]any{"chat_template_kwargs": map[string]any{"enable_thinking": false}}

// On mittwald, choosing a model and an effort is enough: the request settings
// known for that combination follow, for the primary and for the small model.
func TestMittwaldProfileUsesKnownSettings(t *testing.T) {
	deepSeek := func(effort string) requestSettings {
		return requestSettings{
			Model: "DeepSeek-V4.1-Flash-1017", ReasoningEffort: effort,
			Temperature: new(1.0), TopP: new(1.0),
		}
	}
	qwen38Thinking := func(effort string) requestSettings {
		return requestSettings{
			Model: "Qwen3.8-27B-NVFP4", ReasoningEffort: effort,
			Temperature: new(1.0), TopP: new(0.95), TopK: new(20), MinP: new(0.0),
			PresencePenalty: new(0.0), RepetitionPenalty: new(1.0),
		}
	}
	qwen38ThinkingOff := requestSettings{
		Model: "Qwen3.8-27B-NVFP4", ReasoningEffort: "none",
		Temperature: new(0.7), TopP: new(0.8), TopK: new(20), MinP: new(0.0),
		PresencePenalty: new(1.5), RepetitionPenalty: new(1.0),
		ExtraBody: thinkingOff,
	}
	qwen36 := requestSettings{
		Model: "Qwen3.6-35B-A3B-FP8", ReasoningEffort: "none",
		Temperature: new(0.7), TopP: new(1.0), TopK: new(40), MinP: new(0.0),
		PresencePenalty: new(2.0), RepetitionPenalty: new(1.0),
		ExtraBody: thinkingOff,
	}

	tests := []struct {
		name      string
		overrides Overrides
		primary   requestSettings
		small     requestSettings
	}{
		{name: "defaults", primary: deepSeek("high"), small: qwen38ThinkingOff},
		{
			name:      "model runs at its default effort",
			overrides: Overrides{Model: "Qwen3.8-27B-NVFP4"},
			primary:   qwen38Thinking("xhigh"),
			small:     qwen38ThinkingOff,
		},
		{
			name:      "model and effort",
			overrides: Overrides{Model: "Qwen3.8-27B-NVFP4", ReasoningEffort: "medium"},
			primary:   qwen38Thinking("medium"),
			small:     qwen38ThinkingOff,
		},
		{
			name:      "effort that turns thinking off",
			overrides: Overrides{Model: "Qwen3.8-27B-NVFP4", ReasoningEffort: "none"},
			primary:   qwen38ThinkingOff,
			small:     qwen38ThinkingOff,
		},
		{
			name:      "effort alone",
			overrides: Overrides{ReasoningEffort: "low"},
			primary:   deepSeek("low"),
			small:     qwen38ThinkingOff,
		},
		{
			name:      "small effort",
			overrides: Overrides{Small: SmallModelConfig{ReasoningEffort: "low"}},
			primary:   deepSeek("high"),
			small:     qwen38Thinking("low"),
		},
		{
			// The small block's effort stays; the settings are the ones of the
			// model that was chosen, not those of Qwen3.8 with thinking off.
			name:      "small model",
			overrides: Overrides{Small: SmallModelConfig{Model: "DeepSeek-V4.1-Flash-1017"}},
			primary:   deepSeek("high"),
			small:     deepSeek("none"),
		},
		{
			name:      "primary and small model without thinking",
			overrides: Overrides{Model: "Qwen3.6-35B-A3B-FP8", Small: SmallModelConfig{Model: "Qwen3.6-35B-A3B-FP8"}},
			primary:   qwen36,
			small:     qwen36,
		},
		{
			name:      "effort without known settings for the model",
			overrides: Overrides{Model: "Qwen3.6-35B-A3B-FP8", ReasoningEffort: "high"},
			primary:   requestSettings{Model: "Qwen3.6-35B-A3B-FP8", ReasoningEffort: "high"},
			small:     qwen38ThinkingOff,
		},
		{
			name:      "explicit setting outranks the known one",
			overrides: Overrides{Temperature: new(0.2), Small: SmallModelConfig{TopK: new(5)}},
			primary: requestSettings{
				Model: "DeepSeek-V4.1-Flash-1017", ReasoningEffort: "high",
				Temperature: new(0.2), TopP: new(1.0),
			},
			// The small block falls back to the profile's explicit temperature.
			small: requestSettings{
				Model: "Qwen3.8-27B-NVFP4", ReasoningEffort: "none",
				Temperature: new(0.2), TopP: new(0.8), TopK: new(5), MinP: new(0.0),
				PresencePenalty: new(1.5), RepetitionPenalty: new(1.0),
				ExtraBody: thinkingOff,
			},
		},
		{
			name:      "unknown model",
			overrides: Overrides{Model: "gpt-oss-120b"},
			primary:   requestSettings{Model: "gpt-oss-120b", ReasoningEffort: DefaultReasoningEffort},
			small:     qwen38ThinkingOff,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.overrides.Profile = "mittwald"
			_, profile, err := Load("", tt.overrides)
			if err != nil {
				t.Fatal(err)
			}
			assertRequestSettings(t, "primary", profile, tt.primary)
			assertRequestSettings(t, "small", EffectiveSmallProfile(profile), tt.small)
		})
	}
}

const knownSettingsConfig = `
profiles:
  local:
    base_url: http://localhost:10000/v1
    api_key: key
    model: plain
    supported_models:
      - model: big
        compatible: true
        default_effort: xhigh
        settings:
          - efforts: [none]
            temperature: 0.7
            extra_body:
              chat_template_kwargs:
                enable_thinking: false
          - temperature: 0.9
            top_k: 20
      - model: tiny
        compatible: true
        settings:
          - efforts: [low, none]
            max_tokens: 4096
            temperature: 0.3
            top_k: 3
`

func loadKnownSettingsProfile(t *testing.T, overrides Overrides) Profile {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(knownSettingsConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	overrides.Profile = "local"
	_, profile, err := Load(path, overrides)
	if err != nil {
		t.Fatal(err)
	}
	return profile
}

// The settings known for one model and effort must not reach another model or
// effort through the small block's fallback to the primary values, while what
// the profile sets explicitly is inherited as before.
func TestEffectiveSmallProfileUsesSettingsKnownForItsModelAndEffort(t *testing.T) {
	tests := []struct {
		name  string
		small SmallModelConfig
		want  requestSettings
	}{
		{
			name: "same model and effort",
			want: requestSettings{Model: "big", ReasoningEffort: "xhigh", Temperature: new(0.9), TopK: new(20), TopP: new(0.5)},
		},
		{
			name:  "same model at another effort",
			small: SmallModelConfig{ReasoningEffort: "none"},
			want: requestSettings{
				Model: "big", ReasoningEffort: "none", Temperature: new(0.7), TopP: new(0.5),
				ExtraBody: thinkingOff,
			},
		},
		{
			name:  "other model at a known effort",
			small: SmallModelConfig{Model: "tiny", ReasoningEffort: "low"},
			want:  requestSettings{Model: "tiny", ReasoningEffort: "low", MaxTokens: new(4096), Temperature: new(0.3), TopK: new(3), TopP: new(0.5)},
		},
		{
			name:  "other model at an unknown effort",
			small: SmallModelConfig{Model: "tiny"},
			want:  requestSettings{Model: "tiny", ReasoningEffort: DefaultReasoningEffort, TopP: new(0.5)},
		},
		{
			name:  "small block outranks the known settings",
			small: SmallModelConfig{Model: "tiny", ReasoningEffort: "none", Temperature: new(0.1)},
			want:  requestSettings{Model: "tiny", ReasoningEffort: "none", MaxTokens: new(4096), Temperature: new(0.1), TopK: new(3), TopP: new(0.5)},
		},
		{
			name:  "unknown model",
			small: SmallModelConfig{Model: "other"},
			want:  requestSettings{Model: "other", ReasoningEffort: DefaultReasoningEffort, TopP: new(0.5)},
		},
		{
			name:  "other endpoint",
			small: SmallModelConfig{BaseURL: "https://llm.example/v1", APIKey: "small-key"},
			want:  requestSettings{Model: "big", ReasoningEffort: DefaultReasoningEffort, TopP: new(0.5)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			profile := loadKnownSettingsProfile(t, Overrides{Model: "big", TopP: new(0.5), Small: tt.small})
			assertRequestSettings(t, "small", EffectiveSmallProfile(profile), tt.want)
		})
	}
}

// A model or an effort chosen after loading, as a resumed chat session and a
// workflow step do, takes the settings known for it. What was set explicitly
// stays, even a value that equals the known one.
func TestProfileFollowsModelAndEffortChosenLater(t *testing.T) {
	profile := loadKnownSettingsProfile(t, Overrides{})
	assertRequestSettings(t, "unknown model", profile, requestSettings{Model: "plain", ReasoningEffort: DefaultReasoningEffort})

	big := profile.WithModel("big")
	assertRequestSettings(t, "default effort of the model", big, requestSettings{Model: "big", ReasoningEffort: "xhigh", Temperature: new(0.9), TopK: new(20)})
	assertRequestSettings(t, "effort", big.WithReasoningEffort("none"), requestSettings{
		Model: "big", ReasoningEffort: "none", Temperature: new(0.7), ExtraBody: thinkingOff,
	})
	assertRequestSettings(t, "effort and model", big.WithReasoningEffort("none").WithModel("tiny"), requestSettings{
		Model: "tiny", ReasoningEffort: "none", MaxTokens: new(4096), Temperature: new(0.3), TopK: new(3),
	})
	assertRequestSettings(t, "back to the unknown model", big.WithModel("plain"), requestSettingsOf(profile))
	assertRequestSettings(t, "original left alone", big, requestSettings{Model: "big", ReasoningEffort: "xhigh", Temperature: new(0.9), TopK: new(20)})

	// An empty effort is a choice too: no model's default fills it again.
	noEffort := profile.WithReasoningEffort("").WithModel("big")
	assertRequestSettings(t, "no effort", noEffort, requestSettings{Model: "big", Temperature: new(0.9), TopK: new(20)})

	// Same values as known for "big", but set explicitly.
	explicit := big.WithSettings(ModelSettings{Temperature: new(0.9)}).WithReasoningEffort("xhigh")
	assertRequestSettings(t, "explicit settings stay", explicit.WithModel("tiny"), requestSettings{Model: "tiny", ReasoningEffort: "xhigh", Temperature: new(0.9)})

	// A field written directly holds a value set on purpose as well.
	written := big
	written.Temperature = new(0.4)
	assertRequestSettings(t, "written setting stays", written.WithReasoningEffort("none"), requestSettings{
		Model: "big", ReasoningEffort: "none", Temperature: new(0.4), ExtraBody: thinkingOff,
	})

	// The small block is explicit, so it outlasts a later change of the model.
	big.Small = SmallModelConfig{Temperature: new(0.9), ReasoningEffort: "none"}
	assertRequestSettings(t, "small block stays", EffectiveSmallProfile(big).WithModel("tiny"), requestSettings{
		Model: "tiny", ReasoningEffort: "none", MaxTokens: new(4096), Temperature: new(0.9), TopK: new(3),
	})
}

// A call that leaves the profile's effort at run time gets the settings known
// for the effort it moves to, with the profile's explicit settings on top.
func TestProfileSettingsAtEffort(t *testing.T) {
	profile := loadKnownSettingsProfile(t, Overrides{Model: "big", TopP: new(0.5)})

	if settings, ok := profile.SettingsAtEffort("xhigh"); ok {
		t.Fatalf("settings at the profile's own effort = %+v, want none", settings)
	}
	settings, ok := profile.SettingsAtEffort("none")
	want := ModelSettings{Temperature: new(0.7), TopP: new(0.5), ExtraBody: thinkingOff}
	if !ok || !reflect.DeepEqual(settings, want) {
		t.Fatalf("settings at none = %+v (ok %t), want %+v", settings, ok, want)
	}
	settings, ok = profile.SettingsAtEffort("low")
	want = ModelSettings{Temperature: new(0.9), TopP: new(0.5), TopK: new(20)}
	if !ok || !reflect.DeepEqual(settings, want) {
		t.Fatalf("settings at low = %+v (ok %t), want %+v", settings, ok, want)
	}
	assertRequestSettings(t, "profile left alone", profile, requestSettings{
		Model: "big", ReasoningEffort: "xhigh", Temperature: new(0.9), TopP: new(0.5), TopK: new(20),
	})
}

// What a built-in profile knows about a model must agree with itself: every
// effort it names is one the model supports.
func TestDefaultProfilesKnowOnlySupportedEfforts(t *testing.T) {
	for name, profile := range DefaultConfig().Profiles {
		for _, capability := range profile.SupportedModels {
			supported := capability.Reasoning.Efforts
			if effort := capability.DefaultEffort; effort != "" && !slices.Contains(supported, effort) {
				t.Errorf("%s: model %q runs at effort %q by default, not among %v", name, capability.Model, effort, supported)
			}
			for _, known := range capability.Settings {
				for _, effort := range known.Efforts {
					if !slices.Contains(supported, effort) {
						t.Errorf("%s: model %q has settings for effort %q, not among %v", name, capability.Model, effort, supported)
					}
				}
			}
		}
		small := EffectiveSmallProfile(profile)
		if capability, ok := knownModel(profile.SupportedModels, small.Model); ok && small.ReasoningEffort != "" &&
			!slices.Contains(capability.Reasoning.Efforts, small.ReasoningEffort) {
			t.Errorf("%s: small model %q runs at effort %q, not among %v", name, small.Model, small.ReasoningEffort, capability.Reasoning.Efforts)
		}
	}
}

func TestLoadConfigUsesOpenRouterAPIKeyEnv(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "from-openrouter-env")
	t.Setenv("NICKPIT_API_KEY", "from-generic-env")
	t.Setenv("NICKPIT_MODEL", "test-model")

	_, profile, err := Load("", Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.APIKey != "from-openrouter-env" {
		t.Fatalf("api key = %q", profile.APIKey)
	}
	if profile.ReasoningEffort != DefaultReasoningEffort {
		t.Fatalf("reasoning effort = %q", profile.ReasoningEffort)
	}
	if profile.MaxRateLimitDelaySeconds != DefaultMaxRateLimitDelaySeconds {
		t.Fatalf("max rate limit delay seconds = %d", profile.MaxRateLimitDelaySeconds)
	}
	if profile.MaxToolResultPercent != DefaultMaxToolResultPercent {
		t.Fatalf("max tool result percent = %d", profile.MaxToolResultPercent)
	}
	if profile.NudgeCount != DefaultNudgeCount {
		t.Fatalf("nudge count = %d", profile.NudgeCount)
	}
}

func TestLoadConfigUsesSmallModelEnv(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "from-openrouter-env")
	t.Setenv("NICKPIT_MODEL", "primary-model")
	t.Setenv("NICKPIT_SMALL_MODEL", "small-model")
	t.Setenv("NICKPIT_SMALL_REASONING_EFFORT", "low")
	t.Setenv("NICKPIT_SMALL_MAX_TOKENS", "2048")
	t.Setenv("NICKPIT_SMALL_TEMPERATURE", "0.25")
	t.Setenv("NICKPIT_SMALL_TOP_P", "0.85")
	t.Setenv("NICKPIT_SMALL_TOP_K", "40")
	t.Setenv("NICKPIT_SMALL_MIN_P", "0.05")
	t.Setenv("NICKPIT_SMALL_PRESENCE_PENALTY", "0.1")
	t.Setenv("NICKPIT_SMALL_REPETITION_PENALTY", "1.1")
	t.Setenv("NICKPIT_SMALL_EXTRA_BODY", `{"chat_template_kwargs":{"enable_thinking":false}}`)

	_, profile, err := Load("", Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.Small.Model != "small-model" {
		t.Fatalf("small model = %q", profile.Small.Model)
	}
	if profile.Small.ReasoningEffort != "low" {
		t.Fatalf("small reasoning effort = %q", profile.Small.ReasoningEffort)
	}
	if profile.Small.MaxTokens == nil || *profile.Small.MaxTokens != 2048 {
		t.Fatalf("small max tokens = %v", profile.Small.MaxTokens)
	}
	if profile.Small.Temperature == nil || *profile.Small.Temperature != 0.25 {
		t.Fatalf("small temperature = %v", profile.Small.Temperature)
	}
	if profile.Small.TopP == nil || *profile.Small.TopP != 0.85 {
		t.Fatalf("small top_p = %v", profile.Small.TopP)
	}
	if profile.Small.TopK == nil || *profile.Small.TopK != 40 {
		t.Fatalf("small top_k = %v", profile.Small.TopK)
	}
	if profile.Small.MinP == nil || *profile.Small.MinP != 0.05 {
		t.Fatalf("small min_p = %v", profile.Small.MinP)
	}
	if profile.Small.PresencePenalty == nil || *profile.Small.PresencePenalty != 0.1 {
		t.Fatalf("small presence penalty = %v", profile.Small.PresencePenalty)
	}
	if profile.Small.RepetitionPenalty == nil || *profile.Small.RepetitionPenalty != 1.1 {
		t.Fatalf("small repetition penalty = %v", profile.Small.RepetitionPenalty)
	}
	chatTemplateKwargs, ok := profile.Small.ExtraBody["chat_template_kwargs"].(map[string]any)
	if !ok || chatTemplateKwargs["enable_thinking"] != false {
		t.Fatalf("small extra body = %#v", profile.Small.ExtraBody)
	}
}

func TestLoadConfigUsesConfiguredRateLimitDelay(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    max_rate_limit_delay_seconds: 12
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.MaxRateLimitDelaySeconds != 12 {
		t.Fatalf("max rate limit delay seconds = %d", profile.MaxRateLimitDelaySeconds)
	}
	if !profile.MaxRateLimitDelaySecondsConfigured {
		t.Fatal("expected max_rate_limit_delay_seconds to be marked as configured")
	}
}

func TestLoadConfigUsesConfiguredNudgeCount(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    nudge_count: 0
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.NudgeCount != 0 {
		t.Fatalf("nudge count = %d", profile.NudgeCount)
	}
	if !profile.NudgeCountConfigured {
		t.Fatal("expected nudge_count to be marked as configured")
	}
}

func TestLoadConfigUsesConfiguredSmallModel(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: primary-model
    reasoning_effort: high
    small:
      model: small-model
      reasoning_effort: low
      max_tokens: 2048
      temperature: 0.25
      top_p: 0.85
      top_k: 40
      min_p: 0.05
      presence_penalty: 0.1
      repetition_penalty: 1.1
      extra_body:
        chat_template_kwargs:
          enable_thinking: false
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.Small.Model != "small-model" {
		t.Fatalf("small model = %q", profile.Small.Model)
	}
	if profile.Small.ReasoningEffort != "low" {
		t.Fatalf("small reasoning effort = %q", profile.Small.ReasoningEffort)
	}
	if profile.Small.MaxTokens == nil || *profile.Small.MaxTokens != 2048 {
		t.Fatalf("small max tokens = %v", profile.Small.MaxTokens)
	}
	if profile.Small.Temperature == nil || *profile.Small.Temperature != 0.25 {
		t.Fatalf("small temperature = %v", profile.Small.Temperature)
	}
	if profile.Small.TopP == nil || *profile.Small.TopP != 0.85 {
		t.Fatalf("small top_p = %v", profile.Small.TopP)
	}
	if profile.Small.TopK == nil || *profile.Small.TopK != 40 {
		t.Fatalf("small top_k = %v", profile.Small.TopK)
	}
	if profile.Small.MinP == nil || *profile.Small.MinP != 0.05 {
		t.Fatalf("small min_p = %v", profile.Small.MinP)
	}
	if profile.Small.PresencePenalty == nil || *profile.Small.PresencePenalty != 0.1 {
		t.Fatalf("small presence penalty = %v", profile.Small.PresencePenalty)
	}
	if profile.Small.RepetitionPenalty == nil || *profile.Small.RepetitionPenalty != 1.1 {
		t.Fatalf("small repetition penalty = %v", profile.Small.RepetitionPenalty)
	}
	chatTemplateKwargs, ok := profile.Small.ExtraBody["chat_template_kwargs"].(map[string]any)
	if !ok || chatTemplateKwargs["enable_thinking"] != false {
		t.Fatalf("small extra body = %#v", profile.Small.ExtraBody)
	}
}

func TestLoadConfigDisablePatchSummary(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    disable_patch_summary: true
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if !profile.DisablePatchSummary {
		t.Fatal("expected disable_patch_summary to be enabled")
	}
}

func TestLoadConfigForceAllNudges(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    force_all_nudges: true
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if !profile.ForceAllNudges {
		t.Fatal("expected force_all_nudges to be enabled")
	}
}

func TestLoadConfigDisableSuggestions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    disable_suggestions: true
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if !profile.DisableSuggestions {
		t.Fatal("expected disable_suggestions to be enabled")
	}
}

func TestLoadConfigDisableWorkflowTimeBudget(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    disable_workflow_time_budget: true
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if !profile.DisableWorkflowTimeBudget {
		t.Fatal("expected disable_workflow_time_budget to be enabled")
	}
}

func TestLoadConfigTracksEmptyConfiguredAPIKey(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "")
	t.Setenv("NICKPIT_API_KEY", "")

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    api_key:
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if !profile.APIKeyConfigured {
		t.Fatal("expected api_key to be marked as configured")
	}
	if profile.APIKey != "" {
		t.Fatalf("api key = %q", profile.APIKey)
	}
}

func TestLoadConfigDefaultProfileFallsBackToGenericAPIKeyEnv(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "")
	t.Setenv("NICKPIT_API_KEY", "generic-key")
	t.Setenv("NICKPIT_MODEL", "test-model")

	_, profile, err := Load("", Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	// The default profile's $OPENROUTER_API_KEY reference resolves to empty,
	// so the generic NICKPIT_API_KEY is used as the last resort.
	if profile.APIKey != "generic-key" {
		t.Fatalf("api key = %q, want generic-key", profile.APIKey)
	}
}

func TestLoadConfigGenericAPIKeyEnvDoesNotOverrideConfiguredKey(t *testing.T) {
	t.Setenv("NICKPIT_API_KEY", "generic-key")
	t.Setenv("NICKPIT_MODEL", "test-model")

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    api_key: configured-key
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.APIKey != "configured-key" {
		t.Fatalf("api key = %q, want configured-key", profile.APIKey)
	}
}

func TestLoadMissingConfigFile(t *testing.T) {
	tests := []struct {
		name    string
		path    func(t *testing.T) string
		wantErr string
	}{
		{
			name: "explicit missing path errors",
			path: func(t *testing.T) string {
				return filepath.Join(t.TempDir(), "missing.nickpit.yaml")
			},
			wantErr: "config: file not found:",
		},
		{
			name: "implicit missing default proceeds on defaults",
			path: func(t *testing.T) string {
				// Run in a directory without a .nickpit.yaml so the implicit
				// DefaultConfigPath lookup misses.
				t.Chdir(t.TempDir())
				return ""
			},
		},
		{
			name: "explicit existing path loads",
			path: func(t *testing.T) string {
				path := filepath.Join(t.TempDir(), "config.yaml")
				if err := os.WriteFile(path, []byte("profiles:\n  default:\n    model: file-model\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				return path
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NICKPIT_MODEL", "test-model")
			t.Setenv("NICKPIT_API_KEY", "test-key")
			_, profile, err := Load(tc.path(t), Overrides{})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if profile.Model != "test-model" {
				t.Fatalf("model = %q", profile.Model)
			}
		})
	}
}

func TestLoadConfigUsesPrimaryModelEnv(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "from-openrouter-env")
	t.Setenv("NICKPIT_MODEL", "primary-model")
	t.Setenv("NICKPIT_REASONING_EFFORT", "low")
	t.Setenv("NICKPIT_MAX_TOKENS", "4096")
	t.Setenv("NICKPIT_TEMPERATURE", "0.25")
	t.Setenv("NICKPIT_TOP_P", "0.85")
	t.Setenv("NICKPIT_EXTRA_BODY", `{"chat_template_kwargs":{"enable_thinking":false}}`)

	_, profile, err := Load("", Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.Model != "primary-model" {
		t.Fatalf("model = %q", profile.Model)
	}
	if profile.ReasoningEffort != "low" {
		t.Fatalf("reasoning effort = %q", profile.ReasoningEffort)
	}
	if profile.MaxTokens == nil || *profile.MaxTokens != 4096 {
		t.Fatalf("max tokens = %v", profile.MaxTokens)
	}
	if profile.Temperature == nil || *profile.Temperature != 0.25 {
		t.Fatalf("temperature = %v", profile.Temperature)
	}
	if profile.TopP == nil || *profile.TopP != 0.85 {
		t.Fatalf("top_p = %v", profile.TopP)
	}
	kwargs, ok := profile.ExtraBody["chat_template_kwargs"].(map[string]any)
	if !ok || kwargs["enable_thinking"] != false {
		t.Fatalf("extra body = %#v", profile.ExtraBody)
	}
}

func TestLoadConfigRejectsInvalidPrimaryModelEnv(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "from-openrouter-env")
	t.Setenv("NICKPIT_MODEL", "primary-model")
	t.Setenv("NICKPIT_TEMPERATURE", "not-a-number")

	if _, _, err := Load("", Overrides{}); err == nil {
		t.Fatal("expected error for non-numeric NICKPIT_TEMPERATURE")
	}
}

func TestLoadConfigPrefersNickpitSCMEnv(t *testing.T) {
	t.Setenv("NICKPIT_MODEL", "test-model")
	t.Setenv("GITHUB_TOKEN", "bare-github")
	t.Setenv("NICKPIT_GITHUB_TOKEN", "prefixed-github")
	t.Setenv("GITLAB_TOKEN", "bare-gitlab")
	t.Setenv("NICKPIT_GITLAB_TOKEN", "prefixed-gitlab")
	t.Setenv("GITLAB_BASE_URL", "https://bare.gitlab.invalid/api/v4")
	t.Setenv("NICKPIT_GITLAB_BASE_URL", "https://prefixed.gitlab.invalid/api/v4")

	_, profile, err := Load("", Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.GitHubToken != "prefixed-github" {
		t.Fatalf("github token = %q", profile.GitHubToken)
	}
	if profile.GitLabToken != "prefixed-gitlab" {
		t.Fatalf("gitlab token = %q", profile.GitLabToken)
	}
	if profile.GitLabBaseURL != "https://prefixed.gitlab.invalid/api/v4" {
		t.Fatalf("gitlab base url = %q", profile.GitLabBaseURL)
	}
}

func TestLoadConfigUsesBareSCMEnvFallback(t *testing.T) {
	t.Setenv("NICKPIT_MODEL", "test-model")
	t.Setenv("NICKPIT_GITHUB_TOKEN", "")
	t.Setenv("NICKPIT_GITLAB_TOKEN", "")
	t.Setenv("NICKPIT_GITLAB_BASE_URL", "")
	t.Setenv("GITHUB_TOKEN", "bare-github")
	t.Setenv("GITLAB_TOKEN", "bare-gitlab")
	t.Setenv("GITLAB_BASE_URL", "https://bare.gitlab.invalid/api/v4")

	_, profile, err := Load("", Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.GitHubToken != "bare-github" {
		t.Fatalf("github token = %q", profile.GitHubToken)
	}
	if profile.GitLabToken != "bare-gitlab" {
		t.Fatalf("gitlab token = %q", profile.GitLabToken)
	}
	if profile.GitLabBaseURL != "https://bare.gitlab.invalid/api/v4" {
		t.Fatalf("gitlab base url = %q", profile.GitLabBaseURL)
	}
}

func TestLoadConfigExpandsAPIKeyEnvReferenceFromYAML(t *testing.T) {
	t.Setenv("TEST_LLM_API_KEY", "yaml-key")

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    api_key: $TEST_LLM_API_KEY
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.APIKey != "yaml-key" {
		t.Fatalf("api key = %q", profile.APIKey)
	}
}

func TestLoadConfigExpandsBracedAPIKeyEnvReferenceFromCLI(t *testing.T) {
	t.Setenv("TEST_LLM_API_KEY", "cli-key")

	_, profile, err := Load("", Overrides{
		Model:  "test-model",
		APIKey: "${TEST_LLM_API_KEY}",
	})
	if err != nil {
		t.Fatal(err)
	}
	if profile.APIKey != "cli-key" {
		t.Fatalf("api key = %q", profile.APIKey)
	}
}

func TestLoadConfigOpenRouterProfileFallsBackToDefault(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "openrouter-key")

	cfg, profile, err := Load("", Overrides{
		Profile: "openrouter",
		Model:   "test-model",
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ActiveProfile != "openrouter" {
		t.Fatalf("active profile = %q", cfg.ActiveProfile)
	}
	if profile.Model != "test-model" {
		t.Fatalf("model = %q", profile.Model)
	}
	if profile.BaseURL != "https://openrouter.ai/api/v1" {
		t.Fatalf("base url = %q", profile.BaseURL)
	}
	if profile.APIKey != "openrouter-key" {
		t.Fatalf("api key = %q", profile.APIKey)
	}
}

func TestLoadConfigExplicitOpenRouterProfileWins(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "default-key")
	t.Setenv("CUSTOM_OPENROUTER_API_KEY", "custom-key")

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: default-model
    base_url: https://default.invalid/v1
    api_key: $OPENROUTER_API_KEY
  openrouter:
    model: custom-model
    base_url: https://custom.invalid/v1
    api_key: $CUSTOM_OPENROUTER_API_KEY
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	cfg, profile, err := Load(path, Overrides{Profile: "openrouter"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ActiveProfile != "openrouter" {
		t.Fatalf("active profile = %q", cfg.ActiveProfile)
	}
	if profile.Model != "custom-model" {
		t.Fatalf("model = %q", profile.Model)
	}
	if profile.BaseURL != "https://custom.invalid/v1" {
		t.Fatalf("base url = %q", profile.BaseURL)
	}
	if profile.APIKey != "custom-key" {
		t.Fatalf("api key = %q", profile.APIKey)
	}
}

func TestLoadConfigWithOverrides(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
active_profile: work
profiles:
  work:
    model: from-file
    base_url: https://example.invalid/v1
    max_context_tokens: 999
    workdir: ~/repo
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("NICKPIT_MODEL", "from-env")
	t.Setenv("NICKPIT_WORKDIR", "/env/repo")
	cfg, profile, err := Load(path, Overrides{
		Profile:          "work",
		BaseURL:          "https://override.invalid/v1",
		MaxContextTokens: new(777),
		Workdir:          "/override/repo",
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ActiveProfile != "work" {
		t.Fatalf("active profile = %q", cfg.ActiveProfile)
	}
	if profile.Model != "from-env" {
		t.Fatalf("model = %q", profile.Model)
	}
	if profile.BaseURL != "https://override.invalid/v1" {
		t.Fatalf("base url = %q", profile.BaseURL)
	}
	if profile.MaxContextTokens != 777 {
		t.Fatalf("max context tokens = %d", profile.MaxContextTokens)
	}
	if profile.Workdir != "/override/repo" {
		t.Fatalf("local repo = %q", profile.Workdir)
	}
}

func TestLoadConfigDisableJSONResponseFormatOverride(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    disable_json_response_format: true
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if !profile.DisableJSONResponseFormat {
		t.Fatal("expected disable_json_response_format from config to be enabled")
	}
}

func TestLoadConfigFiltersFromFileAndOverride(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    include_paths: ["\\.go$"]
    exclude_paths: ["\\.pb\\.go$"]
    include_content: ["(?m)^package "]
    exclude_content: ["DO NOT EDIT"]
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(profile.IncludePaths, ",") != "\\.go$" {
		t.Fatalf("include paths = %#v", profile.IncludePaths)
	}
	if strings.Join(profile.ExcludePaths, ",") != "\\.pb\\.go$" {
		t.Fatalf("exclude paths = %#v", profile.ExcludePaths)
	}
	if strings.Join(profile.IncludeContent, ",") != "(?m)^package " {
		t.Fatalf("include content = %#v", profile.IncludeContent)
	}
	if strings.Join(profile.ExcludeContent, ",") != "DO NOT EDIT" {
		t.Fatalf("exclude content = %#v", profile.ExcludeContent)
	}

	includePaths := []string{"\\.ts$"}
	excludeContent := []string{"generated"}
	_, profile, err = Load(path, Overrides{IncludePaths: &includePaths, ExcludeContent: &excludeContent})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(profile.IncludePaths, ",") != "\\.ts$" {
		t.Fatalf("override include paths = %#v", profile.IncludePaths)
	}
	if strings.Join(profile.ExcludeContent, ",") != "generated" {
		t.Fatalf("override exclude content = %#v", profile.ExcludeContent)
	}
}

func TestLoadConfigStyleGuidesAppendOverride(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    styleguides: ["a.md", "https://example.com/rules.md"]
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if sgSources(profile.StyleGuides) != "a.md,https://example.com/rules.md" {
		t.Fatalf("styleguides = %#v", profile.StyleGuides)
	}

	// CLI values append to the file's list (unlike the filter lists, which
	// replace); exact duplicates and empties are dropped, specs are trimmed.
	_, profile, err = Load(path, Overrides{StyleGuides: []string{" b.md ", "a.md", ""}})
	if err != nil {
		t.Fatal(err)
	}
	if sgSources(profile.StyleGuides) != "a.md,https://example.com/rules.md,b.md" {
		t.Fatalf("appended styleguides = %#v", profile.StyleGuides)
	}
}

func TestLoadConfigRejectsInvalidStyleGuideURL(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    styleguides: ["https:///no-host.md"]
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = Load(path, Overrides{})
	if err == nil || !strings.Contains(err.Error(), "styleguides[0] invalid URL") {
		t.Fatalf("error = %v, want invalid URL", err)
	}
}

func TestLoadConfigParsesStructuredStyleGuides(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    styleguides:
      - team.md
      - source: go-1.19.md
        language: go
        version: "1.19"
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	want := []model.StyleGuideSpec{
		{Source: "team.md"},
		{Source: "go-1.19.md", Language: "go", Version: "1.19"},
	}
	if !slices.Equal(profile.StyleGuides, want) {
		t.Fatalf("styleguides = %#v, want %#v", profile.StyleGuides, want)
	}
}

func TestLoadConfigRejectsStyleGuideVersionWithoutLanguage(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    styleguides:
      - source: x.md
        version: "1.19"
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := Load(path, Overrides{}); err == nil || !strings.Contains(err.Error(), "no language") {
		t.Fatalf("error = %v, want version-without-language error", err)
	}
}

func TestLoadConfigRejectsUnknownStyleGuideLanguage(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    styleguides:
      - source: x.md
        language: klingon
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := Load(path, Overrides{}); err == nil || !strings.Contains(err.Error(), "unknown language") {
		t.Fatalf("error = %v, want unknown-language error", err)
	}
}

func TestMergeProfilesReplacesStyleGuides(t *testing.T) {
	base := Profile{StyleGuides: []model.StyleGuideSpec{{Source: "base.md"}}, DisableStyleGuides: []string{"go"}}
	merged := mergeProfiles(base, Profile{StyleGuides: []model.StyleGuideSpec{{Source: "override.md"}}, DisableStyleGuides: []string{"python"}})
	if sgSources(merged.StyleGuides) != "override.md" {
		t.Fatalf("merged styleguides = %#v", merged.StyleGuides)
	}
	if strings.Join(merged.DisableStyleGuides, ",") != "python" {
		t.Fatalf("merged disable styleguides = %#v", merged.DisableStyleGuides)
	}
	kept := mergeProfiles(base, Profile{})
	if sgSources(kept.StyleGuides) != "base.md" {
		t.Fatalf("kept styleguides = %#v", kept.StyleGuides)
	}
	if strings.Join(kept.DisableStyleGuides, ",") != "go" {
		t.Fatalf("kept disable styleguides = %#v", kept.DisableStyleGuides)
	}
}

func TestLoadConfigWorkdirFromFileSurvivesBuiltinMerge(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	// "default" exists as a built-in profile, so the file profile goes through
	// mergeProfiles; workdir must survive that merge.
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    workdir: /some/repo
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.Workdir != "/some/repo" {
		t.Fatalf("workdir = %q, want /some/repo", profile.Workdir)
	}
}

func TestLoadConfigDisableStyleGuidesAppendOverride(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    disable_styleguides: ["SQL", "python"]
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{DisableStyleGuides: []string{"go", "sql", ""}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(profile.DisableStyleGuides, ",") != "sql,python,go" {
		t.Fatalf("disable styleguides = %#v", profile.DisableStyleGuides)
	}
}

func TestLoadConfigDisableStyleGuidesAll(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    disable_styleguides: ["python"]
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	// "all" (from either source) expands to every built-in language.
	_, profile, err := Load(path, Overrides{DisableStyleGuides: []string{"ALL"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(profile.DisableStyleGuides) < 10 || !slices.Contains(profile.DisableStyleGuides, "go") || !slices.Contains(profile.DisableStyleGuides, "kubernetes") {
		t.Fatalf("disable styleguides = %#v, want all built-in languages", profile.DisableStyleGuides)
	}

	// Typos are still rejected even when "all" is present.
	_, _, err = Load(path, Overrides{DisableStyleGuides: []string{"all", "cobol"}})
	if err == nil || !strings.Contains(err.Error(), `unknown language "cobol"`) {
		t.Fatalf("error = %v, want unknown language despite all", err)
	}
}

func TestLoadConfigRejectsUnknownDisabledStyleGuide(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    disable_styleguides: ["cobol"]
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = Load(path, Overrides{})
	if err == nil || !strings.Contains(err.Error(), `disable_styleguides[0] unknown language "cobol"`) {
		t.Fatalf("error = %v, want unknown language", err)
	}
}

func TestLoadConfigRejectsInvalidFilterRegex(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    include_paths: ["["]
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = Load(path, Overrides{})
	if err == nil || !strings.Contains(err.Error(), "include_paths[0] invalid regex") {
		t.Fatalf("error = %v, want invalid regex", err)
	}
}

func TestLoadConfigSupportedModels(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    supported_models:
      - model: test-model
        compatible: true
        response: true
        tools: true
        json_response: true
        json_schema: false
        reasoning:
          traces: true
          efforts: [high, medium]
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if len(profile.SupportedModels) != 1 {
		t.Fatalf("supported models = %d, want 1", len(profile.SupportedModels))
	}
	got := profile.SupportedModels[0]
	if got.Model != "test-model" || !got.Compatible || !got.Response || !got.Tools {
		t.Fatalf("supported model = %#v", got)
	}
	if got.JSONResponse == nil || !*got.JSONResponse {
		t.Fatalf("json response = %v, want true", got.JSONResponse)
	}
	if got.JSONSchema == nil || *got.JSONSchema {
		t.Fatalf("json schema = %v, want false", got.JSONSchema)
	}
	if !got.Reasoning.Traces || strings.Join(got.Reasoning.Efforts, ",") != "high,medium" {
		t.Fatalf("reasoning = %#v", got.Reasoning)
	}
}

func TestLoadConfigScopesSupportedModelsToEndpoint(t *testing.T) {
	const replacementURL = "https://replacement.invalid/v1"
	tests := []struct {
		name      string
		config    string
		envURL    string
		overrides Overrides
		wantCount int
	}{
		{
			name: "same-name config override",
			config: `
profiles:
  mittwald:
    base_url: https://replacement.invalid/v1
`,
		},
		{
			name:   "environment override",
			envURL: replacementURL,
		},
		{
			name:      "CLI override",
			overrides: Overrides{BaseURL: replacementURL},
		},
		{
			name: "config override with replacement declarations",
			config: `
profiles:
  mittwald:
    base_url: https://replacement.invalid/v1
    supported_models:
      - model: replacement-model
        compatible: true
`,
			wantCount: 1,
		},
		{
			name: "normalized same endpoint",
			config: `
profiles:
  mittwald:
    base_url: https://llm.aihosting.mittwald.de/v1/
`,
			wantCount: len(DefaultConfig().Profiles["mittwald"].SupportedModels),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := ""
			if tt.config != "" {
				path = filepath.Join(t.TempDir(), "config.yaml")
				if err := os.WriteFile(path, []byte(tt.config), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if tt.envURL != "" {
				t.Setenv("NICKPIT_BASE_URL", tt.envURL)
			}
			tt.overrides.Profile = "mittwald"

			_, profile, err := Load(path, tt.overrides)
			if err != nil {
				t.Fatal(err)
			}
			if len(profile.SupportedModels) != tt.wantCount {
				t.Fatalf("supported models = %#v, want %d entries", profile.SupportedModels, tt.wantCount)
			}
		})
	}
}

func TestCloneProfileCopiesSupportedModels(t *testing.T) {
	jsonSchema := true
	profile := Profile{SupportedModels: []ModelCapabilities{{
		Model:      "model",
		JSONSchema: &jsonSchema,
		Reasoning:  ReasoningCapabilities{Efforts: []string{"high"}},
	}}}
	cloned := cloneProfile(profile)
	cloned.SupportedModels[0].Reasoning.Efforts[0] = "low"
	*cloned.SupportedModels[0].JSONSchema = false

	if profile.SupportedModels[0].Reasoning.Efforts[0] != "high" {
		t.Fatal("supported model efforts were not cloned")
	}
	if !*profile.SupportedModels[0].JSONSchema {
		t.Fatal("supported model json schema pointer was not cloned")
	}
}

func TestLoadConfigDisableJSONResponseFormatCLIOverride(t *testing.T) {
	_, profile, err := Load("", Overrides{DisableJSONResponseFormat: true, Model: "test-model"})
	if err != nil {
		t.Fatal(err)
	}
	if !profile.DisableJSONResponseFormat {
		t.Fatal("expected disable_json_response_format override to be enabled")
	}
}

func TestLoadConfigDefaultsDiffFormatToGit(t *testing.T) {
	_, profile, err := Load("", Overrides{Model: "test-model"})
	if err != nil {
		t.Fatal(err)
	}
	if profile.DiffFormat != model.DiffFormatGit {
		t.Fatalf("diff format = %q", profile.DiffFormat)
	}
}

func TestLoadConfigDiffFormatFromFileAndOverride(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
active_profile: custom
profiles:
  custom:
    model: test-model
    base_url: https://example.test/v1
    diff_format: git-json
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.DiffFormat != model.DiffFormatGitJson {
		t.Fatalf("diff format = %q", profile.DiffFormat)
	}

	_, profile, err = Load(path, Overrides{DiffFormat: model.DiffFormatGit})
	if err != nil {
		t.Fatal(err)
	}
	if profile.DiffFormat != model.DiffFormatGit {
		t.Fatalf("override diff format = %q", profile.DiffFormat)
	}
}

func TestLoadConfigRejectsInvalidDiffFormat(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
active_profile: custom
profiles:
  custom:
    model: test-model
    base_url: https://example.test/v1
    diff_format: raw
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = Load(path, Overrides{})
	if err == nil || !strings.Contains(err.Error(), "diff_format") {
		t.Fatalf("err = %v, want diff_format validation error", err)
	}
}

func TestLoadConfigTemperatureFromFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    temperature: 0.35
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.Temperature == nil {
		t.Fatal("expected temperature from config")
	}
	if *profile.Temperature != 0.35 {
		t.Fatalf("temperature = %v", *profile.Temperature)
	}
}

func TestLoadConfigAssetBaseURLFromFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    asset_base_url: https://badges.example.com/np/
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.AssetBaseURL != "https://badges.example.com/np/" {
		t.Fatalf("asset_base_url = %q, want configured value", profile.AssetBaseURL)
	}
}

func TestLoadConfigAssetBaseURLDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.AssetBaseURL != DefaultAssetBaseURL {
		t.Fatalf("asset_base_url = %q, want default %q", profile.AssetBaseURL, DefaultAssetBaseURL)
	}
}

func TestLoadConfigTopPFromFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    top_p: 0.85
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.TopP == nil {
		t.Fatal("expected top_p from config")
	}
	if *profile.TopP != 0.85 {
		t.Fatalf("top_p = %v", *profile.TopP)
	}
}

func TestLoadConfigSamplingParamsFromFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    top_k: 40
    min_p: 0.05
    presence_penalty: 0.1
    repetition_penalty: 1.1
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.TopK == nil || *profile.TopK != 40 {
		t.Fatalf("top_k = %v", profile.TopK)
	}
	if profile.MinP == nil || *profile.MinP != 0.05 {
		t.Fatalf("min_p = %v", profile.MinP)
	}
	if profile.PresencePenalty == nil || *profile.PresencePenalty != 0.1 {
		t.Fatalf("presence_penalty = %v", profile.PresencePenalty)
	}
	if profile.RepetitionPenalty == nil || *profile.RepetitionPenalty != 1.1 {
		t.Fatalf("repetition_penalty = %v", profile.RepetitionPenalty)
	}
}

func TestLoadConfigSamplingParamsFromEnv(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "from-openrouter-env")
	t.Setenv("NICKPIT_MODEL", "test-model")
	t.Setenv("NICKPIT_TOP_K", "50")
	t.Setenv("NICKPIT_MIN_P", "0.03")
	t.Setenv("NICKPIT_PRESENCE_PENALTY", "0.2")
	t.Setenv("NICKPIT_REPETITION_PENALTY", "1.2")

	_, profile, err := Load("", Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.TopK == nil || *profile.TopK != 50 {
		t.Fatalf("top_k = %v", profile.TopK)
	}
	if profile.MinP == nil || *profile.MinP != 0.03 {
		t.Fatalf("min_p = %v", profile.MinP)
	}
	if profile.PresencePenalty == nil || *profile.PresencePenalty != 0.2 {
		t.Fatalf("presence_penalty = %v", profile.PresencePenalty)
	}
	if profile.RepetitionPenalty == nil || *profile.RepetitionPenalty != 1.2 {
		t.Fatalf("repetition_penalty = %v", profile.RepetitionPenalty)
	}
}

func TestLoadConfigExtraBodyFromFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    extra_body:
      chat_template_kwargs:
        enable_thinking: true
        clear_thinking: false
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.ExtraBody == nil {
		t.Fatal("expected extra_body from config")
	}
	chatTemplateKwargs, ok := profile.ExtraBody["chat_template_kwargs"].(map[string]any)
	if !ok {
		t.Fatalf("chat_template_kwargs = %#v", profile.ExtraBody["chat_template_kwargs"])
	}
	if chatTemplateKwargs["enable_thinking"] != true {
		t.Fatalf("enable_thinking = %v", chatTemplateKwargs["enable_thinking"])
	}
	if chatTemplateKwargs["clear_thinking"] != false {
		t.Fatalf("clear_thinking = %v", chatTemplateKwargs["clear_thinking"])
	}
}

func TestLoadConfigMaxTokensFromFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    max_tokens: 2048
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.MaxTokens == nil {
		t.Fatal("expected max_tokens from config")
	}
	if *profile.MaxTokens != 2048 {
		t.Fatalf("max_tokens = %d", *profile.MaxTokens)
	}
}

func TestLoadConfigMaxToolCallsFromFileAndOverride(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    max_tool_calls: 2
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.MaxToolCalls != 2 {
		t.Fatalf("default max tool calls = %d", profile.MaxToolCalls)
	}

	_, profile, err = Load(path, Overrides{ToolCalls: new(4)})
	if err != nil {
		t.Fatal(err)
	}
	if profile.MaxToolCalls != 4 {
		t.Fatalf("override default max tool calls = %d", profile.MaxToolCalls)
	}
}

func TestLoadConfigMaxDuplicateToolCallsFromFileAndOverride(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    max_duplicate_tool_calls: 2
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.MaxDuplicateToolCalls != 2 {
		t.Fatalf("default max duplicate tool calls = %d", profile.MaxDuplicateToolCalls)
	}

	_, profile, err = Load(path, Overrides{DuplicateToolCalls: new(4)})
	if err != nil {
		t.Fatal(err)
	}
	if profile.MaxDuplicateToolCalls != 4 {
		t.Fatalf("override default max duplicate tool calls = %d", profile.MaxDuplicateToolCalls)
	}
}

func TestLoadConfigMaxOutputRetriesFromFileAndOverride(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    max_output_retries: 2
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.MaxOutputRetries != 2 {
		t.Fatalf("default max output retries = %d", profile.MaxOutputRetries)
	}

	_, profile, err = Load(path, Overrides{OutputRetries: new(4)})
	if err != nil {
		t.Fatal(err)
	}
	if profile.MaxOutputRetries != 4 {
		t.Fatalf("override default max output retries = %d", profile.MaxOutputRetries)
	}
}

func TestLoadConfigMaxReasoningSecondsFromFileAndOverride(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    max_reasoning_seconds: 2
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.MaxReasoningSeconds != 2 {
		t.Fatalf("default max reasoning seconds = %d", profile.MaxReasoningSeconds)
	}

	_, profile, err = Load(path, Overrides{ReasoningSeconds: new(4)})
	if err != nil {
		t.Fatal(err)
	}
	if profile.MaxReasoningSeconds != 4 {
		t.Fatalf("override default max reasoning seconds = %d", profile.MaxReasoningSeconds)
	}
}

func TestLoadConfigNudgeCountFromFileAndOverride(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    nudge_count: 2
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.NudgeCount != 2 {
		t.Fatalf("nudge count = %d", profile.NudgeCount)
	}

	_, profile, err = Load(path, Overrides{NudgeCount: new(4)})
	if err != nil {
		t.Fatal(err)
	}
	if profile.NudgeCount != 4 {
		t.Fatalf("override nudge count = %d", profile.NudgeCount)
	}
}

func TestLoadConfigRejectsNegativeNudgeCount(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    nudge_count: -1
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = Load(path, Overrides{})
	if err == nil {
		t.Fatal("expected negative nudge count error")
	}
	if got, want := err.Error(), "nudge_count must be non-negative"; !strings.Contains(got, want) {
		t.Fatalf("error = %q, want containing %q", got, want)
	}
}

func TestLoadConfigRejectsNegativeMaxRequestBytes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    max_request_bytes: -1
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = Load(path, Overrides{})
	if err == nil {
		t.Fatal("expected negative max request bytes error")
	}
	if got, want := err.Error(), "max_request_bytes must be non-negative"; !strings.Contains(got, want) {
		t.Fatalf("error = %q, want containing %q", got, want)
	}
}

func TestLoadConfigRejectsInvalidMaxToolResultPercent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    max_tool_result_percent: -1
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = Load(path, Overrides{})
	if err == nil || !strings.Contains(err.Error(), "max_tool_result_percent must be between 0 and 100") {
		t.Fatalf("error = %v", err)
	}

	tooLarge := 101
	_, _, err = Load(path, Overrides{MaxToolResultPercent: &tooLarge})
	if err == nil || !strings.Contains(err.Error(), "max_tool_result_percent must be between 0 and 100") {
		t.Fatalf("error = %v", err)
	}
}

func TestLoadConfigPreservesExplicitZeroMaxToolResultPercent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    max_tool_result_percent: 0
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.MaxToolResultPercent != 0 || !profile.MaxToolResultPercentConfigured {
		t.Fatalf("max tool result percent = %d, configured = %t", profile.MaxToolResultPercent, profile.MaxToolResultPercentConfigured)
	}
}

func TestLoadConfigMaxFindingsFromFileAndOverride(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    max_findings: 10
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.MaxFindings != 10 {
		t.Fatalf("max findings = %d", profile.MaxFindings)
	}
	if !profile.MaxFindingsConfigured {
		t.Fatal("expected max_findings to be marked as configured")
	}

	_, profile, err = Load(path, Overrides{MaxFindings: new(4)})
	if err != nil {
		t.Fatal(err)
	}
	if profile.MaxFindings != 4 {
		t.Fatalf("override max findings = %d", profile.MaxFindings)
	}

	// Explicit zero from the CLI must win over the config file (unlimited).
	_, profile, err = Load(path, Overrides{MaxFindings: new(0)})
	if err != nil {
		t.Fatal(err)
	}
	if profile.MaxFindings != 0 {
		t.Fatalf("explicit zero max findings = %d", profile.MaxFindings)
	}
}

func TestLoadConfigMaxFindingsDefaultsToUnlimited(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.MaxFindings != 0 {
		t.Fatalf("default max findings = %d, want 0 (unlimited)", profile.MaxFindings)
	}
	if profile.MaxFindingsConfigured {
		t.Fatal("unset max_findings marked as configured")
	}
}

func TestLoadConfigRejectsNegativeMaxFindings(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    max_findings: -1
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = Load(path, Overrides{})
	if err == nil {
		t.Fatal("expected negative max findings error")
	}
	if got, want := err.Error(), "max_findings must be non-negative"; !strings.Contains(got, want) {
		t.Fatalf("error = %q, want containing %q", got, want)
	}
}

func TestLoadConfigMaxSessions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    max_sessions: 50
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.MaxSessions != 50 {
		t.Fatalf("max sessions = %d", profile.MaxSessions)
	}
	if !profile.MaxSessionsConfigured {
		t.Fatal("expected max_sessions to be marked as configured")
	}

	// Explicit zero from the CLI must win over the config file (keep everything).
	_, profile, err = Load(path, Overrides{MaxSessions: new(0)})
	if err != nil {
		t.Fatal(err)
	}
	if profile.MaxSessions != 0 {
		t.Fatalf("explicit zero max sessions = %d", profile.MaxSessions)
	}
}

func TestLoadConfigMaxSessionsDefaultsToUnlimited(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.MaxSessions != 0 {
		t.Fatalf("default max sessions = %d, want 0 (unlimited)", profile.MaxSessions)
	}
	if profile.MaxSessionsConfigured {
		t.Fatal("unset max_sessions marked as configured")
	}
}

func TestLoadConfigRejectsNegativeMaxSessions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    max_sessions: -1
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = Load(path, Overrides{})
	if err == nil {
		t.Fatal("expected negative max sessions error")
	}
	if got, want := err.Error(), "max_sessions must be non-negative"; !strings.Contains(got, want) {
		t.Fatalf("error = %q, want containing %q", got, want)
	}
}

func TestLoadConfigExplicitZeroToolCallOverrides(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    max_tool_calls: 2
    max_duplicate_tool_calls: 3
    max_output_retries: 4
    max_reasoning_seconds: 5
    nudge_count: 7
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{
		ToolCalls:          new(0),
		DuplicateToolCalls: new(0),
		OutputRetries:      new(0),
		ReasoningSeconds:   new(0),
		NudgeCount:         new(0),
	})
	if err != nil {
		t.Fatal(err)
	}
	if profile.MaxToolCalls != 0 {
		t.Fatalf("max tool calls = %d", profile.MaxToolCalls)
	}
	if profile.MaxDuplicateToolCalls != 0 {
		t.Fatalf("max duplicate tool calls = %d", profile.MaxDuplicateToolCalls)
	}
	if profile.MaxOutputRetries != 0 {
		t.Fatalf("max output retries = %d", profile.MaxOutputRetries)
	}
	if profile.MaxReasoningSeconds != 0 {
		t.Fatalf("max reasoning seconds = %d", profile.MaxReasoningSeconds)
	}
	if profile.NudgeCount != 0 {
		t.Fatalf("nudge count = %d", profile.NudgeCount)
	}
}

func TestLoadConfigExplicitZeroMaxContextTokensOverride(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    max_context_tokens: 1234
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{
		MaxContextTokens: new(0),
	})
	if err != nil {
		t.Fatal(err)
	}
	if profile.MaxContextTokens != 0 {
		t.Fatalf("max context tokens = %d", profile.MaxContextTokens)
	}
}

func TestExpandPath(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skipf("no home dir: %v", err)
	}
	if got := expandPath("~"); got != home {
		t.Fatalf("expandPath(~) = %q, want %q", got, home)
	}
	if got, want := expandPath("~/work"), filepath.Join(home, "work"); got != want {
		t.Fatalf("expandPath(~/work) = %q, want %q", got, want)
	}
	// ~user paths cannot be expanded against the current home; leave untouched.
	if got := expandPath("~otheruser/work"); got != "~otheruser/work" {
		t.Fatalf("expandPath(~otheruser/work) = %q, want unchanged", got)
	}
	if got := expandPath("/absolute/path"); got != "/absolute/path" {
		t.Fatalf("expandPath(/absolute/path) = %q, want unchanged", got)
	}
	if got := expandPath(""); got != "" {
		t.Fatalf("expandPath(empty) = %q, want empty", got)
	}
}

func TestLoadConfigUsesBudgetEnv(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "from-openrouter-env")
	t.Setenv("NICKPIT_MODEL", "primary-model")
	t.Setenv("NICKPIT_MAX_CONTEXT_TOKENS", "12345")
	t.Setenv("NICKPIT_MAX_REQUEST_BYTES", "4096")
	t.Setenv("NICKPIT_MAX_TOOL_RESULT_PERCENT", "12")
	t.Setenv("NICKPIT_MAX_TOOL_CALLS", "7")
	t.Setenv("NICKPIT_MAX_DUPLICATE_TOOL_CALLS", "2")
	t.Setenv("NICKPIT_MAX_OUTPUT_RETRIES", "1")
	t.Setenv("NICKPIT_MAX_REASONING_SECONDS", "42")
	t.Setenv("NICKPIT_MAX_RATE_LIMIT_DELAY_SECONDS", "600")
	// 0 must survive: the default is 3, so a plain zero value proves the
	// companion Configured flag is set.
	t.Setenv("NICKPIT_NUDGE_COUNT", "0")
	t.Setenv("NICKPIT_MAX_FINDINGS", "5")
	t.Setenv("NICKPIT_MAX_SESSIONS", "3")
	t.Setenv("NICKPIT_DIFF_FORMAT", "git-json")

	_, profile, err := Load("", Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	checks := []struct {
		name string
		got  int
		want int
	}{
		{"max_context_tokens", profile.MaxContextTokens, 12345},
		{"max_request_bytes", profile.MaxRequestBytes, 4096},
		{"max_tool_result_percent", profile.MaxToolResultPercent, 12},
		{"max_tool_calls", profile.MaxToolCalls, 7},
		{"max_duplicate_tool_calls", profile.MaxDuplicateToolCalls, 2},
		{"max_output_retries", profile.MaxOutputRetries, 1},
		{"max_reasoning_seconds", profile.MaxReasoningSeconds, 42},
		{"max_rate_limit_delay_seconds", profile.MaxRateLimitDelaySeconds, 600},
		{"nudge_count", profile.NudgeCount, 0},
		{"max_findings", profile.MaxFindings, 5},
		{"max_sessions", profile.MaxSessions, 3},
	}
	for _, check := range checks {
		if check.got != check.want {
			t.Fatalf("%s = %d, want %d", check.name, check.got, check.want)
		}
	}
	if profile.DiffFormat != model.DiffFormatGitJson {
		t.Fatalf("diff format = %q", profile.DiffFormat)
	}
}

func TestLoadConfigOverridesBeatBudgetEnv(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "from-openrouter-env")
	t.Setenv("NICKPIT_MODEL", "primary-model")
	t.Setenv("NICKPIT_NUDGE_COUNT", "1")
	t.Setenv("NICKPIT_MAX_CONTEXT_TOKENS", "1000")
	t.Setenv("NICKPIT_DIFF_FORMAT", "git-json")

	_, profile, err := Load("", Overrides{
		NudgeCount:       new(9),
		MaxContextTokens: new(2000),
		DiffFormat:       model.DiffFormatGit,
	})
	if err != nil {
		t.Fatal(err)
	}
	if profile.NudgeCount != 9 {
		t.Fatalf("nudge count = %d, want 9", profile.NudgeCount)
	}
	if profile.MaxContextTokens != 2000 {
		t.Fatalf("max context tokens = %d, want 2000", profile.MaxContextTokens)
	}
	if profile.DiffFormat != model.DiffFormatGit {
		t.Fatalf("diff format = %q, want git", profile.DiffFormat)
	}
}

func TestLoadConfigRejectsInvalidBudgetEnv(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "from-openrouter-env")
	t.Setenv("NICKPIT_MODEL", "primary-model")
	t.Setenv("NICKPIT_MAX_FINDINGS", "lots")

	_, _, err := Load("", Overrides{})
	if err == nil || !strings.Contains(err.Error(), "NICKPIT_MAX_FINDINGS") {
		t.Fatalf("err = %v, want NICKPIT_MAX_FINDINGS parse error", err)
	}
}

func TestLoadConfigRejectsInvalidDiffFormatEnv(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "from-openrouter-env")
	t.Setenv("NICKPIT_MODEL", "primary-model")
	t.Setenv("NICKPIT_DIFF_FORMAT", "raw")

	_, _, err := Load("", Overrides{})
	if err == nil || !strings.Contains(err.Error(), "diff_format") {
		t.Fatalf("err = %v, want diff_format validation error", err)
	}
}

func TestLoadConfigProfileEnvBeatsFileActiveProfile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
active_profile: alpha
profiles:
  alpha:
    model: alpha-model
    base_url: https://alpha.test/v1
    api_key: alpha-key
  beta:
    model: beta-model
    base_url: https://beta.test/v1
    api_key: beta-key
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("NICKPIT_PROFILE", "beta")

	cfg, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ActiveProfile != "beta" || profile.Model != "beta-model" {
		t.Fatalf("active profile = %q, model = %q, want beta", cfg.ActiveProfile, profile.Model)
	}

	// An explicit --profile still wins over the environment.
	cfg, profile, err = Load(path, Overrides{Profile: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ActiveProfile != "alpha" || profile.Model != "alpha-model" {
		t.Fatalf("override active profile = %q, model = %q, want alpha", cfg.ActiveProfile, profile.Model)
	}
}

// An unknown profile name must name itself in the error, whether it arrives via
// NICKPIT_PROFILE or --profile, instead of surfacing as a missing model or base
// URL from the empty profile the lookup used to materialize.
func TestLoadConfigRejectsUnknownProfileName(t *testing.T) {
	t.Setenv("NICKPIT_MODEL", "primary-model")
	t.Setenv("NICKPIT_PROFILE", "nope")
	_, _, envErr := Load("", Overrides{})

	t.Setenv("NICKPIT_PROFILE", "")
	_, _, flagErr := Load("", Overrides{Profile: "nope"})

	for _, err := range []error{envErr, flagErr} {
		if err == nil || !strings.Contains(err.Error(), `profile "nope" not found`) {
			t.Fatalf("err = %v, want unknown profile error", err)
		}
	}
}

// A profile without a model is not usable for a review, but everything else in
// it is still normalized so commands that never call an LLM (nickpit inspect
// log/show) can run on a machine that has no LLM configured.
func TestLoadWithoutModelReturnsSentinelAndNormalizedProfile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nickpit.yaml")
	contents := strings.Join([]string{
		"profiles:",
		"  default:",
		"    gitlab_token: glpat-configured",
		"    gitlab_base_url: https://gitlab.example.com/api/v4",
		"    diff_format: git-json",
	}, "\n")
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if !errors.Is(err, ErrNoModel) {
		t.Fatalf("error = %v, want ErrNoModel", err)
	}
	if !IsMissingLLMEndpoint(err) {
		t.Fatalf("IsMissingLLMEndpoint(%v) = false", err)
	}
	if err.Error() != "config: no model specified; set model in profile or pass --model" {
		t.Fatalf("error message changed: %q", err.Error())
	}
	if profile.GitLabToken != "glpat-configured" {
		t.Fatalf("gitlab token = %q", profile.GitLabToken)
	}
	if profile.GitLabBaseURL != "https://gitlab.example.com/api/v4" {
		t.Fatalf("gitlab base url = %q", profile.GitLabBaseURL)
	}
	if profile.DiffFormat != model.DiffFormatGitJson {
		t.Fatalf("diff format = %q", profile.DiffFormat)
	}

	// A model without a base URL is the same class of error, and it too keeps
	// the normalized profile.
	bare, err := normalizeProfile(Profile{Model: "some-model", GitHubToken: "ghp-configured"})
	if !errors.Is(err, ErrNoBaseURL) {
		t.Fatalf("error = %v, want ErrNoBaseURL", err)
	}
	if bare.GitHubToken != "ghp-configured" || bare.DiffFormat != model.DiffFormatGit {
		t.Fatalf("profile not normalized: %+v", bare)
	}

	// A genuine configuration error still fails without a usable profile.
	contents = strings.Join([]string{"profiles:", "  default:", "    diff_format: bogus"}, "\n")
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err = Load(path, Overrides{})
	if err == nil || IsMissingLLMEndpoint(err) {
		t.Fatalf("error = %v, want a diff_format validation error", err)
	}
}

// gitlab_base_url is canonicalized once on load: every consumer (API client,
// session host check, the host the history provider may send a token to) must
// see the same URL instead of normalizing a user-written value again.
func TestLoadCanonicalizesGitLabBaseURL(t *testing.T) {
	tests := []struct {
		name string
		set  string
		want string
	}{
		{name: "empty falls back to gitlab.com", set: "", want: "https://gitlab.com/api/v4"},
		{name: "scheme-less host", set: "gitlab.internal", want: "https://gitlab.internal/api/v4"},
		{name: "scheme-less host with port", set: "gitlab.internal:8443", want: "https://gitlab.internal:8443/api/v4"},
		{name: "missing api path", set: "https://gitlab.internal", want: "https://gitlab.internal/api/v4"},
		{name: "trailing slash", set: "https://gitlab.internal/api/v4/", want: "https://gitlab.internal/api/v4"},
		{name: "already canonical", set: "https://gitlab.internal/api/v4", want: "https://gitlab.internal/api/v4"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("NICKPIT_MODEL", "test-model")
			t.Setenv("NICKPIT_GITLAB_BASE_URL", tt.set)
			_, profile, err := Load("", Overrides{})
			if err != nil {
				t.Fatal(err)
			}
			if profile.GitLabBaseURL != tt.want {
				t.Fatalf("gitlab base url = %q, want %q", profile.GitLabBaseURL, tt.want)
			}
		})
	}
}

func TestLoadConfigUsesConfiguredSmallProvider(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
providers:
  local:
    base_url: http://localhost:10000/v1
    api_key: primary-key
  hosted:
    base_url: https://llm.example/v1
    api_key: small-key
profiles:
  default:
    provider: local
    model: primary-model
    small:
      provider: hosted
      model: small-model
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	// The primary endpoint must stay untouched: only @small moves.
	if profile.BaseURL != "http://localhost:10000/v1" || profile.APIKey != "primary-key" {
		t.Fatalf("primary endpoint = %q/%q", profile.BaseURL, profile.APIKey)
	}
	small := EffectiveSmallProfile(profile)
	if small.Provider != "hosted" || small.BaseURL != "https://llm.example/v1" || small.APIKey != "small-key" {
		t.Fatalf("small endpoint = %q %q/%q", small.Provider, small.BaseURL, small.APIKey)
	}
	if small.Model != "small-model" {
		t.Fatalf("small model = %q", small.Model)
	}
}

func TestLoadConfigUsesSmallEndpointEnv(t *testing.T) {
	t.Setenv("NICKPIT_MODEL", "primary-model")
	t.Setenv("NICKPIT_BASE_URL", "http://localhost:10000/v1")
	t.Setenv("NICKPIT_API_KEY", "primary-key")
	t.Setenv("NICKPIT_SMALL_BASE_URL", "https://llm.example/v1")
	t.Setenv("NICKPIT_SMALL_API_KEY", "small-key")

	_, profile, err := Load("", Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.Small.BaseURL != "https://llm.example/v1" {
		t.Fatalf("small base url = %q", profile.Small.BaseURL)
	}
	if profile.Small.APIKey != "small-key" {
		t.Fatalf("small api key = %q", profile.Small.APIKey)
	}
}

// NICKPIT_SMALL_API_KEY is a plain override like every other NICKPIT_SMALL_* var,
// not the last-resort fallback NICKPIT_API_KEY is for the primary key.
func TestLoadConfigSmallAPIKeyEnvOverridesConfiguredKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: primary-model
    base_url: http://localhost:10000/v1
    api_key: primary-key
    small:
      base_url: https://llm.example/v1
      api_key: from-file
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("NICKPIT_SMALL_API_KEY", "from-env")

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.Small.APIKey != "from-env" {
		t.Fatalf("small api key = %q, want from-env", profile.Small.APIKey)
	}
}

func TestLoadConfigExpandsSmallAPIKeyEnvReferenceFromCLI(t *testing.T) {
	t.Setenv("NICKPIT_MODEL", "primary-model")
	t.Setenv("NICKPIT_BASE_URL", "http://localhost:10000/v1")
	t.Setenv("NICKPIT_API_KEY", "primary-key")
	t.Setenv("SMALL_ENDPOINT_KEY", "resolved-small-key")

	_, profile, err := Load("", Overrides{Small: SmallModelConfig{
		BaseURL: "https://llm.example/v1",
		APIKey:  "${SMALL_ENDPOINT_KEY}",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if profile.Small.APIKey != "resolved-small-key" {
		t.Fatalf("small api key = %q, want resolved-small-key", profile.Small.APIKey)
	}
}

// A small base URL given for one run, on another host than the small model's
// provider, must bring its own key: the provider's key is not sent there.
func TestLoadConfigRejectsSmallBaseURLWithoutOwnKey(t *testing.T) {
	const config = `
providers:
  local:
    base_url: http://localhost:10000/v1
    api_key: primary-key
  hosted:
    base_url: https://llm.example/v1
    api_key: hosted-key
profiles:
  default:
    provider: local
    model: primary-model
    small:
      model: small-model
  split:
    provider: local
    model: primary-model
    small:
      provider: hosted
      model: small-model
`
	tests := []struct {
		name    string
		profile string
		small   SmallModelConfig
		wantKey string
		wantErr bool
	}{
		{
			name:    "another host without a small key",
			profile: "default",
			small:   SmallModelConfig{BaseURL: "https://other.example/v1"},
			wantErr: true,
		},
		{
			name:    "another host with a small key",
			profile: "default",
			small:   SmallModelConfig{BaseURL: "https://other.example/v1", APIKey: "other-key"},
			wantKey: "other-key",
		},
		{
			name:    "the provider's own endpoint inherits the key",
			profile: "default",
			small:   SmallModelConfig{BaseURL: "http://localhost:10000/v1/"},
			wantKey: "primary-key",
		},
		{
			name:    "no small base url at all",
			profile: "default",
			wantKey: "primary-key",
		},
		{
			name:    "the small provider's own endpoint keeps its key",
			profile: "split",
			small:   SmallModelConfig{BaseURL: "https://llm.example/v1"},
			wantKey: "hosted-key",
		},
		{
			name:    "the primary endpoint is another host for a small provider",
			profile: "split",
			small:   SmallModelConfig{BaseURL: "http://localhost:10000/v1"},
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(config), 0o644); err != nil {
				t.Fatal(err)
			}
			_, profile, err := Load(path, Overrides{Profile: tc.profile, Small: tc.small})
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected an error for a small base URL on another host without its own key")
				}
				if !strings.Contains(err.Error(), "--small-api-key") {
					t.Fatalf("error = %v, want it to name --small-api-key", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := EffectiveSmallProfile(profile).APIKey; got != tc.wantKey {
				t.Fatalf("small api key = %q, want %q", got, tc.wantKey)
			}
		})
	}
}

func TestEffectiveSmallProfileCarriesEndpoint(t *testing.T) {
	profile := Profile{
		Model:   "primary-model",
		BaseURL: "http://localhost:10000/v1",
		APIKey:  "primary-key",
		SupportedModels: []ModelCapabilities{
			{Model: "small-model", Compatible: true, Response: true, Tools: true},
		},
		Small: SmallModelConfig{
			Model:   "small-model",
			BaseURL: "https://llm.example/v1",
			APIKey:  "small-key",
		},
	}
	small := EffectiveSmallProfile(profile)
	if small.BaseURL != "https://llm.example/v1" || small.APIKey != "small-key" {
		t.Fatalf("small endpoint = %q/%q", small.BaseURL, small.APIKey)
	}
	// supported_models describes the primary serving stack and is matched by model
	// name only, so it must not vouch for a foreign endpoint.
	if small.SupportedModels != nil {
		t.Fatalf("supported models = %#v, want nil for a foreign small endpoint", small.SupportedModels)
	}
	// The input profile must not be mutated.
	if len(profile.SupportedModels) != 1 {
		t.Fatalf("profile supported models = %#v, want the original entry", profile.SupportedModels)
	}
}

func TestEffectiveSmallProfileKeepsSupportedModelsOnSameEndpoint(t *testing.T) {
	profile := Profile{
		Model:   "primary-model",
		BaseURL: "http://localhost:10000/v1",
		APIKey:  "primary-key",
		SupportedModels: []ModelCapabilities{
			{Model: "small-model", Compatible: true, Response: true, Tools: true},
		},
		// Same endpoint, only a trailing slash apart: the declared capabilities of
		// this stack still apply.
		Small: SmallModelConfig{Model: "small-model", BaseURL: "http://localhost:10000/v1/"},
	}
	small := EffectiveSmallProfile(profile)
	if len(small.SupportedModels) != 1 {
		t.Fatalf("supported models = %#v, want the declared entry", small.SupportedModels)
	}
	if small.APIKey != "primary-key" {
		t.Fatalf("small api key = %q, want the inherited primary key", small.APIKey)
	}
}

func TestLoadConfigTimeBudgetScale(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    time_budget_scale: 2.5
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.TimeBudgetScale != 2.5 {
		t.Fatalf("time_budget_scale = %v, want 2.5", profile.TimeBudgetScale)
	}

	// The flag wins over the file.
	override := 4.0
	_, profile, err = Load(path, Overrides{TimeBudgetScale: &override})
	if err != nil {
		t.Fatal(err)
	}
	if profile.TimeBudgetScale != 4 {
		t.Fatalf("overridden time_budget_scale = %v, want 4", profile.TimeBudgetScale)
	}
}

// An unset knob must leave a spec as written, and a factor that cannot be honored
// has to be rejected rather than turning every cap into an expired deadline.
func TestLoadConfigTimeBudgetScaleDefaultAndValidation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("profiles:\n  default:\n    model: test-model\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.TimeBudgetScale != DefaultTimeBudgetScale {
		t.Fatalf("default time_budget_scale = %v, want %v", profile.TimeBudgetScale, DefaultTimeBudgetScale)
	}
	for _, bad := range []float64{0, -1, math.Inf(1), math.Inf(-1), math.NaN()} {
		value := bad
		if _, _, err := Load(path, Overrides{TimeBudgetScale: &value}); err == nil {
			t.Fatalf("factor %v was accepted", bad)
		}
	}
}

// Zero is the trap: applyProfileDefaults runs before validation, so without the
// Configured companion it would rewrite a deliberate 0 to the default and the
// validation above could never see it. A silent no-op is the wrong answer for a
// CLI where --concurrency 0 means "unlimited" and nudge_count 0 means "disabled".
func TestLoadConfigTimeBudgetScaleRejectsAnExplicitZero(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(`
profiles:
  default:
    model: test-model
    time_budget_scale: 0
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Load(path, Overrides{}); err == nil {
		t.Fatal("time_budget_scale: 0 in the file was accepted")
	}

	// mergeProfiles layers a file's profile over whatever the base already holds,
	// so it has to carry the Configured companion too: a base with a usable factor
	// would otherwise swallow an explicit 0 through the `!= 0` fallback.
	merged := mergeProfiles(
		Profile{Model: "test-model", TimeBudgetScale: 2},
		Profile{TimeBudgetScale: 0, TimeBudgetScaleConfigured: true},
	)
	if merged.TimeBudgetScale != 0 || !merged.TimeBudgetScaleConfigured {
		t.Fatalf("merged time_budget_scale = %v (configured=%t), want an explicit 0",
			merged.TimeBudgetScale, merged.TimeBudgetScaleConfigured)
	}
	if _, err := normalizeProfile(merged); err == nil {
		t.Fatal("merged time_budget_scale: 0 was accepted")
	}
}
