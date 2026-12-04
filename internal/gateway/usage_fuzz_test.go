/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"bytes"
	"io"
	"math"
	"testing"
)

func checkUsage(t *testing.T, u Usage, from string, oneDoc bool) {
	t.Helper()
	if u.Input < 0 || u.Output < 0 || u.CacheRead < 0 || u.CacheWrite < 0 {
		t.Fatalf("negative usage %+v from %q", u, from)
	}
	// In a stream each count is the highest seen, maybe from different events,
	// so this only holds for one document.
	if oneDoc && u.Input < math.MaxInt64 && u.CacheRead+u.CacheWrite > u.Input {
		t.Fatalf("cache tokens exceed input %+v from %q", u, from)
	}
	price := Price{Input: 3, Output: 15, CacheRead: fptr(0.3), CacheWrite: fptr(3.75)}
	if c := price.Cost(u); c < 0 {
		t.Fatalf("negative cost %d for %+v from %q", c, u, from)
	}
}

func usageSeeds(f *testing.F) {
	for _, s := range []string{
		`{"usage":{"input_tokens":10,"cache_read_input_tokens":50,"cache_creation_input_tokens":20,"output_tokens":5}}`,
		`{"usage":{"prompt_tokens":100,"completion_tokens":7,"prompt_tokens_details":{"cached_tokens":60}}}`,
		`{"message":{"usage":{"input_tokens":3}}}`,
		`{"usage":{"input_tokens":-1000000,"output_tokens":-5}}`,
		`{"usage":{"input_tokens":9223372036854775807,"cache_read_input_tokens":9223372036854775807}}`,
		`{"usage":{"prompt_tokens":5,"prompt_tokens_details":{"cached_tokens":-9}}}`,
		"event: message_start\ndata: {\"message\":{\"usage\":{\"input_tokens\":12}}}\n\ndata: {\"usage\":{\"output_tokens\":40}}\r\n",
		"data: [DONE]\n",
	} {
		f.Add([]byte(s), false, uint8(7))
		f.Add([]byte(s), true, uint8(1))
	}
}

// Whatever a provider sends, usage is never negative and never costs less
// than nothing: either would refund the budget.
func FuzzUsageFromJSON(f *testing.F) {
	usageSeeds(f)
	f.Fuzz(func(t *testing.T, doc []byte, _ bool, _ uint8) {
		if u, ok := usageFromJSON(doc); ok {
			checkUsage(t, u, string(doc), true)
		}
	})
}

// chunkReader returns data a few bytes at a time.
type chunkReader struct {
	data []byte
	size int
}

func (c *chunkReader) Read(p []byte) (int, error) {
	if len(c.data) == 0 {
		return 0, io.EOF
	}
	n := min(c.size, len(p), len(c.data))
	copy(p, c.data[:n])
	c.data = c.data[n:]
	return n, nil
}

// The agent gets the response byte for byte, however it's chunked, and usage
// is reported exactly once.
func FuzzMeteredBody(f *testing.F) {
	usageSeeds(f)
	f.Fuzz(func(t *testing.T, data []byte, sse bool, chunk uint8) {
		calls := 0
		var got Usage
		m := newMeteredBody(io.NopCloser(&chunkReader{data: data, size: int(chunk%64) + 1}), sse, func(u Usage) {
			calls++
			got = u
		})
		out, err := io.ReadAll(m)
		if err != nil {
			t.Fatal(err)
		}
		_ = m.Close()
		if !bytes.Equal(out, data) {
			t.Fatalf("body changed: %q -> %q", data, out)
		}
		if calls != 1 {
			t.Fatalf("done called %d times", calls)
		}
		checkUsage(t, got, string(data), !sse)
	})
}
