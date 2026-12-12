/*
Copyright 2026 simplyzee.
*/

package webui

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"

	authenticationv1 "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// User is the person making a request, as Kubernetes knows them.
type User struct {
	Name   string
	Groups []string
}

// Clients gives each request a Kubernetes client that acts as the person
// making it, so the UI can never do more than they could with kubectl.
type Clients interface {
	For(r *http.Request) (client.Client, User, error)
}

// LocalClients is for kubectl leash ui: one person, their own kubeconfig.
type LocalClients struct {
	Client client.Client

	mu   sync.Mutex
	user User
}

// For returns the kubeconfig's client and user.
func (l *LocalClients) For(r *http.Request) (client.Client, User, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.user.Name == "" {
		name, err := WhoAmI(r.Context(), l.Client)
		if err != nil {
			return nil, User{}, fmt.Errorf("finding your Kubernetes user name: %w", err)
		}
		l.user = User{Name: name}
	}
	return l.Client, l.user, nil
}

// WhoAmI is the user name the API server knows c's caller by.
func WhoAmI(ctx context.Context, c client.Client) (string, error) {
	review := &authenticationv1.SelfSubjectReview{}
	if err := c.Create(ctx, review); err != nil {
		return "", err
	}
	if review.Status.UserInfo.Username == "" {
		return "", errors.New("the API server returned no user name")
	}
	return review.Status.UserInfo.Username, nil
}

// Default headers, as oauth2-proxy sends them.
const (
	DefaultUserHeader   = "X-Forwarded-User"
	DefaultGroupsHeader = "X-Forwarded-Groups"
)

// maxCachedClients bounds the per-user client cache.
const maxCachedClients = 256

// ProxyClients is for the UI running in the cluster behind an authenticating
// proxy. The proxy signs people in and passes who they are in request
// headers; the UI impersonates that user and those groups for every call to
// the API server, so Kubernetes RBAC decides what they can see and do.
//
// The headers are trusted, so nothing but the proxy may reach the UI: it
// listens on localhost and the proxy runs in the same pod.
type ProxyClients struct {
	// Config is the UI's own client config. Its identity needs only the
	// impersonate verb on users and groups.
	Config *rest.Config
	Scheme *runtime.Scheme
	// UserHeader and GroupsHeader name the headers the proxy sets. Groups may
	// be repeated headers, comma-separated, or both.
	UserHeader, GroupsHeader string
	// UserPrefix and GroupsPrefix are added to the names from the headers,
	// to match the API server's --oidc-username-prefix and
	// --oidc-groups-prefix.
	UserPrefix, GroupsPrefix string

	mu    sync.Mutex
	cache map[string]client.Client
}

// For returns a client that impersonates the request's user.
func (p *ProxyClients) For(r *http.Request) (client.Client, User, error) {
	u, err := p.user(r)
	if err != nil {
		return nil, User{}, err
	}
	key := u.Name + "\x00" + strings.Join(u.Groups, "\x00")
	p.mu.Lock()
	defer p.mu.Unlock()
	if c, ok := p.cache[key]; ok {
		return c, u, nil
	}
	cfg := rest.CopyConfig(p.Config)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: u.Name, Groups: u.Groups}
	c, err := client.New(cfg, client.Options{Scheme: p.Scheme})
	if err != nil {
		return nil, User{}, err
	}
	if p.cache == nil || len(p.cache) >= maxCachedClients {
		p.cache = map[string]client.Client{}
	}
	p.cache[key] = c
	return c, u, nil
}

// user reads who is asking from the proxy's headers. Kubernetes' own
// system: users and groups are refused or dropped: nobody signs in as a
// ServiceAccount, a node or system:masters through the proxy.
func (p *ProxyClients) user(r *http.Request) (User, error) {
	uh, gh := p.UserHeader, p.GroupsHeader
	if uh == "" {
		uh = DefaultUserHeader
	}
	if gh == "" {
		gh = DefaultGroupsHeader
	}
	name := strings.TrimSpace(r.Header.Get(uh))
	if name == "" {
		return User{}, &httpError{http.StatusUnauthorized, "not signed in: the request has no " + uh + " header from the auth proxy"}
	}
	name = p.UserPrefix + name
	if strings.HasPrefix(name, "system:") {
		return User{}, &httpError{http.StatusForbidden, "Kubernetes system users can't use the web UI"}
	}
	var groups []string
	for _, v := range r.Header.Values(gh) {
		for _, g := range strings.Split(v, ",") {
			g = strings.TrimSpace(g)
			if g == "" {
				continue
			}
			g = p.GroupsPrefix + g
			if strings.HasPrefix(g, "system:") {
				continue
			}
			groups = append(groups, g)
		}
	}
	slices.Sort(groups)
	return User{Name: name, Groups: slices.Compact(groups)}, nil
}
