package usage

import "github.com/tidwall/gjson"

// readOpenAIUsage reads the OpenAI usage block:
//
//   - chat/completions, completions, embeddings: usage.prompt_tokens,
//     completion_tokens, prompt_tokens_details.cached_tokens and
//     completion_tokens_details.reasoning_tokens
//   - Responses API: usage (non-streaming) or response.usage (the
//     response.completed event) with input_tokens, output_tokens,
//     input_tokens_details.cached_tokens and
//     output_tokens_details.reasoning_tokens
//   - Realtime API: response.usage in response.done, using input_tokens,
//     output_tokens and input_token_details.cached_tokens
func readOpenAIUsage(ev gjson.Result, u *apiUsage) {
	// Local backends can correct earlier counters to numeric zero.
	readCount := setReported
	if u.keepPriorCountsOnZero {
		readCount = setCount
	}
	for _, path := range []string{"usage", "response.usage", "message.usage"} {
		b := ev.Get(path)
		if !b.IsObject() {
			continue
		}
		found := false
		if v := b.Get("prompt_tokens"); v.Exists() {
			found = readCount(&u.input, v) || found
		} else {
			found = readCount(&u.input, b.Get("input_tokens")) || found
		}
		if v := b.Get("completion_tokens"); v.Exists() {
			found = readCount(&u.output, v) || found
		} else {
			found = readCount(&u.output, b.Get("output_tokens")) || found
		}
		// Some compatibility routes return the Messages wire format.
		if setReported(&u.cached, b.Get("cache_read_input_tokens")) {
			u.inputExcludesCache = true
			setReported(&u.cacheWrite, b.Get("cache_creation_input_tokens"))
		} else if !setReported(&u.cached, b.Get("prompt_tokens_details.cached_tokens")) {
			if !setReported(&u.cached, b.Get("input_tokens_details.cached_tokens")) {
				setReported(&u.cached, b.Get("input_token_details.cached_tokens"))
			}
		}
		readReasoningTokens(b, u)
		if found {
			u.found = true
		}
	}
}

// Some local backends report explicit reasoning counts in both the OpenAI
// and Messages formats. A reported zero suppresses tokenizer fallback.
func readReasoningTokens(block gjson.Result, u *apiUsage) {
	if !setReported(&u.reasoning, block.Get("completion_tokens_details.reasoning_tokens")) {
		setReported(&u.reasoning, block.Get("output_tokens_details.reasoning_tokens"))
	}
}
