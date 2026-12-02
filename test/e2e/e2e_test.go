/*
 * +-------------------------------------------------------------------+
 * | Copyright (c) 2025, 2026 IBM Corp.                                |
 * | SPDX-License-Identifier: Apache-2.0                               |
 * +-------------------------------------------------------------------+
 */

/*
This e2e expects
- E2E_KUBECONFIG is set to the existing openshift-local cluster (which has crc node in a ready state).
- TEST_CONFIG is set to test image configuration file
- All images are available. (If using local registry, all images must be pushed)
- NodeFeatureDiscovery operator and instance which allows ibm.com namespace (set .spec.extraLabelNs) must be installed.
*/
package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	petname "github.com/dustinkirkland/golang-petname"
	"github.com/hashicorp/go-multierror"
	spyrev1alpha1 "github.com/ibm-aiu/spyre-operator/api/v1alpha1"
	spyreconst "github.com/ibm-aiu/spyre-operator/const"
	"github.com/ibm-aiu/spyre-operator/controllers/spyrepod"
	. "github.com/ibm-aiu/spyre-operator/test/testutil"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	spyrePf = "ibm.com/spyre_pf"
	tier0Pf = "ibm.com/spyre_pf_tier0"
	spyreVf = "ibm.com/spyre_vf" // Used for SSA (isolated VFs) on s390x
)

const (
	requireNoDeviceSkipMessage = "Skipping: require no device"
)

var allDeviceList, specificDeviceList []string
var specificPf, specificPf2 string

var singleNumOfSpyre = int64(1)
var twoNumOfSpyre = int64(2)

var AllocationMetricLabels = func(namespace, name, nodeName string) string {
	return fmt.Sprintf(`spyre_allocation{namespace="%s",node="%s",pod="%s",spyre="[0-9a-fA-F:.]+"}`, namespace, nodeName, name)
}

var PowerMetricLabels = func(namespace, name, nodeName string) string {
	return fmt.Sprintf(`spyre_power_watts{namespace="%s",node="%s",pod="%s",spyre="[0-9a-fA-F:.]+",type="[pv]f"}`, namespace, nodeName, name)
}

var _ = Describe("e2e test", Label("e2e"), Ordered, func() {
	testNamespace := "default"
	ctx := context.Background()

	BeforeAll(func() {
		err := cleanupTestNamespace(ctx, k8sClientset, testNamespace)
		Expect(err).To(BeNil())

		Eventually(func(g Gomega) {
			allDeviceList = getDeviceList(ctx)
		}).WithTimeout(5 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())
		deviceListMsg := fmt.Sprintf("All devices: %v", allDeviceList)
		By(deviceListMsg)
		specificPf = spyrepod.SafePciAddress(spyrePf, allDeviceList[0])
		specificPf2 = spyrepod.SafePciAddress(spyrePf, allDeviceList[1])
		specificDeviceList = allDeviceList[0:1]
	})

	Context("SpyreNodeState", func() {
		It("can set vfs (pseudoDevice)", func() {
			// Skip this test on s390x as VFs are in SpyreSSAInterfaces, not under PF
			if nodeArchitecture == "s390x" {
				Skip("VF under PF test not applicable for s390x - VFs are in SpyreSSAInterfaces")
			}
			if testConfig.PseudoDeviceMode {
				spyrens, err := GetSpyreNodeState(ctx, spyreV2Client, targetNodeName)
				Expect(err).To(BeNil())
				Expect(len(spyrens.Spec.SpyreInterfaces)).To(BeNumerically(">", 0))
				Expect(spyrens.Spec.SpyreInterfaces[0].NumVfs).To(Equal(2))
				Expect(len(spyrens.Spec.SpyreInterfaces[0].Vfs)).To(Equal(2))
			}
		})

		It("has topology", func() {
			if !testConfig.DevicePluginInit.Enabled {
				Skip("No init container, no topology expected")
			}
			Consistently(func(g Gomega) {
				spyrens, err := GetSpyreNodeState(ctx, spyreV2Client, targetNodeName)
				g.Expect(err).To(BeNil())
				g.Expect(spyrens.Spec.Pcitopo).NotTo(BeEquivalentTo(""))
			}).WithTimeout(150 * time.Second).WithPolling(10 * time.Second).Should(Succeed())
		})
	})

	Context("Mode changes", func() {
		AfterEach(func() {
			By("reverting to default modes")
			enabledModes := DefaultModes()
			UpdateModes(ctx, spyreV2Client, k8sClientset, len(nodeNames), enabledModes, testConfig.PseudoDeviceMode, spyrev1alpha1.Ready)

			// Re-enable health checker and pod validator if they were enabled in test config
			needsUpdate := false
			clusterPolicy := &spyrev1alpha1.SpyreClusterPolicy{}
			err := spyreV2Client.Get(ctx,
				client.ObjectKey{Namespace: metav1.NamespaceAll, Name: ClusterPolicyName}, clusterPolicy)
			Expect(err).To(BeNil())

			if testConfig.HealthChecker.Enabled && !clusterPolicy.Spec.HealthChecker.Enabled {
				By("re-enabling health checker")
				clusterPolicy.Spec.HealthChecker.Enabled = true
				needsUpdate = true
			}
			if testConfig.PodValidator.Enabled && !clusterPolicy.Spec.PodValidator.Enabled {
				By("re-enabling pod validator")
				clusterPolicy.Spec.PodValidator.Enabled = true
				needsUpdate = true
			}

			if needsUpdate {
				UpdateClusterPolicy(ctx, spyreV2Client, k8sClientset, clusterPolicy, len(nodeNames), spyrev1alpha1.Ready)
			}
		})

		It("can set NoSpyreNodes state", func() {
			if testConfig.HasDevice || !testConfig.PseudoDeviceMode {
				Skip(requireNoDeviceSkipMessage)
			}
			// Disable health checker and pod validator before removing node labels
			// Health checker requires nodes with ibm.com/spyre.present label to schedule pods
			// Pod validator must be disabled to allow init state to complete quickly
			By("disabling health checker and pod validator")
			clusterPolicy := &spyrev1alpha1.SpyreClusterPolicy{}
			err := spyreV2Client.Get(ctx,
				client.ObjectKey{Namespace: metav1.NamespaceAll, Name: ClusterPolicyName}, clusterPolicy)
			Expect(err).To(BeNil())
			clusterPolicy.Spec.HealthChecker.Enabled = false
			clusterPolicy.Spec.PodValidator.Enabled = false
			UpdateClusterPolicy(ctx, spyreV2Client, k8sClientset, clusterPolicy, len(nodeNames), spyrev1alpha1.Ready)

			CleanUpNode(ctx, k8sClientset, targetNodeName)
			enabledModes := DefaultModes()
			UpdateModes(ctx, spyreV2Client, k8sClientset, 0, enabledModes, false, spyrev1alpha1.NoSpyreNodes)
		})

		// Switches between the classic device plugin and the DRA driver while card management stays
		// enabled. The policy is deleted and recreated with basic mode to test whether card management
		// is cleaned up properly when DRA mode is on.
		It("can switch between device plugin and DRA driver with card management enabled", func() {
			if nodeArchitecture != "amd64" || !testConfig.PseudoDeviceMode {
				Skip("only available for pseudo device mode on amd64")
			}
			By("ensuring all pods are deleted")
			WaitUntilNoPod(ctx, k8sClientset, spyreV2Client, testNamespace, targetNodeName)
			if EnsureCardmgmtRegistrySecret(ctx, k8sClientset) {
				DeferCleanup(func() {
					DeleteCardmgmtRegistrySecret(ctx, k8sClientset)
				})
			}
			DeferCleanup(func() {
				clusterPolicy := &spyrev1alpha1.SpyreClusterPolicy{}
				err := spyreV2Client.Get(ctx, client.ObjectKey{Name: ClusterPolicyName}, clusterPolicy)
				if errors.IsNotFound(err) {
					enabledModes := []spyrev1alpha1.SpyreClusterPolicyExperimentalMode{}
					if testConfig.PseudoDeviceMode {
						enabledModes = append(enabledModes, spyrev1alpha1.PseudoDeviceMode)
					}
					DeployClusterPolicy(ctx, testConfig, k8sClientset, spyreV2Client,
						enabledModes, false, "", len(nodeNames))
				}
			})

			updatePolicy := func(mutate func(clusterPolicy *spyrev1alpha1.SpyreClusterPolicy)) {
				clusterPolicy := &spyrev1alpha1.SpyreClusterPolicy{}
				err := spyreV2Client.Get(ctx,
					client.ObjectKey{Namespace: metav1.NamespaceAll, Name: ClusterPolicyName}, clusterPolicy)
				Expect(err).To(BeNil())
				mutate(clusterPolicy)
				UpdateClusterPolicy(ctx, spyreV2Client, k8sClientset, clusterPolicy, len(nodeNames), spyrev1alpha1.Ready)
			}

			By("enabling card management with the classic device plugin and reservation mode")
			updatePolicy(func(clusterPolicy *spyrev1alpha1.SpyreClusterPolicy) {
				DisableDRADriver(testConfig, clusterPolicy)
				clusterPolicy.Spec.ExperimentalMode = append(DefaultModes(), spyrev1alpha1.PseudoDeviceMode)
				clusterPolicy.Spec.HealthChecker.Enabled = false
				EnableCardmgmtDummy(clusterPolicy, targetNodeName)
			})
			ExpectCardmgmtHoldsAllDevices(ctx, k8sClientset, spyreV2Client, targetNodeName)

			By("switching to the DRA driver with card management enabled")
			updatePolicy(func(clusterPolicy *spyrev1alpha1.SpyreClusterPolicy) {
				EnableDRADriver(testConfig, clusterPolicy)
				EnableCardmgmtDummy(clusterPolicy, targetNodeName)
			})
			cmLabel := spyreconst.CardManagementLabelKey + "=" + spyreconst.CardManagementLabelValue
			Eventually(func(g Gomega) {
				pods := GetPodsWithLabels(ctx, k8sClientset, g, OperatorNamespace, cmLabel, targetNodeName)
				g.Expect(pods).To(HaveLen(1))
				g.Expect(pods[0].Status.Phase).To(Equal(v1.PodRunning))
				g.Expect(pods[0].Status.ResourceClaimStatuses).To(HaveLen(1))
				s := pods[0].Status.ResourceClaimStatuses[0]
				g.Expect(s.ResourceClaimName).NotTo(BeNil())
				claim, err := k8sClientset.ResourceV1().ResourceClaims(OperatorNamespace).Get(
					ctx, *s.ResourceClaimName, metav1.GetOptions{})
				g.Expect(err).To(BeNil())
				g.Expect(claim.Status.Allocation).NotTo(BeNil())
				requests := map[string]bool{}
				for _, r := range claim.Status.Allocation.Devices.Results {
					requests[r.Request] = true
				}
				g.Expect(requests).To(HaveKey(spyreconst.DRADeviceRequestManagedPf))
				g.Expect(requests).To(HaveKey(spyreconst.DRADeviceRequestManagedVf))
			}).WithTimeout(5 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())

			By("deleting cluster policy with card management and DRA driver enabled")
			clusterPolicy := &spyrev1alpha1.SpyreClusterPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name: ClusterPolicyName,
				},
			}
			err := spyreV2Client.Delete(ctx, clusterPolicy)
			Expect(err).To(BeNil())
			Eventually(func(g Gomega) {
				err := spyreV2Client.Get(ctx, client.ObjectKey{Name: ClusterPolicyName}, clusterPolicy)
				g.Expect(errors.IsNotFound(err)).To(BeTrue())
			}).WithTimeout(3 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())

			By("ensuring no card management pods hang in the cluster")
			runnerLabel := spyreconst.CardManagementRunnerLabelKey + "=" + spyreconst.CardManagementRunnerLabelValue
			Eventually(func(g Gomega) {
				EnsureDeletedPodWithLabels(ctx, k8sClientset, g, OperatorNamespace, cmLabel)
				EnsureDeletedPodWithLabels(ctx, k8sClientset, g, OperatorNamespace, runnerLabel)
			}).WithTimeout(3 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())

			By("recreating cluster policy with basic mode")
			enabledModes := []spyrev1alpha1.SpyreClusterPolicyExperimentalMode{}
			if testConfig.PseudoDeviceMode {
				enabledModes = append(enabledModes, spyrev1alpha1.PseudoDeviceMode)
			}
			DeployClusterPolicy(ctx, testConfig, k8sClientset, spyreV2Client,
				enabledModes, false, "", len(nodeNames))
		})

		It("can use basic mode", func() {
			// Disable health checker for basic mode test to ensure all devices are available
			By("disabling health checker for basic mode test")
			clusterPolicy := &spyrev1alpha1.SpyreClusterPolicy{}
			err := spyreV2Client.Get(ctx,
				client.ObjectKey{Namespace: metav1.NamespaceAll, Name: ClusterPolicyName}, clusterPolicy)
			Expect(err).To(BeNil())
			if clusterPolicy.Spec.HealthChecker.Enabled {
				clusterPolicy.Spec.HealthChecker.Enabled = false
				UpdateClusterPolicy(ctx, spyreV2Client, k8sClientset, clusterPolicy, len(nodeNames), spyrev1alpha1.Ready)
			}

			enabledModes := []spyrev1alpha1.SpyreClusterPolicyExperimentalMode{}
			UpdateModes(ctx, spyreV2Client, k8sClientset, len(nodeNames), enabledModes, testConfig.PseudoDeviceMode, spyrev1alpha1.Ready)
			By("gradually allocate 25 Spyres")
			commonAllocationTestCase(ctx, testNamespace, false)
		})
	})

	// Forcefully fails the init-data init container of the device plugin by overriding PSEUDO_DEVICE_MODE=0 in the
	// init container env of the policy. Pseudo mode stays enabled in the policy so that the node keeps
	// ibm.com/spyre.present and the DaemonSet pods are created. Without the pseudo device, the init container
	// needs the real device and library, hence it keeps failing at runtime.
	Context("Degraded node", func() {
		modified := false

		BeforeEach(func() {
			if nodeArchitecture != "amd64" || testConfig.HasDevice || !testConfig.PseudoDeviceMode || !testConfig.DevicePluginInit.Enabled {
				Skip("require pseudo device mode without device and the device plugin init container on amd64")
			}
			modified = false
		})

		AfterEach(func() {
			if CurrentSpecReport().Failed() {
				DumpPodStatus(ctx, k8sClientset, OperatorNamespace)
				DumpDaemonSets(ctx, k8sClientset, OperatorNamespace)
			}
			if !modified {
				return
			}
			By("restoring the device plugin init container")
			UpdateInitContainer(ctx, spyreV2Client, k8sClientset, len(nodeNames),
				testConfig, testConfig.DevicePluginInit.ExecutePolicy, true, spyrev1alpha1.Ready)
			By("checking that the node is restored from degraded")
			Eventually(func(g Gomega) {
				node, err := k8sClientset.CoreV1().Nodes().Get(ctx, targetNodeName, metav1.GetOptions{})
				g.Expect(err).To(BeNil())
				g.Expect(node.Spec.Taints).NotTo(ContainElement(HaveField("Key", DevicePluginDegradedTaintKey)))
				g.Expect(node.Status.Conditions).NotTo(ContainElement(SatisfyAll(
					HaveField("Type", v1.NodeConditionType(DevicePluginDegradedConditionType)),
					HaveField("Status", v1.ConditionTrue))))
			}).WithTimeout(5 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())
		})

		It("moves from Ready to Degraded and taints the node when the device plugin init container keeps failing", func() {
			By("checking that the cluster policy is Ready before the failure")
			WaitForSpyreClusterPolicyState(ctx, spyreV2Client, k8sClientset, len(nodeNames), spyrev1alpha1.Ready)

			By("making the init-data init container fail by disabling the pseudo device in it")
			err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
				clusterPolicy := &spyrev1alpha1.SpyreClusterPolicy{}
				if err := spyreV2Client.Get(ctx,
					client.ObjectKey{Namespace: metav1.NamespaceAll, Name: ClusterPolicyName}, clusterPolicy); err != nil {
					return fmt.Errorf("failed to get cluster policy: %w", err)
				}
				// always execute to not be skipped by the completed file of the previous run
				EnableInitContainer(clusterPolicy, testConfig, spyrev1alpha1.ExecuteAlways)
				clusterPolicy.Spec.DevicePlugin.InitContainer.Env = []v1.EnvVar{
					{Name: spyrev1alpha1.PseudoDeviceMode.EnvKey(), Value: "0"},
					// explicitly not skip, to ensure that the init container fails
					{Name: "SKIP_IF_COMPLETED", Value: "false"},
				}
				return spyreV2Client.Update(ctx, clusterPolicy)
			})
			Expect(err).To(BeNil())
			modified = true

			By("waiting for the degraded state with the tainted node")
			Eventually(func(g Gomega) {
				clusterPolicy := &spyrev1alpha1.SpyreClusterPolicy{}
				g.Expect(spyreV2Client.Get(ctx,
					client.ObjectKey{Namespace: metav1.NamespaceAll, Name: ClusterPolicyName}, clusterPolicy)).To(Succeed())
				if clusterPolicy.Status.State == spyrev1alpha1.NotReady {
					// the policy was Ready, so the running components must keep serving: never NotReady on the way
					StopTrying(fmt.Sprintf("state became NotReady (message: %q)", clusterPolicy.Status.Message)).Now()
				}
				g.Expect(clusterPolicy.Status.State).To(Equal(spyrev1alpha1.Degraded),
					"state is %q (message: %q)", clusterPolicy.Status.State, clusterPolicy.Status.Message)
				g.Expect(clusterPolicy.Status.Message).To(ContainSubstring(targetNodeName))
				g.Expect(clusterPolicy.Status.Message).To(ContainSubstring(spyreconst.DataInitContainerName))

				node, err := k8sClientset.CoreV1().Nodes().Get(ctx, targetNodeName, metav1.GetOptions{})
				g.Expect(err).To(BeNil())
				g.Expect(node.Spec.Taints).To(ContainElement(SatisfyAll(
					HaveField("Key", DevicePluginDegradedTaintKey),
					HaveField("Effect", v1.TaintEffectNoSchedule))))
				g.Expect(node.Status.Conditions).To(ContainElement(SatisfyAll(
					HaveField("Type", v1.NodeConditionType(DevicePluginDegradedConditionType)),
					HaveField("Status", v1.ConditionTrue))))
			}).WithTimeout(10 * time.Minute).WithPolling(15 * time.Second).Should(Succeed())

			By("checking that the earlier component keeps tolerating the taint while the later one is held")
			for name, tolerated := range map[string]bool{
				spyreconst.HealthCheckerResourceName: true,
				spyreconst.MonitorResourceName:       false,
			} {
				ds, err := k8sClientset.AppsV1().DaemonSets(OperatorNamespace).Get(ctx, name, metav1.GetOptions{})
				if errors.IsNotFound(err) {
					continue
				}
				Expect(err).To(BeNil())
				matcher := ContainElement(HaveField("Key", DevicePluginDegradedTaintKey))
				if !tolerated {
					matcher = Not(matcher)
				}
				Expect(ds.Spec.Template.Spec.Tolerations).To(matcher, "daemon set %s", name)
			}

			By("checking that a new pod without the toleration cannot be scheduled on the degraded node")
			probe := &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: petname.Generate(2, "-") + "-degraded-probe", Namespace: testNamespace},
				Spec: v1.PodSpec{
					RestartPolicy: v1.RestartPolicyNever,
					NodeSelector:  map[string]string{"kubernetes.io/hostname": targetNodeName},
					Containers: []v1.Container{{
						Name: "probe", Image: Ubi9MicroTestImage, Command: []string{"sleep", "1000"},
					}},
				},
			}
			_, err = k8sClientset.CoreV1().Pods(testNamespace).Create(ctx, probe, metav1.CreateOptions{})
			Expect(err).To(BeNil())
			DeferCleanup(func() {
				err := k8sClientset.CoreV1().Pods(testNamespace).Delete(ctx, probe.Name, metav1.DeleteOptions{})
				Expect(client.IgnoreNotFound(err)).To(BeNil())
			})
			Eventually(func(g Gomega) {
				pod, err := k8sClientset.CoreV1().Pods(testNamespace).Get(ctx, probe.Name, metav1.GetOptions{})
				g.Expect(err).To(BeNil())
				g.Expect(pod.Status.Conditions).To(ContainElement(SatisfyAll(
					HaveField("Type", v1.PodScheduled),
					HaveField("Status", v1.ConditionFalse),
					HaveField("Reason", v1.PodReasonUnschedulable))))
			}).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
			Consistently(func(g Gomega) {
				pod, err := k8sClientset.CoreV1().Pods(testNamespace).Get(ctx, probe.Name, metav1.GetOptions{})
				g.Expect(err).To(BeNil())
				g.Expect(pod.Spec.NodeName).To(BeEmpty())
			}).WithTimeout(30 * time.Second).WithPolling(5 * time.Second).Should(Succeed())
		})
	})

	Context("Disable init container (no metadata topology file)", func() {
		BeforeAll(func() {
			UpdateInitContainer(ctx, spyreV2Client, k8sClientset, len(nodeNames),
				testConfig, spyrev1alpha1.ExecuteIfNotPresent, false, spyrev1alpha1.Ready)
		})

		It("can allocate in basic mode", func() {
			enabledModes := []spyrev1alpha1.SpyreClusterPolicyExperimentalMode{}
			UpdateModes(ctx, spyreV2Client, k8sClientset, len(nodeNames), enabledModes, testConfig.PseudoDeviceMode, spyrev1alpha1.Ready)
			By("checking no topology in SpyreNodeState")
			Consistently(func(g Gomega) {
				spyrens, err := GetSpyreNodeState(ctx, spyreV2Client, targetNodeName)
				g.Expect(err).To(BeNil())
				g.Expect(spyrens.Spec.Pcitopo).To(BeEquivalentTo(""))
			}).WithTimeout(150 * time.Second).WithPolling(10 * time.Second).Should(Succeed())
			By("gradually allocate 25 Spyres")
			commonAllocationTestCase(ctx, testNamespace, false)
			By("reverting to default modes")
			enabledModes = DefaultModes()
			UpdateModes(ctx, spyreV2Client, k8sClientset, len(nodeNames), enabledModes, testConfig.PseudoDeviceMode, spyrev1alpha1.Ready)
		})

		It("can allocate in default mode", func() {
			By("ensuring to default modes")
			enabledModes := DefaultModes()
			UpdateModes(ctx, spyreV2Client, k8sClientset, len(nodeNames), enabledModes, testConfig.PseudoDeviceMode, spyrev1alpha1.Ready)
			By("checking no topology in SpyreNodeState")
			Consistently(func(g Gomega) {
				spyrens, err := GetSpyreNodeState(ctx, spyreV2Client, targetNodeName)
				g.Expect(err).To(BeNil())
				g.Expect(spyrens.Spec.Pcitopo).To(BeEquivalentTo(""))
				g.Expect(len(spyrens.Spec.SpyreInterfaces)).To(BeNumerically(">", 0))
			}).WithTimeout(150 * time.Second).WithPolling(10 * time.Second).Should(Succeed())
			By("gradually allocate 25 Spyres")
			commonAllocationTestCase(ctx, testNamespace, true)
		})

		AfterAll(func() {
			UpdateInitContainer(ctx, spyreV2Client, k8sClientset, len(nodeNames),
				testConfig, spyrev1alpha1.ExecuteIfNotPresent, testConfig.DevicePluginInit.Enabled, spyrev1alpha1.Ready)
		})
	})

	Context("Isolated VF (SSA) functionality (s390x only)", func() {
		BeforeAll(func() {
			By("disabling init container")
			UpdateInitContainer(ctx, spyreV2Client, k8sClientset, len(nodeNames),
				testConfig, spyrev1alpha1.ExecuteIfNotPresent, false, spyrev1alpha1.Ready)
		})

		BeforeEach(func() {
			// Only run SSA tests on s390x architecture
			if nodeArchitecture != "s390x" {
				Skip("SSA tests only run on s390x architecture")
			}
		})

		It("can validate SSA interfaces exist in SpyreNodeState", func() {
			if testConfig.PseudoDeviceMode {
				spyrens, err := GetSpyreNodeState(ctx, spyreV2Client, targetNodeName)
				Expect(err).To(BeNil())
				Expect(len(spyrens.Spec.SpyreSSAInterfaces)).To(BeNumerically(">", 0))

				// Validate SSA interface structure
				for _, ssaInterface := range spyrens.Spec.SpyreSSAInterfaces {
					Expect(ssaInterface.PciAddress).To(Not(BeEmpty()))
					Expect(ssaInterface.Health).To(Equal(spyrev1alpha1.SpyreHealthy))
					// Validate PCI address format for s390x SSA interfaces
					Expect(ssaInterface.PciAddress).To(MatchRegexp(`^[0-9a-fA-F]{4}:[0-9a-fA-F]{2}:[0-9a-fA-F]{2}\.[0-9]$`))
				}
			}
		})

		It("can deploy pod requesting isolated VF resources", func() {
			if testConfig.PseudoDeviceMode {
				tc := TestCase{
					Prefix:        petname.Generate(2, "-") + "-ssa-single",
					TestNamespace: testNamespace,
					ResourceName:  spyreVf, // SSA uses spyre_vf resource name
					Quantity:      1,
					NodeName:      targetNodeName,
				}
				tc.TestSinglePod(ctx, k8sClientset, spyreV2Client, []string{}, v1.PodRunning)
			}
		})

		It("can deploy multiple pods requesting isolated VF resources", func() {
			if testConfig.PseudoDeviceMode {
				tc := TestCase{
					Prefix:        petname.Generate(2, "-") + "-ssa-multiple",
					TestNamespace: testNamespace,
					ResourceName:  spyreVf, // SSA uses spyre_vf resource name
					Quantity:      2,
					NodeName:      targetNodeName,
				}
				tc.TestSinglePod(ctx, k8sClientset, spyreV2Client, []string{}, v1.PodRunning)
			}
		})

		It("can handle mixed PF and isolated VF resource requests", func() {
			if testConfig.PseudoDeviceMode {
				requests := map[ResourceRequest]int{
					{ResourceName: spyrePf, Quantity: 8}: 1,
					{ResourceName: spyreVf, Quantity: 1}: 1, // SSA isolated VF
				}
				tc := MixedResourceTestCase{
					Prefix:        petname.Generate(2, "-") + "-ssa-mixed",
					TestNamespace: testNamespace,
					Requests:      requests,
					RestartPolicy: v1.RestartPolicyOnFailure,
					NodeName:      targetNodeName,
				}
				testPods := tc.TestDeployPods(ctx, k8sClientset, spyreV2Client, map[v1.PodPhase]int{v1.PodRunning: 2})
				Expect(len(testPods)).To(Equal(2))

				// Clean up the pods
				By("deleting test pods")
				for _, pod := range testPods {
					err := k8sClientset.CoreV1().Pods(pod.Namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{})
					Expect(err).To(BeNil())
				}
			}
		})

		It("can validate SSA device allocation in pod status", func() {
			if testConfig.PseudoDeviceMode {
				spyrens, err := GetSpyreNodeState(ctx, spyreV2Client, targetNodeName)
				Expect(err).To(BeNil())

				// Check if there are any SSA allocations
				if len(spyrens.Status.AllocationList) > 0 {
					for _, allocation := range spyrens.Status.AllocationList {
						if allocation.ResourcePool == "spyre_vf" {
							Expect(len(allocation.DeviceList)).To(BeNumerically(">", 0))
							// Validate device addresses are from SSA interfaces
							for _, device := range allocation.DeviceList {
								Expect(device).To(MatchRegexp(`^[0-9a-fA-F]{4}:[0-9a-fA-F]{2}:[0-9a-fA-F]{2}\.[0-9]$`))
							}
						}
					}
				}
			}
		})

		It("can handle SSA interface health status changes", func() {
			if testConfig.PseudoDeviceMode {
				spyrens, err := GetSpyreNodeState(ctx, spyreV2Client, targetNodeName)
				Expect(err).To(BeNil())

				// Validate all SSA interfaces are healthy
				for _, ssaInterface := range spyrens.Spec.SpyreSSAInterfaces {
					Expect(ssaInterface.Health).To(Equal(spyrev1alpha1.SpyreHealthy))
				}

				// Test that unhealthy SSA interfaces would be handled
				// (This is a validation test - actual health changes would be tested in integration tests)
				Expect(len(spyrens.Spec.SpyreSSAInterfaces)).To(BeNumerically(">", 0))
			}
		})

		AfterAll(func() {
			By("setting init container back")
			UpdateInitContainer(ctx, spyreV2Client, k8sClientset, len(nodeNames),
				testConfig, spyrev1alpha1.ExecuteIfNotPresent, testConfig.DevicePluginInit.Enabled, spyrev1alpha1.Ready)
		})
	})

	// Verifies with a dummy card management image (ubi9-minimal running "tail -f /dev/null") that the
	// Spyre secondary scheduler allocates every PF of the node to the card management Pod.
	Context("Card management with secondary scheduler (pseudo mode, amd64)", Ordered, func() {
		BeforeAll(func() {
			if nodeArchitecture != "amd64" || !testConfig.PseudoDeviceMode {
				Skip("only available for pseudo device mode on amd64")
			}
			By("ensuring all pods are deleted")
			WaitUntilNoPod(ctx, k8sClientset, spyreV2Client, testNamespace, targetNodeName)
			if EnsureCardmgmtRegistrySecret(ctx, k8sClientset) {
				// Registered first so it runs last (DeferCleanup is LIFO), after the policy is restored.
				DeferCleanup(func() {
					DeleteCardmgmtRegistrySecret(ctx, k8sClientset)
				})
			}

			clusterPolicy := &spyrev1alpha1.SpyreClusterPolicy{}
			err := spyreV2Client.Get(ctx,
				client.ObjectKey{Namespace: metav1.NamespaceAll, Name: ClusterPolicyName}, clusterPolicy)
			Expect(err).To(BeNil())
			originalSpec := *clusterPolicy.Spec.DeepCopy()
			DeferCleanup(func() {
				restored := &spyrev1alpha1.SpyreClusterPolicy{}
				err := spyreV2Client.Get(ctx,
					client.ObjectKey{Namespace: metav1.NamespaceAll, Name: ClusterPolicyName}, restored)
				Expect(err).To(BeNil())
				restored.Spec = originalSpec
				UpdateClusterPolicy(ctx, spyreV2Client, k8sClientset, restored, len(nodeNames), spyrev1alpha1.Ready)
			})

			By("enabling reservation mode (secondary scheduler) with pseudo device")
			clusterPolicy.Spec.ExperimentalMode = append(DefaultModes(), spyrev1alpha1.PseudoDeviceMode)
			clusterPolicy.Spec.DevicePlugin.Mode = spyrev1alpha1.DevicePluginModeClassic
			clusterPolicy.Spec.HealthChecker.Enabled = false
			EnableCardmgmtDummy(clusterPolicy, targetNodeName)
			UpdateClusterPolicy(ctx, spyreV2Client, k8sClientset, clusterPolicy, len(nodeNames), spyrev1alpha1.Ready)
		})

		It("allocates all devices to the card management pod", func() {
			ExpectCardmgmtHoldsAllDevices(ctx, k8sClientset, spyreV2Client, targetNodeName)
		})

		// The scheduler regards a Pod as card management only if it has the card management label
		// and is in the operator namespace; any other Pod must not get the VF ".1" of the card.
		It("allocates VF .2 to a user pod requesting one VF in the test namespace", func() {
			pod := DeployVfPodAndExpectVfSuffix(ctx, k8sClientset, spyreV2Client,
				"cardmgmt-user-vf", testNamespace, targetNodeName, nil, nil, ".2")
			DeletePod(ctx, k8sClientset, pod)
		})

	})

	Context("Pod deployment", Ordered, func() {

		DescribeTable("deploy/delete single pod",
			func(resourceNameFunc func() string, quantityGet func() int, expectedAllocatedDevicesFuc func() []string, expectedPodPhase v1.PodPhase) {
				resourceName := resourceNameFunc()
				quantity := quantityGet()
				expectedAllocatedDevices := expectedAllocatedDevicesFuc()

				tc := TestCase{
					Prefix:        petname.Generate(2, "-") + "-single",
					TestNamespace: testNamespace,
					ResourceName:  resourceName,
					Quantity:      int64(quantity),
					NodeName:      targetNodeName,
				}
				tc.TestSinglePod(ctx, k8sClientset, spyreV2Client, expectedAllocatedDevices, expectedPodPhase)
			},
			Entry("no allocation - request all spyre_pf", func() string { return spyrePf }, getNumDevices, getHealthyDeviceList, v1.PodRunning),
			Entry("no allocation - request specific pf", func() string { return specificPf }, getSingleDeviceCount, func() []string { return specificDeviceList }, v1.PodRunning),
		)

		DescribeTable("check file preparation", func(resourceNameFunc func() string, expectedTopologyFile bool) {
			resourceName := resourceNameFunc()
			if !testConfig.DevicePluginInit.Enabled && strings.Contains(resourceName, "tier") {
				Skip("Require Topology while init container is not provided")
			}
			if !testConfig.DevicePluginInit.Enabled {
				expectedTopologyFile = false
			}
			commonPaths := []string{
				"/etc/aiu/senlib_config.json",
				"/etc/aiu/resource_pool",
			}
			var expectedPaths []string
			if expectedTopologyFile {
				expectedPaths = make([]string, 0, len(commonPaths)+1)
				expectedPaths = append(expectedPaths, "/etc/aiu/topo.json")
			} else {
				expectedPaths = make([]string, 0, len(commonPaths))
			}
			expectedPaths = append(expectedPaths, commonPaths...)

			By("creating pod to list files")
			pod := BuildPodListFiles("test-config", "default", resourceName, expectedPaths, targetNodeName, true)
			_, err := k8sClientset.CoreV1().Pods(pod.Namespace).Create(ctx, pod, metav1.CreateOptions{})
			Expect(err).To(BeNil())
			By("waiting for pod running")
			WaitForPodRunning(ctx, k8sClientset, pod)
			By("testing files must found")
			CheckPodListFilesLog(ctx, k8sClientset, pod, expectedTopologyFile, false)
			By("deleting pod")
			DeletePod(ctx, k8sClientset, pod)
		},
			Entry("must not have topology file when request spyre_pf", func() string { return spyrePf }, false),
			Entry("must not have topology file when specific pf", func() string { return specificPf }, false),
			Entry("must have topology file when request tier0 pf", func() string { return tier0Pf }, true),
		)

		DescribeTable("deploy/delete mixed resource pods (two types, full resource allocation)",
			func(requestsFunc func() map[ResourceRequest]int, requireTopo bool, restartPolicy v1.RestartPolicy, expectedPodPhase map[v1.PodPhase]int) {
				if !testConfig.DevicePluginInit.Enabled && requireTopo {
					Skip("Require Topology while init container is not provided")
				}
				requests := requestsFunc()
				tc := MixedResourceTestCase{
					Prefix:        petname.Generate(2, "-") + "-mixed",
					TestNamespace: testNamespace,
					Requests:      requests,
					RestartPolicy: restartPolicy,
					NodeName:      targetNodeName,
				}
				testPods := tc.TestDeployPods(ctx, k8sClientset, spyreV2Client, expectedPodPhase)
				for expectedPodPhase[v1.PodRunning] > 0 {
					testPods, expectedPodPhase = tc.DeleteRunningPodAndExpectPendingRunIfExists(ctx, k8sClientset, spyreV2Client, testPods, expectedPodPhase)
				}
			},
			Entry("spyre_pf, tier0", func() map[ResourceRequest]int {
				return map[ResourceRequest]int{{ResourceName: spyrePf, Quantity: 8}: 1, {ResourceName: tier0Pf, Quantity: 4}: 1}
			}, true, v1.RestartPolicyOnFailure, map[v1.PodPhase]int{v1.PodRunning: 1, v1.PodPending: 1}),
			Entry("spyre_pf, per-device", func() map[ResourceRequest]int {
				return map[ResourceRequest]int{{ResourceName: spyrePf, Quantity: 8}: 1, {ResourceName: specificPf, Quantity: 1}: 1}
			}, false, v1.RestartPolicyOnFailure, map[v1.PodPhase]int{v1.PodRunning: 1, v1.PodPending: 1}),
			Entry("two per-devices", func() map[ResourceRequest]int {
				return map[ResourceRequest]int{{ResourceName: specificPf, Quantity: 1}: 1, {ResourceName: specificPf2, Quantity: 1}: 1}
			}, false, v1.RestartPolicyOnFailure, map[v1.PodPhase]int{v1.PodRunning: 2}),
			Entry("tier0 x 3", func() map[ResourceRequest]int {
				return map[ResourceRequest]int{{ResourceName: tier0Pf, Quantity: 4}: 3}
			}, true, v1.RestartPolicyOnFailure, map[v1.PodPhase]int{v1.PodRunning: 2, v1.PodPending: 1}),
		)
		DescribeTable("deploy/delete mixed resource deployments",
			func(requestsFunc func() map[ResourceRequest]int, requireTopo bool, restartPolicy v1.RestartPolicy, expectedPodPhase map[v1.PodPhase]int) {
				if !testConfig.DevicePluginInit.Enabled && requireTopo {
					Skip("Require Topology while init container is not provided")
				}
				requests := requestsFunc()
				tc := MixedResourceTestCase{
					Prefix:        petname.Generate(2, "-") + "-mixed",
					TestNamespace: testNamespace,
					Requests:      requests,
					RestartPolicy: restartPolicy,
					NodeName:      targetNodeName,
				}
				testDeploys := tc.TestDeploys(ctx, k8sClientset, spyreV2Client, expectedPodPhase)
				for expectedPodPhase[v1.PodRunning] > 0 {
					testDeploys, expectedPodPhase = tc.DeleteRunningDeployAndExpectPendingRunIfExists(ctx, k8sClientset, spyreV2Client, testDeploys, expectedPodPhase)
				}
				WaitUntilNoPod(ctx, k8sClientset, spyreV2Client, testNamespace, targetNodeName)
			},
			Entry("spyre_pf, tier0", func() map[ResourceRequest]int {
				return map[ResourceRequest]int{{ResourceName: spyrePf, Quantity: 8}: 1, {ResourceName: tier0Pf, Quantity: 4}: 1}
			}, true, v1.RestartPolicyOnFailure, map[v1.PodPhase]int{v1.PodRunning: 1, v1.PodPending: 1}),
			Entry("spyre_pf, per-device", func() map[ResourceRequest]int {
				return map[ResourceRequest]int{{ResourceName: spyrePf, Quantity: 8}: 1, {ResourceName: specificPf, Quantity: 1}: 1}
			}, false, v1.RestartPolicyOnFailure, map[v1.PodPhase]int{v1.PodRunning: 1, v1.PodPending: 1}),
			Entry("two per-devices", func() map[ResourceRequest]int {
				return map[ResourceRequest]int{{ResourceName: specificPf, Quantity: 1}: 1, {ResourceName: specificPf2, Quantity: 1}: 1}
			}, false, v1.RestartPolicyOnFailure, map[v1.PodPhase]int{v1.PodRunning: 2}),
			Entry("tier0 x 3", func() map[ResourceRequest]int {
				return map[ResourceRequest]int{{ResourceName: tier0Pf, Quantity: 4}: 3}
			}, true, v1.RestartPolicyOnFailure, map[v1.PodPhase]int{v1.PodRunning: 2, v1.PodPending: 1}),
			Entry("tier0 x 5", func() map[ResourceRequest]int {
				return map[ResourceRequest]int{{ResourceName: tier0Pf, Quantity: 4}: 5}
			}, true, v1.RestartPolicyOnFailure, map[v1.PodPhase]int{v1.PodRunning: 2, v1.PodPending: 3}),
		)

		DescribeTable("deploy/delete multiple pods with the same resource requests in scale",
			func(resourceName string, quantity int, n int, expectedPodPhase map[v1.PodPhase]int) {
				if !testConfig.DevicePluginInit.Enabled && strings.Contains(resourceName, "tier") {
					Skip("Require Topology while init container is not provided")
				}
				tc := TestCase{
					Prefix:        petname.Generate(2, "-") + "-multipod",
					TestNamespace: testNamespace,
					ResourceName:  resourceName,
					Quantity:      int64(quantity),
					NodeName:      targetNodeName,
				}
				tc.TestNSpyrePfPod(ctx, k8sClientset, spyreV2Client, n, expectedPodPhase)
			},
			Entry("no allocation - request 8 spyre_pf", spyrePf, 1, 8, map[v1.PodPhase]int{v1.PodRunning: 8}),
			Entry("no allocation - request 9 spyre_pf", spyrePf, 1, 9, map[v1.PodPhase]int{v1.PodRunning: 8, v1.PodPending: 1}),
			Entry("no allocation - request 50 spyre_pf", spyrePf, 1, 50, map[v1.PodPhase]int{v1.PodRunning: 8, v1.PodPending: 42}),
			Entry("no allocation - request tier0 x 3", tier0Pf, 4, 3, map[v1.PodPhase]int{v1.PodRunning: 2, v1.PodPending: 1}),
		)
		DescribeTable("deploy/delete multiple deployments with the same resource requests in scale",
			func(resourceName string, quantity int, n int, expectedPodPhase map[v1.PodPhase]int) {
				if !testConfig.DevicePluginInit.Enabled && strings.Contains(resourceName, "tier") {
					Skip("Require Topology while init container is not provided")
				}
				tc := TestCase{
					Prefix:        petname.Generate(2, "-") + "-multideploy",
					TestNamespace: testNamespace,
					ResourceName:  resourceName,
					Quantity:      int64(quantity),
					NodeName:      targetNodeName,
				}
				expectedAllocatedDevice := expectedPodPhase[v1.PodRunning] * quantity
				deploys := tc.TestNSpyrePfDeployment(ctx, k8sClientset, spyreV2Client, n, expectedPodPhase, expectedAllocatedDevice)
				tc.DeleteNDeployments(ctx, k8sClientset, spyreV2Client, deploys, 0)
				WaitUntilNoPod(ctx, k8sClientset, spyreV2Client, testNamespace, targetNodeName)
			},
			Entry("no allocation - request 8 spyre_pf", spyrePf, 1, 8, map[v1.PodPhase]int{v1.PodRunning: 8}),
			Entry("no allocation - request 9 spyre_pf", spyrePf, 1, 9, map[v1.PodPhase]int{v1.PodRunning: 8, v1.PodPending: 1}),
			Entry("no allocation - request 50 spyre_pf", spyrePf, 1, 50, map[v1.PodPhase]int{v1.PodRunning: 8, v1.PodPending: 42}),
			Entry("no allocation - request tier0 x 10", tier0Pf, 4, 10, map[v1.PodPhase]int{v1.PodRunning: 2, v1.PodPending: 8}),
		)

		It("can have a pod running after pending when the existing pod is released", func() {
			ts := NewTestStep("pend-to-run", testNamespace, k8sClientset, spyreV2Client, targetNodeName)
			By("deploying first deployment spyre_pf: 1")
			step1 := ts.Deploy(ctx, spyrePf, 1, 1, map[v1.PodPhase]int{v1.PodRunning: 1}, 1)
			By("deploying second deployment spyre_pf: 7")
			step2 := ts.Deploy(ctx, spyrePf, 7, 1, map[v1.PodPhase]int{v1.PodRunning: 2}, 8)
			By("deploying third deployment spyre_pf: 1")
			step3 := ts.Deploy(ctx, spyrePf, 1, 1, map[v1.PodPhase]int{v1.PodRunning: 2, v1.PodPending: 1}, 8)
			By("deleting first deployment")
			ts.Delete(ctx, step1, map[v1.PodPhase]int{v1.PodRunning: 2}, 8)
			By("deleting second deployment")
			ts.Delete(ctx, step2, map[v1.PodPhase]int{v1.PodRunning: 1}, 1)
			By("deleting third deployment")
			ts.Delete(ctx, step3, map[v1.PodPhase]int{}, 0)
		})

		It("can gradually allocate 25 Spyres", func() {
			commonAllocationTestCase(ctx, testNamespace, true)
		})
	})

	Context("Health checker", Ordered, func() {
		ctx := context.Background()
		pseudoPFDeviceCardNum := 8
		goodPFNum := 7
		var badCards []string

		BeforeAll(func() {
			if nodeArchitecture == "s390x" {
				badCards = []string{"0000:41:00.0", "0008:00:00.0"}
			} else {
				badCards = []string{"0000:41:00.0"}
			}
			By("enabling health checker in the cluster policy")
			clusterPolicy := &spyrev1alpha1.SpyreClusterPolicy{}
			err := spyreV2Client.Get(ctx,
				client.ObjectKey{Namespace: metav1.NamespaceAll, Name: ClusterPolicyName}, clusterPolicy)
			Expect(err).To(BeNil())
			clusterPolicy.Spec.HealthChecker.Enabled = true
			clusterPolicy.Spec.HealthChecker.EnabledReporters = "log"
			debugLevel := "debug"
			clusterPolicy.Spec.LogLevel = &debugLevel
			clusterPolicy.Spec.HealthChecker.NodeSelector = map[string]string{"kubernetes.io/hostname": targetNodeName}
			UpdateClusterPolicy(ctx, spyreV2Client, k8sClientset, clusterPolicy, len(nodeNames), spyrev1alpha1.Ready)
		})

		It("device plugin can update pseudo device health from health checker", func() {
			if !testConfig.PseudoDeviceMode {
				Skip("only available for pseudo device mode")
			}
			Eventually(func(g Gomega) {
				spyrens, err := GetSpyreNodeState(ctx, spyreV2Client, targetNodeName)
				g.Expect(err).To(BeNil())
				g.Expect(spyrens.Spec.SpyreInterfaces).To(HaveLen(pseudoPFDeviceCardNum))
				for _, device := range spyrens.Spec.SpyreInterfaces {
					if slices.Contains(badCards, device.PciAddress) {
						g.Expect(device.Health).To(Equal(spyrev1alpha1.SpyreUnhealthy))
					} else {
						g.Expect(device.Health).To(Equal(spyrev1alpha1.SpyreHealthy))
					}
				}
				g.Expect(spyrens.Status.Conditions).To(HaveLen(1))
				Expect(spyrens.Status.Conditions[0].Status).To(BeEquivalentTo(metav1.ConditionFalse))

				By("Checking UnhealthyDevices")
				numUnhealthy := len(badCards)
				Expect(spyrens.Status.UnhealthyDevices).To(HaveLen(numUnhealthy))
				// Check uniqueness
				foundUnhealthy := make(map[string]bool, 0)
				for _, unhealthyDevice := range spyrens.Status.UnhealthyDevices {
					if slices.Contains(badCards, unhealthyDevice.ID) {
						foundUnhealthy[unhealthyDevice.ID] = true
					}
				}
				Expect(foundUnhealthy).To(HaveLen(numUnhealthy))
			}).WithTimeout(300 * time.Second).WithPolling(10 * time.Second).Should(Succeed())
		})

		It("can allocate good cards", func() {
			if !testConfig.PseudoDeviceMode {
				Skip("only available for pseudo device mode")
			}
			tc := TestCase{
				Prefix:        petname.Generate(2, "-") + "-single",
				TestNamespace: testNamespace,
				ResourceName:  spyrePf,
				Quantity:      int64(goodPFNum),
				NodeName:      targetNodeName,
			}
			goodCards := []string{}
			for _, card := range allDeviceList {
				if !slices.Contains(badCards, card) {
					goodCards = append(goodCards, card)
				}
			}
			tc.TestSinglePod(ctx, k8sClientset, spyreV2Client, goodCards, v1.PodRunning)
		})

		It("must not allocate bad cards", func() {
			if !testConfig.PseudoDeviceMode {
				Skip("only available for pseudo device mode")
			}
			tc := TestCase{
				Prefix:        petname.Generate(2, "-") + "-single",
				TestNamespace: testNamespace,
				ResourceName:  spyrePf,
				Quantity:      int64(goodPFNum),
				NodeName:      targetNodeName,
			}
			tc.TestSinglePod(ctx, k8sClientset, spyreV2Client, []string{}, v1.PodPending)
		})

		It("reports spyre_device_state metric on the metrics endpoint", func() {
			By("fetching metrics from the health-checker service")
			body := FetchHealthCheckerMetrics(ctx, k8sClientset)
			By("checking spyre_device_state key is present")
			Expect(body).To(ContainSubstring("spyre_device_state"))
		})

		It("keeps the entries of the health override ConfigMap and puts its _README back when the operator reconciles", func() {
			// The entry is for a node that does not exist, so no health is overridden: only the ConfigMap is exercised.
			const entryKey, entryValue = "e2e-test-node", "unhealthy"
			cmClient := k8sClientset.CoreV1().ConfigMaps(OperatorNamespace)

			By("adding an entry and removing the _README, as an administrator can")
			err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
				cm, err := cmClient.Get(ctx, spyreconst.HealthOverrideConfigName, metav1.GetOptions{})
				if err != nil {
					return err //nolint:wrapcheck
				}
				delete(cm.Data, "_README")
				cm.Data[entryKey] = entryValue
				_, err = cmClient.Update(ctx, cm, metav1.UpdateOptions{})
				return err //nolint:wrapcheck
			})
			Expect(err).To(BeNil())

			By("making the operator reconcile: updating the policy without a change sets its state to not ready and back")
			clusterPolicy := &spyrev1alpha1.SpyreClusterPolicy{}
			err = spyreV2Client.Get(ctx,
				client.ObjectKey{Namespace: metav1.NamespaceAll, Name: ClusterPolicyName}, clusterPolicy)
			Expect(err).To(BeNil())
			UpdateClusterPolicy(ctx, spyreV2Client, k8sClientset, clusterPolicy, len(nodeNames), spyrev1alpha1.Ready)

			By("checking that the operator put the _README back and left the entry alone")
			// Only a reconcile can put the _README back, so this also shows that one ran after the change above.
			Eventually(func(g Gomega) {
				cm, err := cmClient.Get(ctx, spyreconst.HealthOverrideConfigName, metav1.GetOptions{})
				g.Expect(err).To(BeNil())
				g.Expect(cm.Data).To(HaveKey("_README"))
				g.Expect(cm.Data).To(HaveKeyWithValue(entryKey, entryValue))
				g.Expect(cm.OwnerReferences).To(HaveLen(1))
				g.Expect(cm.OwnerReferences[0].Kind).To(Equal("SpyreClusterPolicy"))
			}).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
			// the ConfigMap is deleted with the health checker when this context ends, which removes the entry
		})

		It("runs ras-watcher test pod and health checker detects card 0000:40:00.0 as unhealthy", func() {
			if !testConfig.PseudoDeviceMode {
				Skip("only available for pseudo device mode")
			}
			rasWatcherBadCard := "0000:40:00.0"
			rasWatcherPodName := "ras-watcher-test"

			By("enabling default mode")
			enabledModes := DefaultModes()
			UpdateModes(ctx, spyreV2Client, k8sClientset, len(nodeNames), enabledModes, testConfig.PseudoDeviceMode, spyrev1alpha1.Ready)

			By("deploying ras-watcher test pod with failing card " + rasWatcherBadCard)
			rasWatcherPod := BuildPod(rasWatcherPodName, testNamespace, "ibm.com/spyre_pf_0000_40_00.0", 1, targetNodeName, true)
			rasWatcherPod.Spec.RestartPolicy = v1.RestartPolicyNever
			rasWatcherPod.Spec.Containers[0].Args = []string{
				`echo ' INFO 03.08.2026 14:24:30.833658 [              pf_interface.cpp: 192] Reusing PfInterface for SEN:VFIO:TYPE1:0000:40:00.0, usage = 2'` + "\n" +
					`echo ' ERRR 03.08.2026 14:25:26.392028 [  response_block_interface.cpp: 181] Exceeded max iterations waiting for a response block.  Executing LX logout'` + "\n" +
					`echo 'C++ exception with description "{"action":"reset","category":"hardware","name":"RAS::CBRB::ResponseTimeout","severity":"ERROR","type":"runtime_error"}" thrown in the test body.'` + "\n" +
					`echo '[  FAILED  ] XXXXX.Open'` + "\n" +
					`exit 1`,
			}
			_, err := k8sClientset.CoreV1().Pods(testNamespace).Create(ctx, rasWatcherPod, metav1.CreateOptions{})
			Expect(err).To(BeNil())

			By("waiting for ras-watcher test pod to reach Failed phase")
			Eventually(func(g Gomega) {
				pod, err := k8sClientset.CoreV1().Pods(testNamespace).Get(ctx, rasWatcherPodName, metav1.GetOptions{})
				g.Expect(err).To(BeNil())
				g.Expect(pod.Status.Phase).To(Equal(v1.PodFailed))
			}).WithTimeout(5 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())

			By("waiting for health checker to detect " + rasWatcherBadCard + " as unhealthy")
			Eventually(func(g Gomega) {
				spyrens, err := GetSpyreNodeState(ctx, spyreV2Client, targetNodeName)
				g.Expect(err).To(BeNil())
				found := false
				for _, unhealthyDevice := range spyrens.Status.UnhealthyDevices {
					if unhealthyDevice.ID == rasWatcherBadCard {
						found = true
						break
					}
				}
				g.Expect(found).To(BeTrue(), "expected %s to appear in UnhealthyDevices", rasWatcherBadCard)
				for _, device := range spyrens.Spec.SpyreInterfaces {
					if device.PciAddress == rasWatcherBadCard {
						g.Expect(device.Health).To(Equal(spyrev1alpha1.SpyreUnhealthy))
					}
				}
			}).WithTimeout(300 * time.Second).WithPolling(10 * time.Second).Should(Succeed())

			By("cleaning up ras-watcher test pod")
			err = k8sClientset.CoreV1().Pods(testNamespace).Delete(ctx, rasWatcherPodName, metav1.DeleteOptions{})
			Expect(err).To(BeNil())
			Eventually(func(g Gomega) {
				_, err := k8sClientset.CoreV1().Pods(testNamespace).Get(ctx, rasWatcherPodName, metav1.GetOptions{})
				g.Expect(errors.IsNotFound(err)).To(BeTrue())
			}).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())

			By("must not allocate bad card 0000:40:00.0 detected by RAS watcher")
			// With 0000:40:00.0 unhealthy (detected by RAS watcher), requesting all
			// goodPFNum cards must stay Pending because the bad card is excluded.
			tc := TestCase{
				Prefix:        petname.Generate(2, "-") + "-ras-bad",
				TestNamespace: testNamespace,
				ResourceName:  spyrePf,
				Quantity:      int64(goodPFNum),
				NodeName:      targetNodeName,
			}
			tc.TestSinglePod(ctx, k8sClientset, spyreV2Client, []string{}, v1.PodPending)
		})

		AfterAll(func() {
			By("disabling health checker in the cluster policy")
			clusterPolicy := &spyrev1alpha1.SpyreClusterPolicy{}
			err := spyreV2Client.Get(ctx, client.ObjectKey{Namespace: metav1.NamespaceAll, Name: ClusterPolicyName}, clusterPolicy)
			Expect(err).To(BeNil())
			clusterPolicy.Spec.HealthChecker.Enabled = false
			clusterPolicy.Spec.HealthChecker.EnabledReporters = ""
			infoLevel := "info"
			clusterPolicy.Spec.LogLevel = &infoLevel
			UpdateClusterPolicy(ctx, spyreV2Client, k8sClientset, clusterPolicy, len(nodeNames), spyrev1alpha1.Ready)
		})
	})

	Context("Metric exporter", Ordered, func() {
		ctx := context.Background()
		mockUserContainer := "app"
		getMetricsKeyFuncs := []func(namespace, name, nodeName string) string{
			AllocationMetricLabels, PowerMetricLabels,
		}

		BeforeAll(func() {
			if nodeArchitecture != "amd64" {
				Skip("Metric exporter test only runs on amd64")
			}
			By("enabling metric exporter in the cluster policy")
			clusterPolicy := &spyrev1alpha1.SpyreClusterPolicy{}
			err := spyreV2Client.Get(ctx,
				client.ObjectKey{Namespace: metav1.NamespaceAll, Name: ClusterPolicyName}, clusterPolicy)
			Expect(err).To(BeNil())
			clusterPolicy.Spec.MetricsExporter.Enabled = true
			clusterPolicy.Spec.MetricsExporter.NodeSelector = map[string]string{"kubernetes.io/hostname": targetNodeName}
			clusterPolicy.Spec.MetricsExporter.MetricsPath = "/data" // where the metrics file is copied by mock user.
			UpdateClusterPolicy(ctx, spyreV2Client, k8sClientset, clusterPolicy, len(nodeNames), spyrev1alpha1.Ready)
		})

		DescribeTable("Get metrics", func(podName string, numOfSpyre int64) {
			exporterPort := GetExporterPort(ctx, k8sClientset)
			p := BuildMockUserPod(exporterPort, testConfig, podName, OperatorNamespace, numOfSpyre, targetNodeName)
			_ = k8sClientset.CoreV1().Pods(p.Namespace).Delete(ctx, podName, metav1.DeleteOptions{})
			By("creating pod")
			_, err := k8sClientset.CoreV1().Pods(p.Namespace).Create(ctx, p, metav1.CreateOptions{})
			Expect(err).To(BeNil())
			By("waiting for pod to be running")
			WaitForPodRunning(ctx, k8sClientset, p)
			By("checking pod log")
			WaitForKeywordInPodLog(ctx, k8sClientset, p, mockUserContainer, getMetricsKeyFuncs, targetNodeName)
			By("deleting pod")
			err = k8sClientset.CoreV1().Pods(p.Namespace).Delete(ctx, podName, metav1.DeleteOptions{})
			Expect(err).To(BeNil())
		},
			Entry("single Spyre", "single-spyre-metric", singleNumOfSpyre),
			Entry("multi Spyre", "multi-spyre-metrics", twoNumOfSpyre),
		)

		It("pod metrics can be deleted", func() {
			By("deploying first pod")
			firstPodName := "first-pod"
			secondPodName := "second-pod"
			exporterPort := GetExporterPort(ctx, k8sClientset)
			firstPod := BuildMockUserPod(exporterPort, testConfig, firstPodName, OperatorNamespace, singleNumOfSpyre, targetNodeName)
			secondPod := BuildMockUserPod(exporterPort, testConfig, secondPodName, OperatorNamespace, singleNumOfSpyre, targetNodeName)
			_ = k8sClientset.CoreV1().Pods(firstPod.Namespace).Delete(ctx, firstPodName, metav1.DeleteOptions{})
			_ = k8sClientset.CoreV1().Pods(secondPod.Namespace).Delete(ctx, secondPodName, metav1.DeleteOptions{})
			By("creating and validating first pod's metrics")
			_, err := k8sClientset.CoreV1().Pods(firstPod.Namespace).Create(ctx, firstPod, metav1.CreateOptions{})
			Expect(err).To(BeNil())
			WaitForPodRunning(ctx, k8sClientset, firstPod)
			WaitForKeywordInPodLog(ctx, k8sClientset, firstPod, mockUserContainer, getMetricsKeyFuncs, targetNodeName)
			By("deleting first pod")
			err = k8sClientset.CoreV1().Pods(firstPod.Namespace).Delete(ctx, firstPodName, metav1.DeleteOptions{})
			Expect(err).To(BeNil())
			By("creating and validating second pod's metrics")
			_, err = k8sClientset.CoreV1().Pods(secondPod.Namespace).Create(ctx, secondPod, metav1.CreateOptions{})
			Expect(err).To(BeNil())
			WaitForPodRunning(ctx, k8sClientset, secondPod)
			WaitForKeywordInPodLog(ctx, k8sClientset, secondPod, mockUserContainer, getMetricsKeyFuncs, targetNodeName)
			By("checking deleted pod's metrics should not found")
			bufStr, err := GetPodLog(ctx, k8sClientset, mockUserContainer, *secondPod)
			Expect(err).To(BeNil())
			keyword := AllocationMetricLabels(firstPod.Namespace, firstPodName, targetNodeName)
			index := strings.Index(bufStr, keyword)
			Expect(index).Should(BeNumerically("<", 0))
			By("deleting second pod")
			err = k8sClientset.CoreV1().Pods(secondPod.Namespace).Delete(ctx, secondPodName, metav1.DeleteOptions{})
			Expect(err).To(BeNil())
		})

		AfterAll(func() {
			By("disabling metric exporter in the cluster policy")
			clusterPolicy := &spyrev1alpha1.SpyreClusterPolicy{}
			err := spyreV2Client.Get(ctx, client.ObjectKey{Namespace: metav1.NamespaceAll, Name: ClusterPolicyName}, clusterPolicy)
			Expect(err).To(BeNil())
			clusterPolicy.Spec.MetricsExporter.Enabled = false
			UpdateClusterPolicy(ctx, spyreV2Client, k8sClientset, clusterPolicy, len(nodeNames), spyrev1alpha1.Ready)
		})
	})

	Context("Pod validator", Ordered, func() {
		podName := "test-validator"

		BeforeAll(func() {
			By("enabling pod validator in the cluster policy")
			clusterPolicy := &spyrev1alpha1.SpyreClusterPolicy{}
			err := spyreV2Client.Get(ctx,
				client.ObjectKey{Namespace: metav1.NamespaceAll, Name: ClusterPolicyName}, clusterPolicy)
			Expect(err).To(BeNil())
			clusterPolicy.Spec.PodValidator.Enabled = true
			UpdateClusterPolicy(ctx, spyreV2Client, k8sClientset, clusterPolicy, len(nodeNames), spyrev1alpha1.Ready)
		})

		It("must allow valid pod creation", func() {
			p := BuildPod(podName, testNamespace, spyrePf, singleNumOfSpyre, targetNodeName, true)
			By("creating pod")
			_, err := k8sClientset.CoreV1().Pods(p.Namespace).Create(ctx, p, metav1.CreateOptions{})
			Expect(err).To(BeNil())
			By("waiting for pod to be running")
			WaitForPodRunning(ctx, k8sClientset, p)
			By("deleting pod")
			err = k8sClientset.CoreV1().Pods(p.Namespace).Delete(ctx, podName, metav1.DeleteOptions{})
			Expect(err).To(BeNil())
		})

		It("must deny invalid pod creation (wrong schedulerName)", func() {
			p := BuildPod(podName, testNamespace, spyrePf, singleNumOfSpyre, targetNodeName, false)
			By("creating pod")
			_, err := k8sClientset.CoreV1().Pods(p.Namespace).Create(ctx, p, metav1.CreateOptions{})
			Expect(err).NotTo(BeNil())
		})

		AfterAll(func() {
			By("disabling pod validator in the cluster policy")
			clusterPolicy := &spyrev1alpha1.SpyreClusterPolicy{}
			err := spyreV2Client.Get(ctx, client.ObjectKey{Namespace: metav1.NamespaceAll, Name: ClusterPolicyName}, clusterPolicy)
			Expect(err).To(BeNil())
			clusterPolicy.Spec.PodValidator.Enabled = false
			UpdateClusterPolicy(ctx, spyreV2Client, k8sClientset, clusterPolicy, len(nodeNames), spyrev1alpha1.Ready)
		})
	})

	Context("DRA Driver", Ordered, func() {
		testClaimName := "test-claim-template"
		testPodName := "test-pod-with-claim"
		var productId string
		var pciAddress string
		var pciFunctionIndex int64
		numaMap := map[string]string{}
		tier0GroupMap := map[string]string{}
		var originalSpec spyrev1alpha1.SpyreClusterPolicySpec

		AfterAll(func() {
			clusterPolicy := &spyrev1alpha1.SpyreClusterPolicy{}
			err := spyreV2Client.Get(ctx,
				client.ObjectKey{Namespace: metav1.NamespaceAll, Name: ClusterPolicyName}, clusterPolicy)
			Expect(err).To(BeNil())
			clusterPolicy.Spec = originalSpec
			UpdateClusterPolicy(ctx, spyreV2Client, k8sClientset, clusterPolicy, len(nodeNames), spyrev1alpha1.Ready)
		})

		BeforeAll(func() {
			By("ensuring all pods are deleted")
			WaitUntilNoPod(ctx, k8sClientset, spyreV2Client, testNamespace, targetNodeName)
			By("enabling dra-driver")
			clusterPolicy := &spyrev1alpha1.SpyreClusterPolicy{}
			err := spyreV2Client.Get(ctx,
				client.ObjectKey{Namespace: metav1.NamespaceAll, Name: ClusterPolicyName}, clusterPolicy)
			Expect(err).To(BeNil())
			originalSpec = clusterPolicy.Spec
			EnableDRADriver(testConfig, clusterPolicy)
			UpdateClusterPolicy(ctx, spyreV2Client, k8sClientset, clusterPolicy, len(nodeNames), spyrev1alpha1.Ready)
			By("getting resourceslices")
			rs := ListResourceSlices(ctx, k8sClientset)
			Expect(len(rs)).To(BeNumerically(">", 0))
			found := false
			productId = PfProductId
			for _, rsi := range rs {
				if *rsi.Spec.NodeName == targetNodeName {
					Expect(len(rsi.Spec.Devices)).To(BeNumerically(">", 1))
					// prefer PF as a reference device since pseudo VFs may have pciFunctionIndex 0
					refDevice := rsi.Spec.Devices[0]
					for _, d := range rsi.Spec.Devices {
						if *d.Attributes["productId"].StringValue == PfProductId {
							refDevice = d
							break
						}
					}
					productId = *refDevice.Attributes["productId"].StringValue
					pciAddress = *refDevice.Attributes["pciAddress"].StringValue
					pciFunctionIndex = *refDevice.Attributes["pciFunctionIndex"].IntValue
					for _, d := range rsi.Spec.Devices {
						addr := *d.Attributes["pciAddress"].StringValue
						numaMap[addr] = *d.Attributes["numaInfo"].StringValue
						if v, ok := d.Attributes["tier0Group"]; ok && v.StringValue != nil {
							tier0GroupMap[addr] = *v.StringValue
						}
					}
					found = true
					break
				}
			}
			Expect(found).To(BeTrue(), "resourceslices must contain at least one devices")
		})

		AfterEach(func() {
			DeletePodWithData(ctx, k8sClientset, &PodTemplateData{
				Name:      testPodName,
				Namespace: testNamespace,
			})
			DeleteResourceClaimTemplate(ctx, k8sClientset, testClaimName, testNamespace)
			By("waiting for all resource claims to be released")
			Eventually(func(g Gomega) {
				claims := ListResourceClaims(ctx, k8sClientset, testNamespace)
				g.Expect(claims).To(BeEmpty())
			}).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
		})

		// Entry parameters are evaluated at tree construction, before BeforeAll sets productId etc.
		// Pass a builder function so that the template data is resolved when the spec runs.
		DescribeTable("single-pod allocation", func(buildTemplateData func() ResourceClaimTemplateData) {
			templateData := buildTemplateData()
			By("deploying resourceclaimtemplate")
			BuildResourceClaimTemplate(ctx, dynClient, discoClient, &templateData)
			BuildPodWithClaim(ctx, dynClient, discoClient, &PodTemplateData{
				Name:      testPodName,
				Namespace: testNamespace,
				Image:     Ubi9MicroTestImage,
				Arg0:      PrintSenlibConfig,
			}, testClaimName)
			By("waiting for pod running")
			pod, err := k8sClientset.CoreV1().Pods(testNamespace).Get(ctx, testPodName, metav1.GetOptions{})
			Expect(err).To(BeNil())
			WaitForPodRunning(ctx, k8sClientset, pod)
			allocatedAddrs := CheckAndGetAllocationsFromPodLog(ctx, k8sClientset, testPodName, testNamespace)
			Expect(allocatedAddrs).To(HaveLen(templateData.Count))
			if templateData.PCIAddress != "" {
				Expect(allocatedAddrs).To(ContainElement(templateData.PCIAddress))
			}
			if templateData.MatchAttribute != "" {
				numa, found := numaMap[allocatedAddrs[0]]
				Expect(found).To(BeTrue())
				for _, addr := range allocatedAddrs[1:] {
					cmpNuma, found := numaMap[addr]
					Expect(found).To(BeTrue())
					Expect(cmpNuma).To(Equal(numa))
				}
			}
		},
			Entry("one device", func() ResourceClaimTemplateData {
				return ResourceClaimTemplateData{
					Name:            testClaimName,
					Namespace:       testNamespace,
					Count:           1,
					ProductId:       productId,
					DeviceClassName: DeviceClassNameForDevice(productId, pciFunctionIndex),
				}
			}),
			Entry("specific device", func() ResourceClaimTemplateData {
				return ResourceClaimTemplateData{
					Name:            testClaimName,
					Namespace:       testNamespace,
					Count:           1,
					PCIAddress:      pciAddress,
					DeviceClassName: DeviceClassNameForDevice(productId, pciFunctionIndex),
				}
			}),
			Entry("numa-aware devices", func() ResourceClaimTemplateData {
				return ResourceClaimTemplateData{
					Name:            testClaimName,
					Namespace:       testNamespace,
					Count:           2,
					ProductId:       productId,
					DeviceClassName: DeviceClassNameForDevice(productId, pciFunctionIndex),
					MatchAttribute:  "spyre.ibm.com/numaInfo",
				}
			}),
		)

		Context("restricted device classes", Ordered, func() {
			DescribeTable("cannot request managed device classes in user namespace",
				func(restrictedClass string) {
					By("attempting to create ResourceClaimTemplate with " + restrictedClass)
					templateData := ResourceClaimTemplateData{
						Name:            testClaimName,
						Namespace:       testNamespace,
						Count:           1,
						DeviceClassName: restrictedClass,
					}
					yamlData := YamlFromTemplate(ResourceClaimTemplate, templateData)
					_, err := CreateResourceFromYaml(ctx, dynClient, discoClient, testNamespace, yamlData)
					Expect(err).NotTo(BeNil(), "creating ResourceClaimTemplate with %s in namespace %s must be blocked", restrictedClass, testNamespace)
					Expect(err.Error()).To(ContainSubstring("The requested DeviceClass is restricted and cannot be used in this namespace."))

					By("attempting to create direct ResourceClaim with " + restrictedClass)
					claim := &resourcev1.ResourceClaim{
						ObjectMeta: metav1.ObjectMeta{
							Name:      testClaimName,
							Namespace: testNamespace,
						},
						Spec: resourcev1.ResourceClaimSpec{
							Devices: resourcev1.DeviceClaim{
								Requests: []resourcev1.DeviceRequest{
									{
										Name: "req-1",
										Exactly: &resourcev1.ExactDeviceRequest{
											DeviceClassName: restrictedClass,
										},
									},
								},
							},
						},
					}
					_, err = k8sClientset.ResourceV1().ResourceClaims(testNamespace).Create(ctx, claim, metav1.CreateOptions{})
					Expect(err).NotTo(BeNil(), "creating ResourceClaim with %s in namespace %s must be blocked", restrictedClass, testNamespace)
					Expect(err.Error()).To(ContainSubstring("The requested DeviceClass is restricted and cannot be used in this namespace."))
				},
				Entry("spyre-managed-pf", "spyre-managed-pf"),
				Entry("spyre-managed-vf", "spyre-managed-vf"),
			)
		})

		Context("tier allocation", Ordered, func() {
			// tier0GroupSize is the number of devices that share the same tier0Group value,
			// i.e. the size of one tier0 co-location group.
			var tier0GroupSize int

			BeforeAll(func() {
				if !testConfig.DevicePluginInit.Enabled {
					Skip("Require topology (init container) for tier allocation")
				}
				if len(tier0GroupMap) == 0 {
					Skip("No tier0Group attribute found in resourceslices")
				}
				// Count devices in the first tier0 group we encounter.
				groupCounts := map[string]int{}
				for _, g := range tier0GroupMap {
					groupCounts[g]++
				}
				for _, count := range groupCounts {
					tier0GroupSize = count
					break
				}
				By(fmt.Sprintf("found tier0 group size of %d devices", tier0GroupSize))
			})

			AfterEach(func() {
				DeletePodWithData(ctx, k8sClientset, &PodTemplateData{
					Name:      testPodName,
					Namespace: testNamespace,
				})
				DeleteResourceClaimTemplate(ctx, k8sClientset, testClaimName, testNamespace)
				By("waiting for all resource claims to be released")
				Eventually(func(g Gomega) {
					claims := ListResourceClaims(ctx, k8sClientset, testNamespace)
					g.Expect(claims).To(BeEmpty())
				}).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
			})

			It("cannot allocate more tier0 devices than fit in one group", func() {
				By(fmt.Sprintf("requesting %d tier0 devices (one more than the group size of %d)", tier0GroupSize+1, tier0GroupSize))
				templateData := ResourceClaimTemplateData{
					Name:            testClaimName,
					Namespace:       testNamespace,
					Count:           tier0GroupSize + 1,
					MatchAttribute:  Tier0GroupAttribute,
					DeviceClassName: DeviceClassNameForDevice(PfProductId, 0),
				}
				BuildResourceClaimTemplate(ctx, dynClient, discoClient, &templateData)
				BuildPodWithClaim(ctx, dynClient, discoClient, &PodTemplateData{
					Name:      testPodName,
					Namespace: testNamespace,
					Image:     Ubi9MicroTestImage,
				}, testClaimName)
				By("verifying pod stays Pending — no single tier0 group has enough devices")
				SimpleCheckPodPhases(ctx, k8sClientset,
					[]*PodTemplateData{{Name: testPodName, Namespace: testNamespace}},
					map[v1.PodPhase]int{v1.PodPending: 1})
			})

			It("can allocate devices within a single tier0 group", func() {
				By(fmt.Sprintf("requesting %d devices from the same tier0 group", tier0GroupSize))
				templateData := ResourceClaimTemplateData{
					Name:            testClaimName,
					Namespace:       testNamespace,
					Count:           tier0GroupSize,
					MatchAttribute:  Tier0GroupAttribute,
					DeviceClassName: DeviceClassNameForDevice(PfProductId, 0),
				}
				BuildResourceClaimTemplate(ctx, dynClient, discoClient, &templateData)
				BuildPodWithClaim(ctx, dynClient, discoClient, &PodTemplateData{
					Name:      testPodName,
					Namespace: testNamespace,
					Image:     Ubi9MicroTestImage,
					Arg0:      PrintSenlibConfig,
				}, testClaimName)
				By("waiting for pod running")
				pod, err := k8sClientset.CoreV1().Pods(testNamespace).Get(ctx, testPodName, metav1.GetOptions{})
				Expect(err).To(BeNil())
				WaitForPodRunning(ctx, k8sClientset, pod)
				allocatedAddrs := CheckAndGetAllocationsFromPodLog(ctx, k8sClientset, testPodName, testNamespace)
				Expect(allocatedAddrs).To(HaveLen(tier0GroupSize))
				By("verifying all allocated devices share the same tier0 group")
				refGroup, found := tier0GroupMap[allocatedAddrs[0]]
				Expect(found).To(BeTrue(), "expected tier0Group attribute for device %s", allocatedAddrs[0])
				for _, addr := range allocatedAddrs[1:] {
					grp, found := tier0GroupMap[addr]
					Expect(found).To(BeTrue(), "expected tier0Group attribute for device %s", addr)
					Expect(grp).To(Equal(refGroup))
				}
			})
		})

		// Verifies with a dummy card management image (ubi9-minimal running "tail -f /dev/null") that
		// the DRA driver allocates the ResourceClaim to the card management Pod when card management
		// is enabled. The single claim holds a managed-pf and a managed-vf request and must reach an
		// allocated state with all PF-count devices for each request (published 1:1 per card).
		Context("card management", Ordered, func() {
			BeforeAll(func() {
				if nodeArchitecture != "amd64" || !testConfig.PseudoDeviceMode {
					Skip("only available for pseudo device mode on amd64")
				}
				By("ensuring no leftover ResourceClaims in operator namespace")
				Eventually(func(g Gomega) {
					claims := ListResourceClaims(ctx, k8sClientset, OperatorNamespace)
					g.Expect(claims).To(BeEmpty())
				}).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
				if EnsureCardmgmtRegistrySecret(ctx, k8sClientset) {
					DeferCleanup(func() {
						DeleteCardmgmtRegistrySecret(ctx, k8sClientset)
					})
				}

				// The outer DRA Driver BeforeAll already set originalSpec; save our own
				// snapshot so DeferCleanup can restore it after this sub-context runs.
				clusterPolicy := &spyrev1alpha1.SpyreClusterPolicy{}
				err := spyreV2Client.Get(ctx,
					client.ObjectKey{Namespace: metav1.NamespaceAll, Name: ClusterPolicyName}, clusterPolicy)
				Expect(err).To(BeNil())
				savedSpec := *clusterPolicy.Spec.DeepCopy()
				DeferCleanup(func() {
					restored := &spyrev1alpha1.SpyreClusterPolicy{}
					err := spyreV2Client.Get(ctx,
						client.ObjectKey{Namespace: metav1.NamespaceAll, Name: ClusterPolicyName}, restored)
					Expect(err).To(BeNil())
					restored.Spec = savedSpec
					UpdateClusterPolicy(ctx, spyreV2Client, k8sClientset, restored, len(nodeNames), spyrev1alpha1.Ready)
				})

				By("ensuring the DRA driver is enabled and externalReservationMode is not enabled")
				Expect(clusterPolicy.Spec.DevicePlugin.Mode).To(Equal(spyrev1alpha1.DevicePluginModeDRA), "DRA driver must be enabled")
				Expect(clusterPolicy.ExperimentalModeEnabled(spyrev1alpha1.ReservationMode)).To(BeFalse(),
					"%s mode must not be enabled with the DRA driver", spyrev1alpha1.ReservationMode)

				By("enabling card management with dummy image (DRA driver already active)")
				EnableCardmgmtDummy(clusterPolicy, targetNodeName)
				UpdateClusterPolicy(ctx, spyreV2Client, k8sClientset, clusterPolicy, len(nodeNames), spyrev1alpha1.Ready)
			})

			It("allocates the managed-device ResourceClaim to the card management pod", func() {
				By("counting PF devices from ResourceSlices")
				nPf := 0
				for _, slice := range ListResourceSlices(ctx, k8sClientset) {
					if slice.Spec.NodeName == nil || *slice.Spec.NodeName != targetNodeName {
						continue
					}
					for _, d := range slice.Spec.Devices {
						pid, ok := d.Attributes["productId"]
						if !ok || pid.StringValue == nil {
							continue
						}
						if *pid.StringValue == PfProductId {
							nPf++
						}
					}
				}
				Expect(nPf).To(BeNumerically(">", 0), "no PF devices found in ResourceSlices for node %s", targetNodeName)
				By(fmt.Sprintf("found %d PF devices in ResourceSlices", nPf))

				By("waiting for the card management pod to be Running")
				cmLabel := spyreconst.CardManagementLabelKey + "=" + spyreconst.CardManagementLabelValue
				var cmPod v1.Pod
				Eventually(func(g Gomega) {
					pods := GetPodsWithLabels(ctx, k8sClientset, g, OperatorNamespace, cmLabel, targetNodeName)
					g.Expect(pods).To(HaveLen(1))
					g.Expect(pods[0].Status.Phase).To(Equal(v1.PodRunning))
					cmPod = pods[0]
				}).WithTimeout(5 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())

				// PF and VF are requested through one claim holding two requests.
				By("verifying the allocation results of the pod's ResourceClaim")
				Expect(cmPod.Status.ResourceClaimStatuses).To(HaveLen(1),
					"pod %s must have a single ResourceClaimStatus entry for the PF and VF claim", cmPod.Name)
				s := cmPod.Status.ResourceClaimStatuses[0]
				Expect(s.ResourceClaimName).NotTo(BeNil(),
					"ResourceClaimStatus %q of pod %s has no ResourceClaim", s.Name, cmPod.Name)
				claim, err := k8sClientset.ResourceV1().ResourceClaims(OperatorNamespace).Get(
					ctx, *s.ResourceClaimName, metav1.GetOptions{})
				Expect(err).To(BeNil())
				Expect(claim.Status.Allocation).NotTo(BeNil(),
					"ResourceClaim %s must be allocated", claim.Name)
				// Each request must have allocated exactly nPf devices
				// since managed PFs and VFs are published 1:1 per card.
				perRequest := map[string]int{}
				for _, r := range claim.Status.Allocation.Devices.Results {
					perRequest[r.Request]++
				}
				Expect(perRequest).To(HaveLen(2),
					"ResourceClaim %s must have allocation results for both requests", claim.Name)
				Expect(perRequest).To(HaveKeyWithValue(spyreconst.DRADeviceRequestManagedPf, nPf))
				Expect(perRequest).To(HaveKeyWithValue(spyreconst.DRADeviceRequestManagedVf, nPf))
			})
		})

		It("can gradually allocate 50 Spyres", func() {
			draAllocationTestCase(ctx, testNamespace, productId, pciFunctionIndex)
		})
	})

	// The DRA driver consumes the health checker (through the socket shared with the
	// device-plugins host directory) to publish the deviceState attribute,
	// and the DeviceClasses only select ONLINE devices.
	Context("DRA Driver with health checker", Ordered, func() {
		testClaimName := "test-health-claim-template"
		testPodName := "test-health-pod-with-claim"
		var originalSpec spyrev1alpha1.SpyreClusterPolicySpec

		BeforeAll(func() {
			By("ensuring all pods are deleted")
			WaitUntilNoPod(ctx, k8sClientset, spyreV2Client, testNamespace, targetNodeName)
			By("enabling dra-driver and health checker")
			clusterPolicy := &spyrev1alpha1.SpyreClusterPolicy{}
			err := spyreV2Client.Get(ctx,
				client.ObjectKey{Namespace: metav1.NamespaceAll, Name: ClusterPolicyName}, clusterPolicy)
			Expect(err).To(BeNil())
			originalSpec = clusterPolicy.Spec
			EnableDRADriver(testConfig, clusterPolicy)
			clusterPolicy.Spec.HealthChecker.Enabled = true
			UpdateClusterPolicy(ctx, spyreV2Client, k8sClientset, clusterPolicy, len(nodeNames), spyrev1alpha1.Ready)
			By("waiting for the health states to be published in resourceslices")
			Eventually(func(g Gomega) {
				states := ListDeviceStates(ctx, k8sClientset, targetNodeName, PfProductId)
				g.Expect(states).NotTo(BeEmpty())
				for addr, state := range states {
					g.Expect(state).To(BeElementOf(DeviceStateOnline, DeviceStateInError), "deviceState of %s", addr)
				}
				if testConfig.PseudoDeviceMode {
					// pseudo health checker always reports at least one bad card
					g.Expect(states).To(ContainElement(DeviceStateInError))
				}
			}).WithTimeout(5 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())
		})

		AfterAll(func() {
			clusterPolicy := &spyrev1alpha1.SpyreClusterPolicy{}
			err := spyreV2Client.Get(ctx,
				client.ObjectKey{Namespace: metav1.NamespaceAll, Name: ClusterPolicyName}, clusterPolicy)
			Expect(err).To(BeNil())
			clusterPolicy.Spec = originalSpec
			UpdateClusterPolicy(ctx, spyreV2Client, k8sClientset, clusterPolicy, len(nodeNames), spyrev1alpha1.Ready)
		})

		AfterEach(func() {
			DeletePodWithData(ctx, k8sClientset, &PodTemplateData{
				Name:      testPodName,
				Namespace: testNamespace,
			})
			DeleteResourceClaimTemplate(ctx, k8sClientset, testClaimName, testNamespace)
			By("waiting for all resource claims to be released")
			Eventually(func(g Gomega) {
				claims := ListResourceClaims(ctx, k8sClientset, testNamespace)
				g.Expect(claims).To(BeEmpty())
			}).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
		})

		It("must not allocate an unhealthy device", func() {
			unhealthy := ""
			for addr, state := range ListDeviceStates(ctx, k8sClientset, targetNodeName, PfProductId) {
				if state == DeviceStateInError {
					unhealthy = addr
					break
				}
			}
			if unhealthy == "" {
				Skip("no unhealthy device reported by the health checker")
			}
			By("requesting the unhealthy " + unhealthy)
			BuildResourceClaimTemplate(ctx, dynClient, discoClient, &ResourceClaimTemplateData{
				Name:            testClaimName,
				Namespace:       testNamespace,
				Count:           1,
				PCIAddress:      unhealthy,
				DeviceClassName: DeviceClassNameForDevice(PfProductId, 0),
			})
			BuildPodWithClaim(ctx, dynClient, discoClient, &PodTemplateData{
				Name:             testPodName,
				Namespace:        testNamespace,
				Image:            Ubi9MicroTestImage,
				NodeSelectorNode: targetNodeName,
			}, testClaimName)
			By("verifying pod stays Pending since the device is not ONLINE")
			SimpleCheckPodPhases(ctx, k8sClientset,
				[]*PodTemplateData{{Name: testPodName, Namespace: testNamespace}},
				map[v1.PodPhase]int{v1.PodPending: 1})
		})

		It("can allocate all healthy devices but no unhealthy one", func() {
			online := []string{}
			for addr, state := range ListDeviceStates(ctx, k8sClientset, targetNodeName, PfProductId) {
				if state == DeviceStateOnline {
					online = append(online, addr)
				}
			}
			Expect(online).NotTo(BeEmpty())
			By(fmt.Sprintf("requesting all %d healthy PFs", len(online)))
			BuildResourceClaimTemplate(ctx, dynClient, discoClient, &ResourceClaimTemplateData{
				Name:            testClaimName,
				Namespace:       testNamespace,
				Count:           len(online),
				ProductId:       PfProductId,
				DeviceClassName: DeviceClassNameForDevice(PfProductId, 0),
			})
			BuildPodWithClaim(ctx, dynClient, discoClient, &PodTemplateData{
				Name:             testPodName,
				Namespace:        testNamespace,
				Image:            Ubi9MicroTestImage,
				NodeSelectorNode: targetNodeName,
				Arg0:             PrintSenlibConfig,
			}, testClaimName)
			By("waiting for pod running")
			pod, err := k8sClientset.CoreV1().Pods(testNamespace).Get(ctx, testPodName, metav1.GetOptions{})
			Expect(err).To(BeNil())
			WaitForPodRunning(ctx, k8sClientset, pod)
			allocatedAddrs := CheckAndGetAllocationsFromPodLog(ctx, k8sClientset, testPodName, testNamespace)
			Expect(allocatedAddrs).To(ConsistOf(online))
		})

		It("can gradually allocate 50 Spyres on healthy devices only", func() {
			draAllocationTestCase(ctx, testNamespace, PfProductId, 0)
		})
	})

	// Same as "Metric exporter" but the mock user pod gets its Spyre devices from the DRA driver.
	Context("DRA Driver with metric exporter", Ordered, func() {
		testClaimName := "test-metric-claim-template"
		mockUserContainer := "app"
		getMetricsKeyFuncs := []func(namespace, name, nodeName string) string{
			AllocationMetricLabels, PowerMetricLabels,
		}
		var originalSpec spyrev1alpha1.SpyreClusterPolicySpec

		BeforeAll(func() {
			if nodeArchitecture != "amd64" {
				Skip("Metric exporter test only runs on amd64")
			}
			By("ensuring all pods are deleted")
			WaitUntilNoPod(ctx, k8sClientset, spyreV2Client, testNamespace, targetNodeName)
			By("enabling dra-driver and metric exporter")
			clusterPolicy := &spyrev1alpha1.SpyreClusterPolicy{}
			err := spyreV2Client.Get(ctx,
				client.ObjectKey{Namespace: metav1.NamespaceAll, Name: ClusterPolicyName}, clusterPolicy)
			Expect(err).To(BeNil())
			originalSpec = clusterPolicy.Spec
			EnableDRADriver(testConfig, clusterPolicy)
			clusterPolicy.Spec.MetricsExporter.Enabled = true
			clusterPolicy.Spec.MetricsExporter.NodeSelector = map[string]string{"kubernetes.io/hostname": targetNodeName}
			clusterPolicy.Spec.MetricsExporter.MetricsPath = "/data" // where the metrics file is copied by mock user.
			UpdateClusterPolicy(ctx, spyreV2Client, k8sClientset, clusterPolicy, len(nodeNames), spyrev1alpha1.Ready)
		})

		AfterAll(func() {
			clusterPolicy := &spyrev1alpha1.SpyreClusterPolicy{}
			err := spyreV2Client.Get(ctx,
				client.ObjectKey{Namespace: metav1.NamespaceAll, Name: ClusterPolicyName}, clusterPolicy)
			Expect(err).To(BeNil())
			clusterPolicy.Spec = originalSpec
			UpdateClusterPolicy(ctx, spyreV2Client, k8sClientset, clusterPolicy, len(nodeNames), spyrev1alpha1.Ready)
		})

		AfterEach(func() {
			DeleteResourceClaimTemplate(ctx, k8sClientset, testClaimName, OperatorNamespace)
			By("waiting for all resource claims to be released")
			Eventually(func(g Gomega) {
				claims := ListResourceClaims(ctx, k8sClientset, OperatorNamespace)
				g.Expect(claims).To(BeEmpty())
			}).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
		})

		DescribeTable("Get metrics", func(podName string, numOfSpyre int) {
			By("deploying resourceclaimtemplate")
			BuildResourceClaimTemplate(ctx, dynClient, discoClient, &ResourceClaimTemplateData{
				Name:            testClaimName,
				Namespace:       OperatorNamespace,
				Count:           numOfSpyre,
				ProductId:       PfProductId,
				DeviceClassName: DeviceClassNameForDevice(PfProductId, 0),
			})
			exporterPort := GetExporterPort(ctx, k8sClientset)
			p := BuildMockUserPodWithClaim(exporterPort, testConfig, podName, OperatorNamespace, targetNodeName, testClaimName)
			_ = k8sClientset.CoreV1().Pods(p.Namespace).Delete(ctx, podName, metav1.DeleteOptions{})
			By("creating pod")
			_, err := k8sClientset.CoreV1().Pods(p.Namespace).Create(ctx, p, metav1.CreateOptions{})
			Expect(err).To(BeNil())
			By("waiting for pod to be running")
			WaitForPodRunning(ctx, k8sClientset, p)
			By("checking pod log")
			WaitForKeywordInPodLog(ctx, k8sClientset, p, mockUserContainer, getMetricsKeyFuncs, targetNodeName)
			By("deleting pod")
			DeletePod(ctx, k8sClientset, p)
		},
			Entry("single Spyre", "dra-single-spyre-metric", 1),
			Entry("multi Spyre", "dra-multi-spyre-metrics", 2),
		)
	})

	// This set of tests should be executed last so that the stop / start
	// of the daemon sets does not affect the execution of other tests
	Context("Cluster Policy Updates", Ordered, func() {
		cmName := "test-topology"
		BeforeAll(func() {
			By("restarting controller")
			RestartOperator(Default, ctx, testConfig, k8sClientset)
		})
		AfterEach(func() {
			By("delete configmap")
			Eventually(func(g Gomega) {
				err := k8sClientset.CoreV1().ConfigMaps(OperatorNamespace).Delete(ctx, cmName, metav1.DeleteOptions{})
				g.Expect(errors.IsNotFound(err)).To(BeTrue())
			}).WithTimeout(150 * time.Second).WithPolling(10 * time.Second).Should(Succeed())
		})
		It("can change config path and file", func() {
			clusterPolicy := &spyrev1alpha1.SpyreClusterPolicy{}
			err := spyreV2Client.Get(ctx,
				client.ObjectKey{Namespace: metav1.NamespaceAll, Name: ClusterPolicyName}, clusterPolicy)
			Expect(err).To(BeNil())
			resourceName := "ibm.com/spyre_pf"
			configPath := "/etc/ibm/spyre"
			configName := "senlib_config.json"
			metricsPath := "/tmp/data"
			expectedDevicePluginEnv := map[string]string{
				spyreconst.DeviceConfigOutputPathKey: configPath,
				spyreconst.DeviceConfigFileNameKey:   configName,
				spyreconst.MetricsContainerPathKey:   metricsPath,
			}
			expectedMetricsExporterEnv := map[string]string{
				spyreconst.DeviceConfigFileNameKey: configName,
				spyreconst.MetricsContainerPathKey: metricsPath,
			}
			expectedPaths := []string{
				"/etc/ibm/spyre/senlib_config.json",
				"/etc/ibm/spyre/resource_pool",
				"/etc/ibm/spyre/POD_NAME",
				"/etc/ibm/spyre/POD_NAMESPACE",
			}
			By("changing config/metrics path in the cluster policy")
			clusterPolicy.Spec.DevicePlugin.ConfigPath = configPath
			clusterPolicy.Spec.DevicePlugin.ConfigName = configName
			clusterPolicy.Spec.MetricsExporter.MetricsPath = metricsPath
			clusterPolicy.Spec.MetricsExporter.Enabled = true
			clusterPolicy.Spec.MetricsExporter.NodeSelector = map[string]string{"kubernetes.io/hostname": targetNodeName}
			UpdateClusterPolicy(ctx, spyreV2Client, k8sClientset, clusterPolicy, len(nodeNames), spyrev1alpha1.Ready)
			By("waiting for device plugin's environment variable change")
			WaitForDevicePluginEnvUpdate(ctx, k8sClientset, OperatorNamespace, targetNodeName, expectedDevicePluginEnv)
			By("waiting for metrics exporter's environment variable change")
			WaitForMetricsExporterEnvUpdate(ctx, k8sClientset, OperatorNamespace, targetNodeName, expectedMetricsExporterEnv)
			By("creating pod to list files")
			pod := BuildPodListFiles("test-config", "default", resourceName, expectedPaths, targetNodeName, true)
			_, err = k8sClientset.CoreV1().Pods(pod.Namespace).Create(ctx, pod, metav1.CreateOptions{})
			Expect(err).To(BeNil())
			By("waiting for pod running")
			WaitForPodRunning(ctx, k8sClientset, pod)
			By("testing files must found")
			CheckPodListFilesLog(ctx, k8sClientset, pod, false, true)
			By("deleting pod")
			DeletePod(ctx, k8sClientset, pod)
			By("reverting SpyreClusterPolicy")
			err = spyreV2Client.Get(ctx,
				client.ObjectKey{Namespace: metav1.NamespaceAll, Name: ClusterPolicyName}, clusterPolicy)
			Expect(err).To(BeNil())
			clusterPolicy.Spec.DevicePlugin.ConfigName = ""
			clusterPolicy.Spec.DevicePlugin.ConfigPath = ""
			clusterPolicy.Spec.MetricsExporter.MetricsPath = ""
			clusterPolicy.Spec.MetricsExporter.Enabled = false
			UpdateClusterPolicy(ctx, spyreV2Client, k8sClientset, clusterPolicy, len(nodeNames), spyrev1alpha1.Ready)
		})

		It("starts with INFO loglevel if loglevel is not specified", func() {
			Consistently(func(g Gomega) { //nolint:dupl
				opPod, err := k8sClientset.CoreV1().Pods(OperatorNamespace).List(ctx,
					metav1.ListOptions{LabelSelector: "control-plane=spyre-operator"})
				g.Expect(err).To(BeNil())
				g.Expect(len(opPod.Items)).Should(Equal(1))
				req := k8sClientset.CoreV1().Pods(OperatorNamespace).GetLogs(
					opPod.Items[0].Name, &v1.PodLogOptions{Container: "manager"})
				podLog, err := req.Stream(ctx)
				g.Expect(err).To(BeNil())
				buf := new(bytes.Buffer)
				_, err = io.Copy(buf, podLog)
				g.Expect(err).To(BeNil())
				g.Expect(buf.String()).ShouldNot(ContainSubstring("DEBUG"))
			}).WithTimeout(150 * time.Second).WithPolling(10 * time.Second).Should(Succeed())
		})

		It("can dynamically change loglevel to DEBUG", func() {
			clusterPolicy := &spyrev1alpha1.SpyreClusterPolicy{}
			err := spyreV2Client.Get(ctx,
				client.ObjectKey{Namespace: metav1.NamespaceAll, Name: ClusterPolicyName}, clusterPolicy)
			Expect(err).To(BeNil())
			debugLevel := "debug"
			clusterPolicy.Spec.LogLevel = &debugLevel
			UpdateClusterPolicy(ctx, spyreV2Client, k8sClientset, clusterPolicy, len(nodeNames), spyrev1alpha1.Ready)
			Eventually(func(g Gomega) { //nolint:dupl
				opPod, err := k8sClientset.CoreV1().Pods(OperatorNamespace).List(ctx,
					metav1.ListOptions{LabelSelector: "control-plane=spyre-operator"})
				g.Expect(err).To(BeNil())
				g.Expect(len(opPod.Items)).Should(Equal(1))
				req := k8sClientset.CoreV1().Pods(OperatorNamespace).GetLogs(
					opPod.Items[0].Name, &v1.PodLogOptions{Container: "manager"})
				podLog, err := req.Stream(ctx)
				g.Expect(err).To(BeNil())
				buf := new(bytes.Buffer)
				_, err = io.Copy(buf, podLog)
				g.Expect(err).To(BeNil())
				g.Expect(buf.String()).Should(ContainSubstring("DEBUG"))
			}).WithTimeout(150 * time.Second).WithPolling(10 * time.Second).Should(Succeed())
		})

		It("can use topology from configmap", func() {
			By("disabling init container")
			UpdateInitContainer(ctx, spyreV2Client, k8sClientset, len(nodeNames), testConfig, spyrev1alpha1.ExecuteIfNotPresent, false, spyrev1alpha1.Ready)
			By("creating configmap")
			cmName := "test-topology"
			cm := &v1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      cmName,
					Namespace: OperatorNamespace,
				},
				Data: map[string]string{
					targetNodeName: "{\"num_devices\": 1, \"version\": 2.0, \"devices\": {\"0000:1a:00.0\":{\"name\":\"IBM Device 06a7 (rev 01)\",\"numanode\":0,\"linkspeed\":\"15.75 GB/s\",\"peers\":{}}}}",
				},
			}
			_, err := k8sClientset.CoreV1().ConfigMaps(OperatorNamespace).Create(ctx, cm, metav1.CreateOptions{})
			Expect(err).To(BeNil())
			By("updating SpyreClusterPolicy")
			clusterPolicy := &spyrev1alpha1.SpyreClusterPolicy{}
			err = spyreV2Client.Get(ctx,
				client.ObjectKey{Namespace: metav1.NamespaceAll, Name: ClusterPolicyName}, clusterPolicy)
			Expect(err).To(BeNil())
			clusterPolicy.Spec.DevicePlugin.TopologyConfigMapName = cmName
			UpdateClusterPolicy(ctx, spyreV2Client, k8sClientset, clusterPolicy, len(nodeNames), spyrev1alpha1.Ready)
			By("checking topology mount")
			Eventually(func(g Gomega) {
				devicePluginPod := GetDevicePluginPod(ctx, k8sClientset, g, OperatorNamespace, targetNodeName)
				mnts := devicePluginPod.Spec.Containers[0].VolumeMounts
				volumes := devicePluginPod.Spec.Volumes
				foundMount := false
				foundVolume := false
				var foundPath, foundConfigMap string
				for _, mnt := range mnts {
					if mnt.Name == cmName {
						foundMount = true
						foundPath = mnt.MountPath
						break
					}
				}
				for _, volume := range volumes {
					if volume.Name == cmName {
						foundVolume = true
						foundConfigMap = volume.ConfigMap.Name
						break
					}
				}
				g.Expect(foundMount).To(Equal(true))
				// From this point, all assertions must be passed. Otherwise, exit with error.
				Expect(foundPath).To(BeEquivalentTo(spyreconst.DefaultTopologyFolder))
				Expect(foundVolume).To(Equal(true))
				Expect(foundConfigMap).To(BeEquivalentTo(cmName))
			}).WithTimeout(150 * time.Second).WithPolling(10 * time.Second).Should(Succeed())
			By("checking SpyreNodeState update")
			Eventually(func(g Gomega) {
				spyrens, err := GetSpyreNodeState(ctx, spyreV2Client, targetNodeName)
				g.Expect(err).To(BeNil())
				g.Expect(spyrens.Spec.SpyreInterfaces).To(HaveLen(1))
				pcitopoMap, err := getPciTopoFromSpyreNodeState(ctx)
				g.Expect(err).To(BeNil())
				devices, ok := pcitopoMap["devices"]
				Expect(ok).To(BeTrue())
				devicesMap, ok := devices.(map[string]interface{})
				Expect(ok).To(BeTrue())
				g.Expect(devicesMap).To(HaveLen(1))
			}).WithTimeout(150 * time.Second).WithPolling(10 * time.Second).Should(Succeed())
			By("setting init container back")
			UpdateInitContainer(ctx, spyreV2Client, k8sClientset, len(nodeNames), testConfig, spyrev1alpha1.ExecuteIfNotPresent, testConfig.DevicePluginInit.Enabled, spyrev1alpha1.Ready)
		})
	})

	AfterAll(func() {
		if len(nodeNames) > 0 {
			By("writing log and node state")
			WriteLogAndState(ctx, k8sClientset, spyreV2Client, Default, targetNodeName)
		}
		By("cleaning up")
		err := cleanupTestNamespace(ctx, k8sClientset, testNamespace)
		Expect(err).To(BeNil())
	})
})

func cleanupTestNamespace(ctx context.Context, c *kubernetes.Clientset, namespace string) error {
	By("cleaning up test namespace")
	var result *multierror.Error
	podList, err := c.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{})
	if err == nil {
		By("deleting pods")
		for _, pod := range podList.Items {
			err := c.CoreV1().Pods(namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{})
			if err != nil {
				GinkgoWriter.Printf("Error encountered while deleting pods %s from %s namespace, %v", pod.Name, namespace, err)
				result = multierror.Append(result, err)
			}
		}
	}
	deployList, err := c.AppsV1().Deployments(namespace).List(ctx, metav1.ListOptions{})
	if err == nil {
		By("deleting deployments")
		for _, deploy := range deployList.Items {
			err := c.AppsV1().Deployments(namespace).Delete(ctx, deploy.Name, metav1.DeleteOptions{})
			if err != nil {
				GinkgoWriter.Printf("Error encountered while deleting pods %s from %s namespace, %v", deploy.Name, namespace, err)
				result = multierror.Append(result, err)
			}
		}
	}
	err = result.ErrorOrNil()
	if err != nil {
		return fmt.Errorf("failed to cleanup test namespace '%s': %w", namespace, err)
	}
	return nil
}

func getPciTopoFromSpyreNodeState(ctx context.Context) (map[string]interface{}, error) {
	var pcitopoMap map[string]interface{}
	var err error
	Eventually(func(g Gomega) {
		var spyrens spyrev1alpha1.SpyreNodeState
		spyrens, err = GetSpyreNodeState(ctx, spyreV2Client, targetNodeName)
		g.Expect(err).To(BeNil())
		pcitopo := spyrens.Spec.Pcitopo
		err = json.Unmarshal([]byte(pcitopo), &pcitopoMap)
		g.Expect(err).To(BeNil())
		g.Expect(pcitopoMap).NotTo(BeNil())
	}).WithTimeout(150 * time.Second).WithPolling(10 * time.Second).Should(Succeed())
	if err != nil {
		return nil, fmt.Errorf("failed to get PCI topology from nodestate: %w", err)
	}
	return pcitopoMap, nil
}

func getSingleDeviceCount() int {
	return 1
}

func getNumDevices() int {
	// Return count of healthy devices (or all devices if health checker not active)
	return len(getHealthyDeviceList())
}

func getDeviceList(ctx context.Context) (deviceList []string) {
	if !testConfig.DevicePluginInit.Enabled || nodeArchitecture == "s390x" {
		spyrens, err := GetSpyreNodeState(ctx, spyreV2Client, targetNodeName)
		Expect(err).To(BeNil())
		for _, iface := range spyrens.Spec.SpyreInterfaces {
			deviceList = append(deviceList, iface.PciAddress)
		}
		Expect(len(deviceList)).To(BeNumerically(">=", 2))
		return deviceList
	}
	pcitopoMap, err := getPciTopoFromSpyreNodeState(ctx)
	Expect(err).To(BeNil())
	devices, ok := pcitopoMap["devices"]
	Expect(ok).To(BeTrue())
	devicesMap, ok := devices.(map[string]interface{})
	Expect(ok).To(BeTrue())
	Expect(len(devicesMap)).To(BeNumerically(">=", 2))
	for device := range devicesMap {
		deviceList = append(deviceList, device)
	}
	return deviceList
}

// getHealthyDeviceList returns only healthy devices when health checker is enabled
// Otherwise returns all devices
func getHealthyDeviceList() []string {
	ctx := context.Background()
	spyrens, err := GetSpyreNodeState(ctx, spyreV2Client, targetNodeName)
	if err != nil {
		// Fallback to all devices if we can't get node state
		return allDeviceList
	}

	// Build list of healthy devices
	healthyDevices := []string{}
	for _, device := range spyrens.Spec.SpyreInterfaces {
		if device.Health == spyrev1alpha1.SpyreHealthy {
			healthyDevices = append(healthyDevices, device.PciAddress)
		}
	}

	// If no health status reported, return all devices
	if len(healthyDevices) == 0 {
		return allDeviceList
	}

	return healthyDevices
}

// assertExpectedRunningPods checks that:
//   - no pods are in Failed phase
//   - exactly `expectedRunning` pods are Running
//   - exactly `expectedPending` pods are Pending
//   - each running pod's senlib_config.json contains exactly 1 PCI address
//   - assertAllocation(g, nRunning) passes — caller supplies path-specific allocation check
//
// It writes the current running pod list into *runningPods so the caller can
// delete those pods after the assertion succeeds.
func assertExpectedRunningPods(ctx context.Context, g Gomega, testNamespace string, expectedRunning, expectedPending int, assertAllocation func(Gomega, int), runningPods **v1.PodList) {
	failedPods, err := k8sClientset.CoreV1().Pods(testNamespace).List(ctx,
		metav1.ListOptions{FieldSelector: "status.phase=Failed"})
	Expect(err).To(BeNil())
	Expect(failedPods.Items).To(HaveLen(0))

	pods, err := k8sClientset.CoreV1().Pods(testNamespace).List(ctx,
		metav1.ListOptions{FieldSelector: "status.phase=Running"})
	g.Expect(err).To(BeNil())
	g.Expect(len(pods.Items)).Should(BeNumerically("==", expectedRunning), fmt.Sprintf("%v\n", pods))

	pendingPods, err := k8sClientset.CoreV1().Pods(testNamespace).List(ctx,
		metav1.ListOptions{FieldSelector: "status.phase=Pending"})
	g.Expect(err).To(BeNil())
	g.Expect(len(pendingPods.Items)).Should(BeNumerically("==", expectedPending), fmt.Sprintf("%v\n", pendingPods))

	// assert each Pod can read senlib_config.json
	for _, p := range pods.Items {
		senlibConfig := GetSenlibConfig(ctx, k8sClientset, p.Name, p.Namespace)
		g.Expect(len(senlibConfig.General.PciAddresses)).Should(Equal(1))
	}

	// assert path-specific allocation backing (SpyreNodeState or ResourceClaims)
	assertAllocation(g, len(pods.Items))

	*runningPods = pods
}

// assertSpyreNodeStateAllocation checks that SpyreNodeState.AllocationList length
// matches nRunning. Used as the assertAllocation callback for the device-plugin path.
func assertSpyreNodeStateAllocation(ctx context.Context) func(Gomega, int) {
	return func(g Gomega, nRunning int) {
		spyrens, err := GetSpyreNodeState(ctx, spyreV2Client, targetNodeName)
		g.Expect(err).To(BeNil())
		g.Expect(len(spyrens.Status.AllocationList)).To(Equal(nRunning))
	}
}

// assertDRAAllocation checks that exactly nRunning ResourceClaims in the namespace
// have been allocated (Status.Allocation != nil). Used as the assertAllocation callback
// for the DRA path.
func assertDRAAllocation(ctx context.Context, testNamespace string) func(Gomega, int) {
	return func(g Gomega, nRunning int) {
		claims := ListResourceClaims(ctx, k8sClientset, testNamespace)
		allocated := 0
		for _, c := range claims {
			if c.Status.Allocation != nil {
				allocated++
			}
		}
		g.Expect(allocated).To(Equal(nRunning))
	}
}

// gradualAllocationLoop is the shared core of the "gradually allocate N Spyres" test cases.
// It accepts a createPods callback that is responsible for submitting nPods pods to the
// cluster, an assertAllocation callback for path-specific allocation checks, and a cleanup
// callback called once all pods have been drained to release extra resources
// (e.g. DRA ResourceClaimTemplates).
func gradualAllocationLoop(ctx context.Context, testNamespace string, nPods, nSpyres int, createPods func(), assertAllocation func(Gomega, int), cleanup func()) {
	By("creating Pods")
	createPods()

	By("deleting pods, then asserting pod and allocation statuses")
	var runningPods *v1.PodList
	for nRemainingPods := nPods; nRemainingPods > 0; nRemainingPods -= nSpyres {
		// running = min(nRemainingPods, nSpyres); pending = the rest still waiting
		expectedRunning := nSpyres
		if nRemainingPods < nSpyres {
			expectedRunning = nRemainingPods
		}
		expectedPending := nRemainingPods - expectedRunning
		Eventually(func(g Gomega) {
			assertExpectedRunningPods(ctx, g, testNamespace, expectedRunning, expectedPending, assertAllocation, &runningPods)
		}).WithTimeout(180 * time.Second).WithPolling(10 * time.Second).Should(Succeed())

		// delete all of the running Pods
		for _, p := range runningPods.Items {
			err := k8sClientset.CoreV1().Pods(testNamespace).Delete(
				ctx, p.Name, metav1.DeleteOptions{})
			Expect(err).To(BeNil())
		}
	}

	By("waiting for all pods to be deleted", func() {
		Eventually(func(g Gomega) {
			podList, err := k8sClientset.CoreV1().Pods(testNamespace).List(ctx, metav1.ListOptions{})
			Expect(err).To(BeNil())
			g.Expect(podList.Items).To(HaveLen(0))
		}).WithTimeout(60 * time.Second).WithPolling(10 * time.Second).Should(Succeed())
	})

	if cleanup != nil {
		cleanup()
	}
}

// commonAllocationTestCase tests the device-plugin path: 25 pods each requesting one
// ibm.com/spyre_pf via the Spyre scheduler (or default scheduler when disabled).
func commonAllocationTestCase(ctx context.Context, testNamespace string, schedulerEnabled bool) {
	nPods := 25
	prefix := petname.Generate(2, "-")
	pods := BuildPods(nPods, prefix, testNamespace, "ibm.com/spyre_pf", 1, targetNodeName, schedulerEnabled)

	gradualAllocationLoop(ctx, testNamespace, nPods, getNumDevices(), func() {
		for _, pod := range pods {
			Eventually(func(g Gomega) {
				_, err := k8sClientset.CoreV1().Pods(pod.Namespace).Create(ctx, pod, metav1.CreateOptions{})
				g.Expect(err).To(BeNil())
			}).WithTimeout(3 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())
		}
	}, assertSpyreNodeStateAllocation(ctx), nil)
}

// draAllocationTestCase tests the DRA driver path: 50 pods each backed by an individual
// ResourceClaimTemplate requesting one device of the given productId/pciFunctionIndex.
func draAllocationTestCase(ctx context.Context, testNamespace string, productId string, pciFunctionIndex int64) {
	nPods := 50
	prefix := petname.Generate(2, "-")
	deviceClassName := DeviceClassNameForDevice(productId, pciFunctionIndex)
	// DeviceClasses select only ONLINE devices, so any other card is not allocatable
	nOnline := 0
	for _, state := range ListDeviceStates(ctx, k8sClientset, targetNodeName, productId) {
		if state == DeviceStateOnline {
			nOnline++
		}
	}
	Expect(nOnline).To(BeNumerically(">", 0), "no ONLINE device is published in resourceslices")
	By(fmt.Sprintf("%d devices are allocatable", nOnline))

	gradualAllocationLoop(ctx, testNamespace, nPods, nOnline, func() {
		// create one ResourceClaimTemplate + Pod per slot
		for i := 0; i < nPods; i++ {
			podName := fmt.Sprintf("%s-%d", prefix, i)
			claimName := fmt.Sprintf("%s-claim-%d", prefix, i)
			templateData := ResourceClaimTemplateData{
				Name:            claimName,
				Namespace:       testNamespace,
				Count:           1,
				ProductId:       productId,
				DeviceClassName: deviceClassName,
			}
			BuildResourceClaimTemplate(ctx, dynClient, discoClient, &templateData)
			BuildPodWithClaim(ctx, dynClient, discoClient, &PodTemplateData{
				Name:             podName,
				Namespace:        testNamespace,
				Image:            Ubi9MicroTestImage,
				NodeSelectorNode: targetNodeName,
				Arg0:             PrintSenlibConfig,
			}, claimName)
		}
	}, assertDRAAllocation(ctx, testNamespace), func() {
		By("deleting all claim templates")
		for i := 0; i < nPods; i++ {
			DeleteResourceClaimTemplate(ctx, k8sClientset, fmt.Sprintf("%s-claim-%d", prefix, i), testNamespace)
		}
		By("waiting for all resource claims to be released")
		Eventually(func(g Gomega) {
			claims := ListResourceClaims(ctx, k8sClientset, testNamespace)
			g.Expect(claims).To(BeEmpty())
		}).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
	})
}
