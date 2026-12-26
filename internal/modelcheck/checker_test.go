package modelcheck

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dgrieser/nickpit/internal/config"
	"github.com/dgrieser/nickpit/internal/llm"
	"github.com/dgrieser/nickpit/internal/logging"
	toolcatalog "github.com/dgrieser/nickpit/internal/tools"
)

type scriptedClient struct {
	mu        sync.Mutex
	responses []scriptedResponse
	reqs      []*llm.ReviewRequest
}

type scriptedResponse struct {
	resp *llm.ReviewResponse
	err  error
}

const validJSONProbeResponse = `{"check":"json_capability","status":"ok","confidence_score":0.9}`

// successfulEffortDiscoveryResponses scripts the no-tools effort-discovery
// responses for the given configured effort: one for the configured effort plus
// one for each lower effort Run() probes (LowerReasoningEfforts). Any extra
// responses for the simple probes follow via after.
func successfulEffortDiscoveryResponses(effort string, after ...scriptedResponse) []scriptedResponse {
	count := 1 + len(llm.LowerReasoningEfforts(effort))
	responses := make([]scriptedResponse, 0, count+len(after))
	for range count {
		responses = append(responses, scriptedResponse{resp: &llm.ReviewResponse{RawResponse: finalSentinel}})
	}
	return append(responses, after...)
}

func (s *scriptedClient) Review(_ context.Context, req *llm.ReviewRequest) (*llm.ReviewResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cloned := *req
	cloned.Messages = append([]llm.Message(nil), req.Messages...)
	cloned.Tools = append([]llm.ToolDefinition(nil), req.Tools...)
	s.reqs = append(s.reqs, &cloned)
	if len(s.responses) == 0 {
		return &llm.ReviewResponse{RawResponse: finalSentinel}, nil
	}
	next := s.responses[0]
	s.responses = s.responses[1:]
	return next.resp, next.err
}

func runSequential(client llm.Client, profile config.Profile) Result {
	checker := New(client, profile)
	checker.SetParallel(false)
	return checker.Run(context.Background())
}

type concurrentClient struct {
	mu        sync.Mutex
	active    int
	maxActive int
}

func (c *concurrentClient) Review(_ context.Context, req *llm.ReviewRequest) (*llm.ReviewResponse, error) {
	c.mu.Lock()
	c.active++
	if c.active > c.maxActive {
		c.maxActive = c.active
	}
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.active--
		c.mu.Unlock()
	}()

	time.Sleep(20 * time.Millisecond)
	if len(req.Tools) > 0 && !hasToolMessage(req.Messages) {
		return &llm.ReviewResponse{ToolCalls: []llm.ToolCall{{ID: "call_list", Name: "list_files", Arguments: `{}`}}}, nil
	}
	if req.SchemaKind == llm.SchemaKindJSON {
		return &llm.ReviewResponse{RawResponse: validJSONProbeResponse}, nil
	}
	return &llm.ReviewResponse{RawResponse: finalSentinel}, nil
}

func (c *concurrentClient) MaxActive() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.maxActive
}

func hasToolMessage(messages []llm.Message) bool {
	for _, msg := range messages {
		if msg.Role == "tool" {
			return true
		}
	}
	return false
}

func TestCheckerRunsToolProbeWithInMemoryFixture(t *testing.T) {
	client := &scriptedClient{
		responses: successfulEffortDiscoveryResponses("high",
			scriptedResponse{resp: &llm.ReviewResponse{ToolCalls: []llm.ToolCall{{ID: "call_list", Name: "list_files", Arguments: `{}`}}}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: finalSentinel}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: validJSONProbeResponse}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: validJSONProbeResponse}},
		),
	}
	result := runSequential(client, config.Profile{Model: "model", ReasoningEffort: "high"})
	if result.ConfiguredNoTools().Status != StatusOK {
		t.Fatalf("no-tools status = %s", result.ConfiguredNoTools().Status)
	}
	if result.ConfiguredTools().Status != StatusOK {
		t.Fatalf("tools status = %s error=%s", result.ConfiguredTools().Status, result.ConfiguredTools().Error)
	}
	if result.ConfiguredJSONOutput().Status != StatusOK {
		t.Fatalf("json-output status = %s error=%s", result.ConfiguredJSONOutput().Status, result.ConfiguredJSONOutput().Error)
	}
	if len(client.reqs) < 3 {
		t.Fatalf("requests = %d, want at least 3", len(client.reqs))
	}
	var firstToolReq *llm.ReviewRequest
	for _, req := range client.reqs {
		if len(req.Tools) > 0 {
			firstToolReq = req
			break
		}
	}
	if firstToolReq == nil || len(firstToolReq.Tools) != 1 || firstToolReq.Tools[0].Name != "list_files" {
		t.Fatalf("tool probe tools = %#v, want only list_files", firstToolReq)
	}
	toolResponseCount := 0
	for _, req := range client.reqs {
		count := 0
		for _, msg := range req.Messages {
			if msg.Role == "tool" {
				count++
			}
		}
		if count > toolResponseCount {
			toolResponseCount = count
		}
	}
	if toolResponseCount != 1 {
		t.Fatalf("tool responses before final request = %d, want 1", toolResponseCount)
	}
}

func TestCheckerReasoningSnippetIncludesLoopDetectedGuidance(t *testing.T) {
	client := &scriptedClient{
		responses: []scriptedResponse{
			{resp: &llm.ReviewResponse{RawResponse: finalSentinel}},
		},
	}
	runSequential(client, config.Profile{Model: "model", ReasoningEffort: "high"})
	if len(client.reqs) == 0 || len(client.reqs[0].Messages) == 0 {
		t.Fatal("expected captured model check request")
	}
	systemPrompt := client.reqs[0].Messages[0].Content
	if !strings.Contains(systemPrompt, "AVOID overthinking or repeating yourself") {
		t.Fatalf("system prompt missing loop-detected reasoning guidance:\n%s", systemPrompt)
	}
}

func TestSameEffortRetryableClassifiesReasoningFailures(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"loop", &llm.ReasoningLoopDetectedError{ReasoningEffort: "high"}, true},
		{"budget", &llm.ReasoningBudgetExhaustedError{ReasoningEffort: "high"}, true},
		{"empty", &llm.ReasoningOnlyEmptyResponseError{ReasoningEffort: "high"}, true},
		{"other", errors.New("boom"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sameEffortRetryable(tc.err); got != tc.want {
				t.Fatalf("sameEffortRetryable(%v) = %t, want %t", tc.err, got, tc.want)
			}
		})
	}
}

func TestEffortDiscoveryRetriesReasoningLoopWithSameEffort(t *testing.T) {
	client := &scriptedClient{
		responses: []scriptedResponse{
			{err: &llm.ReasoningLoopDetectedError{ReasoningEffort: "high"}},
			{resp: &llm.ReviewResponse{RawResponse: finalSentinel, ReasoningEffort: "high"}},
		},
	}
	result := runSequential(client, config.Profile{
		Model:                      "model",
		ReasoningEffort:            "high",
		MaxOutputRetries:           1,
		MaxReasoningSeconds:        12,
		MaxOutputRetriesConfigured: true,
	})
	if result.ConfiguredNoTools().Status != StatusOK {
		t.Fatalf("configured no-tools status = %s error=%s", result.ConfiguredNoTools().Status, result.ConfiguredNoTools().Error)
	}
	if len(client.reqs) < 2 {
		t.Fatalf("requests = %d, want retry", len(client.reqs))
	}
	if client.reqs[0].ReasoningEffort != "high" || client.reqs[1].ReasoningEffort != "high" {
		t.Fatalf("reasoning efforts = %q, %q; want same effort high", client.reqs[0].ReasoningEffort, client.reqs[1].ReasoningEffort)
	}
	if !client.reqs[0].DisableReasoningEffortFallback || !client.reqs[1].DisableReasoningEffortFallback {
		t.Fatal("effort discovery requests must disable reasoning-effort fallback")
	}
	if client.reqs[0].MaxReasoning != 12*time.Second {
		t.Fatalf("timeout settings = %s, want 12s", client.reqs[0].MaxReasoning)
	}
}

func TestCapabilityProbesAllowReviewLikeFallback(t *testing.T) {
	client := &scriptedClient{
		responses: successfulEffortDiscoveryResponses("high",
			scriptedResponse{resp: &llm.ReviewResponse{ToolCalls: []llm.ToolCall{{ID: "call_list", Name: "list_files", Arguments: `{}`}}}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: finalSentinel}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: validJSONProbeResponse}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: validJSONProbeResponse}},
		),
	}
	result := runSequential(client, config.Profile{Model: "model", ReasoningEffort: "high"})
	if result.ConfiguredTools().Status != StatusOK {
		t.Fatalf("tools status = %s error=%s", result.ConfiguredTools().Status, result.ConfiguredTools().Error)
	}
	var effortDiscovery, capability *llm.ReviewRequest
	for _, req := range client.reqs {
		if len(req.Tools) == 0 && req.SchemaKind == llm.SchemaKindText && effortDiscovery == nil {
			effortDiscovery = req
		}
		if len(req.Tools) > 0 {
			capability = req
			break
		}
	}
	if effortDiscovery == nil || !effortDiscovery.DisableReasoningEffortFallback {
		t.Fatalf("effort discovery DisableReasoningEffortFallback = %v, want true", effortDiscovery != nil && effortDiscovery.DisableReasoningEffortFallback)
	}
	if capability == nil || capability.DisableReasoningEffortFallback {
		t.Fatalf("capability DisableReasoningEffortFallback = %v, want false", capability != nil && capability.DisableReasoningEffortFallback)
	}
}

func TestJSONCapabilityProbeRetriesWrongShape(t *testing.T) {
	client := &scriptedClient{
		responses: successfulEffortDiscoveryResponses("high",
			scriptedResponse{resp: &llm.ReviewResponse{ToolCalls: []llm.ToolCall{{ID: "call_list", Name: "list_files", Arguments: `{}`}}}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: finalSentinel}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: `{"check":"wrong"}`}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: validJSONProbeResponse}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: validJSONProbeResponse}},
		),
	}
	result := runSequential(client, config.Profile{Model: "model", ReasoningEffort: "high", MaxOutputRetries: 1, MaxOutputRetriesConfigured: true})
	if result.ConfiguredJSONOutput().Status != StatusOK {
		t.Fatalf("json output status = %s error=%s", result.ConfiguredJSONOutput().Status, result.ConfiguredJSONOutput().Error)
	}
	jsonRequests := 0
	var retryReq *llm.ReviewRequest
	for _, req := range client.reqs {
		if req.SchemaKind == llm.SchemaKindJSON && len(req.Schema) == 0 {
			jsonRequests++
			retryReq = req
		}
	}
	if jsonRequests != 2 {
		t.Fatalf("json output requests = %d, want initial + retry", jsonRequests)
	}
	if retryReq == nil || !strings.Contains(retryReq.Messages[len(retryReq.Messages)-1].Content, "previous response did not match") {
		t.Fatalf("retry request missing feedback: %#v", retryReq)
	}
}

func TestJSONCapabilityProbeFailsAfterRetryExhausted(t *testing.T) {
	client := &scriptedClient{
		responses: successfulEffortDiscoveryResponses("high",
			scriptedResponse{resp: &llm.ReviewResponse{ToolCalls: []llm.ToolCall{{ID: "call_list", Name: "list_files", Arguments: `{}`}}}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: finalSentinel}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: `{"check":"wrong"}`}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: `{"check":"still_wrong"}`}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: validJSONProbeResponse}},
		),
	}
	result := runSequential(client, config.Profile{Model: "model", ReasoningEffort: "high", MaxOutputRetries: 1, MaxOutputRetriesConfigured: true})
	if result.ConfiguredJSONOutput().Status != StatusFailed {
		t.Fatalf("json output status = %s, want failed", result.ConfiguredJSONOutput().Status)
	}
	if !strings.Contains(result.ConfiguredJSONOutput().Error, "response does not match JSON probe shape") {
		t.Fatalf("json output error = %q", result.ConfiguredJSONOutput().Error)
	}
}

func TestSimpleProbeEffortFallsBackToConfiguredWhenNoToolsFails(t *testing.T) {
	result := Result{
		ConfiguredEffort: "medium",
		Probes: []ProbeResult{
			{Name: "configured_no_tools", ReasoningEffort: "medium", Status: StatusFailed},
		},
		// A lower effort passed during discovery; simpleProbeEffort must NOT use
		// it (the highest-passing fallback was removed) and return the configured
		// effort instead.
		PassedEfforts: []string{"low"},
	}
	if got := result.simpleProbeEffort(); got != "medium" {
		t.Fatalf("simpleProbeEffort() = %q, want medium (configured)", got)
	}
}

func TestSimpleProbeEffortUsesHighestPassingWhenConfiguredUnsupported(t *testing.T) {
	result := Result{
		ConfiguredEffort: "high",
		Probes: []ProbeResult{
			{Name: "configured_no_tools", ReasoningEffort: "high", Status: StatusUnsupported},
		},
		// Configured effort is permanently unsupported; runtime falls back to the
		// highest passing lower effort, so simple probes must run there.
		PassedEfforts: []string{"medium", "low"},
	}
	if got := result.simpleProbeEffort(); got != "medium" {
		t.Fatalf("simpleProbeEffort() = %q, want medium (highest passing fallback)", got)
	}
}

func TestSimpleProbeEffortEmptyWhenNoEffortPassed(t *testing.T) {
	for _, status := range []Status{StatusFailed, StatusUnsupported} {
		result := Result{
			ConfiguredEffort: "high",
			Probes: []ProbeResult{
				{Name: "configured_no_tools", ReasoningEffort: "high", Status: status},
			},
			PassedEfforts: nil,
		}
		if got := result.simpleProbeEffort(); got != "" {
			t.Fatalf("simpleProbeEffort() with status %s and no passed efforts = %q, want empty", status, got)
		}
	}
}

func TestAnyErrorRetryable(t *testing.T) {
	if !anyErrorRetryable(errors.New("transient upstream blip"), "high") {
		t.Fatal("plain non-rejection error should be retryable")
	}
	if !anyErrorRetryable(&llm.OutputLoopDetectedError{ReasoningEffort: "high"}, "high") {
		t.Fatal("repeated-chunk loop error should be retryable")
	}
}

func TestSimpleProbeRetriesTransientLoopError(t *testing.T) {
	client := &scriptedClient{
		responses: successfulEffortDiscoveryResponses("high",
			scriptedResponse{resp: &llm.ReviewResponse{ToolCalls: []llm.ToolCall{{ID: "call_list", Name: "list_files", Arguments: `{}`}}}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: finalSentinel}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: validJSONProbeResponse}},
			// schema probe: first call hits a repeated-chunk loop, retry succeeds
			scriptedResponse{err: &llm.OutputLoopDetectedError{ReasoningEffort: "high"}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: validJSONProbeResponse}},
		),
	}
	result := runSequential(client, config.Profile{Model: "model", ReasoningEffort: "high", DisableJSONResponseFormat: true, MaxOutputRetries: 1, MaxOutputRetriesConfigured: true})
	if result.ConfiguredJSONSchema().Status != StatusOK {
		t.Fatalf("json schema status = %s error=%s, want ok", result.ConfiguredJSONSchema().Status, result.ConfiguredJSONSchema().Error)
	}
	if got := schemaProbeRequestCount(client); got != 2 {
		t.Fatalf("json schema requests = %d, want initial + retry", got)
	}
}

func TestSimpleProbeRetriesExhaustThenFail(t *testing.T) {
	client := &scriptedClient{
		responses: successfulEffortDiscoveryResponses("high",
			scriptedResponse{resp: &llm.ReviewResponse{ToolCalls: []llm.ToolCall{{ID: "call_list", Name: "list_files", Arguments: `{}`}}}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: finalSentinel}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: validJSONProbeResponse}},
			// schema probe: persistent loop on every attempt
			scriptedResponse{err: &llm.OutputLoopDetectedError{ReasoningEffort: "high"}},
			scriptedResponse{err: &llm.OutputLoopDetectedError{ReasoningEffort: "high"}},
		),
	}
	result := runSequential(client, config.Profile{Model: "model", ReasoningEffort: "high", DisableJSONResponseFormat: true, MaxOutputRetries: 1, MaxOutputRetriesConfigured: true})
	if result.ConfiguredJSONSchema().Status != StatusFailed {
		t.Fatalf("json schema status = %s, want failed", result.ConfiguredJSONSchema().Status)
	}
	if got := schemaProbeRequestCount(client); got != 2 {
		t.Fatalf("json schema requests = %d, want MaxOutputRetries+1", got)
	}
}

func schemaProbeRequestCount(client *scriptedClient) int {
	count := 0
	for _, req := range client.reqs {
		if req.SchemaKind == llm.SchemaKindJSON && len(req.Schema) > 0 && len(req.Tools) == 0 {
			count++
		}
	}
	return count
}

func TestProbeInfoPrefixesModelAlias(t *testing.T) {
	checker := NewForModel(nil, config.Profile{}, "Qwen-Model", "none")
	checker.SetModelAlias("@small")
	if got, want := checker.probeInfo("configured_json_schema", "none").Model, "@small Qwen-Model"; got != want {
		t.Fatalf("probe model = %q, want %q", got, want)
	}
	checker.SetModelAlias("")
	if got, want := checker.probeInfo("configured_json_schema", "none").Model, "Qwen-Model"; got != want {
		t.Fatalf("probe model without alias = %q, want %q", got, want)
	}
}

func TestResultSummaryIncludesCompatibility(t *testing.T) {
	result := Result{
		Probes: []ProbeResult{
			{Name: "configured_no_tools", ReasoningEffort: "high", Status: StatusOK},
			{Name: "configured_tools", ReasoningEffort: "high", Tools: true, Status: StatusOK},
			{Name: "configured_json_output", ReasoningEffort: "high", Status: StatusOK},
			{Name: "configured_json_schema", ReasoningEffort: "high", Status: StatusFailed},
		},
		PassedEfforts: []string{"high"},
	}
	summary := result.Summary()
	if !summary.Compatible {
		t.Fatal("summary should be compatible when response, tools, and JSON output pass")
	}
	if summary.JSONSchema == nil || *summary.JSONSchema {
		t.Fatalf("json schema = %v, want false", summary.JSONSchema)
	}
}

// Fix: whether the optional JSON probes ran was inferred from the error string
// sentinel "probe did not run". A probe that genuinely ran and failed with
// that exact message would have been misreported as skipped; the dedicated
// Skipped flag on the synthetic placeholder decides instead.
func TestResultSummaryUsesSkippedFlagNotErrorSentinel(t *testing.T) {
	result := Result{
		Probes: []ProbeResult{
			{Name: "configured_no_tools", ReasoningEffort: "high", Status: StatusOK},
			{Name: "configured_tools", ReasoningEffort: "high", Tools: true, Status: StatusOK},
			// Ran and failed, with an error message that collides with the old
			// string sentinel. configured_json_schema is absent entirely.
			{Name: "configured_json_output", ReasoningEffort: "high", Status: StatusFailed, Error: "probe did not run"},
		},
		PassedEfforts: []string{"high"},
	}
	summary := result.Summary()
	if summary.JSONResponse == nil {
		t.Fatal("json response probe ran; summary must report it")
	}
	if *summary.JSONResponse {
		t.Fatal("json response probe failed; summary must report false")
	}
	if summary.JSONSchema != nil {
		t.Fatalf("json schema = %v, want nil for a probe that never ran", *summary.JSONSchema)
	}
	if summary.Compatible {
		t.Fatal("summary must not be compatible when the JSON output probe failed")
	}

	missing := result.ConfiguredJSONSchema()
	if !missing.Skipped {
		t.Fatal("placeholder for a probe that never ran must be marked Skipped")
	}
	ran := result.ConfiguredJSONOutput()
	if ran.Skipped {
		t.Fatal("a probe that ran must not be marked Skipped")
	}
}

func TestCheckerRunsProbesInParallelByDefault(t *testing.T) {
	client := &concurrentClient{}
	result := New(client, config.Profile{Model: "model", ReasoningEffort: "high"}).Run(context.Background())
	if client.MaxActive() < 2 {
		t.Fatalf("max active requests = %d, want parallel probes", client.MaxActive())
	}
	if result.ConfiguredTools().Status != StatusOK {
		t.Fatalf("tools status = %s error=%s", result.ConfiguredTools().Status, result.ConfiguredTools().Error)
	}
}

func TestCheckerRunsSimpleProbesAtConfiguredEffort(t *testing.T) {
	// Configured effort "high" fails the no-tools probe, but the simple probes
	// must still run at the configured effort (never a higher one), and only the
	// configured effort plus lower efforts are probed during discovery.
	client := &scriptedClient{
		responses: []scriptedResponse{
			// configured_no_tools (high) fails
			{err: errors.New("configured effort unavailable")},
			// fallback_no_tools: medium passes, low/minimal/none/off fail
			{resp: &llm.ReviewResponse{RawResponse: finalSentinel}},
			{err: errors.New("effort unavailable")},
			{err: errors.New("effort unavailable")},
			{err: errors.New("effort unavailable")},
			{err: errors.New("effort unavailable")},
			// simple probes run at configured "high"
			{resp: &llm.ReviewResponse{ToolCalls: []llm.ToolCall{{ID: "call_list", Name: "list_files", Arguments: `{}`}}}},
			{resp: &llm.ReviewResponse{RawResponse: finalSentinel}},
			{resp: &llm.ReviewResponse{RawResponse: validJSONProbeResponse}},
			{resp: &llm.ReviewResponse{RawResponse: validJSONProbeResponse}},
		},
	}
	result := runSequential(client, config.Profile{Model: "model", ReasoningEffort: "high"})
	if result.ConfiguredNoTools().Status != StatusFailed {
		t.Fatalf("configured no-tools status = %s, want failed", result.ConfiguredNoTools().Status)
	}
	if result.ConfiguredTools().ReasoningEffort != "high" {
		t.Fatalf("tools effort = %q, want high (configured)", result.ConfiguredTools().ReasoningEffort)
	}
	if result.ConfiguredTools().Status != StatusOK {
		t.Fatalf("tools status = %s error=%s", result.ConfiguredTools().Status, result.ConfiguredTools().Error)
	}
	for _, e := range result.PassedEfforts {
		if e == "max" || e == "xhigh" {
			t.Fatalf("passed efforts %v must not contain efforts above configured", result.PassedEfforts)
		}
	}
	// PassedEfforts reflects the no-tools discovery probes (computed before the
	// simple probes run): configured "high" failed, only "medium" passed.
	if got, want := strings.Join(result.PassedEfforts, ","), "medium"; got != want {
		t.Fatalf("passed efforts = %s, want %s", got, want)
	}
}

func TestNewForModelProbesGivenModelAndEffort(t *testing.T) {
	client := &scriptedClient{}
	profile := config.Profile{Model: "big-model", ReasoningEffort: "high"}
	checker := NewForModel(client, profile, "small-model", "low")
	checker.SetParallel(false)
	result := checker.Run(context.Background())

	if result.Model != "small-model" {
		t.Fatalf("result model = %q, want small-model", result.Model)
	}
	if result.ConfiguredEffort != "low" {
		t.Fatalf("configured effort = %q, want low", result.ConfiguredEffort)
	}
	for _, req := range client.reqs {
		if req.Model != "small-model" {
			t.Fatalf("probe request model = %q, want small-model", req.Model)
		}
	}
	if !sawEffort(client.reqs, "low") {
		t.Fatal("expected a probe at the configured effort \"low\"")
	}
}

// A probe must send what a review sends at that effort: the settings the
// profile knows for it, also for a probe that falls back to another effort.
func TestCheckerProbesWithSettingsOfTheEffort(t *testing.T) {
	thinkingOff := map[string]any{"chat_template_kwargs": map[string]any{"enable_thinking": false}}
	profile := config.Profile{
		Model: "model",
		SupportedModels: []config.ModelCapabilities{{
			Model:         "model",
			DefaultEffort: "low",
			Settings: []config.KnownSettings{
				{Efforts: []string{"none"}, Temperature: new(0.7), ExtraBody: thinkingOff},
				{Temperature: new(1.0)},
			},
		}},
	}.WithModel("model")
	client := &scriptedClient{}
	checker := New(client, profile)
	checker.SetParallel(false)
	checker.Run(context.Background())

	probed := map[string]bool{}
	for _, req := range client.reqs {
		probed[req.ReasoningEffort] = true
		wantTemperature, wantBody := 1.0, map[string]any(nil)
		if req.ReasoningEffort == "none" {
			wantTemperature, wantBody = 0.7, thinkingOff
		}
		if req.Temperature == nil || *req.Temperature != wantTemperature || !reflect.DeepEqual(req.ExtraBody, wantBody) {
			t.Fatalf("probe at %q sends temperature %v extra body %v, want %v and %v",
				req.ReasoningEffort, req.Temperature, req.ExtraBody, wantTemperature, wantBody)
		}
		fallback, ok := req.EffortSettings("none")
		if !ok || *fallback.Temperature != 0.7 || !reflect.DeepEqual(fallback.ExtraBody, thinkingOff) {
			t.Fatalf("probe at %q falls back to none with %+v (ok %t), want the settings known for none", req.ReasoningEffort, fallback, ok)
		}
	}
	if !probed["low"] || !probed["none"] {
		t.Fatalf("probed efforts = %v, want low and none among them", probed)
	}
}

func sawEffort(reqs []*llm.ReviewRequest, effort string) bool {
	for _, req := range reqs {
		if req.ReasoningEffort == effort {
			return true
		}
	}
	return false
}

func TestCheckerCanDisableParallelProbes(t *testing.T) {
	client := &concurrentClient{}
	checker := New(client, config.Profile{Model: "model", ReasoningEffort: "high"})
	checker.SetParallel(false)
	checker.Run(context.Background())
	if client.MaxActive() != 1 {
		t.Fatalf("max active requests = %d, want sequential probes", client.MaxActive())
	}
}

func TestCheckerShowProgressLogsProbeRequestsResponsesAndResults(t *testing.T) {
	client := &scriptedClient{
		responses: successfulEffortDiscoveryResponses("high",
			scriptedResponse{resp: &llm.ReviewResponse{ToolCalls: []llm.ToolCall{{ID: "call_list", Name: "list_files", Arguments: `{}`}}}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: finalSentinel}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: validJSONProbeResponse}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: validJSONProbeResponse}},
		),
	}
	client.responses[0].resp.Reasoned = true
	var stderr bytes.Buffer
	logger := logging.New(&stderr, false, false)
	logger.SetShowProgress(true)
	checker := New(client, config.Profile{Model: "model", ReasoningEffort: "high"})
	checker.SetParallel(false)
	checker.SetLogger(logger)

	checker.Run(context.Background())

	got := stderr.String()
	for _, want := range []string{
		"ModelCheck [probe: Probe Response:high · model] start tools=false",
		"Request    [probe: Probe Response:high · model] #1 sent",
		"Response   [probe: Probe Response:high · model] #1 done",
		"ModelCheck [probe: Probe Response:high · model] ok reasoned=true",
		"Tool       [probe: Probe Tool Calling:high · model] ok list_files",
		"ModelCheck [probe: Probe Plain JSON Response:high · model] ok",
		"ModelCheck [probe: Probe Reasoning Efforts:",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("progress log missing %q\nlog:\n%s", want, got)
		}
	}
}

func TestCheckerClassifiesGenericFailure(t *testing.T) {
	client := &scriptedClient{
		responses: []scriptedResponse{{err: errors.New("boom")}},
	}
	result := runSequential(client, config.Profile{Model: "model", ReasoningEffort: "high"})
	if result.ConfiguredNoTools().Status != StatusFailed {
		t.Fatalf("status = %s, want failed", result.ConfiguredNoTools().Status)
	}
}

func TestCheckerClassifiesUnsupportedReasoningEffort(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		if err := json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{"message": "reasoning_effort unsupported"},
		}); err != nil {
			t.Fatal(err)
		}
	}))
	defer server.Close()

	client := llm.NewOpenAIClient(server.URL, "token", "model")
	result := New(client, config.Profile{Model: "model", BaseURL: server.URL, APIKey: "token", ReasoningEffort: "high"}).Run(context.Background())
	if result.ConfiguredNoTools().Status != StatusUnsupported {
		t.Fatalf("status = %s error=%s, want unsupported", result.ConfiguredNoTools().Status, result.ConfiguredNoTools().Error)
	}
}

func TestCheckerRequiresToolSequence(t *testing.T) {
	client := &scriptedClient{
		responses: successfulEffortDiscoveryResponses("high",
			scriptedResponse{resp: &llm.ReviewResponse{ToolCalls: []llm.ToolCall{{ID: "call_file", Name: "inspect_file", Arguments: `{"path":"README.md"}`}}}},
		),
	}
	result := runSequential(client, config.Profile{Model: "model", ReasoningEffort: "high"})
	if result.ConfiguredTools().Status != StatusFailed {
		t.Fatalf("tools status = %s, want failed", result.ConfiguredTools().Status)
	}
}

func TestToolProbesNormalizeArguments(t *testing.T) {
	for _, probe := range []struct {
		name  string
		run   func(*Checker, context.Context, string) ProbeResult
		final string
	}{
		{"tools", (*Checker).toolsProbe, finalSentinel},
		{"tools with schema", (*Checker).toolsJSONSchemaProbe, validJSONProbeResponse},
	} {
		t.Run(probe.name+"/null lists root", func(t *testing.T) {
			client := &scriptedClient{responses: []scriptedResponse{
				{resp: &llm.ReviewResponse{ToolCalls: []llm.ToolCall{
					{ID: "root", Name: "list_files", Arguments: " null "},
					{ID: "same", Name: "list_files", Arguments: "{}"},
				}}},
				{resp: &llm.ReviewResponse{RawResponse: probe.final}},
			}}
			result := probe.run(New(client, config.Profile{Model: "model"}), t.Context(), "high")
			if result.Status != StatusOK || len(client.reqs) != 2 {
				t.Fatalf("probe = %+v, requests = %d", result, len(client.reqs))
			}
			messages := client.reqs[1].Messages
			if len(messages) != 4 || len(messages[2].ToolCalls) != 1 || messages[2].ToolCalls[0].Arguments != "{}" || messages[3].ToolCallID != "root" {
				t.Fatalf("expected one root listing with empty arguments, got %+v", messages)
			}
		})
		t.Run(probe.name+"/equivalent calls", func(t *testing.T) {
			client := &scriptedClient{responses: []scriptedResponse{
				{resp: &llm.ReviewResponse{ToolCalls: []llm.ToolCall{
					{ID: "  ", Name: "list_files", Arguments: `{"depth":2.0}`},
					{ID: "first", Name: "list_files", Arguments: `{"depth":2}`},
					{ID: "second", Name: "list_files", Arguments: `{"depth":20e-1}`},
					{ID: "third", Name: "list_files", Arguments: `{"DEPTH":2.0}`},
				}}},
				{resp: &llm.ReviewResponse{RawResponse: probe.final}},
			}}
			result := probe.run(New(client, config.Profile{Model: "model"}), t.Context(), "high")
			if result.Status != StatusOK || len(client.reqs) != 2 {
				t.Fatalf("probe = %+v, requests = %d", result, len(client.reqs))
			}
			messages := client.reqs[1].Messages
			if len(messages) != 4 || len(messages[2].ToolCalls) != 1 || messages[3].Role != "tool" || messages[3].ToolCallID != "first" {
				t.Fatalf("expected one assistant call and matching tool result, got %+v", messages)
			}
			if call := messages[2].ToolCalls[0]; call.ID != "first" || call.Arguments != `{"depth":2}` {
				t.Fatalf("expected first normalized call, got %+v", call)
			}
		})
		t.Run(probe.name+"/no usable ID", func(t *testing.T) {
			client := &scriptedClient{responses: []scriptedResponse{
				{resp: &llm.ReviewResponse{ToolCalls: []llm.ToolCall{
					{Name: "list_files", Arguments: `{"depth":2.0}`},
					{ID: " ", Name: "list_files", Arguments: `{"depth":2}`},
				}}},
				{resp: &llm.ReviewResponse{RawResponse: probe.final}},
			}}
			result := probe.run(New(client, config.Profile{Model: "model"}), t.Context(), "high")
			if result.Status != StatusFailed || !strings.Contains(result.Error, "missing tool call ID") || len(client.reqs) != 1 {
				t.Fatalf("probe = %+v, requests = %d", result, len(client.reqs))
			}
		})
		t.Run(probe.name+"/different calls", func(t *testing.T) {
			client := &scriptedClient{responses: []scriptedResponse{
				{resp: &llm.ReviewResponse{ToolCalls: []llm.ToolCall{
					{ID: "first", Name: "list_files", Arguments: `{"depth":2.0}`},
					{ID: "second", Name: "list_files", Arguments: `{"depth":3}`},
				}}},
				{resp: &llm.ReviewResponse{RawResponse: probe.final}},
			}}
			result := probe.run(New(client, config.Profile{Model: "model"}), t.Context(), "high")
			if result.Status != StatusFailed || result.Error != "list_files called more than once" {
				t.Fatalf("expected distinct requests to fail the probe, got %+v", result)
			}
		})
		for _, tc := range []struct {
			args string
			want Status
		}{
			{`{"depth":2.0}`, StatusOK},
			{`{"DEPTH":20e-1}`, StatusOK},
			{`{"depth":2.0000000000000001}`, StatusFailed},
			{`{"depth":9223372036854775808}`, StatusFailed},
			{`{"depth":"2"}`, StatusFailed},
			{`[1] {"depth":2}`, StatusFailed},
			{`[{}]`, StatusFailed},
			{`{"depth":2.0} {}`, StatusFailed},
			{`{"path":"","PATH":"internal"}`, StatusFailed},
			{`{"PATH":"internal","path":""}`, StatusFailed},
			{`{"depth":"bad","depth":2}`, StatusFailed},
			{`{"depth":2,"de\u0070th":3}`, StatusFailed},
			{`{"Depth":2,"DEPTH":3}`, StatusFailed},
		} {
			t.Run(probe.name+"/"+tc.args, func(t *testing.T) {
				client := &scriptedClient{responses: []scriptedResponse{
					{resp: &llm.ReviewResponse{ToolCalls: []llm.ToolCall{{ID: "call_list", Name: "list_files", Arguments: tc.args}}}},
					{resp: &llm.ReviewResponse{RawResponse: probe.final}},
				}}
				result := probe.run(New(client, config.Profile{Model: "model"}), t.Context(), "high")
				if result.Status != tc.want {
					t.Fatalf("status = %v, want %v (error = %q)", result.Status, tc.want, result.Error)
				}
				if tc.want == StatusOK {
					messages := client.reqs[1].Messages
					calls := messages[len(messages)-2].ToolCalls
					if len(calls) != 1 || !strings.EqualFold(calls[0].Arguments, `{"depth":2}`) {
						t.Fatalf("expected integer depth in tool history, got %+v", calls)
					}
				}
			})
		}
	}
}

func TestToolDefinitionsCanSelectListFilesOnly(t *testing.T) {
	definitions, err := toolcatalog.Definitions("list_files")
	if err != nil {
		t.Fatal(err)
	}
	if len(definitions) != 1 || definitions[0].Name != "list_files" {
		t.Fatalf("definitions = %#v, want only list_files", definitions)
	}
}

func TestToolDefinitionsRejectUnknownTool(t *testing.T) {
	if _, err := toolcatalog.Definitions("missing_tool"); err == nil {
		t.Fatal("toolDefinitions should reject unknown tools")
	}
}

func TestCheckerRunsJSONOutputProbeWhenJSONResponseFormatDisabled(t *testing.T) {
	client := &scriptedClient{
		responses: successfulEffortDiscoveryResponses("high",
			scriptedResponse{resp: &llm.ReviewResponse{ToolCalls: []llm.ToolCall{{ID: "call_list", Name: "list_files", Arguments: `{}`}}}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: finalSentinel}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: validJSONProbeResponse}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: validJSONProbeResponse}},
		),
	}
	result := runSequential(client, config.Profile{Model: "model", ReasoningEffort: "high", DisableJSONResponseFormat: true})
	if !result.DisableJSONResponseFormat {
		t.Fatal("DisableJSONResponseFormat should be true")
	}
	if result.ConfiguredJSONOutput().Status != StatusOK {
		t.Fatalf("json-output status = %s error=%s", result.ConfiguredJSONOutput().Status, result.ConfiguredJSONOutput().Error)
	}
	if result.ConfiguredJSONSchema().Status != StatusOK {
		t.Fatalf("json-schema status = %s error=%s", result.ConfiguredJSONSchema().Status, result.ConfiguredJSONSchema().Error)
	}
}

func TestCheckerJSONOutputProbeFailsOnUnparseable(t *testing.T) {
	client := &scriptedClient{
		responses: successfulEffortDiscoveryResponses("high",
			scriptedResponse{resp: &llm.ReviewResponse{ToolCalls: []llm.ToolCall{{ID: "call_list", Name: "list_files", Arguments: `{}`}}}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: finalSentinel}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: "not json at all"}},
		),
	}
	result := runSequential(client, config.Profile{Model: "model", ReasoningEffort: "high"})
	if result.ConfiguredJSONOutput().Status != StatusFailed {
		t.Fatalf("json-output status = %s, want failed", result.ConfiguredJSONOutput().Status)
	}
}

func TestCheckerJSONOutputProbeFailsOnWrongShape(t *testing.T) {
	for _, raw := range []string{`{}`, `[]`, `{"check":"json_capability","status":"ok","confidence_score":0.9,"extra":true}`} {
		t.Run(raw, func(t *testing.T) {
			client := &scriptedClient{
				responses: successfulEffortDiscoveryResponses("high",
					scriptedResponse{resp: &llm.ReviewResponse{ToolCalls: []llm.ToolCall{{ID: "call_list", Name: "list_files", Arguments: `{}`}}}},
					scriptedResponse{resp: &llm.ReviewResponse{RawResponse: finalSentinel}},
					scriptedResponse{resp: &llm.ReviewResponse{RawResponse: raw}},
				),
			}
			result := runSequential(client, config.Profile{Model: "model", ReasoningEffort: "high"})
			if result.ConfiguredJSONOutput().Status != StatusFailed {
				t.Fatalf("json-output status = %s, want failed", result.ConfiguredJSONOutput().Status)
			}
		})
	}
}

func TestCheckerRunsJSONSchemaProbeWhenJSONResponseFormatEnabled(t *testing.T) {
	client := &scriptedClient{
		responses: successfulEffortDiscoveryResponses("high",
			scriptedResponse{resp: &llm.ReviewResponse{ToolCalls: []llm.ToolCall{{ID: "call_list", Name: "list_files", Arguments: `{}`}}}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: finalSentinel}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: validJSONProbeResponse}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: validJSONProbeResponse}},
		),
	}
	result := runSequential(client, config.Profile{Model: "model", ReasoningEffort: "high", DisableJSONResponseFormat: false})
	if result.DisableJSONResponseFormat {
		t.Fatal("DisableJSONResponseFormat should be false")
	}
	if result.ConfiguredJSONSchema().Status != StatusOK {
		t.Fatalf("json-schema status = %s error=%s", result.ConfiguredJSONSchema().Status, result.ConfiguredJSONSchema().Error)
	}
	if result.ConfiguredJSONOutput().Status != StatusOK {
		t.Fatalf("json-output status = %s error=%s", result.ConfiguredJSONOutput().Status, result.ConfiguredJSONOutput().Error)
	}
}

func TestCheckerJSONSchemaProbeSetsSchemOnRequest(t *testing.T) {
	client := &scriptedClient{
		responses: successfulEffortDiscoveryResponses("high",
			scriptedResponse{resp: &llm.ReviewResponse{ToolCalls: []llm.ToolCall{{ID: "call_list", Name: "list_files", Arguments: `{}`}}}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: finalSentinel}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: validJSONProbeResponse}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: validJSONProbeResponse}},
		),
	}
	runSequential(client, config.Profile{Model: "model", ReasoningEffort: "high", DisableJSONResponseFormat: true})
	schemaReq := client.reqs[len(client.reqs)-1]
	if len(schemaReq.Schema) == 0 {
		t.Fatal("json-schema probe request must have Schema set")
	}
	if schemaReq.SchemaKind != llm.SchemaKindJSON {
		t.Fatalf("schema kind = %v, want json", schemaReq.SchemaKind)
	}
	if string(schemaReq.Schema) == string(llm.FindingsSchema) {
		t.Fatal("json-schema probe should use simple modelcheck schema, not findings schema")
	}
}

// The combined probe is the one that catches guided-decoding runtimes: tools
// and json_schema pass separately, but with both in one request the model
// returns schema JSON without ever calling the required tool.
func TestToolsJSONSchemaProbeDetectsSuppressedToolCalls(t *testing.T) {
	client := &scriptedClient{
		responses: successfulEffortDiscoveryResponses("high",
			scriptedResponse{resp: &llm.ReviewResponse{ToolCalls: []llm.ToolCall{{ID: "call_list", Name: "list_files", Arguments: `{}`}}}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: finalSentinel}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: validJSONProbeResponse}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: validJSONProbeResponse}},
			// combined probe: schema-shaped answer but no tool call ever happens
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: validJSONProbeResponse}},
		),
	}
	result := runSequential(client, config.Profile{Model: "model", ReasoningEffort: "high"})
	combined := result.ConfiguredToolsJSONSchema()
	if combined.Skipped || combined.Status != StatusFailed {
		t.Fatalf("combined probe = %+v, want failed", combined)
	}
	if !strings.Contains(combined.Error, "no tool calls") {
		t.Fatalf("combined error = %q, want suppressed tool call diagnosis", combined.Error)
	}
	summary := result.Summary()
	if summary.ToolsJSONSchema == nil || *summary.ToolsJSONSchema {
		t.Fatalf("summary.ToolsJSONSchema = %v, want false", summary.ToolsJSONSchema)
	}
	last := client.reqs[len(client.reqs)-1]
	if len(last.Tools) == 0 || len(last.Schema) == 0 {
		t.Fatalf("combined request tools=%d schema=%d, want both set", len(last.Tools), len(last.Schema))
	}
}

func TestToolsJSONSchemaProbePassesWhenToolCallsSurvive(t *testing.T) {
	client := &scriptedClient{
		responses: successfulEffortDiscoveryResponses("high",
			scriptedResponse{resp: &llm.ReviewResponse{ToolCalls: []llm.ToolCall{{ID: "call_list", Name: "list_files", Arguments: `{}`}}}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: finalSentinel}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: validJSONProbeResponse}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: validJSONProbeResponse}},
			// combined probe: tool call happens, then schema-shaped final answer
			scriptedResponse{resp: &llm.ReviewResponse{ToolCalls: []llm.ToolCall{{ID: "call_list2", Name: "list_files", Arguments: `{}`}}}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: validJSONProbeResponse}},
		),
	}
	result := runSequential(client, config.Profile{Model: "model", ReasoningEffort: "high"})
	combined := result.ConfiguredToolsJSONSchema()
	if combined.Skipped || combined.Status != StatusOK {
		t.Fatalf("combined probe = %+v, want ok", combined)
	}
	summary := result.Summary()
	if summary.ToolsJSONSchema == nil || !*summary.ToolsJSONSchema {
		t.Fatalf("summary.ToolsJSONSchema = %v, want true", summary.ToolsJSONSchema)
	}
}

func TestToolsJSONSchemaProbeSkippedWhenPrerequisiteFails(t *testing.T) {
	client := &scriptedClient{
		responses: successfulEffortDiscoveryResponses("high",
			// tools probe: model answers without ever listing → tools failed
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: finalSentinel}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: validJSONProbeResponse}},
			scriptedResponse{resp: &llm.ReviewResponse{RawResponse: validJSONProbeResponse}},
		),
	}
	result := runSequential(client, config.Profile{Model: "model", ReasoningEffort: "high"})
	if result.ConfiguredTools().Status == StatusOK {
		t.Fatalf("tools status = %s, fixture should fail the tools probe", result.ConfiguredTools().Status)
	}
	if combined := result.ConfiguredToolsJSONSchema(); !combined.Skipped {
		t.Fatalf("combined probe = %+v, want skipped when a prerequisite fails", combined)
	}
	if summary := result.Summary(); summary.ToolsJSONSchema != nil {
		t.Fatalf("summary.ToolsJSONSchema = %v, want nil for skipped probe", summary.ToolsJSONSchema)
	}
}

// --- fixes from review round 2026-08 ---

// A retry line renders the reason verbatim, so a control character in a provider
// error reaches the terminal: a lone "\r" rewinds the cursor over the line's own
// prefix and an escape sequence outlives the line it arrived in.
func TestRetryReasonSanitizesProviderText(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"nil error", nil, "request failed"},
		{"multi-line", errors.New("upstream failed\ndetail: nope"), "upstream failed detail: nope"},
		{"carriage return only", errors.New("upstream failed\rrewound"), "upstream failed rewound"},
		{"escape sequence", errors.New("upstream \x1b[31mfailed"), "upstream [31mfailed"},
		{"blank", errors.New(" \n "), "request failed"},
		{"clipped", errors.New(strings.Repeat("x", 120)), strings.Repeat("x", 97) + "..."},
	} {
		if got := retryReason(tc.err); got != tc.want {
			t.Fatalf("%s: retryReason = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The retrying probe modes recover from nearly every error, so the model layer
// must not warn about the failures the checker retries; what a probe ended up as
// is what its status reports.
func TestBaseRequestLetsTheCheckerReportRetriedFailures(t *testing.T) {
	checker := New(&scriptedClient{}, config.Profile{Model: "model", ReasoningEffort: "high"})
	// A retryable transport failure: the modes that retry it must claim it, and
	// the mode that runs no retry loop must leave it to the model layer.
	retried := errors.New("boom")
	for _, tc := range []struct {
		mode probeRetryMode
		want bool
	}{
		{probeRetryAnyError, true},
		{probeRetrySameEffort, false},
		{probeRetryReviewLike, false},
	} {
		req := checker.baseRequest("high", nil, nil, tc.mode)
		if req.CallerRetriesError == nil {
			t.Fatalf("mode %d: CallerRetriesError is nil, which leaves the model layer assuming a retry loop", tc.mode)
		}
		if got := req.CallerRetriesError(retried); got != tc.want {
			t.Fatalf("mode %d: CallerRetriesError(%v) = %v, want %v", tc.mode, retried, got, tc.want)
		}
	}
}

// The model layer stays silent about the errors this loop retries, so when the
// loop runs out the probe's last word would be "retry N/max" with nothing
// saying the retries ran out.
func TestReviewProbeWithModeLogsGiveUpWhenRetriesRunOut(t *testing.T) {
	client := &scriptedClient{responses: []scriptedResponse{
		{err: errors.New("boom 1")},
		{err: errors.New("boom 2")},
		{err: errors.New("boom 3")},
	}}
	checker := New(client, config.Profile{Model: "model", ReasoningEffort: "high", MaxOutputRetries: 2, MaxOutputRetriesConfigured: true})
	var progress bytes.Buffer
	logger := logging.New(&progress, false, false)
	logger.SetShowProgress(true)
	checker.SetLogger(logger)

	probe := ProbeResult{Name: "configured_json_schema", ReasoningEffort: "high"}
	req := checker.baseRequest("high", nil, nil, probeRetryAnyError)
	if _, err := checker.reviewProbeWithMode(context.Background(), req, nil, probe, probeRetryAnyError); err == nil {
		t.Fatal("expected the exhausted retries to fail the probe")
	}
	got := progress.String()
	for _, want := range []string{"retry 1/2 boom 1", "retry 2/2 boom 2", "warn boom 3 after 2 retries"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
}

// An error this loop does not retry is reported by the model layer, which the
// request's CallerRetriesError leaves free to do exactly for those errors, and
// by the probe result line. A third line here would say it twice.
func TestReviewProbeWithModeLeavesUnretriedErrorsToTheModelLayer(t *testing.T) {
	client := &scriptedClient{responses: []scriptedResponse{{err: context.Canceled}}}
	checker := New(client, config.Profile{Model: "model", ReasoningEffort: "high", MaxOutputRetries: 2, MaxOutputRetriesConfigured: true})
	var progress bytes.Buffer
	logger := logging.New(&progress, false, false)
	logger.SetShowProgress(true)
	checker.SetLogger(logger)

	probe := ProbeResult{Name: "configured_json_schema", ReasoningEffort: "high"}
	req := checker.baseRequest("high", nil, nil, probeRetryAnyError)
	if _, err := checker.reviewProbeWithMode(context.Background(), req, nil, probe, probeRetryAnyError); err == nil {
		t.Fatal("expected the canceled probe to fail")
	}
	if got := progress.String(); strings.Contains(got, "warn") || strings.Contains(got, "retry") {
		t.Fatalf("unretried error logged a retry or give-up line in:\n%s", got)
	}
	if req.CallerRetriesError == nil || req.CallerRetriesError(context.Canceled) {
		t.Fatal("CallerRetriesError promised a retry the probe loop does not make")
	}
}

// MaxOutputRetries is unlimited at zero wherever it bounds a review lane, and
// reading it as "no retries at all" here left a configured zero retrying
// forever in one place and not at all in another. The model check bounds it
// instead of taking the zero literally.
func TestProbeOutputRetriesBoundsAnUnlimitedBudget(t *testing.T) {
	unlimited := New(&scriptedClient{}, config.Profile{Model: "model", MaxOutputRetries: 0, MaxOutputRetriesConfigured: true})
	if got := unlimited.probeOutputRetries(); got != config.DefaultMaxOutputRetries {
		t.Fatalf("probeOutputRetries() = %d, want the default budget %d", got, config.DefaultMaxOutputRetries)
	}
	configured := New(&scriptedClient{}, config.Profile{Model: "model", MaxOutputRetries: 3, MaxOutputRetriesConfigured: true})
	if got := configured.probeOutputRetries(); got != 3 {
		t.Fatalf("probeOutputRetries() = %d, want 3", got)
	}
}

// The JSON retry loop retries the invalid JSON it validates itself, not what
// the request comes back with. Inheriting the probe's predicate would silence a
// failure nothing in this loop retries, and leaving it nil would silence an
// unparseable response the same way.
func TestRetryJSONProbeLeavesRequestFailuresToTheModelLayer(t *testing.T) {
	client := &scriptedClient{responses: []scriptedResponse{{err: errors.New("boom")}}}
	checker := New(client, config.Profile{Model: "model", ReasoningEffort: "high", MaxOutputRetries: 2, MaxOutputRetriesConfigured: true})

	probe := ProbeResult{Name: "configured_json_schema", ReasoningEffort: "high"}
	req := checker.baseRequest("high", nil, nil, probeRetryAnyError)
	_, probe = checker.retryJSONProbe(context.Background(), nil, probe, req, nil, errors.New("unexpected end of JSON input"))
	if probe.Status != StatusFailed {
		t.Fatalf("probe status = %q, want %q", probe.Status, StatusFailed)
	}
	if len(client.reqs) != 1 {
		t.Fatalf("requests = %d, want the single retry", len(client.reqs))
	}
	retried := client.reqs[0].CallerRetriesError
	if retried == nil {
		t.Fatal("retry request left CallerRetriesError nil, which silences unparseable responses nothing here retries")
	}
	for _, err := range []error{errors.New("boom"), &llm.InvalidResponseError{Reason: "not JSON"}} {
		if retried(err) {
			t.Fatalf("retry request claimed it retries %v", err)
		}
	}
}
