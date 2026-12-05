/*
Copyright 2026 simplyzee.
*/

package vault

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	vaultapi "github.com/hashicorp/vault/api"
)

// Token metadata keys a JWT role copies from the pod's projected
// ServiceAccount token.
const (
	MetaPodUID  = "leash_pod_uid"
	MetaPodName = "leash_pod_name"
)

// JWTRole is a JWT auth role for one ServiceAccount's projected tokens.
type JWTRole struct {
	// Subject is system:serviceaccount:<namespace>:<name>.
	Subject  string
	Audience string
	Policies []string
	TTL      time.Duration
}

// PutJWTRole creates or replaces a JWT auth role that only accepts pod-bound
// ServiceAccount tokens and records the pod on each Vault token, so a pod's
// tokens can be found and revoked when it exits.
func (c *Client) PutJWTRole(ctx context.Context, mount, name string, role JWTRole) error {
	ttl := int(role.TTL.Seconds())
	_, err := c.write(ctx, "auth/"+mount+"/role/"+name, map[string]interface{}{
		"role_type":       "jwt",
		"user_claim":      "sub",
		"bound_subject":   role.Subject,
		"bound_audiences": []string{role.Audience},
		// Only tokens bound to a pod: they carry the pod's UID.
		"bound_claims_type": "glob",
		"bound_claims":      map[string]interface{}{"/kubernetes.io/pod/uid": "*"},
		"claim_mappings": map[string]string{
			"/kubernetes.io/pod/uid":  MetaPodUID,
			"/kubernetes.io/pod/name": MetaPodName,
		},
		"token_policies": role.Policies,
		"token_ttl":      ttl,
		"token_max_ttl":  ttl,
	})
	return err
}

// DeleteAuthRole deletes a role on any auth mount.
func (c *Client) DeleteAuthRole(ctx context.Context, mount, name string) error {
	return c.delete(ctx, "auth/"+mount+"/role/"+name)
}

// TokenInfo is what Leash needs to know about a token.
type TokenInfo struct {
	Accessor string
	Meta     map[string]string
	Created  time.Time
}

// ListAccessors lists every token accessor. The token needs list and sudo on
// auth/token/accessors.
func (c *Client) ListAccessors(ctx context.Context) ([]string, error) {
	if err := c.login(ctx); err != nil {
		return nil, err
	}
	s, err := c.api.Logical().ListWithContext(ctx, "auth/token/accessors")
	if err != nil {
		return nil, fmt.Errorf("vault list auth/token/accessors: %w", err)
	}
	if s == nil || s.Data == nil {
		return nil, nil
	}
	keys, _ := s.Data["keys"].([]interface{})
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		if a, ok := k.(string); ok {
			out = append(out, a)
		}
	}
	return out, nil
}

// ErrTokenGone means the token expired or was revoked.
var ErrTokenGone = errors.New("token not found")

// LookupAccessor returns a token's metadata and creation time.
func (c *Client) LookupAccessor(ctx context.Context, accessor string) (TokenInfo, error) {
	s, err := c.write(ctx, "auth/token/lookup-accessor", map[string]interface{}{"accessor": accessor})
	if err != nil {
		if isGone(err) {
			return TokenInfo{}, ErrTokenGone
		}
		return TokenInfo{}, err
	}
	info := TokenInfo{Accessor: accessor, Meta: map[string]string{}}
	if s == nil || s.Data == nil {
		return info, nil
	}
	if meta, ok := s.Data["meta"].(map[string]interface{}); ok {
		for k, v := range meta {
			if sv, ok := v.(string); ok {
				info.Meta[k] = sv
			}
		}
	}
	info.Created = unixField(s.Data["creation_time"])
	return info, nil
}

// RevokeAccessor revokes a token, and its child tokens and leases.
func (c *Client) RevokeAccessor(ctx context.Context, accessor string) error {
	_, err := c.write(ctx, "auth/token/revoke-accessor", map[string]interface{}{"accessor": accessor})
	if err != nil && isGone(err) {
		return nil
	}
	return err
}

// isGone reports whether Vault answered that the accessor doesn't exist.
func isGone(err error) bool {
	var re *vaultapi.ResponseError
	if !errors.As(err, &re) {
		return false
	}
	if re.StatusCode == http.StatusNotFound {
		return true
	}
	if re.StatusCode == http.StatusBadRequest {
		for _, e := range re.Errors {
			if strings.Contains(e, "invalid accessor") {
				return true
			}
		}
	}
	return false
}

func unixField(v interface{}) time.Time {
	switch t := v.(type) {
	case json.Number:
		if n, err := t.Int64(); err == nil {
			return time.Unix(n, 0)
		}
	case float64:
		return time.Unix(int64(t), 0)
	case string:
		if n, err := strconv.ParseInt(t, 10, 64); err == nil {
			return time.Unix(n, 0)
		}
	}
	return time.Time{}
}
