package review

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dgrieser/nickpit/internal/config"
	"github.com/dgrieser/nickpit/internal/llm"
	"github.com/dgrieser/nickpit/internal/logging"
	"github.com/dgrieser/nickpit/internal/model"
	"github.com/dgrieser/nickpit/internal/retrieval"
	"github.com/dgrieser/nickpit/internal/tools"
)

type agentLoopRequest struct {
	// ToolHandlers are request-scoped tools, never exposed to other agents.
	ToolHandlers                      map[string]func(context.Context, llm.ToolCall) (string, error)
	AgentName                         string
	AgentKind                         string
	Progress                          logging.ProgressInfo
	Messages                          []llm.Message
	Tools                             []llm.ToolDefinition
	Schema                            []byte
	SchemaKind                        llm.SchemaKind
	Constraints                       llm.ResponseConstraints
	Model                             string
	MaxTokens                         *int
	Temperature                       *float64
	TopP                              *float64
	TopK                              *int
	MinP                              *float64
	PresencePenalty                   *float64
	RepetitionPenalty                 *float64
	ExtraBody                         map[string]any
	ReasoningEffort                   string
	ReasoningSink                     llm.ReasoningSink
	RepoRoot                          string
	MaxToolCalls                      int
	MaxDuplicateToolCalls             int
	MaxOutputRetries                  int
	MaxReasoningSeconds               int
	ParallelToolCalls                 bool
	Finalize                          bool
	State                             *agentLoopState
	Section                           *logging.ReasoningSection
	NoToolsMessages                   func([]llm.Message) ([]llm.Message, error)
	NoToolsSystem                     string
	NoToolsSchemaSnippet              string
	NoToolsStyleGuideToolchainSnippet string
	DisableSuggestions                bool
	JSONRetryExampleSnippet           string
	JSONRetryProgressAgentName        string
	OnReasoningTrace                  func(agentName string, iterIdx int, reasoning string)
	RepairResponse                    func(context.Context, *llm.ReviewResponse) codeLocationRepairResult
	ValidateResponse                  func(*llm.ReviewResponse) *llm.InvalidResponseError
}

type agentLoopResult struct {
	resp               *llm.ReviewResponse
	tokensUsed         model.TokenUsage
	reasoningEffort    string
	contentMessages    []string
	toolMessages       []llm.Message
	toolCallHistory    []toolCallHistoryEntry
	messages           []llm.Message
	reasoningTraces    []string
	interruptedOutput  string
	toolCalls          int
	duplicateToolCalls int
	budgetStop         *model.BudgetStop
}

type agentLoopState struct {
	toolState              *toolRoundState
	jsonRetries            int
	jsonRepairWithoutTools bool
	codeLocationRetried    bool
	// outputRetriesExhaustedLogged keeps the give-up line to one per loop: the
	// validation branch that emits it does not return, so a later turn can fail
	// validation again with the same budget already gone.
	outputRetriesExhaustedLogged bool
	toolCalls                    int
	duplicateToolCalls           int
	callNum                      int
	budgetStop                   *model.BudgetStop
}

func newAgentLoopState() *agentLoopState {
	return &agentLoopState{
		toolState: &toolRoundState{
			seenFiles:      make(map[string]retrieval.FileContent),
			seenFileRanges: make(map[string][]model.LineRange),
			seenToolCalls:  make(map[string]struct{}),
		},
	}
}

func (e *Engine) runAgentLoopCore(ctx context.Context, req agentLoopRequest) (result agentLoopResult, resultErr error) {
	// Admission through the run-global limiter caps concurrent LLM agent
	// loops across the whole pipeline. Chains admitted upstream (verify's
	// ordered spawn loop) carry the admission in ctx and pass through.
	ctx, release, err := LimiterFromContext(ctx).Acquire(ctx)
	if err != nil {
		return agentLoopResult{}, err
	}
	defer release()
	if e.logger != nil {
		e.logger.LiveAgentStart(ctx, req.Progress)
		defer e.logger.LiveAgentDone(req.Progress)
	}

	llmReq := &llm.ReviewRequest{
		Messages:          req.Messages,
		Tools:             append([]llm.ToolDefinition(nil), req.Tools...),
		Schema:            req.Schema,
		SchemaKind:        req.SchemaKind,
		Constraints:       req.Constraints,
		Model:             req.Model,
		MaxTokens:         req.MaxTokens,
		Temperature:       req.Temperature,
		TopP:              req.TopP,
		TopK:              req.TopK,
		MinP:              req.MinP,
		PresencePenalty:   req.PresencePenalty,
		RepetitionPenalty: req.RepetitionPenalty,
		ExtraBody:         req.ExtraBody,
		ParallelToolCalls: req.ParallelToolCalls,
		ReasoningEffort:   req.ReasoningEffort,
		EffortSettings:    effortSettings(e.config),
		ReasoningSink:     req.ReasoningSink,
		MaxReasoning:      time.Duration(req.MaxReasoningSeconds) * time.Second,
		Finalize:          req.Finalize,
	}

	messages := append([]llm.Message(nil), req.Messages...)
	result = agentLoopResult{reasoningEffort: req.ReasoningEffort}
	defer func() { result.messages = append([]llm.Message(nil), messages...) }()
	state := req.State
	if state == nil {
		state = newAgentLoopState()
	}
	var syntheticFollowup *llm.Message
	// One meter for the whole loop: every round measures the same transcript
	// prefix, so encoding it again per round would grow with the square of the
	// conversation.
	contextMeter := &toolContextMeter{}
	recordTokens := func(usage model.TokenUsage) {
		result.tokensUsed = addTokenUsage(result.tokensUsed, usage)
	}
	recordInvalidResponseTokens := func(invalidResp *llm.InvalidResponseError) {
		recordTokens(invalidResponseTokens(invalidResp))
	}
	withoutTools := func(callCtx context.Context, history []llm.Message) (*llm.ReviewResponse, error) {
		if ctx.Value(agentBudgetOwnedKey{}) == nil {
			return e.agentLoopReviewWithoutTools(callCtx, llmReq, req, history, state, recordTokens)
		}
		// Keep tool-limit completion inside the same cancellable loop and retry
		// allowance. Its interrupted notes must survive just like ordinary calls.
		followup := req
		followup.Messages, err = agentLoopNoToolsMessages(req, history)
		if err != nil {
			return nil, err
		}
		followup.Tools = nil
		followup.ParallelToolCalls = false
		followup.State = state
		final, finalErr := e.runAgentLoopCore(callCtx, followup)
		recordTokens(final.tokensUsed)
		result.reasoningTraces = append(result.reasoningTraces, final.reasoningTraces...)
		result.interruptedOutput = final.interruptedOutput
		messages = final.messages
		return final.resp, finalErr
	}

	for {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		state.callNum++
		loopCtx := logging.WithProgressInfo(ctx, req.Progress.WithTurn(state.callNum))
		noToolsHistory, err := agentLoopNoToolsMessages(req, messages)
		if err != nil {
			return result, err
		}
		llmReq.NoToolsMessages = noToolsHistory
		llmReq.Messages = messages
		if syntheticFollowup != nil {
			llmReq.Messages = append(append([]llm.Message(nil), messages...), *syntheticFollowup)
		}

		var perCallBuf *llm.BufferedReasoningSink
		if req.OnReasoningTrace != nil || ctx.Value(reviewerBudgetContextKey{}) != nil || ctx.Value(agentBudgetOwnedKey{}) != nil {
			perCallBuf = &llm.BufferedReasoningSink{}
			llmReq.ReasoningSink = llm.TeeReasoningSinks(req.ReasoningSink, perCallBuf)
		} else {
			llmReq.ReasoningSink = req.ReasoningSink
		}

		resp, err := e.loggedReview(loopCtx, llmReq, req.Section)
		if perCallBuf != nil {
			if trace := strings.TrimSpace(perCallBuf.String()); trace != "" {
				result.reasoningTraces = append(result.reasoningTraces, trace)
				if req.OnReasoningTrace != nil && err == nil && resp != nil {
					req.OnReasoningTrace(req.AgentName, state.callNum, trace)
				}
			}
		}
		repairedFromPartial := false
		if err != nil {
			if interrupted, ok := errors.AsType[*llm.InterruptedResponseError](err); ok {
				recordTokens(interrupted.TokensUsed)
				result.interruptedOutput = interrupted.RawContent
				result.resp = interrupted.PartialResponse
				return result, err
			}
			var invalidResp *llm.InvalidResponseError
			if !errors.As(err, &invalidResp) {
				return result, err
			}
			if partialResp, retryInvalid, handled := e.tryRepairPartialResponse(loopCtx, req, invalidResp); handled {
				repairedFromPartial = true
				if retryInvalid != nil {
					queued, err := e.tryQueueCodeLocationRetry(loopCtx, req, state, retryInvalid, &messages, &syntheticFollowup, llmReq, true, state.jsonRetries+1, req.MaxOutputRetries)
					if err != nil {
						return result, err
					}
					if queued {
						recordInvalidResponseTokens(invalidResp)
						continue
					}
					e.logf(loopCtx, "Code location repair needed retry but retry budget is exhausted; using partial parsed response: missing=%v", retryInvalid.MissingFields)
				}
				resp = partialResp
				err = nil
			}
			if err != nil && outputRetriesRemaining(state.jsonRetries, req.MaxOutputRetries) {
				if invalidResp.ReasoningEffort != "" {
					result.reasoningEffort = invalidResp.ReasoningEffort
					llmReq.ReasoningEffort = invalidResp.ReasoningEffort
				}
				if invalidResp.ToolsOmitted || state.jsonRepairWithoutTools {
					state.jsonRepairWithoutTools = true
					messages = noToolsHistory
					llmReq.Tools = nil
					llmReq.ParallelToolCalls = false
				}
				state.jsonRetries++
				e.logJSONRetry(loopCtx, req, state.jsonRetries, req.MaxOutputRetries, invalidResp)
				if strings.TrimSpace(invalidResp.RawContent) != "" {
					messages = append(messages, llm.Message{Role: "assistant", Content: invalidResp.RawContent})
				} else {
					// Keep the history alternating for strict-role providers
					// when the invalid response carried no appendable content.
					messages = append(messages, llm.Message{Role: "assistant", Content: "[invalid response]"})
				}
				feedback, err := e.renderJSONRetryFeedback(invalidResp, req.JSONRetryExampleSnippet)
				if err != nil {
					return result, err
				}
				messages = append(messages, llm.Message{Role: "user", Content: feedback})
				syntheticFollowup = nil
				recordInvalidResponseTokens(invalidResp)
				continue
			}
			if err != nil && invalidResp.PartialResponse != nil {
				e.logf(loopCtx, "Invalid JSON response after retries exhausted; using partial parsed response: reason=%q missing=%v", invalidResp.Reason, invalidResp.MissingFields)
				resp = invalidResp.PartialResponse
			} else if err != nil {
				e.logOutputRetriesExhausted(loopCtx, req, state, state.jsonRetries, fmt.Sprintf("invalid JSON: reason=%q missing=%v", invalidResp.Reason, invalidResp.MissingFields), "invalid JSON")
				recordInvalidResponseTokens(invalidResp)
				return result, err
			}
		}

		result.tokensUsed = addTokenUsage(result.tokensUsed, resp.TokensUsed)
		if !repairedFromPartial {
			if retryInvalid := e.repairResponseOrRetry(loopCtx, req, resp); retryInvalid != nil {
				queued, err := e.tryQueueCodeLocationRetry(loopCtx, req, state, retryInvalid, &messages, &syntheticFollowup, llmReq, true, state.jsonRetries+1, req.MaxOutputRetries)
				if err != nil {
					return result, err
				}
				if queued {
					continue
				}
				e.logf(loopCtx, "Code location repair needed retry but retry budget is exhausted; keeping response as-is: missing=%v", retryInvalid.MissingFields)
			}
		}

		if resp.ReasoningEffort != "" {
			result.reasoningEffort = resp.ReasoningEffort
			llmReq.ReasoningEffort = resp.ReasoningEffort
		}
		result.contentMessages = appendResponseContent(result.contentMessages, resp)
		result.resp = resp
		if req.ValidateResponse != nil {
			if invalidResp := req.ValidateResponse(resp); invalidResp != nil {
				if outputRetriesRemaining(state.jsonRetries, req.MaxOutputRetries) {
					if invalidResp.ReasoningEffort != "" {
						result.reasoningEffort = invalidResp.ReasoningEffort
						llmReq.ReasoningEffort = invalidResp.ReasoningEffort
					}
					state.jsonRetries++
					e.logJSONRetry(loopCtx, req, state.jsonRetries, req.MaxOutputRetries, invalidResp)
					if strings.TrimSpace(invalidResp.RawContent) != "" {
						messages = append(messages, llm.Message{Role: "assistant", Content: invalidResp.RawContent})
					}
					feedback, err := e.renderJSONRetryFeedback(invalidResp, req.JSONRetryExampleSnippet)
					if err != nil {
						return result, err
					}
					messages = append(messages, llm.Message{Role: "user", Content: feedback})
					syntheticFollowup = nil
					continue
				}
				if invalidResp.PartialResponse != nil {
					e.logf(loopCtx, "Response validation failed after retries exhausted; using partial validated response: reason=%q missing=%v", invalidResp.Reason, invalidResp.MissingFields)
					resp = invalidResp.PartialResponse
					result.resp = resp
				} else {
					// logOutputRetriesExhausted logs the verbose line for this
					// event itself; a second one here said the same thing twice.
					e.logOutputRetriesExhausted(loopCtx, req, state, state.jsonRetries, fmt.Sprintf("response validation failed: reason=%q missing=%v", invalidResp.Reason, invalidResp.MissingFields), "response validation failed")
				}
			}
		}

		invalidToolCalls := resp.ToolCalls
		originalToolCalls := len(resp.ToolCalls)
		resp.ToolCalls, _ = filterAgentToolCalls(resp.ToolCalls, req.Tools)
		if originalToolCalls > 0 && len(resp.ToolCalls) == 0 {
			if outputRetriesRemaining(state.jsonRetries, req.MaxOutputRetries) {
				state.jsonRetries++
				e.logf(loopCtx, "Invalid tool call response, retrying without tool history: attempt=%d", state.jsonRetries)
				// Same budget, same counter, same progress stream as the JSON
				// retries: a retry that spends the budget without a line makes
				// the lane's visible counter skip the number it just used.
				e.logOutputRetryProgress(loopCtx, req, state.jsonRetries, req.MaxOutputRetries, "invalid tool calls")
				if strings.TrimSpace(resp.RawResponse) != "" {
					messages = append(messages, llm.Message{Role: "assistant", Content: resp.RawResponse})
				} else {
					// Without raw content the retry would resend byte-identical
					// messages; inject a short corrective note describing the
					// invalid calls so the retry request can differ. The
					// placeholder assistant turn keeps the history alternating
					// for strict-role providers (the failed turn produced no
					// appendable content of its own).
					messages = append(messages, llm.Message{Role: "assistant", Content: "[invalid tool calls]"})
					messages = append(messages, llm.Message{Role: "user", Content: invalidToolCallFeedback(invalidToolCalls)})
					syntheticFollowup = nil
				}
				continue
			}
			e.logOutputRetriesExhausted(loopCtx, req, state, state.jsonRetries, "only invalid tool calls", "invalid tool calls")
			return result, fmt.Errorf("agent %s returned only invalid tool calls", req.AgentName)
		}
		if len(resp.ToolCalls) == 0 {
			if strings.TrimSpace(resp.RawResponse) != "" {
				messages = append(messages, llm.Message{Role: "assistant", Content: resp.RawResponse})
			}
			break
		}
		pendingToolCalls := len(resp.ToolCalls)
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if req.MaxToolCalls > 0 && state.toolCalls+pendingToolCalls > req.MaxToolCalls {
			e.logf(loopCtx, "Tool call limit reached, making final call without tools: limit=%d used=%d requested=%d", req.MaxToolCalls, state.toolCalls, pendingToolCalls)
			finalMessages := append([]llm.Message(nil), messages...)
			if strings.TrimSpace(resp.RawResponse) != "" {
				finalMessages = append(finalMessages, llm.Message{Role: "assistant", Content: resp.RawResponse})
			}
			// reviewWithoutTools accounts every attempt's tokens via recordTokens,
			// so no manual aggregation of resp.TokensUsed is needed here.
			resp, err = withoutTools(loopCtx, finalMessages)
			if err != nil {
				return result, err
			}
			result.contentMessages = appendResponseContent(result.contentMessages, resp)
			result.resp = resp
			break
		}

		e.logf(loopCtx, "Executing tool batch: used=%d requested=%d", state.toolCalls, pendingToolCalls)
		messages = append(messages, llm.Message{Role: "assistant", Content: resp.RawResponse, ToolCalls: resp.ToolCalls})
		// Provider tool-call IDs are only unique within one response, so each
		// batch opens a fresh reservation scope before executing.
		state.toolState.beginToolRound()
		rawBatch, toolErr := e.executeAgentTools(loopCtx, req, resp.ToolCalls, state.toolState)
		if toolErr != nil {
			return result, toolErr
		}
		maxContextTokens := e.config.MaxContextTokens
		if maxContextTokens <= 0 {
			maxContextTokens = config.DefaultMaxContextToken
		}
		batch := limitToolResultBatch(contextMeter, messages, llmReq.Tools, llmReq.Schema, rawBatch, maxContextTokens, e.config.MaxToolResultPercent)
		reconcileLimitedInspectFileCoverage(resp.ToolCalls, rawBatch, batch, state.toolState)
		releaseEmptiedToolResults(resp.ToolCalls, rawBatch, batch, state.toolState)
		releasePrunedSearchResults(resp.ToolCalls, rawBatch, batch, state.toolState)
		messages = append(messages, batch...)
		result.toolMessages = append(result.toolMessages, batch...)
		result.toolCallHistory = append(result.toolCallHistory, collectToolCallHistory(resp.ToolCalls, batch)...)
		duplicates := countDuplicateToolCalls(batch)
		result.duplicateToolCalls += duplicates
		state.duplicateToolCalls += duplicates
		result.toolCalls += pendingToolCalls
		state.toolCalls += pendingToolCalls
		if req.MaxDuplicateToolCalls > 0 && state.duplicateToolCalls >= req.MaxDuplicateToolCalls {
			e.logf(loopCtx, "Duplicate tool call limit reached, making final call without tools: limit=%d duplicates=%d", req.MaxDuplicateToolCalls, state.duplicateToolCalls)
			// reviewWithoutTools accounts every attempt's tokens via recordTokens,
			// so no manual aggregation of resp.TokensUsed is needed here.
			resp, err = withoutTools(loopCtx, messages)
			if err != nil {
				return result, err
			}
			result.contentMessages = appendResponseContent(result.contentMessages, resp)
			result.resp = resp
			break
		}
		content, err := e.renderSyntheticToolFollowup(result.toolCallHistory, req.AgentKind)
		if err != nil {
			return result, err
		}
		syntheticFollowup = &llm.Message{Role: "user", Content: content}
	}

	if result.resp == nil {
		return result, fmt.Errorf("agent %s returned no response", req.AgentName)
	}
	result.messages = append([]llm.Message(nil), messages...)
	return result, nil
}

// outputRetriesRemaining reports whether an output-retry loop may retry again.
// A limit of zero is unlimited, as MaxOutputRetries is everywhere else — which
// is model.RetriesRemaining's reading, shared so no loop invents its own.
func outputRetriesRemaining(used, limit int) bool {
	return model.RetriesRemaining(used, limit)
}

func agentLoopNoToolsMessages(req agentLoopRequest, messages []llm.Message) ([]llm.Message, error) {
	if req.NoToolsMessages == nil {
		return append([]llm.Message(nil), messages...), nil
	}
	return req.NoToolsMessages(messages)
}

func (e *Engine) tryRepairPartialResponse(ctx context.Context, req agentLoopRequest, invalidResp *llm.InvalidResponseError) (*llm.ReviewResponse, *llm.InvalidResponseError, bool) {
	if invalidResp == nil || invalidResp.PartialResponse == nil || req.RepairResponse == nil {
		return nil, nil, false
	}
	if !onlyCodeLocationMissingFields(invalidResp.MissingFields) {
		return nil, nil, false
	}
	resp := invalidResp.PartialResponse
	retryInvalid := e.repairResponseOrRetry(ctx, req, resp)
	if retryInvalid == nil {
		e.logf(ctx, "Code location repair accepted partial parsed response: missing=%v", invalidResp.MissingFields)
	}
	return resp, retryInvalid, true
}

func onlyCodeLocationMissingFields(fields []string) bool {
	if len(fields) == 0 {
		return false
	}
	for _, field := range fields {
		if !strings.Contains(field, "code_location") {
			return false
		}
	}
	return true
}

func (e *Engine) repairResponseOrRetry(ctx context.Context, req agentLoopRequest, resp *llm.ReviewResponse) *llm.InvalidResponseError {
	if req.RepairResponse == nil || resp == nil {
		return nil
	}
	result := req.RepairResponse(ctx, resp)
	if len(result.RetryFields) == 0 {
		return nil
	}
	invalid := &llm.InvalidResponseError{
		RawContent:            resp.RawResponse,
		Reason:                "code_location needs file_path plus content or line_range",
		MissingFields:         result.RetryFields,
		ReasoningEffort:       resp.ReasoningEffort,
		ValidationFailure:     true,
		RetryGuidanceTemplate: "",
		PartialResponse:       resp,
	}
	if len(result.AllowedCodeLocations) > 0 {
		invalid.Reason = "one or more finding code_location values are outside the review diff"
		invalid.RetryGuidanceTemplate = "code_location_diff_scope_retry_guidance.tmpl"
		invalid.RetryGuidanceData = newDiffScopeRetryGuidance(result.AllowedCodeLocations)
	}
	return invalid
}

func (e *Engine) canRetryCodeLocation(state *agentLoopState, maxRetries int) bool {
	if state == nil || state.codeLocationRetried {
		return false
	}
	return outputRetriesRemaining(state.jsonRetries, maxRetries)
}

// tryQueueCodeLocationRetry queues one code-location repair retry when the
// caller still has retries left. retryNum and maxRetries describe the calling
// loop's own retry scope so the progress line continues that loop's sequence
// instead of reporting a second, unrelated counter.
func (e *Engine) tryQueueCodeLocationRetry(ctx context.Context, req agentLoopRequest, state *agentLoopState, invalidResp *llm.InvalidResponseError, messages *[]llm.Message, syntheticFollowup **llm.Message, llmReq *llm.ReviewRequest, retriesAvailable bool, retryNum, maxRetries int) (bool, error) {
	if !retriesAvailable || !e.canRetryCodeLocation(state, req.MaxOutputRetries) {
		return false, nil
	}
	if err := e.queueCodeLocationRetry(ctx, req, state, invalidResp, messages, syntheticFollowup, llmReq, retryNum, maxRetries); err != nil {
		return false, err
	}
	return true, nil
}

func (e *Engine) queueCodeLocationRetry(ctx context.Context, req agentLoopRequest, state *agentLoopState, invalidResp *llm.InvalidResponseError, messages *[]llm.Message, syntheticFollowup **llm.Message, llmReq *llm.ReviewRequest, retryNum, maxRetries int) error {
	if state == nil || invalidResp == nil || messages == nil {
		return nil
	}
	if invalidResp.ReasoningEffort != "" && llmReq != nil {
		llmReq.ReasoningEffort = invalidResp.ReasoningEffort
	}
	state.codeLocationRetried = true
	state.jsonRetries++
	e.logJSONRetry(ctx, req, retryNum, maxRetries, invalidResp)
	if strings.TrimSpace(invalidResp.RawContent) != "" {
		*messages = append(*messages, llm.Message{Role: "assistant", Content: invalidResp.RawContent})
	}
	feedback, err := e.renderJSONRetryFeedback(invalidResp, req.JSONRetryExampleSnippet)
	if err != nil {
		return err
	}
	*messages = append(*messages, llm.Message{Role: "user", Content: feedback})
	if syntheticFollowup != nil {
		*syntheticFollowup = nil
	}
	return nil
}

func (e *Engine) agentLoopReviewWithoutTools(ctx context.Context, llmReq *llm.ReviewRequest, req agentLoopRequest, messages []llm.Message, state *agentLoopState, recordTokens func(model.TokenUsage)) (*llm.ReviewResponse, error) {
	noToolsReq := *llmReq
	noToolsReq.Tools = nil
	noToolsReq.ParallelToolCalls = false
	// reviewWithoutTools computes the no-tools transcript itself, preferring
	// req.NoToolsMessages when set (which is always the case for loop agents).
	return e.reviewWithoutTools(ctx, &noToolsReq, req.AgentKind, req.NoToolsSystem, messages, req.NoToolsSchemaSnippet, req.NoToolsStyleGuideToolchainSnippet, req.DisableSuggestions, req.MaxOutputRetries, req.Section, req, state, recordTokens)
}

// invalidResponseTokens returns the token usage carried by an invalid-response
// error, preferring the error's own accounting and falling back to any partial
// response it salvaged.
func invalidResponseTokens(invalidResp *llm.InvalidResponseError) model.TokenUsage {
	if invalidResp == nil {
		return model.TokenUsage{}
	}
	usage := invalidResp.TokensUsed
	if usage == (model.TokenUsage{}) && invalidResp.PartialResponse != nil {
		usage = invalidResp.PartialResponse.TokensUsed
	}
	return usage
}

// logOutputRetriesExhausted closes out an output-retry loop that ran out of
// retries. The model layer stays silent on invalid responses because this loop
// is what normally recovers from them, so it is this loop's job to say when it
// could not: without this line a lane's last word is "retry 5/5 invalid JSON"
// and the run then ends with nothing explaining it.
//
// detail is the verbose text, reason the short one the progress line carries.
// A nil state disables the once-per-loop guard, for callers whose loop ends
// with this line anyway.
func (e *Engine) logOutputRetriesExhausted(ctx context.Context, req agentLoopRequest, state *agentLoopState, retries int, detail, reason string) {
	if state != nil {
		// One budget, one give-up line: the validation branch keeps looping
		// after this, and every later turn would re-announce the same gone
		// budget.
		if state.outputRetriesExhaustedLogged {
			return
		}
		state.outputRetriesExhaustedLogged = true
	}
	e.logf(ctx, "Output retries exhausted: retries=%d %s", retries, detail)
	// Same gate as logJSONRetry: the agents that keep their retries off the
	// progress stream keep their give-up off it too.
	if req.JSONRetryProgressAgentName == "" || e.logger == nil {
		return
	}
	e.logger.Progress(ctx, logging.StageModel, logging.StateWarn, outputRetriesExhaustedLine(retries, reason))
}

// outputRetriesExhaustedLine renders the give-up line an exhausted output-retry
// loop ends with: "invalid JSON after 5 retries".
func outputRetriesExhaustedLine(retries int, reason string) string {
	if retries <= 0 {
		return reason
	}
	return reason + " after " + model.RetryCountLabel(retries)
}

// reviewCallTokens extracts the tokens spent by a single review call from its
// (resp, err) outcome, so every attempt can be accounted regardless of whether
// it succeeded, returned a partial/invalid response, or failed outright.
func reviewCallTokens(resp *llm.ReviewResponse, err error) model.TokenUsage {
	if err != nil {
		if interrupted, ok := errors.AsType[*llm.InterruptedResponseError](err); ok {
			return interrupted.TokensUsed
		}
		if invalidResp, ok := errors.AsType[*llm.InvalidResponseError](err); ok {
			return invalidResponseTokens(invalidResp)
		}
		return model.TokenUsage{}
	}
	if resp != nil {
		return resp.TokensUsed
	}
	return model.TokenUsage{}
}

// logJSONRetry announces one output retry. attempt and maxRetries must come
// from the same retry scope: the tool loop counts with state.jsonRetries while
// the no-tools fallback counts its own attempts, and mixing the two made one
// lane print retry numbers that jumped forward and then back.
func (e *Engine) logJSONRetry(ctx context.Context, req agentLoopRequest, attempt, maxRetries int, invalidResp *llm.InvalidResponseError) {
	if req.JSONRetryProgressAgentName == "" {
		e.logf(ctx, "Verify: invalid JSON, retrying: attempt=%d reason=%q missing=%v", attempt, invalidResp.Reason, invalidResp.MissingFields)
		return
	}
	e.logf(ctx, "Invalid JSON response, retrying with feedback: attempt=%d reason=%q missing=%v", attempt, invalidResp.Reason, invalidResp.MissingFields)
	e.logOutputRetryProgress(ctx, req, attempt, maxRetries, "invalid JSON")
}

// logOutputRetryProgress puts one output retry on the progress stream, for the
// agents whose retries belong there. Every retry that spends the shared output
// budget goes through it, so the counter the lane shows never skips a number
// the budget already paid for.
func (e *Engine) logOutputRetryProgress(ctx context.Context, req agentLoopRequest, attempt, maxRetries int, reason string) {
	if req.JSONRetryProgressAgentName == "" || e.logger == nil {
		return
	}
	e.logger.Progress(ctx, logging.StageModel, logging.StateRetry, model.RetryLine(attempt, maxRetries, reason, 0))
}

// invalidToolCallFeedback describes a batch of rejected tool calls so a retry
// after an all-invalid tool response carries a corrective user message instead
// of resending a byte-identical request.
func invalidToolCallFeedback(toolCalls []llm.ToolCall) string {
	names := make([]string, 0, len(toolCalls))
	for _, toolCall := range toolCalls {
		name := strings.TrimSpace(toolCall.Name)
		if name == "" {
			name = "<unnamed>"
		}
		names = append(names, name)
	}
	return fmt.Sprintf(
		"Your previous response contained only invalid tool calls (%s). Every tool call needs a known tool name, a call id, and valid JSON arguments including the required fields. Either issue corrected tool calls or answer directly in the required output format.",
		strings.Join(names, ", "),
	)
}

func filterAgentToolCalls(toolCalls []llm.ToolCall, definitions []llm.ToolDefinition) ([]llm.ToolCall, int) {
	if len(toolCalls) == 0 {
		return nil, 0
	}
	knownTools := make(map[string]struct{}, len(definitions))
	for _, tool := range definitions {
		if tool.Name != "" {
			knownTools[tool.Name] = struct{}{}
		}
	}
	valid := make([]llm.ToolCall, 0, len(toolCalls))
	for _, toolCall := range toolCalls {
		if normalizeAgentToolCall(&toolCall, knownTools) {
			valid = append(valid, toolCall)
		}
	}
	// Deduplicate after integer normalization and before charging the budget.
	valid = tools.DeduplicateCalls(valid)
	return valid, len(toolCalls) - len(valid)
}

// rawToolArguments lets lenient recovery skip unrelated arrays such as
// "[1]" before an object. Preserve every member for duplicate validation.
type rawToolArguments string

func (a *rawToolArguments) UnmarshalJSON(data []byte) error {
	if len(data) == 0 || (data[0] != '{' && string(data) != "null") {
		return errors.New("expected a tool argument object")
	}
	*a = rawToolArguments(data)
	return nil
}

func normalizeAgentToolCall(toolCall *llm.ToolCall, knownTools map[string]struct{}) bool {
	if strings.TrimSpace(toolCall.ID) == "" || strings.TrimSpace(toolCall.Name) == "" {
		return false
	}
	if _, ok := knownTools[toolCall.Name]; !ok {
		return false
	}
	if strings.TrimSpace(toolCall.Arguments) == "" {
		toolCall.Arguments = "{}"
	} else {
		var raw rawToolArguments
		if err := llm.LenientUnmarshal(toolCall.Arguments, &raw); err != nil {
			return false
		}
		toolCall.Arguments = string(raw)
	}
	args, err := tools.NormalizeCallArguments(toolCall)
	if err != nil {
		return false
	}
	switch toolCall.Name {
	case "inspect_file":
		return nonEmptyStringArg(args, "path")
	case "search":
		return nonEmptyStringArg(args, "query")
	case "find_callers", "find_callees", "find_references":
		return nonEmptyStringArg(args, "symbol")
	case "git_show":
		return nonEmptyStringArg(args, "commit")
	default:
		return true
	}
}

func nonEmptyStringArg(args map[string]any, key string) bool {
	value, ok := args[key].(string)
	return ok && strings.TrimSpace(value) != ""
}
