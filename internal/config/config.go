package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/dgrieser/nickpit/internal/model"
	fjscm "github.com/dgrieser/nickpit/internal/scm/forgejo"
	glscm "github.com/dgrieser/nickpit/internal/scm/gitlab"
	"github.com/dgrieser/nickpit/internal/toollimits"
	"github.com/dgrieser/nickpit/mappings"
	"gopkg.in/yaml.v3"
)

const (
	DefaultProfileName          = "default"
	DefaultFallbackProfileName  = "openrouter"
	DefaultMaxContextToken      = 240000
	DefaultMaxToolResultPercent = 10
	DefaultMaxOutputRetries     = 5
	DefaultMaxReasoningSeconds  = 300
	// DefaultTimeBudgetScale leaves a workflow spec's time budgets as written.
	DefaultTimeBudgetScale          = 1.0
	DefaultMaxRateLimitDelaySeconds = 300
	DefaultNudgeCount               = 3
	DefaultConfigPath               = ".nickpit.yaml"
	DefaultReasoningEffort          = "high"
	DefaultGitHubTokenRef           = "${NICKPIT_GITHUB_TOKEN}" //nolint:gosec // G101: a reference to an environment variable, not a credential
	DefaultGitLabTokenRef           = "${NICKPIT_GITLAB_TOKEN}" //nolint:gosec // G101: a reference to an environment variable, not a credential
	DefaultGitLabBaseURLRef         = "${NICKPIT_GITLAB_BASE_URL}"
	DefaultForgejoTokenRef          = "${NICKPIT_FORGEJO_TOKEN}" //nolint:gosec // G101: a reference to an environment variable, not a credential
	DefaultForgejoBaseURLRef        = "${NICKPIT_FORGEJO_BASE_URL}"
	// DefaultAssetBaseURL is where the published-review badge SVGs are served.
	// The Pages workflow deploys the repo's assets/ directory here.
	DefaultAssetBaseURL = "https://dgrieser.github.io/nickpit/"
)

var envReferencePattern = regexp.MustCompile(`^\$(?:([A-Za-z_][A-Za-z0-9_]*)|\{([A-Za-z_][A-Za-z0-9_]*)\})$`)

type Config struct {
	ActiveProfile string              `yaml:"active_profile"`
	Providers     map[string]Provider `yaml:"providers"`
	Profiles      map[string]Profile  `yaml:"profiles"`
	// Notices collects what loading the config changed without being asked,
	// such as a config file migrated to the providers layout. The CLI prints
	// them.
	Notices []string `yaml:"-"`
}

// Provider is an LLM endpoint: where requests go, the key they carry, and what
// is known about the models the endpoint serves. Profiles name a provider
// instead of an endpoint, so several profiles and the small model of any of
// them share one description of it.
type Provider struct {
	BaseURL string `yaml:"base_url"`
	APIKey  string `yaml:"api_key"`
	// Models are the models whose capabilities and request settings are known
	// in advance. A model that is not listed still works; it is probed.
	Models []ModelCapabilities `yaml:"models"`
	// APIKeyConfigured marks an api_key written in the config file, also an
	// empty one.
	APIKeyConfigured bool `yaml:"-"`
}

type Profile struct {
	// Provider names the entry of Config.Providers the profile runs on. It is
	// required: the endpoint, its key and the known models come from there.
	Provider string           `yaml:"provider"`
	Model    string           `yaml:"model"`
	Small    SmallModelConfig `yaml:"small"`
	// BaseURL, APIKey and SupportedModels are what the provider gives the
	// profile, filled in when the config is loaded. They are not config file
	// keys. --base-url / --api-key and their NICKPIT_* variables override the
	// first two for one run.
	BaseURL                   string                 `yaml:"-"`
	APIKey                    string                 `yaml:"-"`
	SupportedModels           []ModelCapabilities    `yaml:"-"`
	MaxTokens                 *int                   `yaml:"max_tokens"`
	Temperature               *float64               `yaml:"temperature"`
	TopP                      *float64               `yaml:"top_p"`
	TopK                      *int                   `yaml:"top_k"`
	MinP                      *float64               `yaml:"min_p"`
	PresencePenalty           *float64               `yaml:"presence_penalty"`
	RepetitionPenalty         *float64               `yaml:"repetition_penalty"`
	ExtraBody                 map[string]any         `yaml:"extra_body"`
	DisableJSONResponseFormat bool                   `yaml:"disable_json_response_format"`
	IncludePaths              []string               `yaml:"include_paths"`
	ExcludePaths              []string               `yaml:"exclude_paths"`
	IncludeContent            []string               `yaml:"include_content"`
	ExcludeContent            []string               `yaml:"exclude_content"`
	StyleGuides               []model.StyleGuideSpec `yaml:"styleguides"`
	DisableStyleGuides        []string               `yaml:"disable_styleguides"`
	ProjectContext            []string               `yaml:"project_context"`
	DisableProjectContext     bool                   `yaml:"disable_project_context"`
	DiffFormat                model.DiffFormat       `yaml:"diff_format"`
	MaxContextTokens          int                    `yaml:"max_context_tokens"`
	MaxRequestBytes           int                    `yaml:"max_request_bytes"`
	MaxToolResultPercent      int                    `yaml:"max_tool_result_percent"`
	MaxToolCalls              int                    `yaml:"max_tool_calls"`
	MaxDuplicateToolCalls     int                    `yaml:"max_duplicate_tool_calls"`
	MaxOutputRetries          int                    `yaml:"max_output_retries"`
	MaxReasoningSeconds       int                    `yaml:"max_reasoning_seconds"`
	MaxRateLimitDelaySeconds  int                    `yaml:"max_rate_limit_delay_seconds"`
	NudgeCount                int                    `yaml:"nudge_count"`
	ForceAllNudges            bool                   `yaml:"force_all_nudges"`
	MaxFindings               int                    `yaml:"max_findings"`
	MaxSessions               int                    `yaml:"max_sessions"`
	DisablePatchSummary       bool                   `yaml:"disable_patch_summary"`
	DisableSuggestions        bool                   `yaml:"disable_suggestions"`
	DisableWorkflowTimeBudget bool                   `yaml:"disable_workflow_time_budget"`
	// TimeBudgetScale multiplies every absolute time_budget.max_seconds a workflow
	// spec declares, so a run can be given more (or less) wall clock without
	// editing the spec. Relative shares (weight) and percentages
	// (speedup_threshold) are unaffected. 1 keeps the spec as written.
	TimeBudgetScale                    float64 `yaml:"time_budget_scale"`
	ReasoningEffort                    string  `yaml:"reasoning_effort"`
	Workdir                            string  `yaml:"workdir"`
	GitHubToken                        string  `yaml:"github_token"`
	GitLabToken                        string  `yaml:"gitlab_token"`
	GitLabBaseURL                      string  `yaml:"gitlab_base_url"`
	ForgejoToken                       string  `yaml:"forgejo_token"`
	ForgejoBaseURL                     string  `yaml:"forgejo_base_url"`
	AssetBaseURL                       string  `yaml:"asset_base_url"`
	MaxContextTokensConfigured         bool    `yaml:"-"`
	MaxRequestBytesConfigured          bool    `yaml:"-"`
	MaxToolResultPercentConfigured     bool    `yaml:"-"`
	APIKeyConfigured                   bool    `yaml:"-"`
	MaxToolCallsConfigured             bool    `yaml:"-"`
	MaxDuplicateToolCallsConfigured    bool    `yaml:"-"`
	MaxOutputRetriesConfigured         bool    `yaml:"-"`
	MaxReasoningSecondsConfigured      bool    `yaml:"-"`
	MaxRateLimitDelaySecondsConfigured bool    `yaml:"-"`
	NudgeCountConfigured               bool    `yaml:"-"`
	MaxFindingsConfigured              bool    `yaml:"-"`
	MaxSessionsConfigured              bool    `yaml:"-"`
	TimeBudgetScaleConfigured          bool    `yaml:"-"`
	// derived and derivedEffort hold what the profile did not set itself and
	// resolveKnownSettings filled in: the request settings known for Model at
	// the effort in use, and the effort Model runs at by default (or the
	// general default). They follow the model and the effort, so a change of
	// either replaces them, while explicit settings stay.
	derived       ModelSettings
	derivedEffort string
	// reasoningEffortExplicit marks an effort set by WithReasoningEffort, which
	// may be empty. Without it an empty effort means "not set".
	reasoningEffortExplicit bool
}

// SmallModelConfig holds the model configuration workflow steps select with
// model: "@small". Unset fields fall back to the profile's primary values —
// including the provider, so a small model on the same endpoint names none. A
// Provider of its own puts the small model on a second LLM endpoint, with that
// provider's key and known models.
type SmallModelConfig struct {
	Provider string `yaml:"provider"`
	Model    string `yaml:"model"`
	// BaseURL and APIKey are not config file keys: they hold --small-base-url /
	// --small-api-key and their NICKPIT_SMALL_* variables, which override the
	// endpoint of the small model's provider for one run. A BaseURL that
	// differs from that endpoint requires its own APIKey (validated in
	// normalizeProfile), so the provider's key is never sent to another host.
	BaseURL           string         `yaml:"-"`
	APIKey            string         `yaml:"-"`
	MaxTokens         *int           `yaml:"max_tokens"`
	Temperature       *float64       `yaml:"temperature"`
	TopP              *float64       `yaml:"top_p"`
	TopK              *int           `yaml:"top_k"`
	MinP              *float64       `yaml:"min_p"`
	PresencePenalty   *float64       `yaml:"presence_penalty"`
	RepetitionPenalty *float64       `yaml:"repetition_penalty"`
	ExtraBody         map[string]any `yaml:"extra_body"`
	ReasoningEffort   string         `yaml:"reasoning_effort"`
	// own is the provider the small model runs on when Provider names another
	// one than the profile's. bindProviders fills it.
	own boundProvider
}

// boundProvider is a provider as bound to a small model that names its own.
type boundProvider struct {
	bound   bool
	BaseURL string
	APIKey  string
	Models  []ModelCapabilities
}

type ModelCapabilities struct {
	Model        string                `json:"model" yaml:"model"`
	Compatible   bool                  `json:"compatible" yaml:"compatible"`
	Response     bool                  `json:"response" yaml:"response"`
	Reasoning    ReasoningCapabilities `json:"reasoning" yaml:"reasoning"`
	Tools        bool                  `json:"tools" yaml:"tools"`
	JSONSchema   *bool                 `json:"json_schema,omitempty" yaml:"json_schema,omitempty"`
	JSONResponse *bool                 `json:"json_response,omitempty" yaml:"json_response,omitempty"`
	// ToolsJSONSchema reports whether tool calling works with the json_schema
	// response format active in the same request; nil = never probed.
	ToolsJSONSchema *bool `json:"tools_json_schema,omitempty" yaml:"tools_json_schema,omitempty"`
	// DefaultEffort is the reasoning effort the model runs at when none is
	// chosen. Settings are the request settings known for the model, by effort.
	// Both are configuration, not probe results, so the capability cache does
	// not store them.
	DefaultEffort string          `json:"-" yaml:"default_effort,omitempty"`
	Settings      []KnownSettings `json:"-" yaml:"settings,omitempty"`
}

// KnownSettings are the request settings known for a model at the listed
// reasoning efforts; without Efforts, at every effort no other entry lists.
//
// The entries belong to a model of a provider, so the settings are known for
// the combination of provider, model and effort. Choosing a provider, a model
// and an effort is then enough: the known settings are the defaults, below
// every setting given explicitly in the profile, in its small block, in the
// environment or by a flag.
type KnownSettings struct {
	Efforts       []string `yaml:"efforts,omitempty"`
	ModelSettings `yaml:",inline"`
}

// ModelSettings are the request settings that depend on the model and on the
// effort it runs at.
type ModelSettings struct {
	MaxTokens         *int           `yaml:"max_tokens,omitempty"`
	Temperature       *float64       `yaml:"temperature,omitempty"`
	TopP              *float64       `yaml:"top_p,omitempty"`
	TopK              *int           `yaml:"top_k,omitempty"`
	MinP              *float64       `yaml:"min_p,omitempty"`
	PresencePenalty   *float64       `yaml:"presence_penalty,omitempty"`
	RepetitionPenalty *float64       `yaml:"repetition_penalty,omitempty"`
	ExtraBody         map[string]any `yaml:"extra_body,omitempty"`
}

type ReasoningCapabilities struct {
	Traces  bool     `json:"traces" yaml:"traces"`
	Efforts []string `json:"efforts" yaml:"efforts"`
}

type Overrides struct {
	Profile string
	// Provider and Small.Provider select another provider than the profile
	// names (--provider, --small-provider).
	Provider                  string
	Model                     string
	Small                     SmallModelConfig
	BaseURL                   string
	APIKey                    string
	MaxTokens                 *int
	Temperature               *float64
	TopP                      *float64
	TopK                      *int
	MinP                      *float64
	PresencePenalty           *float64
	RepetitionPenalty         *float64
	ExtraBody                 map[string]any
	DisableJSONResponseFormat bool
	IncludePaths              *[]string
	ExcludePaths              *[]string
	IncludeContent            *[]string
	ExcludeContent            *[]string
	// StyleGuides and DisableStyleGuides are plain slices, not *[]string like
	// the filter lists: CLI values append to the profile's list, so nil and
	// empty behave identically.
	StyleGuides               []string
	DisableStyleGuides        []string
	ProjectContext            []string
	DisableProjectContext     bool
	DiffFormat                model.DiffFormat
	MaxContextTokens          *int
	MaxRequestBytes           *int
	MaxToolResultPercent      *int
	ToolCalls                 *int
	DuplicateToolCalls        *int
	OutputRetries             *int
	ReasoningSeconds          *int
	RateLimitDelaySeconds     *int
	NudgeCount                *int
	ForceAllNudges            bool
	MaxFindings               *int
	MaxSessions               *int
	DisablePatchSummary       bool
	DisableSuggestions        bool
	DisableWorkflowTimeBudget bool
	TimeBudgetScale           *float64
	ReasoningEffort           string
	Workdir                   string
	// ForgeTokens and ForgeBaseURLs carry the --<mode>-token and
	// --<mode>-base-url flags, keyed by the platform's ReviewMode.
	ForgeTokens   map[model.ReviewMode]string
	ForgeBaseURLs map[model.ReviewMode]string
}

type defaultProvider struct {
	name     string
	provider Provider
}

// defaultProviders are the built-in LLM endpoints. A config file overlays one
// by its name, see mergeProviders.
var defaultProviders = []defaultProvider{
	{
		name: DefaultFallbackProfileName,
		provider: Provider{ //nolint:gosec // G101: a reference to an environment variable, not a credential
			BaseURL: "https://openrouter.ai/api/v1",
			APIKey:  "$OPENROUTER_API_KEY",
		},
	},
	{
		name: "mittwald",
		provider: Provider{ //nolint:gosec // G101: a reference to an environment variable, not a credential
			BaseURL: "https://llm.aihosting.mittwald.de/v1",
			APIKey:  "$MITTWALD_LLM_API_KEY",
			// What is known about the models of this provider: the capabilities,
			// so the serving stack is not re-probed on every fresh cache, and
			// the request settings per reasoning effort. Choosing a model and
			// an effort is enough, the settings follow; the profile itself sets
			// none of them for that reason. The values are the ones the
			// mittwald documentation gives for each model.
			Models: []ModelCapabilities{
				{
					Model:      "DeepSeek-V4.1-Flash-1017",
					Compatible: true,
					Response:   true,
					Reasoning: ReasoningCapabilities{
						Traces: true,
						// The endpoint also takes "medium" and "minimal", but
						// serves them as "high" and "low": listing them would
						// make the effort fallback repeat the same request.
						// "none" turns thinking off, but the model then
						// garbles the model check's bare "Reply exactly with
						// ..." prompt, so the check does not pass it.
						Efforts: []string{"high", "low"},
					},
					Tools:           true,
					JSONSchema:      new(true),
					JSONResponse:    new(true),
					ToolsJSONSchema: new(false),
					DefaultEffort:   "high",
					Settings: []KnownSettings{
						{
							Temperature: new(1.0),
							TopP:        new(1.0),
						},
					},
				},
				{
					Model:      "Qwen3.8-27B-NVFP4",
					Compatible: true,
					Response:   true,
					Reasoning: ReasoningCapabilities{
						Traces:  true,
						Efforts: []string{"xhigh", "high", "medium", "low", "none"},
					},
					Tools:           true,
					JSONSchema:      new(true),
					JSONResponse:    new(true),
					ToolsJSONSchema: new(false),
					DefaultEffort:   "xhigh",
					Settings: []KnownSettings{
						{
							Efforts:           []string{"xhigh", "high", "medium", "low"},
							Temperature:       new(1.0),
							TopP:              new(0.95),
							TopK:              new(20),
							MinP:              new(0.0),
							PresencePenalty:   new(0.0),
							RepetitionPenalty: new(1.0),
						},
						{
							// Thinking off. Only enable_thinking turns it off;
							// the server defaults are the thinking-mode values.
							Efforts:           []string{"none"},
							Temperature:       new(0.7),
							TopP:              new(0.8),
							TopK:              new(20),
							MinP:              new(0.0),
							PresencePenalty:   new(1.5),
							RepetitionPenalty: new(1.0),
							ExtraBody: map[string]any{
								"chat_template_kwargs": map[string]any{
									"enable_thinking": false,
								},
							},
						},
					},
				},
				{
					Model:      "Qwen3.6-35B-A3B-FP8",
					Compatible: true,
					Response:   true,
					Reasoning: ReasoningCapabilities{
						Traces:  false,
						Efforts: []string{"none"},
					},
					Tools:           true,
					JSONSchema:      new(true),
					JSONResponse:    new(true),
					ToolsJSONSchema: new(false),
					DefaultEffort:   "none",
					Settings: []KnownSettings{
						{
							Efforts:           []string{"none"},
							Temperature:       new(0.7),
							TopP:              new(1.0),
							TopK:              new(40),
							MinP:              new(0.0),
							PresencePenalty:   new(2.0),
							RepetitionPenalty: new(1.0),
							ExtraBody: map[string]any{
								"chat_template_kwargs": map[string]any{
									"enable_thinking": false,
								},
							},
						},
					},
				},
			},
		},
	},
	{
		name: "mistral",
		provider: Provider{ //nolint:gosec // G101: a reference to an environment variable, not a credential
			BaseURL: "https://api.mistral.ai/v1",
			APIKey:  "$MISTRAL_API_KEY",
		},
	},
	{
		name: "deepseek",
		provider: Provider{ //nolint:gosec // G101: a reference to an environment variable, not a credential
			BaseURL: "https://api.deepseek.com",
			APIKey:  "$DEEPSEEK_API_KEY",
		},
	},
	{
		name: "alibaba-cloud",
		provider: Provider{ //nolint:gosec // G101: a reference to an environment variable, not a credential
			BaseURL: "https://dashscope-intl.aliyuncs.com/compatible-mode/v1",
			APIKey:  "$DASHSCOPE_API_KEY",
		},
	},
	{
		name: "nvidia",
		provider: Provider{ //nolint:gosec // G101: a reference to an environment variable, not a credential
			BaseURL: "https://integrate.api.nvidia.com/v1",
			APIKey:  "$NVIDIA_API_KEY",
		},
	},
}

type defaultProfile struct {
	name    string
	profile Profile
}

var defaultProfiles = []defaultProfile{
	{
		name: DefaultProfileName,
		profile: Profile{
			Provider: DefaultFallbackProfileName,
		},
	},
	{
		name: "mittwald",
		profile: Profile{
			Provider: "mittwald",
			Model:    "DeepSeek-V4.1-Flash-1017",
			// The profile names models and one effort only: the request
			// settings are the ones the provider knows for them.
			Small: SmallModelConfig{
				Model:           "Qwen3.8-27B-NVFP4",
				ReasoningEffort: "none",
			},
		},
	},
	{
		name: "mistral",
		profile: Profile{
			Provider: "mistral",
			Model:    "mistral-small-latest",
		},
	},
	{
		name: "deepseek",
		profile: Profile{
			Provider: "deepseek",
			Model:    "deepseek-v4-flash",
		},
	},
	{
		name: "alibaba-cloud",
		profile: Profile{
			Provider: "alibaba-cloud",
			Model:    "qwen-plus",
		},
	},
	{
		name: "nvidia",
		profile: Profile{
			Provider:  "nvidia",
			MaxTokens: new(16384),
		},
	},
}

// DefaultConfig returns the built-in providers and profiles, each profile
// already bound to its provider.
func DefaultConfig() *Config {
	providers := make(map[string]Provider, len(defaultProviders))
	for _, entry := range defaultProviders {
		providers[entry.name] = cloneProvider(entry.provider)
	}
	profiles := make(map[string]Profile, len(defaultProfiles))
	for _, entry := range defaultProfiles {
		profiles[entry.name] = cloneProfile(entry.profile)
	}
	cfg := &Config{
		ActiveProfile: DefaultProfileName,
		Providers:     providers,
		Profiles:      profiles,
	}
	bindAllProfiles(cfg)
	return cfg
}

func cloneProfile(profile Profile) Profile {
	if profile.MaxTokens != nil {
		value := *profile.MaxTokens
		profile.MaxTokens = &value
	}
	if profile.Temperature != nil {
		value := *profile.Temperature
		profile.Temperature = &value
	}
	if profile.TopP != nil {
		value := *profile.TopP
		profile.TopP = &value
	}
	if profile.TopK != nil {
		value := *profile.TopK
		profile.TopK = &value
	}
	if profile.MinP != nil {
		value := *profile.MinP
		profile.MinP = &value
	}
	if profile.PresencePenalty != nil {
		value := *profile.PresencePenalty
		profile.PresencePenalty = &value
	}
	if profile.RepetitionPenalty != nil {
		value := *profile.RepetitionPenalty
		profile.RepetitionPenalty = &value
	}
	profile.ExtraBody = cloneMap(profile.ExtraBody)
	profile.Small = cloneSmallModelConfig(profile.Small)
	profile.SupportedModels = cloneSupportedModels(profile.SupportedModels)
	profile.derived = cloneModelSettings(profile.derived)
	profile.IncludePaths = slices.Clone(profile.IncludePaths)
	profile.ExcludePaths = slices.Clone(profile.ExcludePaths)
	profile.IncludeContent = slices.Clone(profile.IncludeContent)
	profile.ExcludeContent = slices.Clone(profile.ExcludeContent)
	profile.StyleGuides = slices.Clone(profile.StyleGuides)
	profile.DisableStyleGuides = slices.Clone(profile.DisableStyleGuides)
	profile.ProjectContext = slices.Clone(profile.ProjectContext)
	return profile
}

func cloneSmallModelConfig(small SmallModelConfig) SmallModelConfig {
	if small.MaxTokens != nil {
		value := *small.MaxTokens
		small.MaxTokens = &value
	}
	if small.Temperature != nil {
		value := *small.Temperature
		small.Temperature = &value
	}
	if small.TopP != nil {
		value := *small.TopP
		small.TopP = &value
	}
	if small.TopK != nil {
		value := *small.TopK
		small.TopK = &value
	}
	if small.MinP != nil {
		value := *small.MinP
		small.MinP = &value
	}
	if small.PresencePenalty != nil {
		value := *small.PresencePenalty
		small.PresencePenalty = &value
	}
	if small.RepetitionPenalty != nil {
		value := *small.RepetitionPenalty
		small.RepetitionPenalty = &value
	}
	small.ExtraBody = cloneMap(small.ExtraBody)
	small.own.Models = cloneSupportedModels(small.own.Models)
	return small
}

func mergeSmallModelConfig(base, override SmallModelConfig) SmallModelConfig {
	if override.Provider != "" {
		base.Provider = override.Provider
	}
	if override.Model != "" {
		base.Model = override.Model
	}
	if override.BaseURL != "" {
		base.BaseURL = override.BaseURL
	}
	if override.APIKey != "" {
		base.APIKey = override.APIKey
	}
	if override.MaxTokens != nil {
		base.MaxTokens = override.MaxTokens
	}
	if override.Temperature != nil {
		base.Temperature = override.Temperature
	}
	if override.TopP != nil {
		base.TopP = override.TopP
	}
	if override.TopK != nil {
		base.TopK = override.TopK
	}
	if override.MinP != nil {
		base.MinP = override.MinP
	}
	if override.PresencePenalty != nil {
		base.PresencePenalty = override.PresencePenalty
	}
	if override.RepetitionPenalty != nil {
		base.RepetitionPenalty = override.RepetitionPenalty
	}
	if override.ExtraBody != nil {
		base.ExtraBody = override.ExtraBody
	}
	if override.ReasoningEffort != "" {
		base.ReasoningEffort = override.ReasoningEffort
	}
	return base
}

// EffectiveSmallProfile flattens a profile's small config onto the profile, so
// every consumer sees one ordinary Profile for the "@small" model. Unset small
// fields keep the primary value.
//
// The small config may name its own provider. The flattened profile then runs
// on that provider's endpoint with that provider's key, and what is known about
// models is what that provider knows: capabilities and request settings belong
// to a model on an endpoint, and are matched by model name only
// (modelcheck.FindProfileCapabilityFor), so the primary provider's list must
// not answer for another endpoint. The same holds for a small base URL given
// for one run that differs from the provider's.
//
// When the small model is another model, runs at another effort, or runs on
// another provider, the settings derived for the primary model are therefore
// taken out again, and those known for the small model at its effort apply in
// their place. The small block and the settings the profile gives explicitly
// outrank both.
func EffectiveSmallProfile(profile Profile) Profile {
	profile = cloneProfile(profile)
	small := profile.Small
	if small.own.bound {
		profile.Provider = small.Provider
		profile.BaseURL = small.own.BaseURL
		profile.APIKey = small.own.APIKey
		profile.SupportedModels = cloneSupportedModels(small.own.Models)
	}
	if small.BaseURL != "" {
		overrideProfileBaseURL(&profile, small.BaseURL)
	}
	if small.APIKey != "" {
		profile.APIKey = small.APIKey
	}
	if small.Model != "" {
		profile.Model = small.Model
	}
	if small.ReasoningEffort != "" {
		profile = profile.WithReasoningEffort(small.ReasoningEffort)
	} else {
		profile = resolveKnownSettings(profile, false)
	}
	return profile.WithSettings(ModelSettings{
		MaxTokens:         small.MaxTokens,
		Temperature:       small.Temperature,
		TopP:              small.TopP,
		TopK:              small.TopK,
		MinP:              small.MinP,
		PresencePenalty:   small.PresencePenalty,
		RepetitionPenalty: small.RepetitionPenalty,
		ExtraBody:         small.ExtraBody,
	})
}

func cloneSupportedModels(models []ModelCapabilities) []ModelCapabilities {
	if models == nil {
		return nil
	}
	cloned := make([]ModelCapabilities, len(models))
	for i, model := range models {
		cloned[i] = model
		cloned[i].Reasoning.Efforts = append([]string(nil), model.Reasoning.Efforts...)
		if model.JSONSchema != nil {
			value := *model.JSONSchema
			cloned[i].JSONSchema = &value
		}
		if model.JSONResponse != nil {
			value := *model.JSONResponse
			cloned[i].JSONResponse = &value
		}
		if model.ToolsJSONSchema != nil {
			value := *model.ToolsJSONSchema
			cloned[i].ToolsJSONSchema = &value
		}
		cloned[i].Settings = cloneKnownSettings(model.Settings)
	}
	return cloned
}

func cloneMap(value map[string]any) map[string]any {
	if value == nil {
		return nil
	}
	cloned := make(map[string]any, len(value))
	for key, item := range value {
		cloned[key] = cloneValue(item)
	}
	return cloned
}

func cloneValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		return cloneMap(typed)
	case []any:
		cloned := make([]any, len(typed))
		for i, item := range typed {
			cloned[i] = cloneValue(item)
		}
		return cloned
	default:
		return typed
	}
}

// ErrNoModel and ErrNoBaseURL report a profile that cannot drive an LLM. They
// are returned together with an otherwise fully normalized profile, so a
// command that never calls an LLM (nickpit inspect log/show, which only needs
// the SCM credentials and the diff format) can tolerate them via errors.Is
// while every genuine configuration error still fails the run.
var (
	ErrNoModel    = errors.New("config: no model specified; set model in profile or pass --model")
	ErrNoBaseURL  = errors.New("config: no base URL specified; set base_url in the profile's provider or pass --base-url")
	ErrNoProvider = errors.New("config: no provider specified; set provider in profile or pass --provider")
	// ErrNoSmallBaseURL reports a small model whose own provider has no
	// endpoint, so that "@small" steps could not send a request.
	ErrNoSmallBaseURL = errors.New("config: the provider of the small model has no base URL; set base_url in that provider or pass --small-base-url")
)

// IsMissingLLMEndpoint reports whether err only says that no LLM endpoint is
// configured, leaving the rest of the profile usable.
func IsMissingLLMEndpoint(err error) bool {
	return errors.Is(err, ErrNoModel) || errors.Is(err, ErrNoBaseURL) || errors.Is(err, ErrNoProvider) || errors.Is(err, ErrNoSmallBaseURL)
}

func Load(path string, overrides Overrides) (*Config, Profile, error) {
	cfg := DefaultConfig()
	// An empty path means the implicit default lookup: a missing
	// DefaultConfigPath is fine and the run proceeds on built-in defaults. A
	// non-empty path was requested explicitly (--config / NICKPIT_CONFIG), so
	// a missing file must fail loudly instead of silently running on defaults.
	explicit := path != ""
	if !explicit {
		path = DefaultConfigPath
	}

	found, err := loadFile(cfg, path)
	if err != nil {
		return nil, Profile{}, err
	}
	if explicit && !found {
		return nil, Profile{}, fmt.Errorf("config: file not found: %s", path)
	}

	activeProfile := cfg.ActiveProfile
	// NICKPIT_PROFILE sits between the config file and --profile: an ambient
	// environment can retarget a committed active_profile, an explicit flag
	// still wins over both.
	if value := strings.TrimSpace(os.Getenv("NICKPIT_PROFILE")); value != "" {
		activeProfile = value
	}
	if overrides.Profile != "" {
		activeProfile = overrides.Profile
	}
	if activeProfile == "" {
		activeProfile = DefaultProfileName
	}
	resolvedProfile := resolveProfileName(cfg, activeProfile)
	// Check existence before applyEnv: applyEnv writes the profile back into the
	// map, which would materialize an unknown name as an empty profile and
	// report a misspelled --profile / NICKPIT_PROFILE as a missing model or base
	// URL instead of the name that was never defined.
	profile, err := ResolveProfile(cfg, resolvedProfile)
	if err != nil {
		return nil, Profile{}, err
	}
	// The provider is chosen first, by name, and bound before any value-level
	// override: --base-url and --api-key then override the endpoint of the
	// provider that is actually in use.
	profile = selectProviders(profile, overrides)
	profile, providerErr := bindProviders(cfg.Providers, profile)
	if providerErr != nil && !errors.Is(providerErr, ErrNoProvider) {
		return nil, Profile{}, fmt.Errorf("config: profile %q: %w", activeProfile, providerErr)
	}
	cfg.Profiles[resolvedProfile] = profile
	if err := applyEnv(cfg, resolvedProfile); err != nil {
		return nil, Profile{}, err
	}

	profile, err = applyOverrides(cfg.Profiles[resolvedProfile], overrides)
	if err != nil && !IsMissingLLMEndpoint(err) {
		return nil, Profile{}, err
	}
	// A profile without a provider has no LLM endpoint at all, which says more
	// than the missing model or base URL that follows from it.
	if providerErr != nil {
		err = fmt.Errorf("config: profile %q: %w", activeProfile, providerErr)
	}
	cfg.ActiveProfile = activeProfile
	cfg.Profiles[activeProfile] = profile
	// err is nil or endpoint-only here; a caller that needs an LLM still aborts
	// on it, one that does not can keep the normalized profile.
	return cfg, profile, err
}

func resolveProfileName(cfg *Config, name string) string {
	if name == DefaultFallbackProfileName {
		if _, ok := cfg.Profiles[name]; !ok {
			return DefaultProfileName
		}
	}
	return name
}

func loadFile(cfg *Config, path string) (bool, error) {
	data, err := os.ReadFile(path) //nolint:gosec // G304: the configuration path the operator chose
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("config: reading %s: %w", path, err)
	}

	// A file from before providers is migrated as it is written, with its
	// ${VAR} references intact, and replaced on disk. One whose profiles take
	// shape only after the references are expanded, whose layout would depend
	// on what a variable holds today, or whose profiles share keys through
	// anchors, is migrated for this run only.
	rewritten := false
	notRewritten := "those keys appear only after ${VAR} expansion"
	var manual *manualMigration
	migrated, changed, err := migrateLegacyConfig(data, true)
	switch {
	case errors.As(err, &manual):
		notRewritten = manual.Error() + "; move the endpoints to providers by hand"
	case err != nil:
		return false, fmt.Errorf("config: migrating %s: %w", path, err)
	case changed:
		cfg.Notices = append(cfg.Notices, rewriteMigratedConfig(path, data, migrated))
		data = migrated
		rewritten = true
	}
	expanded := []byte(os.ExpandEnv(string(data)))
	migrated, changed, err = migrateLegacyConfig(expanded, false)
	if err != nil {
		return false, fmt.Errorf("config: migrating %s: %w", path, err)
	}
	if changed {
		expanded = migrated
		if !rewritten {
			cfg.Notices = append(cfg.Notices, fmt.Sprintf("config: %s keeps base_url, api_key or supported_models in a profile; they moved to providers. The file was read as migrated but not rewritten: %s", path, notRewritten))
		}
	}

	var root yaml.Node
	if err := yaml.Unmarshal(expanded, &root); err != nil {
		return false, fmt.Errorf("config: parsing %s: %w", path, err)
	}
	if len(root.Content) == 0 {
		return true, nil
	}

	var fileCfg Config
	if err := root.Content[0].Decode(&fileCfg); err != nil {
		return false, fmt.Errorf("config: parsing %s: %w", path, err)
	}
	if err := markConfiguredFields(root.Content[0], &fileCfg); err != nil {
		return false, fmt.Errorf("config: parsing %s: %w", path, err)
	}

	if fileCfg.ActiveProfile != "" {
		cfg.ActiveProfile = fileCfg.ActiveProfile
	}
	for name, provider := range fileCfg.Providers {
		cfg.Providers[name] = mergeProviders(cfg.Providers[name], provider)
	}
	for name, profile := range fileCfg.Profiles {
		base := cfg.Profiles[name]
		cfg.Profiles[name] = mergeProfiles(base, profile)
	}
	// The file may have changed a provider or the provider a profile names.
	bindAllProfiles(cfg)
	return true, nil
}

func applyEnv(cfg *Config, profileName string) error {
	profile := cfg.Profiles[profileName]
	if value := os.Getenv("NICKPIT_MODEL"); value != "" {
		profile.Model = value
	}
	if value := os.Getenv("NICKPIT_SMALL_MODEL"); value != "" {
		profile.Small.Model = value
	}
	// Both small endpoint vars are plain overrides, like every other
	// NICKPIT_SMALL_* var — unlike NICKPIT_API_KEY, which is a last resort that
	// only fills an unset primary key.
	if value := os.Getenv("NICKPIT_SMALL_BASE_URL"); value != "" {
		profile.Small.BaseURL = value
	}
	if value := os.Getenv("NICKPIT_SMALL_API_KEY"); value != "" {
		profile.Small.APIKey = value
	}
	if value := os.Getenv("NICKPIT_SMALL_REASONING_EFFORT"); value != "" {
		profile.Small.ReasoningEffort = value
	}
	if value := os.Getenv("NICKPIT_REASONING_EFFORT"); value != "" {
		profile.ReasoningEffort = value
	}
	if value := os.Getenv("NICKPIT_MAX_TOKENS"); value != "" {
		parsed, err := parseEnvInt("NICKPIT_MAX_TOKENS", value)
		if err != nil {
			return err
		}
		profile.MaxTokens = &parsed
	}
	if value := os.Getenv("NICKPIT_TEMPERATURE"); value != "" {
		parsed, err := parseEnvFloat("NICKPIT_TEMPERATURE", value)
		if err != nil {
			return err
		}
		profile.Temperature = &parsed
	}
	if value := os.Getenv("NICKPIT_TOP_P"); value != "" {
		parsed, err := parseEnvFloat("NICKPIT_TOP_P", value)
		if err != nil {
			return err
		}
		profile.TopP = &parsed
	}
	if value := os.Getenv("NICKPIT_TOP_K"); value != "" {
		parsed, err := parseEnvInt("NICKPIT_TOP_K", value)
		if err != nil {
			return err
		}
		profile.TopK = &parsed
	}
	if value := os.Getenv("NICKPIT_MIN_P"); value != "" {
		parsed, err := parseEnvFloat("NICKPIT_MIN_P", value)
		if err != nil {
			return err
		}
		profile.MinP = &parsed
	}
	if value := os.Getenv("NICKPIT_PRESENCE_PENALTY"); value != "" {
		parsed, err := parseEnvFloat("NICKPIT_PRESENCE_PENALTY", value)
		if err != nil {
			return err
		}
		profile.PresencePenalty = &parsed
	}
	if value := os.Getenv("NICKPIT_REPETITION_PENALTY"); value != "" {
		parsed, err := parseEnvFloat("NICKPIT_REPETITION_PENALTY", value)
		if err != nil {
			return err
		}
		profile.RepetitionPenalty = &parsed
	}
	if value := os.Getenv("NICKPIT_EXTRA_BODY"); strings.TrimSpace(value) != "" {
		extraBody, err := parseEnvExtraBody("NICKPIT_EXTRA_BODY", value)
		if err != nil {
			return err
		}
		profile.ExtraBody = extraBody
	}
	if value := os.Getenv("NICKPIT_SMALL_MAX_TOKENS"); value != "" {
		parsed, err := parseEnvInt("NICKPIT_SMALL_MAX_TOKENS", value)
		if err != nil {
			return err
		}
		profile.Small.MaxTokens = &parsed
	}
	if value := os.Getenv("NICKPIT_SMALL_TEMPERATURE"); value != "" {
		parsed, err := parseEnvFloat("NICKPIT_SMALL_TEMPERATURE", value)
		if err != nil {
			return err
		}
		profile.Small.Temperature = &parsed
	}
	if value := os.Getenv("NICKPIT_SMALL_TOP_P"); value != "" {
		parsed, err := parseEnvFloat("NICKPIT_SMALL_TOP_P", value)
		if err != nil {
			return err
		}
		profile.Small.TopP = &parsed
	}
	if value := os.Getenv("NICKPIT_SMALL_TOP_K"); value != "" {
		parsed, err := parseEnvInt("NICKPIT_SMALL_TOP_K", value)
		if err != nil {
			return err
		}
		profile.Small.TopK = &parsed
	}
	if value := os.Getenv("NICKPIT_SMALL_MIN_P"); value != "" {
		parsed, err := parseEnvFloat("NICKPIT_SMALL_MIN_P", value)
		if err != nil {
			return err
		}
		profile.Small.MinP = &parsed
	}
	if value := os.Getenv("NICKPIT_SMALL_PRESENCE_PENALTY"); value != "" {
		parsed, err := parseEnvFloat("NICKPIT_SMALL_PRESENCE_PENALTY", value)
		if err != nil {
			return err
		}
		profile.Small.PresencePenalty = &parsed
	}
	if value := os.Getenv("NICKPIT_SMALL_REPETITION_PENALTY"); value != "" {
		parsed, err := parseEnvFloat("NICKPIT_SMALL_REPETITION_PENALTY", value)
		if err != nil {
			return err
		}
		profile.Small.RepetitionPenalty = &parsed
	}
	if value := os.Getenv("NICKPIT_SMALL_EXTRA_BODY"); strings.TrimSpace(value) != "" {
		extraBody, err := parseEnvExtraBody("NICKPIT_SMALL_EXTRA_BODY", value)
		if err != nil {
			return err
		}
		profile.Small.ExtraBody = extraBody
	}
	if value := os.Getenv("NICKPIT_BASE_URL"); value != "" {
		overrideProfileBaseURL(&profile, value)
	}
	if value := os.Getenv("NICKPIT_WORKDIR"); value != "" {
		profile.Workdir = value
	}
	if value := strings.TrimSpace(os.Getenv("NICKPIT_PROJECT_CONTEXT")); value != "" {
		profile.ProjectContext = append(slices.Clone(profile.ProjectContext), value)
	}
	if value := os.Getenv("NICKPIT_DIFF_FORMAT"); strings.TrimSpace(value) != "" {
		profile.DiffFormat = model.DiffFormat(strings.TrimSpace(value))
	}
	// Budget fields where 0 carries meaning (unlimited / disabled), so the
	// companion Configured flag must be set exactly like applyOverrides does —
	// otherwise applyProfileDefaults would read a deliberate 0 as "unset" and
	// overwrite it with the built-in default.
	for _, budget := range []struct {
		name       string
		field      *int
		configured *bool
	}{
		{"NICKPIT_MAX_CONTEXT_TOKENS", &profile.MaxContextTokens, &profile.MaxContextTokensConfigured},
		{"NICKPIT_MAX_REQUEST_BYTES", &profile.MaxRequestBytes, &profile.MaxRequestBytesConfigured},
		{"NICKPIT_MAX_TOOL_RESULT_PERCENT", &profile.MaxToolResultPercent, &profile.MaxToolResultPercentConfigured},
		{"NICKPIT_MAX_TOOL_CALLS", &profile.MaxToolCalls, &profile.MaxToolCallsConfigured},
		{"NICKPIT_MAX_DUPLICATE_TOOL_CALLS", &profile.MaxDuplicateToolCalls, &profile.MaxDuplicateToolCallsConfigured},
		{"NICKPIT_MAX_OUTPUT_RETRIES", &profile.MaxOutputRetries, &profile.MaxOutputRetriesConfigured},
		{"NICKPIT_MAX_REASONING_SECONDS", &profile.MaxReasoningSeconds, &profile.MaxReasoningSecondsConfigured},
		{"NICKPIT_MAX_RATE_LIMIT_DELAY_SECONDS", &profile.MaxRateLimitDelaySeconds, &profile.MaxRateLimitDelaySecondsConfigured},
		{"NICKPIT_NUDGE_COUNT", &profile.NudgeCount, &profile.NudgeCountConfigured},
		{"NICKPIT_MAX_FINDINGS", &profile.MaxFindings, &profile.MaxFindingsConfigured},
		{"NICKPIT_MAX_SESSIONS", &profile.MaxSessions, &profile.MaxSessionsConfigured},
	} {
		value := os.Getenv(budget.name)
		if strings.TrimSpace(value) == "" {
			continue
		}
		parsed, err := parseEnvInt(budget.name, value)
		if err != nil {
			return err
		}
		*budget.field = parsed
		*budget.configured = true
	}
	if value := os.Getenv("GITHUB_TOKEN"); value != "" {
		profile.GitHubToken = value
	}
	if value := os.Getenv("NICKPIT_GITHUB_TOKEN"); value != "" {
		profile.GitHubToken = value
	}
	if value := os.Getenv("GITLAB_TOKEN"); value != "" {
		profile.GitLabToken = value
	}
	if value := os.Getenv("NICKPIT_GITLAB_TOKEN"); value != "" {
		profile.GitLabToken = value
	}
	if value := os.Getenv("GITLAB_BASE_URL"); value != "" {
		profile.GitLabBaseURL = value
	}
	if value := os.Getenv("NICKPIT_GITLAB_BASE_URL"); value != "" {
		profile.GitLabBaseURL = value
	}
	if value := os.Getenv("FORGEJO_TOKEN"); value != "" {
		profile.ForgejoToken = value
	}
	if value := os.Getenv("NICKPIT_FORGEJO_TOKEN"); value != "" {
		profile.ForgejoToken = value
	}
	if value := os.Getenv("FORGEJO_BASE_URL"); value != "" {
		profile.ForgejoBaseURL = value
	}
	if value := os.Getenv("NICKPIT_FORGEJO_BASE_URL"); value != "" {
		profile.ForgejoBaseURL = value
	}
	// NICKPIT_API_KEY is the last-resort API key: it applies only when the
	// active profile's api_key (after resolving an $ENV reference such as
	// $OPENROUTER_API_KEY) would be empty. Configured keys, profile-specific
	// env vars, and --api-key all take precedence.
	if value := os.Getenv("NICKPIT_API_KEY"); value != "" && expandEnvReference(profile.APIKey) == "" {
		profile.APIKey = value
	}
	cfg.Profiles[profileName] = profile
	return nil
}

func applyOverrides(profile Profile, overrides Overrides) (Profile, error) {
	if overrides.Model != "" {
		profile.Model = overrides.Model
	}
	// The small provider is bound by now (selectProviders): only the values
	// that override it are merged here.
	smallOverrides := overrides.Small
	smallOverrides.Provider = ""
	profile.Small = mergeSmallModelConfig(profile.Small, smallOverrides)
	if overrides.BaseURL != "" {
		overrideProfileBaseURL(&profile, overrides.BaseURL)
	}
	if overrides.APIKey != "" {
		profile.APIKey = overrides.APIKey
	}
	if overrides.MaxTokens != nil {
		profile.MaxTokens = overrides.MaxTokens
	}
	if overrides.Temperature != nil {
		profile.Temperature = overrides.Temperature
	}
	if overrides.TopP != nil {
		profile.TopP = overrides.TopP
	}
	if overrides.TopK != nil {
		profile.TopK = overrides.TopK
	}
	if overrides.MinP != nil {
		profile.MinP = overrides.MinP
	}
	if overrides.PresencePenalty != nil {
		profile.PresencePenalty = overrides.PresencePenalty
	}
	if overrides.RepetitionPenalty != nil {
		profile.RepetitionPenalty = overrides.RepetitionPenalty
	}
	if overrides.ExtraBody != nil {
		profile.ExtraBody = overrides.ExtraBody
	}
	if overrides.DisableJSONResponseFormat {
		profile.DisableJSONResponseFormat = true
	}
	if overrides.IncludePaths != nil {
		profile.IncludePaths = slices.Clone(*overrides.IncludePaths)
	}
	if overrides.ExcludePaths != nil {
		profile.ExcludePaths = slices.Clone(*overrides.ExcludePaths)
	}
	if overrides.IncludeContent != nil {
		profile.IncludeContent = slices.Clone(*overrides.IncludeContent)
	}
	if overrides.ExcludeContent != nil {
		profile.ExcludeContent = slices.Clone(*overrides.ExcludeContent)
	}
	// CLI styleguides and disabled languages append to the profile's lists
	// instead of replacing them; duplicates are dropped during normalization.
	// CLI --styleguide values are always ungated (applied to every agent);
	// version gating is expressed only in the config file.
	profile.StyleGuides = slices.Clone(profile.StyleGuides)
	for _, source := range overrides.StyleGuides {
		profile.StyleGuides = append(profile.StyleGuides, model.StyleGuideSpec{Source: source})
	}
	profile.DisableStyleGuides = append(slices.Clone(profile.DisableStyleGuides), overrides.DisableStyleGuides...)
	profile.ProjectContext = append(slices.Clone(profile.ProjectContext), overrides.ProjectContext...)
	if overrides.DisableProjectContext {
		profile.DisableProjectContext = true
	}
	if overrides.DiffFormat != "" {
		profile.DiffFormat = overrides.DiffFormat
	}
	if overrides.MaxContextTokens != nil {
		profile.MaxContextTokens = *overrides.MaxContextTokens
		profile.MaxContextTokensConfigured = true
	}
	if overrides.MaxRequestBytes != nil {
		profile.MaxRequestBytes = *overrides.MaxRequestBytes
		profile.MaxRequestBytesConfigured = true
	}
	if overrides.MaxToolResultPercent != nil {
		profile.MaxToolResultPercent = *overrides.MaxToolResultPercent
		profile.MaxToolResultPercentConfigured = true
	}
	if overrides.ToolCalls != nil {
		profile.MaxToolCalls = *overrides.ToolCalls
		profile.MaxToolCallsConfigured = true
	}
	if overrides.DuplicateToolCalls != nil {
		profile.MaxDuplicateToolCalls = *overrides.DuplicateToolCalls
		profile.MaxDuplicateToolCallsConfigured = true
	}
	if overrides.OutputRetries != nil {
		profile.MaxOutputRetries = *overrides.OutputRetries
		profile.MaxOutputRetriesConfigured = true
	}
	if overrides.ReasoningSeconds != nil {
		profile.MaxReasoningSeconds = *overrides.ReasoningSeconds
		profile.MaxReasoningSecondsConfigured = true
	}
	if overrides.RateLimitDelaySeconds != nil {
		profile.MaxRateLimitDelaySeconds = *overrides.RateLimitDelaySeconds
		profile.MaxRateLimitDelaySecondsConfigured = true
	}
	if overrides.NudgeCount != nil {
		profile.NudgeCount = *overrides.NudgeCount
		profile.NudgeCountConfigured = true
	}
	if overrides.ForceAllNudges {
		profile.ForceAllNudges = true
	}
	if overrides.MaxFindings != nil {
		profile.MaxFindings = *overrides.MaxFindings
		profile.MaxFindingsConfigured = true
	}
	if overrides.MaxSessions != nil {
		profile.MaxSessions = *overrides.MaxSessions
		profile.MaxSessionsConfigured = true
	}
	if overrides.DisablePatchSummary {
		profile.DisablePatchSummary = true
	}
	if overrides.DisableSuggestions {
		profile.DisableSuggestions = true
	}
	if overrides.DisableWorkflowTimeBudget {
		profile.DisableWorkflowTimeBudget = true
	}
	if overrides.TimeBudgetScale != nil {
		profile.TimeBudgetScale = *overrides.TimeBudgetScale
		profile.TimeBudgetScaleConfigured = true
	}
	if overrides.ReasoningEffort != "" {
		profile.ReasoningEffort = overrides.ReasoningEffort
	}
	if overrides.Workdir != "" {
		profile.Workdir = overrides.Workdir
	}
	for mode, token := range overrides.ForgeTokens {
		if token != "" {
			profile.setForgeToken(mode, token)
		}
	}
	for mode, baseURL := range overrides.ForgeBaseURLs {
		if baseURL != "" {
			profile.setForgeBaseURL(mode, baseURL)
		}
	}
	return normalizeProfile(profile)
}

func parseEnvInt(name, value string) (int, error) {
	parsed, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil {
		return 0, fmt.Errorf("config: %s must be an integer: %w", name, err)
	}
	return parsed, nil
}

func parseEnvFloat(name, value string) (float64, error) {
	parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if err != nil {
		return 0, fmt.Errorf("config: %s must be a number: %w", name, err)
	}
	return parsed, nil
}

func parseEnvExtraBody(name, value string) (map[string]any, error) {
	var extraBody map[string]any
	if err := json.Unmarshal([]byte(value), &extraBody); err != nil {
		return nil, fmt.Errorf("config: parsing %s JSON object: %w", name, err)
	}
	if extraBody == nil {
		return nil, fmt.Errorf("config: %s must be a JSON object", name)
	}
	return extraBody, nil
}

// applyProfileDefaults fills tunables that are unset (zero and not explicitly
// configured) with their built-in defaults. It is the single source of truth
// shared by normalizeProfile (runtime) and exampleProfile (the generated
// .nickpit.yaml.example) so the two cannot drift.
func applyProfileDefaults(profile Profile) Profile {
	if profile.MaxContextTokens == 0 && !profile.MaxContextTokensConfigured {
		profile.MaxContextTokens = DefaultMaxContextToken
	}
	if profile.MaxToolResultPercent == 0 && !profile.MaxToolResultPercentConfigured {
		profile.MaxToolResultPercent = DefaultMaxToolResultPercent
	}
	if profile.MaxToolCalls == 0 && !profile.MaxToolCallsConfigured {
		profile.MaxToolCalls = toollimits.DefaultMaxToolCalls
	}
	if profile.MaxDuplicateToolCalls == 0 && !profile.MaxDuplicateToolCallsConfigured {
		profile.MaxDuplicateToolCalls = toollimits.DefaultMaxDuplicateToolCalls
	}
	if profile.MaxOutputRetries == 0 && !profile.MaxOutputRetriesConfigured {
		profile.MaxOutputRetries = DefaultMaxOutputRetries
	}
	if profile.MaxReasoningSeconds == 0 && !profile.MaxReasoningSecondsConfigured {
		profile.MaxReasoningSeconds = DefaultMaxReasoningSeconds
	}
	if profile.MaxRateLimitDelaySeconds == 0 && !profile.MaxRateLimitDelaySecondsConfigured {
		profile.MaxRateLimitDelaySeconds = DefaultMaxRateLimitDelaySeconds
	}
	if profile.NudgeCount == 0 && !profile.NudgeCountConfigured {
		profile.NudgeCount = DefaultNudgeCount
	}
	if profile.DiffFormat == "" {
		profile.DiffFormat = model.DiffFormatGit
	}
	if profile.ReasoningEffort == "" {
		profile.ReasoningEffort = DefaultReasoningEffort
	}
	if profile.AssetBaseURL == "" {
		profile.AssetBaseURL = DefaultAssetBaseURL
	}
	if profile.TimeBudgetScale == 0 && !profile.TimeBudgetScaleConfigured {
		profile.TimeBudgetScale = DefaultTimeBudgetScale
	}
	return profile
}

// UsableTimeBudgetScale reports whether factor can be honored as a time-budget
// multiplier. A non-positive or non-finite factor cannot be: it would turn every
// declared cap into an already-expired deadline, or into no deadline at all. This
// is the one definition of the accepted range — normalizeProfile rejects anything
// outside it and workflow.Spec.WithScaledTimeBudgets refuses to apply it, so the
// two cannot drift.
func UsableTimeBudgetScale(factor float64) bool {
	return factor > 0 && !math.IsInf(factor, 0) && !math.IsNaN(factor)
}

func normalizeProfile(profile Profile) (Profile, error) {
	profile.APIKey = expandEnvReference(profile.APIKey)
	// The small keys get the same treatment as the primary one: the key of a
	// provider the small model names, and a key given for one run. Base URLs
	// deliberately do not, and a config file's ${VAR} is already expanded when
	// the file is read.
	profile.Small.APIKey = expandEnvReference(profile.Small.APIKey)
	profile.Small.own.APIKey = expandEnvReference(profile.Small.own.APIKey)
	profile.GitHubToken = expandEnvReference(profile.GitHubToken)
	profile.GitLabToken = expandEnvReference(profile.GitLabToken)
	profile.GitLabBaseURL = expandEnvReference(profile.GitLabBaseURL)
	profile.ForgejoToken = expandEnvReference(profile.ForgejoToken)
	profile.ForgejoBaseURL = expandEnvReference(profile.ForgejoBaseURL)
	profile = resolveKnownSettings(profile, true)
	profile = applyProfileDefaults(profile)
	if profile.MaxOutputRetries < 0 {
		return Profile{}, fmt.Errorf("config: max_output_retries must be non-negative")
	}
	if profile.MaxRequestBytes < 0 {
		return Profile{}, fmt.Errorf("config: max_request_bytes must be non-negative")
	}
	if profile.MaxToolResultPercent < 0 || profile.MaxToolResultPercent > 100 {
		return Profile{}, fmt.Errorf("config: max_tool_result_percent must be between 0 and 100")
	}
	if profile.MaxReasoningSeconds < 0 {
		return Profile{}, fmt.Errorf("config: max_reasoning_seconds must be non-negative")
	}
	if !UsableTimeBudgetScale(profile.TimeBudgetScale) {
		return Profile{}, fmt.Errorf("config: time_budget_scale must be a positive number")
	}
	if profile.MaxRateLimitDelaySeconds < 0 {
		return Profile{}, fmt.Errorf("config: max_rate_limit_delay_seconds must be non-negative")
	}
	if profile.NudgeCount < 0 {
		return Profile{}, fmt.Errorf("config: nudge_count must be non-negative")
	}
	if profile.MaxFindings < 0 {
		return Profile{}, fmt.Errorf("config: max_findings must be non-negative")
	}
	if profile.MaxSessions < 0 {
		return Profile{}, fmt.Errorf("config: max_sessions must be non-negative")
	}
	if profile.DiffFormat != model.DiffFormatGit && profile.DiffFormat != model.DiffFormatGitJson {
		return Profile{}, fmt.Errorf("config: diff_format must be one of: git, git-json")
	}
	if profile.Workdir != "" {
		profile.Workdir = expandPath(profile.Workdir)
	}
	// Canonicalize once, here: a user may write a scheme-less or path-less value
	// ("gitlab.internal", "gitlab.internal:8443"), and every consumer — the API
	// client, the session host check, the credential host the history provider
	// deepens with — must see the same URL rather than each normalizing it again.
	profile.GitLabBaseURL = glscm.NormalizeBaseURL(profile.GitLabBaseURL)
	// Forgejo has no default host; an empty value stays empty and the
	// commands that need one say so.
	profile.ForgejoBaseURL = fjscm.NormalizeBaseURL(profile.ForgejoBaseURL)
	if err := validateRegexList("include_paths", profile.IncludePaths); err != nil {
		return Profile{}, err
	}
	if err := validateRegexList("exclude_paths", profile.ExcludePaths); err != nil {
		return Profile{}, err
	}
	if err := validateRegexList("include_content", profile.IncludeContent); err != nil {
		return Profile{}, err
	}
	if err := validateRegexList("exclude_content", profile.ExcludeContent); err != nil {
		return Profile{}, err
	}
	styleGuides, err := normalizeStyleGuideSpecs(profile.StyleGuides)
	if err != nil {
		return Profile{}, err
	}
	profile.StyleGuides = styleGuides
	projectContext, err := normalizeProjectContextSpecs(profile.ProjectContext)
	if err != nil {
		return Profile{}, err
	}
	profile.ProjectContext = projectContext
	disabledStyleGuides, err := normalizeDisabledStyleGuideLanguages(profile.DisableStyleGuides)
	if err != nil {
		return Profile{}, err
	}
	profile.DisableStyleGuides = disabledStyleGuides
	// A small base URL given for one run that differs from the endpoint of the
	// small model's provider must bring its own key. Falling back to the
	// provider's key would send it to another host — the exact disclosure the
	// chat session guard refuses elsewhere — so this is a hard error rather than
	// a tolerated missing-endpoint condition: it means the invocation is wrong,
	// not that no LLM is configured. A small model with a provider of its own
	// needs no such check: it runs with that provider's key.
	smallEndpoint := profile.BaseURL
	if profile.Small.own.bound {
		smallEndpoint = profile.Small.own.BaseURL
	}
	if profile.Small.BaseURL != "" && !model.SameEndpoint(profile.Small.BaseURL, smallEndpoint) && profile.Small.APIKey == "" {
		return Profile{}, fmt.Errorf("config: the small base URL %q differs from the base URL %q of the small model's provider but no small API key is given; pass --small-api-key or set NICKPIT_SMALL_API_KEY so the provider's key is not sent to another host",
			profile.Small.BaseURL, smallEndpoint)
	}
	// The LLM endpoint is validated last, and unlike every check above it
	// returns the normalized profile alongside the error: a command that never
	// reaches an LLM still gets usable SCM credentials and a diff format, while
	// anything that does need a model aborts on the error as before.
	if profile.Model == "" {
		return profile, ErrNoModel
	}
	if profile.BaseURL == "" {
		return profile, ErrNoBaseURL
	}
	// A small model on the profile's provider has the endpoint checked above.
	// One on a provider of its own needs that provider's.
	if profile.Small.own.bound && profile.Small.own.BaseURL == "" && profile.Small.BaseURL == "" {
		return profile, fmt.Errorf("%w (small.provider %q)", ErrNoSmallBaseURL, profile.Small.Provider)
	}
	return profile, nil
}

// normalizeDisabledStyleGuideLanguages trims, lowercases, and dedupes the
// disable_styleguides list (first occurrence wins) and rejects languages that
// have no built-in styleguide. The special value "all" expands to every
// built-in styleguide language; other entries are still validated first so
// typos never hide behind it.
func normalizeDisabledStyleGuideLanguages(languages []string) ([]string, error) {
	if len(languages) == 0 {
		return nil, nil
	}
	sawAll := false
	normalized := make([]string, 0, len(languages))
	seen := make(map[string]struct{}, len(languages))
	for i, value := range languages {
		language := strings.ToLower(strings.TrimSpace(value))
		if language == "" {
			continue
		}
		if language == "all" {
			sawAll = true
			continue
		}
		if !mappings.HasStyleGuide(language) {
			return nil, fmt.Errorf("config: disable_styleguides[%d] unknown language %q; available: all, %s", i, value, strings.Join(mappings.StyleGuideOrder(), ", "))
		}
		if _, ok := seen[language]; ok {
			continue
		}
		seen[language] = struct{}{}
		normalized = append(normalized, language)
	}
	if sawAll {
		return mappings.StyleGuideOrder(), nil
	}
	if len(normalized) == 0 {
		return nil, nil
	}
	return normalized, nil
}

// normalizeStyleGuideSpecs trims spec fields, drops empties, dedupes exact
// duplicate tuples (first occurrence wins), shape-validates URL sources, and
// validates gating metadata: a version gate requires a language, and a gated
// language must have a built-in styleguide (that is what makes it a detectable,
// change-gated language). Whether a file exists or a URL is fetchable is
// checked at resolution time, not here: config load also runs for commands
// that never fetch styleguides.
func normalizeStyleGuideSpecs(specs []model.StyleGuideSpec) ([]model.StyleGuideSpec, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	normalized := make([]model.StyleGuideSpec, 0, len(specs))
	seen := make(map[string]struct{}, len(specs))
	for i, spec := range specs {
		spec.Source = strings.TrimSpace(spec.Source)
		spec.Language = strings.ToLower(strings.TrimSpace(spec.Language))
		spec.Version = strings.TrimSpace(spec.Version)
		if spec.Source == "" {
			continue
		}
		if spec.Version != "" && spec.Language == "" {
			return nil, fmt.Errorf("config: styleguides[%d] has version %q but no language", i, spec.Version)
		}
		if spec.Language != "" && !mappings.HasStyleGuide(spec.Language) {
			return nil, fmt.Errorf("config: styleguides[%d] unknown language %q; available: %s", i, spec.Language, strings.Join(mappings.StyleGuideOrder(), ", "))
		}
		key := spec.Source + "\x00" + spec.Language + "\x00" + spec.Version
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		if styleGuideSpecIsURL(spec.Source) {
			parsed, err := url.Parse(spec.Source)
			if err != nil {
				return nil, fmt.Errorf("config: styleguides[%d] invalid URL %q: %w", i, spec.Source, err)
			}
			if parsed.Host == "" {
				return nil, fmt.Errorf("config: styleguides[%d] invalid URL %q: missing host", i, spec.Source)
			}
		}
		normalized = append(normalized, spec)
	}
	if len(normalized) == 0 {
		return nil, nil
	}
	return normalized, nil
}

// normalizeProjectContextSpecs trims, drops empties, dedupes (first occurrence
// wins), and shape-validates URL sources. Like styleguides, whether a file
// exists or a URL is fetchable is checked at resolution time, not here: config
// load also runs for commands that never read project context.
func normalizeProjectContextSpecs(specs []string) ([]string, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	normalized := make([]string, 0, len(specs))
	seen := make(map[string]struct{}, len(specs))
	for i, spec := range specs {
		spec = strings.TrimSpace(spec)
		if spec == "" {
			continue
		}
		if _, ok := seen[spec]; ok {
			continue
		}
		seen[spec] = struct{}{}
		if styleGuideSpecIsURL(spec) {
			parsed, err := url.Parse(spec)
			if err != nil {
				return nil, fmt.Errorf("config: project_context[%d] invalid URL %q: %w", i, spec, err)
			}
			if parsed.Host == "" {
				return nil, fmt.Errorf("config: project_context[%d] invalid URL %q: missing host", i, spec)
			}
		}
		normalized = append(normalized, spec)
	}
	if len(normalized) == 0 {
		return nil, nil
	}
	return normalized, nil
}

// styleGuideSpecIsURL reports whether a styleguide spec addresses a remote
// guide. Only an explicit http(s):// prefix counts; every other spec is a
// file path (so Windows drive paths or odd strings never turn into fetches).
func styleGuideSpecIsURL(spec string) bool {
	lower := strings.ToLower(spec)
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

func validateRegexList(key string, patterns []string) error {
	for i, pattern := range patterns {
		if _, err := regexp.Compile(pattern); err != nil {
			return fmt.Errorf("config: %s[%d] invalid regex %q: %w", key, i, pattern, err)
		}
	}
	return nil
}

func expandEnvReference(value string) string {
	matches := envReferencePattern.FindStringSubmatch(strings.TrimSpace(value))
	if len(matches) == 0 {
		return value
	}
	name := matches[1]
	if name == "" {
		name = matches[2]
	}
	return os.Getenv(name)
}

func expandPath(path string) string {
	if path == "" {
		return path
	}
	// Only expand "~" and "~/..."; "~user/..." is left untouched (expanding it
	// against the current user's home would mangle the path).
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err == nil {
			if path == "~" {
				return home
			}
			return filepath.Join(home, strings.TrimPrefix(path, "~/"))
		}
	}
	return path
}

// markConfiguredFields records which keys the file wrote, for the fields where
// a written zero or empty value differs from an unset one. A key that arrives
// through a YAML alias or merge key is written like any other, so those are
// resolved first.
func markConfiguredFields(root *yaml.Node, cfg *Config) error {
	if root == nil {
		return nil
	}
	if usesAnchors(root) {
		budget := maxResolvedNodes
		root = resolveAnchors(root, &budget, 0)
		if budget < 0 {
			return errors.New("the config expands to too many nodes through YAML anchors")
		}
	}
	if providers := mappingValue(root, "providers"); providers != nil && providers.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(providers.Content); i += 2 {
			name := providers.Content[i].Value
			provider := cfg.Providers[name]
			provider.APIKeyConfigured = mappingValue(providers.Content[i+1], "api_key") != nil
			cfg.Providers[name] = provider
		}
	}
	profiles := mappingValue(root, "profiles")
	if profiles == nil || profiles.Kind != yaml.MappingNode {
		return nil
	}

	for i := 0; i+1 < len(profiles.Content); i += 2 {
		name := profiles.Content[i].Value
		profileNode := profiles.Content[i+1]
		profile := cfg.Profiles[name]
		profile.MaxContextTokensConfigured = mappingValue(profileNode, "max_context_tokens") != nil
		profile.MaxRequestBytesConfigured = mappingValue(profileNode, "max_request_bytes") != nil
		profile.MaxToolResultPercentConfigured = mappingValue(profileNode, "max_tool_result_percent") != nil
		profile.MaxToolCallsConfigured = mappingValue(profileNode, "max_tool_calls") != nil
		profile.MaxDuplicateToolCallsConfigured = mappingValue(profileNode, "max_duplicate_tool_calls") != nil
		profile.MaxOutputRetriesConfigured = mappingValue(profileNode, "max_output_retries") != nil
		profile.MaxReasoningSecondsConfigured = mappingValue(profileNode, "max_reasoning_seconds") != nil
		profile.MaxRateLimitDelaySecondsConfigured = mappingValue(profileNode, "max_rate_limit_delay_seconds") != nil
		profile.NudgeCountConfigured = mappingValue(profileNode, "nudge_count") != nil
		profile.MaxFindingsConfigured = mappingValue(profileNode, "max_findings") != nil
		profile.MaxSessionsConfigured = mappingValue(profileNode, "max_sessions") != nil
		profile.TimeBudgetScaleConfigured = mappingValue(profileNode, "time_budget_scale") != nil
		cfg.Profiles[name] = profile
	}
	return nil
}

func mappingValue(node *yaml.Node, key string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}
	return nil
}
