package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// migratedConfig runs the migration and decodes its result.
func migratedConfig(t *testing.T, legacy string) (Config, string) {
	t.Helper()
	migrated, changed, err := migrateLegacyConfig([]byte(legacy), true)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("config was not migrated")
	}
	var cfg Config
	if err := yaml.Unmarshal(migrated, &cfg); err != nil {
		t.Fatalf("migrated config does not parse: %v\n%s", err, migrated)
	}
	return cfg, string(migrated)
}

func TestMigrateLegacyConfig(t *testing.T) {
	mittwald := DefaultConfig().Providers["mittwald"]
	tests := []struct {
		name   string
		legacy string
		check  func(t *testing.T, cfg Config, text string)
	}{
		{
			name: "a profile of its own gets a provider of its name",
			legacy: `
active_profile: custom
profiles:
  custom:
    model: some-model
    base_url: http://localhost:10000/v1
    api_key: ${CUSTOM_KEY}
    supported_models:
      - model: some-model
        default_effort: low
    max_findings: 5
`,
			check: func(t *testing.T, cfg Config, text string) {
				provider := cfg.Providers["custom"]
				if provider.BaseURL != "http://localhost:10000/v1" || provider.APIKey != "${CUSTOM_KEY}" {
					t.Fatalf("provider = %+v", provider)
				}
				if len(provider.Models) != 1 || provider.Models[0].DefaultEffort != "low" {
					t.Fatalf("models = %+v", provider.Models)
				}
				profile := cfg.Profiles["custom"]
				if profile.Provider != "custom" || profile.Model != "some-model" || profile.MaxFindings != 5 {
					t.Fatalf("profile = %+v", profile)
				}
				if strings.Contains(text, "supported_models") {
					t.Fatalf("supported_models is still there:\n%s", text)
				}
				if cfg.ActiveProfile != "custom" {
					t.Fatalf("active profile = %q", cfg.ActiveProfile)
				}
			},
		},
		{
			name: "a built-in profile on its endpoint overlays its built-in provider",
			legacy: `
profiles:
  default:
    model: some-model
    api_key: my-key
  mittwald:
    base_url: ` + mittwald.BaseURL + `/
    supported_models:
      - model: extra-model
`,
			check: func(t *testing.T, cfg Config, _ string) {
				if len(cfg.Providers) != 2 {
					t.Fatalf("providers = %+v", cfg.Providers)
				}
				openrouter := cfg.Providers[DefaultFallbackProfileName]
				if openrouter.BaseURL != "" || openrouter.APIKey != "my-key" {
					t.Fatalf("openrouter overlay = %+v, want only the key", openrouter)
				}
				if cfg.Profiles["default"].Provider != DefaultFallbackProfileName {
					t.Fatalf("default provider = %q", cfg.Profiles["default"].Provider)
				}
				overlay := cfg.Providers["mittwald"]
				if overlay.BaseURL != mittwald.BaseURL+"/" || len(overlay.Models) != 1 {
					t.Fatalf("mittwald overlay = %+v", overlay)
				}
				if cfg.Profiles["mittwald"].Provider != "mittwald" {
					t.Fatalf("mittwald provider = %q", cfg.Profiles["mittwald"].Provider)
				}
			},
		},
		{
			name: "a built-in profile moved to another endpoint gets its own provider",
			legacy: `
profiles:
  default:
    model: some-model
    base_url: http://localhost:11434/v1
`,
			check: func(t *testing.T, cfg Config, _ string) {
				if _, overlaid := cfg.Providers[DefaultFallbackProfileName]; overlaid {
					t.Fatal("the built-in provider was changed for a profile that left its endpoint")
				}
				if cfg.Providers["default"].BaseURL != "http://localhost:11434/v1" || cfg.Profiles["default"].Provider != "default" {
					t.Fatalf("providers = %+v, profile provider = %q", cfg.Providers, cfg.Profiles["default"].Provider)
				}
			},
		},
		{
			name: "a provider name that is taken gets a number",
			legacy: `
profiles:
  openrouter:
    model: some-model
    base_url: http://localhost:11434/v1
  deepseek-2:
    model: other-model
    base_url: http://localhost:11435/v1
  deepseek:
    base_url: http://localhost:11436/v1
`,
			check: func(t *testing.T, cfg Config, _ string) {
				// "openrouter" and "deepseek" are built-in providers that
				// other profiles run on.
				if got := cfg.Profiles["openrouter"].Provider; got != "openrouter-2" {
					t.Fatalf("openrouter provider = %q", got)
				}
				if got := cfg.Profiles["deepseek-2"].Provider; got != "deepseek-2" {
					t.Fatalf("deepseek-2 provider = %q", got)
				}
				if got := cfg.Profiles["deepseek"].Provider; got != "deepseek-3" {
					t.Fatalf("deepseek provider = %q", got)
				}
				if cfg.Providers["deepseek-3"].BaseURL != "http://localhost:11436/v1" {
					t.Fatalf("providers = %+v", cfg.Providers)
				}
			},
		},
		{
			name: "a small endpoint gets its own provider",
			legacy: `
profiles:
  custom:
    model: some-model
    base_url: http://localhost:10000/v1
    api_key: primary-key
    small:
      model: small-model
      base_url: https://llm.example/v1
      api_key: small-key
`,
			check: func(t *testing.T, cfg Config, _ string) {
				small := cfg.Providers["custom-small"]
				if small.BaseURL != "https://llm.example/v1" || small.APIKey != "small-key" || len(small.Models) != 0 {
					t.Fatalf("small provider = %+v", small)
				}
				profile := cfg.Profiles["custom"]
				if profile.Small.Provider != "custom-small" || profile.Small.Model != "small-model" {
					t.Fatalf("small = %+v", profile.Small)
				}
			},
		},
		{
			name: "a small block on the same endpoint and key inherits the provider",
			legacy: `
profiles:
  custom:
    model: some-model
    base_url: http://localhost:10000/v1
    small:
      model: small-model
      base_url: http://localhost:10000/v1/
`,
			check: func(t *testing.T, cfg Config, text string) {
				if len(cfg.Providers) != 1 || cfg.Profiles["custom"].Small.Provider != "" {
					t.Fatalf("providers = %+v, small = %+v", cfg.Providers, cfg.Profiles["custom"].Small)
				}
				if strings.Count(text, "base_url") != 1 {
					t.Fatalf("the small base_url is still there:\n%s", text)
				}
			},
		},
		{
			name: "another small key on the same endpoint keeps the known models",
			legacy: `
profiles:
  custom:
    model: some-model
    base_url: http://localhost:10000/v1
    api_key: primary-key
    supported_models:
      - model: small-model
        default_effort: low
    small:
      model: small-model
      api_key: small-key
  mittwald:
    small:
      api_key: other-mittwald-key
`,
			check: func(t *testing.T, cfg Config, _ string) {
				small := cfg.Providers["custom-small"]
				if small.BaseURL != "http://localhost:10000/v1" || small.APIKey != "small-key" {
					t.Fatalf("small provider = %+v", small)
				}
				if len(small.Models) != 1 || small.Models[0].DefaultEffort != "low" {
					t.Fatalf("small models = %+v", small.Models)
				}
				// The built-in profile had the built-in models on that
				// endpoint; its small model keeps them.
				builtIn := cfg.Providers["mittwald-small"]
				if builtIn.BaseURL != mittwald.BaseURL || builtIn.APIKey != "other-mittwald-key" || len(builtIn.Models) != len(mittwald.Models) {
					t.Fatalf("mittwald small provider = %+v", builtIn)
				}
				if cfg.Profiles["mittwald"].Provider != "" {
					t.Fatalf("mittwald provider = %q, want it left to the built-in profile", cfg.Profiles["mittwald"].Provider)
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, text := migratedConfig(t, tc.legacy)
			tc.check(t, cfg, text)
			// A migrated config is not migrated again.
			if _, changed, err := migrateLegacyConfig([]byte(text), true); err != nil || changed {
				t.Fatalf("second migration: changed=%v err=%v", changed, err)
			}
		})
	}
}

func TestMigrateLegacyConfigKeepsCommentsOrderAndReferences(t *testing.T) {
	_, text := migratedConfig(t, `# my config
active_profile: custom
profiles:
  custom:
    # the model
    model: some-model
    base_url: ${CUSTOM_URL} # where it runs
    # the key
    api_key: ${CUSTOM_KEY}
    max_findings: 5
`)
	want := `# my config
active_profile: custom
providers:
  custom:
    base_url: ${CUSTOM_URL} # where it runs
    # the key
    api_key: ${CUSTOM_KEY}
profiles:
  custom:
    provider: custom
    # the model
    model: some-model
    max_findings: 5
`
	if text != want {
		t.Fatalf("migrated config:\n%s\nwant:\n%s", text, want)
	}
}

func TestMigrateLegacyConfigLeavesOtherConfigsAlone(t *testing.T) {
	for name, config := range map[string]string{
		"providers layout": "providers:\n  local:\n    base_url: http://localhost/v1\nprofiles:\n  custom:\n    provider: local\n",
		"no endpoint keys": "profiles:\n  mittwald:\n    max_findings: 5\n",
		"no profiles":      "active_profile: mittwald\n",
		"empty":            "",
		"not yaml":         "profiles: [",
	} {
		t.Run(name, func(t *testing.T) {
			migrated, changed, err := migrateLegacyConfig([]byte(config), true)
			if err != nil || changed || string(migrated) != config {
				t.Fatalf("changed=%v err=%v config=%q", changed, err, migrated)
			}
		})
	}
}

func TestMigrateLegacyConfigRejectsMixedLayouts(t *testing.T) {
	for name, config := range map[string]string{
		"profile": "profiles:\n  custom:\n    provider: mittwald\n    base_url: http://localhost/v1\n",
		"small":   "profiles:\n  custom:\n    provider: mittwald\n    small:\n      provider: mistral\n      api_key: key\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := migrateLegacyConfig([]byte(config), true)
			if err == nil || !strings.Contains(err.Error(), `"custom"`) {
				t.Fatalf("error = %v, want it to name the profile", err)
			}
		})
	}
}

// An empty providers key is filled, not doubled.
func TestMigrateLegacyConfigFillsEmptyProvidersKey(t *testing.T) {
	cfg, text := migratedConfig(t, "providers:\nprofiles:\n  custom:\n    base_url: http://localhost/v1\n")
	if strings.Count(text, "providers:") != 1 || cfg.Providers["custom"].BaseURL != "http://localhost/v1" {
		t.Fatalf("migrated config:\n%s", text)
	}
}

// A profile in the providers layout whose small block still holds a key gets a
// small provider on the endpoint of the provider the profile names.
func TestMigrateLegacySmallKeyOfAProfileWithProvider(t *testing.T) {
	cfg, _ := migratedConfig(t, `
providers:
  local:
    base_url: http://localhost:10000/v1
profiles:
  custom:
    provider: local
    small:
      api_key: small-key
`)
	small := cfg.Providers["custom-small"]
	if small.BaseURL != "http://localhost:10000/v1" || small.APIKey != "small-key" {
		t.Fatalf("small provider = %+v", small)
	}
}

// The small provider of a small block that only held a key sits on the endpoint
// of the profile's provider, so it knows the same models: the ones that provider
// declares, laid over the built-in ones of its name.
func TestMigratedSmallProviderKnowsTheModelsOfTheProfilesProvider(t *testing.T) {
	mittwald := DefaultConfig().Providers["mittwald"]
	first := mittwald.Models[0].Model
	tests := []struct {
		name     string
		legacy   string
		provider string
		baseURL  string
		models   int
		effort   map[string]string
	}{
		{
			name: "models of the provider the profile names",
			legacy: `
providers:
  local:
    base_url: http://localhost:10000/v1
    models:
      - model: some-model
        default_effort: low
profiles:
  custom:
    provider: local
    small:
      api_key: small-key
`,
			provider: "custom-small",
			baseURL:  "http://localhost:10000/v1",
			models:   1,
			effort:   map[string]string{"some-model": "low"},
		},
		{
			name: "a built-in profile on another provider leaves its built-in models behind",
			legacy: `
providers:
  local:
    base_url: http://localhost:10000/v1
profiles:
  mittwald:
    provider: local
    small:
      api_key: small-key
`,
			provider: "mittwald-small",
			baseURL:  "http://localhost:10000/v1",
		},
		{
			name: "built-in models of an untouched built-in provider",
			legacy: `
profiles:
  mittwald:
    small:
      api_key: small-key
`,
			provider: "mittwald-small",
			baseURL:  mittwald.BaseURL,
			models:   len(mittwald.Models),
		},
		{
			name: "models written for a built-in provider replace by name",
			legacy: `
providers:
  mittwald:
    models:
      - model: ` + first + `
        default_effort: low
      - model: another-model
profiles:
  mittwald:
    small:
      api_key: small-key
`,
			provider: "mittwald-small",
			baseURL:  mittwald.BaseURL,
			models:   len(mittwald.Models) + 1,
			effort:   map[string]string{first: "low"},
		},
		{
			name: "an empty models list drops the built-in ones",
			legacy: `
providers:
  mittwald:
    models: []
profiles:
  mittwald:
    small:
      api_key: small-key
`,
			provider: "mittwald-small",
			baseURL:  mittwald.BaseURL,
		},
		{
			name: "a built-in provider moved to another endpoint",
			legacy: `
providers:
  mittwald:
    base_url: http://proxy.example/v1
profiles:
  mittwald:
    small:
      api_key: small-key
`,
			provider: "mittwald-small",
			baseURL:  "http://proxy.example/v1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, text := migratedConfig(t, tt.legacy)
			small := cfg.Providers[tt.provider]
			if small.BaseURL != tt.baseURL || small.APIKey != "small-key" {
				t.Fatalf("small provider = %+v\n%s", small, text)
			}
			if len(small.Models) != tt.models {
				t.Fatalf("models = %d, want %d\n%s", len(small.Models), tt.models, text)
			}
			for name, effort := range tt.effort {
				found := 0
				for _, known := range small.Models {
					if known.Model != name {
						continue
					}
					found++
					if known.DefaultEffort != effort {
						t.Fatalf("%s default_effort = %q, want %q", name, known.DefaultEffort, effort)
					}
				}
				if found != 1 {
					t.Fatalf("%s is listed %d times\n%s", name, found, text)
				}
			}

			// What the small model knows equals what the profile knows.
			path := writeConfig(t, text)
			profileName := strings.TrimSuffix(tt.provider, "-small")
			_, profile, err := Load(path, Overrides{Profile: profileName, Model: "some-model"})
			if err != nil {
				t.Fatal(err)
			}
			effective := EffectiveSmallProfile(profile)
			if len(effective.SupportedModels) != len(profile.SupportedModels) {
				t.Fatalf("small knows %d models, the profile %d", len(effective.SupportedModels), len(profile.SupportedModels))
			}
		})
	}
}

// Built-in models hold for the built-in endpoint only: with a variable as the
// endpoint of the profile's provider, the file is not rewritten.
func TestMigrateLegacySmallKeyKeepsFileWhenProviderEndpointIsAVariable(t *testing.T) {
	t.Setenv("NICKPIT_TEST_ENDPOINT", DefaultConfig().Providers["mittwald"].BaseURL)
	_, _, err := migrateLegacyConfig([]byte(`
providers:
  mittwald:
    base_url: ${NICKPIT_TEST_ENDPOINT}
profiles:
  mittwald:
    small:
      api_key: small-key
`), true)
	if _, ok := errors.AsType[*manualMigration](err); !ok {
		t.Fatalf("err = %v, want a manual migration", err)
	}
}

// configBackups points the backup directory at a temporary one and returns a
// function that lists the backups written there.
func configBackups(t *testing.T) func() []string {
	t.Helper()
	cache := t.TempDir()
	t.Setenv("NICKPIT_CACHE_DIR", cache)
	return func() []string {
		t.Helper()
		files, err := filepath.Glob(filepath.Join(cache, "config-backups", "*"))
		if err != nil {
			t.Fatal(err)
		}
		return files
	}
}

// assertNoCopyBeside fails when the directory of a config file holds anything
// but that file: a copy of it there would not be covered by an ignore rule for
// the config file.
func assertNoCopyBeside(t *testing.T, path string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != filepath.Base(path) {
			t.Fatalf("%s beside the config file", entry.Name())
		}
	}
}

const legacyConfigFile = `# before providers
active_profile: custom
profiles:
  custom:
    model: some-model
    base_url: http://localhost:10000/v1
    api_key: ${NICKPIT_TEST_LEGACY_KEY}
    supported_models:
      - model: some-model
        default_effort: low
        settings:
          - temperature: 0.3
    small:
      model: small-model
      base_url: https://llm.example/v1
      api_key: small-key
`

func assertLegacyProfile(t *testing.T, profile Profile) {
	t.Helper()
	if profile.Provider != "custom" || profile.BaseURL != "http://localhost:10000/v1" || profile.APIKey != "resolved-key" {
		t.Fatalf("endpoint = %q %q/%q", profile.Provider, profile.BaseURL, profile.APIKey)
	}
	assertRequestSettings(t, "primary", profile, requestSettings{Model: "some-model", ReasoningEffort: "low", Temperature: new(0.3)})
	small := EffectiveSmallProfile(profile)
	if small.BaseURL != "https://llm.example/v1" || small.APIKey != "small-key" || small.Model != "small-model" {
		t.Fatalf("small endpoint = %q/%q model %q", small.BaseURL, small.APIKey, small.Model)
	}
}

func TestLoadMigratesLegacyConfigFile(t *testing.T) {
	t.Setenv("NICKPIT_TEST_LEGACY_KEY", "resolved-key")
	backups := configBackups(t)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(legacyConfigFile), 0o640); err != nil {
		t.Fatal(err)
	}

	cfg, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	assertLegacyProfile(t, profile)
	written := backups()
	if len(written) != 1 || !strings.HasPrefix(filepath.Base(written[0]), "config.yaml.") {
		t.Fatalf("backups = %q", written)
	}
	if len(cfg.Notices) != 1 || !strings.Contains(cfg.Notices[0], "migrated "+path) || !strings.Contains(cfg.Notices[0], written[0]) {
		t.Fatalf("notices = %q", cfg.Notices)
	}
	// The previous version may hold keys: it is kept away from the file,
	// where an ignore rule for the config file would not cover it.
	assertNoCopyBeside(t, path)

	backup, err := os.ReadFile(written[0])
	if err != nil {
		t.Fatal(err)
	}
	if string(backup) != legacyConfigFile {
		t.Fatalf("backup:\n%s", backup)
	}
	rewritten, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(rewritten)
	if !strings.Contains(text, "providers:") || strings.Contains(text, "supported_models") {
		t.Fatalf("rewritten file:\n%s", text)
	}
	// The reference stays a reference; the resolved key must not reach the file.
	if !strings.Contains(text, "${NICKPIT_TEST_LEGACY_KEY}") || strings.Contains(text, "resolved-key") {
		t.Fatalf("rewritten file lost the key reference:\n%s", text)
	}
	if !strings.HasPrefix(text, "# before providers\n") {
		t.Fatalf("rewritten file lost its comment:\n%s", text)
	}
	for file, mode := range map[string]os.FileMode{path: 0o640, written[0]: 0o600} {
		info, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != mode {
			t.Fatalf("%s mode = %v, want %v", file, info.Mode().Perm(), mode)
		}
	}

	// The second start finds the providers layout: nothing to migrate, the
	// same profile.
	cfg, profile, err = Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	assertLegacyProfile(t, profile)
	if len(cfg.Notices) != 0 {
		t.Fatalf("notices on the second load = %q", cfg.Notices)
	}
	if again := backups(); len(again) != 1 {
		t.Fatalf("backups after the second load = %q", again)
	}
}

// A config file that cannot be rewritten (a read-only mount) still loads as
// migrated, on every start.
func TestLoadMigratesReadOnlyLegacyConfigInMemory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to a read-only directory")
	}
	t.Setenv("NICKPIT_TEST_LEGACY_KEY", "resolved-key")
	backups := configBackups(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(legacyConfigFile), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	for range 2 {
		cfg, profile, err := Load(path, Overrides{})
		if err != nil {
			t.Fatal(err)
		}
		assertLegacyProfile(t, profile)
		if len(cfg.Notices) != 1 || !strings.Contains(cfg.Notices[0], "could not be rewritten") {
			t.Fatalf("notices = %q", cfg.Notices)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != legacyConfigFile {
		t.Fatalf("read-only config changed:\n%s", data)
	}
	// The file stays, so no copy of it stays either.
	if written := backups(); len(written) != 0 {
		t.Fatalf("backup of a file that was not rewritten: %q", written)
	}
}

// A linked config file is rewritten where it lives; the link stays a link.
func TestLoadMigratesLegacyConfigBehindSymlink(t *testing.T) {
	t.Setenv("NICKPIT_TEST_LEGACY_KEY", "resolved-key")
	backups := configBackups(t)
	target := filepath.Join(t.TempDir(), "real.yaml")
	if err := os.WriteFile(target, []byte(legacyConfigFile), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	_, profile, err := Load(link, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	assertLegacyProfile(t, profile)
	info, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("the config link was replaced by a file")
	}
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "providers:") {
		t.Fatalf("link target was not migrated:\n%s", data)
	}
	if written := backups(); len(written) != 1 || !strings.HasPrefix(filepath.Base(written[0]), "real.yaml.") {
		t.Fatalf("backups = %q, want one of the link target", written)
	}
	assertNoCopyBeside(t, target)
}

// A profile that takes shape only once its ${VAR} references are expanded
// cannot be rewritten with the references intact, so it is migrated for the run
// only.
func TestLoadMigratesLegacyConfigThatNeedsExpansion(t *testing.T) {
	t.Setenv("NICKPIT_TEST_LEGACY_BLOCK", "{model: some-model, base_url: \"http://localhost:10000/v1\", api_key: block-key}")
	legacy := "active_profile: custom\nprofiles:\n  custom: ${NICKPIT_TEST_LEGACY_BLOCK}\n"
	path := writeConfig(t, legacy)

	cfg, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.BaseURL != "http://localhost:10000/v1" || profile.APIKey != "block-key" {
		t.Fatalf("endpoint = %q/%q", profile.BaseURL, profile.APIKey)
	}
	if len(cfg.Notices) != 1 || !strings.Contains(cfg.Notices[0], "not rewritten") {
		t.Fatalf("notices = %q", cfg.Notices)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != legacy {
		t.Fatalf("config changed:\n%s", data)
	}
}

// A small provider on the profile's endpoint keeps the reference the profile
// has there, so it follows the variable as the profile does.
func TestMigrateLegacyConfigKeepsEndpointReferenceForSmallProvider(t *testing.T) {
	t.Setenv("NICKPIT_TEST_LLM_URL", "http://first.example/v1")
	cfg, text := migratedConfig(t, `
profiles:
  custom:
    model: some-model
    base_url: ${NICKPIT_TEST_LLM_URL} # where it runs
    api_key: primary-key
    small:
      model: small-model
      api_key: small-key
`)
	if got := cfg.Providers["custom-small"].BaseURL; got != "${NICKPIT_TEST_LLM_URL}" {
		t.Fatalf("small provider base url = %q, want the reference\n%s", got, text)
	}
	if strings.Contains(text, "first.example") {
		t.Fatalf("the expanded endpoint reached the file:\n%s", text)
	}
	if strings.Count(text, "# where it runs") != 1 {
		t.Fatalf("the comment was copied with the reference:\n%s", text)
	}
}

// Where the old layout fell back to the profile's value while a variable is
// empty, or matched the profile's endpoint only by what a variable holds today,
// the file is left as it is: rewritten, it would lose the reference.
func TestLoadKeepsEnvDependentLegacyConfigFile(t *testing.T) {
	tests := []struct {
		name      string
		base      string
		small     string
		env       map[string]string
		wantURL   string
		wantKey   string
		wantNamed string
	}{
		{
			name:      "small key reference that is empty now",
			small:     "api_key: ${NICKPIT_TEST_SMALL_KEY}",
			wantURL:   "http://primary.example/v1",
			wantKey:   "primary-key",
			wantNamed: "small.api_key",
		},
		{
			name:      "small endpoint reference that is empty now",
			small:     "base_url: ${NICKPIT_TEST_SMALL_URL}\n      api_key: small-key",
			wantURL:   "http://primary.example/v1",
			wantKey:   "small-key",
			wantNamed: "small.base_url",
		},
		{
			name:      "small endpoint reference that equals the profile's now",
			small:     "base_url: ${NICKPIT_TEST_SMALL_URL}",
			env:       map[string]string{"NICKPIT_TEST_SMALL_URL": "http://primary.example/v1"},
			wantURL:   "http://primary.example/v1",
			wantKey:   "primary-key",
			wantNamed: "small.base_url",
		},
		{
			// With a key of its own the small model would get a provider
			// that keeps the profile's known models: right only while the
			// variable names the profile's endpoint.
			name:      "small endpoint reference that equals the profile's now, with a key",
			small:     "base_url: ${NICKPIT_TEST_SMALL_URL}\n      api_key: small-key",
			env:       map[string]string{"NICKPIT_TEST_SMALL_URL": "http://primary.example/v1"},
			wantURL:   "http://primary.example/v1",
			wantKey:   "small-key",
			wantNamed: "small.base_url",
		},
		{
			// The small model is pinned to a literal endpoint that the
			// profile's variable names only today.
			name:      "profile endpoint reference that equals the small one now",
			base:      "${NICKPIT_TEST_PRIMARY_URL}",
			small:     "base_url: http://primary.example/v1",
			env:       map[string]string{"NICKPIT_TEST_PRIMARY_URL": "http://primary.example/v1"},
			wantURL:   "http://primary.example/v1",
			wantKey:   "primary-key",
			wantNamed: "base_url",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NICKPIT_TEST_SMALL_KEY", "")
			t.Setenv("NICKPIT_TEST_SMALL_URL", "")
			for name, value := range tc.env {
				t.Setenv(name, value)
			}
			base := tc.base
			if base == "" {
				base = "http://primary.example/v1"
			}
			legacy := "profiles:\n  custom:\n    model: some-model\n    base_url: " + base + "\n    api_key: primary-key\n    small:\n      model: small-model\n      " + tc.small + "\n"
			path := writeConfig(t, legacy)
			backups := configBackups(t)

			cfg, profile, err := Load(path, Overrides{Profile: "custom"})
			if err != nil {
				t.Fatal(err)
			}
			small := EffectiveSmallProfile(profile)
			if small.BaseURL != tc.wantURL || small.APIKey != tc.wantKey {
				t.Fatalf("small endpoint = %q/%q, want %q/%q", small.BaseURL, small.APIKey, tc.wantURL, tc.wantKey)
			}
			if len(cfg.Notices) != 1 || !strings.Contains(cfg.Notices[0], "not rewritten") || !strings.Contains(cfg.Notices[0], tc.wantNamed) {
				t.Fatalf("notices = %q, want one naming %s", cfg.Notices, tc.wantNamed)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != legacy {
				t.Fatalf("config changed:\n%s", data)
			}
			if written := backups(); len(written) != 0 {
				t.Fatalf("backup of a file that was not rewritten: %q", written)
			}
		})
	}
}

// With the variable set, the same reference has one meaning and is migrated as
// a reference.
func TestLoadMigratesSmallKeyReferenceThatIsSet(t *testing.T) {
	t.Setenv("NICKPIT_TEST_SMALL_KEY", "resolved-small-key")
	path := writeConfig(t, "profiles:\n  custom:\n    model: some-model\n    base_url: http://primary.example/v1\n    api_key: primary-key\n    small:\n      model: small-model\n      api_key: ${NICKPIT_TEST_SMALL_KEY}\n")
	cfg, profile, err := Load(path, Overrides{Profile: "custom"})
	if err != nil {
		t.Fatal(err)
	}
	if small := EffectiveSmallProfile(profile); small.APIKey != "resolved-small-key" || small.BaseURL != "http://primary.example/v1" {
		t.Fatalf("small endpoint = %q/%q", small.BaseURL, small.APIKey)
	}
	if len(cfg.Notices) != 1 || !strings.Contains(cfg.Notices[0], "migrated "+path) {
		t.Fatalf("notices = %q", cfg.Notices)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "api_key: ${NICKPIT_TEST_SMALL_KEY}") || strings.Contains(string(data), "resolved-small-key") {
		t.Fatalf("rewritten file lost the key reference:\n%s", data)
	}
}

// A built-in profile that moved to another endpoint kept the key reference of
// its built-in provider; the provider it gets keeps it too.
func TestMigrateLegacyConfigKeepsBuiltInKeyOnAnotherEndpoint(t *testing.T) {
	cfg, text := migratedConfig(t, `
profiles:
  default:
    model: some-model
    base_url: https://proxy.example/v1
  mittwald:
    base_url: https://other.example/v1
    api_key: own-key
`)
	if got := cfg.Providers["default"]; got.BaseURL != "https://proxy.example/v1" || got.APIKey != "${OPENROUTER_API_KEY}" {
		t.Fatalf("default provider = %+v\n%s", got, text)
	}
	// "mittwald" is a built-in provider on another endpoint, so the profile
	// gets one of its own, with the key it wrote.
	if got := cfg.Providers["mittwald-2"]; got.BaseURL != "https://other.example/v1" || got.APIKey != "own-key" {
		t.Fatalf("mittwald provider = %+v\n%s", got, text)
	}
}

func TestLoadKeepsBuiltInKeyOfMigratedProfile(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "openrouter-key")
	path := writeConfig(t, "profiles:\n  default:\n    model: some-model\n    base_url: https://proxy.example/v1\n")
	_, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.BaseURL != "https://proxy.example/v1" || profile.APIKey != "openrouter-key" {
		t.Fatalf("endpoint = %q/%q", profile.BaseURL, profile.APIKey)
	}
}

// Profiles that share their endpoint through anchors and merge keys load as
// before; the file is left alone, since the shared keys cannot move to a
// provider without changing the other profiles.
func TestLoadMigratesLegacyConfigWithAnchorsInMemory(t *testing.T) {
	const legacy = `active_profile: second
profiles:
  first: &shared
    model: first-model
    base_url: http://shared.example/v1
    api_key: shared-key
    supported_models:
      - model: second-model
        default_effort: low
        settings:
          - temperature: 0.3
    small: &small
      model: small-model
      base_url: https://small.example/v1
      api_key: small-key
  second:
    <<: *shared
    model: second-model
  third:
    <<: [*shared]
    base_url: http://third.example/v1
    small:
      <<: *small
      model: other-small-model
  fourth: *shared
`
	path := writeConfig(t, legacy)

	type endpoint struct{ url, key, small, smallKey, smallModel string }
	for name, want := range map[string]endpoint{
		"first":  {"http://shared.example/v1", "shared-key", "https://small.example/v1", "small-key", "small-model"},
		"second": {"http://shared.example/v1", "shared-key", "https://small.example/v1", "small-key", "small-model"},
		"third":  {"http://third.example/v1", "shared-key", "https://small.example/v1", "small-key", "other-small-model"},
		"fourth": {"http://shared.example/v1", "shared-key", "https://small.example/v1", "small-key", "small-model"},
	} {
		cfg, profile, err := Load(path, Overrides{Profile: name})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		small := EffectiveSmallProfile(profile)
		got := endpoint{profile.BaseURL, profile.APIKey, small.BaseURL, small.APIKey, small.Model}
		if got != want {
			t.Fatalf("%s endpoint = %+v, want %+v", name, got, want)
		}
		if len(cfg.Notices) != 1 || !strings.Contains(cfg.Notices[0], "not rewritten") || !strings.Contains(cfg.Notices[0], "anchors") {
			t.Fatalf("%s notices = %q", name, cfg.Notices)
		}
	}

	// The models every profile merged in are known to each of them.
	_, second, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	assertRequestSettings(t, "second", second, requestSettings{Model: "second-model", ReasoningEffort: "low", Temperature: new(0.3)})

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != legacy {
		t.Fatalf("config changed:\n%s", data)
	}
}

// Anchors in a config that holds nothing to migrate change nothing.
func TestLoadConfigWithAnchorsInProvidersLayout(t *testing.T) {
	path := writeConfig(t, `
providers:
  local:
    base_url: http://localhost:10000/v1
profiles:
  first: &shared
    provider: local
    model: first-model
  second:
    <<: *shared
    model: second-model
`)
	cfg, profile, err := Load(path, Overrides{Profile: "second"})
	if err != nil {
		t.Fatal(err)
	}
	if profile.Provider != "local" || profile.Model != "second-model" || len(cfg.Notices) != 0 {
		t.Fatalf("profile = %q/%q, notices = %q", profile.Provider, profile.Model, cfg.Notices)
	}
}

// The profiles section itself may be an alias, or reach the document through a
// merge key at the top.
func TestLoadMigratesLegacyConfigWithAliasedProfilesSection(t *testing.T) {
	for name, legacy := range map[string]string{
		"alias": `x-profiles: &profiles
  custom:
    model: some-model
    base_url: http://shared.example/v1
    api_key: shared-key
active_profile: custom
profiles: *profiles
`,
		"merge at the top": `x-base: &base
  profiles:
    custom:
      model: some-model
      base_url: http://shared.example/v1
      api_key: shared-key
active_profile: custom
<<: *base
`,
	} {
		t.Run(name, func(t *testing.T) {
			path := writeConfig(t, legacy)
			cfg, profile, err := Load(path, Overrides{})
			if err != nil {
				t.Fatal(err)
			}
			if profile.BaseURL != "http://shared.example/v1" || profile.APIKey != "shared-key" || profile.Model != "some-model" {
				t.Fatalf("endpoint = %q/%q model %q", profile.BaseURL, profile.APIKey, profile.Model)
			}
			if len(cfg.Notices) != 1 || !strings.Contains(cfg.Notices[0], "anchors") {
				t.Fatalf("notices = %q", cfg.Notices)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != legacy {
				t.Fatalf("config changed:\n%s", data)
			}
		})
	}
}

// A legacy small block with only a key ran on the profile's endpoint, wherever
// a base URL for the run put it. Its provider, on the same endpoint, still
// does; what was known about models there does not follow to another host.
func TestMigratedKeyOnlySmallFollowsBaseURLOverride(t *testing.T) {
	const legacy = `
profiles:
  custom:
    model: some-model
    base_url: http://primary.example/v1
    api_key: primary-key
    supported_models:
      - model: small-model
        default_effort: low
    small:
      model: small-model
      api_key: small-key
`
	tests := []struct {
		name       string
		env        string
		flag       string
		want       string
		wantModels int
	}{
		{name: "no override", want: "http://primary.example/v1", wantModels: 1},
		{name: "environment", env: "http://moved.example/v1", want: "http://moved.example/v1"},
		{name: "flag", flag: "http://flag.example/v1", want: "http://flag.example/v1"},
		{name: "flag over environment", env: "http://moved.example/v1", flag: "http://flag.example/v1", want: "http://flag.example/v1"},
		{name: "the same endpoint keeps the models", flag: "http://primary.example/v1/", want: "http://primary.example/v1/", wantModels: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NICKPIT_BASE_URL", tc.env)
			path := writeConfig(t, legacy)
			// Twice: migrated in the first load, in the providers layout
			// in the second.
			for range 2 {
				_, profile, err := Load(path, Overrides{Profile: "custom", BaseURL: tc.flag})
				if err != nil {
					t.Fatal(err)
				}
				small := EffectiveSmallProfile(profile)
				if profile.BaseURL != tc.want || small.BaseURL != tc.want {
					t.Fatalf("endpoints = %q, small %q, want both %q", profile.BaseURL, small.BaseURL, tc.want)
				}
				if profile.APIKey != "primary-key" || small.APIKey != "small-key" {
					t.Fatalf("keys = %q, small %q", profile.APIKey, small.APIKey)
				}
				if len(small.SupportedModels) != tc.wantModels {
					t.Fatalf("small knows %d models, want %d", len(small.SupportedModels), tc.wantModels)
				}
			}
		})
	}
}

// A small model on a provider of another endpoint stays there.
func TestSmallProviderOnAnotherEndpointIgnoresBaseURLOverride(t *testing.T) {
	path := writeConfig(t, `
providers:
  local:
    base_url: http://localhost:10000/v1
  hosted:
    base_url: https://llm.example/v1
    api_key: hosted-key
profiles:
  custom:
    provider: local
    model: some-model
    small:
      provider: hosted
      model: small-model
`)
	_, profile, err := Load(path, Overrides{Profile: "custom", BaseURL: "http://flag.example/v1"})
	if err != nil {
		t.Fatal(err)
	}
	if small := EffectiveSmallProfile(profile); profile.BaseURL != "http://flag.example/v1" || small.BaseURL != "https://llm.example/v1" {
		t.Fatalf("endpoints = %q, small %q", profile.BaseURL, small.BaseURL)
	}
}

// The built-in models describe the built-in endpoint. A profile that names that
// endpoint through a variable cannot hand them to a small provider for good.
func TestLoadKeepsLegacyConfigWhoseBuiltInEndpointIsAVariable(t *testing.T) {
	mittwald := DefaultConfig().Providers["mittwald"]
	t.Setenv("NICKPIT_TEST_LLM_URL", mittwald.BaseURL)
	t.Setenv("MITTWALD_LLM_API_KEY", "mittwald-key")
	legacy := "profiles:\n  mittwald:\n    base_url: ${NICKPIT_TEST_LLM_URL}\n    small:\n      api_key: small-key\n"
	path := writeConfig(t, legacy)
	cfg, profile, err := Load(path, Overrides{Profile: "mittwald"})
	if err != nil {
		t.Fatal(err)
	}
	small := EffectiveSmallProfile(profile)
	if small.BaseURL != mittwald.BaseURL || small.APIKey != "small-key" || len(small.SupportedModels) != len(mittwald.Models) {
		t.Fatalf("small endpoint = %q/%q with %d models", small.BaseURL, small.APIKey, len(small.SupportedModels))
	}
	if len(cfg.Notices) != 1 || !strings.Contains(cfg.Notices[0], "not rewritten") {
		t.Fatalf("notices = %q", cfg.Notices)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != legacy {
		t.Fatalf("config changed (%v):\n%s", err, data)
	}
}

// A built-in profile whose base_url is a variable is laid over its built-in
// provider whatever the variable holds today: it then keeps following the
// variable, and falls back to the built-in endpoint when the variable is empty.
func TestMigratedBuiltInProfileFollowsEndpointVariable(t *testing.T) {
	mittwald := DefaultConfig().Providers["mittwald"]
	t.Setenv("MITTWALD_LLM_API_KEY", "mittwald-key")
	t.Setenv("NICKPIT_TEST_CUSTOM_URL", "https://proxy.example/v1")
	path := writeConfig(t, "profiles:\n  mittwald:\n    base_url: ${NICKPIT_TEST_CUSTOM_URL}\n")

	for _, step := range []struct {
		url        string
		want       string
		wantModels int
	}{
		{url: "https://proxy.example/v1", want: "https://proxy.example/v1"},
		// Migrated by now. Empty: the built-in endpoint, with its models.
		{url: "", want: mittwald.BaseURL, wantModels: len(mittwald.Models)},
		{url: mittwald.BaseURL, want: mittwald.BaseURL, wantModels: len(mittwald.Models)},
		{url: "https://other.example/v1", want: "https://other.example/v1"},
	} {
		t.Setenv("NICKPIT_TEST_CUSTOM_URL", step.url)
		_, profile, err := Load(path, Overrides{Profile: "mittwald"})
		if err != nil {
			t.Fatalf("%q: %v", step.url, err)
		}
		if profile.BaseURL != step.want || profile.APIKey != "mittwald-key" || len(profile.SupportedModels) != step.wantModels {
			t.Fatalf("%q: endpoint = %q/%q with %d models, want %q with %d", step.url, profile.BaseURL, profile.APIKey, len(profile.SupportedModels), step.want, step.wantModels)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "providers:\n  mittwald:\n    base_url: ${NICKPIT_TEST_CUSTOM_URL}\nprofiles:\n  mittwald:\n    provider: mittwald\n"
	if string(data) != want {
		t.Fatalf("migrated file:\n%s\nwant:\n%s", data, want)
	}
}

// A profile named by a variable may be a built-in one today and another one
// tomorrow, so the file is left as it is.
func TestLoadKeepsLegacyConfigWithVariableProfileName(t *testing.T) {
	t.Setenv("NICKPIT_TEST_PROFILE", "default")
	t.Setenv("OPENROUTER_API_KEY", "")
	const legacy = "profiles:\n  \"${NICKPIT_TEST_PROFILE}\":\n    model: some-model\n    api_key: test-key\n"
	path := writeConfig(t, legacy)
	cfg, profile, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if profile.BaseURL != DefaultConfig().Providers[DefaultFallbackProfileName].BaseURL || profile.APIKey != "test-key" {
		t.Fatalf("endpoint = %q/%q", profile.BaseURL, profile.APIKey)
	}
	if len(cfg.Notices) != 1 || !strings.Contains(cfg.Notices[0], "not rewritten") || !strings.Contains(cfg.Notices[0], "profile name") {
		t.Fatalf("notices = %q", cfg.Notices)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != legacy {
		t.Fatalf("config changed (%v):\n%s", err, data)
	}
}
