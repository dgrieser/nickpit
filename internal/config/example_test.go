package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/dgrieser/nickpit/internal/model"
	"github.com/dgrieser/nickpit/internal/toollimits"
	"gopkg.in/yaml.v3"
)

func TestExampleYAMLContainsDefaultProfiles(t *testing.T) {
	data, err := ExampleYAML()
	if err != nil {
		t.Fatal(err)
	}

	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.ActiveProfile != DefaultProfileName {
		t.Fatalf("active profile = %q", cfg.ActiveProfile)
	}
	if len(cfg.Profiles) != len(defaultProfiles) {
		t.Fatalf("profiles = %d, want %d", len(cfg.Profiles), len(defaultProfiles))
	}

	if len(cfg.Providers) != len(defaultProviders) {
		t.Fatalf("providers = %d, want %d", len(cfg.Providers), len(defaultProviders))
	}
	for _, entry := range defaultProviders {
		provider, ok := cfg.Providers[entry.name]
		if !ok {
			t.Fatalf("missing provider %q", entry.name)
		}
		if provider.BaseURL != entry.provider.BaseURL {
			t.Fatalf("%s base url = %q", entry.name, provider.BaseURL)
		}
		// An env reference, never a resolved secret.
		if provider.APIKey != canonicalEnvRef(entry.provider.APIKey) {
			t.Fatalf("%s api key = %q", entry.name, provider.APIKey)
		}
		if len(provider.Models) != len(entry.provider.Models) {
			t.Fatalf("%s models = %d, want %d", entry.name, len(provider.Models), len(entry.provider.Models))
		}
	}

	builtIn := DefaultConfig()
	for _, entry := range defaultProfiles {
		profile, ok := cfg.Profiles[entry.name]
		if !ok {
			t.Fatalf("missing profile %q", entry.name)
		}
		if profile.Model != entry.profile.Model {
			t.Fatalf("%s model = %q", entry.name, profile.Model)
		}
		if profile.Provider != entry.profile.Provider || profile.Provider == "" {
			t.Fatalf("%s provider = %q, want %q", entry.name, profile.Provider, entry.profile.Provider)
		}
		if _, ok := cfg.Providers[profile.Provider]; !ok {
			t.Fatalf("%s names provider %q, which the example does not hold", entry.name, profile.Provider)
		}
		if profile.MaxContextTokens != DefaultMaxContextToken {
			t.Fatalf("%s max context tokens = %d", entry.name, profile.MaxContextTokens)
		}
		if profile.MaxToolResultPercent != DefaultMaxToolResultPercent {
			t.Fatalf("%s max tool result percent = %d", entry.name, profile.MaxToolResultPercent)
		}
		if profile.MaxToolCalls != toollimits.DefaultMaxToolCalls {
			t.Fatalf("%s max tool calls = %d", entry.name, profile.MaxToolCalls)
		}
		if profile.MaxDuplicateToolCalls != toollimits.DefaultMaxDuplicateToolCalls {
			t.Fatalf("%s max duplicate tool calls = %d", entry.name, profile.MaxDuplicateToolCalls)
		}
		if profile.MaxOutputRetries != DefaultMaxOutputRetries {
			t.Fatalf("%s max output retries = %d", entry.name, profile.MaxOutputRetries)
		}
		if profile.MaxReasoningSeconds != DefaultMaxReasoningSeconds {
			t.Fatalf("%s max reasoning seconds = %d", entry.name, profile.MaxReasoningSeconds)
		}
		if profile.NudgeCount != DefaultNudgeCount {
			t.Fatalf("%s nudge count = %d", entry.name, profile.NudgeCount)
		}
		if profile.ForceAllNudges {
			t.Fatalf("%s force all nudges = true, want false default", entry.name)
		}
		if profile.DisablePatchSummary {
			t.Fatalf("%s disable patch summary = true, want false default", entry.name)
		}
		if profile.DiffFormat != model.DiffFormatGit {
			t.Fatalf("%s diff format = %q", entry.name, profile.DiffFormat)
		}
		// A profile whose model has its own default effort shows none: copied
		// into a config file, a profile-level effort would outrank it.
		wantEffort := entry.profile.ReasoningEffort
		known, _ := knownModel(builtIn.Profiles[entry.name].SupportedModels, entry.profile.Model)
		if wantEffort == "" && known.DefaultEffort == "" {
			wantEffort = DefaultReasoningEffort
		}
		if profile.ReasoningEffort != wantEffort {
			t.Fatalf("%s reasoning effort = %q, want %q", entry.name, profile.ReasoningEffort, wantEffort)
		}
	}
}

// The example is meant to be copied into a config file. Loaded from there, a
// built-in profile must resolve to the same request settings as the built-in
// itself, for every model and effort it knows: a rendered default must not turn
// into an explicit value that outranks the known one.
func TestExampleYAMLKeepsKnownSettings(t *testing.T) {
	data, err := ExampleYAML()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, entry := range defaultProfiles {
		for _, capability := range DefaultConfig().Profiles[entry.name].SupportedModels {
			checked++
			// "" stands for the default effort of the model.
			for _, effort := range append([]string{""}, capability.Reasoning.Efforts...) {
				overrides := Overrides{Profile: entry.name, Model: capability.Model, ReasoningEffort: effort}
				_, builtIn, err := Load("", overrides)
				if err != nil {
					t.Fatal(err)
				}
				_, copied, err := Load(path, overrides)
				if err != nil {
					t.Fatal(err)
				}
				label := entry.name + " " + capability.Model + " " + effort
				assertRequestSettings(t, label, copied, requestSettingsOf(builtIn))
				assertRequestSettings(t, label+" small", EffectiveSmallProfile(copied), requestSettingsOf(EffectiveSmallProfile(builtIn)))
			}
		}
	}
	if checked == 0 {
		t.Fatal("no built-in profile knows a model; the round trip checked nothing")
	}
}

// mappingKeys collects the keys of a YAML mapping node.
func mappingKeys(t *testing.T, node *yaml.Node) map[string]bool {
	t.Helper()
	if node.Kind != yaml.MappingNode {
		t.Fatalf("node kind = %v, want mapping", node.Kind)
	}
	keys := make(map[string]bool, len(node.Content)/2)
	for i := 0; i+1 < len(node.Content); i += 2 {
		keys[node.Content[i].Value] = true
	}
	return keys
}

// yamlTagNames returns the serialized yaml key of every exported field of typ,
// skipping fields marked with `yaml:"-"`.
func yamlTagNames(t *testing.T, typ reflect.Type) []string {
	t.Helper()
	names := make([]string, 0, typ.NumField())
	for field := range typ.Fields() {
		if !field.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(field.Tag.Get("yaml"), ",")
		if name == "" {
			t.Fatalf("%s.%s has no yaml tag", typ.Name(), field.Name)
		}
		if name == "-" {
			continue
		}
		names = append(names, name)
	}
	return names
}

// TestExampleProfileNodeCoversAllProfileKeys guards the generated example
// against drifting from the Profile struct: every serialized yaml key must
// appear in the example profile mapping.
func TestExampleProfileNodeCoversAllProfileKeys(t *testing.T) {
	keys := mappingKeys(t, exampleProfileNode(Profile{}))
	for _, name := range yamlTagNames(t, reflect.TypeFor[Profile]()) {
		if !keys[name] {
			t.Errorf("example profile omits yaml key %q", name)
		}
	}
}

// TestSupportedModelsNodeCoversAllCapabilityKeys does the same for the
// supported_models entries; optional pointer capabilities are set so their
// conditional keys are rendered.
func TestSupportedModelsNodeCoversAllCapabilityKeys(t *testing.T) {
	capability := ModelCapabilities{
		JSONSchema:      new(true),
		JSONResponse:    new(true),
		ToolsJSONSchema: new(true),
	}
	seq := supportedModelsNode([]ModelCapabilities{capability})
	if seq.Kind != yaml.SequenceNode || len(seq.Content) != 1 {
		t.Fatalf("supported models node = %+v, want one-entry sequence", seq)
	}
	keys := mappingKeys(t, seq.Content[0])
	for _, name := range yamlTagNames(t, reflect.TypeFor[ModelCapabilities]()) {
		if !keys[name] {
			t.Errorf("supported_models entry omits yaml key %q", name)
		}
	}
}

// TestKnownSettingsNodeCoversAllSettingsKeys does the same for the known
// settings of a supported_models entry. Only known settings are rendered, so
// every one is set here.
func TestKnownSettingsNodeCoversAllSettingsKeys(t *testing.T) {
	seq := knownSettingsNode([]KnownSettings{
		{
			Efforts:           []string{"low"},
			MaxTokens:         new(1),
			Temperature:       new(1.0),
			TopP:              new(1.0),
			TopK:              new(1),
			MinP:              new(1.0),
			PresencePenalty:   new(1.0),
			RepetitionPenalty: new(1.0),
			ExtraBody:         map[string]any{"key": "value"},
		},
		{},
	})
	if seq.Kind != yaml.SequenceNode || len(seq.Content) != 2 {
		t.Fatalf("known settings node = %+v, want two-entry sequence", seq)
	}
	keys := mappingKeys(t, seq.Content[0])
	for _, name := range append(yamlTagNames(t, reflect.TypeFor[ModelSettings]()), "efforts") {
		if !keys[name] {
			t.Errorf("example settings entry omits yaml key %q", name)
		}
	}
	if len(seq.Content[1].Content) != 0 {
		t.Error("example settings entry renders settings that are not known")
	}
}

// TestSmallModelNodeCoversAllSmallKeys guards the nested small block the same way:
// a new SmallModelConfig field that smallModelNode forgets would silently vanish
// from the generated example.
func TestSmallModelNodeCoversAllSmallKeys(t *testing.T) {
	keys := mappingKeys(t, smallModelNode(SmallModelConfig{}))
	for _, name := range yamlTagNames(t, reflect.TypeFor[SmallModelConfig]()) {
		if !keys[name] {
			t.Errorf("example small block omits yaml key %q", name)
		}
	}
}

// TestExampleProvidersNodeCoversAllProviderKeys guards the providers section
// the same way.
func TestExampleProvidersNodeCoversAllProviderKeys(t *testing.T) {
	providers := exampleProvidersNode(DefaultConfig())
	if providers.Kind != yaml.MappingNode || len(providers.Content) != 2*len(defaultProviders) {
		t.Fatalf("providers node = %+v, want one entry per built-in provider", providers)
	}
	keys := mappingKeys(t, providers.Content[1])
	for _, name := range yamlTagNames(t, reflect.TypeFor[Provider]()) {
		if !keys[name] {
			t.Errorf("example provider omits yaml key %q", name)
		}
	}
}

// The generated example must show an env reference for a provider's key, never
// a resolved secret.
func TestExampleProviderAPIKeyStaysAnEnvReference(t *testing.T) {
	t.Setenv("MITTWALD_LLM_API_KEY", "resolved-key")
	data, err := ExampleYAML()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "resolved-key") {
		t.Fatal("example holds a resolved API key")
	}
	if !strings.Contains(string(data), "api_key: ${MITTWALD_LLM_API_KEY}") {
		t.Fatal("example does not show the mittwald key as an env reference")
	}
}
