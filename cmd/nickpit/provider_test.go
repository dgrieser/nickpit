package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dgrieser/nickpit/internal/config"
)

const providerTestConfig = `providers:
  one:
    base_url: http://one.example/v1
    api_key: one-key
  two:
    base_url: http://two.example/v1
    api_key: two-key
profiles:
  custom:
    provider: one
    model: some-model
`

func TestLoadProfileAppliesProviderFlags(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(providerTestConfig), 0o600); err != nil {
		t.Fatal(err)
	}

	a := &app{configPath: path, profile: "custom", profileSet: true}
	_, profile, err := a.loadProfile()
	if err != nil {
		t.Fatal(err)
	}
	if profile.Provider != "one" || profile.BaseURL != "http://one.example/v1" || profile.APIKey != "one-key" {
		t.Fatalf("endpoint = %q %q/%q", profile.Provider, profile.BaseURL, profile.APIKey)
	}
	if small := config.EffectiveSmallProfile(profile); small.BaseURL != profile.BaseURL {
		t.Fatalf("small base url = %q, want the profile's", small.BaseURL)
	}

	a = &app{configPath: path, profile: "custom", profileSet: true, provider: "two", smallProvider: "one"}
	_, profile, err = a.loadProfile()
	if err != nil {
		t.Fatal(err)
	}
	if profile.Provider != "two" || profile.BaseURL != "http://two.example/v1" || profile.APIKey != "two-key" {
		t.Fatalf("endpoint with --provider = %q %q/%q", profile.Provider, profile.BaseURL, profile.APIKey)
	}
	small := config.EffectiveSmallProfile(profile)
	if small.BaseURL != "http://one.example/v1" || small.APIKey != "one-key" {
		t.Fatalf("small endpoint with --small-provider = %q/%q", small.BaseURL, small.APIKey)
	}

	a = &app{configPath: path, profile: "custom", profileSet: true, provider: "nowhere"}
	if _, _, err := a.loadProfile(); err == nil || !strings.Contains(err.Error(), `provider "nowhere" not found`) {
		t.Fatalf("error = %v, want the unknown provider named", err)
	}
}

func TestProviderFlagsAreRegistered(t *testing.T) {
	root := newRootCmd()
	for _, flag := range []string{"provider", "small-provider"} {
		if root.PersistentFlags().Lookup(flag) == nil {
			t.Fatalf("--%s is not registered", flag)
		}
		if _, ok := root.GetFlagCompletionFunc(flag); !ok {
			t.Fatalf("no completion registered for --%s", flag)
		}
	}
}

func TestProviderCompletionsIncludeConfigAndBuiltins(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".nickpit.yaml"), []byte(providerTestConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	got := (&app{workDir: dir, configPath: ".nickpit.yaml"}).providerCompletions()
	for _, want := range []string{"openrouter", "mittwald", "one", "two"} {
		if !slices.Contains(got, want) {
			t.Fatalf("providers %v missing %q", got, want)
		}
	}
	if !slices.IsSorted(got) {
		t.Fatalf("providers not sorted: %v", got)
	}
}

// Completion reads a config file from before providers without migrating it.
func TestCompletionDoesNotMigrateTheConfigFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".nickpit.yaml")
	const legacy = "profiles:\n  team:\n    model: test\n    base_url: http://team.example/v1\n"
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := (&app{workDir: dir, configPath: ".nickpit.yaml"}).profileCompletions(); !slices.Contains(got, "team") {
		t.Fatalf("profiles %v missing team", got)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != legacy {
		t.Fatalf("completion changed the config file:\n%s", data)
	}
}

// A command that loads the profile more than once reports a config notice once.
func TestLoadProfileReportsConfigNoticeOnce(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to a read-only directory")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	const legacy = "profiles:\n  team:\n    model: test\n    base_url: http://team.example/v1\n    api_key: team-key\n"
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	// Read-only, so the file stays as it is and every load has the notice.
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	a := &app{configPath: path, profile: "team", profileSet: true}
	for range 2 {
		_, profile, err := a.loadProfile()
		if err != nil {
			t.Fatal(err)
		}
		if profile.BaseURL != "http://team.example/v1" || profile.APIKey != "team-key" {
			t.Fatalf("endpoint = %q/%q", profile.BaseURL, profile.APIKey)
		}
	}
	if len(a.configNotices) != 1 {
		t.Fatalf("config notices = %v, want one", a.configNotices)
	}
}
