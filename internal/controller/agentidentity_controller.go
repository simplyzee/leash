/*
Copyright 2026 simplyzee.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	leashv1alpha1 "github.com/simplyzee/leash/api/v1alpha1"
	"github.com/simplyzee/leash/internal/audit"
	"github.com/simplyzee/leash/internal/vault"
)

const (
	// IdentityFinalizer makes sure Vault objects are removed with the identity.
	IdentityFinalizer = "leash.simplyzee.dev/vault-cleanup"
	// IdentityLabel is set on ServiceAccounts Leash creates.
	IdentityLabel = "leash.simplyzee.dev/agent-identity"

	// PolicyRefIndex indexes AgentIdentities by spec.policyRef.name.
	PolicyRefIndex = ".spec.policyRef.name"

	defaultVaultTTL = 15 * time.Minute
)

// Identity condition and event reasons.
const (
	ReasonActive              = "Active"
	ReasonInvalidIdentity     = "InvalidIdentity"
	ReasonServiceAccountError = "ServiceAccountError"
	ReasonVaultNotConfigured  = "VaultNotConfigured"
	ReasonVaultError          = "VaultError"
	ReasonVaultPathsRefused   = "VaultPathsNotAllowed"
	ReasonPolicyNotFound      = "PolicyNotFound"
	ReasonNoPolicyRef         = "NoPolicyRef"
	ReasonLinked              = "Linked"
	ReasonServiceAccountMade  = "ServiceAccountCreated"
	ReasonVaultCleanupFailed  = "VaultCleanupFailed"
	ReasonLeasesRevoked       = "LeasesRevoked"
	ReasonRevokeFailed        = "RevokeFailed"
)

var secretPathRE = regexp.MustCompile(`^[A-Za-z0-9_\-.]+/[A-Za-z0-9_\-./+*]*$`)

// VaultClient is what the identity controller needs from Vault.
type VaultClient interface {
	PutPolicy(ctx context.Context, name, rules string) error
	DeletePolicy(ctx context.Context, name string) error
	PutKubernetesRole(ctx context.Context, mount, name string, role vault.KubernetesRole) error
	PutJWTRole(ctx context.Context, mount, name string, role vault.JWTRole) error
	DeleteAuthRole(ctx context.Context, mount, name string) error
	EnsureEntity(ctx context.Context, name, mount, aliasName string, metadata map[string]string) (vault.Entity, error)
	SetEntityDisabled(ctx context.Context, id string, disabled bool) error
	DeleteEntity(ctx context.Context, id string) error
	RevokePrefix(ctx context.Context, prefix string) error
}

// AgentIdentityReconciler manages agent ServiceAccounts and their Vault access.
type AgentIdentityReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
	// Audit receives lease revocations; nothing is recorded if nil.
	Audit audit.Sink
	// APIReader lists pods uncached to check which run as the identity's
	// ServiceAccount. Defaults to Client.
	APIReader client.Reader
	// Vault is nil when Leash runs without Vault; identities that ask for Vault
	// then report VaultNotConfigured.
	Vault VaultClient
	// VaultAllowedPaths are the Vault paths AgentIdentities may grant, as
	// prefixes ending in "/" or exact paths; "{namespace}" is the identity's
	// namespace. Empty refuses every identity that asks for Vault: without it,
	// anyone who can create an AgentIdentity could grant themselves any secret
	// Leash's Vault token can.
	VaultAllowedPaths []string
}

// VaultPathsAllowed checks an identity's secret paths against the operator's
// allowlist.
func VaultPathsAllowed(id *leashv1alpha1.AgentIdentity, allowed []string) error {
	if len(allowed) == 0 {
		return errors.New("Leash has no Vault path allowlist (vault.allowedPaths in the chart, --vault-allowed-paths), so it grants no Vault paths")
	}
	var errs []error
	for _, p := range id.Spec.Vault.SecretPaths {
		ok := false
		for _, a := range allowed {
			a = strings.ReplaceAll(a, "{namespace}", id.Namespace)
			if p == a || (strings.HasSuffix(a, "/") && strings.HasPrefix(p, a)) {
				ok = true
				break
			}
		}
		if !ok {
			errs = append(errs, fmt.Errorf("vault.secretPaths %q is outside the paths Leash may grant in namespace %s (%s)",
				p, id.Namespace, strings.ReplaceAll(strings.Join(allowed, ", "), "{namespace}", id.Namespace)))
		}
	}
	return errors.Join(errs...)
}

// +kubebuilder:rbac:groups=leash.simplyzee.dev,resources=agentidentities,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=leash.simplyzee.dev,resources=agentidentities/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=leash.simplyzee.dev,resources=agentidentities/finalizers,verbs=update
// +kubebuilder:rbac:groups=leash.simplyzee.dev,resources=agentpolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list;watch;create

// VaultObjectName names the Vault policy, role and entity for an identity. The
// namespace cannot contain dots, so names are unique per identity.
func VaultObjectName(id *leashv1alpha1.AgentIdentity) string {
	return "leash." + id.Namespace + "." + id.Name
}

// Vault auth methods an identity can use.
const (
	AuthMethodKubernetes = "kubernetes"
	AuthMethodJWT        = "jwt"
	defaultJWTAudience   = "vault"
)

// VaultAuthMethod is the identity's auth method, kubernetes by default.
func VaultAuthMethod(id *leashv1alpha1.AgentIdentity) string {
	if id.Spec.Vault != nil && id.Spec.Vault.AuthMethod == AuthMethodJWT {
		return AuthMethodJWT
	}
	return AuthMethodKubernetes
}

// VaultEntityAlias is the alias Vault gives the agents' logins: with the
// Kubernetes auth method (alias_name_source serviceaccount_name)
// <namespace>/<serviceaccount>, and with JWT the token's subject.
func VaultEntityAlias(id *leashv1alpha1.AgentIdentity) string {
	if VaultAuthMethod(id) == AuthMethodJWT {
		return serviceAccountSubject(id)
	}
	return id.Namespace + "/" + id.Spec.ServiceAccountName
}

func serviceAccountSubject(id *leashv1alpha1.AgentIdentity) string {
	return "system:serviceaccount:" + id.Namespace + ":" + id.Spec.ServiceAccountName
}

var leasePrefixRE = regexp.MustCompile(`^[A-Za-z0-9_\-.]+(/[A-Za-z0-9_\-.]+)+$`)

// ValidateIdentity re-checks the CRD's rules, which also keeps HCL injection out
// of the generated Vault policy.
func ValidateIdentity(id *leashv1alpha1.AgentIdentity) error {
	var errs []error
	if id.Spec.ServiceAccountName == "" {
		errs = append(errs, errors.New("serviceAccountName is required"))
	}
	if v := id.Spec.Vault; v != nil {
		if len(v.SecretPaths) == 0 {
			errs = append(errs, errors.New("vault.secretPaths must list at least one path"))
		}
		for i, p := range v.SecretPaths {
			switch {
			case !secretPathRE.MatchString(p):
				errs = append(errs, fmt.Errorf("vault.secretPaths[%d] %q: must be <mount>/<path> using letters, digits, _ - . / and the globs * +", i, p))
			case strings.HasPrefix(p, "sys/"), strings.HasPrefix(p, "auth/"), strings.HasPrefix(p, "identity/"):
				errs = append(errs, fmt.Errorf("vault.secretPaths[%d] %q: sys/, auth/ and identity/ paths are not allowed", i, p))
			case hasDotSegment(p):
				errs = append(errs, fmt.Errorf("vault.secretPaths[%d] %q: . and .. segments are not allowed", i, p))
			}
		}
		for i, l := range v.RevokeOnFreeze {
			switch {
			case !leasePrefixRE.MatchString(l):
				errs = append(errs, fmt.Errorf("vault.revokeOnFreeze[%d] %q: must be <mount>/<path> using letters, digits, _ - . and /", i, l))
			case strings.HasPrefix(l, "sys/"), strings.HasPrefix(l, "auth/"), strings.HasPrefix(l, "identity/"), strings.HasPrefix(l, "cubbyhole/"):
				errs = append(errs, fmt.Errorf("vault.revokeOnFreeze[%d] %q: sys/, auth/, identity/ and cubbyhole/ prefixes are not allowed", i, l))
			case !LeasePrefixAllowed(v.SecretPaths, l):
				errs = append(errs, fmt.Errorf("vault.revokeOnFreeze[%d] %q: must be one of secretPaths or under one", i, l))
			}
		}
		if v.TTL != nil && (v.TTL.Duration < time.Minute || v.TTL.Duration > 24*time.Hour) {
			errs = append(errs, errors.New("vault.ttl must be between 1m and 24h"))
		}
	}
	return errors.Join(errs...)
}

// VaultPolicyHCL renders the read-only ACL policy for an identity's secret paths.
func VaultPolicyHCL(id *leashv1alpha1.AgentIdentity) string {
	paths := append([]string(nil), id.Spec.Vault.SecretPaths...)
	sort.Strings(paths)
	var b strings.Builder
	fmt.Fprintf(&b, "# Managed by Leash AgentIdentity %s/%s. Do not edit.\n", id.Namespace, id.Name)
	prev := ""
	for _, p := range paths {
		if p == prev {
			continue
		}
		prev = p
		fmt.Fprintf(&b, "\npath %q {\n  capabilities = [\"read\"]\n}\n", p)
	}
	return b.String()
}

// Reconcile drives one AgentIdentity.
func (r *AgentIdentityReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	id := &leashv1alpha1.AgentIdentity{}
	if err := r.Get(ctx, req.NamespacedName, id); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !id.DeletionTimestamp.IsZero() {
		if !controllerutil.ContainsFinalizer(id, IdentityFinalizer) {
			return ctrl.Result{}, nil
		}
		if err := r.cleanupVault(ctx, id); err != nil {
			r.Recorder.Event(id, corev1.EventTypeWarning, ReasonVaultCleanupFailed, err.Error())
			return ctrl.Result{}, err
		}
		controllerutil.RemoveFinalizer(id, IdentityFinalizer)
		return ctrl.Result{}, r.Update(ctx, id)
	}

	original := id.Status.DeepCopy()

	if err := ValidateIdentity(id); err != nil {
		setIdentityReady(id, leashv1alpha1.PhaseError, metav1.ConditionFalse, ReasonInvalidIdentity, err.Error())
		r.Recorder.Event(id, corev1.EventTypeWarning, ReasonInvalidIdentity, err.Error())
		return ctrl.Result{}, r.updateIdentityStatus(ctx, id, original)
	}

	if id.Spec.Vault != nil && r.Vault != nil {
		if err := VaultPathsAllowed(id, r.VaultAllowedPaths); err != nil {
			// Take back anything granted before, for example before the allowlist existed.
			if controllerutil.ContainsFinalizer(id, IdentityFinalizer) {
				if cerr := r.cleanupVault(ctx, id); cerr != nil {
					r.Recorder.Event(id, corev1.EventTypeWarning, ReasonVaultCleanupFailed, cerr.Error())
					return ctrl.Result{}, cerr
				}
				// Deleting the policy also cuts off tokens already issued.
				id.Status.Vault = nil
			}
			setIdentityReady(id, leashv1alpha1.PhaseError, metav1.ConditionFalse, ReasonVaultPathsRefused, err.Error())
			r.Recorder.Event(id, corev1.EventTypeWarning, ReasonVaultPathsRefused, err.Error())
			return ctrl.Result{}, r.updateIdentityStatus(ctx, id, original)
		}
	}

	// Vault objects outlive a failed reconcile, so the finalizer goes on first.
	if id.Spec.Vault != nil && r.Vault != nil && !controllerutil.ContainsFinalizer(id, IdentityFinalizer) {
		controllerutil.AddFinalizer(id, IdentityFinalizer)
		if err := r.Update(ctx, id); err != nil {
			return ctrl.Result{}, err
		}
	}

	if err := r.ensureServiceAccount(ctx, id); err != nil {
		setIdentityReady(id, leashv1alpha1.PhaseError, metav1.ConditionFalse, ReasonServiceAccountError, err.Error())
		if serr := r.updateIdentityStatus(ctx, id, original); serr != nil {
			log.Error(serr, "updating status")
		}
		return ctrl.Result{}, err
	}
	id.Status.ServiceAccount = id.Spec.ServiceAccountName

	frozen, missingPolicy, err := r.policyFrozen(ctx, id)
	if err != nil {
		return ctrl.Result{}, err
	}
	r.setPolicyLinked(id, missingPolicy)

	switch {
	case id.Spec.Vault == nil:
		// Vault removed from the spec: tidy up what Leash created.
		if id.Status.Vault != nil && r.Vault != nil {
			if err := r.cleanupVault(ctx, id); err != nil {
				setIdentityReady(id, leashv1alpha1.PhaseError, metav1.ConditionFalse, ReasonVaultError, err.Error())
				if serr := r.updateIdentityStatus(ctx, id, original); serr != nil {
					log.Error(serr, "updating status")
				}
				return ctrl.Result{}, err
			}
			id.Status.Vault = nil
		}
		if controllerutil.ContainsFinalizer(id, IdentityFinalizer) && id.Status.Vault == nil {
			controllerutil.RemoveFinalizer(id, IdentityFinalizer)
			if err := r.Update(ctx, id); err != nil {
				return ctrl.Result{}, err
			}
		}

	case r.Vault == nil:
		setIdentityReady(id, leashv1alpha1.PhaseError, metav1.ConditionFalse, ReasonVaultNotConfigured,
			"spec.vault is set but Leash is running without Vault; start it with --vault-addr")
		return ctrl.Result{}, r.updateIdentityStatus(ctx, id, original)

	default:
		if err := r.syncVault(ctx, id, frozen); err != nil {
			setIdentityReady(id, leashv1alpha1.PhaseError, metav1.ConditionFalse, ReasonVaultError, err.Error())
			if serr := r.updateIdentityStatus(ctx, id, original); serr != nil {
				log.Error(serr, "updating status")
			}
			return ctrl.Result{}, err
		}
	}

	revokeErr := r.revokeLeases(ctx, id, frozen)

	wasFrozen := original.Phase == leashv1alpha1.PhaseFrozen
	switch {
	case frozen && revokeErr != nil:
		if !wasFrozen {
			now := metav1.Now()
			id.Status.FrozenAt = &now
		}
		setIdentityReady(id, leashv1alpha1.PhaseFrozen, metav1.ConditionFalse, ReasonRevokeFailed,
			"Frozen by the linked AgentPolicy"+vaultFreezeNote(id)+", but revoking leases failed (retrying): "+revokeErr.Error())
		if serr := r.updateIdentityStatus(ctx, id, original); serr != nil {
			log.Error(serr, "updating status")
		}
		return ctrl.Result{}, revokeErr
	case frozen:
		if !wasFrozen {
			now := metav1.Now()
			id.Status.FrozenAt = &now
			r.Recorder.Eventf(id, corev1.EventTypeWarning, ReasonFrozen,
				"AgentPolicy %s kill switch engaged: identity frozen%s", id.Spec.PolicyRef.Name, vaultFreezeNote(id))
		}
		setIdentityReady(id, leashv1alpha1.PhaseFrozen, metav1.ConditionTrue, ReasonFrozen,
			"Frozen by the linked AgentPolicy"+vaultFreezeNote(id))
	default:
		if wasFrozen {
			id.Status.FrozenAt = nil
			r.Recorder.Event(id, corev1.EventTypeNormal, ReasonUnfrozen, "Kill switch released: Vault entity re-enabled")
		}
		if missingPolicy != "" {
			setIdentityReady(id, leashv1alpha1.PhaseActive, metav1.ConditionFalse, ReasonPolicyNotFound,
				fmt.Sprintf("AgentPolicy %q not found, so the kill switch cannot reach this identity", missingPolicy))
		} else {
			setIdentityReady(id, leashv1alpha1.PhaseActive, metav1.ConditionTrue, ReasonActive, "Identity active")
		}
	}

	r.checkIdentityPods(ctx, id, original)
	return ctrl.Result{RequeueAfter: overlapRecheck}, r.updateIdentityStatus(ctx, id, original)
}

// revokeLeases revokes the spec.vault.revokeOnFreeze leases once per freeze,
// and forgets that it did on unfreeze.
func (r *AgentIdentityReconciler) revokeLeases(ctx context.Context, id *leashv1alpha1.AgentIdentity, frozen bool) error {
	if !frozen {
		id.Status.LeasesRevokedAt = nil
		return nil
	}
	if id.Spec.Vault == nil || r.Vault == nil || len(id.Spec.Vault.RevokeOnFreeze) == 0 || id.Status.LeasesRevokedAt != nil {
		return nil
	}
	for _, prefix := range id.Spec.Vault.RevokeOnFreeze {
		if err := r.Vault.RevokePrefix(ctx, prefix); err != nil {
			r.Recorder.Eventf(id, corev1.EventTypeWarning, ReasonRevokeFailed, "Revoking leases under %s: %v", prefix, err)
			return fmt.Errorf("revoking leases under %s: %w", prefix, err)
		}
	}
	now := metav1.Now()
	id.Status.LeasesRevokedAt = &now
	r.Recorder.Eventf(id, corev1.EventTypeWarning, ReasonLeasesRevoked, "Revoked Vault leases under %s",
		strings.Join(id.Spec.Vault.RevokeOnFreeze, ", "))
	if r.Audit != nil {
		r.Audit.Record(audit.Event{Source: "operator", Action: audit.ActionRevokeLeases, Namespace: id.Namespace,
			Policy: id.Spec.PolicyRef.Name, Reason: "revoked Vault leases under " + strings.Join(id.Spec.Vault.RevokeOnFreeze, ", ")})
	}
	return nil
}

// LeasePrefixAllowed reports whether prefix is one of secretPaths or under one,
// so an identity can only revoke leases on paths its agents may read.
func LeasePrefixAllowed(secretPaths []string, prefix string) bool {
	for _, p := range secretPaths {
		switch {
		case prefix == p, strings.HasPrefix(prefix, p+"/"):
			return true
		case strings.HasSuffix(p, "*") && !strings.Contains(p, "+") && strings.HasPrefix(prefix, strings.TrimSuffix(p, "*")):
			return true
		}
	}
	return false
}

func (r *AgentIdentityReconciler) ensureServiceAccount(ctx context.Context, id *leashv1alpha1.AgentIdentity) error {
	sa := &corev1.ServiceAccount{}
	key := types.NamespacedName{Namespace: id.Namespace, Name: id.Spec.ServiceAccountName}
	err := r.Get(ctx, key, sa)
	if err == nil || !apierrors.IsNotFound(err) {
		// An existing ServiceAccount is used as-is and never taken over.
		return err
	}
	sa = &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
		Name:      key.Name,
		Namespace: key.Namespace,
		Labels:    map[string]string{ManagedByLabel: ManagedByValue, IdentityLabel: id.Name},
	}}
	if err := controllerutil.SetControllerReference(id, sa, r.Scheme); err != nil {
		return err
	}
	if err := r.Create(ctx, sa); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("creating ServiceAccount %s: %w", key.Name, err)
	}
	r.Recorder.Eventf(id, corev1.EventTypeNormal, ReasonServiceAccountMade, "Created ServiceAccount %s", key.Name)
	return nil
}

// policyFrozen reports whether the linked AgentPolicy has its kill switch engaged.
// missing is the policy name when the reference points nowhere.
func (r *AgentIdentityReconciler) policyFrozen(ctx context.Context, id *leashv1alpha1.AgentIdentity) (frozen bool, missing string, err error) {
	if id.Spec.PolicyRef == nil {
		return false, "", nil
	}
	p := &leashv1alpha1.AgentPolicy{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: id.Namespace, Name: id.Spec.PolicyRef.Name}, p); err != nil {
		if apierrors.IsNotFound(err) {
			return false, id.Spec.PolicyRef.Name, nil
		}
		return false, "", err
	}
	return p.Spec.Frozen, "", nil
}

func (r *AgentIdentityReconciler) syncVault(ctx context.Context, id *leashv1alpha1.AgentIdentity, frozen bool) error {
	spec := id.Spec.Vault
	name := VaultObjectName(id)
	method := VaultAuthMethod(id)
	mount := spec.AuthMount
	if mount == "" {
		mount = method
	}
	ttl := defaultVaultTTL
	if spec.TTL != nil {
		ttl = spec.TTL.Duration
	}
	alias := VaultEntityAlias(id)

	// The mount or ServiceAccount changed: remove the old role and entity first.
	if prev := id.Status.Vault; prev != nil && (prev.AuthMount != mount || prev.EntityAlias != alias || prevMethod(prev) != method) {
		if err := r.cleanupVault(ctx, id); err != nil {
			return err
		}
		id.Status.Vault = nil
	}

	if err := r.Vault.PutPolicy(ctx, name, VaultPolicyHCL(id)); err != nil {
		return err
	}
	var err error
	if method == AuthMethodJWT {
		audience := spec.Audience
		if audience == "" {
			audience = defaultJWTAudience
		}
		err = r.Vault.PutJWTRole(ctx, mount, name, vault.JWTRole{
			Subject:  serviceAccountSubject(id),
			Audience: audience,
			Policies: []string{name},
			TTL:      ttl,
		})
	} else {
		err = r.Vault.PutKubernetesRole(ctx, mount, name, vault.KubernetesRole{
			ServiceAccountNames: []string{id.Spec.ServiceAccountName},
			Namespaces:          []string{id.Namespace},
			Policies:            []string{name},
			TTL:                 ttl,
		})
	}
	if err != nil {
		return err
	}
	entity, err := r.Vault.EnsureEntity(ctx, name, mount, alias, map[string]string{
		"leash_namespace": id.Namespace,
		"leash_identity":  id.Name,
	})
	if err != nil {
		return err
	}
	if err := r.Vault.SetEntityDisabled(ctx, entity.ID, frozen); err != nil {
		return err
	}

	id.Status.Vault = &leashv1alpha1.VaultStatus{
		AuthMethod:    method,
		AuthMount:     mount,
		Role:          name,
		Policy:        name,
		EntityID:      entity.ID,
		EntityAlias:   alias,
		EntityManaged: entity.Created,
	}
	return nil
}

// cleanupVault removes what Leash created in Vault, as recorded in status.
func (r *AgentIdentityReconciler) cleanupVault(ctx context.Context, id *leashv1alpha1.AgentIdentity) error {
	v := id.Status.Vault
	if v == nil || r.Vault == nil {
		return nil
	}
	if err := r.Vault.DeleteAuthRole(ctx, v.AuthMount, v.Role); err != nil {
		return err
	}
	if err := r.Vault.DeletePolicy(ctx, v.Policy); err != nil {
		return err
	}
	if v.EntityID != "" {
		if v.EntityManaged {
			return r.Vault.DeleteEntity(ctx, v.EntityID)
		}
		// Not ours: don't leave it disabled.
		return r.Vault.SetEntityDisabled(ctx, v.EntityID, false)
	}
	return nil
}

func vaultFreezeNote(id *leashv1alpha1.AgentIdentity) string {
	if id.Status.Vault != nil {
		return "; Vault entity disabled, agent tokens are rejected"
	}
	return ""
}

func setIdentityReady(id *leashv1alpha1.AgentIdentity, phase string, status metav1.ConditionStatus, reason, message string) {
	id.Status.Phase = phase
	id.Status.ObservedGeneration = id.Generation
	meta.SetStatusCondition(&id.Status.Conditions, metav1.Condition{
		Type:               leashv1alpha1.ConditionReady,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: id.Generation,
	})
}

func (r *AgentIdentityReconciler) updateIdentityStatus(ctx context.Context, id *leashv1alpha1.AgentIdentity, original *leashv1alpha1.AgentIdentityStatus) error {
	if equality.Semantic.DeepEqual(*original, id.Status) {
		return nil
	}
	base := id.DeepCopy()
	base.Status = *original
	return r.Status().Patch(ctx, id, client.MergeFrom(base), client.FieldOwner(FieldOwner))
}

// IndexIdentityByPolicyRef is the field indexer for PolicyRefIndex.
func IndexIdentityByPolicyRef(obj client.Object) []string {
	id, ok := obj.(*leashv1alpha1.AgentIdentity)
	if !ok || id.Spec.PolicyRef == nil {
		return nil
	}
	return []string{id.Spec.PolicyRef.Name}
}

// identitiesForPolicy maps an AgentPolicy event to the identities linked to it.
func (r *AgentIdentityReconciler) identitiesForPolicy(ctx context.Context, obj client.Object) []reconcile.Request {
	var list leashv1alpha1.AgentIdentityList
	if err := r.List(ctx, &list, client.InNamespace(obj.GetNamespace()), client.MatchingFields{PolicyRefIndex: obj.GetName()}); err != nil {
		logf.FromContext(ctx).Error(err, "listing identities for AgentPolicy", "policy", obj.GetName())
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for _, id := range list.Items {
		reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: id.Namespace, Name: id.Name}})
	}
	return reqs
}

// SetupWithManager registers the controller and the policyRef index.
func (r *AgentIdentityReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(ctx, &leashv1alpha1.AgentIdentity{}, PolicyRefIndex, IndexIdentityByPolicyRef); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&leashv1alpha1.AgentIdentity{}).
		Owns(&corev1.ServiceAccount{}).
		Watches(&leashv1alpha1.AgentPolicy{},
			handler.EnqueueRequestsFromMapFunc(r.identitiesForPolicy),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Named("agentidentity").
		Complete(r)
}

func hasDotSegment(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

// prevMethod is the auth method recorded in status; identities from before
// authMethod existed used Kubernetes auth.
func prevMethod(v *leashv1alpha1.VaultStatus) string {
	if v.AuthMethod == "" {
		return AuthMethodKubernetes
	}
	return v.AuthMethod
}

// setPolicyLinked reports whether the identity is tied to an AgentPolicy, with
// a warning event when it stops being so.
func (r *AgentIdentityReconciler) setPolicyLinked(id *leashv1alpha1.AgentIdentity, missingPolicy string) {
	c := metav1.Condition{Type: leashv1alpha1.ConditionPolicyLinked, ObservedGeneration: id.Generation}
	switch {
	case id.Spec.PolicyRef == nil:
		c.Status, c.Reason = metav1.ConditionFalse, ReasonNoPolicyRef
		c.Message = "spec.policyRef is not set: freezing an AgentPolicy won't reach this identity, " +
			"and its pods aren't checked for guardrails"
	case missingPolicy != "":
		c.Status, c.Reason = metav1.ConditionFalse, ReasonPolicyNotFound
		c.Message = fmt.Sprintf("AgentPolicy %q does not exist", missingPolicy)
	default:
		c.Status, c.Reason = metav1.ConditionTrue, ReasonLinked
		c.Message = fmt.Sprintf("linked to AgentPolicy %q", id.Spec.PolicyRef.Name)
	}
	prev := meta.FindStatusCondition(id.Status.Conditions, c.Type)
	if c.Status == metav1.ConditionFalse && (prev == nil || prev.Status != metav1.ConditionFalse || prev.Reason != c.Reason) {
		r.Recorder.Event(id, corev1.EventTypeWarning, c.Reason, c.Message)
	}
	meta.SetStatusCondition(&id.Status.Conditions, c)
}
