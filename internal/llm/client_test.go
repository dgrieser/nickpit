package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/mittwald/cli-kit/ai/retryafter"

	openai "github.com/mittwald/cli-kit/ai/openai"

	"github.com/dgrieser/nickpit/internal/logging"
	"github.com/dgrieser/nickpit/internal/model"
)

func TestRequestPayloadForLogPreservesRequestFieldOrder(t *testing.T) {
	payload := openai.ChatCompletionRequest{
		Model: "model",
		Messages: []openai.ChatCompletionMessage{
			{Role: "system", Content: "system"},
		},
		Tools: []openai.Tool{
			{
				Type: openai.ToolTypeFunction,
				Function: &openai.FunctionDefinition{
					Name: "inspect_file",
				},
			},
		},
		StreamOptions:     &openai.StreamOptions{IncludeUsage: true},
		ParallelToolCalls: true,
		ReasoningEffort:   "high",
	}

	logPayload, err := requestPayloadForLog(payload, map[string]any{"top_k": 20})
	if err != nil {
		t.Fatalf("requestPayloadForLog returned error: %v", err)
	}

	assertContainsInOrder(t, string(logPayload), []string{
		`"model":`,
		`"messages":`,
		`"tools":`,
		`"stream_options":`,
		`"parallel_tool_calls":`,
		`"reasoning_effort":`,
		`"top_k":`,
	})
}

func TestClientReview(t *testing.T) {
	var payload map[string]any
	var path string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-1",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{
				{
					"index": 0,
					"delta": map[string]any{
						"content": `{"findings":[{"id":"11111111-1111-4111-8111-111111111111","title":"[P2] Flag issue","body":"Something is wrong","confidence_score":0.9,"priority":2,"code_location":{"file_path":"main.go","line_range":{"start":10,"end":10}}}],"overall_correctness":"patch is incorrect",`,
					},
				},
			},
		})
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-2",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{
				{
					"index": 0,
					"delta": map[string]any{
						"content": `"overall_explanation":"summary","overall_confidence_score":0.9}`,
					},
				},
			},
		})
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-3",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{},
			"usage": map[string]any{
				"prompt_tokens":     10,
				"completion_tokens": 5,
				"total_tokens":      15,
			},
		})
		writeSSEDone(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	maxTokens := 10
	temperature := 0.25
	resp, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:    "system",
		UserContent:     "user",
		MaxTokens:       &maxTokens,
		Temperature:     &temperature,
		ReasoningEffort: "high",
	})
	if err != nil {
		t.Fatal(err)
	}
	if path != "/chat/completions" {
		t.Fatalf("path = %q", path)
	}
	if len(resp.Findings) != 1 {
		t.Fatalf("findings = %d", len(resp.Findings))
	}
	if resp.Findings[0].Title != "Flag issue" {
		t.Fatalf("title = %q, want priority prefix stripped", resp.Findings[0].Title)
	}
	if resp.Findings[0].Priority == nil || *resp.Findings[0].Priority != 2 {
		t.Fatalf("priority = %v, want 2", resp.Findings[0].Priority)
	}
	if resp.TokensUsed.TotalTokens != 15 {
		t.Fatalf("total tokens = %d", resp.TokensUsed.TotalTokens)
	}
	if got := payload["reasoning_effort"]; got != "high" {
		t.Fatalf("reasoning_effort = %v", got)
	}
	if got := payload["stream"]; got != true {
		t.Fatalf("stream = %v", got)
	}
	streamOptions, ok := payload["stream_options"].(map[string]any)
	if !ok {
		t.Fatalf("stream_options = %#v", payload["stream_options"])
	}
	if streamOptions["include_usage"] != true {
		t.Fatalf("include_usage = %v", streamOptions["include_usage"])
	}
	if _, ok := payload["response_format"]; ok {
		t.Fatalf("response_format should be omitted, payload=%#v", payload)
	}
}

func TestClientReviewOmitsMaxTokensWhenUnset(t *testing.T) {
	var payload map[string]any

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-1",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{
				{
					"index": 0,
					"delta": map[string]any{
						"content": `{"findings":[],"overall_correctness":"patch is correct","overall_explanation":"summary","overall_confidence_score":0.9}`,
					},
				},
			},
		})
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-2",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{},
			"usage": map[string]any{
				"prompt_tokens":     4,
				"completion_tokens": 2,
				"total_tokens":      6,
			},
		})
		writeSSEDone(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	_, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  "user",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := payload["max_tokens"]; ok {
		t.Fatalf("max_tokens should be omitted, payload=%#v", payload)
	}
}

func TestClientReviewOmitsTemperatureWhenUnset(t *testing.T) {
	var payload map[string]any

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-1",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{
				{
					"index": 0,
					"delta": map[string]any{
						"content": `{"findings":[],"overall_correctness":"patch is correct","overall_explanation":"summary","overall_confidence_score":0.9}`,
					},
				},
			},
		})
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-2",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{},
			"usage": map[string]any{
				"prompt_tokens":     4,
				"completion_tokens": 2,
				"total_tokens":      6,
			},
		})
		writeSSEDone(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	_, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  "user",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := payload["temperature"]; ok {
		t.Fatalf("temperature should be omitted, payload=%#v", payload)
	}
}

func TestClientReviewIncludesSamplingFieldsAndExtraBody(t *testing.T) {
	var payload map[string]any

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-1",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{
				{
					"index": 0,
					"delta": map[string]any{
						"content": `{"findings":[],"overall_correctness":"patch is correct","overall_explanation":"summary","overall_confidence_score":0.9}`,
					},
				},
			},
		})
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-2",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{},
			"usage": map[string]any{
				"prompt_tokens":     4,
				"completion_tokens": 2,
				"total_tokens":      6,
			},
		})
		writeSSEDone(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	topP := 0.9
	topK := 40
	minP := 0.05
	presencePenalty := 0.1
	repetitionPenalty := 1.1
	_, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:      "system",
		UserContent:       "user",
		TopP:              &topP,
		TopK:              &topK,
		MinP:              &minP,
		PresencePenalty:   &presencePenalty,
		RepetitionPenalty: &repetitionPenalty,
		ExtraBody: map[string]any{
			"top_k":              20,
			"min_p":              0.5,
			"presence_penalty":   0.5,
			"repetition_penalty": 2.0,
			"chat_template_kwargs": map[string]any{
				"enable_thinking": true,
				"clear_thinking":  false,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := payload["top_p"]; got != 0.9 {
		t.Fatalf("top_p = %v", got)
	}
	if got := payload["top_k"]; got != float64(40) {
		t.Fatalf("top_k = %v", got)
	}
	if got := payload["min_p"]; got != 0.05 {
		t.Fatalf("min_p = %v", got)
	}
	if got := payload["presence_penalty"]; got != 0.1 {
		t.Fatalf("presence_penalty = %v", got)
	}
	if got := payload["repetition_penalty"]; got != 1.1 {
		t.Fatalf("repetition_penalty = %v", got)
	}
	chatTemplateKwargs, ok := payload["chat_template_kwargs"].(map[string]any)
	if !ok {
		t.Fatalf("chat_template_kwargs = %#v", payload["chat_template_kwargs"])
	}
	if chatTemplateKwargs["enable_thinking"] != true {
		t.Fatalf("enable_thinking = %v", chatTemplateKwargs["enable_thinking"])
	}
	if chatTemplateKwargs["clear_thinking"] != false {
		t.Fatalf("clear_thinking = %v", chatTemplateKwargs["clear_thinking"])
	}
}

func TestNewOpenAIClientDisablesHTTPClientTimeoutForStreaming(t *testing.T) {
	client := NewOpenAIClient("https://example.com", "token", "model")
	if client.httpClient.Timeout != 0 {
		t.Fatalf("http client timeout = %v", client.httpClient.Timeout)
	}
}

func TestClientReviewRetries429WithProgressLoggingUntilSuccess(t *testing.T) {
	var attempts int

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts <= 2 {
			w.Header().Set("Retry-After", "0")
			http.Error(w, "Provider returned error", http.StatusTooManyRequests)
			return
		}
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-1",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{
				{
					"index": 0,
					"delta": map[string]any{
						"content": `{"findings":[],"overall_correctness":"patch is correct","overall_explanation":"summary","overall_confidence_score":0.9}`,
					},
				},
			},
		})
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-2",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{},
			"usage": map[string]any{
				"prompt_tokens":     4,
				"completion_tokens": 2,
				"total_tokens":      6,
			},
		})
		writeSSEDone(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	client.retrier.InitialBackoff = time.Millisecond
	client.retrier.MaxBackoff = time.Millisecond

	var logs bytes.Buffer
	logger := logging.New(&logs, true, false)
	logger.SetShowProgress(true)
	client.SetLogger(logger)

	resp, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  "user",
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil {
		t.Fatal("expected response")
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d", attempts)
	}
	got := logs.String()
	// The gauge counts the wait the line itself announces, so the budget it
	// reports is the one that will have been spent once the retry starts.
	if want := "Model      retry 1 rate limited (429), waiting 1ms (waited 1ms/10m0s)"; !strings.Contains(got, want) {
		t.Fatalf("missing first retry progress log %q in:\n%s", want, got)
	}
	if want := "Model      retry 2 rate limited (429), waiting 1ms (waited 2ms/10m0s)"; !strings.Contains(got, want) {
		t.Fatalf("missing second retry progress log %q in:\n%s", want, got)
	}
	if want := "Model      ok recovered after 2 retries"; !strings.Contains(got, want) {
		t.Fatalf("missing recovery progress log %q in:\n%s", want, got)
	}
}

func TestClientReviewRetries500WithDefaultMaxRetries(t *testing.T) {
	var attempts int

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts <= 5 {
			http.Error(w, "Provider returned error", http.StatusInternalServerError)
			return
		}
		writeValidReviewSSE(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	client.retrier.InitialBackoff = time.Nanosecond
	client.retrier.MaxBackoff = time.Nanosecond

	var logs bytes.Buffer
	logger := logging.New(&logs, false, false)
	logger.SetShowProgress(true)
	client.SetLogger(logger)

	resp, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  "user",
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil {
		t.Fatal("expected response")
	}
	if attempts != 6 {
		t.Fatalf("attempts = %d", attempts)
	}
	got := logs.String()
	for _, want := range []string{
		// The counter in front spans every retry budget the call has, so the
		// MaxRetries bound this one belongs to is named in the trailing gauge
		// instead of read as a denominator.
		"Model      retry 1 status=500",
		"(1/5 request retries)",
		"Model      retry 5 status=500",
		"(5/5 request retries)",
		"Model      ok recovered after 5 retries",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
}

// A burst of 429 waits must not spend the MaxRetries budget that bounds every
// other retryable failure, or the first 500 after a rate limit gives up without
// a retry of its own.
func TestClientReviewRateLimitRetriesDoNotSpendMaxRetriesBudget(t *testing.T) {
	var attempts int

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		switch {
		case attempts <= 2:
			w.Header().Set("Retry-After", "0")
			http.Error(w, "Provider returned error", http.StatusTooManyRequests)
		case attempts == 3:
			http.Error(w, "Provider returned error", http.StatusInternalServerError)
		default:
			writeValidReviewSSE(t, w)
		}
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	client.retrier.MaxRetries = 1
	client.retrier.InitialBackoff = time.Millisecond
	client.retrier.MaxBackoff = time.Millisecond

	var logs bytes.Buffer
	logger := logging.New(&logs, false, false)
	logger.SetShowProgress(true)
	client.SetLogger(logger)

	resp, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  "user",
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil {
		t.Fatal("expected response")
	}
	if attempts != 4 {
		t.Fatalf("attempts = %d, want 4 (two 429 waits, one 500 retry, then success)", attempts)
	}
	got := logs.String()
	for _, want := range []string{
		"Model      retry 1 rate limited (429)",
		"Model      retry 2 rate limited (429)",
		// Third retry of the call, first against the MaxRetries budget: one
		// number counts the call, the gauge names the budget.
		"Model      retry 3 status=500",
		"(1/1 request retries)",
		"Model      ok recovered after 3 retries",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
}

// The stream can close cleanly and the request still fail while the response is
// interpreted, so the outcome is reported once the whole call is done, not once
// the stream is.
func TestClientReviewLogsWarnWhenRequestFailsAfterStreamClosed(t *testing.T) {
	var attempts int

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		if attempts == 1 {
			http.Error(w, "Provider returned error", http.StatusInternalServerError)
			return
		}
		writeReasoningLengthSSE(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	client.retrier.InitialBackoff = time.Nanosecond
	client.retrier.MaxBackoff = time.Nanosecond

	var logs bytes.Buffer
	logger := logging.New(&logs, false, false)
	logger.SetShowProgress(true)
	client.SetLogger(logger)

	if _, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:                   "system",
		UserContent:                    "user",
		ReasoningEffort:                "high",
		DisableReasoningEffortFallback: true,
	}); err == nil {
		t.Fatal("expected the exhausted reasoning budget to fail the call")
	}
	got := logs.String()
	if want := "Model      warn reasoning budget exhausted after 1 retry"; !strings.Contains(got, want) {
		t.Fatalf("missing %q in:\n%s", want, got)
	}
	if strings.Contains(got, "recovered after") {
		t.Fatalf("failed call should not log recovery:\n%s", got)
	}
}

// The reasoning-effort ladder is Review's own recovery path, so a failure it
// recovers from is not reported as one.
func TestClientReviewDoesNotWarnWhenEffortLadderRecovers(t *testing.T) {
	var attempts int

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		if attempts == 1 {
			writeReasoningLengthSSE(t, w)
			return
		}
		writeValidReviewSSE(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	var logs bytes.Buffer
	logger := logging.New(&logs, false, false)
	logger.SetShowProgress(true)
	client.SetLogger(logger)

	if _, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:    "system",
		UserContent:     "user",
		ReasoningEffort: "high",
	}); err != nil {
		t.Fatal(err)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
	got := logs.String()
	for _, unwanted := range []string{"Model      warn", "Model      error"} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("effort-ladder recovery logged %q in:\n%s", unwanted, got)
		}
	}
	// The ladder step is a retry like any other: it is announced while the lane
	// waits on it and counted in the outcome, or the lane looks like it stalled
	// through a whole extra model call and then simply answered.
	if want := "Model      retry 1 reasoning budget exhausted, lower reasoning effort (1/5 effort steps)"; !strings.Contains(got, want) {
		t.Fatalf("missing %q in:\n%s", want, got)
	}
	if want := "Model      ok recovered after 1 retry"; !strings.Contains(got, want) {
		t.Fatalf("missing %q in:\n%s", want, got)
	}
}

// An unparseable response is what the caller's output-retry loop exists to
// absorb, so the model layer hands it back without calling it a failure.
func TestClientReviewDoesNotWarnWhenResponseIsInvalidJSON(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-1",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{
				{"index": 0, "delta": map[string]any{"content": "not json at all"}},
			},
		})
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-2",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{},
			"usage": map[string]any{
				"prompt_tokens":     4,
				"completion_tokens": 2,
				"total_tokens":      6,
			},
		})
		writeSSEDone(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	var logs bytes.Buffer
	logger := logging.New(&logs, false, false)
	logger.SetShowProgress(true)
	client.SetLogger(logger)

	_, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  "user",
	})
	if _, ok := errors.AsType[*InvalidResponseError](err); !ok {
		t.Fatalf("error = %v, want an invalid-response error", err)
	}
	got := logs.String()
	for _, unwanted := range []string{"Model      warn", "Model      error"} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("recoverable invalid response logged %q in:\n%s", unwanted, got)
		}
	}
}

// Each retry budget backs off on its own curve, so the delay printed next to a
// retry number is the delay that retry number calls for.
func TestClientReviewRateLimitWaitsDoNotAdvanceTheStatusBackoffCurve(t *testing.T) {
	var attempts int

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		switch {
		case attempts <= 3:
			w.Header().Set("Retry-After", "0")
			http.Error(w, "Provider returned error", http.StatusTooManyRequests)
		case attempts == 4:
			http.Error(w, "Provider returned error", http.StatusInternalServerError)
		default:
			writeValidReviewSSE(t, w)
		}
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	client.retrier.InitialBackoff = 10 * time.Millisecond
	client.retrier.MaxBackoff = 10 * time.Second
	// Fixed jitter so the rendered wait is the computed backoff exactly.
	client.retrier.rand = func() float64 { return 0.5 }

	var logs bytes.Buffer
	logger := logging.New(&logs, false, false)
	logger.SetShowProgress(true)
	client.SetLogger(logger)

	if _, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  "user",
	}); err != nil {
		t.Fatal(err)
	}
	if attempts != 5 {
		t.Fatalf("attempts = %d, want 5 (three 429 waits, one 500 retry, then success)", attempts)
	}
	// The 500 is the first retry counted against MaxRetries, so it waits the
	// initial backoff instead of the fourth step of the curve.
	got := logs.String()
	for _, want := range []string{
		"Model      retry 4 status=500, waiting 10ms (1/5 request retries)",
		"Model      ok recovered after 4 retries",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
}

func TestClientReviewDoesNotRetryRequestTooLargeWhenPayloadCannotBeTrimmed(t *testing.T) {
	var attempts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	var logs bytes.Buffer
	logger := logging.New(&logs, false, false)
	logger.SetShowProgress(true)
	client.SetLogger(logger)

	_, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  "user",
	})
	if err == nil || !strings.Contains(err.Error(), "413") {
		t.Fatalf("error = %v, want 413", err)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}
	// Nothing was retried, so the failure line is the only progress the user
	// gets for a 413 that cannot be trimmed.
	if want := "Model      warn status=413"; !strings.Contains(logs.String(), want) {
		t.Fatalf("missing %q in:\n%s", want, logs.String())
	}
	if strings.Contains(logs.String(), "status=413 after") {
		t.Fatalf("no retry happened, failure line should not count retries:\n%s", logs.String())
	}
}

func TestClientReviewRetriesRequestTooLargeOnceWithTrimmedPayload(t *testing.T) {
	var attempts int
	var bodySizes []int
	var secondMessages []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read request: %v", err)
		}
		bodySizes = append(bodySizes, len(body))
		if attempts == 1 {
			http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
			return
		}
		var payload map[string]any
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		rawMessages, _ := payload["messages"].([]any)
		for _, raw := range rawMessages {
			if msg, ok := raw.(map[string]any); ok {
				secondMessages = append(secondMessages, msg)
			}
		}
		writeValidReviewSSE(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	var logs bytes.Buffer
	logger := logging.New(&logs, false, false)
	logger.SetShowProgress(true)
	client.SetLogger(logger)

	resp, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  strings.Repeat("large review context\n", 1000),
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil {
		t.Fatal("expected response")
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
	if len(bodySizes) != 2 || bodySizes[1] >= bodySizes[0] {
		t.Fatalf("request body sizes = %v, want smaller retry", bodySizes)
	}
	foundOmission := false
	for _, msg := range secondMessages {
		content, _ := msg["content"].(string)
		foundOmission = foundOmission || strings.Contains(content, requestContentOmitted)
	}
	if !foundOmission {
		t.Fatalf("trimmed retry messages = %#v, want omission marker", secondMessages)
	}
	// The trimmed retry fires at most once, so its counter says so instead of
	// borrowing the loop's attempt number.
	for _, want := range []string{
		"Model      retry 1 prompt too long, trimmed request",
		"Model      ok recovered after 1 retry",
	} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("missing %q in:\n%s", want, logs.String())
		}
	}
}

func TestClientReviewRetriesPromptTooLong400OnceWithTrimmedPayload(t *testing.T) {
	t.Run("detail after large echoed input", func(t *testing.T) {
		testPromptTooLongRetry(t, `{"input":"`+strings.Repeat("x", 64<<10)+`","detail":"prompt too long"}`)
	})
	for _, body := range []string{
		"Your prompt is too long. Please reduce the length and try again.",
		"[BadRequest] prompt too long",
		`{"error":"Bad Request","message":"Your prompt is too long."}`,
		`{"msg":"prompt too long"}`,
		`{"message":"Bad Request","error":{"message":"Your prompt is too long."}}`,
		`{"error":{"detail":"Bad request","input":"private"},"message":"prompt too long"}`,
		`{"error":{"detail":"Bad request","input":"private"},"detail":"prompt too long"}`,
		`{"error":{"detail":"Bad request","input":"private"},"error_description":"prompt too long"}`,
		`{"error":{"detail":"prompt too long"},"message":"Bad request"}`,
		`{"error":{"code":"context_length_exceeded","message":"Bad request"}}`,
		`{"error":[{"code":"context_length_exceeded"}]}`,
		`{"msg":"Bad request","error":"context_length_exceeded"}`,
		`{"msg":"Bad request","error":"context_length_exceeded: reduce the number of tokens"}`,
		`{"msg":"Bad request","error":"prompt too long"}`,
		`{"errors":[{"message":"prompt too long","input":"private"}]}`,
		`{"errors":{"messages":["Prompt is too long"]}}`,
		`{"errors":{"prompt":["Prompt is too long"]}}`,
		`{"errors":{"input":["Input is too long"]}}`,
		`{"errors":{"input":["context_length_exceeded"]}}`,
		`{"errors":{"input":["context_length_exceeded: reduce the number of tokens"]}}`,
		`{"errors":{"input":["Maximum context length exceeded"]}}`,
		`{"errors":{"input":["Prompt is too long"]}}`,
		`{"errors":{"input":["Prompt too long"]}}`,
		`{"errors":{"input":["Prompt length exceeded"]}}`,
		`{"code":"context_length_exceeded","message":"Bad request"}`,
		`{"error":{"type":"context_length_exceeded"}}`,
		`{"type":"context_length_exceeded"}`,
		`{"detail":{"type":"context_length_exceeded"}}`,
		`{"detail":{"code":"context_length_exceeded"}}`,
		`{"detail":[{"type":"context_length_exceeded"}]}`,
		`{"detail":[{"code":"context_length_exceeded"}]}`,
		`[{"code":"context_length_exceeded"}]`,
		`{"detail":[{"msg":"prompt too long","input":"private"}]}`,
	} {
		t.Run(body, func(t *testing.T) {
			testPromptTooLongRetry(t, body)
		})
	}
}

func testPromptTooLongRetry(t *testing.T, errorBody string) {
	t.Helper()
	var attempts int
	var bodySizes []int
	var secondMessages []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read request: %v", err)
		}
		bodySizes = append(bodySizes, len(body))
		if attempts == 1 {
			http.Error(w, errorBody, http.StatusBadRequest)
			return
		}
		var payload map[string]any
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		rawMessages, _ := payload["messages"].([]any)
		for _, raw := range rawMessages {
			if msg, ok := raw.(map[string]any); ok {
				secondMessages = append(secondMessages, msg)
			}
		}
		writeValidReviewSSE(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	resp, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  strings.Repeat("large review context\n", 1000),
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil {
		t.Fatal("expected response")
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want one trimmed retry", attempts)
	}
	if len(bodySizes) != 2 || bodySizes[1] >= bodySizes[0] {
		t.Fatalf("request body sizes = %v, want smaller retry", bodySizes)
	}
	foundOmission := false
	for _, msg := range secondMessages {
		content, _ := msg["content"].(string)
		foundOmission = foundOmission || strings.Contains(content, requestContentOmitted)
	}
	if !foundOmission {
		t.Fatalf("trimmed retry messages = %#v, want omission marker", secondMessages)
	}
}

func TestClientReviewDoesNotRetryUnrelated400(t *testing.T) {
	var attempts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		http.Error(w, "invalid request parameter", http.StatusBadRequest)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	_, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  strings.Repeat("large review context\n", 1000),
	})
	if err == nil || !strings.Contains(err.Error(), "400") {
		t.Fatalf("error = %v, want 400", err)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want no retry", attempts)
	}
}

func TestIsRequestTooLarge(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		message string
		want    bool
	}{
		{name: "413", status: http.StatusRequestEntityTooLarge, want: true},
		{name: "observed provider message", status: http.StatusBadRequest, message: "Your prompt is too long. Please reduce the length and try again.", want: true},
		{name: "prompt too long uppercase", status: http.StatusBadRequest, message: "PROMPT TOO LONG", want: true},
		{name: "prompt length exceeded", status: http.StatusBadRequest, message: "Prompt length exceeded", want: true},
		{name: "maximum context length", status: http.StatusBadRequest, message: "This model's maximum context length is 128000 tokens", want: true},
		{name: "context length code", status: http.StatusBadRequest, message: "context_length_exceeded", want: true},
		{name: "input too large", status: http.StatusBadRequest, message: "Input too large", want: true},
		{name: "request exceeds maximum length", status: http.StatusBadRequest, message: "Request exceeds maximum length", want: true},
		{name: "unrelated 400", status: http.StatusBadRequest, message: "invalid request parameter", want: false},
		{name: "same message on 401", status: http.StatusUnauthorized, message: "prompt is too long", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isRequestTooLarge(tt.status, tt.message); got != tt.want {
				t.Fatalf("isRequestTooLarge(%d, %q) = %t, want %t", tt.status, tt.message, got, tt.want)
			}
		})
	}
}

func TestClientReviewStopsAfterSecondRequestTooLarge(t *testing.T) {
	var attempts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	_, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  strings.Repeat("large review context\n", 1000),
	})
	if err == nil || !strings.Contains(err.Error(), "413") {
		t.Fatalf("error = %v, want 413", err)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want one trimmed retry", attempts)
	}
}

func TestClientReviewRejectsSerializedRequestOverByteLimitAndLogsSize(t *testing.T) {
	var attempts int
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		attempts++
	}))
	defer server.Close()

	var logs bytes.Buffer
	client := NewOpenAIClient(server.URL, "token", "model")
	client.SetLogger(logging.New(&logs, true, false))
	client.SetMaxRequestBytes(32)

	_, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  "user",
		ExtraBody:    map[string]any{"padding": strings.Repeat("x", 100)},
	})
	if err == nil {
		t.Fatal("expected request byte limit error")
	}
	for _, want := range []string{"serialized request body too large", "request_body_bytes=", "max_request_bytes=32"} {
		if !strings.Contains(err.Error()+"\n"+logs.String(), want) {
			t.Fatalf("missing %q in error/logs:\n%v\n%s", want, err, logs.String())
		}
	}
	if attempts != 0 {
		t.Fatalf("network attempts = %d, want 0", attempts)
	}
}

func TestClientReviewTrimsMessagesToConfiguredByteLimit(t *testing.T) {
	var requestBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		requestBody, err = io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read request: %v", err)
		}
		writeValidReviewSSE(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	client.SetMaxRequestBytes(1024)
	_, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  strings.Repeat("large review context\n", 1000),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(requestBody) > 1024 {
		t.Fatalf("request body bytes = %d, want <= 1024", len(requestBody))
	}
	if !bytes.Contains(requestBody, []byte(requestContentOmitted)) {
		t.Fatalf("request body missing omission marker: %s", requestBody)
	}
}

// stubJitter makes computed backoffs deterministic: 0.8+0.4*0.5 = 1.0.
func stubJitter(retrier *Retrier) {
	retrier.rand = func() float64 { return 0.5 }
}

func TestRetrierBackoffCapsAtConfiguredBounds(t *testing.T) {
	retrier := NewRetrier()
	retrier.InitialBackoff = time.Second
	retrier.MaxBackoff = 30 * time.Second
	stubJitter(retrier)

	if got := retrier.Backoff(0, nil); got != time.Second {
		t.Fatalf("attempt 0 backoff = %v", got)
	}
	if got := retrier.Backoff(4, nil); got != 16*time.Second {
		t.Fatalf("attempt 4 backoff = %v", got)
	}
	if got := retrier.Backoff(5, nil); got != 30*time.Second {
		t.Fatalf("attempt 5 backoff = %v", got)
	}
	if got := retrier.Backoff(6, nil); got != 30*time.Second {
		t.Fatalf("attempt 6 backoff = %v", got)
	}
	resp := &http.Response{Header: http.Header{}}
	resp.Header.Set("Retry-After", "120")
	if got := retrier.Backoff(0, resp); got != 120*time.Second {
		t.Fatalf("retry-after backoff = %v, want it honored beyond MaxBackoff", got)
	}
	resp.Header.Set("Retry-After", "600")
	if got := retrier.Backoff(0, resp); got != retrier.MaxRateLimitDelay() {
		t.Fatalf("retry-after ceiling backoff = %v, want %v", got, retrier.MaxRateLimitDelay())
	}
	resp.Header.Set("Retry-After", "0")
	if got := retrier.Backoff(0, resp); got != time.Second {
		t.Fatalf("retry-after floor backoff = %v", got)
	}
}

func TestRetrierBackoffScopesRateLimitHeaders(t *testing.T) {
	for _, tt := range []struct {
		name       string
		status     int
		limit      time.Duration
		retryAfter string
		want       time.Duration
	}{
		{"unavailable", 503, time.Minute, "", time.Second},
		{"disabled", 429, 0, "", time.Second},
		{"enabled", 429, time.Minute, "", 20 * time.Second},
		{"retry after on 503", 503, time.Minute, "10", 10 * time.Second},
		{"retry after when disabled", 429, 0, "10", 10 * time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := NewRetrier()
			stubJitter(r)
			r.SetMaxRateLimitDelay(tt.limit)
			resp := &http.Response{StatusCode: tt.status, Header: http.Header{}}
			resp.Header.Set("X-RateLimit-Reset", "20")
			resp.Header.Set("Retry-After", tt.retryAfter)
			if got := r.BackoffForHTTPStatus(0, tt.status, resp, ""); got != tt.want {
				t.Fatalf("delay = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestRetrierBackoffDoesNotOverflowAtHighAttemptCounts(t *testing.T) {
	retrier := NewRetrier()
	retrier.InitialBackoff = time.Second
	retrier.MaxBackoff = 30 * time.Second
	stubJitter(retrier)

	// A plain 1<<attempt shift overflows int64 at attempt >= 34 and used to
	// clamp the wait back down to InitialBackoff (1s).
	for _, attempt := range []int{34, 63, 64, 100, 1 << 20} {
		if got := retrier.Backoff(attempt, nil); got != 30*time.Second {
			t.Fatalf("attempt %d backoff = %v, want %v", attempt, got, 30*time.Second)
		}
	}
}

func TestRetrierBackoffJittersComputedDelays(t *testing.T) {
	retrier := NewRetrier()
	retrier.InitialBackoff = 10 * time.Second
	retrier.MaxBackoff = 30 * time.Second

	retrier.rand = func() float64 { return 0 }
	if got := retrier.Backoff(0, nil); got != 8*time.Second {
		t.Fatalf("lower jitter bound = %v, want 8s", got)
	}
	retrier.rand = func() float64 { return 0.9999999999 }
	if got := retrier.Backoff(0, nil); got < 11*time.Second || got > 12*time.Second {
		t.Fatalf("upper jitter bound = %v, want ~12s", got)
	}

	// Server-instructed delays are never jittered.
	retrier.rand = func() float64 { return 0 }
	resp := &http.Response{Header: http.Header{}}
	resp.Header.Set("Retry-After", "20")
	if got := retrier.Backoff(0, resp); got != 20*time.Second {
		t.Fatalf("server-instructed backoff = %v, want exactly 20s", got)
	}
}

func TestRetrierBackoffParsesRetryAfterHTTPDate(t *testing.T) {
	retrier := NewRetrier()
	retrier.InitialBackoff = time.Second
	retrier.MaxBackoff = 30 * time.Second
	now := time.Date(2026, 5, 18, 18, 18, 0, 0, time.UTC)
	retrier.now = func() time.Time { return now }
	stubJitter(retrier)

	resp := &http.Response{Header: http.Header{}}
	// 90s in the future: beyond MaxBackoff but below the rate-limit ceiling.
	resp.Header.Set("Retry-After", now.Add(90*time.Second).Format(http.TimeFormat))
	if got := retrier.Backoff(0, resp); got != 90*time.Second {
		t.Fatalf("http-date retry-after backoff = %v, want 90s", got)
	}
	// Past dates floor at InitialBackoff.
	resp.Header.Set("Retry-After", now.Add(-time.Minute).Format(http.TimeFormat))
	if got := retrier.Backoff(0, resp); got != time.Second {
		t.Fatalf("past http-date retry-after backoff = %v, want 1s", got)
	}
	// Beyond the rate-limit ceiling clamps to it.
	resp.Header.Set("Retry-After", now.Add(time.Hour).Format(http.TimeFormat))
	if got := retrier.Backoff(0, resp); got != retrier.MaxRateLimitDelay() {
		t.Fatalf("far http-date retry-after backoff = %v, want %v", got, retrier.MaxRateLimitDelay())
	}
	// Malformed values fall back to the computed backoff.
	resp.Header.Set("Retry-After", "soon")
	if got := retrier.Backoff(0, resp); got != time.Second {
		t.Fatalf("malformed retry-after backoff = %v, want 1s", got)
	}
}

func TestRetrierPrefersRetryAfterToMessage(t *testing.T) {
	r := NewRetrier()
	now := time.Date(2026, 5, 18, 18, 18, 0, 0, time.UTC)
	r.now = func() time.Time { return now }
	for _, tc := range []struct {
		header, message string
		want            time.Duration
	}{
		{"120", "Try again in 1s", 2 * time.Minute},
		{now.Add(time.Minute).Format(http.TimeFormat), "Try again in 1s", time.Minute},
		{"600", "Try again in 1s", r.MaxRateLimitDelay()},
		{"invalid", "Try again in 20s", 20 * time.Second},
	} {
		resp := &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {tc.header}}}
		if got := r.BackoffForHTTPStatus(0, resp.StatusCode, resp, tc.message); got != tc.want {
			t.Errorf("Retry-After %q and %q: wait %s, want %s", tc.header, tc.message, got, tc.want)
		}
	}
}

func TestRetrierBackoffFloorsRelative429Hint(t *testing.T) {
	r := NewRetrier()
	for message, want := range map[string]time.Duration{
		"Try again in 1ms": r.InitialBackoff,
		"Try again in 3s":  3 * time.Second,
	} {
		if got := r.BackoffForHTTPStatus(2, http.StatusTooManyRequests, nil, message); got != want {
			t.Errorf("%q: got %s, want %s", message, got, want)
		}
	}
}

func TestClientReviewHonorsResetInMasked429Error(t *testing.T) {
	for _, body := range []string{
		`{"msg":"Too many requests","error":"Try again at 2026-05-18 18:18:30 UTC."}`,
		`{"msg":"Too many requests","reset_at":"2026-05-18T18:18:30Z"}`,
		`{"error":{"message":"Too many requests","reset_at":1779128310}}`,
		`{"msg":"Too many requests","retry_after":"2026-05-18T18:18:30Z"}`,
		`{"error":{"message":"Too many requests","retry_after":1779128310}}`,
		`{"msg":"Too many requests","reset":"2026-05-18T18:18:30Z"}`,
		`{"error":{"message":"Too many requests","reset":1779128310}}`,
		`{"msg":"Too many requests","retry_at":"2026-05-18T18:18:30Z"}`,
		`{"error":{"message":"Too many requests","retry_at":1779128310}}`,
		`{"msg":"Too many requests","retryAfter":"2026-05-18T18:18:30Z"}`,
		`{"error":{"message":"Too many requests","retryAfter":1779128310}}`,
		`{"msg":"Too many requests","rate_limit_reset":"2026-05-18T18:18:30Z"}`,
		`{"error":{"message":"Too many requests","rate_limit_reset":1779128310}}`,
	} {
		t.Run(body, func(t *testing.T) {
			testRateLimitWaitBudget(t, body)
		})
	}
}

func testRateLimitWaitBudget(t *testing.T, body string) {
	t.Helper()
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if attempts.Add(1) == 1 {
			http.Error(w, body, http.StatusTooManyRequests)
			return
		}
		writeValidReviewSSE(t, w)
	}))
	defer server.Close()
	client := NewOpenAIClient(server.URL, "token", "model")
	client.retrier.now = func() time.Time { return time.Date(2026, 5, 18, 18, 18, 0, 0, time.UTC) }
	client.retrier.InitialBackoff = time.Millisecond
	client.retrier.MaxBackoff = time.Millisecond
	client.retrier.MaxTotalRateLimitWait = time.Second
	_, err := client.Review(t.Context(), &ReviewRequest{UserContent: "user"})
	if err == nil || !strings.Contains(err.Error(), "rate limit wait budget") || attempts.Load() != 1 {
		t.Fatalf("expected the 30s reset to exceed the wait budget, attempts=%d err=%v", attempts.Load(), err)
	}
}

func TestRetrierBackoffUses429MessageResetTimeWithinCap(t *testing.T) {
	retrier := NewRetrier()
	stubJitter(retrier)
	retrier.InitialBackoff = time.Second
	retrier.MaxBackoff = time.Second
	retrier.SetMaxRateLimitDelay(5 * time.Minute)
	retrier.now = func() time.Time {
		return time.Date(2026, 5, 18, 18, 18, 0, 0, time.UTC)
	}

	message := "Rate limit exceeded. Try again at 2026-05-18 18:18:30 UTC."
	if got := retrier.BackoffForHTTPStatus(0, http.StatusTooManyRequests, nil, message); got != 30*time.Second {
		t.Fatalf("429 message reset backoff = %v", got)
	}
	if got := retrier.BackoffForHTTPStatus(0, http.StatusServiceUnavailable, nil, message); got != time.Second {
		t.Fatalf("non-429 message reset backoff = %v", got)
	}
}

func TestRetrierBackoffIgnores429MessageResetTimeOutsideCap(t *testing.T) {
	retrier := NewRetrier()
	stubJitter(retrier)
	retrier.InitialBackoff = time.Second
	retrier.MaxBackoff = time.Second
	retrier.SetMaxRateLimitDelay(5 * time.Minute)
	retrier.now = func() time.Time {
		return time.Date(2026, 5, 18, 18, 18, 0, 0, time.UTC)
	}

	message := "Rate limit exceeded. Try again at 2026-05-18 18:24:00 UTC."
	if got := retrier.BackoffForHTTPStatus(0, http.StatusTooManyRequests, nil, message); got != time.Second {
		t.Fatalf("429 message reset outside cap backoff = %v", got)
	}
}

func TestRetrierBackoffIgnoresPastAndMalformed429MessageResetTimes(t *testing.T) {
	retrier := NewRetrier()
	stubJitter(retrier)
	retrier.InitialBackoff = time.Second
	retrier.MaxBackoff = time.Second
	retrier.SetMaxRateLimitDelay(5 * time.Minute)
	retrier.now = func() time.Time {
		return time.Date(2026, 5, 18, 18, 18, 0, 0, time.UTC)
	}

	for _, message := range []string{
		"Rate limit exceeded. Try again at 2026-05-18 18:17:59 UTC.",
		"Rate limit exceeded. Try again later.",
	} {
		if got := retrier.BackoffForHTTPStatus(0, http.StatusTooManyRequests, nil, message); got != time.Second {
			t.Fatalf("429 message reset fallback backoff = %v for %q", got, message)
		}
	}
}

func TestRetrierBackoffIgnores429MessageResetTimeWhenDisabled(t *testing.T) {
	retrier := NewRetrier()
	stubJitter(retrier)
	retrier.InitialBackoff = time.Second
	retrier.MaxBackoff = time.Second
	retrier.SetMaxRateLimitDelay(0)
	retrier.now = func() time.Time {
		return time.Date(2026, 5, 18, 18, 18, 0, 0, time.UTC)
	}

	message := "Rate limit exceeded. Try again at 2026-05-18 18:18:30 UTC."
	if got := retrier.BackoffForHTTPStatus(0, http.StatusTooManyRequests, nil, message); got != time.Second {
		t.Fatalf("429 message reset disabled backoff = %v", got)
	}
}

func TestRetrierBackoffSkipsPastTimestampPicksLaterValidOne(t *testing.T) {
	retrier := NewRetrier()
	stubJitter(retrier)
	retrier.InitialBackoff = time.Second
	retrier.MaxBackoff = time.Second
	retrier.SetMaxRateLimitDelay(5 * time.Minute)
	retrier.now = func() time.Time {
		return time.Date(2026, 5, 18, 18, 18, 0, 0, time.UTC)
	}

	message := "Request failed at 2026-05-18 18:00:00 UTC. Try again at 2026-05-18 18:18:30 UTC."
	if got := retrier.BackoffForHTTPStatus(0, http.StatusTooManyRequests, nil, message); got != 30*time.Second {
		t.Fatalf("multi-timestamp 429 backoff = %v", got)
	}
}

func TestParseRateLimitResetTimeSupportsCommonLayouts(t *testing.T) {
	want := time.Date(2026, 5, 18, 18, 18, 30, 0, time.UTC)
	for _, message := range []string{
		"Rate limit exceeded. Try again at 2026-05-18 18:18:30 UTC.",
		"Rate limit exceeded. Try again at 2026-05-18 18:18:30 utc.",
		"Rate limit exceeded. Try again at 2026-05-18 20:18:30 +02:00.",
		"Rate limit exceeded. Try again at 2026-05-18T18:18:30Z.",
		"Rate limit exceeded. Try again at 2026-05-18T18:18:30.000000000Z.",
		"Rate limit exceeded. Try again at Mon, 18 May 2026 18:18:30 GMT.",
	} {
		delay, ok := retryafter.Text(message, want.Add(-time.Minute), time.Hour)
		if !ok {
			t.Fatalf("failed to parse reset time from %q", message)
		}
		if delay != time.Minute {
			t.Fatalf("reset time = %v, want %v for %q", delay, time.Minute, message)
		}
	}
}

func TestClientReviewUsesJSONSchemaWhenProvided(t *testing.T) {
	var payload map[string]any

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-1",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{
				{
					"index": 0,
					"delta": map[string]any{
						"content": `{"findings":[],"overall_correctness":"patch is correct","overall_explanation":"summary","overall_confidence_score":0.9}`,
					},
				},
			},
		})
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-2",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{},
			"usage": map[string]any{
				"prompt_tokens":     10,
				"completion_tokens": 5,
				"total_tokens":      15,
			},
		})
		writeSSEDone(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	_, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  "user",
		Schema:       FindingsSchema,
	})
	if err != nil {
		t.Fatal(err)
	}

	responseFormat, ok := payload["response_format"].(map[string]any)
	if !ok {
		t.Fatalf("response_format = %#v", payload["response_format"])
	}
	if responseFormat["type"] != "json_schema" {
		t.Fatalf("response_format.type = %v", responseFormat["type"])
	}
	jsonSchema, ok := responseFormat["json_schema"].(map[string]any)
	if !ok {
		t.Fatalf("json_schema = %#v", responseFormat["json_schema"])
	}
	if jsonSchema["name"] != "review_response" {
		t.Fatalf("json_schema.name = %v", jsonSchema["name"])
	}
	// Strict must not be claimed: the schemas use optional properties, which
	// OpenAI strict mode forbids, so strict-validating endpoints would reject
	// every request.
	if jsonSchema["strict"] == true {
		t.Fatalf("json_schema.strict = %v, want false or absent", jsonSchema["strict"])
	}
}

func TestClientReviewReassemblesStreamedToolCalls(t *testing.T) {
	var payload map[string]any

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-1",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{
				{
					"index": 0,
					"delta": map[string]any{
						"tool_calls": []map[string]any{
							{
								"index": 0,
								"id":    "call_1",
								"type":  "function",
								"function": map[string]any{
									"name":      "inspect_file",
									"arguments": "{\"path\":\"ex",
								},
							},
						},
					},
				},
			},
		})
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-2",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{
				{
					"index": 0,
					"delta": map[string]any{
						"tool_calls": []map[string]any{
							{
								"index": 0,
								"function": map[string]any{
									"arguments": "tra.go\"}",
								},
							},
						},
					},
				},
			},
		})
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-3",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{},
			"usage": map[string]any{
				"prompt_tokens":     10,
				"completion_tokens": 5,
				"total_tokens":      15,
			},
		})
		writeSSEDone(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	resp, err := client.Review(context.Background(), &ReviewRequest{
		Messages: []Message{
			{Role: "system", Content: "system"},
			{Role: "user", Content: "user"},
		},
		Tools: []ToolDefinition{
			{
				Name:        "inspect_file",
				Description: "Retrieve a file",
				Parameters:  json.RawMessage(`{"type":"object"}`),
			},
		},
		ParallelToolCalls: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(resp.ToolCalls) != 1 {
		t.Fatalf("tool calls = %d", len(resp.ToolCalls))
	}
	if resp.ToolCalls[0].Name != "inspect_file" {
		t.Fatalf("tool name = %q", resp.ToolCalls[0].Name)
	}
	if resp.ToolCalls[0].Arguments != `{"path":"extra.go"}` {
		t.Fatalf("arguments = %q", resp.ToolCalls[0].Arguments)
	}

	tools, ok := payload["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("tools = %#v", payload["tools"])
	}
	if payload["parallel_tool_calls"] != true {
		t.Fatalf("parallel_tool_calls = %#v", payload["parallel_tool_calls"])
	}
}

func TestClientReviewRecoversXMLToolCallsFromContent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-1",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{
				{
					"index": 0,
					"delta": map[string]any{
						"content": `I'll inspect both files.<tool_call>inspect_file<arg_key>path</arg_key><arg_value>pkg/server/handler/multichannelhandler.go</arg_value></tool_call>`,
						"tool_calls": []map[string]any{
							{
								"index": 0,
								"id":    "call_1",
								"type":  "function",
								"function": map[string]any{
									"name":      "inspect_file",
									"arguments": `{"path":"pkg/projects/session_cache_redis.go"}`,
								},
							},
						},
					},
					"finish_reason": "tool_calls",
				},
			},
		})
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-2",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{},
			"usage": map[string]any{
				"prompt_tokens":     10,
				"completion_tokens": 5,
				"total_tokens":      15,
			},
		})
		writeSSEDone(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	resp, err := client.Review(context.Background(), &ReviewRequest{
		Messages: []Message{
			{Role: "system", Content: "system"},
			{Role: "user", Content: "user"},
		},
		Tools: []ToolDefinition{
			{
				Name:        "inspect_file",
				Description: "Retrieve a file",
				Parameters:  json.RawMessage(`{"type":"object"}`),
			},
		},
		ParallelToolCalls: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(resp.ToolCalls) != 2 {
		t.Fatalf("tool calls = %#v", resp.ToolCalls)
	}
	if resp.ToolCalls[0].ID != "call_1" || resp.ToolCalls[0].Name != "inspect_file" || resp.ToolCalls[0].Arguments != `{"path":"pkg/projects/session_cache_redis.go"}` {
		t.Fatalf("structured tool call = %#v", resp.ToolCalls[0])
	}
	if resp.ToolCalls[1].ID != "xml_tool_call_1" || resp.ToolCalls[1].Name != "inspect_file" || resp.ToolCalls[1].Arguments != `{"path":"pkg/server/handler/multichannelhandler.go"}` {
		t.Fatalf("xml tool call = %#v", resp.ToolCalls[1])
	}
	if strings.Contains(resp.RawResponse, "<tool_call>") {
		t.Fatalf("raw response should remove XML tool call markup: %q", resp.RawResponse)
	}
	if resp.RawResponse != "I'll inspect both files." {
		t.Fatalf("raw response = %q", resp.RawResponse)
	}
}

func TestParseXMLToolCallsSearchArguments(t *testing.T) {
	tools := []ToolDefinition{{
		Name:       "search",
		Parameters: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"},"max_results":{"type":"integer"}}}`),
	}}
	for _, query := range []string{"1e309", "1_000", "001", "true"} {
		content := `<tool_call>search
			<arg_key>query</arg_key><arg_value>` + query + `</arg_value>
			<arg_key>max_results</arg_key><arg_value>1_000</arg_value>
		</tool_call>`
		calls, _, _ := mergeContentToolCalls(nil, content, tools)
		if len(calls) != 1 || calls[0].Arguments != `{"max_results":1000,"query":"`+query+`"}` {
			t.Errorf("query %q: unexpected search calls: %+v", query, calls)
		}
	}
}

func TestMergeContentToolCallsPreservesDuplicateXMLArgumentsForValidation(t *testing.T) {
	tools := []ToolDefinition{{
		Name:       "search",
		Parameters: json.RawMessage(`{"properties":{"query":{"type":"string"}}}`),
	}}
	for _, key := range []string{"query", "  qu&#101;ry "} {
		content := `<tool_call>search
			<arg_key>query</arg_key><arg_value>foo</arg_value>
			<arg_key>` + key + `</arg_key><arg_value>001</arg_value>
		</tool_call>`
		valid := ToolCall{ID: "valid", Name: "search", Arguments: `{"query":"001"}`}
		calls, cleaned, recovered := mergeContentToolCalls([]ToolCall{valid}, content, tools)
		if len(calls) != 2 || calls[0] != valid || calls[1].Arguments != `{"query":"foo","query":"001"}` || cleaned != "" || recovered != 1 {
			t.Errorf("key %q: calls = %+v, content = %q, recovered = %d", key, calls, cleaned, recovered)
		}
	}
}

func TestParseXMLToolCallsHexadecimalSearchArguments(t *testing.T) {
	tools := []ToolDefinition{{
		Name:       "search",
		Parameters: json.RawMessage(`{"properties":{"query":{"type":"string"},"max_results":{"type":"integer"}}}`),
	}}
	content := `<tool_call>search
		<arg_key>query</arg_key><arg_value>0x1p2</arg_value>
		<arg_key>max_results</arg_key><arg_value>0x1p2</arg_value>
	</tool_call>`
	calls, _ := parseXMLToolCalls(content, tools)
	if len(calls) != 1 || calls[0].Arguments != `{"max_results":4,"query":"0x1p2"}` {
		t.Fatalf("unexpected search calls: %+v", calls)
	}
}

func TestParseXMLToolCallsUsesParameterTypes(t *testing.T) {
	tools := []ToolDefinition{{
		Name:       "custom",
		Parameters: json.RawMessage(`{"properties":{"label":{"type":"string"},"score":{"type":"number"}}}`),
	}}
	content := `<tool_call>custom
		<arg_key>Label</arg_key><arg_value> &#48;01 </arg_value>
		<arg_key>SCORE</arg_key><arg_value>9_007_199_254_740_993.5</arg_value>
		<arg_key>unknown</arg_key><arg_value>1_000</arg_value>
	</tool_call>`
	calls, _ := parseXMLToolCalls(content, tools)
	if len(calls) != 1 || calls[0].Arguments != `{"Label":"001","SCORE":9007199254740993.5,"unknown":"1_000"}` {
		t.Fatalf("unexpected tool calls: %+v", calls)
	}
}

func TestMergeContentToolCallsPrefersUsableID(t *testing.T) {
	const content = `answer<tool_call>search<arg_key>query</arg_key><arg_value>foo</arg_value></tool_call>`
	for _, id := range []string{"", "  "} {
		invalid := ToolCall{ID: id, Name: "search", Arguments: `{'query':'foo',}`}
		got, cleaned, recovered := mergeContentToolCalls([]ToolCall{invalid}, content, nil)
		want := ToolCall{ID: "xml_tool_call_1", Name: "search", Arguments: `{"query":"foo"}`}
		if !slices.Equal(got, []ToolCall{want}) || cleaned != "answer" || recovered != 1 {
			t.Errorf("id %q: calls = %v, content = %q, recovered = %d", id, got, cleaned, recovered)
		}

		valid := ToolCall{ID: "structured", Name: "search", Arguments: `{"query":"foo"}`}
		got, _, recovered = mergeContentToolCalls([]ToolCall{invalid, valid, invalid}, content, nil)
		if !slices.Equal(got, []ToolCall{valid}) || recovered != 0 {
			t.Errorf("id %q: calls = %v, recovered = %d, want valid structured call only", id, got, recovered)
		}
	}
}

func TestMergeContentToolCallsKeepsMalformedArgumentsForValidation(t *testing.T) {
	valid := ToolCall{ID: "valid", Name: "list_files", Arguments: `{"depth":2}`}
	for _, args := range []string{`{"depth":2,}`, `{'depth':2}`, `{"depth":2} {}`, `{"depth":"bad","depth":2}`} {
		invalid := ToolCall{ID: "invalid", Name: "list_files", Arguments: args}
		for _, calls := range [][]ToolCall{{valid, invalid}, {invalid, valid}} {
			got, _, _ := mergeContentToolCalls(calls, "", nil)
			if !slices.Equal(got, calls) {
				t.Errorf("merged calls = %v, want %v", got, calls)
			}
		}
	}
}

func TestMergeContentToolCallsPreservesExactNumbers(t *testing.T) {
	calls := []ToolCall{
		{ID: "fraction", Name: "search", Arguments: `{"query":"foo","max_results":5.0000000000000001}`},
		{ID: "integer", Name: "search", Arguments: `{"query":"foo","max_results":5}`},
		{ID: "duplicate", Name: "search", Arguments: `{"max_results":5, "query":"foo"}`},
		{ID: "first", Name: "lookup", Arguments: `{"id":9007199254740992}`},
		{ID: "second", Name: "lookup", Arguments: `{"id":9007199254740993}`},
	}
	got, _, _ := mergeContentToolCalls(calls, "", nil)
	if want := []ToolCall{calls[0], calls[1], calls[3], calls[4]}; !slices.Equal(got, want) {
		t.Fatalf("merged calls = %v, want %v", got, want)
	}
}

func TestClientReviewDeduplicatesXMLToolCalls(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-1",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{
				{
					"index": 0,
					"delta": map[string]any{
						"content": `I'll inspect the file.<tool_call>inspect_file<arg_key>path</arg_key><arg_value>extra.go</arg_value></tool_call>`,
						"tool_calls": []map[string]any{
							{
								"index": 0,
								"id":    "call_1",
								"type":  "function",
								"function": map[string]any{
									"name":      "inspect_file",
									"arguments": `{"path":"extra.go"}`,
								},
							},
						},
					},
					"finish_reason": "tool_calls",
				},
			},
		})
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-2",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{},
			"usage": map[string]any{
				"prompt_tokens":     10,
				"completion_tokens": 5,
				"total_tokens":      15,
			},
		})
		writeSSEDone(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	resp, err := client.Review(context.Background(), &ReviewRequest{
		Messages: []Message{
			{Role: "system", Content: "system"},
			{Role: "user", Content: "user"},
		},
		Tools: []ToolDefinition{
			{
				Name:        "inspect_file",
				Description: "Retrieve a file",
				Parameters:  json.RawMessage(`{"type":"object"}`),
			},
		},
		ParallelToolCalls: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(resp.ToolCalls) != 1 {
		t.Fatalf("tool calls = %#v", resp.ToolCalls)
	}
	if resp.ToolCalls[0].ID != "call_1" {
		t.Fatalf("dedup should preserve structured tool call, got %#v", resp.ToolCalls[0])
	}
	if resp.ToolCalls[0].Arguments != `{"path":"extra.go"}` {
		t.Fatalf("arguments = %q", resp.ToolCalls[0].Arguments)
	}
	if strings.Contains(resp.RawResponse, "<tool_call>") {
		t.Fatalf("raw response should remove XML tool call markup: %q", resp.RawResponse)
	}
}

func TestBuildMessagesSanitizesToolCallHistory(t *testing.T) {
	messages := buildMessages(&ReviewRequest{
		Messages: []Message{
			{Role: "system", Content: "system"},
			{Role: "user", Content: "user"},
			{
				Role: "assistant",
				ToolCalls: []ToolCall{
					{ID: "call_bad_json", Name: "inspect_file", Arguments: `no json here`},
					{ID: "call_empty_name", Name: "", Arguments: `{"path":"bad.go"}`},
					{ID: "call_valid", Name: "find_callers", Arguments: `{"symbol": "AddSession", "path": "pkg/projects"}}`},
				},
			},
			{Role: "tool", ToolCallID: "call_bad_json", Content: `{"content":"bad"}`},
			{Role: "tool", ToolCallID: "call_valid", Content: `{"content":"valid"}`},
			{Role: "user", Content: "continue"},
		},
	})

	if len(messages) != 5 {
		t.Fatalf("messages = %d, want 5: %#v", len(messages), messages)
	}
	assistant := messages[2]
	if len(assistant.ToolCalls) != 1 {
		t.Fatalf("assistant tool calls = %#v", assistant.ToolCalls)
	}
	call := assistant.ToolCalls[0]
	if call.ID != "call_valid" || call.Function.Name != "find_callers" {
		t.Fatalf("tool call = %#v", call)
	}
	if call.Function.Arguments != `{"path":"pkg/projects","symbol":"AddSession"}` {
		t.Fatalf("arguments = %q", call.Function.Arguments)
	}
	if messages[3].Role != openai.ChatMessageRoleTool || messages[3].ToolCallID != "call_valid" {
		t.Fatalf("tool result message = %#v", messages[3])
	}
}

func TestClientReviewCanDisableParallelToolCalls(t *testing.T) {
	var payload map[string]any

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-1",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{
				{
					"index": 0,
					"delta": map[string]any{
						"content": `{"findings":[],"overall_correctness":"patch is correct","overall_explanation":"summary","overall_confidence_score":0.9}`,
					},
				},
			},
		})
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-2",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{},
			"usage": map[string]any{
				"prompt_tokens":     4,
				"completion_tokens": 2,
				"total_tokens":      6,
			},
		})
		writeSSEDone(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	_, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:      "system",
		UserContent:       "user",
		ParallelToolCalls: false,
		Tools: []ToolDefinition{
			{Name: "inspect_file", Description: "desc", Parameters: json.RawMessage(`{"type":"object","properties":{}}`)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if payload["parallel_tool_calls"] != false {
		t.Fatalf("parallel_tool_calls = %#v", payload["parallel_tool_calls"])
	}
}

func TestClientReviewStreamsReasoningToLogger(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-1",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{
				{
					"index": 0,
					"delta": map[string]any{
						"reasoning_content": "Thinking through the diff.",
					},
				},
			},
		})
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-2",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{
				{
					"index": 0,
					"delta": map[string]any{
						"content": `{"findings":[],"overall_correctness":"patch is correct","overall_explanation":"summary","overall_confidence_score":0.9}`,
					},
				},
			},
		})
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-3",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{},
			"usage": map[string]any{
				"prompt_tokens":     10,
				"completion_tokens": 5,
				"total_tokens":      15,
			},
		})
		writeSSEDone(t, w)
	}))
	defer server.Close()

	var buf bytes.Buffer
	client := NewOpenAIClient(server.URL, "token", "model")
	logger := logging.New(&buf, true, false)
	logger.SetShowReasoning(true)
	client.SetLogger(logger)

	if _, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  "user",
	}); err != nil {
		t.Fatal(err)
	}

	got := buf.String()
	if !strings.Contains(got, "Reasoning...\n") {
		t.Fatalf("reasoning banner missing: %q", got)
	}
	if !strings.Contains(got, "Thinking through the diff.") {
		t.Fatalf("reasoning delta missing: %q", got)
	}
	if !strings.HasSuffix(got, "\n") {
		t.Fatalf("expected trailing newline, got %q", got)
	}
}

func TestClientReviewStreamsReasoningAlias(t *testing.T) {
	for _, tt := range []struct {
		name  string
		delta map[string]string
	}{
		{"reasoning only", map[string]string{"reasoning": "thinking"}},
		{"prefer reasoning_content", map[string]string{"reasoning_content": "thinking", "reasoning": "duplicate"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeSSEChunk(t, w, map[string]any{
					"choices": []map[string]any{{"index": 0, "delta": tt.delta}},
				})
				writeValidReviewSSE(t, w)
			}))
			defer server.Close()

			var sink BufferedReasoningSink
			client := NewOpenAIClient(server.URL, "token", "model")
			resp, err := client.Review(t.Context(), &ReviewRequest{
				SystemPrompt:  "system",
				UserContent:   "user",
				ReasoningSink: &sink,
			})
			if err != nil {
				t.Fatal(err)
			}
			if !resp.Reasoned || sink.String() != "thinking" {
				t.Fatalf("reasoned = %t, reasoning = %q", resp.Reasoned, sink.String())
			}
		})
	}
}

func TestClientReviewDoesNotEndExternalReasoningSink(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		reasoning := fmt.Sprintf("reasoning %d\n", requests)
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-1",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{
				{
					"index": 0,
					"delta": map[string]any{
						"reasoning_content": reasoning,
					},
				},
			},
		})
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-2",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{
				{
					"index": 0,
					"delta": map[string]any{
						"content": `{"findings":[],"overall_correctness":"patch is correct","overall_explanation":"summary","overall_confidence_score":0.9}`,
					},
				},
			},
		})
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-3",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{},
			"usage": map[string]any{
				"prompt_tokens":     10,
				"completion_tokens": 5,
				"total_tokens":      15,
			},
		})
		writeSSEDone(t, w)
	}))
	defer server.Close()

	var buf bytes.Buffer
	client := NewOpenAIClient(server.URL, "token", "model")
	logger := logging.New(&buf, true, false)
	logger.SetShowReasoning(true)
	client.SetLogger(logger)
	sec := logger.OpenReasoningSection(logging.ProgressInfo{AgentRole: "review"})

	for range 2 {
		if _, err := client.Review(context.Background(), &ReviewRequest{
			SystemPrompt:  "system",
			UserContent:   "user",
			ReasoningSink: sec,
		}); err != nil {
			t.Fatal(err)
		}
	}
	sec.End()

	got := buf.String()
	for _, want := range []string{"reasoning 1\n", "reasoning 2\n"} {
		if !strings.Contains(got, want) {
			t.Fatalf("reasoning delta %q missing: %q", want, got)
		}
	}
	if strings.Count(got, "Reasoning for review...") != 1 {
		t.Fatalf("external sink should be ended only once by its owner: %q", got)
	}
}

func TestClientReviewDoesNotStreamReasoningWithoutFlag(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-1",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{
				{
					"index": 0,
					"delta": map[string]any{
						"reasoning_content": "Thinking through the diff.",
					},
				},
			},
		})
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-2",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{
				{
					"index": 0,
					"delta": map[string]any{
						"content": `{"findings":[],"overall_correctness":"patch is correct","overall_explanation":"summary","overall_confidence_score":0.9}`,
					},
				},
			},
		})
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-3",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{},
			"usage": map[string]any{
				"prompt_tokens":     10,
				"completion_tokens": 5,
				"total_tokens":      15,
			},
		})
		writeSSEDone(t, w)
	}))
	defer server.Close()

	var buf bytes.Buffer
	client := NewOpenAIClient(server.URL, "token", "model")
	client.SetLogger(logging.New(&buf, true, false))

	if _, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  "user",
	}); err != nil {
		t.Fatal(err)
	}

	got := buf.String()
	if strings.Contains(got, "Reasoning...\n") {
		t.Fatalf("reasoning banner should be hidden: %q", got)
	}
	if strings.Contains(got, "Thinking through the diff.") {
		t.Fatalf("reasoning delta should be hidden: %q", got)
	}
}

func TestClientReviewLogsToolCallOnlyRawResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-1",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{
				{
					"index": 0,
					"delta": map[string]any{
						"tool_calls": []map[string]any{
							{
								"index": 0,
								"id":    "call_1",
								"type":  "function",
								"function": map[string]any{
									"name":      "inspect_file",
									"arguments": "{\"path\":\"extra.go\"}",
								},
							},
						},
					},
				},
			},
		})
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-2",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{},
			"usage": map[string]any{
				"prompt_tokens":     10,
				"completion_tokens": 5,
				"total_tokens":      15,
			},
		})
		writeSSEDone(t, w)
	}))
	defer server.Close()

	var buf bytes.Buffer
	client := NewOpenAIClient(server.URL, "token", "model")
	client.SetLogger(logging.New(&buf, true, false))

	if _, err := client.Review(context.Background(), &ReviewRequest{
		Messages: []Message{
			{Role: "system", Content: "system"},
			{Role: "user", Content: "user"},
		},
		Tools: []ToolDefinition{
			{
				Name:        "inspect_file",
				Description: "Retrieve a file",
				Parameters:  json.RawMessage(`{"type":"object"}`),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	got := buf.String()
	if !strings.Contains(got, "LLM raw model response:") {
		t.Fatalf("missing raw response banner: %q", got)
	}
	if !strings.Contains(got, "\"content\": \"\"") {
		t.Fatalf("raw response should include content field even when empty: %q", got)
	}
	if !strings.Contains(got, "\"tool_calls\": [") {
		t.Fatalf("raw response should include tool calls: %q", got)
	}
	if !strings.Contains(got, "\"usage\": {") {
		t.Fatalf("raw response should include usage: %q", got)
	}
	if !strings.Contains(got, "\"saw_tool_calls\": true") {
		t.Fatalf("raw response should include saw_tool_calls: %q", got)
	}
	if strings.Contains(got, "(empty)") {
		t.Fatalf("raw response should not print empty for tool calls: %q", got)
	}
}

func TestClientReviewReturnsErrInvalidJSONOnParseFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-1",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{
				{
					"index": 0,
					"delta": map[string]any{
						"content": "not valid review json",
					},
				},
			},
		})
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-2",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{},
			"usage": map[string]any{
				"prompt_tokens":     7,
				"completion_tokens": 3,
				"total_tokens":      10,
			},
		})
		writeSSEDone(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	resp, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  "user",
	})
	if resp != nil {
		t.Fatalf("expected nil response, got %+v", resp)
	}
	if !errors.Is(err, ErrInvalidJSON) {
		t.Fatalf("expected ErrInvalidJSON, got %v", err)
	}
}

func TestClientReviewParsesJSONWrappedInProse(t *testing.T) {
	wrapped := "Sure! Here's my review:\n\n" +
		`{"findings":[],"overall_correctness":"patch is correct","overall_explanation":"looks fine","overall_confidence_score":0.42}` +
		"\n\nLet me know if you need anything else."
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-1",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{
				{
					"index": 0,
					"delta": map[string]any{
						"content": wrapped,
					},
				},
			},
		})
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-2",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{},
			"usage": map[string]any{
				"prompt_tokens":     7,
				"completion_tokens": 3,
				"total_tokens":      10,
			},
		})
		writeSSEDone(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	resp, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  "user",
	})
	if err != nil {
		t.Fatalf("expected lenient parse to succeed, got %v", err)
	}
	if resp.OverallCorrectness != "patch is correct" {
		t.Fatalf("overall_correctness = %q", resp.OverallCorrectness)
	}
	if resp.OverallExplanation != "looks fine" {
		t.Fatalf("overall_explanation = %q", resp.OverallExplanation)
	}
	if resp.OverallConfidenceScore != 0.42 {
		t.Fatalf("overall_confidence_score = %v", resp.OverallConfidenceScore)
	}
}

func TestClientReviewReportsMissingFields(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-1",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{
				{
					"index": 0,
					"delta": map[string]any{
						"content": `{"findings":[]}`,
					},
				},
			},
		})
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-2",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{},
			"usage": map[string]any{
				"prompt_tokens":     7,
				"completion_tokens": 3,
				"total_tokens":      10,
			},
		})
		writeSSEDone(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	_, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  "user",
	})
	if err == nil {
		t.Fatal("expected error for missing required fields")
	}
	if !errors.Is(err, ErrInvalidJSON) {
		t.Fatalf("expected ErrInvalidJSON, got %v", err)
	}
	var invalidResp *InvalidResponseError
	if !errors.As(err, &invalidResp) {
		t.Fatalf("expected *InvalidResponseError, got %T", err)
	}
	if invalidResp.RawContent != `{"findings":[]}` {
		t.Fatalf("raw content = %q", invalidResp.RawContent)
	}
	hasField := func(name string) bool {
		for _, f := range invalidResp.MissingFields {
			if strings.HasPrefix(f, name) {
				return true
			}
		}
		return false
	}
	for _, want := range []string{"overall_correctness", "overall_explanation", "overall_confidence_score"} {
		if !hasField(want) {
			t.Fatalf("missing field %q not reported, got %v", want, invalidResp.MissingFields)
		}
	}
}

func TestClientReviewRejectsEmptyNormalizedBaseURL(t *testing.T) {
	for _, baseURL := range []string{"", "   ", " /// "} {
		client := NewOpenAIClient(baseURL, "token", "model")
		client.transport.base = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			t.Errorf("base URL %q sent a request to %s", baseURL, req.URL.Host)
			return nil, errors.New("unexpected request")
		})
		_, err := client.Review(t.Context(), &ReviewRequest{UserContent: "private diff"})
		if err == nil || !strings.Contains(err.Error(), "base URL") {
			t.Errorf("base URL %q: got %v, want missing base URL error", baseURL, err)
		}
	}
}

func TestClientReviewEmptyErrorBodyReportsStatusOnce(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()
	client := NewOpenAIClient(server.URL, "token", "model")
	_, err := client.Review(t.Context(), &ReviewRequest{UserContent: "user"})
	if err == nil || err.Error() != "llm: api returned 400 Bad Request" {
		t.Fatalf("unexpected provider error: %v", err)
	}
}

func TestClientReviewReportsPlainTextHTTPErrorBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		if _, err := w.Write([]byte("404 page not found\n")); err != nil {
			t.Fatalf("write error body: %v", err)
		}
	}))
	defer server.Close()

	var logs bytes.Buffer
	client := NewOpenAIClient(server.URL, "token", "missing-model")
	client.SetLogger(logging.New(&logs, true, false))

	_, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  "user",
	})
	if err == nil {
		t.Fatal("expected error")
	}

	if got, want := err.Error(), "llm: api returned 404 Not Found: 404 page not found"; got != want {
		t.Fatalf("error = %q, want %q", got, want)
	}
	if strings.Contains(err.Error(), "invalid character") {
		t.Fatalf("error should not expose SDK JSON parse failure: %q", err)
	}
	gotLogs := logs.String()
	if strings.Contains(gotLogs, "invalid character") {
		t.Fatalf("logs should not expose SDK JSON parse failure:\n%s", gotLogs)
	}
	if !strings.Contains(gotLogs, "LLM raw response body:") || !strings.Contains(gotLogs, "404 page not found") {
		t.Fatalf("logs should include provider response body:\n%s", gotLogs)
	}
}

func TestClientReviewNeverDisplaysRawProviderJSON(t *testing.T) {
	for _, body := range []string{
		`{"input":"private echo","detail":"invalid parameter"}`,
		"\uFEFF " + `{"input":"private echo","detail":"invalid parameter"}`,
		`{"input":"private echo` + strings.Repeat("x", 64<<10) + `","detail":"invalid parameter"}`,
		`{"input":"private echo`,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, body)
		}))
		client := NewOpenAIClient(server.URL, "token", "model")
		var logs bytes.Buffer
		logger := logging.New(&logs, true, false)
		logger.SetShowProgress(true)
		client.SetLogger(logger)
		_, err := client.Review(t.Context(), &ReviewRequest{SystemPrompt: "system", UserContent: "user"})
		server.Close()
		if err == nil || !strings.Contains(err.Error(), "400 Bad Request") ||
			strings.Contains(err.Error(), "private echo") || strings.Contains(logs.String(), "private echo") {
			t.Errorf("unsafe or missing diagnostic for %d-byte response", len(body))
		}
	}
}

func TestClientReviewDoesNotRetryJSONErrorOnHTTP200(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"error":{"message":"private invalid parameter"}}`+"\n")
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	client.retrier.InitialBackoff = time.Millisecond
	client.retrier.MaxBackoff = time.Millisecond
	_, err := client.Review(t.Context(), &ReviewRequest{UserContent: "user"})
	provider, ok := errors.AsType[*openai.StreamError](err)
	if !ok || provider.Message != "private invalid parameter" || strings.Contains(err.Error(), "private") {
		t.Fatalf("expected a redacted provider error, got %v", err)
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("attempts = %d, want 1", got)
	}
}

func TestClientReviewReportsProviderDetailWithoutOtherFields(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"detail":"invalid parameter","input":"echoed prompt"}`)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	_, err := client.Review(t.Context(), &ReviewRequest{SystemPrompt: "system", UserContent: "user"})
	if err == nil || err.Error() != "llm: api returned 400 Bad Request: invalid parameter" {
		t.Fatalf("unexpected provider error: %v", err)
	}
}

func TestFallbackReasoningEfforts(t *testing.T) {
	tests := []struct {
		name   string
		effort string
		want   []string
	}{
		{name: "known", effort: "high", want: []string{"medium", "low", "minimal", "none", "off"}},
		{name: "empty", effort: "", want: []string{"low", "minimal", "none", "off"}},
		{name: "unknown", effort: "provider-max", want: []string{"low", "minimal", "none", "off"}},
		{name: "case insensitive", effort: "XHIGH", want: []string{"high", "medium", "low", "minimal", "none", "off"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := fallbackReasoningEfforts(tt.effort)
			if strings.Join(got, ",") != strings.Join(tt.want, ",") {
				t.Fatalf("fallbackReasoningEfforts(%q) = %v, want %v", tt.effort, got, tt.want)
			}
		})
	}
}

func TestLowerReasoningEfforts(t *testing.T) {
	tests := []struct {
		name   string
		effort string
		want   []string
	}{
		{name: "high", effort: "high", want: []string{"medium", "low", "minimal", "none", "off"}},
		{name: "medium", effort: "medium", want: []string{"low", "minimal", "none", "off"}},
		{name: "none", effort: "none", want: []string{"off"}},
		{name: "off", effort: "off", want: []string{}},
		{name: "empty", effort: "", want: []string{"low", "minimal", "none", "off"}},
		{name: "unknown", effort: "provider-max", want: []string{"low", "minimal", "none", "off"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := LowerReasoningEfforts(tt.effort)
			if strings.Join(got, ",") != strings.Join(tt.want, ",") {
				t.Fatalf("LowerReasoningEfforts(%q) = %v, want %v", tt.effort, got, tt.want)
			}
		})
	}
}

func TestUrgentReasoningEffortsStartLow(t *testing.T) {
	tests := []struct {
		name    string
		effort  string
		allowed []string
		want    []string
	}{
		{name: "unknown support tries lowest first", effort: "high", want: []string{"off", "none", "minimal", "low", "medium", "high"}},
		{name: "allowed support filters", effort: "high", allowed: []string{"medium", "low"}, want: []string{"low", "medium"}},
		{name: "custom effort kept as fallback", effort: "provider-high", want: []string{"off", "none", "minimal", "low", "provider-high"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var allowed map[string]struct{}
			if tt.allowed != nil {
				allowed = map[string]struct{}{}
				for _, effort := range tt.allowed {
					allowed[effort] = struct{}{}
				}
			}
			got := urgentReasoningEfforts(tt.effort, allowed)
			if strings.Join(got, ",") != strings.Join(tt.want, ",") {
				t.Fatalf("urgentReasoningEfforts(%q) = %v, want %v", tt.effort, got, tt.want)
			}
		})
	}
}

func TestKnownReasoningEfforts(t *testing.T) {
	want := []string{"max", "xhigh", "high", "medium", "low", "minimal", "none", "off"}
	got := KnownReasoningEfforts()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("KnownReasoningEfforts() = %v, want %v", got, want)
	}
	got[0] = "changed"
	if KnownReasoningEfforts()[0] != "max" {
		t.Fatal("KnownReasoningEfforts should return a copy")
	}
}

// An attempt that the ladder moves to another effort must carry the settings of
// that effort, not those the request was built with: thinking off takes other
// sampling and, for some models, a switch in the extra body.
func TestClientReviewFallbackUsesSettingsOfTheEffort(t *testing.T) {
	type sent struct {
		effort      string
		temperature any
		kwargs      any
	}
	var requests []sent
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		effort, _ := payload["reasoning_effort"].(string)
		requests = append(requests, sent{effort: effort, temperature: payload["temperature"], kwargs: payload["chat_template_kwargs"]})
		delta, finish := map[string]any{"reasoning_content": "thinking"}, "length"
		if effort == "none" {
			delta, finish = map[string]any{"content": "done"}, "stop"
		}
		writeSSEChunk(t, w, map[string]any{
			"id": "chunk-1", "object": "chat.completion.chunk", "created": 1, "model": "model",
			"choices": []map[string]any{{"index": 0, "delta": delta}},
		})
		writeSSEChunk(t, w, map[string]any{
			"id": "chunk-2", "object": "chat.completion.chunk", "created": 1, "model": "model",
			"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": finish}},
		})
		writeSSEDone(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	client.retrier.MaxRetries = 0
	client.SetAllowedReasoningEfforts([]string{"none"})
	thinkingOff := map[string]any{"chat_template_kwargs": map[string]any{"enable_thinking": false}}
	resp, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:    "system",
		UserContent:     "user",
		SchemaKind:      SchemaKindText,
		ReasoningEffort: "high",
		Temperature:     new(1.0),
		EffortSettings: func(effort string) (RequestSettings, bool) {
			if effort != "none" {
				return RequestSettings{}, false
			}
			return RequestSettings{Temperature: new(0.7), ExtraBody: thinkingOff}, true
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.ReasoningEffort != "none" {
		t.Fatalf("response effort = %q, want none", resp.ReasoningEffort)
	}
	want := []sent{
		{effort: "high", temperature: 1.0},
		{effort: "none", temperature: 0.7, kwargs: thinkingOff["chat_template_kwargs"]},
	}
	if !reflect.DeepEqual(requests, want) {
		t.Fatalf("requests = %+v, want %+v", requests, want)
	}
}

func TestClientReviewFiltersFallbackReasoningEfforts(t *testing.T) {
	var efforts []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		effort, _ := payload["reasoning_effort"].(string)
		efforts = append(efforts, effort)
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-1",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{{
				"index": 0,
				"delta": map[string]any{"reasoning_content": "thinking"},
			}},
		})
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-2",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{{
				"index":         0,
				"delta":         map[string]any{},
				"finish_reason": "length",
			}},
		})
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-3",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{},
			"usage": map[string]any{
				"prompt_tokens":     10,
				"completion_tokens": 5,
				"total_tokens":      15,
			},
		})
		writeSSEDone(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	client.retrier.MaxRetries = 0
	client.SetAllowedReasoningEfforts([]string{"minimal"})
	_, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:    "system",
		UserContent:     "user",
		ReasoningEffort: "high",
	})
	if err == nil {
		t.Fatal("expected budget error after filtered fallback")
	}
	want := []string{"high", "minimal"}
	if strings.Join(efforts, ",") != strings.Join(want, ",") {
		t.Fatalf("efforts = %v, want %v", efforts, want)
	}
}

func TestCloneReviewRequestIsolatesReferenceFields(t *testing.T) {
	maxTokens := 10
	temperature := 0.25
	topP := 0.9
	topK := 40
	presencePenalty := 0.1
	req := &ReviewRequest{
		Messages: []Message{
			{
				Role:    "assistant",
				Content: "original content",
				ToolCalls: []ToolCall{
					{ID: "call-1", Name: "inspect_file", Arguments: `{"path":"a.go"}`},
				},
			},
		},
		NoToolsMessages: []Message{
			{
				Role:    "assistant",
				Content: "original no-tools content",
				ToolCalls: []ToolCall{
					{ID: "call-nt", Name: "inspect_file", Arguments: `{"path":"nt.go"}`},
				},
			},
		},
		Tools: []ToolDefinition{
			{
				Name:       "inspect_file",
				Parameters: json.RawMessage(`{"type":"object"}`),
			},
		},
		Schema:          json.RawMessage(`{"type":"object"}`),
		MaxTokens:       &maxTokens,
		Temperature:     &temperature,
		TopP:            &topP,
		TopK:            &topK,
		PresencePenalty: &presencePenalty,
		ExtraBody: map[string]any{
			"nested": map[string]any{"value": "original"},
			"list":   []any{"original"},
			"raw":    json.RawMessage(`{"value":"original"}`),
			"bytes":  []byte("original"),
		},
	}

	cloned := cloneReviewRequest(req)
	cloned.Messages[0].Content = "changed content"
	cloned.Messages[0].ToolCalls[0].Arguments = `{"path":"b.go"}`
	cloned.NoToolsMessages[0].Content = "changed no-tools content"
	cloned.NoToolsMessages[0].ToolCalls[0].Arguments = `{"path":"changed-nt.go"}`
	cloned.Tools[0].Parameters[0] = '['
	cloned.Schema[0] = '['
	*cloned.MaxTokens = 20
	*cloned.Temperature = 0.5
	*cloned.TopP = 0.7
	*cloned.TopK = 10
	*cloned.PresencePenalty = 0.2
	cloned.ExtraBody["nested"].(map[string]any)["value"] = "changed"
	cloned.ExtraBody["list"].([]any)[0] = "changed"
	cloned.ExtraBody["raw"].(json.RawMessage)[0] = '['
	cloned.ExtraBody["bytes"].([]byte)[0] = 'X'

	if req.Messages[0].Content != "original content" {
		t.Fatalf("message content was mutated: %q", req.Messages[0].Content)
	}
	if req.Messages[0].ToolCalls[0].Arguments != `{"path":"a.go"}` {
		t.Fatalf("tool call arguments were mutated: %q", req.Messages[0].ToolCalls[0].Arguments)
	}
	if req.NoToolsMessages[0].Content != "original no-tools content" {
		t.Fatalf("no-tools message content was mutated: %q", req.NoToolsMessages[0].Content)
	}
	if req.NoToolsMessages[0].ToolCalls[0].Arguments != `{"path":"nt.go"}` {
		t.Fatalf("no-tools tool call arguments were mutated: %q", req.NoToolsMessages[0].ToolCalls[0].Arguments)
	}
	if got, want := string(req.Tools[0].Parameters), `{"type":"object"}`; got != want {
		t.Fatalf("tool parameters = %q, want %q", got, want)
	}
	if got, want := string(req.Schema), `{"type":"object"}`; got != want {
		t.Fatalf("schema = %q, want %q", got, want)
	}
	if *req.MaxTokens != 10 {
		t.Fatalf("max tokens = %d", *req.MaxTokens)
	}
	if *req.Temperature != 0.25 {
		t.Fatalf("temperature = %f", *req.Temperature)
	}
	if *req.TopP != 0.9 {
		t.Fatalf("top_p = %f", *req.TopP)
	}
	if *req.TopK != 40 {
		t.Fatalf("top_k = %d", *req.TopK)
	}
	if *req.PresencePenalty != 0.1 {
		t.Fatalf("presence_penalty = %f", *req.PresencePenalty)
	}
	if got := req.ExtraBody["nested"].(map[string]any)["value"]; got != "original" {
		t.Fatalf("nested extra body = %v", got)
	}
	if got := req.ExtraBody["list"].([]any)[0]; got != "original" {
		t.Fatalf("extra body list = %v", got)
	}
	if got, want := string(req.ExtraBody["raw"].(json.RawMessage)), `{"value":"original"}`; got != want {
		t.Fatalf("extra body raw = %q, want %q", got, want)
	}
	if got, want := string(req.ExtraBody["bytes"].([]byte)), "original"; got != want {
		t.Fatalf("extra body bytes = %q, want %q", got, want)
	}
}

func TestClientReviewFallsBackAfterReasoningBudgetExhausted(t *testing.T) {
	var efforts []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		effort, _ := payload["reasoning_effort"].(string)
		efforts = append(efforts, effort)
		if len(efforts) == 1 {
			writeReasoningLengthSSE(t, w)
			return
		}
		writeValidReviewSSE(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	resp, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:    "system",
		UserContent:     "user",
		ReasoningEffort: "high",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(efforts, ","), "high,medium"; got != want {
		t.Fatalf("reasoning efforts = %s, want %s", got, want)
	}
	if resp.ReasoningEffort != "medium" {
		t.Fatalf("effective reasoning effort = %q", resp.ReasoningEffort)
	}
}

// repeatedChunkBody returns a stream body that fails mid-stream with the
// LiteLLM repeated-chunk marker.
func repeatedChunkBody() io.ReadCloser {
	return &errorAfterReader{
		reader: bytes.NewReader(nil),
		err:    errors.New("error, litellm.MidStreamFallbackError: litellm.InternalServerError: The model is repeating the same chunk = loop loop loop.. Received Model Group=Qwen3.5"),
	}
}

// A persistent output repeat falls back to the lower-effort ladder after the
// single same-effort retry.
func TestClientReviewOutputLoopFallsBackToLowerEffortAfterSameEffortRetry(t *testing.T) {
	var efforts []string
	client := NewOpenAIClient("http://example.test", "token", "model")
	client.transport.base = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var payload map[string]any
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if err := req.Body.Close(); err != nil {
			t.Fatalf("close request body: %v", err)
		}
		effort, _ := payload["reasoning_effort"].(string)
		efforts = append(efforts, effort)

		var body io.ReadCloser
		if len(efforts) <= 2 {
			body = repeatedChunkBody()
		} else {
			body = io.NopCloser(strings.NewReader(validReviewStream(t)))
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       body,
			Request:    req,
		}, nil
	})

	resp, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:    "system",
		UserContent:     "user",
		ReasoningEffort: "high",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(efforts, ","), "high,high,medium"; got != want {
		t.Fatalf("reasoning efforts = %s, want %s", got, want)
	}
	if resp.ReasoningEffort != "medium" {
		t.Fatalf("effective reasoning effort = %q", resp.ReasoningEffort)
	}
}

// With reasoning disabled and no fallback ladder, the same-effort retry is the
// only recovery; a persistent repeat surfaces as OutputLoopDetectedError after
// exactly two attempts instead of giving up without retrying at all.
func TestClientReviewOutputLoopAtEffortNoneRetriesSameEffortOnce(t *testing.T) {
	var efforts []string
	client := NewOpenAIClient("http://example.test", "token", "model")
	client.transport.base = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var payload map[string]any
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if err := req.Body.Close(); err != nil {
			t.Fatalf("close request body: %v", err)
		}
		effort, _ := payload["reasoning_effort"].(string)
		efforts = append(efforts, effort)
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       repeatedChunkBody(),
			Request:    req,
		}, nil
	})

	_, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:                   "system",
		UserContent:                    "user",
		ReasoningEffort:                "none",
		DisableReasoningEffortFallback: true,
	})
	var outErr *OutputLoopDetectedError
	if !errors.As(err, &outErr) {
		t.Fatalf("err = %T (%v), want *OutputLoopDetectedError", err, err)
	}
	if got, want := strings.Join(efforts, ","), "none,none"; got != want {
		t.Fatalf("reasoning efforts = %s, want %s", got, want)
	}
	if outErr.ReasoningEffort != "none" {
		t.Fatalf("error effort = %q, want none", outErr.ReasoningEffort)
	}
}

func TestClientReviewFallsBackAfterReasoningTimeout(t *testing.T) {
	var efforts []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		effort, _ := payload["reasoning_effort"].(string)
		efforts = append(efforts, effort)
		if len(efforts) == 1 {
			writeSSEChunk(t, w, map[string]any{
				"id":      "chunk-1",
				"object":  "chat.completion.chunk",
				"created": 1,
				"model":   "model",
				"choices": []map[string]any{
					{
						"index": 0,
						"delta": map[string]any{
							"reasoning_content": "thinking",
						},
					},
				},
			})
			<-r.Context().Done()
			return
		}
		writeValidReviewSSE(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	resp, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:    "system",
		UserContent:     "user",
		ReasoningEffort: "high",
		MaxReasoning:    20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(efforts, ","), "high,medium"; got != want {
		t.Fatalf("reasoning efforts = %s, want %s", got, want)
	}
	if resp.ReasoningEffort != "medium" {
		t.Fatalf("effective reasoning effort = %q", resp.ReasoningEffort)
	}
}

func TestClientReviewFallsBackAfterFuzzyReasoningLoop(t *testing.T) {
	var userMessages []string
	var efforts []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		effort, _ := payload["reasoning_effort"].(string)
		efforts = append(efforts, effort)
		messages, ok := payload["messages"].([]any)
		if !ok {
			t.Fatalf("messages missing or wrong type: %#v", payload["messages"])
		}
		lastUser := ""
		for _, raw := range messages {
			msg, ok := raw.(map[string]any)
			if !ok {
				t.Fatalf("message has wrong type: %#v", raw)
			}
			if msg["role"] == "user" {
				lastUser, _ = msg["content"].(string)
			}
		}
		userMessages = append(userMessages, lastUser)

		if len(efforts) == 1 {
			writeFuzzyLoopReasoningSSE(t, w)
			<-r.Context().Done()
			return
		}
		writeValidReviewSSE(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	resp, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:    "system",
		UserContent:     "user",
		ReasoningEffort: "high",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(efforts, ","), "high,medium"; got != want {
		t.Fatalf("reasoning efforts = %s, want %s", got, want)
	}
	if resp.ReasoningEffort != "medium" {
		t.Fatalf("effective reasoning effort = %q", resp.ReasoningEffort)
	}
	if len(userMessages) != 2 {
		t.Fatalf("user messages = %d, want 2", len(userMessages))
	}
	if strings.Contains(userMessages[0], reasoningRetryHint(true)) {
		t.Fatalf("first request should not include loop retry hint: %q", userMessages[0])
	}
	if !strings.Contains(userMessages[1], reasoningRetryHint(true)) {
		t.Fatalf("retry request missing loop retry hint: %q", userMessages[1])
	}
}

func TestClientReviewToleratesFewRepeatedReasoningLines(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		for range 5 {
			writeSSEChunk(t, w, map[string]any{
				"id":      "chunk-reasoning",
				"object":  "chat.completion.chunk",
				"created": 1,
				"model":   "model",
				"choices": []map[string]any{
					{
						"index": 0,
						"delta": map[string]any{"reasoning_content": "same thought\n"},
					},
				},
			})
		}
		writeValidReviewSSE(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	_, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:    "system",
		UserContent:     "user",
		ReasoningEffort: "high",
	})
	if err != nil {
		t.Fatal(err)
	}
	if requests != 1 {
		t.Fatalf("requests = %d, want 1", requests)
	}
}

func TestClientReviewAddsConciseReasoningHintAfterBudgetExhaustion(t *testing.T) {
	var userMessages []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		messages, ok := payload["messages"].([]any)
		if !ok {
			t.Fatalf("messages missing or wrong type: %#v", payload["messages"])
		}
		lastUser := ""
		for _, raw := range messages {
			msg, ok := raw.(map[string]any)
			if !ok {
				t.Fatalf("message has wrong type: %#v", raw)
			}
			if msg["role"] == "user" {
				lastUser, _ = msg["content"].(string)
			}
		}
		userMessages = append(userMessages, lastUser)

		effort, _ := payload["reasoning_effort"].(string)
		if effort == "high" {
			writeReasoningLengthSSE(t, w)
			return
		}
		if effort != "medium" {
			t.Fatalf("unexpected effort %q", effort)
		}
		writeValidReviewSSE(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	_, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:    "system",
		UserContent:     "user",
		ReasoningEffort: "high",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(userMessages) != 2 {
		t.Fatalf("user messages = %d, want 2", len(userMessages))
	}
	if strings.Contains(userMessages[0], reasoningRetryHint(false)) {
		t.Fatalf("first request should not include retry hint: %q", userMessages[0])
	}
	if !strings.Contains(userMessages[1], reasoningRetryHint(false)) {
		t.Fatalf("retry request missing retry hint: %q", userMessages[1])
	}
}

func TestClientReviewAddsConciseReasoningHintAfterSyntheticUserMessage(t *testing.T) {
	var retryMessages []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		effort, _ := payload["reasoning_effort"].(string)
		if effort == "high" {
			writeReasoningLengthSSE(t, w)
			return
		}
		if effort != "medium" {
			t.Fatalf("unexpected effort %q", effort)
		}
		rawMessages, ok := payload["messages"].([]any)
		if !ok {
			t.Fatalf("messages missing or wrong type: %#v", payload["messages"])
		}
		retryMessages = make([]map[string]any, 0, len(rawMessages))
		for _, raw := range rawMessages {
			msg, ok := raw.(map[string]any)
			if !ok {
				t.Fatalf("message has wrong type: %#v", raw)
			}
			retryMessages = append(retryMessages, msg)
		}
		writeValidReviewSSE(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	_, err := client.Review(context.Background(), &ReviewRequest{
		Messages: []Message{
			{Role: "system", Content: "system"},
			{Role: "user", Content: "original review request"},
			{Role: "assistant", Content: "tool call"},
			{Role: "user", Content: "synthetic tool followup"},
		},
		ReasoningEffort: "high",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(retryMessages) != 5 {
		t.Fatalf("retry messages = %d, want 5", len(retryMessages))
	}
	originalUser, _ := retryMessages[1]["content"].(string)
	if strings.Contains(originalUser, reasoningRetryHint(false)) {
		t.Fatalf("original user message should not include retry hint: %q", originalUser)
	}
	syntheticUser, _ := retryMessages[3]["content"].(string)
	if syntheticUser != "synthetic tool followup" {
		t.Fatalf("synthetic user message should not include retry hint: %q", syntheticUser)
	}
	hintUser, _ := retryMessages[4]["content"].(string)
	if hintUser != reasoningRetryHint(false) {
		t.Fatalf("retry hint message = %q, want %q", hintUser, reasoningRetryHint(false))
	}
}

func TestClientReviewTreatsReasoningOnlyPeerInternalStreamErrorAsBudgetExhausted(t *testing.T) {
	var efforts []string
	client := NewOpenAIClient("http://example.test", "token", "model")
	client.transport.base = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var payload map[string]any
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if err := req.Body.Close(); err != nil {
			t.Fatalf("close request body: %v", err)
		}
		effort, _ := payload["reasoning_effort"].(string)
		efforts = append(efforts, effort)

		var body io.ReadCloser
		if len(efforts) == 1 {
			body = &errorAfterReader{
				reader: bytes.NewReader([]byte(sseChunk(t, map[string]any{
					"id":      "chunk-1",
					"object":  "chat.completion.chunk",
					"created": 1,
					"model":   "model",
					"choices": []map[string]any{
						{
							"index": 0,
							"delta": map[string]any{
								"reasoning_content": "thinking",
							},
						},
					},
				}))),
				err: errors.New("stream error: stream ID 5; INTERNAL_ERROR; received from peer"),
			}
		} else {
			body = io.NopCloser(strings.NewReader(validReviewStream(t)))
		}

		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       body,
			Request:    req,
		}, nil
	})

	resp, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:    "system",
		UserContent:     "user",
		ReasoningEffort: "high",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(efforts, ","), "high,medium"; got != want {
		t.Fatalf("reasoning efforts = %s, want %s", got, want)
	}
	if resp.ReasoningEffort != "medium" {
		t.Fatalf("effective reasoning effort = %q", resp.ReasoningEffort)
	}
}

func TestClientReviewRetriesRepeatedOutputChunkAtSameEffort(t *testing.T) {
	t.Run("transport error", func(t *testing.T) {
		testRepeatedOutputChunkRetry(t, &errorAfterReader{
			reader: bytes.NewReader(nil),
			err:    errors.New("error, litellm.MidStreamFallbackError: litellm.InternalServerError: The model is repeating the same chunk = \n\n\n\n.. Received Model Group=Qwen3.5-122B-A10B-FP8\nAvailable Model Group Fallbacks=None"),
		})
	})
	t.Run("SSE error ending in newlines", func(t *testing.T) {
		body := sseChunk(t, map[string]any{
			"error": map[string]string{"message": "The model is repeating the same chunk = \n\n\n"},
		})
		testRepeatedOutputChunkRetry(t, io.NopCloser(strings.NewReader(body)))
	})
}

func testRepeatedOutputChunkRetry(t *testing.T, firstBody io.ReadCloser) {
	t.Helper()
	var efforts []string
	client := NewOpenAIClient("http://example.test", "token", "model")
	client.transport.base = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var payload map[string]any
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if err := req.Body.Close(); err != nil {
			t.Fatalf("close request body: %v", err)
		}
		effort, _ := payload["reasoning_effort"].(string)
		efforts = append(efforts, effort)

		body := firstBody
		if len(efforts) > 1 {
			body = io.NopCloser(strings.NewReader(validReviewStream(t)))
		}

		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       body,
			Request:    req,
		}, nil
	})

	resp, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:    "system",
		UserContent:     "user",
		ReasoningEffort: "high",
	})
	if err != nil {
		t.Fatal(err)
	}
	// A repeated output chunk is a transient serving fault, not a reasoning
	// loop: the first recovery is a byte-identical retry at the SAME effort.
	if got, want := strings.Join(efforts, ","), "high,high"; got != want {
		t.Fatalf("reasoning efforts = %s, want %s", got, want)
	}
	if resp.ReasoningEffort != "high" {
		t.Fatalf("effective reasoning effort = %q", resp.ReasoningEffort)
	}
}

func TestClientReviewNoToolsFallbackInvalidJSONIncludesMetadata(t *testing.T) {
	var attempts []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		effort, _ := payload["reasoning_effort"].(string)
		hasTools := false
		if tools, ok := payload["tools"].([]any); ok && len(tools) > 0 {
			hasTools = true
		}
		attempts = append(attempts, fmt.Sprintf("%s:%t", effort, hasTools))
		if effort == "off" && !hasTools {
			writeSSEChunk(t, w, map[string]any{
				"id":      "chunk-1",
				"object":  "chat.completion.chunk",
				"created": 1,
				"model":   "model",
				"choices": []map[string]any{{"index": 0, "delta": map[string]any{"content": "not json"}}},
			})
			writeSSEChunk(t, w, map[string]any{
				"id":      "chunk-2",
				"object":  "chat.completion.chunk",
				"created": 1,
				"model":   "model",
				"choices": []map[string]any{},
				"usage": map[string]any{
					"prompt_tokens":     1,
					"completion_tokens": 1,
					"total_tokens":      2,
				},
			})
			writeSSEDone(t, w)
			return
		}
		if effort == "low" {
			w.WriteHeader(http.StatusBadRequest)
			if _, err := w.Write([]byte("Failed to deserialize the JSON body into the target type: unknown variant `low`, expected one of `medium`, `high`")); err != nil {
				t.Fatalf("write error: %v", err)
			}
			return
		}
		writeReasoningLengthSSE(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	_, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:    "system",
		UserContent:     "user",
		ReasoningEffort: "high",
		Tools: []ToolDefinition{
			{
				Name:        "inspect_file",
				Description: "Retrieve a file",
				Parameters:  json.RawMessage(`{"type":"object"}`),
			},
		},
		ParallelToolCalls: true,
	})
	var invalidResp *InvalidResponseError
	if !errors.As(err, &invalidResp) {
		t.Fatalf("expected InvalidResponseError, got %T: %v", err, err)
	}
	if got, want := strings.Join(attempts, ","), "high:true,medium:true,low:true,minimal:true,none:true,off:true,off:false"; got != want {
		t.Fatalf("attempts = %s, want %s", got, want)
	}
	if invalidResp.ReasoningEffort != "off" {
		t.Fatalf("invalid response reasoning effort = %q", invalidResp.ReasoningEffort)
	}
	if !invalidResp.ToolsOmitted {
		t.Fatal("expected invalid response to record omitted tools")
	}
}

func TestClientReviewRetriesLastBudgetExhaustedEffortWithoutToolsAfterFallbacks(t *testing.T) {
	var attempts []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		effort, _ := payload["reasoning_effort"].(string)
		hasTools := false
		if tools, ok := payload["tools"].([]any); ok && len(tools) > 0 {
			hasTools = true
		}
		attempts = append(attempts, fmt.Sprintf("%s:%t", effort, hasTools))
		if effort == "off" && !hasTools {
			writeValidReviewSSE(t, w)
			return
		}
		if effort == "low" {
			w.WriteHeader(http.StatusBadRequest)
			if _, err := w.Write([]byte("Failed to deserialize the JSON body into the target type: unknown variant `low`, expected one of `medium`, `high`")); err != nil {
				t.Fatalf("write error: %v", err)
			}
			return
		}
		writeReasoningLengthSSE(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	resp, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:    "system",
		UserContent:     "user",
		ReasoningEffort: "high",
		Tools: []ToolDefinition{
			{
				Name:        "inspect_file",
				Description: "Retrieve a file",
				Parameters:  json.RawMessage(`{"type":"object"}`),
			},
		},
		ParallelToolCalls: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(attempts, ","), "high:true,medium:true,low:true,minimal:true,none:true,off:true,off:false"; got != want {
		t.Fatalf("attempts = %s, want %s", got, want)
	}
	if resp.ReasoningEffort != "off" {
		t.Fatalf("effective reasoning effort = %q", resp.ReasoningEffort)
	}
	if !resp.ToolsOmitted {
		t.Fatal("expected response to record omitted tools")
	}
}

func TestClientReviewFallsBackAfterReasoningOnlyEmptyResponse(t *testing.T) {
	var efforts []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		effort, _ := payload["reasoning_effort"].(string)
		efforts = append(efforts, effort)
		if len(efforts) == 1 {
			writeReasoningOnlyStopSSE(t, w)
			return
		}
		writeValidReviewSSE(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	resp, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:    "system",
		UserContent:     "user",
		ReasoningEffort: "high",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(efforts, ","), "high,medium"; got != want {
		t.Fatalf("reasoning efforts = %s, want %s", got, want)
	}
	if resp.ReasoningEffort != "medium" {
		t.Fatalf("effective reasoning effort = %q", resp.ReasoningEffort)
	}
}

func TestClientReviewReasoningOnlyEmptyDoesNotMisclassifyToolCalls(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-1",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{
				{
					"index": 0,
					"delta": map[string]any{
						"reasoning_content": "thinking about which file to inspect",
						"tool_calls": []map[string]any{
							{
								"index": 0,
								"id":    "call_1",
								"type":  "function",
								"function": map[string]any{
									"name":      "inspect_file",
									"arguments": `{"path":"main.go"}`,
								},
							},
						},
					},
					"finish_reason": "tool_calls",
				},
			},
		})
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-2",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{},
			"usage": map[string]any{
				"prompt_tokens":     4,
				"completion_tokens": 2,
				"total_tokens":      6,
			},
		})
		writeSSEDone(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	resp, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:    "system",
		UserContent:     "user",
		ReasoningEffort: "high",
		Tools: []ToolDefinition{
			{
				Name:        "inspect_file",
				Description: "Retrieve a file",
				Parameters:  json.RawMessage(`{"type":"object"}`),
			},
		},
	})
	if err != nil {
		t.Fatalf("reasoning + tool calls must not be treated as empty: %v", err)
	}
	if len(resp.ToolCalls) != 1 {
		t.Fatalf("tool calls = %d, want 1", len(resp.ToolCalls))
	}
}

func TestClientReviewReturnsReasoningOnlyEmptyAfterEffortsExhausted(t *testing.T) {
	var efforts []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		effort, _ := payload["reasoning_effort"].(string)
		efforts = append(efforts, effort)
		writeReasoningOnlyStopSSE(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	_, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:                   "system",
		UserContent:                    "user",
		ReasoningEffort:                "high",
		DisableReasoningEffortFallback: true,
	})
	var emptyErr *ReasoningOnlyEmptyResponseError
	if !errors.As(err, &emptyErr) {
		t.Fatalf("err = %v, want *ReasoningOnlyEmptyResponseError", err)
	}
	if emptyErr.FinishReason != "stop" {
		t.Fatalf("finish reason = %q, want stop", emptyErr.FinishReason)
	}
	if !strings.Contains(err.Error(), `"stop"`) {
		t.Fatalf("error message should surface finish reason: %q", err.Error())
	}
	if got, want := strings.Join(efforts, ","), "high"; got != want {
		t.Fatalf("reasoning efforts = %s, want %s", got, want)
	}
}

func TestClientReviewReasoningOnlyContentFilterStaysTerminal(t *testing.T) {
	var attempts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-1",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{
				{
					"index": 0,
					"delta": map[string]any{
						"reasoning_content": "thinking about the policy",
					},
					"finish_reason": "content_filter",
				},
			},
		})
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-2",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{},
			"usage": map[string]any{
				"prompt_tokens":     4,
				"completion_tokens": 2,
				"total_tokens":      6,
			},
		})
		writeSSEDone(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	_, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:    "system",
		UserContent:     "user",
		ReasoningEffort: "high",
	})
	if err == nil {
		t.Fatal("expected terminal error for content_filter response")
	}
	if _, ok := errors.AsType[*ReasoningOnlyEmptyResponseError](err); ok {
		t.Fatalf("content_filter must not be treated as reasoning-only empty: %v", err)
	}
	if _, ok := errors.AsType[*InvalidResponseError](err); !ok {
		t.Fatalf("err = %v, want *InvalidResponseError", err)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1 (no reasoning-effort retry storm)", attempts)
	}
}

func TestClientReviewReasoningLengthStillBudgetExhausted(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeReasoningLengthSSE(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	_, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:                   "system",
		UserContent:                    "user",
		ReasoningEffort:                "high",
		DisableReasoningEffortFallback: true,
	})
	if _, ok := errors.AsType[*ReasoningBudgetExhaustedError](err); !ok {
		t.Fatalf("err = %v, want *ReasoningBudgetExhaustedError", err)
	}
	if _, ok := errors.AsType[*ReasoningOnlyEmptyResponseError](err); ok {
		t.Fatal("length-finish reasoning-only response must not be a ReasoningOnlyEmptyResponseError")
	}
}

func TestClientReviewRetriesLastReasoningOnlyEmptyEffortWithoutToolsAfterFallbacks(t *testing.T) {
	var attempts []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		effort, _ := payload["reasoning_effort"].(string)
		hasTools := false
		if tools, ok := payload["tools"].([]any); ok && len(tools) > 0 {
			hasTools = true
		}
		attempts = append(attempts, fmt.Sprintf("%s:%t", effort, hasTools))
		if effort == "off" && !hasTools {
			writeValidReviewSSE(t, w)
			return
		}
		writeReasoningOnlyStopSSE(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	resp, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:    "system",
		UserContent:     "user",
		ReasoningEffort: "high",
		Tools: []ToolDefinition{
			{
				Name:        "inspect_file",
				Description: "Retrieve a file",
				Parameters:  json.RawMessage(`{"type":"object"}`),
			},
		},
		ParallelToolCalls: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(attempts, ","), "high:true,medium:true,low:true,minimal:true,none:true,off:true,off:false"; got != want {
		t.Fatalf("attempts = %s, want %s", got, want)
	}
	if resp.ReasoningEffort != "off" {
		t.Fatalf("effective reasoning effort = %q", resp.ReasoningEffort)
	}
	if !resp.ToolsOmitted {
		t.Fatal("expected response to record omitted tools")
	}
}

func TestClientReviewRetriesLastLoopDetectedEffortWithoutToolsAfterFallbacks(t *testing.T) {
	var attempts []struct {
		effort   string
		hasTools bool
		user     string
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		effort, _ := payload["reasoning_effort"].(string)
		hasTools := false
		if tools, ok := payload["tools"].([]any); ok && len(tools) > 0 {
			hasTools = true
		}
		user := ""
		if msgs, ok := payload["messages"].([]any); ok {
			for _, raw := range msgs {
				msg, _ := raw.(map[string]any)
				if msg["role"] == "user" {
					user, _ = msg["content"].(string)
				}
			}
		}
		attempts = append(attempts, struct {
			effort   string
			hasTools bool
			user     string
		}{effort, hasTools, user})
		if effort == "off" && !hasTools {
			writeValidReviewSSE(t, w)
			return
		}
		writeFuzzyLoopReasoningSSE(t, w)
		<-r.Context().Done()
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	resp, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:    "system",
		UserContent:     "user content",
		ReasoningEffort: "high",
		Tools: []ToolDefinition{
			{
				Name:        "inspect_file",
				Description: "Retrieve a file",
				Parameters:  json.RawMessage(`{"type":"object"}`),
			},
		},
		ParallelToolCalls: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := attemptSummary(attempts), "high:true,medium:true,low:true,minimal:true,none:true,off:true,off:false"; got != want {
		t.Fatalf("attempts = %s, want %s", got, want)
	}
	if got := strings.Count(attempts[len(attempts)-1].user, reasoningRetryHint(true)); got != 1 {
		t.Fatalf("no-tools retry loop hint count = %d in %q", got, attempts[len(attempts)-1].user)
	}
	if resp.ReasoningEffort != "off" {
		t.Fatalf("effective reasoning effort = %q", resp.ReasoningEffort)
	}
	if !resp.ToolsOmitted {
		t.Fatal("expected response to record omitted tools")
	}
}

func TestClientReviewNoToolsRetryIncludesHintWhenBudgetPreviouslyExhausted(t *testing.T) {
	var attempts []struct {
		effort   string
		hasTools bool
		user     string
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		effort, _ := payload["reasoning_effort"].(string)
		hasTools := false
		if tools, ok := payload["tools"].([]any); ok && len(tools) > 0 {
			hasTools = true
		}
		user := ""
		if msgs, ok := payload["messages"].([]any); ok {
			for _, raw := range msgs {
				msg, _ := raw.(map[string]any)
				if msg["role"] == "user" {
					user, _ = msg["content"].(string)
				}
			}
		}
		attempts = append(attempts, struct {
			effort   string
			hasTools bool
			user     string
		}{effort, hasTools, user})
		if hasTools && effort == "high" {
			writeReasoningLengthSSE(t, w)
			return
		}
		if hasTools {
			w.WriteHeader(http.StatusBadRequest)
			if _, err := w.Write([]byte(`{"error":{"message":"reasoning_effort value is invalid"}}`)); err != nil {
				t.Fatalf("write error: %v", err)
			}
			return
		}
		writeValidReviewSSE(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	resp, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:    "system",
		UserContent:     "user content",
		ReasoningEffort: "high",
		Tools: []ToolDefinition{
			{
				Name:        "inspect_file",
				Description: "Retrieve a file",
				Parameters:  json.RawMessage(`{"type":"object"}`),
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := len(attempts), 7; got != want {
		t.Fatalf("attempt count = %d, want %d", got, want)
	}
	if got, want := attemptSummary(attempts), "high:true,medium:true,low:true,minimal:true,none:true,off:true,high:false"; got != want {
		t.Fatalf("attempts = %s, want %s", got, want)
	}
	if got := strings.Count(attempts[len(attempts)-1].user, reasoningRetryHint(false)); got != 1 {
		t.Fatalf("no-tools retry hint count = %d in %q", got, attempts[len(attempts)-1].user)
	}
	if resp.ReasoningEffort != "high" {
		t.Fatalf("effective reasoning effort = %q", resp.ReasoningEffort)
	}
	if !resp.ToolsOmitted {
		t.Fatal("expected response to record omitted tools")
	}
}

func TestClientReviewNoToolsRetryUsesProvidedNoToolsMessages(t *testing.T) {
	var attempts []string
	var noToolsMessages []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		effort, _ := payload["reasoning_effort"].(string)
		hasTools := false
		if tools, ok := payload["tools"].([]any); ok && len(tools) > 0 {
			hasTools = true
		}
		attempts = append(attempts, fmt.Sprintf("%s:%t", effort, hasTools))
		if hasTools && effort == "high" {
			writeReasoningLengthSSE(t, w)
			return
		}
		if hasTools {
			w.WriteHeader(http.StatusBadRequest)
			if _, err := w.Write([]byte(`{"error":{"message":"reasoning_effort value is invalid"}}`)); err != nil {
				t.Fatalf("write error: %v", err)
			}
			return
		}
		rawMessages, ok := payload["messages"].([]any)
		if !ok {
			t.Fatalf("messages missing or wrong type: %#v", payload["messages"])
		}
		noToolsMessages = make([]map[string]any, 0, len(rawMessages))
		for _, raw := range rawMessages {
			msg, ok := raw.(map[string]any)
			if !ok {
				t.Fatalf("message has wrong type: %#v", raw)
			}
			noToolsMessages = append(noToolsMessages, msg)
		}
		writeValidReviewSSE(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	resp, err := client.Review(context.Background(), &ReviewRequest{
		Messages: []Message{
			{Role: "system", Content: "tool system"},
			{Role: "user", Content: "review request"},
			{
				Role:    "assistant",
				Content: "I'll inspect a.go.",
				ToolCalls: []ToolCall{
					{ID: "call_1", Name: "inspect_file", Arguments: `{"path":"a.go"}`},
				},
			},
			{Role: "tool", ToolCallID: "call_1", Content: `{"path":"a.go","content":"package a"}`},
			{Role: "user", Content: "synthetic tool followup"},
		},
		NoToolsMessages: []Message{
			{Role: "system", Content: "no-tools system"},
			{Role: "user", Content: "review request"},
			{Role: "assistant", Content: "I'll inspect a.go."},
			{Role: "user", Content: `{"path":"a.go","content":"package a"}`},
		},
		ReasoningEffort: "high",
		Tools: []ToolDefinition{
			{
				Name:        "inspect_file",
				Description: "Retrieve a file",
				Parameters:  json.RawMessage(`{"type":"object"}`),
			},
		},
		ParallelToolCalls: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(attempts, ","), "high:true,medium:true,low:true,minimal:true,none:true,off:true,high:false"; got != want {
		t.Fatalf("attempts = %s, want %s", got, want)
	}
	if !resp.ToolsOmitted {
		t.Fatal("expected response to record omitted tools")
	}
	if len(noToolsMessages) != 5 {
		t.Fatalf("no-tools messages = %d, want 5: %#v", len(noToolsMessages), noToolsMessages)
	}
	if content, _ := noToolsMessages[0]["content"].(string); content != "no-tools system" {
		t.Fatalf("system content = %q", content)
	}
	if content, _ := noToolsMessages[3]["content"].(string); strings.Contains(content, "synthetic tool followup") {
		t.Fatalf("no-tools messages should use provided converted history, got %q", content)
	}
	if content, _ := noToolsMessages[3]["content"].(string); strings.Contains(content, reasoningRetryHint(false)) {
		t.Fatalf("converted tool-result message should not include retry hint: %q", content)
	}
	if role, _ := noToolsMessages[4]["role"].(string); role != "user" {
		t.Fatalf("retry hint role = %q, want user", role)
	}
	if content, _ := noToolsMessages[4]["content"].(string); content != reasoningRetryHint(false) {
		t.Fatalf("retry hint message = %q, want %q", content, reasoningRetryHint(false))
	}
	for _, msg := range noToolsMessages {
		if msg["role"] == "tool" {
			t.Fatalf("no-tools request sent tool role: %#v", noToolsMessages)
		}
		if _, ok := msg["tool_calls"]; ok {
			t.Fatalf("no-tools request sent tool_calls: %#v", noToolsMessages)
		}
		if _, ok := msg["tool_call_id"]; ok {
			t.Fatalf("no-tools request sent tool_call_id: %#v", noToolsMessages)
		}
	}
}

func TestNoToolsFallbackMessagesSanitizesToolTranscript(t *testing.T) {
	got := noToolsFallbackMessages(&ReviewRequest{
		Messages: []Message{
			{Role: "system", Content: "system"},
			{Role: "user", Content: "review"},
			{
				Role: "assistant",
				ToolCalls: []ToolCall{
					{ID: "call_empty", Name: "inspect_file", Arguments: `{"path":"empty.go"}`},
				},
			},
			{
				Role:    "assistant",
				Content: "I inspected a.go.",
				ToolCalls: []ToolCall{
					{ID: "call_1", Name: "inspect_file", Arguments: `{"path":"a.go"}`},
				},
			},
			{Role: "tool", Name: "inspect_file", ToolCallID: "call_1", Content: `{"path":"a.go"}`},
		},
	})

	if len(got) != 4 {
		t.Fatalf("sanitized messages = %d, want 4: %#v", len(got), got)
	}
	if got[2].Role != "assistant" || got[2].Content != "I inspected a.go." {
		t.Fatalf("assistant content was not preserved without tool calls: %#v", got[2])
	}
	if got[3].Role != "user" || got[3].ToolCallID != "" || got[3].Name != "" {
		t.Fatalf("tool result was not converted to plain user message: %#v", got[3])
	}
	for _, msg := range got {
		if msg.Role == "tool" {
			t.Fatalf("sanitized messages contain tool role: %#v", got)
		}
		if len(msg.ToolCalls) > 0 {
			t.Fatalf("sanitized messages contain tool calls: %#v", got)
		}
	}
}

func TestAddReasoningBudgetRetryHintAddsStandaloneUserMessage(t *testing.T) {
	req := &ReviewRequest{
		Messages: []Message{
			{Role: "system", Content: "system"},
			{Role: "user", Content: "review request"},
			{Role: "assistant", Content: "I inspected a.go."},
		},
	}

	addReasoningBudgetRetryHint(req)

	if len(req.Messages) != 4 {
		t.Fatalf("messages = %d, want 4: %#v", len(req.Messages), req.Messages)
	}
	if req.Messages[1].Content != "review request" {
		t.Fatalf("original user content was mutated: %q", req.Messages[1].Content)
	}
	if req.Messages[2].Role != "user" || req.Messages[2].Content != reasoningRetryHint(false) {
		t.Fatalf("retry hint message = %#v", req.Messages[2])
	}
	if req.Messages[3].Role != "assistant" || req.Messages[3].Content != "I inspected a.go." {
		t.Fatalf("message after inserted hint = %#v", req.Messages[3])
	}
}

func TestAddReasoningBudgetRetryHintIsIdempotent(t *testing.T) {
	req := &ReviewRequest{
		Messages: []Message{
			{Role: "system", Content: "system"},
			{Role: "user", Content: "review request\n\n" + reasoningRetryHint(false)},
		},
	}

	addReasoningBudgetRetryHint(req)
	addReasoningBudgetRetryHint(req)

	if got := strings.Count(req.Messages[1].Content, reasoningRetryHint(false)); got != 1 {
		t.Fatalf("retry hint count = %d in %q", got, req.Messages[1].Content)
	}
}

func attemptSummary(attempts []struct {
	effort   string
	hasTools bool
	user     string
}) string {
	parts := make([]string, 0, len(attempts))
	for _, attempt := range attempts {
		parts = append(parts, fmt.Sprintf("%s:%t", attempt.effort, attempt.hasTools))
	}
	return strings.Join(parts, ",")
}

func TestClientReviewFallbackStartsAtLowForEmptyAndUnknownEffort(t *testing.T) {
	tests := []struct {
		name   string
		effort string
		want   string
	}{
		{name: "empty", effort: "", want: ",low"},
		{name: "unknown", effort: "provider-high", want: "provider-high,low"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var efforts []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var payload map[string]any
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Fatalf("decode request: %v", err)
				}
				effort, _ := payload["reasoning_effort"].(string)
				efforts = append(efforts, effort)
				if len(efforts) == 1 {
					writeReasoningLengthSSE(t, w)
					return
				}
				writeValidReviewSSE(t, w)
			}))
			defer server.Close()

			client := NewOpenAIClient(server.URL, "token", "model")
			resp, err := client.Review(context.Background(), &ReviewRequest{
				SystemPrompt:    "system",
				UserContent:     "user",
				ReasoningEffort: tt.effort,
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(efforts, ","); got != tt.want {
				t.Fatalf("reasoning efforts = %s, want %s", got, tt.want)
			}
			if resp.ReasoningEffort != "low" {
				t.Fatalf("effective reasoning effort = %q", resp.ReasoningEffort)
			}
		})
	}
}

func TestClientReviewContinuesAfterRejectedLowerReasoningEffort(t *testing.T) {
	var efforts []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		effort, _ := payload["reasoning_effort"].(string)
		efforts = append(efforts, effort)
		switch effort {
		case "high":
			writeReasoningLengthSSE(t, w)
		case "medium":
			w.WriteHeader(http.StatusBadRequest)
			if _, err := w.Write([]byte(`{"error":{"message":"reasoning_effort value is invalid"}}`)); err != nil {
				t.Fatalf("write error: %v", err)
			}
		case "low":
			writeValidReviewSSE(t, w)
		default:
			t.Fatalf("unexpected effort %q", effort)
		}
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	resp, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:    "system",
		UserContent:     "user",
		ReasoningEffort: "high",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(efforts, ","), "high,medium,low"; got != want {
		t.Fatalf("reasoning efforts = %s, want %s", got, want)
	}
	if resp.ReasoningEffort != "low" {
		t.Fatalf("effective reasoning effort = %q", resp.ReasoningEffort)
	}
}

func TestClientReviewContinuesAfterRejectedOriginalReasoningEffort(t *testing.T) {
	t.Run("message", func(t *testing.T) {
		testRejectedOriginalEffort(t, http.StatusBadRequest, `{"error":{"message":"reasoning_effort value is invalid"}}`)
	})
	t.Run("validation location", func(t *testing.T) {
		testRejectedOriginalEffort(t, http.StatusUnprocessableEntity, `{"detail":[{"loc":["body","reasoning_effort"],"msg":"invalid value","input":"private"}]}`)
	})
	t.Run("error parameter", func(t *testing.T) {
		testRejectedOriginalEffort(t, http.StatusBadRequest, `{"error":{"param":"reasoning_effort","message":"unsupported","input":"private"}}`)
	})
	t.Run("effort in scalar error", func(t *testing.T) {
		testRejectedOriginalEffort(t, http.StatusBadRequest, `{"msg":"Bad request","error":"Unsupported reasoning_effort value"}`)
	})
	t.Run("field validation errors", func(t *testing.T) {
		testRejectedOriginalEffort(t, http.StatusUnprocessableEntity, `{"errors":{"reasoning_effort":["Invalid value"]}}`)
	})
	t.Run("unknown effort variant in scalar error", func(t *testing.T) {
		testRejectedOriginalEffort(t, http.StatusUnprocessableEntity, `{"msg":"Bad request","error":"unknown variant \"high\""}`)
	})
	t.Run("parameter validation in scalar error", func(t *testing.T) {
		testRejectedOriginalEffort(t, http.StatusUnprocessableEntity, `{"msg":"Bad request","error":"Failed to validate 1 parameters"}`)
	})
	t.Run("unsupported reasoning in scalar error", func(t *testing.T) {
		testRejectedOriginalEffort(t, http.StatusUnprocessableEntity, `{"msg":"Bad request","error":"Reasoning is not supported"}`)
	})
	t.Run("contracted reasoning rejection in scalar error", func(t *testing.T) {
		testRejectedOriginalEffort(t, http.StatusUnprocessableEntity, `{"msg":"Bad request","error":"This model doesn't support reasoning"}`)
	})
	t.Run("invalid reasoning value in scalar error", func(t *testing.T) {
		testRejectedOriginalEffort(t, http.StatusUnprocessableEntity, `{"msg":"Bad request","error":"Invalid value for reasoning: high"}`)
	})
	t.Run("invalid reasoning value before colon", func(t *testing.T) {
		testRejectedOriginalEffort(t, http.StatusUnprocessableEntity, `{"msg":"Bad request","error":"Invalid reasoning value: high"}`)
	})
	t.Run("invalid reasoning before colon", func(t *testing.T) {
		testRejectedOriginalEffort(t, http.StatusUnprocessableEntity, `{"msg":"Bad request","error":"Invalid reasoning: high"}`)
	})
	t.Run("quoted reasoning parameter in scalar error", func(t *testing.T) {
		testRejectedOriginalEffort(t, http.StatusUnprocessableEntity, `{"msg":"Bad request","error":"Invalid value for 'reasoning': high"}`)
	})
	t.Run("custom effort variant in scalar error", func(t *testing.T) {
		testRejectedEffort(t, "provider-high", http.StatusUnprocessableEntity, `{"msg":"Bad request","error":"unknown variant \"provider-high\""}`)
	})
	t.Run("top-level location", func(t *testing.T) {
		testRejectedOriginalEffort(t, http.StatusUnprocessableEntity, `{"loc":["body","reasoning_effort"],"msg":"invalid value","input":"private"}`)
	})
	t.Run("top-level parameter without message", func(t *testing.T) {
		testRejectedOriginalEffort(t, http.StatusBadRequest, `{"param":"reasoning_effort"}`)
	})
	t.Run("parameter in validation object", func(t *testing.T) {
		testRejectedOriginalEffort(t, http.StatusBadRequest, `{"detail":{"param":"reasoning_effort"}}`)
	})
	t.Run("parameter in validation list", func(t *testing.T) {
		testRejectedOriginalEffort(t, http.StatusBadRequest, `{"detail":[{"param":"reasoning_effort"}]}`)
	})
}

func testRejectedOriginalEffort(t *testing.T, status int, body string) {
	t.Helper()
	testRejectedEffort(t, "high", status, body)
}

func testRejectedEffort(t *testing.T, original string, status int, body string) {
	t.Helper()
	var efforts []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		effort, _ := payload["reasoning_effort"].(string)
		efforts = append(efforts, effort)
		switch effort {
		case original:
			w.WriteHeader(status)
			if _, err := io.WriteString(w, body); err != nil {
				t.Fatalf("write error: %v", err)
			}
		case "low":
			writeValidReviewSSE(t, w)
		default:
			t.Fatalf("unexpected effort %q", effort)
		}
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	client.SetAllowedReasoningEfforts([]string{"low"})
	resp, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:    "system",
		UserContent:     "user",
		ReasoningEffort: original,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(efforts, ","), original+",low"; got != want {
		t.Fatalf("reasoning efforts = %s, want %s", got, want)
	}
	if resp.ReasoningEffort != "low" {
		t.Fatalf("effective reasoning effort = %q", resp.ReasoningEffort)
	}
}

func TestClientReviewContinuesAfterOpaqueLowerReasoningEffortRejection(t *testing.T) {
	var efforts []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		effort, _ := payload["reasoning_effort"].(string)
		efforts = append(efforts, effort)
		switch effort {
		case "low":
			writeReasoningLengthSSE(t, w)
		case "minimal":
			w.WriteHeader(http.StatusBadRequest)
			if _, err := w.Write([]byte(`{"error":{"code":"400","message":"Got bad request: Failed to validate 1 parameters","param":"None","type":"None"}}`)); err != nil {
				t.Fatalf("write error: %v", err)
			}
		case "none":
			writeValidReviewSSE(t, w)
		default:
			t.Fatalf("unexpected effort %q", effort)
		}
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	resp, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:    "system",
		UserContent:     "user",
		ReasoningEffort: "low",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(efforts, ","), "low,minimal,none"; got != want {
		t.Fatalf("reasoning efforts = %s, want %s", got, want)
	}
	if resp.ReasoningEffort != "none" {
		t.Fatalf("effective reasoning effort = %q", resp.ReasoningEffort)
	}
}

func TestClientReviewAttemptsAllLowerEffortsBeforeExhausting(t *testing.T) {
	var efforts []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		effort, _ := payload["reasoning_effort"].(string)
		efforts = append(efforts, effort)
		if effort == "minimal" {
			w.WriteHeader(http.StatusUnprocessableEntity)
			if _, err := w.Write([]byte(`{"detail":"reasoning effort is not supported"}`)); err != nil {
				t.Fatalf("write error: %v", err)
			}
			return
		}
		writeReasoningLengthSSE(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	_, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:    "system",
		UserContent:     "user",
		ReasoningEffort: "medium",
	})
	if err == nil {
		t.Fatal("expected reasoning budget error")
	}
	if _, ok := errors.AsType[*ReasoningBudgetExhaustedError](err); !ok {
		t.Fatalf("expected ReasoningBudgetExhaustedError, got %T: %v", err, err)
	}
	if got, want := strings.Join(efforts, ","), "medium,low,minimal,none,off"; got != want {
		t.Fatalf("reasoning efforts = %s, want %s", got, want)
	}
}

func TestClientReviewRetriesMinimalWithoutToolsWhenNoneIsUnknownVariant(t *testing.T) {
	var attempts []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		effort, _ := payload["reasoning_effort"].(string)
		hasTools := false
		if tools, ok := payload["tools"].([]any); ok && len(tools) > 0 {
			hasTools = true
		}
		attempts = append(attempts, fmt.Sprintf("%s:%t", effort, hasTools))
		if effort == "none" || effort == "off" {
			w.WriteHeader(http.StatusBadRequest)
			if _, err := fmt.Fprintf(w, "Failed to deserialize the JSON body into the target type: unknown variant `%s`, expected one of `minimal`, `low`, `medium`, `high` at line 1 column 46461", effort); err != nil {
				t.Fatalf("write error: %v", err)
			}
			return
		}
		if effort == "minimal" && !hasTools {
			writeValidReviewSSE(t, w)
			return
		}
		writeReasoningLengthSSE(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	resp, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:    "system",
		UserContent:     "user",
		ReasoningEffort: "medium",
		Tools: []ToolDefinition{
			{
				Name:        "inspect_file",
				Description: "Retrieve a file",
				Parameters:  json.RawMessage(`{"type":"object"}`),
			},
		},
		ParallelToolCalls: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(attempts, ","), "medium:true,low:true,minimal:true,none:true,off:true,minimal:false"; got != want {
		t.Fatalf("attempts = %s, want %s", got, want)
	}
	if resp.ReasoningEffort != "minimal" {
		t.Fatalf("effective reasoning effort = %q", resp.ReasoningEffort)
	}
}

func TestClientReviewInvalidJSONIncludesEffectiveReasoningEffort(t *testing.T) {
	var efforts []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		effort, _ := payload["reasoning_effort"].(string)
		efforts = append(efforts, effort)
		if len(efforts) == 1 {
			writeReasoningLengthSSE(t, w)
			return
		}
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-1",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{{"index": 0, "delta": map[string]any{"content": "not json"}}},
		})
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-2",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{},
			"usage": map[string]any{
				"prompt_tokens":     1,
				"completion_tokens": 1,
				"total_tokens":      2,
			},
		})
		writeSSEDone(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	_, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:    "system",
		UserContent:     "user",
		ReasoningEffort: "high",
	})
	var invalidResp *InvalidResponseError
	if !errors.As(err, &invalidResp) {
		t.Fatalf("expected InvalidResponseError, got %T: %v", err, err)
	}
	if invalidResp.ReasoningEffort != "medium" {
		t.Fatalf("invalid response reasoning effort = %q", invalidResp.ReasoningEffort)
	}
}

func TestClientReviewRetriesRetryableStatus(t *testing.T) {
	attempts := 0

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{
					"message": "rate limited",
					"type":    "rate_limit_error",
				},
			})
			return
		}

		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-1",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{
				{
					"index": 0,
					"delta": map[string]any{
						"content": `{"findings":[],"overall_correctness":"patch is correct","overall_explanation":"summary","overall_confidence_score":0.9}`,
					},
				},
			},
		})
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-2",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{},
			"usage": map[string]any{
				"prompt_tokens":     4,
				"completion_tokens": 2,
				"total_tokens":      6,
			},
		})
		writeSSEDone(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	client.retrier.InitialBackoff = 4 * time.Nanosecond
	client.retrier.MaxBackoff = 4 * time.Nanosecond

	resp, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  "user",
	})
	if err != nil {
		t.Fatal(err)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d", attempts)
	}
	if resp.TokensUsed.TotalTokens != 6 {
		t.Fatalf("total tokens = %d", resp.TokensUsed.TotalTokens)
	}
}

func TestClientReviewKeepsCompletedStreamOnReadError(t *testing.T) {
	client := NewOpenAIClient("http://example.test", "token", "model")
	client.retrier.InitialBackoff = time.Millisecond
	attempts := 0
	client.transport.base = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		attempts++
		_ = req.Body.Close()
		body := iotest.DataErrReader(&errorAfterReader{
			reader: bytes.NewReader([]byte(validReviewStream(t))), err: io.ErrUnexpectedEOF,
		})
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(body), Request: req}, nil
	})
	resp, err := client.Review(t.Context(), &ReviewRequest{UserContent: "user"})
	if err != nil {
		t.Fatal(err)
	}
	if attempts != 1 || resp.TokensUsed.TotalTokens != 6 {
		t.Fatalf("got %d attempts and %d tokens, want one attempt and six tokens", attempts, resp.TokensUsed.TotalTokens)
	}
}

func TestClientReviewPreservesIndentedStreamEvents(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"first"}}]}

  data: {"choices":[{"delta":{"content":" middle"}}]}

data: {"choices":[{"delta":{"content":" last"},"finish_reason":"stop"}]}

	data: [DONE]

`)
	}))
	defer server.Close()
	client := NewOpenAIClient(server.URL, "token", "model")
	resp, err := client.Review(t.Context(), &ReviewRequest{UserContent: "user", SchemaKind: SchemaKindText})
	if err != nil {
		t.Fatal(err)
	}
	if resp.RawResponse != "first middle last" {
		t.Fatalf("streamed response = %q", resp.RawResponse)
	}
}

func TestClientReviewKeepsFinishedResponseWithTruncatedTrailer(t *testing.T) {
	const finished = `data: {"choices":[{"delta":{"content":"finished"},"finish_reason":"stop"}]}` + "\n\n"
	for _, tt := range []struct{ name, trailer string }{
		{"usage", `data: {"choices":[],"usage":{"total_tokens":`},
		{"model after usage", `data: {"choices":[],"usage":{"total_tokens":4},"model":"cut`},
		{"created after usage", `data: {"choices":[],"usage":{"total_tokens":4},"created":1734`},
		{"model before usage", `data: {"choices":[],"model":"cut`},
		{"model before choices", `data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1734,"model":"cut`},
		{"partial null fingerprint", `data: {"choices":[],"usage":{"total_tokens":4},"system_fingerprint":nu`},
		{"choices after usage", `data: {"usage":{"total_tokens":4},"choices":`},
		{"obfuscation after usage", `data: {"usage":{"total_tokens":4},"obfuscation":"cut`},
		{"done marker", "data: [DON"},
		{"partial usage key", `data: {"choices":[],"usag`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				attempts.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, finished+tt.trailer)
			}))
			defer server.Close()
			client := NewOpenAIClient(server.URL, "token", "model")
			client.retrier.InitialBackoff = time.Millisecond
			client.retrier.MaxBackoff = time.Millisecond
			resp, err := client.Review(t.Context(), &ReviewRequest{UserContent: "user", SchemaKind: SchemaKindText})
			if err != nil || resp == nil || resp.RawResponse != "finished" || attempts.Load() != 1 {
				t.Fatalf("response=%+v err=%v attempts=%d", resp, err, attempts.Load())
			}
		})
	}
}

func TestClientReviewStreamFailureRecovery(t *testing.T) {
	const partial = `data: {"choices":[{"delta":{"content":"unfin`
	const peerError = "stream error: stream ID 57; INTERNAL_ERROR; received from peer"
	peerEvent := sseChunk(t, map[string]any{"error": map[string]string{"message": peerError}})
	peerArray := sseChunk(t, map[string]any{"error": map[string]any{"message": []string{"private provider text", peerError}}})
	reasoning := "data: " + `{"choices":[{"delta":{"reasoning":"thinking"}}]}` + "\n\n"
	content := "data: " + `{"choices":[{"delta":{"content":"partial"}}]}` + "\n\n"
	for _, tt := range []struct {
		name        string
		stream      string
		readErr     error
		wantEfforts string
	}{
		{"truncated event", partial, io.ErrUnexpectedEOF, "high,high"},
		{"truncated final line", partial, io.EOF, "high,high"},
		{"peer reset mid-line", reasoning + partial, errors.New(peerError), "high,medium"},
		{"reported peer reset during reasoning", reasoning + peerEvent, io.EOF, "high,medium"},
		{"reported peer reset during output", content + peerEvent, io.EOF, "high,high"},
		{"peer reset in message array", content + peerArray, io.EOF, "high,high"},
		{"malformed complete event", partial + "\n\n", io.EOF, "high"},
		{"malformed event before truncation", partial + "\n\n" + partial, io.ErrUnexpectedEOF, "high"},
		{"other provider error", "data: " + `{"error":{"message":"private provider text"}}` + "\n\n", io.EOF, "high"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := NewOpenAIClient("http://example.test", "token", "model")
			client.retrier.InitialBackoff = time.Millisecond
			var efforts []string
			client.transport.base = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				var payload openai.ChatCompletionRequest
				if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
					t.Fatal(err)
				}
				_ = req.Body.Close()
				efforts = append(efforts, payload.ReasoningEffort)
				// Return data and the terminal error in the same read.
				body := io.NopCloser(iotest.DataErrReader(&errorAfterReader{
					reader: bytes.NewReader([]byte(tt.stream)), err: tt.readErr,
				}))
				if len(efforts) > 1 {
					body = io.NopCloser(strings.NewReader(validReviewStream(t)))
				}
				return &http.Response{StatusCode: http.StatusOK, Body: body, Request: req}, nil
			})
			_, err := client.Review(t.Context(), &ReviewRequest{UserContent: "user", ReasoningEffort: "high"})
			if got := strings.Join(efforts, ","); got != tt.wantEfforts {
				t.Fatalf("efforts = %s, want %s (err=%v)", got, tt.wantEfforts, err)
			}
			if tt.wantEfforts == "high" {
				if err == nil || strings.Contains(err.Error(), "private provider text") {
					t.Fatalf("expected safe stream failure, got %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestClientReviewRetriesNetworkErrorWhileReadingStream(t *testing.T) {
	attempts := 0
	var logBuf bytes.Buffer

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.Header().Set("Content-Type", "text/event-stream")
		if attempts == 1 {
			if _, err := w.Write([]byte("data: ")); err != nil {
				t.Fatalf("write partial chunk: %v", err)
			}
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			return
		}

		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-1",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{
				{
					"index": 0,
					"delta": map[string]any{
						"content": `{"findings":[],"overall_correctness":"patch is correct","overall_explanation":"summary","overall_confidence_score":0.9}`,
					},
				},
			},
		})
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-2",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{},
			"usage": map[string]any{
				"prompt_tokens":     4,
				"completion_tokens": 2,
				"total_tokens":      6,
			},
		})
		writeSSEDone(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	retryLogger := logging.New(&logBuf, false, false)
	retryLogger.SetShowProgress(true)
	client.SetLogger(retryLogger)
	client.retrier.InitialBackoff = 4 * time.Nanosecond
	client.retrier.MaxBackoff = 4 * time.Nanosecond

	if _, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  "user",
	}); err != nil {
		t.Fatal(err)
	}

	if attempts != 2 {
		t.Fatalf("attempts = %d", attempts)
	}
	if !strings.Contains(logBuf.String(), "Model      retry 1 stream network error") {
		t.Fatalf("retry notice missing: %q", logBuf.String())
	}
}

func TestClientReviewRetriesPeerInternalStreamErrorWithPartialContent(t *testing.T) {
	attempts := 0
	var logBuf bytes.Buffer

	client := NewOpenAIClient("http://example.test", "token", "model")
	retryLogger := logging.New(&logBuf, false, false)
	retryLogger.SetShowProgress(true)
	client.SetLogger(retryLogger)
	client.retrier.InitialBackoff = 4 * time.Nanosecond
	client.retrier.MaxBackoff = 4 * time.Nanosecond
	client.transport.base = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		attempts++
		if err := req.Body.Close(); err != nil {
			t.Fatalf("close request body: %v", err)
		}

		var body io.ReadCloser
		if attempts == 1 {
			body = &errorAfterReader{
				reader: bytes.NewReader([]byte(sseChunk(t, map[string]any{
					"id":      "chunk-1",
					"object":  "chat.completion.chunk",
					"created": 1,
					"model":   "model",
					"choices": []map[string]any{
						{
							"index": 0,
							"delta": map[string]any{
								"content": `{"findings":[`,
							},
						},
					},
				}))),
				err: errors.New("stream error: stream ID 57; INTERNAL_ERROR; received from peer"),
			}
		} else {
			body = io.NopCloser(strings.NewReader(validReviewStream(t)))
		}

		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       body,
			Request:    req,
		}, nil
	})

	if _, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  "user",
	}); err != nil {
		t.Fatal(err)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d", attempts)
	}
	if !strings.Contains(logBuf.String(), "Model      retry 1 stream network error") {
		t.Fatalf("retry notice missing: %q", logBuf.String())
	}
}

func TestClientReviewRetriesNetworkErrorOpeningStream(t *testing.T) {
	attempts := 0
	var logBuf bytes.Buffer

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Fatal("response writer does not support hijacking")
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Fatalf("hijack: %v", err)
			}
			_ = conn.Close()
			return
		}

		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-1",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{
				{
					"index": 0,
					"delta": map[string]any{
						"content": `{"findings":[],"overall_correctness":"patch is correct","overall_explanation":"summary","overall_confidence_score":0.9}`,
					},
				},
			},
		})
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-2",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{},
			"usage": map[string]any{
				"prompt_tokens":     4,
				"completion_tokens": 2,
				"total_tokens":      6,
			},
		})
		writeSSEDone(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	retryLogger := logging.New(&logBuf, false, false)
	retryLogger.SetShowProgress(true)
	client.SetLogger(retryLogger)
	client.retrier.InitialBackoff = 4 * time.Nanosecond
	client.retrier.MaxBackoff = 4 * time.Nanosecond

	if _, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  "user",
	}); err != nil {
		t.Fatal(err)
	}

	if attempts != 2 {
		t.Fatalf("attempts = %d", attempts)
	}
	if !strings.Contains(logBuf.String(), "Model      retry 1 network error") {
		t.Fatalf("network retry notice missing: %q", logBuf.String())
	}
	if !strings.Contains(logBuf.String(), "Model      ok recovered after 1 retry") {
		t.Fatalf("recovery notice missing: %q", logBuf.String())
	}
}

func TestClientReviewLogsGiveUpAfterNetworkRetriesExhausted(t *testing.T) {
	var attempts atomic.Int64
	var hijackErr atomic.Value
	var logBuf bytes.Buffer

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		hj, ok := w.(http.Hijacker)
		if !ok {
			hijackErr.Store("response writer does not support hijacking")
			return
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			hijackErr.Store(fmt.Sprintf("hijack: %v", err))
			return
		}
		_ = conn.Close()
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	retryLogger := logging.New(&logBuf, false, false)
	retryLogger.SetShowProgress(true)
	client.SetLogger(retryLogger)
	client.retrier.MaxRetries = 2
	client.retrier.InitialBackoff = 4 * time.Nanosecond
	client.retrier.MaxBackoff = 4 * time.Nanosecond

	if _, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  "user",
	}); err == nil {
		t.Fatal("expected request to fail once retries are exhausted")
	}

	if msg, ok := hijackErr.Load().(string); ok {
		t.Fatal(msg)
	}
	if got := attempts.Load(); got != 3 {
		t.Fatalf("attempts = %d, want 3 (initial attempt plus two retries)", got)
	}
	got := logBuf.String()
	for _, want := range []string{
		"Model      retry 1 network error",
		"(1/2 request retries)",
		"Model      retry 2 network error",
		"(2/2 request retries)",
		"Model      warn network error after 2 retries",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "recovered after") {
		t.Fatalf("failed request should not log recovery:\n%s", got)
	}
}

func TestClientReviewDoesNotLogGiveUpWhenContextCanceled(t *testing.T) {
	var logBuf bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Cancel the caller's context, then kill the connection so the attempt
		// fails the way a Ctrl-C mid-request does.
		cancel()
		hj, ok := w.(http.Hijacker)
		if !ok {
			return
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			return
		}
		_ = conn.Close()
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	retryLogger := logging.New(&logBuf, false, false)
	retryLogger.SetShowProgress(true)
	client.SetLogger(retryLogger)
	client.retrier.InitialBackoff = time.Millisecond
	client.retrier.MaxBackoff = time.Millisecond

	if _, err := client.Review(ctx, &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  "user",
	}); err == nil {
		t.Fatal("expected the canceled request to fail")
	}

	// A deliberate cancel is not a model failure: the error reaches the caller,
	// but the progress stream must not report it as one.
	got := logBuf.String()
	for _, unwanted := range []string{"Model      warn", "Model      error"} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("cancellation logged %q in:\n%s", unwanted, got)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type errorAfterReader struct {
	reader *bytes.Reader
	err    error
}

func (r *errorAfterReader) Read(p []byte) (int, error) {
	if r.reader.Len() > 0 {
		return r.reader.Read(p)
	}
	return 0, r.err
}

func (r *errorAfterReader) Close() error {
	return nil
}

func validReviewStream(t *testing.T) string {
	t.Helper()
	return sseChunk(t, map[string]any{
		"id":      "chunk-1",
		"object":  "chat.completion.chunk",
		"created": 1,
		"model":   "model",
		"choices": []map[string]any{
			{
				"index": 0,
				"delta": map[string]any{
					"content": `{"findings":[],"overall_correctness":"patch is correct","overall_explanation":"summary","overall_confidence_score":0.9}`,
				},
			},
		},
	}) + sseChunk(t, map[string]any{
		"id":      "chunk-2",
		"object":  "chat.completion.chunk",
		"created": 1,
		"model":   "model",
		"choices": []map[string]any{},
		"usage": map[string]any{
			"prompt_tokens":     4,
			"completion_tokens": 2,
			"total_tokens":      6,
		},
	}) + "data: [DONE]\n\n"
}

func writeSSEChunk(t *testing.T, w http.ResponseWriter, payload any) {
	t.Helper()
	w.Header().Set("Content-Type", "text/event-stream")
	if _, err := w.Write([]byte(sseChunk(t, payload))); err != nil {
		t.Fatalf("write chunk: %v", err)
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func sseChunk(t *testing.T, payload any) string {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal chunk: %v", err)
	}
	return "data: " + string(data) + "\n\n"
}

func assertContainsInOrder(t *testing.T, got string, wants []string) {
	t.Helper()
	offset := 0
	for _, want := range wants {
		idx := strings.Index(got[offset:], want)
		if idx < 0 {
			t.Fatalf("missing %q after offset %d in:\n%s", want, offset, got)
		}
		offset += idx + len(want)
	}
}

func writeReasoningLengthSSE(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	writeSSEChunk(t, w, map[string]any{
		"id":      "chunk-1",
		"object":  "chat.completion.chunk",
		"created": 1,
		"model":   "model",
		"choices": []map[string]any{
			{
				"index": 0,
				"delta": map[string]any{
					"reasoning_content": "thinking",
				},
				"finish_reason": "length",
			},
		},
	})
	writeSSEChunk(t, w, map[string]any{
		"id":      "chunk-2",
		"object":  "chat.completion.chunk",
		"created": 1,
		"model":   "model",
		"choices": []map[string]any{},
		"usage": map[string]any{
			"prompt_tokens":     4,
			"completion_tokens": 2,
			"total_tokens":      6,
		},
	})
	writeSSEDone(t, w)
}

func writeReasoningOnlyStopSSE(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	writeSSEChunk(t, w, map[string]any{
		"id":      "chunk-1",
		"object":  "chat.completion.chunk",
		"created": 1,
		"model":   "model",
		"choices": []map[string]any{
			{
				"index": 0,
				"delta": map[string]any{
					"reasoning_content": "thinking",
				},
				"finish_reason": "stop",
			},
		},
	})
	writeSSEChunk(t, w, map[string]any{
		"id":      "chunk-2",
		"object":  "chat.completion.chunk",
		"created": 1,
		"model":   "model",
		"choices": []map[string]any{},
		"usage": map[string]any{
			"prompt_tokens":     4,
			"completion_tokens": 2,
			"total_tokens":      6,
		},
	})
	writeSSEDone(t, w)
}

func writeFuzzyLoopReasoningSSE(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	var lines []string
	for _, cycle := range [][3]string{
		{"AddSession", "DropSession", "Close"},
		{"DropSession", "DropPod", "Close"},
		{"CreateSession", "DeleteSession", "Close"},
		{"OpenSession", "RemoveSession", "Close"},
		{"StartSession", "StopSession", "Close"},
		{"MakeSession", "ClearSession", "Close"},
	} {
		lines = append(lines, fuzzyReasoningCycle(cycle[0], cycle[1], cycle[2])...)
	}
	reasoning := strings.Join(lines, "\n") + "\n"
	writeSSEChunk(t, w, map[string]any{
		"id":      "chunk-1",
		"object":  "chat.completion.chunk",
		"created": 1,
		"model":   "model",
		"choices": []map[string]any{
			{
				"index": 0,
				"delta": map[string]any{
					"reasoning_content": reasoning,
				},
			},
		},
	})
}

func writeValidReviewSSE(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	writeSSEChunk(t, w, map[string]any{
		"id":      "chunk-1",
		"object":  "chat.completion.chunk",
		"created": 1,
		"model":   "model",
		"choices": []map[string]any{
			{
				"index": 0,
				"delta": map[string]any{
					"content": `{"findings":[],"overall_correctness":"patch is correct","overall_explanation":"summary","overall_confidence_score":0.9}`,
				},
			},
		},
	})
	writeSSEChunk(t, w, map[string]any{
		"id":      "chunk-2",
		"object":  "chat.completion.chunk",
		"created": 1,
		"model":   "model",
		"choices": []map[string]any{},
		"usage": map[string]any{
			"prompt_tokens":     4,
			"completion_tokens": 2,
			"total_tokens":      6,
		},
	})
	writeSSEDone(t, w)
}

func writeSSEDone(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	if _, err := w.Write([]byte("data: [DONE]\n\n")); err != nil {
		t.Fatalf("write done: %v", err)
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func TestStripPriorityPrefix(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"no prefix", "Fix nil pointer", "Fix nil pointer"},
		{"single uppercase", "[P0] Fix nil pointer", "Fix nil pointer"},
		{"single lowercase", "[p2] do thing", "do thing"},
		{"leading whitespace", "   [P1]   trim me", "trim me"},
		{"multiple prefixes", "[P1][P2] doubled", "doubled"},
		{"with spaces inside brackets", "[ P3 ] padded", "padded"},
		{"mixed case", "[Pp]?", "[Pp]?"},
		{"prefix-only", "[P0] ", ""},
		{"prefix elsewhere kept", "Update [P2] note", "Update [P2] note"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := stripPriorityPrefix(tc.in); got != tc.want {
				t.Fatalf("stripPriorityPrefix(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// parseReviewResponse is a test-only convenience wrapper around the
// production entry point parseReviewResponseWithIDBackfill, discarding the
// overwritten-ID count the parse tests do not care about.
func parseReviewResponse(content string, kind SchemaKind, constraints ResponseConstraints) (*ReviewResponse, error) {
	resp, _, err := parseReviewResponseWithIDBackfill(content, kind, constraints)
	return resp, err
}

func TestParseReviewResponseNullFindingsNotReportedMissing(t *testing.T) {
	// {"findings": null} carries the findings key; it must not be reported as
	// "findings" missing (mergedRawReviewBlocks strips the key from its raw
	// top-level view, so presence is tracked separately).
	content := `{"findings":null,"overall_correctness":"patch is correct","overall_explanation":"e","overall_confidence_score":0.5}`
	resp, err := parseReviewResponse(content, SchemaKindReview, ResponseConstraints{})
	if err != nil {
		t.Fatalf("parseReviewResponse: %v", err)
	}
	if len(resp.Findings) != 0 {
		t.Fatalf("findings = %#v, want empty", resp.Findings)
	}
}

func TestParseReviewResponseOmittedFindingsReportedMissing(t *testing.T) {
	content := `{"overall_correctness":"patch is correct","overall_explanation":"e","overall_confidence_score":0.5}`
	_, err := parseReviewResponse(content, SchemaKindReview, ResponseConstraints{})
	var invalid *InvalidResponseError
	if !errors.As(err, &invalid) {
		t.Fatalf("err = %v, want InvalidResponseError", err)
	}
	if !slices.Contains(invalid.MissingFields, "findings") {
		t.Fatalf("missing fields = %v, want to contain findings", invalid.MissingFields)
	}
}

// A findings value that is neither an array nor null lost that block's
// findings during lenient merging; it must trigger a retry (keeping the rest
// of the extraction as the partial response) instead of silently passing as
// an empty findings list.
func TestParseReviewResponseMalformedFindingsValueReportsInvalid(t *testing.T) {
	content := `{"findings":"invalid"}
{"overall_correctness":"patch is correct","overall_explanation":"e","overall_confidence_score":0.5}`
	resp, err := parseReviewResponse(content, SchemaKindReview, ResponseConstraints{})
	var invalid *InvalidResponseError
	if !errors.As(err, &invalid) {
		t.Fatalf("err = %v, want InvalidResponseError", err)
	}
	if !slices.Contains(invalid.MissingFields, "findings (must be an array)") {
		t.Fatalf("missing fields = %v, want to contain findings (must be an array)", invalid.MissingFields)
	}
	// The extracted remainder is returned alongside the error; the client
	// stamps it as the PartialResponse for the retry-exhausted salvage path.
	if resp == nil || resp.OverallCorrectness != "patch is correct" {
		t.Fatalf("partial = %+v, want extracted overall fields kept", resp)
	}
}

// A malformed findings value in one block is not excused by a valid array in
// another: content was lost, so the model is asked again.
func TestParseReviewResponseMalformedFindingsBesideValidArrayStillInvalid(t *testing.T) {
	content := `{"findings":"invalid"}
{"findings":[],"overall_correctness":"patch is correct","overall_explanation":"e","overall_confidence_score":0.5}`
	_, err := parseReviewResponse(content, SchemaKindReview, ResponseConstraints{})
	var invalid *InvalidResponseError
	if !errors.As(err, &invalid) {
		t.Fatalf("err = %v, want InvalidResponseError", err)
	}
	if !slices.Contains(invalid.MissingFields, "findings (must be an array)") {
		t.Fatalf("missing fields = %v, want to contain findings (must be an array)", invalid.MissingFields)
	}
}

func TestParseReviewResponseStripsLegacyPriorityPrefixes(t *testing.T) {
	content := `{"findings":[{"title":"[P1] Fix nil pointer","body":"b","confidence_score":0.5,"priority":1,"code_location":{"file_path":"f.go","line_range":{"start":1,"end":1}}}],"overall_correctness":"patch is correct","overall_explanation":"e","overall_confidence_score":0.5}`
	resp, err := parseReviewResponse(content, SchemaKindReview, ResponseConstraints{})
	if err != nil {
		t.Fatalf("parseReviewResponse: %v", err)
	}
	if got := resp.Findings[0].Title; got != "Fix nil pointer" {
		t.Fatalf("title = %q, want stripped", got)
	}
	if resp.Findings[0].Priority == nil || *resp.Findings[0].Priority != 1 {
		t.Fatalf("priority = %v, want 1", resp.Findings[0].Priority)
	}
	if resp.Findings[0].ID == "" {
		t.Fatalf("id should be backfilled")
	}
}

func TestParseReviewResponseRescalesMisscaledConfidence(t *testing.T) {
	content := `{"findings":[{"title":"Fix nil pointer","body":"b","confidence_score":90,"priority":1,"code_location":{"file_path":"f.go","line_range":{"start":1,"end":1}}}],"overall_correctness":"patch is correct","overall_explanation":"e","overall_confidence_score":100}`
	resp, err := parseReviewResponse(content, SchemaKindReview, ResponseConstraints{})
	if err != nil {
		t.Fatalf("parseReviewResponse: %v", err)
	}
	if resp.Findings[0].ConfidenceScore != 0.9 {
		t.Fatalf("finding confidence = %f, want 0.9 (rescaled from 90)", resp.Findings[0].ConfidenceScore)
	}
	if resp.OverallConfidenceScore != 1 {
		t.Fatalf("overall confidence = %f, want 1 (rescaled from 100)", resp.OverallConfidenceScore)
	}
}

func TestParseReviewResponseSalvagesStringSuggestionShorthandAsInvalid(t *testing.T) {
	content := `{"findings":[{"title":"Fix nil pointer","body":"b","confidence_score":0.5,"priority":1,"code_location":{"file_path":"f.go","line_range":{"start":7,"end":9}},"suggestions":["Add a regression test."]}],"overall_correctness":"patch is correct","overall_explanation":"e","overall_confidence_score":0.5}`
	resp, err := parseReviewResponse(content, SchemaKindReview, ResponseConstraints{})
	var invalid *InvalidResponseError
	if !errors.As(err, &invalid) {
		t.Fatalf("err = %v, want InvalidResponseError", err)
	}
	if resp == nil || len(resp.Findings) != 1 || len(resp.Findings[0].Suggestions) != 1 {
		t.Fatalf("resp = %+v, want salvaged suggestion", resp)
	}
	if resp.Findings[0].Suggestions[0].Body != "Add a regression test." {
		t.Fatalf("suggestion = %+v", resp.Findings[0].Suggestions[0])
	}
	if !slices.Contains(invalid.MissingFields, "findings[0].suggestions[0].code_location") {
		t.Fatalf("missing fields = %v, want suggestion code_location", invalid.MissingFields)
	}
}

func TestParseReviewResponseSalvagesLegacySuggestionLineRangeAsInvalid(t *testing.T) {
	content := `{"findings":[{"title":"Fix nil pointer","body":"b","confidence_score":0.5,"priority":1,"code_location":{"file_path":"f.go","line_range":{"start":7,"end":9}},"suggestions":[{"body":"Add a regression test.","line_range":{"start":7,"end":9}}]}],"overall_correctness":"patch is correct","overall_explanation":"e","overall_confidence_score":0.5}`
	resp, err := parseReviewResponse(content, SchemaKindReview, ResponseConstraints{})
	var invalid *InvalidResponseError
	if !errors.As(err, &invalid) {
		t.Fatalf("err = %v, want InvalidResponseError", err)
	}
	if resp == nil || len(resp.Findings) != 1 || len(resp.Findings[0].Suggestions) != 1 {
		t.Fatalf("resp = %+v, want salvaged suggestion", resp)
	}
	if got := resp.Findings[0].Suggestions[0].LineRange; got != (model.LineRange{Start: 7, End: 9, Count: 3}) {
		t.Fatalf("line range = %+v, want salvaged legacy range", got)
	}
	if !slices.Contains(invalid.MissingFields, "findings[0].suggestions[0].code_location") {
		t.Fatalf("missing fields = %v, want suggestion code_location", invalid.MissingFields)
	}
}

func TestNormalizeSuggestionCodeLocationsDefaultsMissingFilePath(t *testing.T) {
	suggestions := []model.Suggestion{{
		Body: "fix",
	}}
	fallback := model.CodeLocation{
		FilePath:  "f.go",
		LineRange: model.LineRange{Start: 7, End: 9, Count: 3},
		Language:  "go",
		Content:   "old code",
	}

	normalizeSuggestionCodeLocations(suggestions, fallback)

	got := suggestions[0]
	if got.CodeLocation.FilePath != "f.go" {
		t.Fatalf("suggestion file_path = %q, want fallback path", got.CodeLocation.FilePath)
	}
	if got.CodeLocation.LineRange != fallback.LineRange || got.LineRange != fallback.LineRange {
		t.Fatalf("line ranges = code_location %+v legacy %+v, want %+v", got.CodeLocation.LineRange, got.LineRange, fallback.LineRange)
	}
	if got.CodeLocation.Language != "go" || got.CodeLocation.Content != "old code" {
		t.Fatalf("code location = %+v, want fallback language/content", got.CodeLocation)
	}
}

func TestNormalizeSuggestionCodeLocationsDoesNotBorrowFindingAnchorForDifferentFile(t *testing.T) {
	suggestions := []model.Suggestion{{
		Body: "fix",
		CodeLocation: model.CodeLocation{
			FilePath: "other.go",
		},
	}}
	fallback := model.CodeLocation{
		FilePath:  "f.go",
		LineRange: model.LineRange{Start: 7, End: 9, Count: 3},
		Language:  "go",
		Content:   "old code",
	}

	normalizeSuggestionCodeLocations(suggestions, fallback)

	got := suggestions[0]
	if got.CodeLocation.FilePath != "other.go" {
		t.Fatalf("suggestion file_path = %q, want original path", got.CodeLocation.FilePath)
	}
	if got.CodeLocation.LineRange != (model.LineRange{}) || got.LineRange != (model.LineRange{}) {
		t.Fatalf("line ranges = code_location %+v legacy %+v, want empty", got.CodeLocation.LineRange, got.LineRange)
	}
	if got.CodeLocation.Language != "" || got.CodeLocation.Content != "" {
		t.Fatalf("code location = %+v, want no fallback language/content", got.CodeLocation)
	}
}

func TestParseReviewResponseMergesMultipleBlocks(t *testing.T) {
	content := "First block:\n```json\n" +
		`{"findings":[{"title":"F1","body":"b1","confidence_score":0.5,"priority":1,"code_location":{"file_path":"a.go","line_range":{"start":1,"end":2}}}],"overall_correctness":"patch is correct","overall_explanation":"e1","overall_confidence_score":0.5}` +
		"\n```\n\nSecond block:\n```json\n" +
		`{"findings":[{"title":"F2","body":"b2","confidence_score":0.6,"priority":2,"code_location":{"file_path":"b.go","line_range":{"start":3,"end":4}}}],"overall_confidence_score":0.7}` +
		"\n```\n"
	resp, err := parseReviewResponse(content, SchemaKindReview, ResponseConstraints{})
	if err != nil {
		t.Fatalf("parseReviewResponse: %v", err)
	}
	if len(resp.Findings) != 2 {
		t.Fatalf("findings = %d, want 2: %+v", len(resp.Findings), resp.Findings)
	}
	titles := []string{resp.Findings[0].Title, resp.Findings[1].Title}
	if titles[0] != "F1" || titles[1] != "F2" {
		t.Fatalf("titles = %v", titles)
	}
	if resp.OverallCorrectness != "patch is correct" {
		t.Fatalf("OverallCorrectness = %q, want first-block value preserved", resp.OverallCorrectness)
	}
	if resp.OverallConfidenceScore != 0.7 {
		t.Fatalf("OverallConfidenceScore = %v, want last-non-zero 0.7", resp.OverallConfidenceScore)
	}
}

func TestParseReviewResponseAcceptsRepairedRequiredFieldValidation(t *testing.T) {
	content := `{"findings":[{"title":"Fix nil pointer","body":"b","confidence_score":0.5,"priority":1,"code_location":{"file_path":"f.go","line_range":{"start":1,"end":1}}}],"overall_correctness":"patch is correct","overall_explanation":"e","overall_confidence_score":0.5,}`
	resp, err := parseReviewResponse(content, SchemaKindReview, ResponseConstraints{})
	if err != nil {
		t.Fatalf("parseReviewResponse: %v", err)
	}
	if len(resp.Findings) != 1 {
		t.Fatalf("findings = %d, want 1", len(resp.Findings))
	}
}

func TestParseReviewResponseMergesRepairedLaterBlock(t *testing.T) {
	content := "```json\n" +
		`{"findings":[{"title":"F1","body":"b1","confidence_score":0.5,"priority":1,"code_location":{"file_path":"a.go","line_range":{"start":1,"end":2}}}],"overall_correctness":"patch is correct","overall_explanation":"e1","overall_confidence_score":0.5}` +
		"\n```\n\n```json\n" +
		`{"overall_confidence_score":0.7,}` +
		"\n```"
	resp, err := parseReviewResponse(content, SchemaKindReview, ResponseConstraints{})
	if err != nil {
		t.Fatalf("parseReviewResponse: %v", err)
	}
	if resp.OverallConfidenceScore != 0.7 {
		t.Fatalf("OverallConfidenceScore = %v, want repaired later block value", resp.OverallConfidenceScore)
	}
}

func TestParseReviewResponsePreservesExplicitEmptyFindingsAcrossBlocks(t *testing.T) {
	content := `{"findings":[]}` + "\n" +
		`{"overall_correctness":"patch is correct","overall_explanation":"e","overall_confidence_score":0.5}`
	resp, err := parseReviewResponse(content, SchemaKindReview, ResponseConstraints{})
	if err != nil {
		t.Fatalf("parseReviewResponse: %v", err)
	}
	if resp.Findings == nil {
		t.Fatalf("Findings = nil, want explicit empty slice preserved")
	}
	if len(resp.Findings) != 0 {
		t.Fatalf("findings = %d, want 0", len(resp.Findings))
	}
}

func TestParseVerifyResponseAcceptsRepairedRequiredFieldValidation(t *testing.T) {
	content := `{"id":"11111111-1111-4111-8111-111111111111","verdict":"confirmed","gate":"confirm","priority":1,"confidence_score":0.8,"remarks":"ok",}`
	resp, err := parseVerifyResponse(content)
	if err != nil {
		t.Fatalf("parseVerifyResponse: %v", err)
	}
	if resp.Verification == nil || resp.Verification.Priority != 1 {
		t.Fatalf("verification = %+v", resp.Verification)
	}
}

func TestParseReviewResponseHarvestsBareFinding(t *testing.T) {
	content := "```json\n" +
		`{"findings":[{"title":"F1","body":"b1","confidence_score":0.5,"priority":1,"code_location":{"file_path":"a.go","line_range":{"start":1,"end":2}}}],"overall_correctness":"patch is correct","overall_explanation":"e","overall_confidence_score":0.5}` +
		"\n```\n\nExtra finding noticed in prose:\n" +
		`{"title":"F2","body":"b2","confidence_score":0.4,"priority":2,"code_location":{"file_path":"b.go","line_range":{"start":7,"end":8}}}`
	resp, err := parseReviewResponse(content, SchemaKindReview, ResponseConstraints{})
	if err != nil {
		t.Fatalf("parseReviewResponse: %v", err)
	}
	if len(resp.Findings) != 2 {
		t.Fatalf("findings = %d, want 2: %+v", len(resp.Findings), resp.Findings)
	}
	if resp.Findings[1].Title != "F2" {
		t.Fatalf("Findings[1].Title = %q, want F2", resp.Findings[1].Title)
	}
}

func TestParseReviewResponseHarvestsFindingsArray(t *testing.T) {
	content := "```json\n" +
		`{"findings":[{"title":"F1","body":"b1","confidence_score":0.5,"priority":1,"code_location":{"file_path":"a.go","line_range":{"start":1,"end":2}}}],"overall_correctness":"patch is correct","overall_explanation":"e","overall_confidence_score":0.5}` +
		"\n```\n\nAdditional findings:\n" +
		`[{"title":"F2","body":"b2","confidence_score":0.4,"priority":2,"code_location":{"file_path":"b.go","line_range":{"start":7,"end":8}}},{"title":"F3","body":"b3","confidence_score":0.3,"priority":3,"code_location":{"file_path":"c.go","line_range":{"start":9,"end":10}}}]`
	resp, err := parseReviewResponse(content, SchemaKindReview, ResponseConstraints{})
	if err != nil {
		t.Fatalf("parseReviewResponse: %v", err)
	}
	if len(resp.Findings) != 3 {
		t.Fatalf("findings = %d, want 3: %+v", len(resp.Findings), resp.Findings)
	}
	if resp.Findings[2].Title != "F3" {
		t.Fatalf("Findings[2].Title = %q, want F3", resp.Findings[2].Title)
	}
}

func TestParseReviewResponseAttachesBareSuggestionToLastFinding(t *testing.T) {
	content := "```json\n" +
		`{"findings":[{"title":"F1","body":"b1","confidence_score":0.5,"priority":1,"code_location":{"file_path":"a.go","line_range":{"start":1,"end":2}}}],"overall_correctness":"patch is correct","overall_explanation":"e","overall_confidence_score":0.5}` +
		"\n```\n\nAlso suggest:\n" +
		`{"body":"Add a regression test","line_range":{"start":5,"end":5}}`
	resp, err := parseReviewResponse(content, SchemaKindReview, ResponseConstraints{})
	if err != nil {
		t.Fatalf("parseReviewResponse: %v", err)
	}
	if len(resp.Findings) != 1 {
		t.Fatalf("findings = %d, want 1: %+v", len(resp.Findings), resp.Findings)
	}
	suggestions := resp.Findings[0].Suggestions
	if len(suggestions) != 1 {
		t.Fatalf("Suggestions = %+v, want one attached", suggestions)
	}
	if suggestions[0].Body != "Add a regression test" {
		t.Fatalf("Suggestion.Body = %q", suggestions[0].Body)
	}
	if suggestions[0].LineRange.Start != 5 || suggestions[0].LineRange.End != 5 {
		t.Fatalf("Suggestion.LineRange = %+v, want 5..5", suggestions[0].LineRange)
	}
}

func TestParseReviewResponseDropsBareSuggestionWithoutAnchor(t *testing.T) {
	content := "Stray suggestion appearing first:\n" +
		`{"body":"Add a regression test","line_range":{"start":5,"end":5}}` +
		"\n\n```json\n" +
		`{"findings":[{"title":"F1","body":"b1","confidence_score":0.5,"priority":1,"code_location":{"file_path":"a.go","line_range":{"start":1,"end":2}}}],"overall_correctness":"patch is correct","overall_explanation":"e","overall_confidence_score":0.5}` +
		"\n```"
	resp, err := parseReviewResponse(content, SchemaKindReview, ResponseConstraints{})
	if err != nil {
		t.Fatalf("parseReviewResponse: %v", err)
	}
	if len(resp.Findings) != 1 {
		t.Fatalf("findings = %d, want 1: %+v", len(resp.Findings), resp.Findings)
	}
	if len(resp.Findings[0].Suggestions) != 0 {
		t.Fatalf("Suggestions = %+v, want none (no anchor before snippet)", resp.Findings[0].Suggestions)
	}
}

func TestParseReviewResponseRejectsUnparsedRawFindingCandidates(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{
			name: "unrelated array candidate",
			content: `["note"]` + "\n" +
				`{"overall_correctness":"patch is correct","overall_explanation":"e","overall_confidence_score":0.5}`,
		},
		{
			name: "malformed finding item",
			content: `{"findings":[{"title":"Fix","body":"b","confidence_score":0.5,"priority":"high","code_location":{"file_path":"f.go","line_range":{"start":1,"end":1}}}]}` + "\n" +
				`{"overall_correctness":"patch is correct","overall_explanation":"e","overall_confidence_score":0.5}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseReviewResponse(tc.content, SchemaKindReview, ResponseConstraints{})
			var invalid *InvalidResponseError
			if !errors.As(err, &invalid) {
				t.Fatalf("err = %v, want InvalidResponseError", err)
			}
			found := false
			for _, m := range invalid.MissingFields {
				if strings.HasPrefix(m, "findings") {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("missing fields = %v, want findings entry", invalid.MissingFields)
			}
		})
	}
}

func TestParseReviewResponseIgnoresBareObjectThatParsedFallbackRejects(t *testing.T) {
	content := `{"title":""}` + "\n" +
		`{"title":"Fix","body":"b","confidence_score":0.5,"priority":1,"code_location":{"file_path":"f.go","line_range":{"start":1,"end":1}}}` + "\n" +
		`{"overall_correctness":"patch is correct","overall_explanation":"e","overall_confidence_score":0.5}`
	resp, err := parseReviewResponse(content, SchemaKindReview, ResponseConstraints{})
	if err != nil {
		t.Fatalf("parseReviewResponse: %v", err)
	}
	if len(resp.Findings) != 1 {
		t.Fatalf("findings = %d, want 1: %+v", len(resp.Findings), resp.Findings)
	}
	if resp.Findings[0].Title != "Fix" {
		t.Fatalf("finding title = %q, want Fix", resp.Findings[0].Title)
	}
}

func TestParseReviewResponseFlagsMissingPriority(t *testing.T) {
	content := `{"findings":[{"id":"11111111-1111-4111-8111-111111111111","title":"Fix nil pointer","body":"b","confidence_score":0.5,"code_location":{"file_path":"f.go","line_range":{"start":1,"end":1}}}],"overall_correctness":"patch is correct","overall_explanation":"e","overall_confidence_score":0.5}`
	_, err := parseReviewResponse(content, SchemaKindReview, ResponseConstraints{})
	var invalid *InvalidResponseError
	if !errors.As(err, &invalid) {
		t.Fatalf("err = %v, want InvalidResponseError", err)
	}
	wantField := "findings[0].priority"
	found := slices.Contains(invalid.MissingFields, wantField)
	if !found {
		t.Fatalf("missing fields = %v, want %q", invalid.MissingFields, wantField)
	}
}

func TestParseReviewResponseDoesNotBackfillIDOnInvalidResponse(t *testing.T) {
	content := `{"findings":[{"title":"Fix nil pointer","body":"b","confidence_score":0.5,"code_location":{"file_path":"f.go","line_range":{"start":1,"end":1}}}],"overall_correctness":"patch is correct","overall_explanation":"e","overall_confidence_score":0.5}`
	resp, err := parseReviewResponse(content, SchemaKindReview, ResponseConstraints{})
	if _, ok := errors.AsType[*InvalidResponseError](err); !ok {
		t.Fatalf("err = %v, want InvalidResponseError", err)
	}
	if resp == nil || len(resp.Findings) != 1 {
		t.Fatalf("resp = %#v, want one raw finding", resp)
	}
	if resp.Findings[0].ID != "" {
		t.Fatalf("id = %q, want raw missing ID preserved on invalid response", resp.Findings[0].ID)
	}
}

func TestParseReviewResponseFlagsOutOfRangePriority(t *testing.T) {
	content := `{"findings":[{"id":"11111111-1111-4111-8111-111111111111","title":"Fix","body":"b","confidence_score":0.5,"priority":7,"code_location":{"file_path":"f.go","line_range":{"start":1,"end":1}}}],"overall_correctness":"patch is correct","overall_explanation":"e","overall_confidence_score":0.5}`
	_, err := parseReviewResponse(content, SchemaKindReview, ResponseConstraints{})
	var invalid *InvalidResponseError
	if !errors.As(err, &invalid) {
		t.Fatalf("err = %v, want InvalidResponseError", err)
	}
	found := false
	for _, m := range invalid.MissingFields {
		if strings.HasPrefix(m, "findings[0].priority") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("missing fields = %v, want findings[0].priority entry", invalid.MissingFields)
	}
}

func TestParseJSONResponseAcceptsArbitraryJSON(t *testing.T) {
	content := `{"check":"json_capability","status":"ok","confidence_score":0.9}`
	if _, err := parseReviewResponse(content, SchemaKindJSON, ResponseConstraints{}); err != nil {
		t.Fatalf("parseReviewResponse: %v", err)
	}
}

func TestParseJSONResponseRejectsUnparseableOutput(t *testing.T) {
	_, err := parseReviewResponse("not json", SchemaKindJSON, ResponseConstraints{})
	if _, ok := errors.AsType[*InvalidResponseError](err); !ok {
		t.Fatalf("err = %v, want InvalidResponseError", err)
	}
}

func TestParseFinalizeResponseRequiresFinalization(t *testing.T) {
	content := `{"findings":[{"id":"11111111-1111-4111-8111-111111111111","title":"Fix","body":"b","confidence_score":0.5,"priority":1,"code_location":{"file_path":"f.go","line_range":{"start":1,"end":1}},"verification":{"id":"11111111-1111-4111-8111-111111111111","verdict":"confirmed","gate":"confirm","priority":1,"confidence_score":0.8,"remarks":"confirmed"}}],"overall_correctness":"patch is correct","overall_explanation":"e","overall_confidence_score":0.5}`
	_, err := parseReviewResponse(content, SchemaKindFinalize, ResponseConstraints{})
	var invalid *InvalidResponseError
	if !errors.As(err, &invalid) {
		t.Fatalf("err = %v, want InvalidResponseError", err)
	}
	found := slices.Contains(invalid.MissingFields, "findings[0].finalization")
	if !found {
		t.Fatalf("missing fields = %v, want findings[0].finalization", invalid.MissingFields)
	}
}

func TestParseFinalizeResponseAcceptsFinalization(t *testing.T) {
	content := `{"findings":[{"id":"11111111-1111-4111-8111-111111111111","title":"Fix","body":"b","confidence_score":0.5,"priority":1,"code_location":{"file_path":"f.go","line_range":{"start":1,"end":1},"content":"old code"},"verification":{"id":"11111111-1111-4111-8111-111111111111","verdict":"confirmed","gate":"confirm","priority":1,"confidence_score":0.8,"remarks":"confirmed"},"finalization":{"title":"Final fix","body":"final body","priority":1,"confidence_score":0.7,"remarks":"keep","suggestions":[{"body":"final suggestion","code_location":{"file_path":"f.go","line_range":{"start":1,"end":1,"count":1},"content":"old code"}}]}}],"overall_correctness":"patch is correct","overall_explanation":"e","overall_confidence_score":0.5}`
	resp, err := parseReviewResponse(content, SchemaKindFinalize, ResponseConstraints{})
	if err != nil {
		t.Fatalf("parseReviewResponse: %v", err)
	}
	if resp.Findings[0].Finalization == nil {
		t.Fatal("finalization nil")
	}
	if resp.Findings[0].Finalization.Remarks != "keep" {
		t.Fatalf("finalization.remarks = %q", resp.Findings[0].Finalization.Remarks)
	}
	if resp.Findings[0].Finalization.Title != "Final fix" || resp.Findings[0].Finalization.Body != "final body" {
		t.Fatalf("finalization title/body = %#v", resp.Findings[0].Finalization)
	}
	suggestions := resp.Findings[0].Finalization.Suggestions
	if len(suggestions) != 1 || suggestions[0].Body != "final suggestion" {
		t.Fatalf("finalization.suggestions = %#v", suggestions)
	}
	if suggestions[0].LineRange != (model.LineRange{Start: 1, End: 1, Count: 1}) {
		t.Fatalf("finalization.suggestions[0].line_range = %+v, want code_location range", suggestions[0].LineRange)
	}
}

func TestParseFinalizeResponseSalvagesSuggestionWithoutLocationAsInvalid(t *testing.T) {
	content := `{"findings":[{"id":"11111111-1111-4111-8111-111111111111","title":"Fix","body":"b","confidence_score":0.5,"priority":1,"code_location":{"file_path":"f.go","line_range":{"start":1,"end":1},"content":"old code"},"verification":{"id":"11111111-1111-4111-8111-111111111111","verdict":"confirmed","gate":"confirm","priority":1,"confidence_score":0.8,"remarks":"confirmed"},"finalization":{"title":"Final fix","body":"final body","priority":1,"remarks":"keep","suggestions":[{"body":"final suggestion"}]}}],"overall_correctness":"patch is correct","overall_explanation":"e","overall_confidence_score":0.5}`
	resp, err := parseReviewResponse(content, SchemaKindFinalize, ResponseConstraints{})
	var invalid *InvalidResponseError
	if !errors.As(err, &invalid) {
		t.Fatalf("err = %v, want InvalidResponseError", err)
	}
	if resp == nil || len(resp.Findings) != 1 || resp.Findings[0].Finalization == nil || len(resp.Findings[0].Finalization.Suggestions) != 1 {
		t.Fatalf("resp = %+v, want salvaged finalization suggestion", resp)
	}
	if !slices.Contains(invalid.MissingFields, "findings[0].finalization.suggestions[0].code_location") {
		t.Fatalf("missing fields = %v, want finalization suggestion code_location", invalid.MissingFields)
	}
}

func TestParseMergeResponseRequiresVerification(t *testing.T) {
	content := `{"findings":[{"id":"11111111-1111-4111-8111-111111111111","title":"Fix","body":"b","confidence_score":0.5,"priority":1,"code_location":{"file_path":"f.go","line_range":{"start":1,"end":1}}}],"overall_correctness":"patch is correct","overall_explanation":"e","overall_confidence_score":0.5}`
	_, err := parseReviewResponse(content, SchemaKindMerge, ResponseConstraints{})
	var invalid *InvalidResponseError
	if !errors.As(err, &invalid) {
		t.Fatalf("err = %v, want InvalidResponseError", err)
	}
	found := slices.Contains(invalid.MissingFields, "findings[0].verification")
	if !found {
		t.Fatalf("missing fields = %v, want findings[0].verification", invalid.MissingFields)
	}
}

func TestParseMergeResponseAcceptsVerification(t *testing.T) {
	content := `{"findings":[{"id":"11111111-1111-4111-8111-111111111111","title":"Fix","body":"b","confidence_score":0.5,"priority":1,"code_location":{"file_path":"f.go","line_range":{"start":1,"end":1}},"verification":{"id":"11111111-1111-4111-8111-111111111111","verdict":"confirmed","gate":"confirm","priority":1,"confidence_score":0.8,"remarks":"confirmed"}}],"overall_correctness":"patch is correct","overall_explanation":"e","overall_confidence_score":0.5}`
	resp, err := parseReviewResponse(content, SchemaKindMerge, ResponseConstraints{})
	if err != nil {
		t.Fatalf("parseReviewResponse: %v", err)
	}
	if resp.Findings[0].Verification == nil {
		t.Fatal("verification nil")
	}
}

func TestParseFinalizeResponseRequiresVerification(t *testing.T) {
	content := `{"findings":[{"id":"11111111-1111-4111-8111-111111111111","title":"Fix","body":"b","confidence_score":0.5,"priority":1,"code_location":{"file_path":"f.go","line_range":{"start":1,"end":1}},"finalization":{"title":"Final fix","body":"final body","priority":1,"remarks":"keep"}}],"overall_correctness":"patch is correct","overall_explanation":"e","overall_confidence_score":0.5}`
	_, err := parseReviewResponse(content, SchemaKindFinalize, ResponseConstraints{})
	var invalid *InvalidResponseError
	if !errors.As(err, &invalid) {
		t.Fatalf("err = %v, want InvalidResponseError", err)
	}
	found := slices.Contains(invalid.MissingFields, "findings[0].verification")
	if !found {
		t.Fatalf("missing fields = %v, want findings[0].verification", invalid.MissingFields)
	}
}

func TestParseFinalizeResponseFlagsInvalidVerificationID(t *testing.T) {
	content := `{"findings":[{"id":"11111111-1111-4111-8111-111111111111","title":"Fix","body":"b","confidence_score":0.5,"priority":1,"code_location":{"file_path":"f.go","line_range":{"start":1,"end":1}},"verification":{"id":"not-a-uuid","verdict":"confirmed","gate":"confirm","priority":1,"confidence_score":0.8,"remarks":"confirmed"},"finalization":{"title":"Final fix","body":"final body","priority":1,"confidence_score":0.7,"remarks":"keep"}}],"overall_correctness":"patch is correct","overall_explanation":"e","overall_confidence_score":0.5}`
	_, err := parseReviewResponse(content, SchemaKindFinalize, ResponseConstraints{})
	var invalid *InvalidResponseError
	if !errors.As(err, &invalid) {
		t.Fatalf("err = %v, want InvalidResponseError", err)
	}
	want := "findings[0].verification.id (must be UUID)"
	found := slices.Contains(invalid.MissingFields, want)
	if !found {
		t.Fatalf("missing fields = %v, want %q", invalid.MissingFields, want)
	}
}

// Regression: schema intentionally omits finalization.confidence_score (it is
// computed in code). The parser must not require it; otherwise every JSON-
// schema-mode finalize call would fail with InvalidResponseError.
func TestParseFinalizeResponseAcceptsFinalizationWithoutConfidenceScore(t *testing.T) {
	content := `{"findings":[{"id":"11111111-1111-4111-8111-111111111111","title":"Fix","body":"b","confidence_score":0.5,"priority":1,"code_location":{"file_path":"f.go","line_range":{"start":1,"end":1}},"verification":{"id":"11111111-1111-4111-8111-111111111111","verdict":"confirmed","gate":"confirm","priority":1,"confidence_score":0.8,"remarks":"confirmed"},"finalization":{"title":"Final fix","body":"final body","priority":1,"remarks":"keep"}}],"overall_correctness":"patch is correct","overall_explanation":"e","overall_confidence_score":0.5}`
	resp, err := parseReviewResponse(content, SchemaKindFinalize, ResponseConstraints{})
	if err != nil {
		t.Fatalf("parseReviewResponse: %v", err)
	}
	if resp.Findings[0].Finalization == nil {
		t.Fatal("finalization nil")
	}
	if resp.Findings[0].Finalization.Title != "Final fix" {
		t.Fatalf("finalization.title = %q", resp.Findings[0].Finalization.Title)
	}
}

// --- fixes from full repo review 2026-07 ---

// Fix: 429 retries are unbounded per attempt count; a total-wait budget must
// terminate them so a hard rate limit cannot stall a lane indefinitely.
func TestClientReviewStops429RetriesAfterTotalRateLimitBudget(t *testing.T) {
	var attempts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		http.Error(w, "Provider returned error: rate limited. Try again in 1ms", http.StatusTooManyRequests)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	client.retrier.InitialBackoff = 10 * time.Millisecond
	client.retrier.MaxBackoff = 10 * time.Millisecond
	client.retrier.MaxTotalRateLimitWait = 25 * time.Millisecond
	stubJitter(client.retrier)

	_, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  "user",
	})
	if err == nil {
		t.Fatal("expected rate limit error")
	}
	// The budget is not spent when the loop stops — the next wait simply does not
	// fit in what is left — so the message reports both numbers rather than
	// claiming the whole budget went by.
	if !strings.Contains(err.Error(), "rate limit wait budget of 25ms exhausted after waiting 20ms") {
		t.Fatalf("error = %v, want total rate limit budget message", err)
	}
	if !strings.Contains(err.Error(), "429") {
		t.Fatalf("error = %v, want wrapped 429 status error", err)
	}
	// Two 10ms waits fit the 25ms budget; the third would exceed it.
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3", attempts)
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// Fix: reviewStream leaked one cancellable child context per failed stream
// open (both the retry `continue` and the terminal `return` branches).
func TestClientReviewCancelsStreamContextWhenOpenFails(t *testing.T) {
	var attempts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			http.Error(w, "upstream hiccup", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "bad request", http.StatusBadRequest)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	client.retrier.InitialBackoff = time.Millisecond
	client.retrier.MaxBackoff = time.Millisecond
	stubJitter(client.retrier)

	var mu sync.Mutex
	var requestCtxs []context.Context
	base := client.httpClient.Transport
	client.httpClient.Transport = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		requestCtxs = append(requestCtxs, req.Context())
		mu.Unlock()
		return base.RoundTrip(req)
	})

	_, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  "user",
	})
	if err == nil {
		t.Fatal("expected error from 400 response")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requestCtxs) != 2 {
		t.Fatalf("captured %d request contexts, want 2", len(requestCtxs))
	}
	for i, ctx := range requestCtxs {
		if ctx.Err() == nil {
			t.Fatalf("stream context %d not canceled after failed open", i+1)
		}
	}
}

// Fix: ParseBool ran first and turned "1"/"0" into booleans, corrupting
// numeric arguments recovered from XML-style tool calls; boolean parsing must
// also reject ParseBool's "t"/"TRUE"/... spellings.
func TestParseXMLToolCallArgumentValueParsesNumbersBeforeBools(t *testing.T) {
	cases := []struct {
		in   string
		want any
	}{
		{"1", 1},
		{"0", 0},
		{"-3", -3},
		{"2.5", json.Number("2.5")},
		{"+5.0", json.Number("5.0")},
		{"05.0", json.Number("5.0")},
		{"-000.50e+1", json.Number("-0.50e+1")},
		{".5", json.Number("0.5")},
		{"5.", json.Number("5")},
		{"+005.0000000000000001", json.Number("5.0000000000000001")},
		{"+009223372036854775809", json.Number("9223372036854775809")},
		{"5.0000000000000001", json.Number("5.0000000000000001")},
		{"9223372036854775809", json.Number("9223372036854775809")},
		{"9_007_199_254_740_993", json.Number("9007199254740993")},
		{"+01_000.0_5e-1_0", json.Number("1000.05e-10")},
		{"0x1p2", json.Number("4")},
		{"-0X1.8P-1", json.Number("-0.75")},
		{"0x20_0000_0000_0001p0", json.Number("9007199254740993")},
		{"0x1.00000000000001p0", json.Number("1.00000000000000001387778780781445675529539585113525390625")},
		{"0x1p1024", "0x1p1024"},
		{"-0x0.0p-99", json.Number("0")},
		{"0x1p-10000000", "0x1p-10000000"},
		{"0x1p", "0x1p"},
		{"1__000", "1__000"},
		{"1_.0", "1_.0"},
		{"1e309", "1e309"},
		{"-1_0e308", "-1_0e308"},
		{"+-5.0", "+-5.0"},
		{".", "."},
		{"1e", "1e"},
		{"05.0ms", "05.0ms"},
		{"true", true},
		{"false", false},
		{"True", "True"},
		{"TRUE", "TRUE"},
		{"t", "t"},
		{"F", "F"},
		{"hello", "hello"},
	}
	for _, tc := range cases {
		if got := parseXMLToolCallArgumentValue(tc.in); got != tc.want {
			t.Errorf("parseXMLToolCallArgumentValue(%q) = %v (%T), want %v (%T)", tc.in, got, got, tc.want, tc.want)
		}
	}
}

// Fix: empty/whitespace-only tool-call arguments were dropped by sanitize,
// which also removed the paired tool-result message from the history.
func TestNormalizeToolCallArgumentsEmptyBecomesEmptyObject(t *testing.T) {
	for _, in := range []string{"", "   ", "\n\t "} {
		got, ok := NormalizeToolCallArguments(in)
		if !ok || got != "{}" {
			t.Fatalf("NormalizeToolCallArguments(%q) = %q, %t; want {}, true", in, got, ok)
		}
	}
}

func TestSanitizeMessageHistoryKeepsEmptyArgumentToolCalls(t *testing.T) {
	messages := []Message{
		{Role: openai.ChatMessageRoleAssistant, ToolCalls: []ToolCall{{ID: "call-1", Name: "list_files", Arguments: ""}}},
		{Role: openai.ChatMessageRoleTool, ToolCallID: "call-1", Content: "README.md"},
	}
	sanitized := sanitizeMessageHistory(messages)
	if len(sanitized) != 2 {
		t.Fatalf("sanitized message count = %d, want 2 (tool call and paired result kept)", len(sanitized))
	}
	if got := sanitized[0].ToolCalls[0].Arguments; got != "{}" {
		t.Fatalf("tool call arguments = %q, want {}", got)
	}
}

// Fix: an EOF without the final usage chunk was always treated as a retryable
// interruption, even when the provider had signaled completion via a finish
// reason; the complete response was discarded and re-requested.
func TestClientReviewAcceptsEOFWithFinishReasonWithoutUsage(t *testing.T) {
	var attempts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-1",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{
				{
					"index": 0,
					"delta": map[string]any{
						"content": `{"findings":[],"overall_correctness":"patch is correct","overall_explanation":"summary","overall_confidence_score":0.9}`,
					},
					"finish_reason": "stop",
				},
			},
		})
		writeSSEDone(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	client.retrier.InitialBackoff = time.Millisecond
	client.retrier.MaxBackoff = time.Millisecond

	resp, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  "user",
	})
	if err != nil {
		t.Fatal(err)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1 (finish reason marks the stream complete)", attempts)
	}
	if resp.TokensUsed != (model.TokenUsage{}) {
		t.Fatalf("tokens used = %+v, want zeroed usage", resp.TokensUsed)
	}
}

// A usage-less EOF without any finish reason stays a retryable interruption.
func TestClientReviewStillRetriesEOFWithoutFinishReasonOrUsage(t *testing.T) {
	var attempts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			writeSSEChunk(t, w, map[string]any{
				"id":      "chunk-1",
				"object":  "chat.completion.chunk",
				"created": 1,
				"model":   "model",
				"choices": []map[string]any{
					{"index": 0, "delta": map[string]any{"content": "partial"}},
				},
			})
			writeSSEDone(t, w)
			return
		}
		writeValidReviewSSE(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	client.retrier.InitialBackoff = time.Millisecond
	client.retrier.MaxBackoff = time.Millisecond

	resp, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  "user",
	})
	if err != nil {
		t.Fatal(err)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2 (interrupted stream retried once)", attempts)
	}
	if resp.TokensUsed.TotalTokens != 6 {
		t.Fatalf("total tokens = %d, want 6", resp.TokensUsed.TotalTokens)
	}
}

// Fix: when the API rejected every reasoning effort attempt, Review fell
// through to "llm: internal error: reasoning fallback loop completed without
// returning" and hid the actual API error.
func TestClientReviewAllEffortsRejectedSurfacesAPIError(t *testing.T) {
	var attempts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.WriteHeader(http.StatusBadRequest)
		if _, err := fmt.Fprint(w, "Failed to validate the request: unsupported parameter value for this endpoint"); err != nil {
			t.Fatalf("write error: %v", err)
		}
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	_, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:    "system",
		UserContent:     "user",
		ReasoningEffort: "medium",
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "internal error") {
		t.Fatalf("error = %v, want the API rejection instead of the internal-error fallthrough", err)
	}
	if !strings.Contains(err.Error(), "all reasoning efforts rejected") {
		t.Fatalf("error = %v, want all-efforts-rejected context", err)
	}
	if !strings.Contains(err.Error(), "unsupported parameter value") {
		t.Fatalf("error = %v, want underlying API error text", err)
	}
	// medium, low, minimal, none, off were all attempted and rejected.
	if attempts != 5 {
		t.Fatalf("attempts = %d, want 5", attempts)
	}
}

// Fix: TokensUsed only reported the final attempt's usage; spend from failed
// effort-fallback attempts (and no-tools retries) was silently dropped.
func TestClientReviewAccumulatesTokenUsageAcrossEffortFallbacks(t *testing.T) {
	var attempts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			// Reasoning-only + finish reason "length": budget exhausted after a
			// complete stream that reported 4/2/6 usage.
			writeReasoningLengthSSE(t, w)
			return
		}
		writeValidReviewSSE(t, w) // usage 4/2/6
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	resp, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:    "system",
		UserContent:     "user",
		ReasoningEffort: "medium",
	})
	if err != nil {
		t.Fatal(err)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
	want := model.TokenUsage{PromptTokens: 8, CompletionTokens: 4, TotalTokens: 12}
	if resp.TokensUsed != want {
		t.Fatalf("tokens used = %+v, want %+v (both attempts accumulated)", resp.TokensUsed, want)
	}
}

// Fix: extra_body values for credential-like keys (key/token/secret/auth/
// password/credential, case-insensitive) leaked into the request payload log.
func TestRequestPayloadForLogRedactsSensitiveExtraBodyValues(t *testing.T) {
	extraBody := map[string]any{
		"api_key":       "sk-super-secret",
		"Authorization": "Bearer abc123",
		"custom_token":  "tok-value",
		"PASSWORD":      "hunter2",
		"top_k":         20,
		// Sensitive keys nested in sub-objects and arrays must be redacted too.
		"headers": map[string]any{
			"x-api-key":  "nested-secret",
			"user-agent": "nickpit",
		},
		"fallbacks": []any{
			map[string]any{"credentials": "deep-secret", "model": "alt"},
			"plain-string",
		},
	}
	logPayload, err := requestPayloadForLog(openai.ChatCompletionRequest{Model: "model"}, extraBody)
	if err != nil {
		t.Fatalf("requestPayloadForLog returned error: %v", err)
	}
	got := string(logPayload)
	for _, secret := range []string{"sk-super-secret", "Bearer abc123", "tok-value", "hunter2", "nested-secret", "deep-secret"} {
		if strings.Contains(got, secret) {
			t.Fatalf("log payload leaks %q:\n%s", secret, got)
		}
	}
	for _, key := range []string{`"api_key"`, `"Authorization"`, `"custom_token"`, `"PASSWORD"`} {
		if !strings.Contains(got, key) {
			t.Fatalf("log payload should keep key %s visible:\n%s", key, got)
		}
	}
	if count := strings.Count(got, `"[redacted]"`); count != 6 {
		t.Fatalf("redacted %d values, want 6:\n%s", count, got)
	}
	for _, visible := range []string{`"top_k":20`, `"user-agent":"nickpit"`, `"model":"alt"`, `"plain-string"`} {
		if !strings.Contains(got, visible) {
			t.Fatalf("non-sensitive extra_body value %s must stay visible:\n%s", visible, got)
		}
	}
	// The map used for the real request must stay untouched, nested too.
	if extraBody["api_key"] != "sk-super-secret" {
		t.Fatalf("extra body mutated: %v", extraBody["api_key"])
	}
	if extraBody["headers"].(map[string]any)["x-api-key"] != "nested-secret" {
		t.Fatalf("nested extra body mutated: %v", extraBody["headers"])
	}
}

func TestMergeToolCallDeltas(t *testing.T) {
	idx := func(i int) *int { return &i }
	delta := func(index *int, id, name, arguments string) openai.ToolCall {
		return openai.ToolCall{
			Index:    index,
			ID:       id,
			Function: openai.FunctionCall{Name: name, Arguments: arguments},
		}
	}
	tests := []struct {
		name   string
		deltas []openai.ToolCall
		want   []ToolCall
	}{
		{
			name: "indexed deltas keep positional merge",
			deltas: []openai.ToolCall{
				delta(idx(0), "call_1", "inspect_file", `{"path":"a`),
				delta(idx(1), "call_2", "list_dir", `{"dir":"x"}`),
				delta(idx(0), "", "", `.go"}`),
			},
			want: []ToolCall{
				{ID: "call_1", Name: "inspect_file", Arguments: `{"path":"a.go"}`},
				{ID: "call_2", Name: "list_dir", Arguments: `{"dir":"x"}`},
			},
		},
		{
			name: "no-index complete parallel calls stay separate",
			deltas: []openai.ToolCall{
				delta(nil, "call_1", "inspect_file", `{"path":"a.go"}`),
				delta(nil, "call_2", "inspect_file", `{"path":"b.go"}`),
				delta(nil, "call_3", "list_dir", `{"dir":"x"}`),
			},
			want: []ToolCall{
				{ID: "call_1", Name: "inspect_file", Arguments: `{"path":"a.go"}`},
				{ID: "call_2", Name: "inspect_file", Arguments: `{"path":"b.go"}`},
				{ID: "call_3", Name: "list_dir", Arguments: `{"dir":"x"}`},
			},
		},
		{
			name: "no-index continuation chunks extend the latest call",
			deltas: []openai.ToolCall{
				delta(nil, "call_1", "inspect_file", `{"path":"ex`),
				delta(nil, "", "", `tra.go"}`),
				delta(nil, "call_2", "list_dir", `{"dir":"s`),
				delta(nil, "", "", `rc"}`),
			},
			want: []ToolCall{
				{ID: "call_1", Name: "inspect_file", Arguments: `{"path":"extra.go"}`},
				{ID: "call_2", Name: "list_dir", Arguments: `{"dir":"src"}`},
			},
		},
		{
			name: "no-index repeated same id continues the same call",
			deltas: []openai.ToolCall{
				delta(nil, "call_1", "inspect_file", `{"path":"a`),
				delta(nil, "call_1", "", `.go"}`),
			},
			want: []ToolCall{
				{ID: "call_1", Name: "inspect_file", Arguments: `{"path":"a.go"}`},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var builders []*toolCallBuilder
			for _, d := range tc.deltas {
				mergeToolCallDeltas(&builders, []openai.ToolCall{d})
			}
			got := finalizeToolCalls(builders)
			if len(got) != len(tc.want) {
				t.Fatalf("tool calls = %#v, want %#v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("tool call %d = %#v, want %#v", i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestClientReviewAbortsAndRetriesStalledStream(t *testing.T) {
	var attempts int
	release := make(chan struct{})
	defer close(release)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		// Send response headers and a single chunk, then stall forever: the
		// idle-stream watchdog, not any header timeout, must abort the stream.
		writeSSEChunk(t, w, map[string]any{
			"id":      "chunk-1",
			"object":  "chat.completion.chunk",
			"created": 1,
			"model":   "model",
			"choices": []map[string]any{
				{
					"index": 0,
					"delta": map[string]any{"content": `{"findings":`},
				},
			},
		})
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	client.idleStreamTimeout = 50 * time.Millisecond
	client.retrier.MaxRetries = 1
	client.retrier.InitialBackoff = time.Millisecond
	client.retrier.MaxBackoff = time.Millisecond

	start := time.Now()
	_, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  "user",
	})
	if err == nil {
		t.Fatal("expected error for stalled stream")
	}
	if !strings.Contains(err.Error(), "no data received") {
		t.Fatalf("err = %v, want idle-stream watchdog error", err)
	}
	// The stall is classified as a retryable transport error, so the request
	// must have been attempted again before surfacing.
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2 (stalled stream must be retried)", attempts)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("review took %s, watchdog did not fire", elapsed)
	}

	var readErr *streamReadError
	if !errors.As(err, &readErr) {
		t.Fatalf("err = %T, want *streamReadError", err)
	}
	if !retryableStreamReadError(readErr) {
		t.Fatalf("stalled-stream error must classify as retryable: %v", err)
	}
}

// --- fixes from review round 2026-08 ---

// An urgent call climbs the reasoning-effort ladder instead of descending it, so
// its retry line must not claim the effort was lowered.
func TestClientReviewUrgentLadderReportsHigherEffort(t *testing.T) {
	var attempts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		if attempts == 1 {
			writeReasoningLengthSSE(t, w)
			return
		}
		writeValidReviewSSE(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	var logs bytes.Buffer
	logger := logging.New(&logs, false, false)
	logger.SetShowProgress(true)
	client.SetLogger(logger)

	if _, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:    "system",
		UserContent:     "user",
		ReasoningEffort: "high",
		Urgent:          true,
	}); err != nil {
		t.Fatal(err)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
	got := logs.String()
	if want := "Model      retry 1 reasoning budget exhausted, higher reasoning effort"; !strings.Contains(got, want) {
		t.Fatalf("missing %q in:\n%s", want, got)
	}
	if strings.Contains(got, "lower reasoning effort") {
		t.Fatalf("urgent ladder reported a lowered effort in:\n%s", got)
	}
}

// With the 429 wait cap disabled and no retries allowed, 429s must still stop:
// "no count bounds them" and "no retries at all" are different answers that were
// conflated into one zero, leaving a permanently rate-limited endpoint retryable
// forever.
func TestClientReview429StopsWhenWaitCapAndRetriesAreBothDisabled(t *testing.T) {
	var attempts atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		http.Error(w, "Provider returned error: rate limited", http.StatusTooManyRequests)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	client.retrier.MaxTotalRateLimitWait = 0
	client.retrier.MaxRetries = 0
	client.retrier.InitialBackoff = time.Nanosecond
	client.retrier.MaxBackoff = time.Nanosecond

	if _, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  "user",
	}); err == nil {
		t.Fatal("expected the 429 to fail once no budget allows a retry")
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("attempts = %d, want 1 (no retry budget at all)", got)
	}
}

// A caller that retries every error Review returns reports the outcome of its own
// loop, so the model layer must not warn about a failure that caller is about to
// recover from.
func TestClientReviewCallerRetriedErrorSuppressesFailureLine(t *testing.T) {
	var attempts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		if attempts == 1 {
			http.Error(w, "Provider returned error", http.StatusInternalServerError)
			return
		}
		writeReasoningLengthSSE(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	client.retrier.InitialBackoff = time.Nanosecond
	client.retrier.MaxBackoff = time.Nanosecond

	var logs bytes.Buffer
	logger := logging.New(&logs, false, false)
	logger.SetShowProgress(true)
	client.SetLogger(logger)

	if _, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:                   "system",
		UserContent:                    "user",
		ReasoningEffort:                "high",
		DisableReasoningEffortFallback: true,
		CallerRetriesError:             func(error) bool { return true },
	}); err == nil {
		t.Fatal("expected the exhausted reasoning budget to fail the call")
	}
	got := logs.String()
	if strings.Contains(got, "Model      warn") {
		t.Fatalf("failure the caller retries was warned about in:\n%s", got)
	}
	// The retry itself is still announced: it is the lane going quiet that the
	// line explains, and the caller cannot report a retry it never saw.
	if want := "Model      retry 1 status=500"; !strings.Contains(got, want) {
		t.Fatalf("missing %q in:\n%s", want, got)
	}
}

// Recovery inside the call has no other reporter, so the caller's own retry loop
// does not silence it.
func TestClientReviewCallerRetriedErrorStillReportsRecovery(t *testing.T) {
	var attempts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		if attempts == 1 {
			http.Error(w, "Provider returned error", http.StatusInternalServerError)
			return
		}
		writeValidReviewSSE(t, w)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	client.retrier.InitialBackoff = time.Nanosecond
	client.retrier.MaxBackoff = time.Nanosecond

	var logs bytes.Buffer
	logger := logging.New(&logs, false, false)
	logger.SetShowProgress(true)
	client.SetLogger(logger)

	if _, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt:       "system",
		UserContent:        "user",
		CallerRetriesError: func(error) bool { return true },
	}); err != nil {
		t.Fatal(err)
	}
	if want := "Model      ok recovered after 1 retry"; !strings.Contains(logs.String(), want) {
		t.Fatalf("missing %q in:\n%s", want, logs.String())
	}
}

// recordRetry and recordFailure both record nothing for a nil progress, so the
// one place that reads it must be nil-safe too.
func TestLogRetryOutcomeWithNilProgressReportsNothing(t *testing.T) {
	client := NewOpenAIClient("http://example.invalid", "token", "model")
	var logs bytes.Buffer
	logger := logging.New(&logs, false, false)
	logger.SetShowProgress(true)
	client.SetLogger(logger)

	client.logRetryOutcome(context.Background(), nil, errors.New("boom"), nil)
	if got := logs.String(); got != "" {
		t.Fatalf("nil progress logged %q", got)
	}
}

// The give-up line must not claim the whole wait budget went by: the loop stops
// because the next wait would not fit in what is left, while the gauge on the
// line right above reports what was actually waited — every wait the retry
// lines announced, and no more.
func TestClientReview429GiveUpAgreesWithTheWaitGauge(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "Provider returned error: rate limited", http.StatusTooManyRequests)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	client.retrier.InitialBackoff = 10 * time.Millisecond
	client.retrier.MaxBackoff = 10 * time.Millisecond
	client.retrier.MaxTotalRateLimitWait = 25 * time.Millisecond
	stubJitter(client.retrier)

	var logs bytes.Buffer
	logger := logging.New(&logs, false, false)
	logger.SetShowProgress(true)
	client.SetLogger(logger)

	if _, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  "user",
	}); err == nil {
		t.Fatal("expected rate limit error")
	}
	got := logs.String()
	for _, want := range []string{
		"Model      retry 1 rate limited (429), waiting 10ms (waited 10ms/25ms)",
		"Model      retry 2 rate limited (429), waiting 10ms (waited 20ms/25ms)",
		"Model      warn rate limited (429), no retry left within the 25ms wait budget after 2 retries",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "for over") {
		t.Fatalf("give-up line claimed the budget was spent in:\n%s", got)
	}
}

// A caller that retries only some errors must not silence the rest: the ones it
// hands straight back are exactly the ones nothing else would report.
func TestLogRetryOutcomeReportsErrorsThePredicateDeclines(t *testing.T) {
	client := NewOpenAIClient("http://example.invalid", "token", "model")
	var logs bytes.Buffer
	logger := logging.New(&logs, false, false)
	logger.SetShowProgress(true)
	client.SetLogger(logger)

	progress := retryProgress{failure: "network error"}
	retriesReasoningLoops := func(err error) bool {
		var loopErr *ReasoningLoopDetectedError
		return errors.As(err, &loopErr)
	}
	client.logRetryOutcome(context.Background(), &progress, errors.New("boom"), retriesReasoningLoops)
	if want := "Model      warn network error"; !strings.Contains(logs.String(), want) {
		t.Fatalf("missing %q in:\n%s", want, logs.String())
	}

	logs.Reset()
	client.logRetryOutcome(context.Background(), &progress, &ReasoningLoopDetectedError{ReasoningEffort: "high"}, retriesReasoningLoops)
	if got := logs.String(); got != "" {
		t.Fatalf("failure the caller retries was warned about: %q", got)
	}
}

// A request context that is already done means the call was cut short on
// purpose, and the transport error a severed stream surfaces rarely carries the
// context cause. Warning would announce a model failure for a lane that is
// about to re-issue the request and succeed.
func TestLogRetryOutcomeStaysSilentWhenTheRequestContextIsDone(t *testing.T) {
	client := NewOpenAIClient("http://example.invalid", "token", "model")
	var logs bytes.Buffer
	logger := logging.New(&logs, false, false)
	logger.SetShowProgress(true)
	client.SetLogger(logger)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	progress := retryProgress{failure: "stream error"}
	client.logRetryOutcome(ctx, &progress, errors.New("unexpected EOF"), nil)
	if got := logs.String(); got != "" {
		t.Fatalf("deliberately cut-short call logged %q", got)
	}
}

// A status that will never be retried is the one failure the number alone
// explains nothing about, so the provider's own message rides along.
func TestClientReviewNonRetryableStatusReportsTheProviderMessage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "model \"x\" does not support tools", http.StatusBadRequest)
	}))
	defer server.Close()

	client := NewOpenAIClient(server.URL, "token", "model")
	var logs bytes.Buffer
	logger := logging.New(&logs, false, false)
	logger.SetShowProgress(true)
	client.SetLogger(logger)

	if _, err := client.Review(context.Background(), &ReviewRequest{
		SystemPrompt: "system",
		UserContent:  "user",
	}); err == nil {
		t.Fatal("expected the 400 to fail the call")
	}
	got := logs.String()
	for _, want := range []string{"Model      warn status=400", "does not support tools"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
}

// The transport's own ResponseHeaderTimeout produces a deadline error while the
// caller's context is still alive — a stalled provider, which is exactly the
// lane that needs an outcome line. Only a context the caller ended silences it.
func TestLogRetryOutcomeReportsATimeoutTheCallerDidNotAskFor(t *testing.T) {
	client := NewOpenAIClient("http://example.invalid", "token", "model")
	var logs bytes.Buffer
	logger := logging.New(&logs, false, false)
	logger.SetShowProgress(true)
	client.SetLogger(logger)

	stalled := fmt.Errorf("llm: request failed: %w", context.DeadlineExceeded)
	progress := retryProgress{failure: "network error"}
	client.logRetryOutcome(context.Background(), &progress, stalled, nil)
	if want := "Model      warn network error"; !strings.Contains(logs.String(), want) {
		t.Fatalf("missing %q in:\n%s", want, logs.String())
	}

	// The same error, once the caller's own context is the reason it arrived.
	logs.Reset()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	client.logRetryOutcome(ctx, &progress, stalled, nil)
	if got := logs.String(); got != "" {
		t.Fatalf("deliberately ended call logged %q", got)
	}
}

// An unparseable response is suppressed on the assumption that the caller feeds
// it back to the model. A caller that says it retries nothing has no such loop,
// so the failure is the model layer's to report.
func TestLogRetryOutcomeReportsInvalidResponsesNoOneRetries(t *testing.T) {
	client := NewOpenAIClient("http://example.invalid", "token", "model")
	var logs bytes.Buffer
	logger := logging.New(&logs, false, false)
	logger.SetShowProgress(true)
	client.SetLogger(logger)

	invalid := &InvalidResponseError{Reason: "response is not valid JSON"}
	progress := retryProgress{failure: "invalid response"}

	// No predicate: the caller is assumed to own an output-retry loop.
	client.logRetryOutcome(context.Background(), &progress, invalid, nil)
	if got := logs.String(); got != "" {
		t.Fatalf("invalid response the caller retries logged %q", got)
	}

	logs.Reset()
	retriesNothing := func(error) bool { return false }
	client.logRetryOutcome(context.Background(), &progress, invalid, retriesNothing)
	if want := "Model      warn invalid response"; !strings.Contains(logs.String(), want) {
		t.Fatalf("missing %q in:\n%s", want, logs.String())
	}
}

func fuzzyReasoningCycle(first, second, closer string) []string {
	lines := []string{
		fmt.Sprintf("Actually, I need to check whether `%s` and `%s` are truly part of this patch before I finalize the review.", first, second),
		fmt.Sprintf("The main issue is a potential race condition between `%s` and concurrent methods, but I need to separate new behavior from pre existing behavior.", closer),
		"Let me formulate the finding with enough precision so the reviewer can act on it.",
		fmt.Sprintf("**Finding: %s does not prevent concurrent %s or %s calls**", closer, first, second),
		fmt.Sprintf("The `%s` method cancels all extenders and closes the Redis client, but it does not prevent concurrent calls to `%s` or `%s`.", closer, first, second),
		fmt.Sprintf("If these methods run after `%s` releases the mutex, they can try to use the closed Redis client and surface errors during cleanup.", closer),
		"**Priority: 2**",
		fmt.Sprintf("**Suggestion**: Add a `closed` flag that is set in `%s` while holding the mutex, then check this flag before using Redis.", closer),
		"Wait, I need to reconsider the priority because shutdown ordering may mean callers normally stop creating new sessions first.",
		"However, from a defensive programming perspective, the guard is still better because it makes the lifecycle explicit.",
		"Let me also check if there are other issues introduced by the patch.",
		fmt.Sprintf("1. Missing error handling in `%s` and `%s` is pre existing, not introduced by the patch.", first, second),
		"2. Potential goroutine leak is pre existing, not introduced by the patch.",
		"3. Test coverage gap is real but secondary to the lifecycle race.",
		"4. Architecture issue with context ownership is pre existing, not introduced by the patch.",
		fmt.Sprintf("So the main issue introduced by the patch is the potential race condition between `%s` and concurrent methods.", closer),
		"Let me finalize the finding.",
		fmt.Sprintf("**Finding: %s does not prevent concurrent %s or %s calls**", closer, first, second),
		fmt.Sprintf("The `%s` method cancels all extenders and closes the Redis client, but it does not prevent concurrent calls to `%s` or `%s`.", closer, first, second),
		fmt.Sprintf("If these methods are called after `%s` returns, they might try to use the closed Redis client, leading to errors.", closer),
		"**Priority: 2**",
		fmt.Sprintf("**Suggestion**: Add a `closed` flag to the cache struct and check it in `%s` and `%s` before trying to use the Redis client.", first, second),
		"Actually, I think I have been overthinking this, but the fix remains the same and the finding should be submitted.",
		"The better solution is still to make the closed state explicit and avoid letting cleanup methods touch Redis after shutdown.",
	}
	return lines
}
