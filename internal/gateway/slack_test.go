/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	leashv1alpha1 "github.com/simplyzee/leash/api/v1alpha1"
)

var slackNow = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

const testSecret = "8f742231b10e8888abcd99yyyzzz85a5"

func sign(secret string, ts int64, body string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "v0:%d:%s", ts, body)
	return "v0=" + hex.EncodeToString(mac.Sum(nil))
}

func TestVerifySlackSignature(t *testing.T) {
	body := []byte("payload=x")
	ts := slackNow.Unix()
	good := sign(testSecret, ts, string(body))
	if err := VerifySlackSignature(testSecret, strconv.FormatInt(ts, 10), good, body, slackNow); err != nil {
		t.Fatalf("good signature: %v", err)
	}
	for name, tc := range map[string]struct {
		secret string
		ts     int64
		body   string
	}{
		"wrong secret": {secret: "other", ts: ts, body: string(body)},
		"tampered":     {secret: testSecret, ts: ts, body: "payload=y"},
		"stale":        {secret: testSecret, ts: ts - 600, body: string(body)},
		"future":       {secret: testSecret, ts: ts + 600, body: string(body)},
	} {
		sig := sign(tc.secret, tc.ts, string(body)) // tc.body differs when tampered
		if err := VerifySlackSignature(testSecret, strconv.FormatInt(tc.ts, 10), sig, []byte(tc.body), slackNow); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := VerifySlackSignature(testSecret, "nope", good, body, slackNow); err == nil {
		t.Error("bad timestamp accepted")
	}
}

func pendingApproval(mutate func(*leashv1alpha1.ToolApproval)) *leashv1alpha1.ToolApproval {
	exp := metav1.NewTime(slackNow.Add(4 * time.Minute))
	ta := &leashv1alpha1.ToolApproval{
		ObjectMeta: metav1.ObjectMeta{Name: "merge-pull-request-x7k2p", Namespace: "agents",
			Labels: map[string]string{labelManagedBy: "leash"}},
		Spec: leashv1alpha1.ToolApprovalSpec{Policy: "claude", Pod: "claude-0", Server: "github", Tool: "merge_pull_request",
			Arguments: `{"pr":42,"title":"<b>`, ExpiresAt: &exp},
	}
	if mutate != nil {
		mutate(ta)
	}
	return ta
}

func TestSlackApprovalMessage(t *testing.T) {
	ta := pendingApproval(nil)
	raw, _ := json.Marshal(slackApprovalMessage(ta, true))
	msg := string(raw)
	for _, want := range []string{`"action_id":"leash_approve"`, `"action_id":"leash_deny"`, `"value":"agents/merge-pull-request-x7k2p"`,
		`\u0026lt;b\u0026gt;`, `"confirm"`} {
		if !strings.Contains(msg, want) {
			t.Errorf("interactive message missing %s:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, `\u003cb\u003e`) {
		t.Error("arguments must be escaped for Slack")
	}
	raw, _ = json.Marshal(slackApprovalMessage(ta, false))
	if msg := string(raw); strings.Contains(msg, "leash_approve") || !strings.Contains(msg, "kubectl leash approve merge-pull-request-x7k2p -n agents") {
		t.Fatalf("plain message:\n%s", msg)
	}
}

type slackHarness struct {
	h       *SlackInteractions
	c       client.Client
	replies chan map[string]interface{}
}

func newSlackHarness(t *testing.T, approvers map[string]bool, objs ...client.Object) *slackHarness {
	c := newKubeClient(t, objs...)
	s := &slackHarness{c: c, replies: make(chan map[string]interface{}, 4)}
	s.h = &SlackInteractions{
		SigningSecret: testSecret, Client: c, Approvers: approvers, Log: logr.Discard(),
		now: func() time.Time { return slackNow },
		respond: func(_ context.Context, url string, msg map[string]interface{}) error {
			if url != "https://hooks.slack.com/actions/T1/1/abc" {
				t.Errorf("response_url = %s", url)
			}
			s.replies <- msg
			return nil
		},
	}
	return s
}

func (s *slackHarness) click(t *testing.T, action, value, user string) int {
	t.Helper()
	payload, _ := json.Marshal(map[string]interface{}{
		"type":         "block_actions",
		"user":         map[string]string{"id": user, "username": "zee"},
		"response_url": "https://hooks.slack.com/actions/T1/1/abc",
		"actions":      []map[string]string{{"action_id": action, "value": value}},
	})
	body := url.Values{"payload": {string(payload)}}.Encode()
	req := httptest.NewRequest(http.MethodPost, "/slack/interactions", strings.NewReader(body))
	req.Header.Set("X-Slack-Request-Timestamp", strconv.FormatInt(slackNow.Unix(), 10))
	req.Header.Set("X-Slack-Signature", sign(testSecret, slackNow.Unix(), body))
	rec := httptest.NewRecorder()
	s.h.ServeHTTP(rec, req)
	return rec.Code
}

func (s *slackHarness) reply(t *testing.T) string {
	t.Helper()
	select {
	case m := <-s.replies:
		b, _ := json.Marshal(m)
		return string(b)
	case <-time.After(2 * time.Second):
		t.Fatal("no reply to Slack")
		return ""
	}
}

func (s *slackHarness) approval(t *testing.T) *leashv1alpha1.ToolApproval {
	t.Helper()
	ta := &leashv1alpha1.ToolApproval{}
	if err := s.c.Get(context.Background(), types.NamespacedName{Namespace: "agents", Name: "merge-pull-request-x7k2p"}, ta); err != nil {
		t.Fatal(err)
	}
	return ta
}

func TestSlackApproveButton(t *testing.T) {
	s := newSlackHarness(t, nil, pendingApproval(nil))
	if code := s.click(t, slackApproveAction, "agents/merge-pull-request-x7k2p", "U123"); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	reply := s.reply(t)
	if !strings.Contains(reply, `"replace_original":true`) || !strings.Contains(reply, "Approved") || strings.Contains(reply, "leash_approve") {
		t.Fatalf("reply should replace the buttons with the outcome: %s", reply)
	}
	ta := s.approval(t)
	if ta.Spec.Decision != leashv1alpha1.DecisionApproved || ta.Spec.Reason != "approved by @zee (U123) in Slack" ||
		ta.Spec.DecidedBy != "slack:U123" || ta.Spec.DecidedAt == nil {
		t.Fatalf("spec = %+v", ta.Spec)
	}

	// A second click (Deny, say) can't change a final decision.
	s.click(t, slackDenyAction, "agents/merge-pull-request-x7k2p", "U123")
	if reply := s.reply(t); !strings.Contains(reply, "Approved") {
		t.Fatalf("reply = %s", reply)
	}
	if s.approval(t).Spec.Decision != leashv1alpha1.DecisionApproved {
		t.Fatal("decision changed")
	}
}

func TestSlackDenyButton(t *testing.T) {
	s := newSlackHarness(t, nil, pendingApproval(nil))
	s.click(t, slackDenyAction, "agents/merge-pull-request-x7k2p", "U123")
	if reply := s.reply(t); !strings.Contains(reply, "Denied") {
		t.Fatalf("reply = %s", reply)
	}
	if ta := s.approval(t); ta.Spec.Decision != leashv1alpha1.DecisionDenied {
		t.Fatalf("spec = %+v", ta.Spec)
	}
}

func TestSlackApproversList(t *testing.T) {
	s := newSlackHarness(t, map[string]bool{"U999": true}, pendingApproval(nil))
	s.click(t, slackApproveAction, "agents/merge-pull-request-x7k2p", "U123")
	if reply := s.reply(t); !strings.Contains(reply, "ephemeral") || !strings.Contains(reply, "approvers list") {
		t.Fatalf("reply = %s", reply)
	}
	if s.approval(t).Spec.Decision != "" {
		t.Fatal("someone not on the list decided")
	}
	s.click(t, slackApproveAction, "agents/merge-pull-request-x7k2p", "U999")
	s.reply(t)
	if s.approval(t).Spec.Decision != leashv1alpha1.DecisionApproved {
		t.Fatal("an approver should be able to decide")
	}
}

func TestSlackExpiredApproval(t *testing.T) {
	s := newSlackHarness(t, nil, pendingApproval(func(ta *leashv1alpha1.ToolApproval) {
		past := metav1.NewTime(slackNow.Add(-time.Minute))
		ta.Spec.ExpiresAt = &past
	}))
	s.click(t, slackApproveAction, "agents/merge-pull-request-x7k2p", "U123")
	if reply := s.reply(t); !strings.Contains(reply, "Expired") {
		t.Fatalf("reply = %s", reply)
	}
	if s.approval(t).Spec.Decision != "" {
		t.Fatal("an expired approval must not be decided")
	}
}

func TestSlackRefusesUnsignedRequests(t *testing.T) {
	s := newSlackHarness(t, nil, pendingApproval(nil))
	payload := `{"type":"block_actions","response_url":"https://hooks.slack.com/x","actions":[{"action_id":"leash_approve","value":"agents/merge-pull-request-x7k2p"}]}`
	body := url.Values{"payload": {payload}}.Encode()
	req := httptest.NewRequest(http.MethodPost, "/slack/interactions", strings.NewReader(body))
	req.Header.Set("X-Slack-Request-Timestamp", strconv.FormatInt(slackNow.Unix(), 10))
	req.Header.Set("X-Slack-Signature", sign("guessed", slackNow.Unix(), body))
	rec := httptest.NewRecorder()
	s.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status %d", rec.Code)
	}
	time.Sleep(50 * time.Millisecond)
	if s.approval(t).Spec.Decision != "" {
		t.Fatal("an unsigned click decided")
	}
}

func TestSlackIgnoresObjectsLeashDidNotCreate(t *testing.T) {
	s := newSlackHarness(t, nil, pendingApproval(func(ta *leashv1alpha1.ToolApproval) { ta.Labels = nil }))
	s.click(t, slackApproveAction, "agents/merge-pull-request-x7k2p", "U123")
	time.Sleep(100 * time.Millisecond)
	if s.approval(t).Spec.Decision != "" {
		t.Fatal("decided a ToolApproval Leash didn't create")
	}
}

func TestSlackNotifierPosts(t *testing.T) {
	var got map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got)
	}))
	defer srv.Close()
	n := &SlackNotifier{WebhookURL: srv.URL, Interactive: true}
	if err := n.Notify(context.Background(), pendingApproval(nil)); err != nil {
		t.Fatal(err)
	}
	if blocks, _ := got["blocks"].([]interface{}); len(blocks) != 4 {
		t.Fatalf("blocks = %v", got["blocks"])
	}
}
