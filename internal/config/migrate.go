package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/dgrieser/nickpit/internal/model"
	"github.com/mittwald/cli-kit/fsx"
	"gopkg.in/yaml.v3"
)

// Config files from before providers kept the endpoint in the profile:
// base_url, api_key and supported_models, and base_url and api_key in its small
// block. migrateLegacyConfig moves them into a providers section and makes the
// profile name the provider. It works on the YAML nodes, so comments, key order
// and ${VAR} references survive.
//
// The provider a profile ends up on:
//   - a built-in profile that kept its built-in endpoint overlays the built-in
//     provider it runs on (`default` overlays `openrouter`);
//   - every other profile gets a provider named after it.
//
// A small block with its own endpoint or key gets the provider `<profile>-small`.

const (
	legacyBaseURLKey         = "base_url"
	legacyAPIKeyKey          = "api_key"
	legacySupportedModelsKey = "supported_models"
)

// manualMigration reports a config file that is migrated for the run only,
// because the file itself cannot be rewritten without changing what it means:
//
//   - The migration would depend on what an environment variable holds right
//     now. The old layout let a small block fall back to the profile's endpoint
//     or key while a ${VAR} it names is empty; a provider cannot say that.
//     Written to the file, the choice made today would drop the reference or
//     point the small model at nothing.
//   - Its profiles share keys through YAML anchors or merge keys. A key that
//     moves to a provider would have to leave a mapping other profiles merge.
type manualMigration struct {
	reason string
}

func (e *manualMigration) Error() string { return e.reason }

func envDependentMigration(profile, key string) *manualMigration {
	return &manualMigration{reason: fmt.Sprintf("profile %q: %s refers to an environment variable that decides the layout", profile, key)}
}

// migrateLegacyConfig returns data in the providers layout. changed is false,
// and data returned as it is, when no profile holds a key that moved or data is
// not a YAML mapping (parsing it reports that).
//
// raw says that data still holds its ${VAR} references, as the file does, and
// that the result replaces the file. The migration then keeps every reference
// and every anchor, and fails with a *manualMigration where it cannot. Without
// raw the result is only read: anchors and merge keys are resolved first, which
// reads the same.
func migrateLegacyConfig(data []byte, raw bool) (migrated []byte, changed bool, err error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil || len(doc.Content) == 0 {
		return data, false, nil
	}
	root := doc.Content[0]
	// Shared mappings are resolved before anything is looked up: a key that a
	// profile merges in is a key it has, and the profiles section itself may
	// be an alias.
	shared := usesAnchors(root)
	if shared {
		budget := maxResolvedNodes
		resolved := resolveAnchors(root, &budget, 0)
		if budget < 0 {
			return nil, false, errors.New("the config expands to too many nodes through YAML anchors")
		}
		*root = *resolved
	}
	profiles := mappingValue(root, "profiles")
	if root.Kind != yaml.MappingNode || profiles == nil || profiles.Kind != yaml.MappingNode {
		return data, false, nil
	}

	migration := legacyMigration{defaults: DefaultConfig(), taken: map[string]bool{}, raw: raw}
	providers := mappingValue(root, "providers")
	if providers != nil && providers.Kind == yaml.MappingNode {
		migration.providers = providers
		for i := 0; i+1 < len(providers.Content); i += 2 {
			migration.taken[providers.Content[i].Value] = true
		}
	}
	for i := 0; i+1 < len(profiles.Content); i += 2 {
		if err := migration.profile(profiles.Content[i].Value, profiles.Content[i+1]); err != nil {
			return nil, false, err
		}
	}
	if len(migration.added) == 0 && !migration.changed {
		return data, false, nil
	}
	if shared && raw {
		return nil, false, &manualMigration{reason: "it shares keys through YAML anchors or merge keys"}
	}

	if len(migration.added) > 0 {
		switch {
		case providers == nil:
			providers = yamlMapping()
			root.Content = insertMappingEntry(root.Content, mappingIndex(root, "profiles"), "providers", providers)
		case providers.Kind != yaml.MappingNode:
			// An empty `providers:` key: fill it in place.
			*providers = *yamlMapping()
		}
		providers.Content = append(providers.Content, migration.added...)
	}

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return nil, false, fmt.Errorf("encoding yaml: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, false, fmt.Errorf("encoding yaml: %w", err)
	}
	return buf.Bytes(), true, nil
}

type legacyMigration struct {
	defaults *Config
	// taken holds the provider names of the file and those added so far.
	taken map[string]bool
	// raw says that the nodes still hold ${VAR} references.
	raw bool
	// providers is the providers section of the file, nil without one.
	providers *yaml.Node
	// added are the key and value nodes of the providers to append.
	added   []*yaml.Node
	changed bool
}

func (m *legacyMigration) profile(name string, node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return nil
	}
	small := mappingValue(node, "small")
	if small != nil && small.Kind != yaml.MappingNode {
		small = nil
	}
	hasLegacy := mappingValue(node, legacyBaseURLKey) != nil ||
		mappingValue(node, legacyAPIKeyKey) != nil ||
		mappingValue(node, legacySupportedModelsKey) != nil
	smallLegacy := mappingValue(small, legacyBaseURLKey) != nil || mappingValue(small, legacyAPIKeyKey) != nil
	if !hasLegacy && !smallLegacy {
		return nil
	}
	if m.raw && strings.Contains(name, "$") {
		// Which profile this is, a built-in one or not, hangs on the variable.
		return &manualMigration{reason: fmt.Sprintf("profile name %q is an environment reference", name)}
	}
	if hasLegacy && mappingValue(node, "provider") != nil {
		return fmt.Errorf("profile %q names a provider and still holds base_url, api_key or supported_models; move them to that provider", name)
	}
	if smallLegacy && mappingValue(small, "provider") != nil {
		return fmt.Errorf("profile %q: small names a provider and still holds base_url or api_key; move them to that provider", name)
	}

	baseURLKey, baseURL := m.removeValue(node, legacyBaseURLKey)
	apiKeyKey, apiKey := removeMappingEntry(node, legacyAPIKeyKey)
	modelsKey, models := removeMappingEntry(node, legacySupportedModelsKey)

	// The endpoint and the known models the profile had so far, to decide
	// where it goes and what its small model inherits.
	builtin, isBuiltin := m.defaults.Profiles[name]
	builtinProvider := m.defaults.Providers[builtin.Provider]
	endpoint, endpointNode := scalarValue(baseURL), baseURL
	keepsBuiltinEndpoint := isBuiltin && (endpoint == "" || model.SameEndpoint(endpoint, builtinProvider.BaseURL))
	// A base_url whose reference is empty now: the profile runs on the
	// endpoint it would have without the key, until the variable is set.
	unsetEndpoint := endpoint == "" && m.hasReference(baseURL)
	// The provider the profile runs on: the one it names, else the one of the
	// built-in profile of its name, else (for now) none.
	named := mappingValue(node, "provider")
	if m.hasReference(named) && smallLegacy {
		return envDependentMigration(name, "provider")
	}
	provider := scalarValue(named)
	if provider == "" && isBuiltin {
		provider = builtin.Provider
	}
	if endpoint == "" {
		endpoint, endpointNode = m.endpointOf(provider)
	}
	providerEntry := m.providerEntry(provider)

	if hasLegacy {
		entry := yamlMapping()
		// A built-in profile whose base_url is a ${VAR} ran on the built-in
		// endpoint while the variable is empty or names that endpoint, and
		// elsewhere otherwise. Laid over its built-in provider, the reference
		// keeps doing exactly that (mergeProviders); a provider of its own
		// would freeze what the variable says today.
		variableEndpoint := isBuiltin && m.hasReference(baseURL)
		switch {
		case (keepsBuiltinEndpoint || variableEndpoint) && !m.taken[builtin.Provider]:
			provider = builtin.Provider
			m.taken[provider] = true
		case variableEndpoint:
			return envDependentMigration(name, "base_url")
		default:
			provider = m.freeName(name)
			if baseURL == nil && endpoint != "" {
				baseURLKey, baseURL = yamlScalar(legacyBaseURLKey), endpointValue(endpoint, endpointNode)
			}
			// A built-in profile kept the key of its built-in provider when
			// it moved to another endpoint or wrote no key of its own.
			if apiKeyKey == nil && isBuiltin && builtinProvider.APIKey != "" {
				apiKeyKey, apiKey = yamlScalar(legacyAPIKeyKey), yamlScalar(canonicalEnvRef(builtinProvider.APIKey))
			}
		}
		appendMappingEntry(entry, baseURLKey, baseURL)
		appendMappingEntry(entry, apiKeyKey, apiKey)
		if modelsKey != nil {
			modelsKey.Value = "models"
		}
		appendMappingEntry(entry, modelsKey, models)
		providerEntry = entry
		m.added = append(m.added, yamlScalar(provider), entry)
		node.Content = insertMappingEntry(node.Content, 0, "provider", yamlScalar(provider))
		m.changed = true
	}
	if !smallLegacy {
		return nil
	}

	smallBaseURLKey, smallBaseURL := m.removeValue(small, legacyBaseURLKey)
	smallAPIKeyKey, smallAPIKey := removeMappingEntry(small, legacyAPIKeyKey)
	m.changed = true
	smallEndpoint, smallKey := scalarValue(smallBaseURL), scalarValue(smallAPIKey)
	sameEndpoint := smallEndpoint == "" || model.SameEndpoint(smallEndpoint, endpoint)
	// A reference that is empty now meant "the profile's value until the
	// variable is set", and one that equals the profile's endpoint now may
	// differ tomorrow. Neither can be dropped, and neither fits a provider.
	switch {
	case smallKey == "" && m.hasReference(smallAPIKey):
		return envDependentMigration(name, "small.api_key")
	case smallEndpoint == "" && m.hasReference(smallBaseURL):
		return envDependentMigration(name, "small.base_url")
	case sameEndpoint && m.hasReference(smallBaseURL):
		// Equal today: whether the small model inherits the provider, or
		// what is known about its models, hangs on the variable.
		return envDependentMigration(name, "small.base_url")
	case sameEndpoint && smallBaseURL != nil && (m.hasReference(baseURL) || m.hasReference(endpointNode)):
		// The same, with the variable on the profile's side: the small
		// model is pinned to its endpoint, the profile's may move away.
		return envDependentMigration(name, "base_url")
	}
	if sameEndpoint && smallKey == "" {
		// Same endpoint, same key: the small model inherits the provider.
		return nil
	}

	entry := yamlMapping()
	if smallBaseURL == nil && (unsetEndpoint || isBuiltin && m.hasReference(baseURL)) {
		// The small provider would copy a reference that is empty now, or
		// that falls back to the built-in endpoint once it is.
		return envDependentMigration(name, "base_url")
	}
	if smallBaseURL == nil && endpoint != "" {
		// The profile's endpoint as the file gives it: a reference stays one,
		// so the small model keeps following it.
		smallBaseURLKey, smallBaseURL = yamlScalar(legacyBaseURLKey), endpointValue(endpoint, endpointNode)
	}
	appendMappingEntry(entry, smallBaseURLKey, smallBaseURL)
	appendMappingEntry(entry, smallAPIKeyKey, smallAPIKey)
	if sameEndpoint {
		// Another key on the same endpoint: what the profile's provider knows
		// about its models still holds.
		known, dependsOnEnv := m.modelsOf(provider, providerEntry)
		if dependsOnEnv {
			return envDependentMigration(name, "base_url")
		}
		appendMappingEntry(entry, yamlScalar("models"), known)
	}
	smallProvider := m.freeName(name + "-small")
	m.added = append(m.added, yamlScalar(smallProvider), entry)
	small.Content = insertMappingEntry(small.Content, 0, "provider", yamlScalar(smallProvider))
	return nil
}

// endpointOf returns the base URL of a provider, as the file gives it (with
// its node) or else as the built-in provider of that name does.
func (m *legacyMigration) endpointOf(provider string) (string, *yaml.Node) {
	node := mappingValue(m.providerEntry(provider), legacyBaseURLKey)
	if endpoint := scalarValue(node); endpoint != "" {
		return endpoint, node
	}
	return m.defaults.Providers[provider].BaseURL, nil
}

// providerEntry returns the provider of that name as the file writes it, or as
// this migration has added it; nil when neither does.
func (m *legacyMigration) providerEntry(provider string) *yaml.Node {
	if provider == "" {
		return nil
	}
	if entry := mappingValue(m.providers, provider); entry != nil {
		return entry
	}
	for i := 0; i+1 < len(m.added); i += 2 {
		if m.added[i].Value == provider {
			return m.added[i+1]
		}
	}
	return nil
}

// modelsOf returns what a provider knows about its models, as a profile on it
// sees them: the built-in models of that name while the provider keeps the
// built-in endpoint, with the models entry writes laid over them by model name
// (mergeProviders). entry is the provider as the file or this migration writes
// it, nil for a built-in provider left alone. dependsOnEnv says that the
// answer hangs on a ${VAR} reference.
func (m *legacyMigration) modelsOf(provider string, entry *yaml.Node) (models *yaml.Node, dependsOnEnv bool) {
	written := mappingValue(entry, "models")
	if written != nil && written.Kind != yaml.SequenceNode {
		written = nil
	}
	if written != nil && len(written.Content) == 0 {
		// `models: []` drops the built-in ones.
		return nil, false
	}
	builtin := m.defaults.Providers[provider]
	if len(builtin.Models) == 0 {
		return cloneNode(written), false
	}
	baseURL := mappingValue(entry, legacyBaseURLKey)
	if m.hasReference(baseURL) {
		// The built-in models describe the built-in endpoint, which the
		// variable names today at most.
		return nil, true
	}
	if endpoint := scalarValue(baseURL); endpoint != "" && !model.SameEndpoint(endpoint, builtin.BaseURL) {
		return cloneNode(written), false
	}
	var names []string
	if written != nil {
		for _, item := range written.Content {
			name := mappingValue(item, "model")
			if m.hasReference(name) {
				return nil, true
			}
			names = append(names, scalarValue(name))
		}
	}
	var kept []ModelCapabilities
	for _, known := range builtin.Models {
		replaced := slices.ContainsFunc(names, func(name string) bool { return sameModelName(known.Model, name) })
		if !replaced {
			kept = append(kept, known)
		}
	}
	models = supportedModelsNode(kept)
	if written != nil {
		models.Content = append(models.Content, cloneNode(written).Content...)
	}
	if len(models.Content) == 0 {
		return nil, false
	}
	return models, false
}

// removeValue takes the entry for key out of a mapping like removeMappingEntry,
// but returns nothing for an entry without a value (`base_url:` or
// `base_url: ""`): it never meant anything, so it does not stand in the way of
// the value that applies instead.
func (m *legacyMigration) removeValue(node *yaml.Node, key string) (keyNode, valueNode *yaml.Node) {
	keyNode, valueNode = removeMappingEntry(node, key)
	if valueNode != nil && scalarValue(valueNode) == "" && !m.hasReference(valueNode) && valueNode.Kind == yaml.ScalarNode {
		return nil, nil
	}
	return keyNode, valueNode
}

// hasReference reports whether a scalar of the file holds a ${VAR} reference.
// Expanded data holds none: a "$" there is part of a value.
func (m *legacyMigration) hasReference(node *yaml.Node) bool {
	return m.raw && node != nil && node.Kind == yaml.ScalarNode && strings.Contains(node.Value, "$")
}

// endpointValue returns the value node for a base_url copied from another
// place: the node it has there, without its comments, so that a reference
// stays a reference; else the plain endpoint.
func endpointValue(endpoint string, node *yaml.Node) *yaml.Node {
	if node == nil {
		return yamlScalar(endpoint)
	}
	copied := cloneNode(node)
	copied.HeadComment, copied.LineComment, copied.FootComment = "", "", ""
	return copied
}

// freeName returns name, or name with a number appended, so that it is neither
// a provider of the file nor a built-in one: a migrated profile must not change
// the provider another profile runs on.
func (m *legacyMigration) freeName(name string) string {
	candidate := name
	for i := 2; ; i++ {
		_, builtin := m.defaults.Providers[candidate]
		if !builtin && !m.taken[candidate] {
			m.taken[candidate] = true
			return candidate
		}
		candidate = name + "-" + strconv.Itoa(i)
	}
}

// scalarValue returns the value of a scalar node with its ${VAR} references
// expanded, for comparison only: the node itself keeps them.
func scalarValue(node *yaml.Node) string {
	if node == nil || node.Kind != yaml.ScalarNode || node.Tag == "!!null" {
		return ""
	}
	return strings.TrimSpace(os.ExpandEnv(node.Value))
}

func mappingIndex(node *yaml.Node, key string) int {
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return i
		}
	}
	return len(node.Content)
}

// removeMappingEntry takes the entry for key out of a mapping and returns its
// key and value nodes, comments included. Both are nil without such an entry.
func removeMappingEntry(node *yaml.Node, key string) (keyNode, valueNode *yaml.Node) {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil, nil
	}
	index := mappingIndex(node, key)
	if index >= len(node.Content) {
		return nil, nil
	}
	keyNode, valueNode = node.Content[index], node.Content[index+1]
	node.Content = append(node.Content[:index:index], node.Content[index+2:]...)
	return keyNode, valueNode
}

func appendMappingEntry(node, keyNode, valueNode *yaml.Node) {
	if keyNode == nil || valueNode == nil {
		return
	}
	node.Content = append(node.Content, keyNode, valueNode)
}

func insertMappingEntry(content []*yaml.Node, index int, key string, value *yaml.Node) []*yaml.Node {
	entry := []*yaml.Node{yamlScalar(key), value}
	return append(content[:index:index], append(entry, content[index:]...)...)
}

// maxResolvedNodes bounds what resolving anchors may build, so that a file of
// nested aliases cannot grow without limit.
const maxResolvedNodes = 1 << 20

// usesAnchors reports whether an alias or a merge key occurs below node.
func usesAnchors(node *yaml.Node) bool {
	if node == nil {
		return false
	}
	if node.Kind == yaml.AliasNode || node.Tag == "!!merge" {
		return true
	}
	return slices.ContainsFunc(node.Content, usesAnchors)
}

// resolveAnchors returns node with every alias replaced by a copy of what it
// names and every merge key (`<<`) replaced by the keys it merges in, a key of
// the mapping itself winning over a merged one and an earlier merged mapping
// over a later one. Decoding the result gives what decoding node gives. budget
// counts the nodes built and goes negative when there are too many.
func resolveAnchors(node *yaml.Node, budget *int, depth int) *yaml.Node {
	if node == nil {
		return nil
	}
	*budget--
	if *budget < 0 || depth > 64 {
		*budget = -1
		return node
	}
	if node.Kind == yaml.AliasNode {
		return resolveAnchors(node.Alias, budget, depth+1)
	}
	resolved := *node
	resolved.Anchor = ""
	resolved.Content = nil
	if node.Kind != yaml.MappingNode {
		for _, child := range node.Content {
			resolved.Content = append(resolved.Content, resolveAnchors(child, budget, depth+1))
		}
		return &resolved
	}

	var merged []*yaml.Node
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if key.Tag == "!!merge" {
			merged = append(merged, resolveAnchors(value, budget, depth+1))
			continue
		}
		// The key is copied too: the migration renames and moves keys, and
		// a merged mapping hands the same key node to every profile.
		keyCopy := *key
		keyCopy.Anchor = ""
		resolved.Content = append(resolved.Content, &keyCopy, resolveAnchors(value, budget, depth+1))
	}
	for _, source := range merged {
		sources := []*yaml.Node{source}
		if source.Kind == yaml.SequenceNode {
			sources = source.Content
		}
		for _, mapping := range sources {
			if mapping.Kind != yaml.MappingNode {
				continue
			}
			for i := 0; i+1 < len(mapping.Content); i += 2 {
				if mappingValue(&resolved, mapping.Content[i].Value) == nil {
					resolved.Content = append(resolved.Content, mapping.Content[i], mapping.Content[i+1])
				}
			}
		}
	}
	return &resolved
}

func cloneNode(node *yaml.Node) *yaml.Node {
	if node == nil {
		return nil
	}
	cloned := *node
	cloned.Content = make([]*yaml.Node, len(node.Content))
	for i, child := range node.Content {
		cloned.Content[i] = cloneNode(child)
	}
	return &cloned
}

// rewriteMigratedConfig replaces the config file at path with its migrated
// contents and keeps the previous ones in the backup directory. It returns the
// notice to show: the migration applies to the run either way, so a file that
// cannot be written (a read-only mount) is not an error.
func rewriteMigratedConfig(path string, previous, migrated []byte) string {
	backup, err := replaceConfigFile(path, previous, migrated)
	if err != nil {
		return fmt.Sprintf("config: %s keeps base_url, api_key or supported_models in a profile; they moved to providers. The file was read as migrated but could not be rewritten: %v", path, err)
	}
	return fmt.Sprintf("config: migrated %s to the providers layout; the previous version is kept as %s", path, backup)
}

func replaceConfigFile(path string, previous, migrated []byte) (string, error) {
	// A linked config file is rewritten where it lives, the link stays.
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(target)
	if err != nil {
		return "", err
	}
	// A file that cannot be rewritten (a read-only mount) gets no backup: a
	// copy of it on every start would serve nothing.
	if err := probeWritable(filepath.Dir(target)); err != nil {
		return "", stableWriteError(target, err)
	}
	backup, err := writeConfigBackup(target, previous)
	if err != nil {
		return "", fmt.Errorf("keeping the previous version: %w", err)
	}
	// The backup stays also when this write fails: another process that
	// migrates the same contents may have reused it and rewritten its file.
	if err := fsx.WriteFile(target, migrated, info.Mode().Perm()); err != nil {
		return "", stableWriteError(target, err)
	}
	return backup, nil
}

// probeWritable reports why no file can be created in dir, as fsx.WriteFile
// has to for the rewrite.
func probeWritable(dir string) error {
	probe, err := os.CreateTemp(dir, ".tmp-")
	if err != nil {
		return err
	}
	name := probe.Name()
	_ = probe.Close()
	return os.Remove(name)
}

// stableWriteError names the config file instead of the temporary file a write
// went through: the notice has to read the same on every load.
func stableWriteError(target string, err error) error {
	if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
		err = pathErr.Err
	}
	return fmt.Errorf("writing %s: %w", target, err)
}

// configBackupDir resolves where the previous version of a migrated config file
// is kept: $NICKPIT_CACHE_DIR/config-backups when set, else
// <user cache dir>/nickpit/config-backups.
//
// Not beside the file: a config file may hold keys and tokens, and a repository
// that ignores .nickpit.yaml does not ignore a copy of it under another name.
func configBackupDir() (string, error) {
	if dir := strings.TrimSpace(os.Getenv("NICKPIT_CACHE_DIR")); dir != "" {
		return filepath.Join(dir, "config-backups"), nil
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("resolving user cache dir: %w", err)
	}
	return filepath.Join(dir, "nickpit", "config-backups"), nil
}

// writeConfigBackup writes the previous contents of the config file target to
// the backup directory, readable by the user only. The name carries a hash of
// the contents, so several processes that migrate the same file at once write
// the same backup, and another version of the file gets another one. A backup
// is never removed here: whoever wrote the same contents shares it.
func writeConfigBackup(target string, previous []byte) (string, error) {
	dir, err := configBackupDir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	sum := sha256.Sum256(previous)
	backup := filepath.Join(dir, filepath.Base(target)+"."+hex.EncodeToString(sum[:6])+".bak")
	if existing, err := os.ReadFile(backup); err == nil && bytes.Equal(existing, previous) { //nolint:gosec // G304: the backup path is built from the config path and a hash, inside the private backup directory
		return backup, nil
	}
	if err := fsx.WriteFile(backup, previous, 0o600); err != nil {
		return "", err
	}
	return backup, nil
}
