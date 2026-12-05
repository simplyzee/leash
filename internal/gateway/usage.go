/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"sync"

	"github.com/simplyzee/leash/internal/money"
)

const (
	maxJSONResponse = 32 << 20 // bigger non-streamed responses go unmetered
	maxSSELine      = 4 << 20
)

// Usage is the tokens one call used. Input includes cached input:
// CacheRead and CacheWrite say how much of it was read from or written to
// the provider's prompt cache, which is priced differently.
type Usage struct {
	Input, Output         int64
	CacheRead, CacheWrite int64
}

// rawUsage covers Anthropic (input_tokens/output_tokens, plus cache tokens),
// OpenAI (prompt_tokens/completion_tokens) and Bedrock Converse
// (inputTokens/outputTokens, plus cache tokens) usage objects.
type rawUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	PromptTokens             int64 `json:"prompt_tokens"`
	CompletionTokens         int64 `json:"completion_tokens"`
	PromptTokensDetails      *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`

	// Bedrock Converse. Like Anthropic's, inputTokens leaves out cached tokens.
	ConverseInputTokens      int64 `json:"inputTokens"`
	ConverseOutputTokens     int64 `json:"outputTokens"`
	ConverseCacheReadTokens  int64 `json:"cacheReadInputTokens"`
	ConverseCacheWriteTokens int64 `json:"cacheWriteInputTokens"`
}

// usage adds up the counts. They come from the upstream's response, so they're
// not trusted: negative counts read as 0 (they'd refund the budget) and sums
// stop at the largest int64 rather than wrapping negative.
func (u rawUsage) usage() Usage {
	cacheWrite := money.Sum(nonNeg(u.CacheCreationInputTokens), nonNeg(u.ConverseCacheWriteTokens))
	cacheRead := money.Sum(nonNeg(u.CacheReadInputTokens), nonNeg(u.ConverseCacheReadTokens))
	return Usage{
		Input:  money.Sum(u.InputTokens, cacheWrite, cacheRead, u.PromptTokens, u.ConverseInputTokens),
		Output: money.Sum(u.OutputTokens, u.CompletionTokens, u.ConverseOutputTokens),
		// OpenAI counts cached tokens inside prompt_tokens; Anthropic counts
		// them separately from input_tokens.
		CacheRead:  money.Sum(cacheRead, u.cachedPrompt()),
		CacheWrite: cacheWrite,
	}
}

func (u rawUsage) cachedPrompt() int64 {
	if u.PromptTokensDetails == nil {
		return 0
	}
	return min(nonNeg(u.PromptTokensDetails.CachedTokens), nonNeg(u.PromptTokens))
}

func nonNeg(n int64) int64 { return max(n, 0) }

// geminiUsage is Gemini's usageMetadata. promptTokenCount includes cached
// content; thinking tokens are billed as output.
type geminiUsage struct {
	PromptTokenCount        int64 `json:"promptTokenCount"`
	CandidatesTokenCount    int64 `json:"candidatesTokenCount"`
	CachedContentTokenCount int64 `json:"cachedContentTokenCount"`
	ThoughtsTokenCount      int64 `json:"thoughtsTokenCount"`
	ToolUsePromptTokenCount int64 `json:"toolUsePromptTokenCount"`
}

func (g geminiUsage) usage() Usage {
	input := money.Sum(nonNeg(g.PromptTokenCount), nonNeg(g.ToolUsePromptTokenCount))
	return Usage{
		Input:     input,
		Output:    money.Sum(nonNeg(g.CandidatesTokenCount), nonNeg(g.ThoughtsTokenCount)),
		CacheRead: min(nonNeg(g.CachedContentTokenCount), input),
	}
}

type usageEnvelope struct {
	Usage   *rawUsage `json:"usage"`
	Message *struct {
		Usage *rawUsage `json:"usage"`
	} `json:"message"`
	UsageMetadata *geminiUsage `json:"usageMetadata"`
}

// usageFromJSON reads usage from one JSON document: a whole response, or one
// streamed event (Anthropic message_start carries it under message.usage).
// A JSON array, as Gemini streams without SSE, counts its largest element.
func usageFromJSON(doc []byte) (Usage, bool) {
	if d := bytes.TrimLeft(doc, " \t\r\n"); len(d) > 0 && d[0] == '[' {
		var items []json.RawMessage
		if err := json.Unmarshal(d, &items); err != nil {
			return Usage{}, false
		}
		var best Usage
		found := false
		for _, it := range items {
			if u, ok := usageFromJSON(it); ok {
				best, found = maxUsage(best, u), true
			}
		}
		return best, found
	}
	var env usageEnvelope
	if err := json.Unmarshal(doc, &env); err != nil {
		return Usage{}, false
	}
	switch {
	case env.Usage != nil:
		return env.Usage.usage(), true
	case env.Message != nil && env.Message.Usage != nil:
		return env.Message.Usage.usage(), true
	case env.UsageMetadata != nil:
		return env.UsageMetadata.usage(), true
	}
	return Usage{}, false
}

// maxUsage keeps the larger of each count: streamed counts are cumulative.
func maxUsage(a, b Usage) Usage {
	return Usage{Input: max(a.Input, b.Input), Output: max(a.Output, b.Output),
		CacheRead: max(a.CacheRead, b.CacheRead), CacheWrite: max(a.CacheWrite, b.CacheWrite)}
}

// meteredBody passes a response body through untouched while reading token usage
// from it. Streamed (SSE) counts are cumulative, so the highest value seen wins.
// done runs once, at EOF or Close, so a stream the agent abandons still counts.
type meteredBody struct {
	rc   io.ReadCloser
	sse  bool
	es   bool // AWS event stream (Bedrock)
	done func(Usage)

	buf      bytes.Buffer
	overflow bool
	line     []byte
	max      Usage
	once     sync.Once
}

func newMeteredBody(rc io.ReadCloser, sse bool, done func(Usage)) *meteredBody {
	return &meteredBody{rc: rc, sse: sse, done: done}
}

// meteredResponse picks how to meter a response: SSE, AWS event stream,
// or one JSON document.
func meteredResponse(rc io.ReadCloser, contentType string, done func(Usage)) *meteredBody {
	mt, _, _ := mime.ParseMediaType(contentType)
	return &meteredBody{rc: rc, sse: mt == "text/event-stream", es: mt == "application/vnd.amazon.eventstream", done: done}
}

func (m *meteredBody) Read(p []byte) (int, error) {
	n, err := m.rc.Read(p)
	if n > 0 {
		m.observe(p[:n])
	}
	if err == io.EOF {
		m.finish()
	}
	return n, err
}

func (m *meteredBody) Close() error {
	m.finish()
	return m.rc.Close()
}

func (m *meteredBody) observe(b []byte) {
	if m.es {
		if m.overflow {
			return
		}
		m.buf.Write(b)
		payloads, rest, err := splitEventStream(m.buf.Bytes())
		for _, p := range payloads {
			if u, ok := eventStreamUsage(p); ok {
				m.max = maxUsage(m.max, u)
			}
		}
		if err != nil {
			m.overflow = true // stop reading; what was counted stands
			m.buf.Reset()
			return
		}
		left := append([]byte(nil), rest...)
		m.buf.Reset()
		m.buf.Write(left)
		return
	}
	if !m.sse {
		if !m.overflow && m.buf.Len()+len(b) <= maxJSONResponse {
			m.buf.Write(b)
		} else {
			m.overflow = true
		}
		return
	}
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			if len(m.line)+len(b) <= maxSSELine {
				m.line = append(m.line, b...)
			}
			return
		}
		if len(m.line)+i <= maxSSELine {
			m.line = append(m.line, b[:i]...)
		}
		m.sseLine(m.line)
		m.line = m.line[:0]
		b = b[i+1:]
	}
}

func (m *meteredBody) sseLine(line []byte) {
	line = bytes.TrimRight(line, "\r")
	data, ok := bytes.CutPrefix(line, []byte("data:"))
	if !ok {
		return
	}
	if u, ok := usageFromJSON(bytes.TrimSpace(data)); ok {
		m.max = maxUsage(m.max, u)
	}
}

func (m *meteredBody) finish() {
	m.once.Do(func() {
		if m.es {
			m.done(m.max)
			return
		}
		if m.sse {
			if len(m.line) > 0 {
				m.sseLine(m.line)
			}
			m.done(m.max)
			return
		}
		if !m.overflow {
			if u, ok := usageFromJSON(m.buf.Bytes()); ok {
				m.done(u)
				return
			}
		}
		m.done(Usage{})
	})
}
