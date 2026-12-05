/*
Copyright 2026 simplyzee.
*/

package main

import (
	"compress/gzip"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"net/http"
)

// otlpTraces receives OTLP/HTTP protobuf traces from the gateway and logs one
// line per span: "otlp span trace=<hex> name=<name>". Only the fields the demo
// checks are read, with a minimal protobuf reader, so the mock needs no
// OpenTelemetry dependency.
func otlpTraces(w http.ResponseWriter, r *http.Request) {
	var body io.Reader = http.MaxBytesReader(w, r.Body, 8<<20)
	if r.Header.Get("Content-Encoding") == "gzip" {
		zr, err := gzip.NewReader(body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		body = zr
	}
	data, err := io.ReadAll(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	spans, err := decodeSpans(data)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	for _, s := range spans {
		log.Printf("otlp span trace=%s name=%q", hex.EncodeToString(s.traceID), s.name)
	}
	w.Header().Set("Content-Type", "application/x-protobuf")
	w.WriteHeader(http.StatusOK)
}

type otlpSpan struct {
	traceID []byte
	name    string
}

// decodeSpans walks ExportTraceServiceRequest.resource_spans(1) →
// ResourceSpans.scope_spans(2) → ScopeSpans.spans(2) → Span.trace_id(1),
// Span.name(5).
func decodeSpans(req []byte) ([]otlpSpan, error) {
	var out []otlpSpan
	err := eachField(req, func(n uint64, rs []byte) error {
		if n != 1 {
			return nil
		}
		return eachField(rs, func(n uint64, ss []byte) error {
			if n != 2 {
				return nil
			}
			return eachField(ss, func(n uint64, sp []byte) error {
				if n != 2 {
					return nil
				}
				var s otlpSpan
				if err := eachField(sp, func(n uint64, v []byte) error {
					switch n {
					case 1:
						s.traceID = v
					case 5:
						s.name = string(v)
					}
					return nil
				}); err != nil {
					return err
				}
				out = append(out, s)
				return nil
			})
		})
	})
	return out, err
}

var errProto = errors.New("malformed protobuf")

// eachField calls fn with each length-delimited field; other wire types are
// skipped.
func eachField(b []byte, fn func(num uint64, v []byte) error) error {
	for len(b) > 0 {
		key, n := uvarint(b)
		if n <= 0 {
			return errProto
		}
		b = b[n:]
		num, typ := key>>3, key&7
		switch typ {
		case 0: // varint
			_, n = uvarint(b)
			if n <= 0 {
				return errProto
			}
			b = b[n:]
		case 1: // 64-bit
			if len(b) < 8 {
				return errProto
			}
			b = b[8:]
		case 5: // 32-bit
			if len(b) < 4 {
				return errProto
			}
			b = b[4:]
		case 2: // length-delimited
			l, n := length(b)
			if n <= 0 {
				return errProto
			}
			v := b[n : n+l]
			b = b[n+l:]
			if err := fn(num, v); err != nil {
				return err
			}
		default:
			return errProto
		}
	}
	return nil
}

func uvarint(b []byte) (uint64, int) {
	var x uint64
	for i := 0; i < len(b) && i < 10; i++ {
		x |= uint64(b[i]&0x7f) << (7 * i)
		if b[i] < 0x80 {
			return x, i + 1
		}
	}
	return 0, 0
}

// length reads a length varint and checks it fits in what follows. It
// returns the length and the varint's size, or 0, 0. Read as an int from the
// start, so a huge length is refused without converting from uint64.
func length(b []byte) (int, int) {
	l := 0
	for i := 0; i < len(b) && i < 4; i++ { // 4 varint bytes: up to 256 MiB
		l |= int(b[i]&0x7f) << (7 * i)
		if b[i] < 0x80 {
			if l > len(b)-(i+1) {
				return 0, 0
			}
			return l, i + 1
		}
	}
	return 0, 0
}
