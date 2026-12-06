/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	leashv1alpha1 "github.com/simplyzee/leash/api/v1alpha1"
)

// Slack action IDs on approval messages.
const (
	slackApproveAction = "leash_approve"
	slackDenyAction    = "leash_deny"
)

// SlackNotifier posts approval requests to a Slack incoming webhook. With
// Interactive set, each message has Approve and Deny buttons, answered by
// SlackInteractions; otherwise it shows the kubectl commands.
type SlackNotifier struct {
	WebhookURL  string
	Interactive bool
	HTTP        *http.Client
}

func (s *SlackNotifier) Notify(ctx context.Context, ta *leashv1alpha1.ToolApproval) error {
	msg := slackApprovalMessage(ta, s.Interactive)
	return postJSON(ctx, s.HTTP, s.WebhookURL, msg)
}

func postJSON(ctx context.Context, hc *http.Client, target string, v interface{}) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("posting to Slack: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("posting to Slack: HTTP %d", resp.StatusCode)
	}
	return nil
}

// slackText escapes text for Slack mrkdwn.
func slackText(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// slackCode puts s in a code span, without letting it close the span early.
func slackCode(s string) string {
	return "`" + strings.ReplaceAll(slackText(s), "`", "'") + "`"
}

func approvalArgs(ta *leashv1alpha1.ToolApproval) string {
	args := ta.Spec.Arguments
	if len(args) > 1500 {
		args = args[:1500] + "…"
	}
	if args == "" {
		args = "(none)"
	}
	return "```" + strings.ReplaceAll(slackText(args), "```", "'''") + "```"
}

// approvalSummary is the message's first block, and its notification text.
func approvalSummary(ta *leashv1alpha1.ToolApproval) string {
	s := fmt.Sprintf("Agent %s (policy %s) wants to call %s on MCP server %s.",
		slackCode(ta.Namespace+"/"+ta.Spec.Pod), slackCode(ta.Spec.Policy), slackCode(ta.Spec.Tool), slackCode(ta.Spec.Server))
	if ta.Spec.Rule != "" {
		s += " Held by rule " + slackCode(ta.Spec.Rule) + "."
	}
	return s
}

func mrkdwn(text string) map[string]interface{} {
	return map[string]interface{}{"type": "section", "text": map[string]string{"type": "mrkdwn", "text": text}}
}

func slackContext(text string) map[string]interface{} {
	return map[string]interface{}{"type": "context", "elements": []map[string]string{{"type": "mrkdwn", "text": text}}}
}

func slackApprovalMessage(ta *leashv1alpha1.ToolApproval, interactive bool) map[string]interface{} {
	ref := ta.Namespace + "/" + ta.Name
	expires := "never"
	if ta.Spec.ExpiresAt != nil {
		expires = fmt.Sprintf("<!date^%d^{time}|%s>", ta.Spec.ExpiresAt.Unix(), ta.Spec.ExpiresAt.UTC().Format(time.RFC3339))
	}
	blocks := []map[string]interface{}{
		mrkdwn(":closed_lock_with_key: *Leash: tool call needs approval*\n" + approvalSummary(ta)),
		mrkdwn("*Arguments*\n" + approvalArgs(ta)),
	}
	if interactive {
		blocks = append(blocks, map[string]interface{}{
			"type":     "actions",
			"block_id": "leash_decision",
			"elements": []map[string]interface{}{
				{
					"type": "button", "action_id": slackApproveAction, "value": ref, "style": "primary",
					"text": map[string]string{"type": "plain_text", "text": "Approve"},
					"confirm": map[string]interface{}{
						"title":   map[string]string{"type": "plain_text", "text": "Approve this call?"},
						"text":    map[string]string{"type": "mrkdwn", "text": "The agent will run " + slackCode(ta.Spec.Tool) + " with the arguments shown."},
						"confirm": map[string]string{"type": "plain_text", "text": "Approve"},
						"deny":    map[string]string{"type": "plain_text", "text": "Cancel"},
					},
				},
				{
					"type": "button", "action_id": slackDenyAction, "value": ref, "style": "danger",
					"text": map[string]string{"type": "plain_text", "text": "Deny"},
				},
			},
		})
		blocks = append(blocks, slackContext(fmt.Sprintf("ToolApproval %s · expires %s", slackCode(ref), expires)))
	} else {
		blocks = append(blocks, slackContext(fmt.Sprintf(
			"Approve: %s · Deny: %s · expires %s",
			slackCode(fmt.Sprintf("kubectl leash approve %s -n %s", ta.Name, ta.Namespace)),
			slackCode(fmt.Sprintf("kubectl leash deny %s -n %s --reason \"...\"", ta.Name, ta.Namespace)),
			expires)))
	}
	return map[string]interface{}{
		"text":   "Leash: tool call needs approval. " + approvalSummary(ta),
		"blocks": blocks,
	}
}

// slackOutcomeMessage replaces an approval message once it is decided.
func slackOutcomeMessage(ta *leashv1alpha1.ToolApproval, outcome string) map[string]interface{} {
	return map[string]interface{}{
		"replace_original": true,
		"text":             "Leash: " + outcome,
		"blocks": []map[string]interface{}{
			mrkdwn(":closed_lock_with_key: *Leash: tool call*\n" + approvalSummary(ta)),
			mrkdwn("*Arguments*\n" + approvalArgs(ta)),
			slackContext(outcome),
		},
	}
}

// SlackInteractions answers the Approve and Deny buttons. Slack sends button
// clicks to the app's Request URL, which should reach this handler. Requests are
// checked against the app's signing secret, so only Slack can decide approvals.
type SlackInteractions struct {
	SigningSecret string
	Client        client.Client
	// Approvers, if not empty, are the Slack user IDs allowed to decide.
	// Everyone in the channel can otherwise.
	Approvers map[string]bool
	HTTP      *http.Client
	Log       logr.Logger
	now       func() time.Time
	// respond posts to a response_url; replaced in tests.
	respond func(ctx context.Context, url string, msg map[string]interface{}) error
}

// maxSlackSkew is how old a signed request may be.
const maxSlackSkew = 5 * time.Minute

func (h *SlackInteractions) clock() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

// VerifySlackSignature checks a request body against Slack's v0 signature.
func VerifySlackSignature(secret, timestamp, signature string, body []byte, now time.Time) error {
	ts, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return fmt.Errorf("bad timestamp")
	}
	if d := now.Sub(time.Unix(ts, 0)); d > maxSlackSkew || d < -maxSlackSkew {
		return fmt.Errorf("stale request")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "v0:%s:", timestamp)
	mac.Write(body)
	want := "v0=" + hex.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(want), []byte(signature)) {
		return fmt.Errorf("bad signature")
	}
	return nil
}

type slackPayload struct {
	Type string `json:"type"`
	User struct {
		ID       string `json:"id"`
		Username string `json:"username"`
		Name     string `json:"name"`
	} `json:"user"`
	ResponseURL string `json:"response_url"`
	Actions     []struct {
		ActionID string `json:"action_id"`
		Value    string `json:"value"`
	} `json:"actions"`
}

func (h *SlackInteractions) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if err := VerifySlackSignature(h.SigningSecret, r.Header.Get("X-Slack-Request-Timestamp"),
		r.Header.Get("X-Slack-Signature"), body, h.clock()); err != nil {
		h.Log.Info("refused Slack request", "reason", err.Error())
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	form, err := url.ParseQuery(string(body))
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	var p slackPayload
	if err := json.Unmarshal([]byte(form.Get("payload")), &p); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	// Slack wants an answer within 3s; the outcome goes to response_url.
	w.WriteHeader(http.StatusOK)
	if p.Type != "block_actions" || len(p.Actions) == 0 || !strings.HasPrefix(p.ResponseURL, "https://hooks.slack.com/") {
		return
	}
	act := p.Actions[0]
	var decision string
	switch act.ActionID {
	case slackApproveAction:
		decision = leashv1alpha1.DecisionApproved
	case slackDenyAction:
		decision = leashv1alpha1.DecisionDenied
	default:
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Second)
	go func() {
		defer cancel()
		h.decide(ctx, p, act.Value, decision)
	}()
}

func (h *SlackInteractions) post(ctx context.Context, url string, msg map[string]interface{}) {
	send := h.respond
	if send == nil {
		send = func(ctx context.Context, url string, msg map[string]interface{}) error {
			return postJSON(ctx, h.HTTP, url, msg)
		}
	}
	if err := send(ctx, url, msg); err != nil {
		h.Log.Error(err, "answering Slack")
	}
}

func (h *SlackInteractions) ephemeral(ctx context.Context, url, text string) {
	h.post(ctx, url, map[string]interface{}{"response_type": "ephemeral", "replace_original": false, "text": text})
}

func (h *SlackInteractions) decide(ctx context.Context, p slackPayload, ref, decision string) {
	who := p.User.Username
	if who == "" {
		who = p.User.Name
	}
	log := h.Log.WithValues("slackUser", p.User.ID, "toolApproval", ref)
	if len(h.Approvers) > 0 && !h.Approvers[p.User.ID] {
		log.Info("Slack user may not decide approvals")
		h.ephemeral(ctx, p.ResponseURL, "You're not on the Leash approvers list, so you can't decide this.")
		return
	}
	ns, name, ok := strings.Cut(ref, "/")
	if !ok || ns == "" || name == "" {
		return
	}
	key := types.NamespacedName{Namespace: ns, Name: name}

	for attempt := 0; attempt < 3; attempt++ {
		ta := &leashv1alpha1.ToolApproval{}
		if err := h.Client.Get(ctx, key, ta); err != nil {
			if apierrors.IsNotFound(err) {
				h.ephemeral(ctx, p.ResponseURL, "That approval no longer exists.")
			} else {
				log.Error(err, "reading ToolApproval")
				h.ephemeral(ctx, p.ResponseURL, "Leash couldn't read the approval; try again.")
			}
			return
		}
		if ta.Labels[labelManagedBy] != "leash" {
			return
		}
		switch {
		case ta.Spec.Decision != "":
			h.post(ctx, p.ResponseURL, slackOutcomeMessage(ta, decidedText(ta)))
			return
		case ta.Spec.ExpiresAt != nil && !ta.Spec.ExpiresAt.After(h.clock()):
			h.post(ctx, p.ResponseURL, slackOutcomeMessage(ta, ":hourglass: Expired: nobody decided in time, so the call was refused."))
			return
		}

		reason := fmt.Sprintf("%s by @%s (%s) in Slack", strings.ToLower(decision), who, p.User.ID)
		now := metav1.NewTime(h.clock().UTC().Truncate(time.Second))
		patch, _ := json.Marshal(map[string]interface{}{
			"metadata": map[string]string{"resourceVersion": ta.ResourceVersion},
			"spec": map[string]interface{}{"decision": decision, "reason": reason,
				"decidedBy": SlackDecider(p.User.ID), "decidedAt": now},
		})
		err := h.Client.Patch(ctx, ta, client.RawPatch(types.MergePatchType, patch))
		switch {
		case apierrors.IsConflict(err):
			continue // decided elsewhere at the same moment; look again
		case err != nil:
			log.Error(err, "deciding ToolApproval")
			h.ephemeral(ctx, p.ResponseURL, "Leash couldn't record your decision: "+err.Error())
			return
		}
		log.Info("ToolApproval decided in Slack", "decision", decision)
		ta.Spec.Decision, ta.Spec.Reason = decision, reason
		h.post(ctx, p.ResponseURL, slackOutcomeMessage(ta, decidedText(ta)))
		return
	}
}

func decidedText(ta *leashv1alpha1.ToolApproval) string {
	icon := ":white_check_mark: Approved"
	if ta.Spec.Decision == leashv1alpha1.DecisionDenied {
		icon = ":no_entry: Denied"
	}
	if ta.Spec.Reason == "" {
		return icon
	}
	return icon + ": " + slackText(ta.Spec.Reason)
}

// SlackDecider is the decidedBy of a decision made in Slack. Leash's admission
// policy lets only the gateway write it.
func SlackDecider(userID string) string { return "slack:" + userID }
