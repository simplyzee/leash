/*
Copyright 2026 simplyzee.
*/

// Package vault is the small slice of the Vault API that Leash needs: ACL
// policies, Kubernetes auth roles and identity entities.
package vault

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	vaultapi "github.com/hashicorp/vault/api"
)

// DefaultTokenPath is where Kubernetes mounts the pod's ServiceAccount token.
const DefaultTokenPath = "/var/run/secrets/kubernetes.io/serviceaccount/token"

// Config configures how Leash itself authenticates to Vault.
//
// The address, TLS settings and namespace also come from the standard VAULT_*
// environment variables (VAULT_ADDR, VAULT_CACERT, VAULT_NAMESPACE, ...). If
// VAULT_TOKEN is set it is used as-is; otherwise Leash logs in with the
// Kubernetes auth method using its own ServiceAccount token.
type Config struct {
	Address   string
	AuthMount string
	Role      string
	TokenPath string
}

// KubernetesRole is a Kubernetes auth role for a set of agents.
type KubernetesRole struct {
	ServiceAccountNames []string
	Namespaces          []string
	Policies            []string
	TTL                 time.Duration
}

// Entity is a Vault identity entity.
type Entity struct {
	ID string
	// Created is true when the entity carries the name Leash asked for, i.e.
	// Leash created it rather than adopting one Vault made on an earlier login.
	Created bool
}

// Client talks to Vault on behalf of the operator.
type Client struct {
	api *vaultapi.Client
	cfg Config

	// staticToken is true when a token was supplied (VAULT_TOKEN), so no login is needed.
	staticToken bool

	mu        sync.Mutex
	expiry    time.Time
	accessors map[string]string
}

// New returns a client configured from cfg and the VAULT_* environment.
func New(cfg Config) (*Client, error) {
	conf := vaultapi.DefaultConfig()
	if conf.Error != nil {
		return nil, fmt.Errorf("vault config: %w", conf.Error)
	}
	if cfg.Address != "" {
		conf.Address = cfg.Address
	}
	api, err := vaultapi.NewClient(conf)
	if err != nil {
		return nil, fmt.Errorf("vault client: %w", err)
	}
	if cfg.AuthMount == "" {
		cfg.AuthMount = "kubernetes"
	}
	if cfg.TokenPath == "" {
		cfg.TokenPath = DefaultTokenPath
	}
	c := &Client{api: api, cfg: cfg, staticToken: api.Token() != "", accessors: map[string]string{}}
	if !c.staticToken && cfg.Role == "" {
		return nil, errors.New("vault: a role is required to log in with the Kubernetes auth method (or set VAULT_TOKEN)")
	}
	return c, nil
}

// NewWithToken returns a client that uses a fixed token. Used by tests.
func NewWithToken(address, token string) (*Client, error) {
	conf := vaultapi.DefaultConfig()
	conf.Address = address
	api, err := vaultapi.NewClient(conf)
	if err != nil {
		return nil, err
	}
	api.SetToken(token)
	return &Client{api: api, staticToken: true, accessors: map[string]string{}}, nil
}

// API exposes the underlying client, for tests and setup tasks.
func (c *Client) API() *vaultapi.Client { return c.api }

// login refreshes the operator's own token when it is close to expiry.
func (c *Client) login(ctx context.Context) error {
	if c.staticToken {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Until(c.expiry) > time.Minute {
		return nil
	}
	jwt, err := os.ReadFile(c.cfg.TokenPath)
	if err != nil {
		return fmt.Errorf("reading service account token: %w", err)
	}
	secret, err := c.api.Logical().WriteWithContext(ctx, "auth/"+c.cfg.AuthMount+"/login", map[string]interface{}{
		"role": c.cfg.Role,
		"jwt":  strings.TrimSpace(string(jwt)),
	})
	if err != nil {
		return fmt.Errorf("vault login: %w", err)
	}
	if secret == nil || secret.Auth == nil || secret.Auth.ClientToken == "" {
		return errors.New("vault login returned no token")
	}
	c.api.SetToken(secret.Auth.ClientToken)
	c.expiry = time.Now().Add(time.Duration(secret.Auth.LeaseDuration) * time.Second)
	return nil
}

func (c *Client) write(ctx context.Context, path string, data map[string]interface{}) (*vaultapi.Secret, error) {
	if err := c.login(ctx); err != nil {
		return nil, err
	}
	s, err := c.api.Logical().WriteWithContext(ctx, path, data)
	if err != nil {
		return nil, fmt.Errorf("vault write %s: %w", path, err)
	}
	return s, nil
}

func (c *Client) read(ctx context.Context, path string) (*vaultapi.Secret, error) {
	if err := c.login(ctx); err != nil {
		return nil, err
	}
	s, err := c.api.Logical().ReadWithContext(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("vault read %s: %w", path, err)
	}
	return s, nil
}

func (c *Client) delete(ctx context.Context, path string) error {
	if err := c.login(ctx); err != nil {
		return err
	}
	if _, err := c.api.Logical().DeleteWithContext(ctx, path); err != nil {
		return fmt.Errorf("vault delete %s: %w", path, err)
	}
	return nil
}

// RevokePrefix revokes every lease under prefix and waits for it to finish.
// The token needs update and sudo on sys/leases/revoke-prefix/<prefix>.
func (c *Client) RevokePrefix(ctx context.Context, prefix string) error {
	_, err := c.write(ctx, "sys/leases/revoke-prefix/"+strings.Trim(prefix, "/"), nil)
	return err
}

// PutPolicy creates or replaces an ACL policy.
func (c *Client) PutPolicy(ctx context.Context, name, rules string) error {
	_, err := c.write(ctx, "sys/policies/acl/"+name, map[string]interface{}{"policy": rules})
	return err
}

// DeletePolicy deletes an ACL policy. Deleting a missing policy is not an error.
func (c *Client) DeletePolicy(ctx context.Context, name string) error {
	return c.delete(ctx, "sys/policies/acl/"+name)
}

// PutKubernetesRole creates or replaces a Kubernetes auth role. Entity aliases are
// named <namespace>/<serviceaccount>, so the entity is predictable before the first login.
func (c *Client) PutKubernetesRole(ctx context.Context, mount, name string, role KubernetesRole) error {
	ttl := int(role.TTL.Seconds())
	_, err := c.write(ctx, "auth/"+mount+"/role/"+name, map[string]interface{}{
		"bound_service_account_names":      role.ServiceAccountNames,
		"bound_service_account_namespaces": role.Namespaces,
		"token_policies":                   role.Policies,
		"token_ttl":                        ttl,
		"token_max_ttl":                    ttl,
		"alias_name_source":                "serviceaccount_name",
	})
	return err
}

// EnsureEntity returns the entity for aliasName on mount, creating the entity
// (named name) and its alias if neither exists.
func (c *Client) EnsureEntity(ctx context.Context, name, mount, aliasName string, metadata map[string]string) (Entity, error) {
	accessor, err := c.mountAccessor(ctx, mount)
	if err != nil {
		return Entity{}, err
	}

	// An agent may already have logged in, in which case Vault created an entity.
	s, err := c.write(ctx, "identity/lookup/entity", map[string]interface{}{
		"alias_name":           aliasName,
		"alias_mount_accessor": accessor,
	})
	if err != nil {
		return Entity{}, err
	}
	if id := stringField(s, "id"); id != "" {
		return Entity{ID: id, Created: stringField(s, "name") == name}, nil
	}

	id, err := c.entityIDByName(ctx, name)
	if err != nil {
		return Entity{}, err
	}
	if id == "" {
		s, err := c.write(ctx, "identity/entity", map[string]interface{}{"name": name, "metadata": metadata})
		if err != nil {
			return Entity{}, err
		}
		if id = stringField(s, "id"); id == "" {
			return Entity{}, fmt.Errorf("vault created entity %s but returned no id", name)
		}
	}
	if _, err := c.write(ctx, "identity/entity-alias", map[string]interface{}{
		"name":           aliasName,
		"canonical_id":   id,
		"mount_accessor": accessor,
	}); err != nil {
		return Entity{}, err
	}
	return Entity{ID: id, Created: true}, nil
}

// SetEntityDisabled enables or disables an entity. Tokens of a disabled entity
// are rejected immediately, which is what makes the kill switch instant.
func (c *Client) SetEntityDisabled(ctx context.Context, id string, disabled bool) error {
	_, err := c.write(ctx, "identity/entity/id/"+id, map[string]interface{}{"disabled": disabled})
	return err
}

// DeleteEntity deletes an entity and its aliases.
func (c *Client) DeleteEntity(ctx context.Context, id string) error {
	return c.delete(ctx, "identity/entity/id/"+id)
}

func (c *Client) entityIDByName(ctx context.Context, name string) (string, error) {
	s, err := c.read(ctx, "identity/entity/name/"+name)
	if err != nil {
		return "", err
	}
	return stringField(s, "id"), nil
}

func (c *Client) mountAccessor(ctx context.Context, mount string) (string, error) {
	key := strings.Trim(mount, "/") + "/"
	c.mu.Lock()
	accessor, ok := c.accessors[key]
	c.mu.Unlock()
	if ok {
		return accessor, nil
	}

	if err := c.login(ctx); err != nil {
		return "", err
	}
	mounts, err := c.api.Sys().ListAuthWithContext(ctx)
	if err != nil {
		return "", fmt.Errorf("listing vault auth mounts: %w", err)
	}
	m, ok := mounts[key]
	if !ok || m == nil || m.Accessor == "" {
		return "", fmt.Errorf("vault auth mount %q not found", mount)
	}
	c.mu.Lock()
	c.accessors[key] = m.Accessor
	c.mu.Unlock()
	return m.Accessor, nil
}

func stringField(s *vaultapi.Secret, key string) string {
	if s == nil || s.Data == nil {
		return ""
	}
	v, _ := s.Data[key].(string)
	return v
}
