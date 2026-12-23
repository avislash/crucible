package gw

import "strings"

// Model context-window sizes. Claude models default to 200k; a request can opt
// into the 1M-token window with an anthropic-beta flag or a "[1m]" model suffix.
const (
	defaultClaudeContextWindow = 200000
	context1MWindow            = 1000000
)

// providerAnthropic is the provider recorded on model events. The gateway only
// forwards to the Anthropic pass-through.
const providerAnthropic = "anthropic"

// modelEventContractKeys are the model-event data keys the web UI reads. The
// map groups calls by provider, model and model_family, and computes context
// use as context_tokens / context_window; it also needs the request class, the
// token breakdown, ttft_ms and tokens_per_s. Keep this list in sync with the
// web UI.
var modelEventContractKeys = []string{
	"provider",
	"model",
	"model_family",
	"class",
	"context_tokens",
	"context_window",
	"input_tokens",
	"cache_creation",
	"cache_creation_input_tokens",
	"cache_read_input_tokens",
	"output_tokens",
	"thinking_tokens",
	"ttft_ms",
	"tokens_per_s",
}

// contextWindow returns the context window size in tokens for a model and
// request. It returns false for a model that is not a Claude model, so the
// caller omits the field rather than guessing.
//
// A Claude model defaults to 200000 tokens. The 1M-token window is selected
// when the Anthropic-Beta header contains a context-1m flag or the model name
// ends in "[1m]".
func contextWindow(model, anthropicBeta string) (int, bool) {
	if !isClaudeModel(model) {
		return 0, false
	}
	if modelOptsInto1M(model) || betaOptsInto1M(anthropicBeta) {
		return context1MWindow, true
	}
	return defaultClaudeContextWindow, true
}

// contextWindowForTokens applies the response-side rule: the reported window
// can never be smaller than the tokens already in use. A Claude response with
// more than 200000 context tokens is reported as the 1M window even when the
// request carried no explicit 1M signal; above 1000000 tokens the field is
// omitted rather than reporting a window smaller than the usage. At or below
// 200000 tokens the request-side rule applies unchanged.
func contextWindowForTokens(model, anthropicBeta string, contextTokens int64) (int, bool) {
	if !isClaudeModel(model) {
		return 0, false
	}
	if contextTokens > int64(context1MWindow) {
		return 0, false
	}
	if contextTokens > int64(defaultClaudeContextWindow) {
		return context1MWindow, true
	}
	return contextWindow(model, anthropicBeta)
}

// modelFamily returns the model family ("opus", "sonnet", "haiku", "fable" or
// "mythos") derived from the model name, or "" when the name does not identify
// one.
func modelFamily(model string) string {
	name := strings.ToLower(strings.TrimSpace(model))
	// A "[1m]" suffix is a window option, not part of the name.
	if i := strings.IndexByte(name, '['); i >= 0 {
		name = name[:i]
	}
	for _, family := range []string{"opus", "sonnet", "haiku", "fable", "mythos"} {
		if strings.Contains(name, family) {
			return family
		}
	}
	return ""
}

// isClaudeModel reports whether model is a Claude model name.
func isClaudeModel(model string) bool {
	name := strings.ToLower(strings.TrimSpace(model))
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		name = name[i+1:]
	}
	return strings.HasPrefix(name, "claude-") || strings.HasPrefix(name, "claude.")
}

// modelOptsInto1M reports whether a model name carries the "[1m]" suffix.
func modelOptsInto1M(model string) bool {
	name := strings.ToLower(strings.TrimSpace(model))
	return strings.HasSuffix(name, "[1m]")
}

// betaOptsInto1M reports whether an anthropic-beta header value contains a
// context-1m flag. The header is a comma-separated list of landing flags.
func betaOptsInto1M(anthropicBeta string) bool {
	for _, flag := range strings.Split(anthropicBeta, ",") {
		if strings.Contains(strings.ToLower(flag), "context-1m") {
			return true
		}
	}
	return false
}
