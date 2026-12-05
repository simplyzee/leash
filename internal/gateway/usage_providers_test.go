/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"hash/crc32"
	"io"
	"testing"
)

func TestGeminiUsage(t *testing.T) {
	doc := `{"candidates":[],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":20,"cachedContentTokenCount":40,"thoughtsTokenCount":5,"toolUsePromptTokenCount":3,"totalTokenCount":128}}`
	u, ok := usageFromJSON([]byte(doc))
	if !ok || u != (Usage{Input: 103, Output: 25, CacheRead: 40}) {
		t.Fatalf("usage = %+v, %v", u, ok)
	}
	// streamGenerateContent without alt=sse: a JSON array of chunks.
	arr := `[{"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":3}},{"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":20}}]`
	u, ok = usageFromJSON([]byte(arr))
	if !ok || u.Input != 100 || u.Output != 20 {
		t.Fatalf("array usage = %+v, %v", u, ok)
	}
	if _, ok := usageFromJSON([]byte(`[{"candidates":[]}]`)); ok {
		t.Fatal("usage found in an array without any")
	}
}

func TestConverseUsage(t *testing.T) {
	doc := `{"output":{},"usage":{"inputTokens":50,"outputTokens":10,"totalTokens":60,"cacheReadInputTokens":30,"cacheWriteInputTokens":5}}`
	u, ok := usageFromJSON([]byte(doc))
	if !ok || u != (Usage{Input: 85, Output: 10, CacheRead: 30, CacheWrite: 5}) {
		t.Fatalf("usage = %+v, %v", u, ok)
	}
	if u, _ := usageFromJSON([]byte(`{"usage":{"inputTokens":-9,"outputTokens":4}}`)); u.Input < 0 {
		t.Fatalf("negative input counted: %+v", u)
	}
}

// eventMessage builds one AWS event stream message.
func eventMessage(eventType string, payload []byte) []byte {
	var hdr bytes.Buffer
	for _, h := range [][2]string{{":event-type", eventType}, {":message-type", "event"}} {
		hdr.WriteByte(byte(len(h[0])))
		hdr.WriteString(h[0])
		hdr.WriteByte(7) // string
		_ = binary.Write(&hdr, binary.BigEndian, uint16(len(h[1])))
		hdr.WriteString(h[1])
	}
	total := uint32(12 + hdr.Len() + len(payload) + 4)
	var m bytes.Buffer
	_ = binary.Write(&m, binary.BigEndian, total)
	_ = binary.Write(&m, binary.BigEndian, uint32(hdr.Len()))
	_ = binary.Write(&m, binary.BigEndian, crc32.ChecksumIEEE(m.Bytes()))
	m.Write(hdr.Bytes())
	m.Write(payload)
	_ = binary.Write(&m, binary.BigEndian, crc32.ChecksumIEEE(m.Bytes()))
	return m.Bytes()
}

func meterAll(t *testing.T, contentType string, body []byte, chunk int) Usage {
	t.Helper()
	var got Usage
	done := 0
	m := meteredResponse(io.NopCloser(&chunkReader{data: body, size: chunk}), contentType, func(u Usage) { got = u; done++ })
	out, err := io.ReadAll(m)
	if err != nil || !bytes.Equal(out, body) {
		t.Fatalf("body changed or failed: %v", err)
	}
	_ = m.Close()
	if done != 1 {
		t.Fatalf("done called %d times", done)
	}
	return got
}

func TestConverseStreamUsage(t *testing.T) {
	var body []byte
	body = append(body, eventMessage("messageStart", []byte(`{"role":"assistant"}`))...)
	body = append(body, eventMessage("contentBlockDelta", []byte(`{"delta":{"text":"hi"},"contentBlockIndex":0}`))...)
	body = append(body, eventMessage("metadata", []byte(`{"usage":{"inputTokens":40,"outputTokens":12,"totalTokens":52},"metrics":{"latencyMs":100}}`))...)
	for _, chunk := range []int{1, 7, 1 << 16} {
		if u := meterAll(t, "application/vnd.amazon.eventstream", body, chunk); u.Input != 40 || u.Output != 12 {
			t.Fatalf("chunk %d: usage = %+v", chunk, u)
		}
	}
}

func TestInvokeStreamUsage(t *testing.T) {
	enc := func(s string) []byte {
		return []byte(`{"bytes":"` + base64.StdEncoding.EncodeToString([]byte(s)) + `"}`)
	}
	var body []byte
	body = append(body, eventMessage("chunk", enc(`{"type":"message_start","message":{"usage":{"input_tokens":70,"output_tokens":1}}}`))...)
	body = append(body, eventMessage("chunk", enc(`{"type":"message_delta","usage":{"output_tokens":33}}`))...)
	if u := meterAll(t, "application/vnd.amazon.eventstream", body, 5); u.Input != 70 || u.Output != 33 {
		t.Fatalf("usage = %+v", u)
	}
}

func TestEventStreamCorruptStopsMetering(t *testing.T) {
	good := eventMessage("metadata", []byte(`{"usage":{"inputTokens":40,"outputTokens":12}}`))
	bad := append([]byte(nil), eventMessage("metadata", []byte(`{"usage":{"inputTokens":999,"outputTokens":999}}`))...)
	bad[9] ^= 0xff // break the prelude CRC
	u := meterAll(t, "application/vnd.amazon.eventstream", append(good, bad...), 3)
	if u.Input != 40 || u.Output != 12 {
		t.Fatalf("usage = %+v", u)
	}
}
