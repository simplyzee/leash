/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"bytes"
	"encoding/json"
	"io"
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

// rawUsage covers Anthropic (input_tokens/output_tokens, plus cache tokens) and
// OpenAI (prompt_tokens/completion_tokens) usage objects.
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
}

// usage adds up the counts. They come from the upstream's response, so they're
// not trusted: negative counts read as 0 (they'd refund the budget) and sums
// stop at the largest int64 rather than wrapping negative.
func (u rawUsage) usage() Usage {
	cacheWrite := nonNeg(u.CacheCreationInputTokens)
	cacheRead := nonNeg(u.CacheReadInputTokens)
	return Usage{
		Input:  money.Sum(u.InputTokens, cacheWrite, cacheRead, u.PromptTokens),
		Output: money.Sum(u.OutputTokens, u.CompletionTokens),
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

type usageEnvelope struct {
	Usage   *rawUsage `json:"usage"`
	Message *struct {
		Usage *rawUsage `json:"usage"`
	} `json:"message"`
}

// usageFromJSON reads usage from one JSON document: a whole response, or one
// streamed event (Anthropic message_start carries it under message.usage).
func usageFromJSON(doc []byte) (Usage, bool) {
	var env usageEnvelope
	if err := json.Unmarshal(doc, &env); err != nil {
		return Usage{}, false
	}
	switch {
	case env.Usage != nil:
		return env.Usage.usage(), true
	case env.Message != nil && env.Message.Usage != nil:
		return env.Message.Usage.usage(), true
	}
	return Usage{}, false
}

// meteredBody passes a response body through untouched while reading token usage
// from it. Streamed (SSE) counts are cumulative, so the highest value seen wins.
// done runs once, at EOF or Close, so a stream the agent abandons still counts.
type meteredBody struct {
	rc   io.ReadCloser
	sse  bool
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
		m.max.Input = max(m.max.Input, u.Input)
		m.max.Output = max(m.max.Output, u.Output)
		m.max.CacheRead = max(m.max.CacheRead, u.CacheRead)
		m.max.CacheWrite = max(m.max.CacheWrite, u.CacheWrite)
	}
}

func (m *meteredBody) finish() {
	m.once.Do(func() {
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
