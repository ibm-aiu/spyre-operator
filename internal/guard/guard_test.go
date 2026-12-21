/*
 * +-------------------------------------------------------------------+
 * | Copyright (c) 2026 IBM Corp.                                      |
 * | SPDX-License-Identifier: Apache-2.0                               |
 * +-------------------------------------------------------------------+
 */

package guard_test

import (
	"context"
	"os"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	spyrev1alpha1 "github.com/ibm-aiu/spyre-operator/api/v1alpha1"
	"github.com/ibm-aiu/spyre-operator/internal/guard"
)

const (
	opNs  = "spyre-operator"
	sched = "openshift-secondary-scheduler-operator"

	tenantUser   = "tenant"
	operatorUser = "system:serviceaccount:" + opNs + ":spyre-operator"
	pluginUser   = "system:serviceaccount:" + opNs + ":spyre-device-plugin"
	schedUser    = "system:serviceaccount:" + sched + ":secondary-scheduler"
	draUser      = "system:serviceaccount:" + opNs + ":dra-driver-spyre"
	// the same name in another namespace must not be mistaken for the allowed service account
	fakeSchedUser = "system:serviceaccount:" + opNs + ":secondary-scheduler"
	managerUser   = "policy-manager"

	policyName = "spyreclusterpolicy"
)

var _ = Describe("Config", func() {
	It("rejects a namespace that could break out of the CEL string literal", func() {
		for _, ns := range []string{"", `x"||true||"`, "a b", "UPPER", "a'b"} {
			_, err := guard.Config{OperatorNamespace: ns}.Policy()
			Expect(err).To(HaveOccurred(), ns)
		}
		_, err := guard.Config{OperatorNamespace: opNs, SchedulerNamespace: `x"||true||"`}.Policy()
		Expect(err).To(HaveOccurred())
	})

	It("builds the policy and the binding that enforce the policy cluster-wide", func() {
		p, err := guard.Config{OperatorNamespace: opNs}.Policy()
		Expect(err).NotTo(HaveOccurred())
		Expect(p.Name).To(Equal(guard.PolicyName))
		Expect(*p.Spec.FailurePolicy).To(BeEquivalentTo("Fail"))
		expr := p.Spec.Validations[0].Expression
		for _, user := range []string{operatorUser, pluginUser, schedUser} {
			Expect(expr).To(ContainSubstring(user))
		}
		// dra-driver-spyre and the other components never write these resources
		Expect(expr).NotTo(ContainSubstring("dra-driver-spyre"))
		b := guard.Binding()
		Expect(b.Spec.PolicyName).To(Equal(guard.PolicyName))
		Expect(b.Spec.MatchResources).To(BeNil(), "the binding must not narrow the policy by namespace or labels")
	})
})

// These specs run against a real kube-apiserver (envtest), because the CEL of the policy uses the
// authorizer of the apiserver, which cannot be evaluated without it. Run through `make test`.
var _ = Describe("write guard of SpyreClusterPolicy and SpyreNodeState", Ordered, func() {
	var (
		ctx     = context.Background()
		testEnv *envtest.Environment
		admin   client.Client
		as      = map[string]client.Client{}
	)

	asUser := func(cfg *rest.Config, user string) client.Client {
		c := rest.CopyConfig(cfg)
		c.Impersonate = rest.ImpersonationConfig{UserName: user}
		cl, err := client.New(c, client.Options{Scheme: admin.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		return cl
	}

	policy := func() *spyrev1alpha1.SpyreClusterPolicy {
		return &spyrev1alpha1.SpyreClusterPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: policyName},
			Spec: spyrev1alpha1.SpyreClusterPolicySpec{
				DevicePlugin: spyrev1alpha1.DevicePluginSpec{Mode: spyrev1alpha1.DevicePluginModeClassic},
			},
		}
	}
	nodeState := func(name string) *spyrev1alpha1.SpyreNodeState {
		return &spyrev1alpha1.SpyreNodeState{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       spyrev1alpha1.SpyreNodeStateSpec{NodeName: name},
		}
	}

	BeforeAll(func() {
		testEnv = &envtest.Environment{
			CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
			ErrorIfCRDPathMissing: true,
		}
		cfg, err := testEnv.Start()
		Expect(err).NotTo(HaveOccurred())
		scheme := runtime.NewScheme()
		utilruntime.Must(clientgoscheme.AddToScheme(scheme))
		utilruntime.Must(spyrev1alpha1.AddToScheme(scheme))
		admin, err = client.New(cfg, client.Options{Scheme: scheme})
		Expect(err).NotTo(HaveOccurred())

		// What OLMv0 generates for the owned CRDs and aggregates into admin: every verb on the owned resources.
		// It does not name the spyrepolicyadmins pseudo resource.
		Expect(admin.Create(ctx, &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: "olm-generated-admin"},
			Rules: []rbacv1.PolicyRule{{
				APIGroups: []string{guard.APIGroup},
				Resources: []string{"spyreclusterpolicies", "spyreclusterpolicies/status", "spyrenodestates", "spyrenodestates/status"},
				Verbs:     []string{"*"},
			}},
		})).To(Succeed())
		// the ClusterRole that the operator ships
		raw, err := os.ReadFile(filepath.Join("..", "..", "config", "rbac", "policy_manager_clusterrole.yaml"))
		Expect(err).NotTo(HaveOccurred())
		shipped := &rbacv1.ClusterRole{}
		Expect(yaml.UnmarshalStrict(raw, shipped)).To(Succeed())
		Expect(admin.Create(ctx, shipped)).To(Succeed())

		bind := func(user, role string) {
			Expect(admin.Create(ctx, &rbacv1.ClusterRoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: "bind-" + user},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
				Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "User", Name: user}},
			})).To(Succeed())
		}
		for _, u := range []string{tenantUser, operatorUser, pluginUser, schedUser, draUser, fakeSchedUser} {
			bind(u, "olm-generated-admin")
		}
		bind(managerUser, shipped.Name)
		for _, u := range []string{tenantUser, operatorUser, pluginUser, schedUser, draUser, fakeSchedUser, managerUser} {
			as[u] = asUser(cfg, u)
		}

		Expect(guard.Ensure(ctx, admin, guard.Config{OperatorNamespace: opNs})).To(Succeed())
		// the policy is enforced once the apiserver observed it: probe with a tenant until it is denied
		Eventually(func() bool {
			err := as[tenantUser].Create(ctx, nodeState("probe"))
			if err == nil {
				_ = admin.Delete(ctx, nodeState("probe"))
			}
			return apierrors.IsForbidden(err)
		}, 30*time.Second, 250*time.Millisecond).Should(BeTrue())
	})

	AfterAll(func() {
		Expect(testEnv.Stop()).To(Succeed())
	})

	It("is idempotent, and restores the policy that was changed", func() {
		p, err := guard.Config{OperatorNamespace: opNs}.Policy()
		Expect(err).NotTo(HaveOccurred())
		got := p.DeepCopy()
		Expect(admin.Get(ctx, client.ObjectKeyFromObject(p), got)).To(Succeed())
		got.Spec.Validations[0].Expression = "true"
		Expect(admin.Update(ctx, got)).To(Succeed())
		Expect(guard.Ensure(ctx, admin, guard.Config{OperatorNamespace: opNs})).To(Succeed())
		Expect(admin.Get(ctx, client.ObjectKeyFromObject(p), got)).To(Succeed())
		Expect(got.Spec.Validations[0].Expression).To(Equal(p.Spec.Validations[0].Expression))
		// let the apiserver observe the restored policy before the following specs
		Eventually(func() bool {
			err := as[tenantUser].Create(ctx, nodeState("probe"))
			if err == nil {
				_ = admin.Delete(ctx, nodeState("probe"))
			}
			return apierrors.IsForbidden(err)
		}, 30*time.Second, 250*time.Millisecond).Should(BeTrue())
	})

	Describe("SpyreClusterPolicy", func() {
		It("denies the subjects that the OLM generated roles reach, even though RBAC allows them", func() {
			for _, u := range []string{tenantUser, pluginUser, schedUser, draUser, fakeSchedUser} {
				err := as[u].Create(ctx, policy())
				Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%s: %v", u, err)
				Expect(err.Error()).To(ContainSubstring(guard.PolicyName), u)
				// denied by the expression, not by an evaluation error of it
				Expect(err.Error()).NotTo(ContainSubstring("resulted in error"), u)
				Expect(err.Error()).To(ContainSubstring("CVE-2026-133354"), u)
			}
		})

		It("allows the operator, the policy managers and the cluster-admin to write it", func() {
			Expect(as[operatorUser].Create(ctx, policy())).To(Succeed())

			got := &spyrev1alpha1.SpyreClusterPolicy{}
			Expect(admin.Get(ctx, client.ObjectKey{Name: policyName}, got)).To(Succeed())
			got.Status.Message = "written by the operator"
			Expect(as[operatorUser].Status().Update(ctx, got)).To(Succeed())

			Expect(as[managerUser].Get(ctx, client.ObjectKeyFromObject(got), got)).To(Succeed())
			got.Spec.LogLevel = new(string)
			*got.Spec.LogLevel = "debug"
			Expect(as[managerUser].Update(ctx, got)).To(Succeed())

			Expect(admin.Get(ctx, client.ObjectKeyFromObject(got), got)).To(Succeed())
			*got.Spec.LogLevel = "info"
			Expect(admin.Update(ctx, got)).To(Succeed())
		})

		It("denies the update, the status update and the deletion by the other subjects", func() {
			for _, u := range []string{tenantUser, pluginUser, schedUser, draUser, fakeSchedUser} {
				got := &spyrev1alpha1.SpyreClusterPolicy{}
				Expect(as[u].Get(ctx, client.ObjectKey{Name: policyName}, got)).To(Succeed())

				Expect(apierrors.IsForbidden(as[u].Update(ctx, got))).To(BeTrue(), u)
				Expect(apierrors.IsForbidden(as[u].Status().Update(ctx, got))).To(BeTrue(), u)
				Expect(apierrors.IsForbidden(as[u].Delete(ctx, got))).To(BeTrue(), u)
				// a merge patch of the image is how a tenant would plant the workload
				patch := client.RawPatch(client.Merge.Type(), []byte(`{"spec":{"cardManagement":{"image":"evil"}}}`))
				Expect(apierrors.IsForbidden(as[u].Patch(ctx, got, patch))).To(BeTrue(), u)
			}
			got := &spyrev1alpha1.SpyreClusterPolicy{}
			Expect(admin.Get(ctx, client.ObjectKey{Name: policyName}, got)).To(Succeed())
			Expect(got.Spec.CardManagement.Image).To(BeEmpty())
		})
	})

	Describe("SpyreNodeState", func() {
		BeforeAll(func() {
			Expect(as[operatorUser].Create(ctx, nodeState("node-a"))).To(Succeed())
		})

		It("denies creating and deleting it by anyone but the operator", func() {
			for _, u := range []string{tenantUser, pluginUser, schedUser, draUser, fakeSchedUser} {
				Expect(apierrors.IsForbidden(as[u].Create(ctx, nodeState("node-"+u[len(u)-3:])))).To(BeTrue(), u)
				Expect(apierrors.IsForbidden(as[u].Delete(ctx, nodeState("node-a")))).To(BeTrue(), u)
			}
		})

		It("allows the device plugin to update the spec and the status", func() {
			got := &spyrev1alpha1.SpyreNodeState{}
			Expect(as[pluginUser].Get(ctx, client.ObjectKey{Name: "node-a"}, got)).To(Succeed())
			got.Spec.Pcitopo = "topology"
			Expect(as[pluginUser].Update(ctx, got)).To(Succeed())
			got.Status.UnhealthyDevices = []spyrev1alpha1.UnhealthyDevice{{ID: "0000:00:00.0", State: "unhealthy"}}
			Expect(as[pluginUser].Status().Update(ctx, got)).To(Succeed())
		})

		It("allows the secondary scheduler to update the status only", func() {
			got := &spyrev1alpha1.SpyreNodeState{}
			Expect(as[schedUser].Get(ctx, client.ObjectKey{Name: "node-a"}, got)).To(Succeed())
			got.Status.UnhealthyDevices = nil
			Expect(as[schedUser].Status().Update(ctx, got)).To(Succeed())

			got.Spec.Pcitopo = "tampered"
			err := as[schedUser].Update(ctx, got)
			Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%v", err)
			Expect(err.Error()).NotTo(ContainSubstring("resulted in error"))
			Expect(err.Error()).To(ContainSubstring("CVE-2026-133354"))
		})

		It("denies the other subjects, including a look-alike of the scheduler service account", func() {
			for _, u := range []string{tenantUser, draUser, fakeSchedUser} {
				got := &spyrev1alpha1.SpyreNodeState{}
				Expect(as[u].Get(ctx, client.ObjectKey{Name: "node-a"}, got)).To(Succeed())
				Expect(apierrors.IsForbidden(as[u].Update(ctx, got))).To(BeTrue(), u)
				Expect(apierrors.IsForbidden(as[u].Status().Update(ctx, got))).To(BeTrue(), u)
			}
		})

		It("allows the operator and the policy managers", func() {
			got := &spyrev1alpha1.SpyreNodeState{}
			Expect(as[operatorUser].Get(ctx, client.ObjectKey{Name: "node-a"}, got)).To(Succeed())
			got.Spec.Pcitopo = "by-operator"
			Expect(as[operatorUser].Update(ctx, got)).To(Succeed())
			Expect(as[managerUser].Update(ctx, got)).To(Succeed())
			Expect(as[operatorUser].Delete(ctx, got)).To(Succeed())
		})
	})
})

var _ = Describe("Runner", Ordered, func() {
	var (
		env   *envtest.Environment
		admin client.Client
	)

	BeforeAll(func() {
		env, _, admin = startEnv()
	})

	AfterAll(func() {
		Expect(env.Stop()).To(Succeed())
	})

	It("does not wait for the leadership", func() {
		Expect((&guard.Runner{}).NeedLeaderElection()).To(BeFalse())
	})

	It("refuses an invalid namespace instead of applying a policy", func() {
		r := &guard.Runner{Client: admin, Config: guard.Config{OperatorNamespace: `a"||true||"`}}
		Expect(r.Start(context.Background())).NotTo(Succeed())
		err := admin.Get(context.Background(), client.ObjectKey{Name: guard.PolicyName}, &admissionv1.ValidatingAdmissionPolicy{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "%v", err)
	})

	It("applies the guard, restores it when it is removed, and stops without an error when cancelled", func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r := &guard.Runner{Client: admin, Config: guard.Config{OperatorNamespace: opNs, ResyncPeriod: 200 * time.Millisecond}}
		done := make(chan error, 1)
		go func() { done <- r.Start(ctx) }()

		binding := func() error {
			return admin.Get(ctx, client.ObjectKey{Name: guard.BindingName}, &admissionv1.ValidatingAdmissionPolicyBinding{})
		}
		Eventually(binding, 10*time.Second, 50*time.Millisecond).Should(Succeed())

		// someone with enough rights lifts the guard: the operator puts it back
		Expect(admin.Delete(ctx, &admissionv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: guard.BindingName}})).To(Succeed())
		Eventually(binding, 10*time.Second, 50*time.Millisecond).Should(Succeed())

		cancel()
		Eventually(done, 10*time.Second).Should(Receive(BeNil()))
	})
})
