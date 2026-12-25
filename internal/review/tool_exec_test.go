package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/dgrieser/nickpit/internal/config"
	"github.com/dgrieser/nickpit/internal/git"
	"github.com/dgrieser/nickpit/internal/llm"
	"github.com/dgrieser/nickpit/internal/model"
	"github.com/dgrieser/nickpit/internal/retrieval"
	"github.com/dgrieser/nickpit/internal/tokenestimate"
	"github.com/dgrieser/nickpit/internal/toollimits"
)

func TestRunAgentDeduplicatesIntegerArgumentsBeforeBudget(t *testing.T) {
	client := &scriptedLLM{results: []scriptedLLMResult{
		{resp: &llm.ReviewResponse{ToolCalls: []llm.ToolCall{
			{ID: "first", Name: "search", Arguments: `{"query":"foo","max_results":5.0,"context_lines":-0}`},
			{ID: "second", Name: "search", Arguments: `{"max_results":5,"query":"foo","context_lines":-0.0}`},
			{ID: "third", Name: "search", Arguments: `{"query":"foo","max_results":50e-1,"context_lines":0}`},
		}}},
		{resp: nudgeReviewResponse("final", 1, nudgeFinding("A", 1))},
	}}
	engine := nudgeTestEngine(client)
	result, err := engine.runAgent(t.Context(), nudgeTestToolAgent("review"), model.ReviewRequest{MaxToolCalls: 1, MaxOutputRetries: 1})
	if err != nil {
		t.Fatal(err)
	}
	if result.run.ToolCalls != 1 || len(result.toolMessages) != 1 || result.toolMessages[0].ToolCallID != "first" {
		t.Fatalf("expected one search for the first call, got %d calls and %v", result.run.ToolCalls, result.toolMessages)
	}
}

func TestFilterAgentToolCallsKeepsDistinctCalls(t *testing.T) {
	tools := []llm.ToolDefinition{{Name: "search"}, {Name: "find_callers"}, {Name: "find_callees"}}
	calls := []llm.ToolCall{
		{ID: "a", Name: "search", Arguments: `{"max_results":5,"query":"foo"}`},
		{ID: "b", Name: "search", Arguments: `{"max_results":5.0000000000000001,"query":"foo"}`},
		{ID: "c", Name: "search", Arguments: `{"id":9007199254740992,"query":"foo"}`},
		{ID: "d", Name: "search", Arguments: `{"id":9007199254740993,"query":"foo"}`},
		{ID: "e", Name: "find_callers", Arguments: `{"symbol":"foo"}`},
		{ID: "f", Name: "find_callees", Arguments: `{"symbol":"foo"}`},
	}
	got, dropped := filterAgentToolCalls(calls, tools)
	if dropped != 0 || !reflect.DeepEqual(got, calls) {
		t.Fatalf("got %v, dropped %d, want all distinct calls unchanged", got, dropped)
	}
}

func TestFilterAgentToolCallsRejectsDuplicateParametersAfterRepair(t *testing.T) {
	calls := []llm.ToolCall{
		{ID: "duplicate", Name: "list_files", Arguments: `{"depth":"bad","depth":2}`},
		{ID: "xml_tool_call_1", Name: "search", Arguments: `{"query":"foo","query":"001"}`},
		{ID: "case", Name: "list_files", Arguments: `{"path":"","PATH":"internal"}`},
		{ID: "trailing", Name: "list_files", Arguments: `{"depth":"bad","depth":2,}`},
		{ID: "quotes", Name: "list_files", Arguments: `{'depth':1,'depth':3}`},
		{ID: "repaired", Name: "list_files", Arguments: `{'depth':2.0,}`},
	}
	got, dropped := filterAgentToolCalls(calls, []llm.ToolDefinition{{Name: "list_files"}, {Name: "search"}})
	if len(got) != 1 || got[0].ID != "repaired" || got[0].Arguments != `{"depth":2}` || dropped != len(calls)-1 {
		t.Fatalf("got %v, dropped %d", got, dropped)
	}
}

func TestFilterAgentToolCallsRecoversObjectArguments(t *testing.T) {
	definitions := []llm.ToolDefinition{{Name: "list_files"}, {Name: "search"}}
	calls := []llm.ToolCall{
		{ID: "root", Name: "list_files", Arguments: " null "},
		{ID: "same", Name: "list_files", Arguments: "{}"},
		{ID: "missing", Name: "search", Arguments: "null"},
		{ID: "array", Name: "search", Arguments: `[{"query":"ignored"}]`},
		{ID: "numbered", Name: "search", Arguments: `[1] {"query":"foo"}`},
		{ID: "repaired", Name: "search", Arguments: `[2] {'query':'bar','max_results':5.0,}`},
		{ID: "duplicate", Name: "search", Arguments: `[3] {"query":"a","query":"b"}`},
	}
	got, dropped := filterAgentToolCalls(calls, definitions)
	want := []llm.ToolCall{
		{ID: "root", Name: "list_files", Arguments: "{}"},
		{ID: "numbered", Name: "search", Arguments: `{"query":"foo"}`},
		{ID: "repaired", Name: "search", Arguments: `{"max_results":5,"query":"bar"}`},
	}
	if !reflect.DeepEqual(got, want) || dropped != len(calls)-len(want) {
		t.Fatalf("got %+v, dropped %d, want %+v", got, dropped, want)
	}
}

func TestFilterAgentToolCallsNormalizesIntegerParameters(t *testing.T) {
	tools := []llm.ToolDefinition{{Name: "search"}, {Name: "list_files"}}
	calls := []llm.ToolCall{
		{ID: "a", Name: "search", Arguments: `{"query":"foo","max_results":5.0,"context_lines":0.0,"id":9007199254740993,"weight":1.20}`},
		{ID: "b", Name: "list_files", Arguments: `{"depth":30e-1}`},
		{ID: "c", Name: "search", Arguments: `{"query":"foo","max_results":5.0000000000000001}`},
		{ID: "d", Name: "search", Arguments: `{"query":"foo","max_results":1e-1}`},
		{ID: "e", Name: "search", Arguments: `{"query":"foo","max_results":9223372036854775808}`},
		{ID: "f", Name: "search", Arguments: `{"query":"foo","max_results":"5"}`},
	}
	got, dropped := filterAgentToolCalls(calls, tools)
	if len(got) != len(calls) || dropped != 0 {
		t.Fatalf("got %v, dropped %d", got, dropped)
	}
	var args searchToolArgs
	if err := parseToolArguments("search", got[0].Arguments, &args); err != nil {
		t.Fatal(err)
	}
	if args.MaxResults != 5 || args.ContextLines == nil || *args.ContextLines != 0 ||
		!strings.Contains(got[0].Arguments, `"id":9007199254740993`) ||
		!strings.Contains(got[0].Arguments, `"weight":1.20`) || got[1].Arguments != `{"depth":3}` {
		t.Fatalf("unexpected normalized tool calls: %v", got)
	}
	for _, invalid := range got[2:] {
		var dst searchToolArgs
		err := parseToolArguments("search", invalid.Arguments, &dst)
		if err == nil || !strings.Contains(err.Error(), "expected "+toolArgumentSchema("search")) {
			t.Errorf("missing schema feedback for %s: %v", invalid.Arguments, err)
		}
	}
}

func TestSearchIntegerArgumentsMatchDecoderCaseFolding(t *testing.T) {
	calls := []llm.ToolCall{
		{ID: "a", Name: "search", Arguments: `{"query":"foo","MAX_RESULTS":5.0,"Context_Lines":-0.0,"ID":9007199254740993,"Weight":1.20}`},
		{ID: "b", Name: "search", Arguments: `{"query":"foo","Max_Results":5.0000000000000001}`},
	}
	got, dropped := filterAgentToolCalls(calls, []llm.ToolDefinition{{Name: "search"}})
	if len(got) != 2 || dropped != 0 {
		t.Fatalf("got %v, dropped %d", got, dropped)
	}
	var args searchToolArgs
	if err := parseToolArguments("search", got[0].Arguments, &args); err != nil {
		t.Fatal(err)
	}
	if args.MaxResults != 5 || args.ContextLines == nil || *args.ContextLines != 0 ||
		!strings.Contains(got[0].Arguments, `"ID":9007199254740993`) || !strings.Contains(got[0].Arguments, `"Weight":1.20`) {
		t.Fatalf("unexpected normalized arguments: %s", got[0].Arguments)
	}
	if err := parseToolArguments("search", got[1].Arguments, &args); err == nil {
		t.Fatalf("fractional max_results accepted: %s", got[1].Arguments)
	}
}

func writeRepoFile(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func freshToolRoundState() *toolRoundState {
	return &toolRoundState{
		seenFiles:      make(map[string]retrieval.FileContent),
		seenFileRanges: make(map[string][]model.LineRange),
		seenToolCalls:  make(map[string]struct{}),
	}
}

func decodeToolPayload(t *testing.T, content string) map[string]any {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal([]byte(content), &payload); err != nil {
		t.Fatalf("tool result not valid json: %v (%s)", err, content)
	}
	return payload
}

// TestExecuteSearchRunsLiterallyForUnsupportedLanguage is the direct regression
// test for the reported bug: a function-name search on a file whose language has
// no structural backend must run as a literal search (and find the definition),
// not be rewritten into a call-graph lookup that can only fail.
func TestExecuteSearchRunsLiterallyForUnsupportedLanguage(t *testing.T) {
	repoRoot := t.TempDir()
	writeRepoFile(t, repoRoot, "src/auth.rb", "def redirect_allowed(url)\n  true\nend\n")

	engine := NewEngine(stubSource{}, &capturingLLM{}, retrieval.NewLocalEngine(), config.Profile{Model: "test"})
	results := engine.executeToolCalls(context.Background(), repoRoot, []llm.ToolCall{
		{ID: "c1", Name: "search", Arguments: `{"path":"src/auth.rb","query":"redirect_allowed("}`},
	}, freshToolRoundState())

	payload := decodeToolPayload(t, results[0].Content)
	if _, isErr := payload["error"]; isErr {
		t.Fatalf("search returned an error instead of literal matches: %#v", payload)
	}
	if _, ok := payload["result_count"]; !ok {
		t.Fatalf("expected a literal search payload, got %#v", payload)
	}
	if rc, _ := payload["result_count"].(float64); rc < 1 {
		t.Fatalf("expected the Ruby definition to be found, result_count = %v", payload["result_count"])
	}
}

// TestExecuteCallHierarchyFallsBackToSearchForUnsupportedLanguage verifies that
// find_callers on a file whose language has no structural backend degrades to a
// literal search for the symbol instead of failing, so the model still gets the
// definition and any call sites rather than an error it has to recover from.
func TestExecuteCallHierarchyFallsBackToSearchForUnsupportedLanguage(t *testing.T) {
	repoRoot := t.TempDir()
	writeRepoFile(t, repoRoot, "src/auth.rb", "def redirect_allowed(url)\n  true\nend\n")
	// A caller in another file confirms the fallback widens a single-file scope to a
	// repo-wide search rather than only inspecting src/auth.rb.
	writeRepoFile(t, repoRoot, "app/login.rb", "redirect_allowed(next_url)\n")

	engine := NewEngine(stubSource{}, &capturingLLM{}, retrieval.NewLocalEngine(), config.Profile{Model: "test"})
	results := engine.executeToolCalls(context.Background(), repoRoot, []llm.ToolCall{
		{ID: "c1", Name: "find_callers", Arguments: `{"symbol":"redirect_allowed","path":"src/auth.rb"}`},
	}, freshToolRoundState())

	payload := decodeToolPayload(t, results[0].Content)
	if _, isErr := payload["error"]; isErr {
		t.Fatalf("find_callers returned an error instead of a search fallback: %#v", payload)
	}
	if payload["fallback"] != "search" {
		t.Fatalf("expected fallback=search, got %#v", payload)
	}
	if payload["mode"] != "callers" {
		t.Fatalf("expected mode=callers, got %v", payload["mode"])
	}
	if rc, _ := payload["result_count"].(float64); rc < 2 {
		t.Fatalf("expected the definition and the caller to be found, result_count = %v", payload["result_count"])
	}
}

func TestExecuteFindReferencesReturnsResultAndDeduplicates(t *testing.T) {
	retrievalEngine := &countingRetrieval{}
	engine := NewEngine(stubSource{}, &capturingLLM{}, retrievalEngine, config.Profile{Model: "test"})
	state := freshToolRoundState()
	call := llm.ToolCall{ID: "refs-1", Name: "find_references", Arguments: `{"symbol":"Shared","path":"pkg/state.go"}`}

	first := decodeToolPayload(t, engine.executeToolCall(context.Background(), "", call, state))
	if target, ok := first["target"].(map[string]any); !ok || target["name"] != "Shared" {
		t.Fatalf("reference result = %#v", first)
	}
	second := decodeToolPayload(t, engine.executeToolCall(context.Background(), "", call, state))
	if got := nestedString(second, "error", "code"); got != "already_requested" {
		t.Fatalf("duplicate result = %#v", second)
	}
	if len(retrievalEngine.paths) != 1 || retrievalEngine.paths[0] != "references:pkg/state.go:Shared" {
		t.Fatalf("retrieval calls = %v", retrievalEngine.paths)
	}
}

func TestToolResultLimiterCapsReferenceFunctionsAndBytes(t *testing.T) {
	result := &retrieval.ReferenceResult{
		Target: retrieval.ReferenceTarget{Name: "Shared", Kind: "variable", Definition: retrieval.CodeLocation{Content: "var Shared = 1"}},
	}
	for i := range 40 {
		result.Functions = append(result.Functions, retrieval.ReferenceContext{
			Name:         fmt.Sprintf("use%d", i),
			CodeLocation: retrieval.CodeLocation{FilePath: fmt.Sprintf("use%d.go", i), Content: strings.Repeat("x", 8<<10)},
		})
	}

	raw := mustToolResultJSON(result)
	limited := limitToolResultJSON(raw, 8192)
	var bounded map[string]any
	err := json.Unmarshal([]byte(limited), &bounded)
	if err != nil {
		t.Fatal(err)
	}
	functions, _ := bounded["functions"].([]any)
	if bounded["truncated"] != true || intFromJSON(bounded["omitted_contexts"]) == 0 || len(functions) > toollimits.MaxReferenceFunctions || tokenestimate.Estimate(limited) > 8192 {
		t.Fatalf("bounded result: truncated=%v omitted=%v functions=%d bytes=%d", bounded["truncated"], bounded["omitted_contexts"], len(functions), len(limited))
	}
}

func TestExecuteFindReferencesFallsBackForUnsupportedLanguage(t *testing.T) {
	repoRoot := t.TempDir()
	writeRepoFile(t, repoRoot, "src/state.rb", "VALUE = 1\n")
	writeRepoFile(t, repoRoot, "src/use.rb", "puts VALUE\n")
	engine := NewEngine(stubSource{}, &capturingLLM{}, retrieval.NewLocalEngine(), config.Profile{Model: "test"})
	results := engine.executeToolCalls(context.Background(), repoRoot, []llm.ToolCall{{
		ID: "refs-1", Name: "find_references", Arguments: `{"symbol":"VALUE","path":"src/state.rb"}`,
	}}, freshToolRoundState())
	payload := decodeToolPayload(t, results[0].Content)
	if payload["fallback"] != "search" || intFromJSON(payload["result_count"]) != 2 {
		t.Fatalf("fallback = %#v", payload)
	}
}

func TestExecuteFindReferencesFallsBackForDirectoryAndRepoScopes(t *testing.T) {
	repoRoot := t.TempDir()
	writeRepoFile(t, repoRoot, "src/state.rb", "VALUE = 1\n")
	writeRepoFile(t, repoRoot, "src/use.rb", "puts VALUE\n")
	engine := NewEngine(stubSource{}, &capturingLLM{}, retrieval.NewLocalEngine(), config.Profile{Model: "test"})

	for i, path := range []string{"src", ""} {
		arguments := fmt.Sprintf(`{"symbol":"VALUE","path":%q}`, path)
		results := engine.executeToolCalls(context.Background(), repoRoot, []llm.ToolCall{{
			ID: fmt.Sprintf("refs-%d", i), Name: "find_references", Arguments: arguments,
		}}, freshToolRoundState())
		payload := decodeToolPayload(t, results[0].Content)
		if payload["fallback"] != "search" || intFromJSON(payload["result_count"]) != 2 {
			t.Fatalf("path %q fallback = %#v", path, payload)
		}
	}
}

// A repo-wide lookup for a symbol that does not exist must not claim the file
// type is unsupported: the structural pass did run, it just found nothing.
func TestExecuteFindReferencesReportsAbsentSymbolInAnalyzableRepo(t *testing.T) {
	repoRoot := t.TempDir()
	writeRepoFile(t, repoRoot, "go.mod", "module example.com/absent\n\ngo 1.25\n")
	writeRepoFile(t, repoRoot, "app.go", "package absent\n\nfunc Run() {}\n")

	engine := NewEngine(stubSource{}, &capturingLLM{}, retrieval.NewLocalEngine(), config.Profile{Model: "test"})
	results := engine.executeToolCalls(context.Background(), repoRoot, []llm.ToolCall{{
		ID: "refs-absent", Name: "find_references", Arguments: `{"symbol":"NotThere","path":""}`,
	}}, freshToolRoundState())
	payload := decodeToolPayload(t, results[0].Content)
	note, _ := payload["note"].(string)
	if payload["fallback"] != "search" || intFromJSON(payload["result_count"]) != 0 {
		t.Fatalf("absent-symbol payload = %#v", payload)
	}
	if !strings.Contains(note, "no declaration") || strings.Contains(note, "unavailable for this file type") {
		t.Fatalf("absent-symbol note = %q", note)
	}
}

// The Go path must share the parsed path's not-found error type, or an absent
// Go symbol never reaches the literal-search fallback.
func TestExecuteFindReferencesFallsBackForAbsentGoSymbolInFile(t *testing.T) {
	repoRoot := t.TempDir()
	writeRepoFile(t, repoRoot, "go.mod", "module example.com/absentgo\n\ngo 1.25\n")
	writeRepoFile(t, repoRoot, "app.go", "package absentgo\n\nfunc Run() {}\n")
	writeRepoFile(t, repoRoot, "notes.txt", "Missing appears here\n")

	engine := NewEngine(stubSource{}, &capturingLLM{}, retrieval.NewLocalEngine(), config.Profile{Model: "test"})
	results := engine.executeToolCalls(context.Background(), repoRoot, []llm.ToolCall{{
		ID: "refs-go-absent", Name: "find_references", Arguments: `{"symbol":"Missing","path":"app.go"}`,
	}}, freshToolRoundState())
	payload := decodeToolPayload(t, results[0].Content)
	if payload["fallback"] != "search" || intFromJSON(payload["result_count"]) != 1 {
		t.Fatalf("absent Go symbol payload = %#v", payload)
	}
}

// A file left unparsed for a budget reason must answer with literal matches in
// the same turn: telling the model to search itself costs a round trip, and a
// deliberate skip reported as retrieval_failed reads like an outage worth
// retrying.
func TestExecuteFindCallersFallsBackForUnparsedFile(t *testing.T) {
	repoRoot := t.TempDir()
	var big strings.Builder
	for i := range 200 {
		fmt.Fprintf(&big, "def handler_%d(payload):\n    return {\"a\": payload[\"u\"]}\n\n", i)
	}
	writeRepoFile(t, repoRoot, "bot.py", big.String())
	writeRepoFile(t, repoRoot, "use.py", "from bot import handler_7\n\ndef go():\n    return handler_7({})\n")
	t.Setenv("NICKPIT_MAX_STRUCTURAL_PARSE_BYTES", "64")

	engine := NewEngine(stubSource{}, &capturingLLM{}, retrieval.NewLocalEngine(), config.Profile{Model: "test"})
	results := engine.executeToolCalls(context.Background(), repoRoot, []llm.ToolCall{{
		ID: "callers-unparsed", Name: "find_callers", Arguments: `{"symbol":"handler_7","path":"bot.py"}`,
	}}, freshToolRoundState())
	payload := decodeToolPayload(t, results[0].Content)

	if payload["fallback"] != "search" {
		t.Fatalf("unparsed file did not fall back to search: %#v", payload)
	}
	if payload["error"] != nil {
		t.Fatalf("a budget skip must not surface as an error: %#v", payload)
	}
	note, _ := payload["note"].(string)
	if !strings.Contains(note, "bot.py") || !strings.Contains(note, "unparsed") {
		t.Fatalf("note %q does not explain which file was skipped", note)
	}
	if strings.Contains(note, "unavailable for this file type") {
		t.Fatalf("note %q blames the language for a size skip", note)
	}
	if intFromJSON(payload["result_count"]) == 0 {
		t.Fatalf("fallback search found no literal matches: %#v", payload)
	}
}

// The reference path keeps working on an unparsed file — its declaration
// patterns run over the raw text, so only the structural bindings are missing.
// It reaches the fallback just for a symbol nothing declares, and then the note
// must disclose that a file in scope was never parsed instead of presenting the
// emptiness as proof the symbol does not exist.
func TestExecuteFindReferencesDisclosesUnparsedFileWhenNothingIsFound(t *testing.T) {
	repoRoot := t.TempDir()
	var big strings.Builder
	for i := range 200 {
		fmt.Fprintf(&big, "def handler_%d(payload):\n    return {\"a\": payload[\"u\"]}\n\n", i)
	}
	writeRepoFile(t, repoRoot, "bot.py", big.String())
	writeRepoFile(t, repoRoot, "use.py", "def go():\n    return 1\n")
	t.Setenv("NICKPIT_MAX_STRUCTURAL_PARSE_BYTES", "64")

	engine := NewEngine(stubSource{}, &capturingLLM{}, retrieval.NewLocalEngine(), config.Profile{Model: "test"})
	results := engine.executeToolCalls(context.Background(), repoRoot, []llm.ToolCall{{
		ID: "refs-unparsed", Name: "find_references", Arguments: `{"symbol":"never_declared","path":""}`,
	}}, freshToolRoundState())
	payload := decodeToolPayload(t, results[0].Content)

	if payload["fallback"] != "search" {
		t.Fatalf("absent symbol did not fall back to search: %#v", payload)
	}
	note, _ := payload["note"].(string)
	if !strings.Contains(note, "unparsed") || !strings.Contains(note, "bot.py") {
		t.Fatalf("note %q does not disclose the unparsed file", note)
	}
}

// A repository with nothing unparsed must keep the plain not-found wording: the
// disclosure is only honest when a file really was skipped.
func TestExecuteFindReferencesKeepsPlainNoteWhenEverythingParsed(t *testing.T) {
	repoRoot := t.TempDir()
	writeRepoFile(t, repoRoot, "bot.py", "def handler(payload):\n    return payload\n")

	engine := NewEngine(stubSource{}, &capturingLLM{}, retrieval.NewLocalEngine(), config.Profile{Model: "test"})
	results := engine.executeToolCalls(context.Background(), repoRoot, []llm.ToolCall{{
		ID: "refs-parsed", Name: "find_references", Arguments: `{"symbol":"never_declared","path":""}`,
	}}, freshToolRoundState())
	payload := decodeToolPayload(t, results[0].Content)
	note, _ := payload["note"].(string)
	if strings.Contains(note, "unparsed") {
		t.Fatalf("note %q claims a skip in a fully parsed repository", note)
	}
	if !strings.Contains(note, "no declaration") {
		t.Fatalf("note %q lost the not-found wording", note)
	}
}

// TestExecuteSearchReplacesFunctionMatchesForSupportedLanguage guards the
// post-search optimization for languages with a structural backend.
func TestExecuteSearchReplacesFunctionMatchesForSupportedLanguage(t *testing.T) {
	repoRoot := t.TempDir()
	writeRepoFile(t, repoRoot, "src/demo.go", "package demo\n\nfunc Run() int { return 1 }\n")

	counting := &countingRetrieval{}
	engine := NewEngine(stubSource{}, &capturingLLM{}, counting, config.Profile{Model: "test"})
	results := engine.executeToolCalls(context.Background(), repoRoot, []llm.ToolCall{
		{ID: "c1", Name: "search", Arguments: `{"path":"src/demo.go","query":"Run()"}`},
	}, freshToolRoundState())

	searchIndex, callersIndex := -1, -1
	for i, p := range counting.paths {
		if strings.HasPrefix(p, "search:") && searchIndex < 0 {
			searchIndex = i
		}
		if strings.HasPrefix(p, "callers:") && strings.Contains(p, "Run") {
			callersIndex = i
		}
	}
	if searchIndex < 0 || callersIndex <= searchIndex {
		t.Fatalf("expected literal search before find_callers replacement, recorded paths = %v", counting.paths)
	}
	if payload := decodeToolPayload(t, results[0].Content); payload["mode"] != "callers" {
		t.Fatalf("optimized payload = %#v, want callers hierarchy", payload)
	}
}

func TestExecuteSearchReplacesIdentifierMatchesWithReferences(t *testing.T) {
	repoRoot := t.TempDir()
	writeRepoFile(t, repoRoot, "go.mod", "module example.com/searchrefs\n\ngo 1.25\n")
	writeRepoFile(t, repoRoot, "src/demo.go", "package demo\n\nvar Shared = 1\n\nfunc Read() int { return Shared }\n")

	engine := NewEngine(stubSource{}, &capturingLLM{}, retrieval.NewLocalEngine(), config.Profile{Model: "test"})
	results := engine.executeToolCalls(context.Background(), repoRoot, []llm.ToolCall{
		{ID: "c1", Name: "search", Arguments: `{"path":"src","query":"Shared"}`},
	}, freshToolRoundState())
	payload := decodeToolPayload(t, results[0].Content)
	target, _ := payload["target"].(map[string]any)
	if target["name"] != "Shared" || target["kind"] != "variable" {
		t.Fatalf("optimized payload = %#v, want variable references", payload)
	}
	if _, literal := payload["results"]; literal {
		t.Fatalf("literal snippets were not replaced: %#v", payload)
	}
}

func TestExecuteSearchPreservesUnclassifiedLiteralMatches(t *testing.T) {
	repoRoot := t.TempDir()
	writeRepoFile(t, repoRoot, "go.mod", "module example.com/mixedsearch\n\ngo 1.25\n")
	writeRepoFile(t, repoRoot, "version.go", "package mixedsearch\n\nvar VERSION = 1\n")
	writeRepoFile(t, repoRoot, "release.sh", "echo $VERSION\n")

	engine := NewEngine(stubSource{}, &capturingLLM{}, retrieval.NewLocalEngine(), config.Profile{Model: "test"})
	results := engine.executeToolCalls(context.Background(), repoRoot, []llm.ToolCall{
		{ID: "c1", Name: "search", Arguments: `{"query":"VERSION"}`},
	}, freshToolRoundState())
	payload := decodeToolPayload(t, results[0].Content)
	target, _ := payload["target"].(map[string]any)
	if target["name"] != "VERSION" || target["kind"] != "variable" {
		t.Fatalf("mixed payload target = %#v", payload)
	}
	literals, _ := payload["literal_results"].([]any)
	if len(literals) != 1 || intFromJSON(payload["literal_result_count"]) != 1 {
		t.Fatalf("mixed payload literals = %#v", payload)
	}
	literal, _ := literals[0].(map[string]any)
	location, _ := literal["code_location"].(map[string]any)
	if location["file_path"] != "release.sh" {
		t.Fatalf("preserved literal location = %#v", location)
	}
}

// A path-scoped search can contain only usages, so the declaration is resolved
// by the repo-wide fallback. Its reference analysis still covers the literal
// hits, which must not be repeated alongside it.
func TestExecuteSearchClassifiesFallbackResolvedMatches(t *testing.T) {
	repoRoot := t.TempDir()
	writeRepoFile(t, repoRoot, "go.mod", "module example.com/fallbackrefs\n\ngo 1.25\n")
	writeRepoFile(t, repoRoot, "config.go", "package fallbackrefs\n\nvar Timeout = 1\n")
	writeRepoFile(t, repoRoot, "use.go", "package fallbackrefs\n\nfunc Use() int { return Timeout }\n")

	engine := NewEngine(stubSource{}, &capturingLLM{}, retrieval.NewLocalEngine(), config.Profile{Model: "test"})
	results := engine.executeToolCalls(context.Background(), repoRoot, []llm.ToolCall{
		{ID: "c1", Name: "search", Arguments: `{"query":"Timeout","path":"use.go"}`},
	}, freshToolRoundState())
	payload := decodeToolPayload(t, results[0].Content)
	target, _ := payload["target"].(map[string]any)
	if target["name"] != "Timeout" {
		t.Fatalf("fallback payload target = %#v", payload)
	}
	if literals, _ := payload["literal_results"].([]any); len(literals) != 0 {
		t.Fatalf("fallback payload duplicates literal hits: %#v", payload)
	}
	if _, literal := payload["results"]; literal {
		t.Fatalf("literal snippets were not replaced: %#v", payload)
	}
}

func TestExecuteSearchClassifiesIndividualOccurrences(t *testing.T) {
	repoRoot := t.TempDir()
	writeRepoFile(t, repoRoot, "go.mod", "module example.com/occurrences\n\ngo 1.25\n")
	writeRepoFile(t, repoRoot, "version.go", "package occurrences\n\nvar VERSION = 1\n// VERSION documentation\nvar banner = \"VERSION\"\n")

	engine := NewEngine(stubSource{}, &capturingLLM{}, retrieval.NewLocalEngine(), config.Profile{Model: "test"})
	results := engine.executeToolCalls(context.Background(), repoRoot, []llm.ToolCall{
		{ID: "c1", Name: "search", Arguments: `{"query":"VERSION"}`},
	}, freshToolRoundState())
	payload := decodeToolPayload(t, results[0].Content)
	if target, _ := payload["target"].(map[string]any); target["name"] != "VERSION" {
		t.Fatalf("occurrence payload target = %#v", payload)
	}
	literals, _ := payload["literal_results"].([]any)
	if len(literals) != 2 || intFromJSON(payload["literal_result_count"]) != 2 {
		t.Fatalf("occurrence literals = %#v, want comment and string", payload)
	}
	lines := make([]int, 0, len(literals))
	for _, raw := range literals {
		literal, _ := raw.(map[string]any)
		location, _ := literal["code_location"].(map[string]any)
		rangePayload, _ := location["line_range"].(map[string]any)
		lines = append(lines, intFromJSON(rangePayload["start"]))
	}
	if !reflect.DeepEqual(lines, []int{4, 5}) {
		t.Fatalf("literal lines = %v, want [4 5]", lines)
	}
}

func TestExecuteSearchPreservesFunctionValueReferences(t *testing.T) {
	repoRoot := t.TempDir()
	writeRepoFile(t, repoRoot, "go.mod", "module example.com/functionrefs\n\ngo 1.25\n")
	writeRepoFile(t, repoRoot, "run.go", "package functionrefs\n\nfunc Run() {}\nvar Callback = Run\nfunc Start() { Run() }\n")

	engine := NewEngine(stubSource{}, &capturingLLM{}, retrieval.NewLocalEngine(), config.Profile{Model: "test"})
	results := engine.executeToolCalls(context.Background(), repoRoot, []llm.ToolCall{
		{ID: "c1", Name: "search", Arguments: `{"query":"Run"}`},
	}, freshToolRoundState())
	payload := decodeToolPayload(t, results[0].Content)
	if _, optimized := payload["root"]; !optimized {
		t.Fatalf("function search was not optimized: %#v", payload)
	}
	literals, _ := payload["literal_results"].([]any)
	if len(literals) != 1 {
		t.Fatalf("function literal results = %#v, want callback assignment", payload)
	}
	literal, _ := literals[0].(map[string]any)
	location, _ := literal["code_location"].(map[string]any)
	lineRange, _ := location["line_range"].(map[string]any)
	if intFromJSON(lineRange["start"]) != 4 {
		t.Fatalf("function literal location = %#v, want line 4", location)
	}
}

func TestExecuteSearchRetainsTruncatedFilesWhenOptimized(t *testing.T) {
	counting := &countingRetrieval{truncatedFiles: []string{"large.sh"}}
	engine := NewEngine(stubSource{}, &capturingLLM{}, counting, config.Profile{Model: "test"})
	results := engine.executeToolCalls(context.Background(), "", []llm.ToolCall{
		{ID: "c1", Name: "search", Arguments: `{"path":"pkg","query":"Run()"}`},
	}, freshToolRoundState())
	payload := decodeToolPayload(t, results[0].Content)
	if _, optimized := payload["root"]; !optimized {
		t.Fatalf("search was not optimized: %#v", payload)
	}
	truncated, _ := payload["truncated_files"].([]any)
	if len(truncated) != 1 || truncated[0] != "large.sh" {
		t.Fatalf("optimized truncated_files = %#v", payload)
	}
}

// wideReferenceRetrieval answers with more reference contexts than one result
// may carry, and reports a use in every one of them.
type wideReferenceRetrieval struct {
	*countingRetrieval
	contexts int
}

func referenceContextFile(index int) string { return fmt.Sprintf("pkg/ref-%02d.go", index) }

func (r *wideReferenceRetrieval) FindReferences(_ context.Context, _ string, symbol retrieval.SymbolRef) (*retrieval.ReferenceResult, error) {
	result := &retrieval.ReferenceResult{
		Target: retrieval.ReferenceTarget{
			Name: symbol.Name, Kind: "variable",
			Definition: testCallNodeLocation("pkg/decl.go", 3, 3, "var "+symbol.Name+" = 1"),
		},
		Functions: []retrieval.ReferenceContext{}, OutsideFunctions: []retrieval.ReferenceContext{}, Complete: true,
	}
	for i := range r.contexts {
		location := testCallNodeLocation(referenceContextFile(i), 5, 9, "func use() {}")
		result.Functions = append(result.Functions, retrieval.ReferenceContext{
			Name: fmt.Sprintf("use%02d", i), CodeLocation: location,
			References: []retrieval.ReferenceOccurrence{{
				Role: "read", Confidence: "exact", Column: 9,
				CodeLocation: testCallNodeLocation(referenceContextFile(i), 7, 7, "\t_ = "+symbol.Name),
			}},
		})
		result.ExactReferenceCount++
	}
	return result, nil
}

// The reference analysis is cut to the item limit before the model sees it, so
// a literal match only the dropped contexts covered has to stay in the literal
// results: counting it as classified drops it from the answer altogether.
func TestOptimizedSearchKeepsLiteralMatchesCutFromReferenceContexts(t *testing.T) {
	dropped := toollimits.MaxReferenceFunctions + 4
	literalResults := []retrieval.SearchResult{
		{CodeLocation: testCallNodeLocation(referenceContextFile(0), 7, 7, "\t_ = Shared")},
		{CodeLocation: testCallNodeLocation(referenceContextFile(dropped), 7, 7, "\t_ = Shared")},
	}
	backend := &wideReferenceRetrieval{
		countingRetrieval: &countingRetrieval{literalResults: literalResults, hasCustomResults: true},
		contexts:          dropped + 1,
	}
	engine := NewEngine(stubSource{}, &capturingLLM{}, backend, config.Profile{Model: "test"})
	results := engine.executeToolCalls(context.Background(), "", []llm.ToolCall{
		{ID: "c1", Name: "search", Arguments: `{"query":"Shared"}`},
	}, freshToolRoundState())

	payload := decodeToolPayload(t, results[0].Content)
	functions, _ := payload["functions"].([]any)
	if len(functions) != toollimits.MaxReferenceFunctions {
		t.Fatalf("emitted contexts = %d, want the item limit %d", len(functions), toollimits.MaxReferenceFunctions)
	}
	if payload["complete"] != false || intFromJSON(payload["omitted_contexts"]) == 0 || payload["truncated"] != true {
		t.Fatalf("cut analysis is not marked incomplete: %#v", payload)
	}
	literals, _ := payload["literal_results"].([]any)
	if len(literals) != 1 {
		t.Fatalf("literal_results = %#v, want the match whose context was cut", literals)
	}
	location, _ := literals[0].(map[string]any)["code_location"].(map[string]any)
	if location["file_path"] != referenceContextFile(dropped) {
		t.Fatalf("kept literal match = %#v, want %s", location, referenceContextFile(dropped))
	}
}

// caseSplitRetrieval resolves only the lowercase spelling, so an enrichment
// that ignores case sensitivity answers with a symbol the query excluded.
type caseSplitRetrieval struct {
	*countingRetrieval
}

func (r *caseSplitRetrieval) FindReferences(ctx context.Context, repoRoot string, symbol retrieval.SymbolRef) (*retrieval.ReferenceResult, error) {
	if symbol.Name != "shared" {
		r.mu.Lock()
		r.paths = append(r.paths, fmt.Sprintf("references:%s:%s", symbol.Path, symbol.Name))
		r.mu.Unlock()
		return nil, &retrieval.SymbolNotFoundError{Name: symbol.Name, Path: symbol.Path}
	}
	return r.countingRetrieval.FindReferences(ctx, repoRoot, symbol)
}

func TestCaseSensitiveSearchIsNotEnrichedWithAnotherSpelling(t *testing.T) {
	literalResults := []retrieval.SearchResult{
		{CodeLocation: testCallNodeLocation("pkg/use.go", 4, 4, "\tShared := newShared(shared)")},
	}
	backend := &caseSplitRetrieval{countingRetrieval: &countingRetrieval{
		literalResults: literalResults, hasCustomResults: true,
	}}
	engine := NewEngine(stubSource{}, &capturingLLM{}, backend, config.Profile{Model: "test"})
	results := engine.executeToolCalls(context.Background(), "", []llm.ToolCall{
		{ID: "c1", Name: "search", Arguments: `{"query":"Shared","case_sensitive":true}`},
	}, freshToolRoundState())

	payload := decodeToolPayload(t, results[0].Content)
	if _, structural := payload["target"]; structural {
		t.Fatalf("case-sensitive search was answered with another spelling's references: %#v", payload)
	}
	for _, call := range backend.paths {
		if strings.Contains(call, ":shared") {
			t.Fatalf("case-sensitive search looked up a differently cased symbol: %v", backend.paths)
		}
	}
}

// The search delivered this symbol's references, so the follow-up the model
// most naturally makes — no path, no line — must not run the whole analysis a
// second time.
func TestSearchReferenceReservationCoversPathlessFollowup(t *testing.T) {
	backend := &countingRetrieval{hasCustomResults: true, literalResults: []retrieval.SearchResult{
		{CodeLocation: testCallNodeLocation("pkg/decl.go", 3, 3, "var Shared = 1")},
	}}
	engine := NewEngine(stubSource{}, &capturingLLM{}, backend, config.Profile{Model: "test"})
	state := freshToolRoundState()
	engine.executeToolCalls(context.Background(), "", []llm.ToolCall{
		{ID: "c1", Name: "search", Arguments: `{"query":"Shared"}`},
	}, state)
	before := len(backend.paths)

	followup := engine.executeToolCall(context.Background(), "", llm.ToolCall{
		ID: "c2", Name: "find_references", Arguments: `{"symbol":"Shared"}`,
	}, state)
	payload := decodeToolPayload(t, followup)
	if payload["status"] != "error" {
		t.Fatalf("pathless follow-up re-ran the analysis: %#v", payload)
	}
	if len(backend.paths) != before {
		t.Fatalf("retrieval calls after follow-up = %v", backend.paths)
	}
}

// Several declarations of one name cannot be looked up without a path — that
// call is ambiguous — so the search must not reserve it.
func TestSearchReferenceReservationLeavesAmbiguousPathlessCallOpen(t *testing.T) {
	literalResults := make([]retrieval.SearchResult, 2)
	for i := range literalResults {
		literalResults[i] = retrieval.SearchResult{
			CodeLocation: testCallNodeLocation(fmt.Sprintf("pkg/file-%d.go", i), 5, 5, "var Shared = 1"),
		}
	}
	backend := &perFileReferenceRetrieval{countingRetrieval: &countingRetrieval{
		literalResults: literalResults, hasCustomResults: true,
	}}
	engine := NewEngine(stubSource{}, &capturingLLM{}, backend, config.Profile{Model: "test"})
	state := freshToolRoundState()
	engine.executeToolCalls(context.Background(), "", []llm.ToolCall{
		{ID: "c1", Name: "search", Arguments: `{"query":"Shared"}`},
	}, state)

	followup := engine.executeToolCall(context.Background(), "", llm.ToolCall{
		ID: "c2", Name: "find_references", Arguments: `{"symbol":"Shared"}`,
	}, state)
	if payload := decodeToolPayload(t, followup); payload["status"] == "error" {
		t.Fatalf("pathless call was reserved by one of several declarations: %#v", payload)
	}
}

// perFileReferenceRetrieval reports a distinct declaration per lookup path.
type perFileReferenceRetrieval struct {
	*countingRetrieval
}

func (r *perFileReferenceRetrieval) FindReferences(ctx context.Context, repoRoot string, symbol retrieval.SymbolRef) (*retrieval.ReferenceResult, error) {
	result, err := r.countingRetrieval.FindReferences(ctx, repoRoot, symbol)
	if err != nil {
		return nil, err
	}
	result.Target.Definition = testCallNodeLocation(pathOrDefault(symbol.Path, "pkg/file-0.go"), 5, 5, "var Shared = 1")
	return result, nil
}

func TestExecuteSearchGroupsMatchesByDeclaration(t *testing.T) {
	repoRoot := t.TempDir()
	writeRepoFile(t, repoRoot, "a.py", "VALUE = 1\n")
	writeRepoFile(t, repoRoot, "b.py", "VALUE = 2\n")

	engine := NewEngine(stubSource{}, &capturingLLM{}, retrieval.NewLocalEngine(), config.Profile{Model: "test"})
	results := engine.executeToolCalls(context.Background(), repoRoot, []llm.ToolCall{
		{ID: "c1", Name: "search", Arguments: `{"query":"VALUE"}`},
	}, freshToolRoundState())
	payload := decodeToolPayload(t, results[0].Content)
	references, _ := payload["reference_results"].([]any)
	if len(references) != 2 || intFromJSON(payload["structural_result_count"]) != 2 {
		t.Fatalf("grouped search payload = %#v, want two reference targets", payload)
	}
	if literals, _ := payload["literal_results"].([]any); len(literals) != 0 {
		t.Fatalf("grouped search retained classified literals: %#v", payload)
	}
}

func TestStandaloneSearchReturnsGroupedStructuralResults(t *testing.T) {
	repoRoot := t.TempDir()
	writeRepoFile(t, repoRoot, "a.py", "VALUE = 1\n")
	writeRepoFile(t, repoRoot, "b.py", "VALUE = 2\n")
	engine := NewEngine(stubSource{}, &capturingLLM{}, retrieval.NewLocalEngine(), config.Profile{Model: "test"})

	result, err := engine.ExecuteSearch(context.Background(), repoRoot, SearchOptions{Query: "VALUE", ContextLines: -1})
	if err != nil {
		t.Fatal(err)
	}
	grouped, ok := result.(*GroupedSearchResult)
	if !ok || grouped.StructuralResultCount != 2 || len(grouped.ReferenceResults) != 2 || len(grouped.LiteralResults) != 0 {
		t.Fatalf("standalone grouped result = %#v", result)
	}
}

// The standalone API returns each shape executeSearch can produce as its own
// concrete type, and keeps preserved literal matches next to structural ones.
func TestStandaloneSearchReturnsEachResultShape(t *testing.T) {
	repoRoot := t.TempDir()
	writeRepoFile(t, repoRoot, "go.mod", "module example.com/shapes\n\ngo 1.25\n")
	writeRepoFile(t, repoRoot, "run.go", "package shapes\n\nfunc Run() {}\nfunc Start() { Run() }\n")
	writeRepoFile(t, repoRoot, "value.go", "package shapes\n\nvar Value = 1\n")
	writeRepoFile(t, repoRoot, "notes.txt", "Value mentioned here\n")
	engine := NewEngine(stubSource{}, &capturingLLM{}, retrieval.NewLocalEngine(), config.Profile{Model: "test"})

	literal, err := engine.ExecuteSearch(context.Background(), repoRoot, SearchOptions{Query: "mentioned here", ContextLines: -1})
	if err != nil {
		t.Fatal(err)
	}
	if results, ok := literal.(*retrieval.SearchResults); !ok || results.ResultCount == 0 {
		t.Fatalf("literal search result = %#v", literal)
	}

	callers, err := engine.ExecuteSearch(context.Background(), repoRoot, SearchOptions{Query: "Run", ContextLines: -1})
	if err != nil {
		t.Fatal(err)
	}
	if hierarchy, ok := callers.(*CallHierarchyResult); !ok || hierarchy.Root.Name != "Run" || hierarchy.Symbol != "Run" {
		t.Fatalf("function search result = %#v", callers)
	}

	mixed, err := engine.ExecuteSearch(context.Background(), repoRoot, SearchOptions{Query: "Value", ContextLines: -1})
	if err != nil {
		t.Fatal(err)
	}
	combined, ok := mixed.(*MixedSearchResult)
	if !ok || combined.References == nil || combined.References.Target.Name != "Value" {
		t.Fatalf("mixed search result = %#v", mixed)
	}
	if len(combined.LiteralResults) != 1 || combined.LiteralResults[0].CodeLocation.FilePath != "notes.txt" {
		t.Fatalf("mixed search literals = %#v", combined.LiteralResults)
	}
}

// Repeating an ambiguous find_references is deterministic, so it has to count
// as a duplicate; only a retry pinned to one declaration is a new call.
func TestExecuteFindReferencesRecordsAmbiguousCallAsSeen(t *testing.T) {
	repoRoot := t.TempDir()
	writeRepoFile(t, repoRoot, "handlers.ts", "class A {\n  run() { return 1 }\n}\nclass B {\n  run() { return 2 }\n}\n")
	engine := NewEngine(stubSource{}, &capturingLLM{}, retrieval.NewLocalEngine(), config.Profile{Model: "test"})
	state := freshToolRoundState()
	call := llm.ToolCall{ID: "refs", Name: "find_references", Arguments: `{"symbol":"run","path":"handlers.ts"}`}

	if got := nestedString(decodeToolPayload(t, engine.executeToolCall(context.Background(), repoRoot, call, state)), "error", "code"); got != "ambiguous_symbol" {
		t.Fatalf("first call error = %q", got)
	}
	if got := nestedString(decodeToolPayload(t, engine.executeToolCall(context.Background(), repoRoot, call, state)), "error", "code"); got != "already_requested" {
		t.Fatalf("identical retry error = %q, want already_requested", got)
	}
	pinned := llm.ToolCall{ID: "refs-pinned", Name: "find_references", Arguments: `{"symbol":"run","path":"handlers.ts","line":5}`}
	payload := decodeToolPayload(t, engine.executeToolCall(context.Background(), repoRoot, pinned, state))
	if payload["status"] == "error" {
		t.Fatalf("pinned retry was blocked: %#v", payload)
	}
}

// A failed reference lookup must not leave the dedup key reserved, or the model
// can never call find_references for that symbol again.
func TestExecuteSearchLeavesReferenceKeyFreeWhenLookupFails(t *testing.T) {
	repoRoot := t.TempDir()
	writeRepoFile(t, repoRoot, "go.mod", "module example.com/reserve\n\ngo 1.25\n")
	writeRepoFile(t, repoRoot, "value.go", "package reserve\n\nvar Value = 1\n")

	engine := NewEngine(stubSource{}, &capturingLLM{}, &failingReferenceRetrieval{Engine: retrieval.NewLocalEngine()}, config.Profile{Model: "test"})
	state := freshToolRoundState()
	engine.executeToolCalls(context.Background(), repoRoot, []llm.ToolCall{
		{ID: "c1", Name: "search", Arguments: `{"query":"Value"}`},
	}, state)

	payload := decodeToolPayload(t, engine.executeToolCall(context.Background(), repoRoot, llm.ToolCall{
		ID: "refs", Name: "find_references", Arguments: `{"symbol":"Value","path":"value.go"}`,
	}, state))
	if nestedString(payload, "error", "code") == "already_requested" {
		t.Fatalf("failed search lookup reserved the dedup key: %#v", payload)
	}
}

// failingReferenceRetrieval resolves declarations normally but fails every
// reference collection, the shape of a lookup that dies after resolution.
type failingReferenceRetrieval struct {
	retrieval.Engine
}

func (r *failingReferenceRetrieval) FindReferences(context.Context, string, retrieval.SymbolRef) (*retrieval.ReferenceResult, error) {
	return nil, errors.New("reference collection failed")
}

func (r *failingReferenceRetrieval) ResolveReferenceTargets(ctx context.Context, repoRoot string, symbols []retrieval.SymbolRef) []retrieval.ReferenceTargetResult {
	resolver, ok := r.Engine.(retrieval.ReferenceTargetResolver)
	if !ok {
		return make([]retrieval.ReferenceTargetResult, len(symbols))
	}
	return resolver.ResolveReferenceTargets(ctx, repoRoot, symbols)
}

// A path-scoped search whose matches are all usages spends the whole lookup
// budget resolving nothing. The repo-wide fallback is the one lookup that can
// still succeed, so it must not be starved by that spend.
func TestExecuteSearchFallsBackAfterBudgetSpentOnUsages(t *testing.T) {
	repoRoot := t.TempDir()
	writeRepoFile(t, repoRoot, "go.mod", "module example.com/budget\n\ngo 1.25\n")
	writeRepoFile(t, repoRoot, "decl.go", "package budget\n\nvar Shared = 1\n")

	// One usage file per lookup the budget allows, none of them declaring it,
	// so the first pass consumes the entire budget and resolves nothing.
	for i := range toollimits.MaxSearchStructuralLookups {
		writeRepoFile(t, repoRoot, fmt.Sprintf("uses/use%02d.go", i),
			fmt.Sprintf("package uses\n\nimport \"example.com/budget\"\n\nfunc Use%d() int { return budget.Shared }\n", i))
	}

	engine := NewEngine(stubSource{}, &capturingLLM{}, retrieval.NewLocalEngine(), config.Profile{Model: "test"})
	results := engine.executeToolCalls(context.Background(), repoRoot, []llm.ToolCall{
		{ID: "c1", Name: "search", Arguments: `{"query":"Shared","path":"uses"}`},
	}, freshToolRoundState())

	payload := decodeToolPayload(t, results[0].Content)
	target, _ := payload["target"].(map[string]any)
	if target["name"] != "Shared" {
		t.Fatalf("usage-only search was not upgraded by the fallback: %#v", payload)
	}
}

func TestExecuteSearchOptimizesReturnedCappedMatch(t *testing.T) {
	repoRoot := t.TempDir()
	writeRepoFile(t, repoRoot, "a.py", "VALUE = 1\n")
	writeRepoFile(t, repoRoot, "b.py", "VALUE = 2\n")

	engine := NewEngine(stubSource{}, &capturingLLM{}, retrieval.NewLocalEngine(), config.Profile{Model: "test"})
	results := engine.executeToolCalls(context.Background(), repoRoot, []llm.ToolCall{
		{ID: "c1", Name: "search", Arguments: `{"query":"VALUE","max_results":1}`},
	}, freshToolRoundState())
	payload := decodeToolPayload(t, results[0].Content)
	target, _ := payload["target"].(map[string]any)
	if target["name"] != "VALUE" || target["kind"] != "variable" {
		t.Fatalf("capped search payload = %#v, want returned match enriched", payload)
	}
}

// A broad identifier hits more files than the lookup budget allows. The
// upgrade proceeds with the budget's worth of lookups — the wider the spread,
// the more the structural grouping is worth — instead of abandoning the whole
// optimization, and the lookups stay bounded.
func TestExecuteSearchBoundsStructuralLookupsForBroadIdentifiers(t *testing.T) {
	results := make([]retrieval.SearchResult, toollimits.MaxSearchStructuralLookups+1)
	for i := range results {
		results[i] = retrieval.SearchResult{CodeLocation: retrieval.CodeLocation{
			FilePath: fmt.Sprintf("pkg/file-%02d.go", i),
			Content:  "if Shared != nil {}",
		}}
	}
	counting := &countingRetrieval{literalResults: results, hasCustomResults: true}
	engine := NewEngine(stubSource{}, &capturingLLM{}, counting, config.Profile{Model: "test"})
	toolResults := engine.executeToolCalls(context.Background(), "", []llm.ToolCall{
		{ID: "c1", Name: "search", Arguments: `{"query":"Shared"}`},
	}, freshToolRoundState())

	payload := decodeToolPayload(t, toolResults[0].Content)
	if got := intFromJSON(payload["structural_result_count"]); got != toollimits.MaxSearchStructuralLookups {
		t.Fatalf("structural_result_count = %d, want %d: %#v", got, toollimits.MaxSearchStructuralLookups, payload)
	}
	lookups := 0
	for _, call := range counting.paths {
		if strings.HasPrefix(call, "references:") {
			lookups++
		}
	}
	if lookups > toollimits.MaxSearchStructuralLookups {
		t.Fatalf("structural lookups = %d, want at most %d: %v", lookups, toollimits.MaxSearchStructuralLookups, counting.paths)
	}
}

// A file whose matched content only contains the query as a substring of a
// longer identifier ("Runner" for "Run") has nothing to resolve; it must not
// charge the lookup budget that the genuine declaration needs.
func TestExecuteSearchIgnoresSubstringOnlyMatchesForLookups(t *testing.T) {
	results := make([]retrieval.SearchResult, 0, toollimits.MaxSearchStructuralLookups+2)
	for i := range toollimits.MaxSearchStructuralLookups + 1 {
		results = append(results, retrieval.SearchResult{CodeLocation: retrieval.CodeLocation{
			FilePath: fmt.Sprintf("pkg/noise-%02d.go", i),
			Content:  "var SharedRunner = 1",
		}})
	}
	results = append(results, retrieval.SearchResult{
		CodeLocation: testCallNodeLocation("pkg/decl.go", 3, 3, "var Shared = 1"),
	})
	counting := &countingRetrieval{literalResults: results, hasCustomResults: true}
	engine := NewEngine(stubSource{}, &capturingLLM{}, counting, config.Profile{Model: "test"})
	toolResults := engine.executeToolCalls(context.Background(), "", []llm.ToolCall{
		{ID: "c1", Name: "search", Arguments: `{"query":"Shared"}`},
	}, freshToolRoundState())

	payload := decodeToolPayload(t, toolResults[0].Content)
	if target, _ := payload["target"].(map[string]any); target["name"] != "Shared" {
		t.Fatalf("noise matches suppressed the genuine declaration's upgrade: %#v", payload)
	}
	for _, call := range counting.paths {
		if strings.HasPrefix(call, "references:") && strings.Contains(call, "noise") {
			t.Fatalf("substring-only match charged a lookup: %v", counting.paths)
		}
	}
}

func TestExecuteSearchUsesBatchReferenceResolution(t *testing.T) {
	literalResults := make([]retrieval.SearchResult, 3)
	for i := range literalResults {
		literalResults[i] = retrieval.SearchResult{CodeLocation: retrieval.CodeLocation{
			FilePath:  fmt.Sprintf("pkg/file-%d.go", i),
			LineRange: retrieval.LineRange{Start: 5, End: 5, Count: 1},
			Content:   "var Shared = 1",
		}}
	}
	backend := &batchSearchRetrieval{countingRetrieval: &countingRetrieval{
		literalResults: literalResults, hasCustomResults: true,
	}}
	engine := NewEngine(stubSource{}, &capturingLLM{}, backend, config.Profile{Model: "test"})
	results := engine.executeToolCalls(context.Background(), "", []llm.ToolCall{
		{ID: "c1", Name: "search", Arguments: `{"query":"Shared"}`},
	}, freshToolRoundState())
	if payload := decodeToolPayload(t, results[0].Content); intFromJSON(payload["structural_result_count"]) != 3 {
		t.Fatalf("batched search payload = %#v", payload)
	}
	if backend.batchCalls != 1 || backend.batchSymbols != 3 || backend.individualCalls != 0 {
		t.Fatalf("reference calls: batches=%d symbols=%d individual=%d", backend.batchCalls, backend.batchSymbols, backend.individualCalls)
	}
}

type batchSearchRetrieval struct {
	*countingRetrieval
	batchCalls      int
	batchSymbols    int
	individualCalls int
}

func (r *batchSearchRetrieval) FindReferences(context.Context, string, retrieval.SymbolRef) (*retrieval.ReferenceResult, error) {
	r.individualCalls++
	return nil, errors.New("unexpected individual reference lookup")
}

func (r *batchSearchRetrieval) FindReferencesBatch(_ context.Context, _ string, symbols []retrieval.SymbolRef) []retrieval.ReferenceBatchResult {
	r.batchCalls++
	r.batchSymbols += len(symbols)
	results := make([]retrieval.ReferenceBatchResult, len(symbols))
	for i, symbol := range symbols {
		results[i].Result = &retrieval.ReferenceResult{
			Target: retrieval.ReferenceTarget{
				Name: symbol.Name,
				Kind: "variable",
				Definition: retrieval.CodeLocation{
					FilePath:  symbol.Path,
					LineRange: retrieval.LineRange{Start: 5, End: 5, Count: 1},
					Content:   "var Shared = 1",
				},
			},
			Complete: true,
		}
	}
	return results
}

// TestExecuteSearchReplacesRustFunctionMatches guards the post-search
// optimization for Rust, which is supported by rustBackend.
func TestExecuteSearchReplacesRustFunctionMatches(t *testing.T) {
	repoRoot := t.TempDir()
	writeRepoFile(t, repoRoot, "src/demo.rs", "pub fn Run() -> i32 { 1 }\n")

	counting := &countingRetrieval{}
	engine := NewEngine(stubSource{}, &capturingLLM{}, counting, config.Profile{Model: "test"})
	engine.executeToolCalls(context.Background(), repoRoot, []llm.ToolCall{
		{ID: "c1", Name: "search", Arguments: `{"path":"src/demo.rs","query":"Run()"}`},
	}, freshToolRoundState())

	rewritten := false
	for _, p := range counting.paths {
		if strings.HasPrefix(p, "callers:") && strings.Contains(p, "Run") {
			rewritten = true
		}
	}
	if !rewritten {
		t.Fatalf("expected a .rs function-name search to rewrite to find_callers, recorded paths = %v", counting.paths)
	}
}

// TestExecuteSearchLiteralWhenOptimizationDisabled covers the otherwise-untested
// disabled branch: with the optimization off, even a function-name search on a
// supported language must run literally rather than rewriting to find_callers.
func TestExecuteSearchLiteralWhenOptimizationDisabled(t *testing.T) {
	repoRoot := t.TempDir()
	writeRepoFile(t, repoRoot, "src/demo.go", "package demo\n\nfunc Run() int { return 1 }\n")

	counting := &countingRetrieval{}
	engine := NewEngine(stubSource{}, &capturingLLM{}, counting, config.Profile{Model: "test"})
	engine.SetSearchToolOptimization(false)
	engine.executeToolCalls(context.Background(), repoRoot, []llm.ToolCall{
		{ID: "c1", Name: "search", Arguments: `{"path":"src/demo.go","query":"Run()"}`},
	}, freshToolRoundState())

	sawLiteralSearch := false
	for _, p := range counting.paths {
		if strings.HasPrefix(p, "callers:") {
			t.Fatalf("expected literal search when optimization disabled, but got a find_callers rewrite: %v", counting.paths)
		}
		if strings.HasPrefix(p, "search:") {
			sawLiteralSearch = true
		}
	}
	if !sawLiteralSearch {
		t.Fatalf("expected a literal search path, recorded paths = %v", counting.paths)
	}
}

func TestExecuteSearchFallsBackToLiteralRegexWhenPatternIsInvalid(t *testing.T) {
	tests := []struct {
		name          string
		query         string
		caseSensitive bool
		wantPattern   string
	}{
		{
			name:        "unescaped code brackets",
			query:       "var All = []gate.Definition{}",
			wantPattern: `(?i)var All = \[\]gate\.Definition\{\}`,
		},
		{
			name:          "leading repeat operator",
			query:         "+kubebuilder:rbac:groups=apps,resources=deployments",
			caseSensitive: true,
			wantPattern:   `\+kubebuilder:rbac:groups=apps,resources=deployments`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			retrievalEngine := &countingRetrieval{hasCustomResults: true}
			engine := NewEngine(stubSource{}, &capturingLLM{}, retrievalEngine, config.Profile{Model: "test"})
			engine.SetSearchToolOptimization(false)
			arguments := mustToolResultJSON(map[string]any{
				"query":          tt.query,
				"case_sensitive": tt.caseSensitive,
			})

			results := engine.executeToolCalls(context.Background(), "", []llm.ToolCall{
				{ID: "c1", Name: "search", Arguments: arguments},
			}, freshToolRoundState())

			payload := decodeToolPayload(t, results[0].Content)
			if _, isErr := payload["error"]; isErr {
				t.Fatalf("search returned error: %#v", payload)
			}
			if len(retrievalEngine.paths) != 2 {
				t.Fatalf("retrieval paths = %#v, want literal and regex searches", retrievalEngine.paths)
			}
			wantRegexPath := fmt.Sprintf("search_regex::%s:5:0", tt.wantPattern)
			if got := retrievalEngine.paths[1]; got != wantRegexPath {
				t.Fatalf("fallback regex path = %q, want %q", got, wantRegexPath)
			}
		})
	}
}

func TestExecuteSearchFindsLineAndBlock(t *testing.T) {
	repoRoot := t.TempDir()
	writeRepoFile(t, repoRoot, "cmd/main.go", "package main\n\nfunc main() {\n\tfmt.Println(\"hi\")\n}\n")

	engine := NewEngine(stubSource{}, &capturingLLM{}, retrieval.NewLocalEngine(), config.Profile{Model: "test"})
	results := engine.executeToolCalls(context.Background(), repoRoot, []llm.ToolCall{
		{ID: "line", Name: "search", Arguments: mustToolResultJSON(map[string]any{
			"path":  "cmd/main.go",
			"query": "\tfmt.Println(\"hi\")",
		})},
		{ID: "block", Name: "search", Arguments: mustToolResultJSON(map[string]any{
			"path":  "cmd/main.go",
			"query": "\nfunc main() {\r\n\tfmt.Println(\"hi\")\r\n}\n",
		})},
	}, freshToolRoundState())

	linePayload := decodeToolPayload(t, results[0].Content)
	assertSearchPayload(t, linePayload, []retrieval.CodeLocation{{LineRange: retrieval.LineRange{Start: 4, End: 4, Count: 1}}})
	// A single-line query defaults to 5 context lines, carried outside the
	// exact code_location.
	lineResult := searchPayloadResult(t, linePayload, 0)
	if _, ok := lineResult["context_before"]; !ok {
		t.Fatalf("single-line result misses context_before: %#v", lineResult)
	}
	if _, ok := lineResult["context_after"]; !ok {
		t.Fatalf("single-line result misses context_after: %#v", lineResult)
	}

	blockPayload := decodeToolPayload(t, results[1].Content)
	assertSearchPayload(t, blockPayload, []retrieval.CodeLocation{{LineRange: retrieval.LineRange{Start: 3, End: 5, Count: 3}}})
	// A multi-line query defaults to 0 context lines.
	blockResult := searchPayloadResult(t, blockPayload, 0)
	if _, ok := blockResult["context_before"]; ok {
		t.Fatalf("multi-line result should not carry context_before by default: %#v", blockResult)
	}
	if _, ok := blockResult["context_after"]; ok {
		t.Fatalf("multi-line result should not carry context_after by default: %#v", blockResult)
	}
}

func TestExecuteSearchReturnsDuplicateBlockMatches(t *testing.T) {
	repoRoot := t.TempDir()
	writeRepoFile(t, repoRoot, "pkg/repeat.go", "x := 1\nkeep()\nx := 1\nkeep()\n")

	engine := NewEngine(stubSource{}, &capturingLLM{}, retrieval.NewLocalEngine(), config.Profile{Model: "test"})
	results := engine.executeToolCalls(context.Background(), repoRoot, []llm.ToolCall{
		{ID: "dupes", Name: "search", Arguments: mustToolResultJSON(map[string]any{
			"path":  "pkg/repeat.go",
			"query": "x := 1\nkeep()",
		})},
	}, freshToolRoundState())

	payload := decodeToolPayload(t, results[0].Content)
	assertSearchPayload(t, payload, []retrieval.CodeLocation{
		{LineRange: retrieval.LineRange{Start: 1, End: 2, Count: 2}},
		{LineRange: retrieval.LineRange{Start: 3, End: 4, Count: 2}},
	})
}

func TestExecuteSearchBlockIgnoresIndentationWhitespace(t *testing.T) {
	repoRoot := t.TempDir()
	writeRepoFile(t, repoRoot, "pkg/block.go", "func outer() {\n\tif cond {\n\t\tdoThing()\n\t}\n}\n")

	engine := NewEngine(stubSource{}, &capturingLLM{}, retrieval.NewLocalEngine(), config.Profile{Model: "test"})
	results := engine.executeToolCalls(context.Background(), repoRoot, []llm.ToolCall{
		// Snippet is unindented and carries trailing spaces; it should still match
		// the indented block in the file. The braces/parens must NOT be treated as
		// a regex for a multi-line query.
		{ID: "block", Name: "search", Arguments: mustToolResultJSON(map[string]any{
			"path":  "pkg/block.go",
			"query": "if cond {  \ndoThing()\n}",
		})},
	}, freshToolRoundState())

	payload := decodeToolPayload(t, results[0].Content)
	assertSearchPayload(t, payload, []retrieval.CodeLocation{
		// Content preserves the file's original indentation, not the trimmed query.
		{FilePath: "pkg/block.go", LineRange: retrieval.LineRange{Start: 2, End: 4, Count: 3}, Content: "\tif cond {\n\t\tdoThing()\n\t}"},
	})
}

func TestExecuteSearchIgnoresWhitespaceOnlyBoundaryLines(t *testing.T) {
	repoRoot := t.TempDir()
	writeRepoFile(t, repoRoot, "pkg/run.go", "func Run() {}\n")

	engine := NewEngine(stubSource{}, &capturingLLM{}, retrieval.NewLocalEngine(), config.Profile{Model: "test"})
	results := engine.executeToolCalls(context.Background(), repoRoot, []llm.ToolCall{
		// Blank boundary lines are trimmed during normalization, leaving a
		// single-line query.
		{ID: "run", Name: "search", Arguments: mustToolResultJSON(map[string]any{
			"path":  "pkg/run.go",
			"query": " \nfunc Run() {}\n ",
		})},
	}, freshToolRoundState())

	payload := decodeToolPayload(t, results[0].Content)
	assertSearchPayload(t, payload, []retrieval.CodeLocation{
		{FilePath: "pkg/run.go", LineRange: retrieval.LineRange{Start: 1, End: 1, Count: 1}, Content: "func Run() {}"},
	})
}

func TestExecuteSearchBlockReturnsZeroMatches(t *testing.T) {
	repoRoot := t.TempDir()
	writeRepoFile(t, repoRoot, "pkg/a.go", "package pkg\n")

	engine := NewEngine(stubSource{}, &capturingLLM{}, retrieval.NewLocalEngine(), config.Profile{Model: "test"})
	results := engine.executeToolCalls(context.Background(), repoRoot, []llm.ToolCall{
		{ID: "missing", Name: "search", Arguments: mustToolResultJSON(map[string]any{
			"path":  "pkg/a.go",
			"query": "func Missing() {\nreturn\n}",
		})},
	}, freshToolRoundState())

	payload := decodeToolPayload(t, results[0].Content)
	assertSearchPayload(t, payload, nil)
}

func TestExecuteSearchRequiresQueryButNotPath(t *testing.T) {
	repoRoot := t.TempDir()
	writeRepoFile(t, repoRoot, "pkg/a.go", "package pkg\n")

	engine := NewEngine(stubSource{}, &capturingLLM{}, retrieval.NewLocalEngine(), config.Profile{Model: "test"})
	results := engine.executeToolCalls(context.Background(), repoRoot, []llm.ToolCall{
		{ID: "missing_query", Name: "search", Arguments: `{"path":"pkg/a.go","query":"\n"}`},
		{ID: "no_path", Name: "search", Arguments: `{"query":"package pkg"}`},
	}, freshToolRoundState())

	queryPayload := decodeToolPayload(t, results[0].Content)
	if got := nestedString(queryPayload, "error", "code"); got != "missing_argument" {
		t.Fatalf("missing query error code = %q, payload = %#v", got, queryPayload)
	}

	// An omitted path is valid and searches the whole repo.
	noPathPayload := decodeToolPayload(t, results[1].Content)
	assertSearchPayload(t, noPathPayload, []retrieval.CodeLocation{
		{FilePath: "pkg/a.go", LineRange: retrieval.LineRange{Start: 1, End: 1, Count: 1}},
	})
}

func TestExecuteSearchBlockSearchesWholeRepoWhenPathOmitted(t *testing.T) {
	repoRoot := t.TempDir()
	writeRepoFile(t, repoRoot, "a/one.go", "package a\n\nfunc Run() {\n\twork()\n}\n")
	writeRepoFile(t, repoRoot, "b/two.go", "package b\n\nfunc Run() {\n\twork()\n}\n")

	engine := NewEngine(stubSource{}, &capturingLLM{}, retrieval.NewLocalEngine(), config.Profile{Model: "test"})
	results := engine.executeToolCalls(context.Background(), repoRoot, []llm.ToolCall{
		{ID: "repo_wide", Name: "search", Arguments: mustToolResultJSON(map[string]any{
			"query": "func Run() {\nwork()\n}",
		})},
	}, freshToolRoundState())

	payload := decodeToolPayload(t, results[0].Content)
	assertSearchPayload(t, payload, []retrieval.CodeLocation{
		{FilePath: "a/one.go", LineRange: retrieval.LineRange{Start: 3, End: 5, Count: 3}},
		{FilePath: "b/two.go", LineRange: retrieval.LineRange{Start: 3, End: 5, Count: 3}},
	})
}

func TestExecuteSearchDedupesNormalizedBlockCalls(t *testing.T) {
	retrievalEngine := &countingRetrieval{}
	engine := NewEngine(stubSource{}, &capturingLLM{}, retrievalEngine, config.Profile{Model: "test"})
	results := engine.executeToolCalls(context.Background(), "", []llm.ToolCall{
		{ID: "call_1", Name: "search", Arguments: `{"path":"extra.go","query":"package extra\nfunc A() {}"}`},
		// Identical after normalization: "./" path prefix, CRLF endings, and
		// surrounding blank lines.
		{ID: "call_2", Name: "search", Arguments: `{"path":"./extra.go","query":"\npackage extra\r\nfunc A() {}\n"}`},
	}, freshToolRoundState())

	if len(retrievalEngine.paths) != 1 {
		t.Fatalf("retrieval calls = %d, want 1 (%v)", len(retrievalEngine.paths), retrievalEngine.paths)
	}
	if _, isErr := decodeToolPayload(t, results[0].Content)["error"]; isErr {
		t.Fatalf("first search errored: %s", results[0].Content)
	}
	secondPayload := decodeToolPayload(t, results[1].Content)
	if got := nestedString(secondPayload, "error", "code"); got != "already_requested" {
		t.Fatalf("duplicate error code = %q, payload = %#v", got, secondPayload)
	}
}

func TestExecuteSearchDedupesRepoRootAlias(t *testing.T) {
	retrievalEngine := &countingRetrieval{}
	engine := NewEngine(stubSource{}, &capturingLLM{}, retrievalEngine, config.Profile{Model: "test"})
	results := engine.executeToolCalls(context.Background(), "", []llm.ToolCall{
		{ID: "call_1", Name: "search", Arguments: `{"query":"package extra\nfunc A() {}"}`},
		{ID: "call_2", Name: "search", Arguments: `{"path":".","query":"package extra\nfunc A() {}"}`},
	}, freshToolRoundState())

	if len(retrievalEngine.paths) != 1 {
		t.Fatalf("retrieval calls = %d, want 1 (%v)", len(retrievalEngine.paths), retrievalEngine.paths)
	}
	if !strings.HasPrefix(retrievalEngine.paths[0], "search::") {
		t.Fatalf("retrieval path = %q, want repo root", retrievalEngine.paths[0])
	}
	if _, isErr := decodeToolPayload(t, results[0].Content)["error"]; isErr {
		t.Fatalf("first search errored: %s", results[0].Content)
	}
	secondPayload := decodeToolPayload(t, results[1].Content)
	if got := nestedString(secondPayload, "error", "code"); got != "already_requested" {
		t.Fatalf("duplicate error code = %q, payload = %#v", got, secondPayload)
	}
}

// TestExecuteSearchContextLinesDefaults pins the per-mode defaulting: an
// omitted context_lines resolves to 5 for single-line queries and 0 for
// multi-line blocks, while explicit values (including 0) are honored as-is.
func TestExecuteSearchContextLinesDefaults(t *testing.T) {
	tests := []struct {
		name      string
		arguments string
		want      int
	}{
		{name: "single-line omitted", arguments: `{"query":"needle"}`, want: 5},
		{name: "single-line explicit zero", arguments: `{"query":"needle","context_lines":0}`, want: 0},
		{name: "single-line explicit", arguments: `{"query":"needle","context_lines":2}`, want: 2},
		{name: "single-line negative", arguments: `{"query":"needle","context_lines":-1}`, want: 5},
		{name: "multi-line omitted", arguments: `{"query":"needle\nthread"}`, want: 0},
		{name: "multi-line explicit", arguments: `{"query":"needle\nthread","context_lines":3}`, want: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			retrievalEngine := &countingRetrieval{}
			engine := NewEngine(stubSource{}, &capturingLLM{}, retrievalEngine, config.Profile{Model: "test"})
			engine.executeToolCalls(context.Background(), "", []llm.ToolCall{
				{ID: "c1", Name: "search", Arguments: tt.arguments},
			}, freshToolRoundState())
			if len(retrievalEngine.paths) == 0 {
				t.Fatal("search did not execute")
			}
			parts := strings.Split(retrievalEngine.paths[0], ":")
			if got := parts[3]; got != fmt.Sprintf("%d", tt.want) {
				t.Fatalf("context_lines = %s, want %d (recorded %q)", got, tt.want, retrievalEngine.paths[0])
			}
		})
	}
}

// assertSearchPayload checks the search tool payload: result_count and each
// result's code_location (line_range always; file_path/content when the
// expectation sets them).
func assertSearchPayload(t *testing.T, payload map[string]any, wantLocations []retrieval.CodeLocation) {
	t.Helper()
	if _, isErr := payload["error"]; isErr {
		t.Fatalf("search returned error: %#v", payload)
	}
	if got := intFromJSON(payload["result_count"]); got != len(wantLocations) {
		t.Fatalf("result_count = %d, want %d; payload = %#v", got, len(wantLocations), payload)
	}
	rawResults, ok := payload["results"].([]any)
	if !ok {
		t.Fatalf("results missing or wrong type: %#v", payload["results"])
	}
	if len(rawResults) != len(wantLocations) {
		t.Fatalf("results length = %d, want %d; payload = %#v", len(rawResults), len(wantLocations), payload)
	}
	for i, wantLoc := range wantLocations {
		result := searchPayloadResult(t, payload, i)
		loc, ok := result["code_location"].(map[string]any)
		if !ok {
			t.Fatalf("result[%d] code_location missing or wrong type: %#v", i, result["code_location"])
		}
		lineRange, ok := loc["line_range"].(map[string]any)
		if !ok {
			t.Fatalf("result[%d] line_range missing or wrong type: %#v", i, loc["line_range"])
		}
		if intFromJSON(lineRange["start"]) != wantLoc.LineRange.Start ||
			intFromJSON(lineRange["end"]) != wantLoc.LineRange.End ||
			intFromJSON(lineRange["count"]) != wantLoc.LineRange.Count {
			t.Fatalf("result[%d] line_range = %#v, want %#v", i, lineRange, wantLoc.LineRange)
		}
		if wantLoc.FilePath != "" && loc["file_path"] != wantLoc.FilePath {
			t.Fatalf("result[%d] file_path = %#v, want %q", i, loc["file_path"], wantLoc.FilePath)
		}
		if wantLoc.Content != "" && loc["content"] != wantLoc.Content {
			t.Fatalf("result[%d] content = %#v, want %q", i, loc["content"], wantLoc.Content)
		}
	}
}

func searchPayloadResult(t *testing.T, payload map[string]any, index int) map[string]any {
	t.Helper()
	rawResults, ok := payload["results"].([]any)
	if !ok || index >= len(rawResults) {
		t.Fatalf("results[%d] missing: %#v", index, payload["results"])
	}
	result, ok := rawResults[index].(map[string]any)
	if !ok {
		t.Fatalf("results[%d] wrong type: %#v", index, rawResults[index])
	}
	return result
}

func nestedString(payload map[string]any, keys ...string) string {
	var current any = payload
	for _, key := range keys {
		m, ok := current.(map[string]any)
		if !ok {
			return ""
		}
		current = m[key]
	}
	value, _ := current.(string)
	return value
}

func intFromJSON(value any) int {
	switch v := value.(type) {
	case float64:
		return int(v)
	case int:
		return v
	default:
		return 0
	}
}

// TestToolCallConcurrencyKey directly exercises the dedup-key generator across
// every tool. Search always receives its literal-search key; structural result
// replacement happens only after execution.
func TestToolCallConcurrencyKey(t *testing.T) {
	repoRoot := t.TempDir()
	writeRepoFile(t, repoRoot, "src/demo.go", "package demo\n\nfunc Run() int { return 1 }\n")
	writeRepoFile(t, repoRoot, "src/demo.py", "def Run():\n    return 1\n")
	writeRepoFile(t, repoRoot, "src/demo.ts", "export function Run() { return 1 }\n")
	writeRepoFile(t, repoRoot, "src/demo.rs", "pub fn Run() -> i32 { 1 }\n")
	writeRepoFile(t, repoRoot, "src/demo.rb", "def Run\n  1\nend\n")
	writeRepoFile(t, repoRoot, "src/Demo.java", "class Demo {}\n")

	engine := NewEngine(stubSource{}, &capturingLLM{}, &countingRetrieval{}, config.Profile{Model: "test"})

	goPath := normalizeToolPath("src/demo.go")
	tests := []struct {
		name   string
		call   llm.ToolCall
		want   string // exact match when unique == false
		unique bool   // when true, only the "unique\x00" prefix is asserted
	}{
		{
			name: "inspect_file",
			call: llm.ToolCall{ID: "a", Name: "inspect_file", Arguments: `{"path":"src/demo.go"}`},
			want: fmt.Sprintf("inspect_file\x00%s", goPath),
		},
		{
			name: "list_files default depth",
			call: llm.ToolCall{ID: "b", Name: "list_files", Arguments: `{"path":"src"}`},
			want: fmt.Sprintf("list_files\x00%s\x00%d", normalizeToolPath("src"), 1),
		},
		{
			name: "list_files explicit depth",
			call: llm.ToolCall{ID: "c", Name: "list_files", Arguments: `{"path":"src","depth":3}`},
			want: fmt.Sprintf("list_files\x00%s\x00%d", normalizeToolPath("src"), 3),
		},
		{
			name: "find_callers default depth",
			call: llm.ToolCall{ID: "d", Name: "find_callers", Arguments: `{"path":"src/demo.go","symbol":"Run"}`},
			want: callHierarchyDedupKey("find_callers", goPath, "Run", toollimits.DefaultCallHierarchyDepth),
		},
		{
			name: "find_callees explicit depth",
			call: llm.ToolCall{ID: "e", Name: "find_callees", Arguments: `{"path":"src/demo.go","symbol":"Run","depth":4}`},
			want: callHierarchyDedupKey("find_callees", goPath, "Run", 4),
		},
		{
			name: "find_references",
			call: llm.ToolCall{ID: "refs", Name: "find_references", Arguments: `{"path":"src/demo.go","symbol":"Run"}`},
			want: referenceDedupKey(goPath, "Run", 0),
		},
		{
			name: "find_references pinned to a declaration line",
			call: llm.ToolCall{ID: "refs-line", Name: "find_references", Arguments: `{"path":"src/demo.go","symbol":"Run","line":3}`},
			want: referenceDedupKey(goPath, "Run", 3),
		},
		{
			name: "search go function name starts as literal search",
			call: llm.ToolCall{ID: "f", Name: "search", Arguments: `{"path":"src/demo.go","query":"Run()"}`},
			want: searchDedupKey("src/demo.go", "Run()", toollimits.DefaultSearchContextLines, 0, false),
		},
		{
			name: "search python function name starts as literal search",
			call: llm.ToolCall{ID: "g", Name: "search", Arguments: `{"path":"src/demo.py","query":"Run()"}`},
			want: searchDedupKey("src/demo.py", "Run()", toollimits.DefaultSearchContextLines, 0, false),
		},
		{
			name: "search typescript function name starts as literal search",
			call: llm.ToolCall{ID: "h", Name: "search", Arguments: `{"path":"src/demo.ts","query":"Run()"}`},
			want: searchDedupKey("src/demo.ts", "Run()", toollimits.DefaultSearchContextLines, 0, false),
		},
		{
			name: "search rust function name starts as literal search",
			call: llm.ToolCall{ID: "i", Name: "search", Arguments: `{"path":"src/demo.rs","query":"Run()"}`},
			want: searchDedupKey("src/demo.rs", "Run()", toollimits.DefaultSearchContextLines, 0, false),
		},
		{
			name: "search ruby function name keys as literal search",
			call: llm.ToolCall{ID: "j", Name: "search", Arguments: `{"path":"src/demo.rb","query":"Run()"}`},
			want: searchDedupKey("src/demo.rb", "Run()", toollimits.DefaultSearchContextLines, 0, false),
		},
		{
			name: "search java function name keys as literal search",
			call: llm.ToolCall{ID: "k", Name: "search", Arguments: `{"path":"src/Demo.java","query":"Run()"}`},
			want: searchDedupKey("src/Demo.java", "Run()", toollimits.DefaultSearchContextLines, 0, false),
		},
		{
			name: "search non-function query keys as literal search",
			call: llm.ToolCall{ID: "l", Name: "search", Arguments: `{"path":"src/demo.go","query":"return x"}`},
			want: searchDedupKey("src/demo.go", "return x", toollimits.DefaultSearchContextLines, 0, false),
		},
		{
			name: "search normalizes path and query for the dedup key",
			call: llm.ToolCall{ID: "m", Name: "search", Arguments: `{"path":"./src/demo.go","query":"  return x ","context_lines":-1}`},
			want: searchDedupKey("src/demo.go", "return x", toollimits.DefaultSearchContextLines, 0, false),
		},
		{
			name:   "search empty query stays unique",
			call:   llm.ToolCall{ID: "n", Name: "search", Arguments: `{"path":"src/demo.go","query":"  "}`},
			unique: true,
		},
		{
			name: "search omitted context_lines defaults per single-line query",
			call: llm.ToolCall{ID: "o", Name: "search", Arguments: `{"path":"src/demo.go","query":"return x"}`},
			want: searchDedupKey("src/demo.go", "return x", toollimits.DefaultSearchContextLines, 0, false),
		},
		{
			name: "search multi-line block keys with zero default context",
			call: llm.ToolCall{ID: "p", Name: "search", Arguments: `{"path":"./src/demo.go","query":"func Run() int { return 1 }\nfunc Two() {}\n"}`},
			want: searchDedupKey(goPath, "func Run() int { return 1 }\nfunc Two() {}", 0, 0, false),
		},
		{
			name: "search repo-root alias keys as empty path",
			call: llm.ToolCall{ID: "q", Name: "search", Arguments: `{"path":".","query":"return x"}`},
			want: searchDedupKey("", "return x", toollimits.DefaultSearchContextLines, 0, false),
		},
	}

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := engine.toolCallConcurrencyKey(tt.call, i)
			if tt.unique {
				if !strings.HasPrefix(got, "unique\x00") {
					t.Fatalf("key = %q, want a unique\\x00 key", got)
				}
				return
			}
			if got != tt.want {
				t.Fatalf("key = %q, want %q", got, tt.want)
			}
		})
	}
}

// truncatingRetrieval returns a truncated full-file read and records slice
// requests, for the truncated-file lockout regression tests.
type truncatingRetrieval struct {
	stubRetrieval
	mu        sync.Mutex
	truncated bool
	fullReads int
	slices    []string
}

func (r *truncatingRetrieval) GetFile(_ context.Context, _ string, path string) (*retrieval.FileContent, error) {
	r.mu.Lock()
	r.fullReads++
	r.mu.Unlock()
	return &retrieval.FileContent{Path: path, Content: "package big", Language: "go", Truncated: r.truncated}, nil
}

func (r *truncatingRetrieval) GetFileSlice(_ context.Context, _ string, path string, start, end int) (*retrieval.FileSlice, error) {
	r.mu.Lock()
	r.slices = append(r.slices, fmt.Sprintf("%s:%d-%d", path, start, end))
	r.mu.Unlock()
	return &retrieval.FileSlice{Path: path, StartLine: start, EndLine: end, Content: "sliced", Language: "go"}, nil
}

// TestExecuteInspectFileTruncatedFullReadAllowsRangedFollowups is the direct
// regression test for the truncated-file lockout: a full-file inspect of an
// over-cap file tells the model to "request specific line ranges for the
// remainder", so subsequent ranged requests on that path must execute instead
// of returning already_requested. Full-file repeats and repeated identical
// ranges still dedupe.
func TestExecuteInspectFileTruncatedFullReadAllowsRangedFollowups(t *testing.T) {
	retrievalEngine := &truncatingRetrieval{truncated: true}
	engine := NewEngine(stubSource{}, &capturingLLM{}, retrievalEngine, config.Profile{Model: "test"})
	state := freshToolRoundState()

	results := engine.executeToolCalls(context.Background(), "", []llm.ToolCall{
		{ID: "full", Name: "inspect_file", Arguments: `{"path":"big.go"}`},
		{ID: "ranged", Name: "inspect_file", Arguments: `{"path":"big.go","line_start":100,"line_end":120}`},
		{ID: "ranged_dup", Name: "inspect_file", Arguments: `{"path":"big.go","line_start":100,"line_end":120}`},
		{ID: "full_dup", Name: "inspect_file", Arguments: `{"path":"big.go"}`},
	}, state)

	fullPayload := decodeToolPayload(t, results[0].Content)
	if fullPayload["truncated"] != true {
		t.Fatalf("full read payload = %#v, want truncated=true", fullPayload)
	}
	rangedPayload := decodeToolPayload(t, results[1].Content)
	if _, isErr := rangedPayload["error"]; isErr {
		t.Fatalf("ranged follow-up after truncated full read = %#v, want content instead of already_requested", rangedPayload)
	}
	if rangedPayload["content"] != "sliced" {
		t.Fatalf("ranged payload = %#v, want sliced content", rangedPayload)
	}
	if got := nestedString(decodeToolPayload(t, results[2].Content), "error", "code"); got != "already_requested" {
		t.Fatalf("repeated identical range error code = %q, want already_requested", got)
	}
	if got := nestedString(decodeToolPayload(t, results[3].Content), "error", "code"); got != "already_requested" {
		t.Fatalf("repeated full read error code = %q, want already_requested", got)
	}
	if retrievalEngine.fullReads != 1 {
		t.Fatalf("full reads = %d, want 1", retrievalEngine.fullReads)
	}
	// Ranged dedup intentionally fetches before checking coverage (the returned
	// range may be clamped), so both ranged requests hit retrieval even though
	// the second reports already_requested.
	if len(retrievalEngine.slices) != 2 {
		t.Fatalf("slice reads = %#v, want two fetches with the second deduped after clamping", retrievalEngine.slices)
	}
}

// TestExecuteInspectFileCompleteFullReadStillDedupesRangedFollowups pins the
// unchanged half of the behavior: after a complete (untruncated) full-file
// read, ranged follow-ups remain duplicates because the whole file is already
// in context.
func TestExecuteInspectFileCompleteFullReadStillDedupesRangedFollowups(t *testing.T) {
	retrievalEngine := &truncatingRetrieval{truncated: false}
	engine := NewEngine(stubSource{}, &capturingLLM{}, retrievalEngine, config.Profile{Model: "test"})
	state := freshToolRoundState()

	results := engine.executeToolCalls(context.Background(), "", []llm.ToolCall{
		{ID: "full", Name: "inspect_file", Arguments: `{"path":"small.go"}`},
		{ID: "ranged", Name: "inspect_file", Arguments: `{"path":"small.go","line_start":1,"line_end":2}`},
	}, state)

	if _, isErr := decodeToolPayload(t, results[0].Content)["error"]; isErr {
		t.Fatalf("full read errored: %s", results[0].Content)
	}
	if got := nestedString(decodeToolPayload(t, results[1].Content), "error", "code"); got != "already_requested" {
		t.Fatalf("ranged follow-up error code = %q, want already_requested after complete read", got)
	}
	if len(retrievalEngine.slices) != 0 {
		t.Fatalf("slice reads = %#v, want none", retrievalEngine.slices)
	}
}

// TestExecuteSearchDedupesIdenticalCalls covers the search dedup gap: identical
// repeated searches must execute once and return the standard already_requested
// payload afterwards, consistent with inspect_file/find_lines/list_files.
func TestExecuteSearchDedupesIdenticalCalls(t *testing.T) {
	retrievalEngine := &countingRetrieval{}
	engine := NewEngine(stubSource{}, &capturingLLM{}, retrievalEngine, config.Profile{Model: "test"})
	state := freshToolRoundState()

	results := engine.executeToolCalls(context.Background(), "", []llm.ToolCall{
		{ID: "s1", Name: "search", Arguments: `{"path":"pkg","query":"needle"}`},
		// Identical after normalization: leading "./" and query whitespace.
		{ID: "s2", Name: "search", Arguments: `{"path":"./pkg","query":" needle "}`},
		{ID: "s3", Name: "search", Arguments: `{"path":"pkg","query":"other"}`},
	}, state)

	firstPayload := decodeToolPayload(t, results[0].Content)
	if _, isErr := firstPayload["error"]; isErr {
		t.Fatalf("first search errored: %#v", firstPayload)
	}
	if got := nestedString(decodeToolPayload(t, results[1].Content), "error", "code"); got != "already_requested" {
		t.Fatalf("duplicate search error code = %q, want already_requested", got)
	}
	thirdPayload := decodeToolPayload(t, results[2].Content)
	if _, isErr := thirdPayload["error"]; isErr {
		t.Fatalf("distinct search errored: %#v", thirdPayload)
	}

	searches := 0
	for _, p := range retrievalEngine.paths {
		if strings.HasPrefix(p, "search:") {
			searches++
		}
	}
	if searches != 2 {
		t.Fatalf("search executions = %d (%v), want 2 (needle once, other once)", searches, retrievalEngine.paths)
	}
}

// TestExecuteSearchDedupesAcrossRounds mirrors the duplicate-call cascade seen
// in real runs: the same search repeated in a later round of the same agent
// loop must hit the shared seen-state.
func TestExecuteSearchDedupesAcrossRounds(t *testing.T) {
	retrievalEngine := &countingRetrieval{}
	engine := NewEngine(stubSource{}, &capturingLLM{}, retrievalEngine, config.Profile{Model: "test"})
	state := freshToolRoundState()

	first := engine.executeToolCalls(context.Background(), "", []llm.ToolCall{
		{ID: "r1", Name: "search", Arguments: `{"path":"pkg","query":"needle","context_lines":3,"max_results":10}`},
	}, state)
	second := engine.executeToolCalls(context.Background(), "", []llm.ToolCall{
		{ID: "r2", Name: "search", Arguments: `{"path":"pkg","query":"needle","context_lines":3,"max_results":10}`},
		// Different max_results is a different invocation and must run.
		{ID: "r3", Name: "search", Arguments: `{"path":"pkg","query":"needle","context_lines":3,"max_results":20}`},
	}, state)

	if _, isErr := decodeToolPayload(t, first[0].Content)["error"]; isErr {
		t.Fatalf("first search errored: %s", first[0].Content)
	}
	if got := nestedString(decodeToolPayload(t, second[0].Content), "error", "code"); got != "already_requested" {
		t.Fatalf("cross-round duplicate error code = %q, want already_requested", got)
	}
	if _, isErr := decodeToolPayload(t, second[1].Content)["error"]; isErr {
		t.Fatalf("search with different params errored: %s", second[1].Content)
	}
}

// TestPostSearchCallHierarchyDedupesDirectLookup verifies that search keeps its
// own concurrency key while its post-search structural replacement still uses
// the regular find_callers seen-key.
func TestPostSearchCallHierarchyDedupesDirectLookup(t *testing.T) {
	repoRoot := t.TempDir()
	writeRepoFile(t, repoRoot, "pkg/demo.go", "package demo\n\nfunc Run() int { return 1 }\n")
	engine := NewEngine(stubSource{}, &capturingLLM{}, &countingRetrieval{}, config.Profile{Model: "test"})

	searchCall := llm.ToolCall{ID: "s1", Name: "search", Arguments: `{"path":"pkg","query":"Run()"}`}
	directCall := llm.ToolCall{ID: "d1", Name: "find_callers", Arguments: `{"path":"pkg/a.go/root.go","symbol":"Run"}`}

	searchKey := engine.toolCallConcurrencyKey(searchCall, 0)
	directKey := engine.toolCallConcurrencyKey(directCall, 1)
	if searchKey == directKey {
		t.Fatalf("search key = direct structural key %q; search must run before classification", searchKey)
	}

	state := freshToolRoundState()
	first := engine.executeToolCall(context.Background(), repoRoot, searchCall, state)
	if strings.Contains(first, "already_requested") {
		t.Fatalf("first optimized search unexpectedly deduped: %s", first)
	}
	second := engine.executeToolCall(context.Background(), repoRoot, directCall, state)
	if !strings.Contains(second, "already_requested") {
		t.Fatalf("direct find_callers after rewritten search executed twice: %s", second)
	}
}

// truncatedSearchRetrieval reports files clipped at the retrieval read cap so
// the truncated_files passthrough can be asserted at the tool-result boundary.
type truncatedSearchRetrieval struct {
	stubRetrieval
	literalTruncated []string
	regexTruncated   []string
}

func (r truncatedSearchRetrieval) Search(_ context.Context, _ string, path, query string, contextLines, maxResults int, caseSensitive bool) (*retrieval.SearchResults, error) {
	return &retrieval.SearchResults{
		Path:           path,
		Query:          query,
		ContextLines:   contextLines,
		MaxResults:     maxResults,
		CaseSensitive:  caseSensitive,
		ResultCount:    0,
		Results:        []retrieval.SearchResult{},
		TruncatedFiles: r.literalTruncated,
	}, nil
}

func (r truncatedSearchRetrieval) SearchRegex(_ context.Context, _ string, path string, pattern *regexp.Regexp, contextLines, maxResults int) (*retrieval.SearchResults, error) {
	return &retrieval.SearchResults{
		Path:           path,
		Query:          pattern.String(),
		ContextLines:   contextLines,
		MaxResults:     maxResults,
		ResultCount:    0,
		Results:        []retrieval.SearchResult{},
		TruncatedFiles: r.regexTruncated,
	}, nil
}

// TestExecuteSearchReportsTruncatedFiles asserts the retrieval layer's
// truncated-file list reaches the model in the hand-built search tool result,
// merged across the literal and regex passes and omitted when empty.
func TestExecuteSearchReportsTruncatedFiles(t *testing.T) {
	repoRoot := t.TempDir()

	engine := NewEngine(stubSource{}, &capturingLLM{}, truncatedSearchRetrieval{
		literalTruncated: []string{"big.txt"},
		regexTruncated:   []string{"other.txt", "big.txt"},
	}, config.Profile{Model: "test"})
	// The regex metachar in the query triggers both the literal and regex pass,
	// so the payload must carry the deduplicated union of both lists.
	results := engine.executeToolCalls(context.Background(), repoRoot, []llm.ToolCall{
		{ID: "c1", Name: "search", Arguments: `{"path":"src","query":"needle.*"}`},
	}, freshToolRoundState())
	payload := decodeToolPayload(t, results[0].Content)
	raw, ok := payload["truncated_files"].([]any)
	if !ok {
		t.Fatalf("truncated_files missing from search payload: %#v", payload)
	}
	got := make([]string, 0, len(raw))
	for _, v := range raw {
		got = append(got, v.(string))
	}
	if want := []string{"big.txt", "other.txt"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("truncated_files = %#v, want %#v", got, want)
	}

	// No clipped files: the field is omitted entirely, matching the
	// retrieval-side omitempty JSON shape.
	engine = NewEngine(stubSource{}, &capturingLLM{}, truncatedSearchRetrieval{}, config.Profile{Model: "test"})
	results = engine.executeToolCalls(context.Background(), repoRoot, []llm.ToolCall{
		{ID: "c2", Name: "search", Arguments: `{"path":"src","query":"plain needle"}`},
	}, freshToolRoundState())
	payload = decodeToolPayload(t, results[0].Content)
	if _, present := payload["truncated_files"]; present {
		t.Fatalf("truncated_files should be omitted when empty: %#v", payload)
	}
}

// stubHistory records the options the history tools resolve and returns canned
// results, so the tool layer can be tested without running git.
type stubHistory struct {
	mu         sync.Mutex
	logOpts    []git.LogOptions
	showOpts   []git.ShowOptions
	logResult  *git.LogResult
	showResult *git.ShowResult
	err        error
}

func (h *stubHistory) Log(_ context.Context, _ string, opts git.LogOptions) (*git.LogResult, error) {
	h.mu.Lock()
	h.logOpts = append(h.logOpts, opts)
	h.mu.Unlock()
	if h.err != nil {
		return nil, h.err
	}
	if h.logResult != nil {
		return h.logResult, nil
	}
	return &git.LogResult{Range: "HEAD"}, nil
}

func (h *stubHistory) Show(_ context.Context, _ string, opts git.ShowOptions) (*git.ShowResult, error) {
	h.mu.Lock()
	h.showOpts = append(h.showOpts, opts)
	h.mu.Unlock()
	if h.err != nil {
		return nil, h.err
	}
	if h.showResult != nil {
		return h.showResult, nil
	}
	return &git.ShowResult{Range: opts.Commit, DiffFormat: string(opts.Format)}, nil
}

func newHistoryEngine(t *testing.T, history git.History, profile config.Profile) *Engine {
	t.Helper()
	engine := NewEngine(stubSource{}, &capturingLLM{}, stubRetrieval{}, profile)
	engine.SetHistory(history)
	return engine
}

func TestExecuteGitLogPassesFiltersAndReturnsCommits(t *testing.T) {
	history := &stubHistory{logResult: &git.LogResult{
		Range:       "HEAD",
		CommitCount: 2,
		Commits: []git.CommitEntry{
			{SHA: "aaa111", Subject: "fix(a): one", Files: []git.CommitFile{{Path: "a.go"}, {Path: "b.go"}}},
			{SHA: "bbb222", Subject: "fix(b): two", Files: []git.CommitFile{{Path: "b.go"}}},
		},
	}}
	engine := newHistoryEngine(t, history, config.Profile{Model: "test"})

	results := engine.executeToolCalls(context.Background(), t.TempDir(), []llm.ToolCall{{
		ID:   "c1",
		Name: "git_log",
		Arguments: `{"commit":" HEAD ","since":"2026-01-01","author":"Ada","paths":"internal/serve, ./cmd",` +
			`"message":"fix(","message_regex":true,"case_sensitive":true,"limit":5}`,
	}}, freshToolRoundState())

	if len(history.logOpts) != 1 {
		t.Fatalf("log calls = %d", len(history.logOpts))
	}
	opts := history.logOpts[0]
	want := git.LogOptions{
		Commit: "HEAD", Since: "2026-01-01", Author: "Ada", Message: "fix(",
		MessageRegex: true, CaseSensitive: true, Limit: 5,
		Paths: []string{"internal/serve", "cmd"},
	}
	if !reflect.DeepEqual(opts, want) {
		t.Fatalf("log options = %#v, want %#v", opts, want)
	}
	payload := decodeToolPayload(t, results[0].Content)
	commits, ok := payload["commits"].([]any)
	if !ok || len(commits) != 2 {
		t.Fatalf("commits missing from payload: %#v", payload)
	}
	// The progress/telemetry summary reads commit-shaped payloads.
	summary := parseToolResultSummary(results[0].Content)
	if !summary.HasResultCount || summary.ResultCount != 2 || summary.Files != 2 {
		t.Fatalf("summary = %+v, want 2 commits across 2 distinct files", summary)
	}
}

func TestExecuteGitLogDeduplicatesIdenticalCalls(t *testing.T) {
	history := &stubHistory{}
	engine := newHistoryEngine(t, history, config.Profile{Model: "test"})

	results := engine.executeToolCalls(context.Background(), t.TempDir(), []llm.ToolCall{
		{ID: "c1", Name: "git_log", Arguments: `{"commit":"HEAD","limit":3}`},
		{ID: "c2", Name: "git_log", Arguments: `{"commit":"HEAD","limit":3}`},
	}, freshToolRoundState())

	if len(history.logOpts) != 1 {
		t.Fatalf("log calls = %d, want 1 (duplicate collapsed)", len(history.logOpts))
	}
	duplicate := decodeToolPayload(t, results[1].Content)
	errPayload, ok := duplicate["error"].(map[string]any)
	if !ok || errPayload["code"] != "already_requested" {
		t.Fatalf("duplicate payload = %#v", duplicate)
	}
	if got := countDuplicateToolCalls(results); got != 1 {
		t.Fatalf("duplicate tool calls counted = %d, want 1", got)
	}
}

func TestExecuteGitShowUsesConfiguredDiffFormat(t *testing.T) {
	history := &stubHistory{}
	engine := newHistoryEngine(t, history, config.Profile{Model: "test", DiffFormat: model.DiffFormatGitJson})

	results := engine.executeToolCalls(context.Background(), t.TempDir(), []llm.ToolCall{{
		ID: "c1", Name: "git_show", Arguments: `{"commit":"dc80d0c","to":"a44f11c","paths":"internal/serve","max_commits":4}`,
	}}, freshToolRoundState())

	if len(history.showOpts) != 1 {
		t.Fatalf("show calls = %d", len(history.showOpts))
	}
	opts := history.showOpts[0]
	want := git.ShowOptions{Commit: "dc80d0c", To: "a44f11c", Paths: []string{"internal/serve"}, MaxCommits: 4, Format: model.DiffFormatGitJson}
	if !reflect.DeepEqual(opts, want) {
		t.Fatalf("show options = %#v, want %#v", opts, want)
	}
	payload := decodeToolPayload(t, results[0].Content)
	if payload["diff_format"] != "git-json" {
		t.Fatalf("diff_format = %#v", payload["diff_format"])
	}

	// An unset profile format falls back to the default git shape.
	history = &stubHistory{}
	engine = newHistoryEngine(t, history, config.Profile{Model: "test"})
	engine.executeToolCalls(context.Background(), t.TempDir(), []llm.ToolCall{{
		ID: "c2", Name: "git_show", Arguments: `{"commit":"dc80d0c"}`,
	}}, freshToolRoundState())
	if history.showOpts[0].Format != model.DiffFormatGit {
		t.Fatalf("default diff format = %q", history.showOpts[0].Format)
	}
}

func TestExecuteGitShowRequiresCommit(t *testing.T) {
	history := &stubHistory{}
	engine := newHistoryEngine(t, history, config.Profile{Model: "test"})

	results := engine.executeToolCalls(context.Background(), t.TempDir(), []llm.ToolCall{
		{ID: "c1", Name: "git_show", Arguments: `{"paths":"internal"}`},
	}, freshToolRoundState())

	payload := decodeToolPayload(t, results[0].Content)
	errPayload, ok := payload["error"].(map[string]any)
	if !ok || errPayload["code"] != "missing_argument" {
		t.Fatalf("payload = %#v", payload)
	}
	message, _ := errPayload["message"].(string)
	if !strings.Contains(message, `"commit"`) {
		t.Fatalf("missing-argument message should name the schema: %q", message)
	}
	if len(history.showOpts) != 0 {
		t.Fatalf("show should not run without a commit: %#v", history.showOpts)
	}
}

func TestExecuteHistoryToolsReportProviderErrors(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{name: "not a repository", err: fmt.Errorf("%w: no .git", git.ErrNotAGitRepo), want: "history_unavailable"},
		{name: "git failed", err: errors.New("git: log: exit status 128"), want: "history_failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			engine := newHistoryEngine(t, &stubHistory{err: tt.err}, config.Profile{Model: "test"})
			results := engine.executeToolCalls(context.Background(), t.TempDir(), []llm.ToolCall{
				{ID: "c1", Name: "git_log", Arguments: `{}`},
				{ID: "c2", Name: "git_show", Arguments: `{"commit":"aaa"}`},
			}, freshToolRoundState())
			for i, result := range results {
				payload := decodeToolPayload(t, result.Content)
				errPayload, ok := payload["error"].(map[string]any)
				if !ok || errPayload["code"] != tt.want {
					t.Fatalf("result[%d] payload = %#v, want code %q", i, payload, tt.want)
				}
			}
		})
	}
}

func TestExecuteHistoryToolsWithoutProvider(t *testing.T) {
	engine := NewEngine(stubSource{}, &capturingLLM{}, stubRetrieval{}, config.Profile{Model: "test"})
	engine.SetHistory(nil)

	results := engine.executeToolCalls(context.Background(), t.TempDir(), []llm.ToolCall{
		{ID: "c1", Name: "git_log", Arguments: `{}`},
	}, freshToolRoundState())
	payload := decodeToolPayload(t, results[0].Content)
	errPayload, _ := payload["error"].(map[string]any)
	if errPayload["code"] != "history_unavailable" {
		t.Fatalf("payload = %#v", payload)
	}
}

func TestHistoryToolCallDisplayRendersFilters(t *testing.T) {
	got := toolCallDisplay(llm.ToolCall{Name: "git_log", Arguments: `{"author":"Ada","paths":"internal","limit":5}`})
	want := `git_log(commit="HEAD", author="Ada", paths="internal", limit=5)`
	if got != want {
		t.Fatalf("display = %q, want %q", got, want)
	}
	got = toolCallDisplay(llm.ToolCall{Name: "git_show", Arguments: `{"commit":"aaa111","max_commits":2}`})
	want = `git_show(commit="aaa111", max_commits=2)`
	if got != want {
		t.Fatalf("display = %q, want %q", got, want)
	}
}

func TestSupplementalContextLabelsHistoryResultsByRange(t *testing.T) {
	history := &stubHistory{showResult: &git.ShowResult{Range: "aaa111..bbb222", DiffFormat: "git"}}
	engine := newHistoryEngine(t, history, config.Profile{Model: "test"})

	results := engine.executeToolCalls(context.Background(), t.TempDir(), []llm.ToolCall{
		{ID: "c1", Name: "git_show", Arguments: `{"commit":"aaa111..bbb222"}`},
	}, freshToolRoundState())
	supplemental := supplementalFromContextAgent(results)
	if len(supplemental) != 1 {
		t.Fatalf("supplemental files = %#v", supplemental)
	}
	if supplemental[0].Path != "git/aaa111..bbb222" {
		t.Fatalf("supplemental path = %q", supplemental[0].Path)
	}
}

// A MixedSearchResult with neither structural part encodes its primary as
// "null", which decodes to a nil map. Writing the literal matches into it used
// to panic.
func TestMixedSearchResultMarshalsWithoutStructuralPart(t *testing.T) {
	encoded, err := json.Marshal(MixedSearchResult{
		LiteralResults: []retrieval.SearchResult{{CodeLocation: retrieval.CodeLocation{FilePath: "a.go"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	if err := json.Unmarshal(encoded, &payload); err != nil {
		t.Fatal(err)
	}
	if intFromJSON(payload["literal_result_count"]) != 1 {
		t.Fatalf("payload = %s", encoded)
	}
}

// A search result the context limiter reduces to a bare truncation marker tells
// the model to rerun with narrower arguments. The reservations that search took
// have to come back, or every spelling of find_references for the symbol it
// analyzed answers already_requested for the rest of the loop.
func TestEmptiedSearchResultReleasesReferenceReservations(t *testing.T) {
	backend := &countingRetrieval{hasCustomResults: true, literalResults: []retrieval.SearchResult{
		{CodeLocation: testCallNodeLocation("pkg/decl.go", 3, 3, "var Shared = 1")},
	}}
	engine := NewEngine(stubSource{}, &capturingLLM{}, backend, config.Profile{Model: "test"})
	state := freshToolRoundState()
	toolCalls := []llm.ToolCall{{ID: "c1", Name: "search", Arguments: `{"query":"Shared"}`}}
	raw := engine.executeToolCalls(context.Background(), "", toolCalls, state)

	limited := []llm.Message{{Role: "tool", ToolCallID: "c1", Content: limitToolResultJSON(raw[0].Content, 1)}}
	if !toolResultLostPayload(limited[0].Content) {
		t.Fatalf("limiting left a usable payload, nothing to release: %s", limited[0].Content)
	}
	releaseEmptiedToolResults(toolCalls, raw, limited, state)

	for _, arguments := range []string{`{"symbol":"Shared"}`, `{"symbol":"Shared","path":"pkg/decl.go"}`} {
		followup := decodeToolPayload(t, engine.executeToolCall(context.Background(), "", llm.ToolCall{
			ID: "c2", Name: "find_references", Arguments: arguments,
		}, state))
		if followup["status"] == "error" {
			t.Fatalf("find_references %s stayed reserved after its result was emptied: %#v", arguments, followup)
		}
	}
}

// A result that merely lost items still answers the call that produced it, so
// its keys stay taken.
func TestShortenedToolResultKeepsItsReservations(t *testing.T) {
	if toolResultLostPayload(`{"truncated":true,"truncated_note":"x","target":{}}`) {
		t.Fatal("a payload that kept its structure was treated as emptied")
	}
	if toolResultLostPayload(`{"target":{},"functions":[]}`) {
		t.Fatal("an untruncated payload was treated as emptied")
	}
	if !toolResultLostPayload(`{"truncated":true,"truncated_note":"x"}`) {
		t.Fatal("the bare marker was not recognized")
	}
}

// The unsupported-language fallback answers with literal matches and no `root`,
// and it decodes into an empty retrieval.CallHierarchy without error.
func TestDecodeCallHierarchyResultRejectsSearchFallback(t *testing.T) {
	fallback := mustToolResultJSON(map[string]any{
		"symbol": "run", "path": "src/app.rb", "mode": "callers", "fallback": "search",
		"result_count": 1, "results": []any{},
	})
	if hierarchy := decodeCallHierarchyResult(fallback); hierarchy != nil {
		t.Fatalf("search fallback accepted as a call hierarchy: %#v", hierarchy)
	}
	real := mustToolResultJSON(&CallHierarchyResult{
		Symbol: "Run", Path: "run.go",
		CallHierarchy: &retrieval.CallHierarchy{Root: retrieval.CallNode{Name: "Run"}, Mode: "callers", Depth: 2},
	})
	hierarchy := decodeCallHierarchyResult(real)
	if hierarchy == nil || hierarchy.Root.Name != "Run" || hierarchy.Symbol != "Run" || hierarchy.Depth != 2 {
		t.Fatalf("hierarchy payload = %#v", hierarchy)
	}
}

// The search upgraded a function query to a caller hierarchy, so the pathless
// follow-up — the call an unprompted find_callers makes — names the same
// hierarchy and must answer already_requested rather than recomputing it.
// (This restores the guarantee of the retired
// TestCallHierarchyDedupKeyAlignsWithSearchRewrite for the resolving upgrade.)
func TestSearchHierarchyReservationCoversPathlessFollowup(t *testing.T) {
	backend := &countingRetrieval{hasCustomResults: true, literalResults: []retrieval.SearchResult{
		{CodeLocation: testCallNodeLocation("pkg/run.go", 3, 3, "func Run() {}")},
	}}
	engine := NewEngine(stubSource{}, &capturingLLM{}, backend, config.Profile{Model: "test"})
	state := freshToolRoundState()
	engine.executeToolCalls(context.Background(), "", []llm.ToolCall{
		{ID: "c1", Name: "search", Arguments: `{"query":"Run"}`},
	}, state)

	followup := engine.executeToolCall(context.Background(), "", llm.ToolCall{
		ID: "c2", Name: "find_callers", Arguments: `{"symbol":"Run"}`,
	}, state)
	if got := nestedString(decodeToolPayload(t, followup), "error", "code"); got != "already_requested" {
		t.Fatalf("pathless find_callers after rewrite = %q, want already_requested", got)
	}
}

// A path-scoped search proves nothing about rival declarations outside its
// scope, so it must not reserve the pathless find_references key.
func TestScopedSearchLeavesPathlessReferenceKeyOpen(t *testing.T) {
	backend := &countingRetrieval{hasCustomResults: true, literalResults: []retrieval.SearchResult{
		{CodeLocation: testCallNodeLocation("pkg/decl.go", 3, 3, "var Shared = 1")},
	}}
	engine := NewEngine(stubSource{}, &capturingLLM{}, backend, config.Profile{Model: "test"})
	state := freshToolRoundState()
	engine.executeToolCalls(context.Background(), "", []llm.ToolCall{
		{ID: "c1", Name: "search", Arguments: `{"query":"Shared","path":"pkg"}`},
	}, state)

	followup := engine.executeToolCall(context.Background(), "", llm.ToolCall{
		ID: "c2", Name: "find_references", Arguments: `{"symbol":"Shared"}`,
	}, state)
	if payload := decodeToolPayload(t, followup); payload["status"] == "error" {
		t.Fatalf("path-scoped search reserved the pathless key: %#v", payload)
	}
}

// goSkippingRetrieval declines the Go type-check for .go lookups, the shape of
// an opportunistic resolution on a repository too large to load eagerly.
type goSkippingRetrieval struct {
	*countingRetrieval
}

func (r *goSkippingRetrieval) FindReferences(ctx context.Context, repoRoot string, symbol retrieval.SymbolRef) (*retrieval.ReferenceResult, error) {
	if strings.HasSuffix(symbol.Path, ".go") {
		return nil, &retrieval.GoAnalysisSkippedError{Name: symbol.Name}
	}
	return r.countingRetrieval.FindReferences(ctx, repoRoot, symbol)
}

// When resolution skipped the Go backend, a rival Go declaration may exist
// that no lookup saw, so the search must not claim the pathless key.
func TestSearchReservationLeavesPathlessOpenWhenGoAnalysisSkipped(t *testing.T) {
	backend := &goSkippingRetrieval{countingRetrieval: &countingRetrieval{hasCustomResults: true, literalResults: []retrieval.SearchResult{
		{CodeLocation: testCallNodeLocation("pkg/decl.py", 3, 3, "Shared = 1")},
		{CodeLocation: testCallNodeLocation("pkg/other.go", 5, 5, "var Shared = 1")},
	}}}
	engine := NewEngine(stubSource{}, &capturingLLM{}, backend, config.Profile{Model: "test"})
	state := freshToolRoundState()
	engine.executeToolCalls(context.Background(), "", []llm.ToolCall{
		{ID: "c1", Name: "search", Arguments: `{"query":"Shared"}`},
	}, state)

	followup := engine.executeToolCall(context.Background(), "", llm.ToolCall{
		ID: "c2", Name: "find_references", Arguments: `{"symbol":"Shared"}`,
	}, state)
	if payload := decodeToolPayload(t, followup); payload["status"] == "error" {
		t.Fatalf("skipped Go analysis did not keep the pathless key open: %#v", payload)
	}
}

// fallbackCapRetrieval fails every reference lookup and records the result cap
// of the literal searches the engine then runs on its own behalf.
type fallbackCapRetrieval struct {
	*countingRetrieval
	searchMaxResults []int
}

func (r *fallbackCapRetrieval) FindReferences(context.Context, string, retrieval.SymbolRef) (*retrieval.ReferenceResult, error) {
	return nil, &retrieval.SymbolNotFoundError{Name: "Missing"}
}

func (r *fallbackCapRetrieval) Search(ctx context.Context, repoRoot, path, query string, contextLines, maxResults int, caseSensitive bool) (*retrieval.SearchResults, error) {
	r.mu.Lock()
	r.searchMaxResults = append(r.searchMaxResults, maxResults)
	r.mu.Unlock()
	return r.countingRetrieval.Search(ctx, repoRoot, path, query, contextLines, maxResults, caseSensitive)
}

// The not-found fallback search is engine-synthesized, so it must bound its
// own result count: a common identifier would otherwise stream every match in
// the repository into one tool result.
func TestFindReferencesFallbackSearchIsBounded(t *testing.T) {
	backend := &fallbackCapRetrieval{countingRetrieval: &countingRetrieval{}}
	engine := NewEngine(stubSource{}, &capturingLLM{}, backend, config.Profile{Model: "test"})
	engine.executeToolCall(context.Background(), "", llm.ToolCall{
		ID: "r1", Name: "find_references", Arguments: `{"symbol":"Missing"}`,
	}, freshToolRoundState())

	if len(backend.searchMaxResults) == 0 || backend.searchMaxResults[0] != toollimits.MaxFallbackSearchResults {
		t.Fatalf("fallback search max_results = %v, want %d", backend.searchMaxResults, toollimits.MaxFallbackSearchResults)
	}
}
