/*
Copyright 2026 simplyzee.
*/

// Package webui serves the Leash web UI: the overview, approvals, runs and
// policies from kubectl leash, in a browser. Every call to the API server is
// made as the person using it (their kubeconfig, or impersonation behind an
// auth proxy), so Kubernetes RBAC decides what each person sees and does,
// and the UI never has more rights than they do.
package webui

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	leashv1 "github.com/simplyzee/leash/api/v1"
	"github.com/simplyzee/leash/internal/audit"
)

//go:embed static
var static embed.FS

// Server is the web UI.
type Server struct {
	Clients Clients
	// WriteActions allows approving, denying, freezing and unfreezing. Off,
	// the UI is read-only whatever the user's RBAC allows.
	WriteActions bool
	// Audit records every action taken through the UI.
	Audit audit.Sink
	// TraceURL links a run to its trace: {traceID} is replaced.
	TraceURL string
	// Version is shown in the UI.
	Version string
	Log     *slog.Logger
	Now     func() time.Time
}

// httpError is an error with the status code to answer it with.
type httpError struct {
	code int
	msg  string
}

func (e *httpError) Error() string { return e.msg }

// Handler serves the UI and its API.
func (s *Server) Handler() http.Handler {
	if s.Now == nil {
		s.Now = time.Now
	}
	if s.Log == nil {
		s.Log = slog.Default()
	}
	if s.Audit == nil {
		s.Audit = audit.Discard{}
	}
	files, err := fs.Sub(static, "static")
	if err != nil {
		panic(err) // the embedded directory is always there
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/me", s.me)
	mux.HandleFunc("GET /api/namespaces", s.namespaces)
	mux.HandleFunc("GET /api/snapshot", s.snapshot)
	mux.HandleFunc("POST /api/approvals/{namespace}/{name}", s.decide)
	mux.HandleFunc("POST /api/policies/{namespace}/{name}/freeze", s.freeze)
	mux.HandleFunc("GET /api/", func(w http.ResponseWriter, r *http.Request) {
		s.fail(w, &httpError{http.StatusNotFound, "no such API"})
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.Handle("GET /", http.FileServerFS(files))
	return secure(mux)
}

// secure adds headers that keep the UI from being framed, sniffed or made
// to load anything but its own files.
func secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; "+
			"font-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			h.Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) json(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// fail answers with err's message and the right status code. Errors from the
// API server keep theirs: a Forbidden says what RBAC refused.
func (s *Server) fail(w http.ResponseWriter, err error) {
	code, msg := http.StatusInternalServerError, err.Error()
	var he *httpError
	var st apierrors.APIStatus
	switch {
	case errors.As(err, &he):
		code = he.code
	case errors.As(err, &st) && st.Status().Code >= 400:
		code, msg = int(st.Status().Code), st.Status().Message
	case meta.IsNoMatchError(err):
		code, msg = http.StatusNotFound, "the Leash CRDs aren't installed in this cluster"
	}
	if code >= 500 {
		s.Log.Error("request failed", "error", err)
	}
	s.json(w, code, map[string]string{"error": msg})
}

// ---- reads ----

type meView struct {
	User         string `json:"user"`
	WriteActions bool   `json:"writeActions"`
	TraceURL     string `json:"traceURL,omitempty"`
	Version      string `json:"version"`
}

func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	_, u, err := s.Clients.For(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.json(w, http.StatusOK, meView{User: u.Name, WriteActions: s.WriteActions, TraceURL: s.TraceURL, Version: s.Version})
}

// namespaces lists namespaces, if the user may. If not, the UI asks them to
// type one.
func (s *Server) namespaces(w http.ResponseWriter, r *http.Request) {
	c, _, err := s.Clients.For(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	var list corev1.NamespaceList
	if err := c.List(r.Context(), &list); err != nil {
		if apierrors.IsForbidden(err) {
			s.json(w, http.StatusOK, map[string]any{"namespaces": []string{}, "canList": false})
			return
		}
		s.fail(w, err)
		return
	}
	names := make([]string, 0, len(list.Items))
	for _, n := range list.Items {
		names = append(names, n.Name)
	}
	s.json(w, http.StatusOK, map[string]any{"namespaces": names, "canList": true})
}

func (s *Server) snapshot(w http.ResponseWriter, r *http.Request) {
	c, _, err := s.Clients.For(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	ns := r.URL.Query().Get("namespace")
	var opts []client.ListOption
	if ns != "" {
		opts = append(opts, client.InNamespace(ns))
	}
	ctx := r.Context()

	var policies leashv1.AgentPolicyList
	if err := c.List(ctx, &policies, opts...); err != nil {
		if apierrors.IsForbidden(err) && ns == "" {
			s.fail(w, &httpError{http.StatusForbidden, "You can't list AgentPolicies in every namespace. Pick a namespace."})
			return
		}
		s.fail(w, err)
		return
	}
	var warnings []string
	// The other lists are optional: show what the user may read.
	list := func(l client.ObjectList, what string) {
		if err := c.List(ctx, l, opts...); err != nil {
			switch {
			case meta.IsNoMatchError(err):
			case apierrors.IsForbidden(err):
				warnings = append(warnings, "You can't read "+what+" here, so they aren't shown.")
			default:
				warnings = append(warnings, fmt.Sprintf("Couldn't read %s: %v", what, err))
			}
		}
	}
	var identities leashv1.AgentIdentityList
	var runs leashv1.AgentRunList
	var approvals leashv1.ToolApprovalList
	list(&identities, "AgentIdentities")
	list(&runs, "AgentRuns")
	list(&approvals, "ToolApprovals")

	snap := build(s.Now(), ns, policies.Items, identities.Items, runs.Items, approvals.Items)
	snap.Warnings = append(snap.Warnings, warnings...)
	s.json(w, http.StatusOK, snap)
}

// ---- writes ----

// maxBody bounds request bodies.
const maxBody = 16 << 10

// maxReason bounds a decision's reason.
const maxReason = 1024

// writable checks that a write may go ahead: write actions are on, and the
// request came from the UI's own page, not another site.
func (s *Server) writable(r *http.Request) error {
	if !s.WriteActions {
		return &httpError{http.StatusForbidden, "The web UI is read-only. Set webUI.writeActions=true in the Helm chart to approve and freeze here."}
	}
	// A custom header can't be sent cross-site without a CORS preflight,
	// which the UI never answers.
	if r.Header.Get("X-Leash-Request") != "1" {
		return &httpError{http.StatusForbidden, "missing X-Leash-Request header"}
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return &httpError{http.StatusUnsupportedMediaType, "send JSON"}
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
		return &httpError{http.StatusForbidden, "cross-site request refused"}
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		if u, err := url.Parse(origin); err != nil || u.Host != r.Host {
			return &httpError{http.StatusForbidden, "cross-origin request refused"}
		}
	}
	return nil
}

func decode(w http.ResponseWriter, r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return &httpError{http.StatusBadRequest, "bad request body: " + err.Error()}
	}
	return nil
}

type decisionRequest struct {
	Decision leashv1.ToolApprovalDecision `json:"decision"`
	Reason   string                       `json:"reason"`
}

func (s *Server) decide(w http.ResponseWriter, r *http.Request) {
	if err := s.writable(r); err != nil {
		s.fail(w, err)
		return
	}
	var req decisionRequest
	if err := decode(w, r, &req); err != nil {
		s.fail(w, err)
		return
	}
	if req.Decision != leashv1.DecisionApproved && req.Decision != leashv1.DecisionDenied {
		s.fail(w, &httpError{http.StatusBadRequest, "decision must be Approved or Denied"})
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if len(req.Reason) > maxReason {
		s.fail(w, &httpError{http.StatusBadRequest, fmt.Sprintf("the reason is longer than %d characters", maxReason)})
		return
	}
	c, u, err := s.Clients.For(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	ctx := r.Context()
	key := types.NamespacedName{Namespace: r.PathValue("namespace"), Name: r.PathValue("name")}
	a := &leashv1.ToolApproval{}
	if err := c.Get(ctx, key, a); err != nil {
		s.fail(w, err)
		return
	}
	now := s.Now()
	switch approvalState(a, now) {
	case "Waiting":
	case "Expired":
		s.fail(w, &httpError{http.StatusConflict, "This approval has expired: the agent's call was already refused."})
		return
	default:
		s.fail(w, &httpError{http.StatusConflict, fmt.Sprintf("This call was already %s by %s.", strings.ToLower(string(a.Spec.Decision)), a.Spec.DecidedBy)})
		return
	}
	reason := req.Reason
	if reason == "" {
		reason = fmt.Sprintf("%s by %s in the Leash web UI", strings.ToLower(string(req.Decision)), u.Name)
	}
	// resourceVersion makes the patch fail if someone decided in the meantime.
	patch, _ := json.Marshal(map[string]any{
		"metadata": map[string]any{"resourceVersion": a.ResourceVersion},
		"spec": map[string]any{
			"decision": req.Decision, "reason": reason, "decidedBy": u.Name,
			"decidedAt": metav1.NewTime(now.UTC().Truncate(time.Second)),
		},
	})
	if err := c.Patch(ctx, a, client.RawPatch(types.MergePatchType, patch)); err != nil {
		if apierrors.IsConflict(err) {
			err = &httpError{http.StatusConflict, "Someone else changed this approval first. Refresh to see their decision."}
		}
		s.fail(w, err)
		return
	}
	decision := audit.Approved
	if req.Decision == leashv1.DecisionDenied {
		decision = audit.ApprovalDenied
	}
	s.Audit.Record(audit.Event{
		Source: "webui", Action: audit.ActionApprovalDecide, Decision: decision, Actor: u.Name,
		Namespace: a.Namespace, Policy: a.Spec.Policy, Pod: a.Spec.Pod, PodUID: a.Spec.PodUID,
		ServiceAccount: a.Spec.ServiceAccount, Server: a.Spec.Server, Tool: a.Spec.Tool, Rule: a.Spec.Rule,
		Reason: reason,
	})
	s.json(w, http.StatusOK, map[string]string{"decision": string(req.Decision), "decidedBy": u.Name})
}

type freezeRequest struct {
	Frozen bool `json:"frozen"`
}

func (s *Server) freeze(w http.ResponseWriter, r *http.Request) {
	if err := s.writable(r); err != nil {
		s.fail(w, err)
		return
	}
	var req freezeRequest
	if err := decode(w, r, &req); err != nil {
		s.fail(w, err)
		return
	}
	c, u, err := s.Clients.For(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	ctx := r.Context()
	key := types.NamespacedName{Namespace: r.PathValue("namespace"), Name: r.PathValue("name")}
	p := &leashv1.AgentPolicy{}
	if err := c.Get(ctx, key, p); err != nil {
		s.fail(w, err)
		return
	}
	if p.Spec.Frozen != req.Frozen {
		patch, _ := json.Marshal(map[string]any{"spec": map[string]any{"frozen": req.Frozen}})
		if err := c.Patch(ctx, p, client.RawPatch(types.MergePatchType, patch)); err != nil {
			s.fail(w, err)
			return
		}
		action := audit.ActionUnfreeze
		if req.Frozen {
			action = audit.ActionFreeze
		}
		s.Audit.Record(audit.Event{Source: "webui", Action: action, Actor: u.Name, Namespace: p.Namespace, Policy: p.Name})
	}
	// The operator does the rest; the UI watches the policy's phase.
	s.json(w, http.StatusAccepted, map[string]bool{"frozen": req.Frozen})
}
