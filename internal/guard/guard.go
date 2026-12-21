/*
 * +-------------------------------------------------------------------+
 * | Copyright (c) 2026 IBM Corp.                                      |
 * | SPDX-License-Identifier: Apache-2.0                               |
 * +-------------------------------------------------------------------+
 */

// Package guard restricts who can write the cluster-scoped custom resources of the operator
// (SpyreClusterPolicy and SpyreNodeState) with a ValidatingAdmissionPolicy.
//
// Why: OLMv0 generates admin/edit/view ClusterRoles for every owned CRD of the CSV and aggregates
// them into the built-in admin and edit roles (CVE-2026-133354, RHSB-2026-022). Any subject that
// ends up with these built-in roles on the cluster scope can then rewrite the SpyreClusterPolicy,
// whose content (images, args, env) the operator turns into privileged workloads.
// The policy denies every write, except from
//   - the service accounts of the operator components that legitimately write these resources,
//   - system:masters, and
//   - subjects that are authorized for the "manage" verb on the spyrepolicyadmins pseudo resource
//     (cluster-admin, or the spyre-policy-manager ClusterRole that the operator ships).
//
// The pseudo resource is on purpose not an owned CRD: the roles OLM generates only name the owned
// resources, so they never grant access to it, even when their verb is "*".
package guard

import (
	"context"
	"fmt"
	"strings"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	// PolicyName is the name of the ValidatingAdmissionPolicy
	PolicyName = "spyre-operator-cr-guard"
	// BindingName is the name of the ValidatingAdmissionPolicyBinding
	BindingName = "spyre-operator-cr-guard-binding"

	// APIGroup is the API group of the guarded resources
	APIGroup = "spyre.ibm.com"
	// AdminResource is the pseudo resource that the authorizer is asked about.
	// It does not exist as a CRD, and it must never be listed in the CSV.
	AdminResource = "spyrepolicyadmins"
	// AdminVerb is the verb on AdminResource that allows writing the guarded resources.
	AdminVerb = "manage"

	// OperatorServiceAccount is the service account of the operator
	OperatorServiceAccount = "spyre-operator"
	// DevicePluginServiceAccount is the service account of the device plugin, which lives in the operator namespace
	DevicePluginServiceAccount = "spyre-device-plugin"
	// SchedulerNamespace is the namespace of the OpenShift Secondary Scheduler Operator
	SchedulerNamespace = "openshift-secondary-scheduler-operator"
	// SchedulerServiceAccount is the service account of the secondary scheduler
	SchedulerServiceAccount = "secondary-scheduler"

	// ManagedByLabel marks the objects that this package manages
	ManagedByLabel = "app.kubernetes.io/managed-by"
	// ManagedByValue is the value of ManagedByLabel
	ManagedByValue = "spyre-operator"

	// DefaultResyncPeriod is how often the policy is re-applied, to restore it if it was changed or deleted
	DefaultResyncPeriod = 5 * time.Minute
	retryPeriod         = 30 * time.Second
)

// Config holds the identity of the subjects that are allowed to write the guarded resources.
type Config struct {
	// OperatorNamespace is the namespace in which the operator, and so the device plugin, runs
	OperatorNamespace string
	// SchedulerNamespace is the namespace of the secondary scheduler. Defaults to SchedulerNamespace
	SchedulerNamespace string
	// ResyncPeriod defaults to DefaultResyncPeriod
	ResyncPeriod time.Duration
}

func (c Config) schedulerNamespace() string {
	if c.SchedulerNamespace == "" {
		return SchedulerNamespace
	}
	return c.SchedulerNamespace
}

// Validate checks that the namespaces can be embedded in the policy.
func (c Config) Validate() error {
	for _, ns := range []string{c.OperatorNamespace, c.schedulerNamespace()} {
		// the namespaces are embedded in a CEL string literal, so only accept what a namespace can be
		if errs := validation.IsDNS1123Label(ns); len(errs) > 0 {
			return fmt.Errorf("invalid namespace %q: %s", ns, strings.Join(errs, "; "))
		}
	}
	return nil
}

func serviceAccountUser(namespace, name string) string {
	return fmt.Sprintf("system:serviceaccount:%s:%s", namespace, name)
}

// Expression returns the CEL expression of the validation of the policy.
// The authorizer is evaluated last because it is the only expensive term.
func (c Config) Expression() string {
	return strings.Join([]string{
		fmt.Sprintf("variables.user == %q", serviceAccountUser(c.OperatorNamespace, OperatorServiceAccount)),
		"'system:masters' in request.userInfo.groups",
		// the device plugin updates the spec and the status of the node state of its own node
		fmt.Sprintf("(request.resource.resource == 'spyrenodestates' && request.operation == 'UPDATE' && variables.user == %q)",
			serviceAccountUser(c.OperatorNamespace, DevicePluginServiceAccount)),
		// the scheduler only updates the status of the node states to account the reserved devices
		fmt.Sprintf("(request.resource.resource == 'spyrenodestates' && has(request.subResource) && request.subResource == 'status' && "+
			"request.operation == 'UPDATE' && variables.user == %q)",
			serviceAccountUser(c.schedulerNamespace(), SchedulerServiceAccount)),
		fmt.Sprintf("authorizer.group(%q).resource(%q).check(%q).allowed()", APIGroup, AdminResource, AdminVerb),
	}, " ||\n")
}

// Policy returns the ValidatingAdmissionPolicy
func (c Config) Policy() (*admissionv1.ValidatingAdmissionPolicy, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &admissionv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: PolicyName, Labels: labels()},
		Spec: admissionv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: ptrTo(admissionv1.Fail),
			MatchConstraints: &admissionv1.MatchResources{
				ResourceRules: []admissionv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionv1.RuleWithOperations{
						Operations: []admissionv1.OperationType{admissionv1.Create, admissionv1.Update, admissionv1.Delete},
						Rule: admissionv1.Rule{
							APIGroups:   []string{APIGroup},
							APIVersions: []string{"*"},
							Resources: []string{
								"spyreclusterpolicies", "spyreclusterpolicies/*",
								"spyrenodestates", "spyrenodestates/*",
							},
							Scope: ptrTo(admissionv1.ClusterScope),
						},
					},
				}},
			},
			Variables: []admissionv1.Variable{{Name: "user", Expression: "request.userInfo.username"}},
			Validations: []admissionv1.Validation{{
				Expression: c.Expression(),
				Reason:     ptrTo(metav1.StatusReasonForbidden),
				MessageExpression: "'Writing ' + request.resource.resource + ' is restricted to the Spyre operator components " +
					"and to the subjects authorized for the \"" + AdminVerb + "\" verb on " + APIGroup + "/" + AdminResource +
					" (CVE-2026-133354). user: ' + request.userInfo.username",
			}},
		},
	}, nil
}

// Binding returns the ValidatingAdmissionPolicyBinding that enforces the policy cluster-wide
func Binding() *admissionv1.ValidatingAdmissionPolicyBinding {
	return &admissionv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: BindingName, Labels: labels()},
		Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        PolicyName,
			ValidationActions: []admissionv1.ValidationAction{admissionv1.Deny, admissionv1.Audit},
		},
	}
}

func ptrTo[T any](v T) *T { return &v }

func labels() map[string]string {
	return map[string]string{ManagedByLabel: ManagedByValue}
}

// Ensure creates or updates the policy and the binding. The policy goes first, so that the binding never refers to a missing one.
func Ensure(ctx context.Context, c client.Client, cfg Config) error {
	policy, err := cfg.Policy()
	if err != nil {
		return err
	}
	desiredPolicy := policy.DeepCopy()
	if _, err := controllerutil.CreateOrUpdate(ctx, c, policy, func() error {
		policy.Labels = desiredPolicy.Labels
		policy.Spec = desiredPolicy.Spec
		return nil
	}); err != nil {
		return fmt.Errorf("failed to apply ValidatingAdmissionPolicy %s: %w", PolicyName, err)
	}
	binding := Binding()
	desiredBinding := binding.DeepCopy()
	if _, err := controllerutil.CreateOrUpdate(ctx, c, binding, func() error {
		binding.Labels = desiredBinding.Labels
		binding.Spec = desiredBinding.Spec
		return nil
	}); err != nil {
		return fmt.Errorf("failed to apply ValidatingAdmissionPolicyBinding %s: %w", BindingName, err)
	}
	return nil
}

// IsAPIUnavailable tells whether the cluster does not serve ValidatingAdmissionPolicy v1 (Kubernetes < 1.30)
func IsAPIUnavailable(err error) bool {
	return meta.IsNoMatchError(err) || apierrors.IsNotFound(err)
}

// Runner applies the guard at start, and keeps applying it periodically.
// It implements manager.Runnable and manager.LeaderElectionRunnable.
type Runner struct {
	Client client.Client
	Config Config
}

// NeedLeaderElection returns false: the apply is idempotent, and the guard must not wait for the leadership.
func (r *Runner) NeedLeaderElection() bool { return false }

// Start blocks until ctx is done. It never returns an error for an API failure, so that a cluster without
// the policy API, or a transient failure, does not take the whole operator down.
func (r *Runner) Start(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("guard")
	if err := r.Config.Validate(); err != nil {
		return err
	}
	resync := r.Config.ResyncPeriod
	if resync <= 0 {
		resync = DefaultResyncPeriod
	}
	next := time.Duration(0)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(next):
		}
		err := Ensure(ctx, r.Client, r.Config)
		select {
		case <-ctx.Done():
			// shutting down: the failure, if any, is the cancellation
			return nil
		default:
		}
		switch {
		case err == nil:
			logger.V(1).Info("applied the write guard of SpyreClusterPolicy and SpyreNodeState", "policy", PolicyName)
			next = resync
		case IsAPIUnavailable(err):
			logger.Error(err, "ValidatingAdmissionPolicy v1 is not available, so writes to SpyreClusterPolicy and "+
				"SpyreNodeState are NOT restricted (CVE-2026-133354). Kubernetes 1.30 or later is required")
			next = resync
		default:
			logger.Error(err, "failed to apply the write guard of SpyreClusterPolicy and SpyreNodeState, retrying")
			next = retryPeriod
		}
	}
}
