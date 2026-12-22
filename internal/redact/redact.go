/*
Copyright 2026 simplyzee.
*/

// Package redact finds secrets in what MCP servers send back, and replaces
// them (or withholds the result) before an agent sees them.
package redact

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"sort"
	"strings"

	leashv1 "github.com/simplyzee/leash/api/v1"
)

// MaxMessage is the largest message scanned. Bigger ones are withheld.
const MaxMessage = 4 << 20

// Default is the detector name that stands for every default detector.
const Default = "default"

type detector struct {
	name    string
	dflt    bool
	re      *regexp.Regexp
	valueAt int // if > 0, replace only this submatch (the value, not the key)
}

// Built-in detectors, run in this order. password-assignment's value can't
// start with "[", so it doesn't match what an earlier detector replaced.
// They match fixed prefixes or structures, so commit SHAs,
// UUIDs and plain base64 don't match.
var builtins = []detector{
	{name: "aws-access-key", dflt: true, re: regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`)},
	{name: "github-token", dflt: true, re: regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{36,255}|github_pat_[A-Za-z0-9_]{22,255})\b`)},
	{name: "gitlab-token", dflt: true, re: regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{20,}`)},
	{name: "slack-token", dflt: true, re: regexp.MustCompile(`\bxox[bpars]-[A-Za-z0-9-]{10,}`)},
	{name: "anthropic-key", dflt: true, re: regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{20,}`)},
	{name: "openai-key", dflt: true, re: regexp.MustCompile(`\bsk-(?:proj|svcacct)-[A-Za-z0-9_-]{20,}`)},
	{name: "stripe-key", dflt: true, re: regexp.MustCompile(`\b[rs]k_live_[A-Za-z0-9]{16,}`)},
	{name: "google-api-key", dflt: true, re: regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}`)},
	{name: "huggingface-token", dflt: true, re: regexp.MustCompile(`\bhf_[A-Za-z0-9]{34,}\b`)},
	{name: "npm-token", dflt: true, re: regexp.MustCompile(`\bnpm_[A-Za-z0-9]{36}\b`)},
	// The whole block; or, if it's cut off, everything after the header.
	{name: "private-key", dflt: true, re: regexp.MustCompile(`-----BEGIN[ A-Z0-9]*PRIVATE KEY-----(?:[\s\S]*?-----END[ A-Z0-9]*PRIVATE KEY-----|[\s\S]*)`)},
	{name: "jwt", dflt: true, re: regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`)},
	{name: "password-assignment", re: regexp.MustCompile(
		`(?i)(?:password|passwd|pwd|secret|api[_-]?key|access[_-]?token|auth[_-]?token|client[_-]?secret)\b["']?\s*[:=]\s*["']?([^\s"',;\[][^\s"',;]{5,})`), valueAt: 1},
}

// Detectors lists the built-in detector names, and whether each is a default.
func Detectors() map[string]bool {
	out := make(map[string]bool, len(builtins))
	for _, d := range builtins {
		out[d.name] = d.dflt
	}
	return out
}

// Redactor scans messages. A nil Redactor does nothing.
type Redactor struct {
	block bool
	dets  []detector
}

// New builds a Redactor from a policy's settings. It returns nil when
// redaction is turned off. A nil spec means the defaults.
func New(spec *leashv1.Redaction) (*Redactor, error) {
	if spec != nil && spec.Enabled != nil && !*spec.Enabled {
		return nil, nil
	}
	r := &Redactor{}
	names := []string{Default}
	if spec != nil {
		r.block = spec.Action == leashv1.RedactBlock
		if len(spec.Detectors) > 0 {
			names = spec.Detectors
		}
	}
	want := map[string]bool{}
	for _, n := range names {
		if n == Default {
			for _, d := range builtins {
				if d.dflt {
					want[d.name] = true
				}
			}
			continue
		}
		if _, ok := Detectors()[n]; !ok {
			return nil, fmt.Errorf("unknown detector %q", n)
		}
		want[n] = true
	}
	for _, d := range builtins {
		if want[d.name] {
			r.dets = append(r.dets, d)
		}
	}
	if spec != nil {
		for _, p := range spec.Patterns {
			re, err := regexp.Compile(p.Regex)
			if err != nil {
				return nil, fmt.Errorf("pattern %q: %w", p.Name, err)
			}
			r.dets = append(r.dets, detector{name: p.Name, re: re})
		}
	}
	return r, nil
}

// Result says what a scan found.
type Result struct {
	// Counts are secrets replaced, by detector.
	Counts map[string]int
	// Withheld is why the message was replaced by an error, if it was.
	Withheld string
}

// Total is the number of secrets found.
func (r Result) Total() int {
	n := 0
	for _, c := range r.Counts {
		n += c
	}
	return n
}

// Found reports whether the scan changed anything.
func (r Result) Found() bool { return r.Total() > 0 || r.Withheld != "" }

func (r Result) names() string {
	names := make([]string, 0, len(r.Counts))
	for n := range r.Counts {
		names = append(names, n)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// String replaces the secrets in s, counting them.
func (r *Redactor) String(s string, counts map[string]int) string {
	for _, d := range r.dets {
		if d.valueAt == 0 {
			s = d.re.ReplaceAllStringFunc(s, func(string) string {
				counts[d.name]++
				return "[REDACTED " + d.name + "]"
			})
			continue
		}
		var b strings.Builder
		last := 0
		for _, m := range d.re.FindAllStringSubmatchIndex(s, -1) {
			start, end := m[2*d.valueAt], m[2*d.valueAt+1]
			if start < 0 {
				continue
			}
			b.WriteString(s[last:start])
			b.WriteString("[REDACTED " + d.name + "]")
			counts[d.name]++
			last = end
		}
		if last > 0 {
			b.WriteString(s[last:])
			s = b.String()
		}
	}
	return s
}

// Message scans one JSON-RPC message (or a batch), as an MCP server sent it.
// It returns the message to pass on: unchanged if nothing was found.
// Several JSON values back to back are each scanned. Data that isn't JSON is
// scanned as text.
func (r *Redactor) Message(data []byte) ([]byte, Result) {
	res := Result{Counts: map[string]int{}}
	if r == nil {
		return data, res
	}
	if len(data) > MaxMessage {
		res.Withheld = fmt.Sprintf("it was larger than %d MiB, too large to check for secrets", MaxMessage>>20)
		return rpcError(nil, res.Withheld), res
	}
	values, ok := splitJSON(data)
	if !ok {
		out := r.String(string(data), res.Counts)
		return []byte(out), res
	}
	if len(values) == 1 {
		return r.value(data, values[0], res)
	}
	// Scan every value, so nothing after the first slips through to a client
	// that reads them all.
	parts := make([][]byte, len(values))
	changed := false
	for i, v := range values {
		out, sub := r.value(v, v, Result{Counts: map[string]int{}})
		res.add(sub)
		parts[i] = out
		changed = changed || sub.Found()
	}
	if !changed {
		return data, res
	}
	return bytes.Join(parts, []byte("\n")), res
}

// splitJSON returns the JSON values in data, or false if it isn't JSON.
func splitJSON(data []byte) ([]json.RawMessage, bool) {
	dec := json.NewDecoder(bytes.NewReader(data))
	var out []json.RawMessage
	for {
		var v json.RawMessage
		err := dec.Decode(&v)
		if err == io.EOF {
			return out, len(out) > 0
		}
		if err != nil {
			return nil, false
		}
		out = append(out, v)
	}
}

func (res *Result) add(sub Result) {
	for k, v := range sub.Counts {
		res.Counts[k] += v
	}
	if sub.Withheld != "" {
		res.Withheld = sub.Withheld
	}
}

// value scans one JSON value: a batch, a message or anything else. data is
// returned when nothing is found.
func (r *Redactor) value(data []byte, v json.RawMessage, res Result) ([]byte, Result) {
	switch v[0] {
	case '[':
		var batch []json.RawMessage
		if json.Unmarshal(v, &batch) != nil {
			break
		}
		changed := false
		for i, m := range batch {
			out, sub := r.Message(m)
			res.add(sub)
			if sub.Found() {
				batch[i], changed = out, true
			}
		}
		if !changed {
			return data, res
		}
		return marshal(batch), res
	case '{':
		var msg map[string]any
		dec := json.NewDecoder(bytes.NewReader(v))
		dec.UseNumber()
		if dec.Decode(&msg) != nil {
			break
		}
		binary := false
		for k, val := range msg {
			if k == "jsonrpc" || k == "id" || k == "method" {
				continue
			}
			msg[k] = r.walk(val, res.Counts, &binary)
		}
		r.keys(msg, res.Counts)
		_, isResult := msg["result"]
		if r.block && isResult && (res.Total() > 0 || binary) {
			if res.Total() > 0 {
				res.Withheld = "it contained a secret (" + res.names() + ")"
			} else {
				res.Withheld = "it contained binary content, which can't be checked for secrets"
			}
			res.Counts = map[string]int{}
			return rpcError(msg["id"], res.Withheld), res
		}
		if res.Total() == 0 {
			return data, res
		}
		return marshal(msg), res
	}
	// A string, number or literal on its own.
	var x any
	dec := json.NewDecoder(bytes.NewReader(v))
	dec.UseNumber()
	if dec.Decode(&x) != nil {
		return []byte(r.String(string(data), res.Counts)), res
	}
	binary := false
	x = r.walk(x, res.Counts, &binary)
	if res.Total() == 0 {
		return data, res
	}
	return marshal(x), res
}

func (r *Redactor) walk(v any, counts map[string]int, binary *bool) any {
	switch t := v.(type) {
	case string:
		return r.String(t, counts)
	case []any:
		for i := range t {
			t[i] = r.walk(t[i], counts, binary)
		}
		return t
	case map[string]any:
		typ, _ := t["type"].(string)
		media := slices.Contains([]string{"image", "audio"}, typ)
		for k, val := range t {
			if k == "blob" || (media && k == "data") {
				*binary = true
				continue
			}
			t[k] = r.walk(val, counts, binary)
		}
		r.keys(t, counts)
		return t
	}
	return v
}

// keys scans an object's keys, which can carry secrets as well as its values.
func (r *Redactor) keys(m map[string]any, counts map[string]int) {
	var found []string
	for k := range m {
		if r.String(k, map[string]int{}) != k {
			found = append(found, k)
		}
	}
	sort.Strings(found)
	for _, k := range found {
		nk := r.String(k, counts)
		for n := 2; ; n++ { // keep both if two keys redact the same way
			if _, taken := m[nk]; !taken {
				break
			}
			nk = fmt.Sprintf("%s (%d)", r.String(k, map[string]int{}), n)
		}
		m[nk] = m[k]
		delete(m, k)
	}
}

func rpcError(id any, reason string) []byte {
	return marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]any{"code": -32000, "message": "Leash: tool result withheld: " + reason},
	})
}

func marshal(v any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return bytes.TrimRight(b.Bytes(), "\n")
}
