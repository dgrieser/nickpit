package config

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/dgrieser/nickpit/internal/model"
)

func ResolveProfile(cfg *Config, name string) (Profile, error) {
	if cfg == nil {
		return Profile{}, fmt.Errorf("config: nil config")
	}
	profile, ok := cfg.Profiles[name]
	if !ok {
		return Profile{}, fmt.Errorf("config: profile %q not found", name)
	}
	return profile, nil
}

func mergeProfiles(base, override Profile) Profile {
	if override.Provider != "" {
		base.Provider = override.Provider
	}
	if override.Model != "" {
		base.Model = override.Model
	}
	base.Small = mergeSmallModelConfig(base.Small, override.Small)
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
	if override.DisableJSONResponseFormat {
		base.DisableJSONResponseFormat = true
	}
	if override.IncludePaths != nil {
		base.IncludePaths = slices.Clone(override.IncludePaths)
	}
	if override.ExcludePaths != nil {
		base.ExcludePaths = slices.Clone(override.ExcludePaths)
	}
	if override.IncludeContent != nil {
		base.IncludeContent = slices.Clone(override.IncludeContent)
	}
	if override.ExcludeContent != nil {
		base.ExcludeContent = slices.Clone(override.ExcludeContent)
	}
	if override.StyleGuides != nil {
		base.StyleGuides = slices.Clone(override.StyleGuides)
	}
	if override.DisableStyleGuides != nil {
		base.DisableStyleGuides = slices.Clone(override.DisableStyleGuides)
	}
	if override.ProjectContext != nil {
		base.ProjectContext = slices.Clone(override.ProjectContext)
	}
	if override.DisableProjectContext {
		base.DisableProjectContext = true
	}
	if override.DiffFormat != "" {
		base.DiffFormat = override.DiffFormat
	}
	if override.MaxContextTokensConfigured {
		base.MaxContextTokensConfigured = true
		base.MaxContextTokens = override.MaxContextTokens
	} else if override.MaxContextTokens != 0 {
		base.MaxContextTokens = override.MaxContextTokens
	}
	if override.MaxRequestBytesConfigured {
		base.MaxRequestBytesConfigured = true
		base.MaxRequestBytes = override.MaxRequestBytes
	} else if override.MaxRequestBytes != 0 {
		base.MaxRequestBytes = override.MaxRequestBytes
	}
	if override.MaxToolResultPercentConfigured {
		base.MaxToolResultPercentConfigured = true
		base.MaxToolResultPercent = override.MaxToolResultPercent
	} else if override.MaxToolResultPercent != 0 {
		base.MaxToolResultPercent = override.MaxToolResultPercent
	}
	if override.MaxToolCallsConfigured {
		base.MaxToolCallsConfigured = true
		base.MaxToolCalls = override.MaxToolCalls
	} else if override.MaxToolCalls != 0 {
		base.MaxToolCalls = override.MaxToolCalls
	}
	if override.MaxDuplicateToolCallsConfigured {
		base.MaxDuplicateToolCallsConfigured = true
		base.MaxDuplicateToolCalls = override.MaxDuplicateToolCalls
	} else if override.MaxDuplicateToolCalls != 0 {
		base.MaxDuplicateToolCalls = override.MaxDuplicateToolCalls
	}
	if override.MaxOutputRetriesConfigured {
		base.MaxOutputRetriesConfigured = true
		base.MaxOutputRetries = override.MaxOutputRetries
	} else if override.MaxOutputRetries != 0 {
		base.MaxOutputRetries = override.MaxOutputRetries
	}
	if override.MaxReasoningSecondsConfigured {
		base.MaxReasoningSecondsConfigured = true
		base.MaxReasoningSeconds = override.MaxReasoningSeconds
	} else if override.MaxReasoningSeconds != 0 {
		base.MaxReasoningSeconds = override.MaxReasoningSeconds
	}
	if override.MaxRateLimitDelaySecondsConfigured {
		base.MaxRateLimitDelaySecondsConfigured = true
		base.MaxRateLimitDelaySeconds = override.MaxRateLimitDelaySeconds
	} else if override.MaxRateLimitDelaySeconds != 0 {
		base.MaxRateLimitDelaySeconds = override.MaxRateLimitDelaySeconds
	}
	if override.NudgeCountConfigured {
		base.NudgeCountConfigured = true
		base.NudgeCount = override.NudgeCount
	} else if override.NudgeCount != 0 {
		base.NudgeCount = override.NudgeCount
	}
	if override.ForceAllNudges {
		base.ForceAllNudges = true
	}
	if override.MaxFindingsConfigured {
		base.MaxFindingsConfigured = true
		base.MaxFindings = override.MaxFindings
	} else if override.MaxFindings != 0 {
		base.MaxFindings = override.MaxFindings
	}
	if override.MaxSessionsConfigured {
		base.MaxSessionsConfigured = true
		base.MaxSessions = override.MaxSessions
	} else if override.MaxSessions != 0 {
		base.MaxSessions = override.MaxSessions
	}
	if override.DisablePatchSummary {
		base.DisablePatchSummary = true
	}
	if override.DisableSuggestions {
		base.DisableSuggestions = true
	}
	if override.DisableWorkflowTimeBudget {
		base.DisableWorkflowTimeBudget = true
	}
	if override.TimeBudgetScaleConfigured {
		base.TimeBudgetScaleConfigured = true
		base.TimeBudgetScale = override.TimeBudgetScale
	} else if override.TimeBudgetScale != 0 {
		base.TimeBudgetScale = override.TimeBudgetScale
	}
	if override.ReasoningEffort != "" {
		base.ReasoningEffort = override.ReasoningEffort
	}
	if override.Workdir != "" {
		base.Workdir = override.Workdir
	}
	if override.GitHubToken != "" {
		base.GitHubToken = override.GitHubToken
	}
	if override.GitLabToken != "" {
		base.GitLabToken = override.GitLabToken
	}
	if override.GitLabBaseURL != "" {
		base.GitLabBaseURL = override.GitLabBaseURL
	}
	if override.ForgejoToken != "" {
		base.ForgejoToken = override.ForgejoToken
	}
	if override.ForgejoBaseURL != "" {
		base.ForgejoBaseURL = override.ForgejoBaseURL
	}
	if override.AssetBaseURL != "" {
		base.AssetBaseURL = override.AssetBaseURL
	}
	return base
}

// mergeProviders lays a provider of the config file over the built-in one of
// the same name. A base_url on another endpoint replaces the provider: what the
// built-in one knows about models does not describe that endpoint. Models are
// merged by model name, an entry of the file replacing the built-in entry as a
// whole; an empty list (`models: []`) forgets every built-in entry.
func mergeProviders(base, override Provider) Provider {
	base.Models = cloneSupportedModels(base.Models)
	if override.BaseURL != "" {
		if !model.SameEndpoint(base.BaseURL, override.BaseURL) {
			base.Models = nil
		}
		base.BaseURL = override.BaseURL
	}
	if override.APIKeyConfigured {
		base.APIKeyConfigured = true
		base.APIKey = override.APIKey
	} else if override.APIKey != "" {
		base.APIKey = override.APIKey
	}
	if override.Models == nil {
		return base
	}
	if len(override.Models) == 0 {
		base.Models = []ModelCapabilities{}
		return base
	}
	for _, known := range cloneSupportedModels(override.Models) {
		replaced := false
		for i := range base.Models {
			if sameModelName(base.Models[i].Model, known.Model) {
				base.Models[i] = known
				replaced = true
				break
			}
		}
		if !replaced {
			base.Models = append(base.Models, known)
		}
	}
	return base
}

func cloneProvider(provider Provider) Provider {
	provider.Models = cloneSupportedModels(provider.Models)
	return provider
}

// selectProviders applies the provider names an environment or a flag gives:
// NICKPIT_PROVIDER and --provider for the profile, NICKPIT_SMALL_PROVIDER and
// --small-provider for its small model. Flags outrank the environment.
func selectProviders(profile Profile, overrides Overrides) Profile {
	if value := strings.TrimSpace(os.Getenv("NICKPIT_PROVIDER")); value != "" {
		profile.Provider = value
	}
	if value := strings.TrimSpace(os.Getenv("NICKPIT_SMALL_PROVIDER")); value != "" {
		profile.Small.Provider = value
	}
	if value := strings.TrimSpace(overrides.Provider); value != "" {
		profile.Provider = value
	}
	if value := strings.TrimSpace(overrides.Small.Provider); value != "" {
		profile.Small.Provider = value
	}
	return profile
}

// bindProviders gives the profile what its provider holds: the endpoint, the
// key and the known models. A small model that names another provider gets
// that provider bound the same way; one that names none, or the profile's own,
// inherits the profile's.
//
// It returns ErrNoProvider for a profile that names no provider, and an error
// for a name that Config.Providers does not hold.
func bindProviders(providers map[string]Provider, profile Profile) (Profile, error) {
	profile.Provider = strings.TrimSpace(profile.Provider)
	profile.Small.Provider = strings.TrimSpace(profile.Small.Provider)
	profile.Small.own = boundProvider{}
	if profile.Provider == "" {
		return profile, ErrNoProvider
	}
	provider, ok := providers[profile.Provider]
	if !ok {
		return profile, fmt.Errorf("provider %q not found", profile.Provider)
	}
	profile.BaseURL = provider.BaseURL
	profile.APIKey = provider.APIKey
	profile.APIKeyConfigured = provider.APIKeyConfigured
	profile.SupportedModels = cloneSupportedModels(provider.Models)

	if small := profile.Small.Provider; small != "" && small != profile.Provider {
		provider, ok := providers[small]
		if !ok {
			return profile, fmt.Errorf("small.provider %q not found", small)
		}
		profile.Small.own = boundProvider{
			bound:   true,
			BaseURL: provider.BaseURL,
			APIKey:  provider.APIKey,
			Models:  cloneSupportedModels(provider.Models),
		}
	}
	return profile, nil
}

// bindAllProfiles binds every profile of the config to its provider. A profile
// that cannot be bound stays as it is: only the profile a run uses has to be
// valid, and Load reports that one.
func bindAllProfiles(cfg *Config) {
	for name, profile := range cfg.Profiles {
		if bound, err := bindProviders(cfg.Providers, profile); err == nil {
			cfg.Profiles[name] = bound
		}
	}
}

// overrideProfileBaseURL keeps pre-declared model capabilities tied to the
// endpoint they describe. A different endpoint must be probed or provide its
// own declarations instead of inheriting capabilities by model name alone.
//
// A small model whose own provider sits on the profile's endpoint (the same
// server under another key) moves with it: a base URL given for one run says
// where that server is reached, for both models.
func overrideProfileBaseURL(profile *Profile, baseURL string) {
	if own := &profile.Small.own; own.bound && model.SameEndpoint(own.BaseURL, profile.BaseURL) {
		if !model.SameEndpoint(own.BaseURL, baseURL) {
			own.Models = nil
		}
		own.BaseURL = baseURL
	}
	if !model.SameEndpoint(profile.BaseURL, baseURL) {
		profile.SupportedModels = nil
	}
	profile.BaseURL = baseURL
}
