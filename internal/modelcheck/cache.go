package modelcheck

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/mittwald/cli-kit/ai/probe"
	"github.com/mittwald/cli-kit/fsx"

	"github.com/dgrieser/nickpit/internal/config"
	"github.com/dgrieser/nickpit/internal/model"
)

func DefaultCachePath() (string, error) {
	if dir := strings.TrimSpace(os.Getenv("NICKPIT_CACHE_DIR")); dir != "" {
		return filepath.Join(dir, "model-capabilities.json"), nil
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("modelcheck cache: resolving user cache dir: %w", err)
	}
	return filepath.Join(dir, "nickpit", "model-capabilities.json"), nil
}

// NormalizeBaseURL canonicalizes an endpoint for the cache key. It delegates to
// the shared definition so a cache hit and an "is this the same endpoint?"
// comparison elsewhere can never disagree.
func NormalizeBaseURL(baseURL string) string {
	return model.NormalizeBaseURL(baseURL)
}

func NormalizeModel(model string) string {
	return strings.TrimSpace(model)
}

// FindProfileCapabilityFor looks up a pre-declared capability for an explicit
// model in the models list of the profile's provider, rather than the
// profile's primary model. Used to resolve configured small-profile aliases.
func FindProfileCapabilityFor(profile config.Profile, model string) (config.ModelCapabilities, bool) {
	model = NormalizeModel(model)
	for _, capability := range profile.SupportedModels {
		if NormalizeModel(capability.Model) == model {
			return cloneCapability(capability), true
		}
	}
	return config.ModelCapabilities{}, false
}

func cache(path string) *probe.Cache[config.ModelCapabilities] {
	return &probe.Cache[config.ModelCapabilities]{Path: path, Model: func(v config.ModelCapabilities) string { return v.Model }}
}

func ReadCachedCapability(path, baseURL, model, settings string) (config.ModelCapabilities, bool, error) {
	return cache(path).Lookup(NormalizeBaseURL(baseURL), model, settings)
}

// Each call creates its own probe.Cache, so serialize the read-modify-write
// sequence across instances, including recovery from a malformed file.
var cacheWriteMu sync.Mutex

func WriteCachedCapability(path, baseURL, settings string, capability config.ModelCapabilities, detectedAt time.Time) error {
	cacheWriteMu.Lock()
	defer cacheWriteMu.Unlock()

	capability.Model = NormalizeModel(capability.Model)
	c := cache(path)
	entry := probe.Entry[config.ModelCapabilities]{
		BaseURL:    NormalizeBaseURL(baseURL),
		Settings:   settings,
		Capability: capability,
		DetectedAt: detectedAt,
	}
	err := c.Store(entry)
	if err == nil {
		return nil
	}
	// Recheck through Lookup to distinguish decoding failures (including
	// untyped time.Time errors) from a failed write or a concurrent repair.
	// Lookup reads the file and decodes it, returning os.ErrNotExist directly
	// for a missing file and wrapping *os.PathError for other read failures.
	_, _, readErr := c.Lookup(entry.BaseURL, capability.Model, settings)
	if readErr == nil || errors.Is(readErr, os.ErrNotExist) {
		return err
	}
	if _, ok := errors.AsType[*os.PathError](readErr); ok {
		return err
	}
	if err := fsx.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
		return err
	}
	return c.Store(entry)
}

func CapabilityFromResult(result Result) config.ModelCapabilities {
	summary := result.Summary()
	return config.ModelCapabilities{
		Model:           result.Model,
		Compatible:      summary.Compatible,
		Response:        summary.Response,
		Reasoning:       config.ReasoningCapabilities(summary.Reasoning),
		Tools:           summary.Tools,
		JSONSchema:      cloneBoolPtr(summary.JSONSchema),
		JSONResponse:    cloneBoolPtr(summary.JSONResponse),
		ToolsJSONSchema: cloneBoolPtr(summary.ToolsJSONSchema),
	}
}

// CapabilityNeedsReprobe reports whether a cached capability predates the
// combined tools+json_schema probe while both prerequisites pass — the exact
// case the combined probe exists for. Such entries must be re-probed instead
// of trusted, or a runtime that suppresses tool calls under json_schema would
// keep its response format enabled forever. Profile-declared capabilities are
// exempt by the caller: an explicit declaration is the operator's call.
func CapabilityNeedsReprobe(capability config.ModelCapabilities) bool {
	return capability.Tools &&
		capability.JSONSchema != nil && *capability.JSONSchema &&
		capability.ToolsJSONSchema == nil
}

func ResultFromCapability(capability config.ModelCapabilities, disableJSONResponseFormat bool) Result {
	effort := firstEffort(capability.Reasoning.Efforts)
	probes := []ProbeResult{
		{Name: "configured_no_tools", ReasoningEffort: effort, Reasoned: capability.Reasoning.Traces, Status: statusFor(capability.Response)},
		{Name: "configured_tools", ReasoningEffort: effort, Tools: true, Status: statusFor(capability.Tools)},
	}
	probes = append(probes,
		ProbeResult{Name: "configured_json_output", ReasoningEffort: effort, Status: optionalStatus(capability.JSONResponse), Error: optionalError(capability.JSONResponse)},
		ProbeResult{Name: "configured_json_schema", ReasoningEffort: effort, Status: optionalStatus(capability.JSONSchema), Error: optionalError(capability.JSONSchema)},
	)
	// Only materialize the combined probe when it actually ran: a nil pointer
	// means "never probed" and must surface as a Skipped placeholder, not as a
	// passed or failed probe.
	if capability.ToolsJSONSchema != nil {
		probes = append(probes, ProbeResult{Name: "configured_tools_json_schema", ReasoningEffort: effort, Tools: true, Status: statusFor(*capability.ToolsJSONSchema)})
	}
	return Result{
		Model:                     capability.Model,
		ConfiguredEffort:          effort,
		DisableJSONResponseFormat: disableJSONResponseFormat,
		Probes:                    probes,
		PassedEfforts:             append([]string(nil), capability.Reasoning.Efforts...),
	}
}

func cloneCapability(capability config.ModelCapabilities) config.ModelCapabilities {
	capability.Reasoning.Efforts = append([]string(nil), capability.Reasoning.Efforts...)
	capability.JSONSchema = cloneBoolPtr(capability.JSONSchema)
	capability.JSONResponse = cloneBoolPtr(capability.JSONResponse)
	capability.ToolsJSONSchema = cloneBoolPtr(capability.ToolsJSONSchema)
	return capability
}

func cloneBoolPtr(value *bool) *bool {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func statusFor(ok bool) Status {
	if ok {
		return StatusOK
	}
	return StatusFailed
}

func optionalStatus(ok *bool) Status {
	if ok == nil {
		return StatusOK
	}
	return statusFor(*ok)
}

// optionalError complements optionalStatus for probes reconstructed from a
// stored capability: the original probe error is not persisted, so a failed
// capability gets a short synthetic message instead of an empty one.
func optionalError(ok *bool) string {
	if ok == nil || *ok {
		return ""
	}
	return "reported unsupported by provider profile/cache"
}

func firstEffort(efforts []string) string {
	if len(efforts) == 0 {
		return ""
	}
	return efforts[0]
}
