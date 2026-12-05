/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"hash/crc32"
)

// AWS event stream framing, which Bedrock uses for streamed responses
// (application/vnd.amazon.eventstream). Each message is:
//
//	total length (4) | headers length (4) | prelude CRC (4) | headers | payload | message CRC (4)
//
// The gateway only reads payloads, to count tokens; the stream itself is
// passed to the agent untouched.

const maxEventStreamMessage = 16 << 20

var errEventStream = errors.New("malformed event stream")

// splitEventStream returns the payloads of the complete messages at the start
// of buf, and what's left after them.
func splitEventStream(buf []byte) (payloads [][]byte, rest []byte, err error) {
	for len(buf) >= 12 {
		if crc32.ChecksumIEEE(buf[0:8]) != binary.BigEndian.Uint32(buf[8:12]) {
			return payloads, nil, errEventStream
		}
		// Lengths are uint32, so they fit an int.
		total := int(binary.BigEndian.Uint32(buf[0:4]))
		headers := int(binary.BigEndian.Uint32(buf[4:8]))
		if total < 16 || total > maxEventStreamMessage || headers > total-16 {
			return payloads, nil, errEventStream
		}
		if len(buf) < total {
			break
		}
		payloads = append(payloads, buf[12+headers:total-4])
		buf = buf[total:]
	}
	return payloads, buf, nil
}

// eventStreamUsage reads token usage from one Bedrock stream payload: a
// ConverseStream metadata event ({"usage": ...}), or an InvokeModel chunk
// ({"bytes": base64 of the model's own event, such as Anthropic's}).
func eventStreamUsage(payload []byte) (Usage, bool) {
	if u, ok := usageFromJSON(payload); ok {
		return u, true
	}
	var chunk struct {
		Bytes string `json:"bytes"`
	}
	if json.Unmarshal(payload, &chunk) != nil || chunk.Bytes == "" {
		return Usage{}, false
	}
	inner, err := base64.StdEncoding.DecodeString(chunk.Bytes)
	if err != nil {
		return Usage{}, false
	}
	return usageFromJSON(inner)
}
