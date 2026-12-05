/*
Copyright 2026 simplyzee.
*/

package main

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"testing"
)

func field(num int, v []byte) []byte {
	b := binary.AppendUvarint(nil, uint64(num<<3|2))
	b = binary.AppendUvarint(b, uint64(len(v)))
	return append(b, v...)
}

func TestDecodeSpans(t *testing.T) {
	tid, _ := hex.DecodeString("4bf92f3577b34da6a3ce929d0e0e4736")
	// A varint field (kind = 2) and a fixed64 (start time) in the span, which
	// must be skipped.
	span := bytes.Join([][]byte{
		field(1, tid), field(2, []byte("12345678")),
		{6<<3 | 0, 2},
		append([]byte{7<<3 | 1}, make([]byte, 8)...),
		field(5, []byte("model anthropic")),
	}, nil)
	req := field(1, bytes.Join([][]byte{field(1, []byte("resource")), field(2, bytes.Join([][]byte{field(1, []byte("scope")), field(2, span)}, nil))}, nil))
	spans, err := decodeSpans(req)
	if err != nil || len(spans) != 1 {
		t.Fatalf("spans = %v, %v", spans, err)
	}
	if hex.EncodeToString(spans[0].traceID) != "4bf92f3577b34da6a3ce929d0e0e4736" || spans[0].name != "model anthropic" {
		t.Fatalf("span = %+v", spans[0])
	}
	if _, err := decodeSpans([]byte{0x0a, 0x10, 0x01}); err == nil {
		t.Fatal("truncated input decoded")
	}
}

func TestDecodeSpansRefusesHugeLength(t *testing.T) {
	// Field 1, length-delimited, with a length far past the input.
	huge := append([]byte{1<<3 | 2}, binary.AppendUvarint(nil, 1<<62)...)
	if _, err := decodeSpans(huge); err == nil {
		t.Fatal("a length past the input was accepted")
	}
	if _, err := decodeSpans(append(field(1, nil), 1<<3|2, 0x05, 'a')); err == nil {
		t.Fatal("a truncated field was accepted")
	}
}
