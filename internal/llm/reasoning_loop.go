package llm

import (
	"github.com/mittwald/cli-kit/ai"
	"github.com/mittwald/cli-kit/ai/jsonx"
)

type reasoningLoopDetector = ai.LoopDetector
type ReasoningLoopDetectedError = ai.ReasoningLoopDetectedError
type OutputLoopDetectedError = ai.OutputLoopDetectedError
type BufferedReasoningSink = ai.BufferedReasoningSink
type ReasoningSink = ai.ReasoningSink
type Mergeable = jsonx.Mergeable
type FallbackType = jsonx.FallbackType

var newReasoningLoopDetector = ai.NewLoopDetector
var TeeReasoningSinks = ai.TeeReasoningSinks
var NormalizeToolCallArguments = ai.NormalizeToolCallArguments
var RenderPrompt = ai.RenderPrompt
var RenderJSON = ai.RenderJSON
var LenientUnmarshal = jsonx.LenientUnmarshal
var LenientUnmarshalMerge = jsonx.LenientUnmarshalMerge
var RepairJSON = jsonx.RepairJSON
var StripCodeFences = jsonx.StripCodeFences
var extractJSONCandidates = jsonx.Candidates
var decodeJSONCandidate = jsonx.DecodeCandidate
