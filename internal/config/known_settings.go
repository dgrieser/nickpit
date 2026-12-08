package config

import (
	"reflect"
	"slices"
	"strings"
)

func clonePointer[T any](value *T) *T {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func cloneModelSettings(settings ModelSettings) ModelSettings {
	return ModelSettings{
		MaxTokens:         clonePointer(settings.MaxTokens),
		Temperature:       clonePointer(settings.Temperature),
		TopP:              clonePointer(settings.TopP),
		TopK:              clonePointer(settings.TopK),
		MinP:              clonePointer(settings.MinP),
		PresencePenalty:   clonePointer(settings.PresencePenalty),
		RepetitionPenalty: clonePointer(settings.RepetitionPenalty),
		ExtraBody:         cloneMap(settings.ExtraBody),
	}
}

func cloneKnownSettings(known []KnownSettings) []KnownSettings {
	if known == nil {
		return nil
	}
	cloned := make([]KnownSettings, len(known))
	for i, entry := range known {
		cloned[i] = KnownSettings{
			Efforts:       slices.Clone(entry.Efforts),
			ModelSettings: cloneModelSettings(entry.ModelSettings),
		}
	}
	return cloned
}

func sameModelName(a, b string) bool {
	return strings.TrimSpace(a) == strings.TrimSpace(b)
}

func sameEffort(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

// knownModel returns what a provider's models list knows about model. Like the
// capabilities, this is matched by model name only.
func knownModel(models []ModelCapabilities, model string) (ModelCapabilities, bool) {
	for _, capability := range models {
		if sameModelName(capability.Model, model) {
			return capability, true
		}
	}
	return ModelCapabilities{}, false
}

// settingsFor returns the request settings known for the model at effort: those
// of the entry that lists the effort, else those of the entry for every effort.
func (capability ModelCapabilities) settingsFor(effort string) (ModelSettings, bool) {
	fallback := -1
	for i, known := range capability.Settings {
		if len(known.Efforts) == 0 {
			if fallback < 0 {
				fallback = i
			}
			continue
		}
		if slices.ContainsFunc(known.Efforts, func(listed string) bool { return sameEffort(listed, effort) }) {
			return known.ModelSettings, true
		}
	}
	if fallback < 0 {
		return ModelSettings{}, false
	}
	return capability.Settings[fallback].ModelSettings, true
}

// fillKnown sets an unset request setting from the known settings and records
// the value as derived.
func fillKnown[T any](value **T, known *T, derived **T) {
	if *value != nil || known == nil {
		return
	}
	*value = clonePointer(known)
	*derived = clonePointer(known)
}

// dropDerived unsets a request setting that still holds its derived value. A
// field written directly since then holds a value set on purpose, and stays;
// WithSettings covers an explicit value that equals the derived one.
func dropDerived[T comparable](value **T, derived *T) {
	if derived != nil && *value != nil && **value == *derived {
		*value = nil
	}
}

// setExplicit sets a request setting that was given explicitly, which ends its
// being derived.
func setExplicit[T any](value **T, explicit *T, derived **T) {
	if explicit == nil {
		return
	}
	*value = clonePointer(explicit)
	*derived = nil
}

// withoutDerivedSettings returns the profile with only the effort and the
// request settings that were given explicitly.
func withoutDerivedSettings(profile Profile) Profile {
	derived := profile.derived
	dropDerived(&profile.MaxTokens, derived.MaxTokens)
	dropDerived(&profile.Temperature, derived.Temperature)
	dropDerived(&profile.TopP, derived.TopP)
	dropDerived(&profile.TopK, derived.TopK)
	dropDerived(&profile.MinP, derived.MinP)
	dropDerived(&profile.PresencePenalty, derived.PresencePenalty)
	dropDerived(&profile.RepetitionPenalty, derived.RepetitionPenalty)
	if derived.ExtraBody != nil && reflect.DeepEqual(profile.ExtraBody, derived.ExtraBody) {
		profile.ExtraBody = nil
	}
	if profile.derivedEffort != "" && profile.ReasoningEffort == profile.derivedEffort {
		profile.ReasoningEffort = ""
	}
	profile.derived = ModelSettings{}
	profile.derivedEffort = ""
	return profile
}

// resolveKnownSettings derives what the profile does not set itself from what
// its provider knows about its model: the effort the model runs at
// by default, and the request settings known for the model at the effort in
// use. It runs whenever the model or the effort changes, and replaces what an
// earlier run derived. Explicit settings are not touched.
//
// defaultEffort gives a profile without any effort the general default, which
// is what normalizing a profile does. Later runs only keep a profile that had a
// derived effort from losing it.
func resolveKnownSettings(profile Profile, defaultEffort bool) Profile {
	defaultEffort = defaultEffort || profile.derivedEffort != ""
	profile = withoutDerivedSettings(profile)
	model, _ := knownModel(profile.SupportedModels, profile.Model)

	if profile.ReasoningEffort == "" && !profile.reasoningEffortExplicit {
		effort := model.DefaultEffort
		if effort == "" && defaultEffort {
			effort = DefaultReasoningEffort
		}
		profile.ReasoningEffort = effort
		profile.derivedEffort = effort
	}

	known, ok := model.settingsFor(profile.ReasoningEffort)
	if !ok {
		return profile
	}
	derived := &profile.derived
	fillKnown(&profile.MaxTokens, known.MaxTokens, &derived.MaxTokens)
	fillKnown(&profile.Temperature, known.Temperature, &derived.Temperature)
	fillKnown(&profile.TopP, known.TopP, &derived.TopP)
	fillKnown(&profile.TopK, known.TopK, &derived.TopK)
	fillKnown(&profile.MinP, known.MinP, &derived.MinP)
	fillKnown(&profile.PresencePenalty, known.PresencePenalty, &derived.PresencePenalty)
	fillKnown(&profile.RepetitionPenalty, known.RepetitionPenalty, &derived.RepetitionPenalty)
	if profile.ExtraBody == nil && known.ExtraBody != nil {
		profile.ExtraBody = cloneMap(known.ExtraBody)
		derived.ExtraBody = cloneMap(known.ExtraBody)
	}
	return profile
}

// WithModel returns the profile running model instead of its own. What was
// derived for the previous model is replaced by what is known for model; what
// was set explicitly stays.
func (profile Profile) WithModel(model string) Profile {
	profile = cloneProfile(profile)
	profile.Model = model
	return resolveKnownSettings(profile, false)
}

// WithReasoningEffort returns the profile with the reasoning effort set
// explicitly, and with the request settings known for its model at that effort.
// An empty effort counts as a choice: requests then name no effort, also after
// a switch to a model that has a default one.
func (profile Profile) WithReasoningEffort(effort string) Profile {
	profile = cloneProfile(profile)
	profile.ReasoningEffort = effort
	profile.derivedEffort = ""
	profile.reasoningEffortExplicit = true
	return resolveKnownSettings(profile, false)
}

// SettingsAtEffort returns the request settings the profile runs with at
// effort: what it sets explicitly, and below that what is known for its model
// at that effort. ok is false when effort is the one the profile already runs
// at, so its own settings apply unchanged.
//
// A call that leaves the profile's effort at run time (the effort fallback, an
// urgent call, finalization) takes its settings from here, so a request never
// names one effort while carrying the settings of another.
func (profile Profile) SettingsAtEffort(effort string) (ModelSettings, bool) {
	if sameEffort(effort, profile.ReasoningEffort) {
		return ModelSettings{}, false
	}
	at := profile.WithReasoningEffort(effort)
	return ModelSettings{
		MaxTokens:         at.MaxTokens,
		Temperature:       at.Temperature,
		TopP:              at.TopP,
		TopK:              at.TopK,
		MinP:              at.MinP,
		PresencePenalty:   at.PresencePenalty,
		RepetitionPenalty: at.RepetitionPenalty,
		ExtraBody:         at.ExtraBody,
	}, true
}

// WithSettings returns the profile with the given request settings set
// explicitly. Unlike a derived setting, an explicit one outlasts a later change
// of the model or the effort, also when it equals the known value.
func (profile Profile) WithSettings(settings ModelSettings) Profile {
	derived := &profile.derived
	*derived = cloneModelSettings(*derived)
	setExplicit(&profile.MaxTokens, settings.MaxTokens, &derived.MaxTokens)
	setExplicit(&profile.Temperature, settings.Temperature, &derived.Temperature)
	setExplicit(&profile.TopP, settings.TopP, &derived.TopP)
	setExplicit(&profile.TopK, settings.TopK, &derived.TopK)
	setExplicit(&profile.MinP, settings.MinP, &derived.MinP)
	setExplicit(&profile.PresencePenalty, settings.PresencePenalty, &derived.PresencePenalty)
	setExplicit(&profile.RepetitionPenalty, settings.RepetitionPenalty, &derived.RepetitionPenalty)
	if settings.ExtraBody != nil {
		profile.ExtraBody = cloneMap(settings.ExtraBody)
		derived.ExtraBody = nil
	}
	return profile
}
