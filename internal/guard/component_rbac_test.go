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
	"slices"
	"sort"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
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

// The ClusterRoles that the operator deploys for the device plugin and for the scheduler, and the allow list of
// the write guard, must agree: a ClusterRole that is narrower than what the component calls breaks it, and
// a wider one is an attack surface that the guard is not meant to be the only protection of.
var (
	devicePluginRolePath = filepath.Join("..", "..", "assets", "state-core-components", "spyre-device-plugin", "0210_clusterrole.yaml")
	schedulerRolePath    = filepath.Join("..", "..", "assets", "state-plugin-components", "secondary-scheduler", "0100_clusterrole.yaml")
)

func loadClusterRole(path string) *rbacv1.ClusterRole {
	GinkgoHelper()
	raw, err := os.ReadFile(path)
	Expect(err).NotTo(HaveOccurred())
	role := &rbacv1.ClusterRole{}
	Expect(yaml.UnmarshalStrict(raw, role)).To(Succeed(), path)
	return role
}

// verbsOn returns the verbs that the role grants on the resource of the Spyre API group, sorted.
func verbsOn(role *rbacv1.ClusterRole, resource string) []string {
	set := map[string]bool{}
	for _, rule := range role.Rules {
		if !slices.Contains(rule.APIGroups, guard.APIGroup) && !slices.Contains(rule.APIGroups, rbacv1.APIGroupAll) {
			continue
		}
		if !slices.Contains(rule.Resources, resource) && !slices.Contains(rule.Resources, rbacv1.ResourceAll) {
			continue
		}
		for _, v := range rule.Verbs {
			set[v] = true
		}
	}
	verbs := make([]string, 0, len(set))
	for v := range set {
		verbs = append(verbs, v)
	}
	sort.Strings(verbs)
	return verbs
}

func testScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(spyrev1alpha1.AddToScheme(s))
	return s
}

func startEnv() (*envtest.Environment, *rest.Config, client.Client) {
	GinkgoHelper()
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	Expect(err).NotTo(HaveOccurred())
	c, err := client.New(cfg, client.Options{Scheme: testScheme()})
	Expect(err).NotTo(HaveOccurred())
	return env, cfg, c
}

func impersonate(cfg *rest.Config, user string) client.Client {
	GinkgoHelper()
	c := rest.CopyConfig(cfg)
	c.Impersonate = rest.ImpersonationConfig{UserName: user}
	cl, err := client.New(c, client.Options{Scheme: testScheme()})
	Expect(err).NotTo(HaveOccurred())
	return cl
}

func bindUser(ctx context.Context, c client.Client, user, role string) {
	GinkgoHelper()
	Expect(c.Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "bind-" + user},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "User", Name: user}},
	})).To(Succeed())
}

var _ = Describe("ClusterRoles of the components", func() {
	It("grant the device plugin only what it uses on the Spyre resources", func() {
		role := loadClusterRole(devicePluginRolePath)
		Expect(verbsOn(role, "spyreclusterpolicies")).To(Equal([]string{"get", "list", "watch"}))
		nodeStates := verbsOn(role, "spyrenodestates")
		Expect(nodeStates).To(ContainElement("update"))
		Expect(nodeStates).NotTo(ContainElements("create", "delete", "deletecollection"))
		Expect(verbsOn(role, "spyrenodestates/status")).To(ContainElement("update"))
	})

	It("grant the scheduler only what it uses on the Spyre resources", func() {
		role := loadClusterRole(schedulerRolePath)
		Expect(verbsOn(role, "spyreclusterpolicies")).To(Equal([]string{"get", "list", "watch"}))
		// the spec of a node state is written by the device plugin, never by the scheduler
		Expect(verbsOn(role, "spyrenodestates")).To(Equal([]string{"get", "list", "watch"}))
		status := verbsOn(role, "spyrenodestates/status")
		Expect(status).To(ContainElement("update"))
		Expect(status).NotTo(ContainElements("create", "delete", "deletecollection"))
	})
})

// These specs apply the ClusterRoles of the assets, as they are, with the write guard enforced, and run the calls
// that the components make (see the spyre client of the device plugin and of the scheduler).
var _ = Describe("components under the write guard", Ordered, func() {
	var (
		ctx       = context.Background()
		env       *envtest.Environment
		admin     client.Client
		plugin    client.Client
		scheduler client.Client
		probe     client.Client
		probeID   = "probe-user"
	)

	BeforeAll(func() {
		var cfg *rest.Config
		env, cfg, admin = startEnv()

		for _, path := range []string{devicePluginRolePath, schedulerRolePath} {
			Expect(admin.Create(ctx, loadClusterRole(path))).To(Succeed())
		}
		bindUser(ctx, admin, pluginUser, loadClusterRole(devicePluginRolePath).Name)
		bindUser(ctx, admin, schedUser, loadClusterRole(schedulerRolePath).Name)
		// a subject that RBAC lets through, to tell when the guard is enforced
		Expect(admin.Create(ctx, &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: "probe-writer"},
			Rules: []rbacv1.PolicyRule{{
				APIGroups: []string{guard.APIGroup}, Resources: []string{"spyrenodestates"}, Verbs: []string{"*"},
			}},
		})).To(Succeed())
		bindUser(ctx, admin, probeID, "probe-writer")
		plugin, scheduler, probe = impersonate(cfg, pluginUser), impersonate(cfg, schedUser), impersonate(cfg, probeID)

		Expect(guard.Ensure(ctx, admin, guard.Config{OperatorNamespace: opNs})).To(Succeed())
		Eventually(func() string {
			node := &spyrev1alpha1.SpyreNodeState{
				ObjectMeta: metav1.ObjectMeta{Name: "probe"},
				Spec:       spyrev1alpha1.SpyreNodeStateSpec{NodeName: "probe"},
			}
			err := probe.Create(ctx, node)
			if err == nil {
				_ = admin.Delete(ctx, node)
				return ""
			}
			return err.Error()
		}, 30*time.Second, 250*time.Millisecond).Should(ContainSubstring(guard.PolicyName))

		Expect(admin.Create(ctx, &spyrev1alpha1.SpyreNodeState{
			ObjectMeta: metav1.ObjectMeta{Name: "node-a"},
			Spec:       spyrev1alpha1.SpyreNodeStateSpec{NodeName: "node-a"},
		})).To(Succeed())
		Expect(admin.Create(ctx, &spyrev1alpha1.SpyreClusterPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: policyName},
			Spec: spyrev1alpha1.SpyreClusterPolicySpec{
				DevicePlugin: spyrev1alpha1.DevicePluginSpec{Mode: spyrev1alpha1.DevicePluginModeClassic},
			},
		})).To(Succeed())
	})

	AfterAll(func() {
		Expect(env.Stop()).To(Succeed())
	})

	getNode := func(c client.Client) *spyrev1alpha1.SpyreNodeState {
		GinkgoHelper()
		node := &spyrev1alpha1.SpyreNodeState{}
		Expect(c.Get(ctx, client.ObjectKey{Name: "node-a"}, node)).To(Succeed())
		return node
	}
	getPolicy := func(c client.Client) *spyrev1alpha1.SpyreClusterPolicy {
		GinkgoHelper()
		p := &spyrev1alpha1.SpyreClusterPolicy{}
		Expect(c.Get(ctx, client.ObjectKey{Name: policyName}, p)).To(Succeed())
		return p
	}

	It("lets the device plugin read, and update the spec and the status of the node state", func() {
		node := getNode(plugin)
		node.Spec.Pcitopo = "topology"
		Expect(plugin.Update(ctx, node)).To(Succeed())

		node = getNode(plugin)
		node.Status.UnhealthyDevices = []spyrev1alpha1.UnhealthyDevice{{ID: "0000:00:00.0", State: "unhealthy"}}
		Expect(plugin.Status().Update(ctx, node)).To(Succeed())

		list := &spyrev1alpha1.SpyreNodeStateList{}
		Expect(plugin.List(ctx, list)).To(Succeed())
		getPolicy(plugin)
	})

	It("does not let the device plugin create or delete a node state, nor write the policy", func() {
		err := plugin.Create(ctx, &spyrev1alpha1.SpyreNodeState{
			ObjectMeta: metav1.ObjectMeta{Name: "node-b"},
			Spec:       spyrev1alpha1.SpyreNodeStateSpec{NodeName: "node-b"},
		})
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%v", err)
		Expect(apierrors.IsForbidden(plugin.Delete(ctx, getNode(plugin)))).To(BeTrue())

		policy := getPolicy(plugin)
		Expect(apierrors.IsForbidden(plugin.Update(ctx, policy))).To(BeTrue())
		Expect(apierrors.IsForbidden(plugin.Delete(ctx, policy))).To(BeTrue())
	})

	It("lets the scheduler read, and update the status of the node state", func() {
		getPolicy(scheduler)
		node := getNode(scheduler)
		node.Status.UnhealthyDevices = nil
		Expect(scheduler.Status().Update(ctx, node)).To(Succeed())

		list := &spyrev1alpha1.SpyreNodeStateList{}
		Expect(scheduler.List(ctx, list)).To(Succeed())
	})

	It("does not let the scheduler write the spec of the node state, nor the policy", func() {
		node := getNode(scheduler)
		node.Spec.Pcitopo = "tampered"
		Expect(apierrors.IsForbidden(scheduler.Update(ctx, node))).To(BeTrue())
		Expect(apierrors.IsForbidden(scheduler.Delete(ctx, getNode(scheduler)))).To(BeTrue())

		policy := getPolicy(scheduler)
		Expect(apierrors.IsForbidden(scheduler.Update(ctx, policy))).To(BeTrue())
		Expect(apierrors.IsForbidden(scheduler.Delete(ctx, policy))).To(BeTrue())
	})
})
