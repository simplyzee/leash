/*
Copyright 2026 simplyzee.
*/

package redact

import (
	"encoding/json"
	"strings"
	"testing"

	leashv1 "github.com/simplyzee/leash/api/v1"
)

// Fake secrets, built at run time so scanners don't flag this file.
var (
	hfToken   = "hf_" + strings.Repeat("Te5t", 8) + "AA"
	npmToken  = "npm_" + strings.Repeat("Te5t", 9)
	ghToken   = "ghp_" + strings.Repeat("a1B2", 9)
	awsKey    = "AKIA" + "IOSFODNN7EXAMPLE"
	jwtToken  = "eyJhbGciOiJIUzI1NiJ9" + ".eyJzdWIiOiIxMjM0NTY3ODkwIn0" + ".dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U"
	pemHeader = "-----BEGIN RSA " + "PRIVATE KEY-----"
	pemFooter = "-----END RSA " + "PRIVATE KEY-----"
	pem       = pemHeader + "\nMIIEowIBAAKCAQEAuexample\nline2\n" + pemFooter
)

func mustNew(t *testing.T, spec *leashv1.Redaction) *Redactor {
	t.Helper()
	r, err := New(spec)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func toolResult(text string) []byte {
	b, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 7,
		"result": map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}},
	})
	return b
}

func TestDefaultDetectors(t *testing.T) {
	r := mustNew(t, nil)
	for name, secret := range map[string]string{
		"github-token":      ghToken,
		"aws-access-key":    awsKey,
		"jwt":               jwtToken,
		"private-key":       pem,
		"gitlab-token":      "glpat-" + strings.Repeat("x", 20),
		"huggingface-token": hfToken,
		"npm-token":         npmToken,
		"slack-token":       "xoxb-" + "1234567890-abcdef",
		"anthropic-key":     "sk-ant-" + "api03-" + strings.Repeat("k", 24),
		"openai-key":        "sk-proj-" + strings.Repeat("o", 24),
		"stripe-key":        "sk_live_" + strings.Repeat("s", 24),
		"google-api-key":    "AIza" + strings.Repeat("g", 35),
	} {
		counts := map[string]int{}
		got := r.String("value: "+secret+" end", counts)
		if strings.Contains(got, secret) || got != "value: [REDACTED "+name+"] end" || counts[name] != 1 {
			t.Errorf("%s: got %q, counts %v", name, got, counts)
		}
	}
}

func TestNoFalsePositives(t *testing.T) {
	r := mustNew(t, &leashv1.Redaction{Detectors: []string{"default", "password-assignment"}})
	for _, s := range []string{
		"commit 3f9c2a7b8e1d4c5f6a7b8c9d0e1f2a3b4c5d6e7f",
		"id 123e4567-e89b-12d3-a456-426614174000",
		"base64 SGVsbG8sIHdvcmxkISBUaGlzIGlzIGEgdGVzdA==",
		"the ghp_ prefix alone",
		"password: short",
		"-----BEGIN PUBLIC KEY-----\nMIIB\n-----END PUBLIC KEY-----",
	} {
		counts := map[string]int{}
		if got := r.String(s, counts); got != s {
			t.Errorf("changed %q to %q", s, got)
		}
	}
}

// The lower bound differs from npm's exact length; the fake fixtures
// exercise both rules without a live token or provider request.
func TestPackageAndModelTokenBoundaries(t *testing.T) {
	r := mustNew(t, nil)
	for _, text := range []string{
		"release tag hf_short",
		"hf_" + strings.Repeat("a", 33),
		"npm_" + strings.Repeat("a", 35),
		"npm_" + strings.Repeat("a", 37),
		"npm_" + strings.Repeat("a", 35) + "!",
		"build_" + hfToken,
		"build_" + npmToken,
	} {
		counts := map[string]int{}
		if got := r.String(text, counts); got != text || len(counts) != 0 {
			t.Errorf("lookalike %q changed to %q, counts %v", text, got, counts)
		}
	}

	counts := map[string]int{}
	if got := r.String(hfToken+"7", counts); got != "[REDACTED huggingface-token]" || counts["huggingface-token"] != 1 {
		t.Fatalf("longer Hugging Face test value: got %q, counts %v", got, counts)
	}
}

func TestPackageAndModelTokensInJSON(t *testing.T) {
	r := mustNew(t, nil)
	in := toolResult("download=" + hfToken + "; publish=" + npmToken + "; status=ready")
	out, res := r.Message(in)
	want := "download=[REDACTED huggingface-token]; publish=[REDACTED npm-token]; status=ready"
	if !json.Valid(out) || string(out) != string(toolResult(want)) {
		t.Fatalf("got %s, want %s", out, toolResult(want))
	}
	if res.Total() != 2 || res.Counts["huggingface-token"] != 1 || res.Counts["npm-token"] != 1 || res.Withheld != "" {
		t.Fatalf("unexpected redaction result: %+v", res)
	}
}

func TestPasswordAssignmentKeepsTheKey(t *testing.T) {
	r := mustNew(t, &leashv1.Redaction{Detectors: []string{"password-assignment"}})
	counts := map[string]int{}
	got := r.String(`DB_PASSWORD=hunter2hunter2 and "api_key": "abcdef123456"`, counts)
	want := `DB_PASSWORD=[REDACTED password-assignment] and "api_key": "[REDACTED password-assignment]"`
	if got != want || counts["password-assignment"] != 2 {
		t.Fatalf("got %q (%v)", got, counts)
	}
	// A value another detector already replaced isn't replaced again.
	counts = map[string]int{}
	r2 := mustNew(t, &leashv1.Redaction{Detectors: []string{"default", "password-assignment"}})
	if got := r2.String("api_key="+ghToken, counts); got != "api_key=[REDACTED github-token]" || counts["password-assignment"] != 0 {
		t.Fatalf("got %q (%v)", got, counts)
	}
	// It isn't a default detector.
	if got := mustNew(t, nil).String("password=hunter2hunter2", map[string]int{}); got != "password=hunter2hunter2" {
		t.Fatalf("default redactor changed %q", got)
	}
}

func TestTruncatedPrivateKey(t *testing.T) {
	counts := map[string]int{}
	got := mustNew(t, nil).String("key:\n"+pemHeader+"\nMIIEowIBAAKCAQEA (cut off)", counts)
	if got != "key:\n[REDACTED private-key]" {
		t.Fatalf("got %q", got)
	}
}

func TestMessageReplace(t *testing.T) {
	r := mustNew(t, nil)
	in := toolResult("token=" + ghToken)
	out, res := r.Message(in)
	if res.Counts["github-token"] != 1 || res.Withheld != "" {
		t.Fatalf("%+v", res)
	}
	if strings.Contains(string(out), ghToken) || !strings.Contains(string(out), `token=[REDACTED github-token]`) {
		t.Fatalf("out = %s", out)
	}
	var msg struct {
		ID json.Number `json:"id"`
	}
	if err := json.Unmarshal(out, &msg); err != nil || msg.ID != "7" {
		t.Fatalf("id not kept: %s", out)
	}
	// Nothing found: passed on byte for byte.
	clean := toolResult("all clear")
	if out, res := r.Message(clean); string(out) != string(clean) || res.Found() {
		t.Fatalf("clean message changed: %s %+v", out, res)
	}
}

func TestMessageStructuredAndResources(t *testing.T) {
	r := mustNew(t, nil)
	in := []byte(`{"jsonrpc":"2.0","id":"a","result":{"content":[{"type":"resource","resource":{"uri":"file:///x","text":"` + awsKey + `"}}],"structuredContent":{"env":{"KEY":"` + awsKey + `"},"n":12345678901234567890}}}`)
	out, res := r.Message(in)
	if res.Counts["aws-access-key"] != 2 || strings.Contains(string(out), awsKey) {
		t.Fatalf("%s %+v", out, res)
	}
	if !strings.Contains(string(out), "12345678901234567890") {
		t.Fatalf("large number not kept exactly: %s", out)
	}
}

func TestMessageBlock(t *testing.T) {
	r := mustNew(t, &leashv1.Redaction{Action: leashv1.RedactBlock})
	out, res := r.Message(toolResult("here: " + ghToken))
	if !strings.Contains(res.Withheld, "github-token") || strings.Contains(string(out), ghToken) {
		t.Fatalf("%s %+v", out, res)
	}
	var msg struct {
		ID    json.Number `json:"id"`
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(out, &msg); err != nil || msg.ID != "7" || !strings.HasPrefix(msg.Error.Message, "Leash: tool result withheld") {
		t.Fatalf("out = %s", out)
	}
	// Binary content can't be checked, so it's withheld under Block...
	img := []byte(`{"jsonrpc":"2.0","id":8,"result":{"content":[{"type":"image","data":"iVBORw0KGgo=","mimeType":"image/png"}]}}`)
	if _, res := r.Message(img); !strings.Contains(res.Withheld, "binary") {
		t.Fatalf("%+v", res)
	}
	// ...and passed as it is under Replace.
	if out, res := mustNew(t, nil).Message(img); res.Found() || string(out) != string(img) {
		t.Fatalf("%s %+v", out, res)
	}
}

func TestMessageEdges(t *testing.T) {
	r := mustNew(t, nil)
	// Not JSON: scanned as text.
	if out, res := r.Message([]byte("plain " + awsKey)); res.Counts["aws-access-key"] != 1 || strings.Contains(string(out), awsKey) {
		t.Fatalf("%s %+v", out, res)
	}
	// Batches.
	batch := []byte(`[` + string(toolResult(ghToken)) + `,` + string(toolResult("fine")) + `]`)
	if out, res := r.Message(batch); res.Counts["github-token"] != 1 || strings.Contains(string(out), ghToken) || !strings.Contains(string(out), "fine") {
		t.Fatalf("%s %+v", out, res)
	}
	// Too large: withheld.
	big := toolResult(strings.Repeat("x", MaxMessage))
	if out, res := r.Message(big); !strings.Contains(res.Withheld, "too large") || len(out) > 1000 {
		t.Fatalf("%+v", res)
	}
	// Server requests and notifications are scanned too.
	note := []byte(`{"jsonrpc":"2.0","method":"notifications/message","params":{"data":"` + ghToken + `"}}`)
	if out, _ := r.Message(note); strings.Contains(string(out), ghToken) {
		t.Fatalf("notification not scanned: %s", out)
	}
}

func TestNewSettings(t *testing.T) {
	off := false
	if r, err := New(&leashv1.Redaction{Enabled: &off}); r != nil || err != nil {
		t.Fatalf("turned off: %v %v", r, err)
	}
	if _, err := New(&leashv1.Redaction{Detectors: []string{"no-such"}}); err == nil || !strings.Contains(err.Error(), "no-such") {
		t.Fatalf("err = %v", err)
	}
	if _, err := New(&leashv1.Redaction{Patterns: []leashv1.RedactionPattern{{Name: "bad", Regex: "(unclosed"}}}); err == nil || !strings.Contains(err.Error(), `"bad"`) {
		t.Fatalf("err = %v", err)
	}
	r := mustNew(t, &leashv1.Redaction{Detectors: []string{"jwt"}, Patterns: []leashv1.RedactionPattern{{Name: "employee-id", Regex: `EMP-[0-9]{6}`}}})
	counts := map[string]int{}
	got := r.String("EMP-123456 "+ghToken+" "+jwtToken, counts)
	if got != "[REDACTED employee-id] "+ghToken+" [REDACTED jwt]" {
		t.Fatalf("got %q", got)
	}
	var nilR *Redactor
	if out, res := nilR.Message([]byte("x " + ghToken)); res.Found() || !strings.Contains(string(out), ghToken) {
		t.Fatal("nil redactor changed the message")
	}
}
