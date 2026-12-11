/*
 * +-------------------------------------------------------------------+
 * | Copyright (c) 2025, 2026 IBM Corp.                                |
 * | SPDX-License-Identifier: Apache-2.0                               |
 * +-------------------------------------------------------------------+
 */

package state_test

import (
	"context"
	"os"
	"path/filepath"

	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	spyrev1alpha1 "github.com/ibm-aiu/spyre-operator/api/v1alpha1"
	spyreconst "github.com/ibm-aiu/spyre-operator/const"
	"github.com/ibm-aiu/spyre-operator/internal/state"
	. "github.com/ibm-aiu/spyre-operator/internal/state"
	securityv1 "github.com/openshift/api/security/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("ControlledComponent", Ordered, func() {
	ctx := context.Background()
	cpName := "controlled-component-test-policy"

	BeforeEach(func() {
		cp := &spyrev1alpha1.SpyreClusterPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: cpName},
			Spec: spyrev1alpha1.SpyreClusterPolicySpec{
				DevicePlugin: spyrev1alpha1.DevicePluginSpec{
					Mode:             spyrev1alpha1.DevicePluginModeClassic,
					DeploymentConfig: ValidDeploymentConfig("device-plugin"),
				},
				CardManagement: spyrev1alpha1.CardManagementSpec{
					DeploymentConfig: ValidDeploymentConfig("card-management"),
				},
			},
		}
		err := K8sClient.Create(ctx, cp)
		Expect(err).To(BeNil())
	})

	AfterEach(func() {
		cp := &spyrev1alpha1.SpyreClusterPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: cpName}}
		err := K8sClient.Delete(ctx, cp)
		valid := err == nil || errors.IsNotFound(err)
		Expect(valid).To(BeTrue())
	})

	It("can transform pod validator by SpyreClusterPolicy", func() {
		path := filepath.Join(AssetsPath, "state-init", "spyre-webhook-validator", "0400_deployment.yaml")
		runtimeObj, gvk, err := DecodeFromFile(StateScheme, path)
		Expect(err).To(BeNil())
		defaultObj, err := NewDefaultObject(ctx, gvk.Kind, OpNs, runtimeObj)
		Expect(err).To(BeNil())
		controlledObj, err := NewDeployment(defaultObj, runtimeObj, OpNs)
		Expect(err).To(BeNil())
		cp := &spyrev1alpha1.SpyreClusterPolicy{}
		err = K8sClient.Get(ctx, client.ObjectKey{Name: cpName}, cp)
		Expect(err).To(BeNil())
		cp.Spec.PodValidator = spyrev1alpha1.PodValidatorSpec{
			DeploymentConfig: ValidDeploymentConfig("validator"),
			Enabled:          true,
		}
		err = controlledObj.TransformByPolicy(StateScheme, cp, &ClusterState{OperatorNamespace: OpNs})
		Expect(err).To(BeNil())
		err = StateClient.Create(ctx, controlledObj.GetObject())
		Expect(err).To(BeNil())
		err = StateClient.Delete(ctx, controlledObj.GetObject())
		Expect(err).To(BeNil())
	})

	It("can transform ConfigMap so that user can customize senlib template name by SpyreClusterPolicy", func() {
		senlibTemplatePath := filepath.Join(AssetsPath, "state-init", "common", "0400_senlib_template.yaml")
		runtimeObj, gvk, err := DecodeFromFile(StateScheme, senlibTemplatePath)
		Expect(err).To(BeNil())
		defaultObj, err := NewDefaultObject(ctx, gvk.Kind, OpNs, runtimeObj)
		Expect(err).To(BeNil())
		controlledObj, err := NewConfigMap(defaultObj, runtimeObj, OpNs)
		Expect(err).To(BeNil())
		_, ok := controlledObj.(*SenlibConfigTemplateConfigMap)
		Expect(ok).To(BeTrue())
		By("applying new config value")
		cp := &spyrev1alpha1.SpyreClusterPolicy{}
		err = K8sClient.Get(ctx, client.ObjectKey{Name: cpName}, cp)
		Expect(err).To(BeNil())
		configName := "custom-config-name.json"
		cp.Spec.DevicePlugin.ConfigName = configName
		err = controlledObj.TransformByPolicy(StateScheme, cp, &ClusterState{OperatorNamespace: OpNs})
		Expect(err).To(BeNil())
		transformedObj := controlledObj.GetObject()
		cmObj, ok := transformedObj.(*corev1.ConfigMap)
		Expect(ok).To(BeTrue())
		_, found := cmObj.Data[configName]
		Expect(found).To(BeTrue())
		By("removing config, checking default value applied")
		cp.Spec.DevicePlugin.ConfigName = ""
		err = controlledObj.TransformByPolicy(StateScheme, cp, &ClusterState{OperatorNamespace: OpNs})
		Expect(err).To(BeNil())
		transformedObj = controlledObj.GetObject()
		cmObj, ok = transformedObj.(*corev1.ConfigMap)
		Expect(ok).To(BeTrue())
		_, found = cmObj.Data[configName]
		Expect(found).To(BeFalse())
		_, found = cmObj.Data[spyreconst.DefaultSenlibConfigFilename]
		Expect(found).To(BeTrue())
	})

	Context("spyre-device-plugin", func() {
		var component *ControlledComponent
		BeforeEach(func() {
			componentName := spyreconst.DevicePluginResourceName
			componentPath := filepath.Join(AssetsPath, "state-core-components", componentName)
			var err error
			component, err = NewControlledComponent(ctx, StateClient, StateScheme, componentPath, OpNs, componentName)
			Expect(err).To(BeNil())

			// Skip SCC under envtest: remove any SecurityContextConstraints from this component
			{
				objs := component.GetObjects()
				filtered := make([]ControlledObject, 0, len(objs))
				for _, o := range objs {
					if _, isSCC := o.GetObject().(*securityv1.SecurityContextConstraints); isSCC {
						continue
					}
					filtered = append(filtered, o)
				}
				component.SetObjects(filtered)
			}

			cp := &spyrev1alpha1.SpyreClusterPolicy{}
			err = K8sClient.Get(ctx, client.ObjectKey{Name: cpName}, cp)
			Expect(err).To(BeNil())
			err = component.Transform(cp, &ClusterState{OperatorNamespace: cp.Name})
			Expect(err).To(BeNil())
			By("creating")
			_, _, err = component.Sync(ctx)
			Expect(err).To(BeNil())
			By("expecting not ready")
		})

		AfterEach(func() {
			By("cleaning up")
			err := component.DeleteAll(ctx)
			Expect(err).To(BeNil())
		})

		It("can transform and sync", func() {
			updateNumberUnavailable(ctx, component, 1)
			ready, message, err := component.Sync(ctx)
			Expect(err).To(BeNil())
			Expect(ready).To(BeFalse())
			Expect(message).To(BeEquivalentTo("last step is not ready"))
			By("expecting ready")
			updateNumberUnavailable(ctx, component, 0)
			ready, message, err = component.Sync(ctx)
			Expect(err).To(BeNil())
			Expect(ready).To(BeTrue())
			Expect(message).To(BeEquivalentTo(""))
		})

		It("can clear node state on clear", func() {
			nodeName := "dummy"
			By("creating dummy nodestate")
			nodeState := &spyrev1alpha1.SpyreNodeState{
				ObjectMeta: metav1.ObjectMeta{
					Name: nodeName,
				},
				Spec: spyrev1alpha1.SpyreNodeStateSpec{
					Pcitopo: "topo",
					SpyreInterfaces: []spyrev1alpha1.SpyreInterface{
						{PciAddress: "00"}},
				},
			}
			err := K8sClient.Create(ctx, nodeState)
			Expect(err).To(BeNil())
			component.Clear(ctx)
			By("checking dummy nodestate")
			ns := &spyrev1alpha1.SpyreNodeState{}
			err = K8sClient.Get(ctx, client.ObjectKey{Name: nodeName}, ns)
			Expect(err).To(BeNil())
			Expect(ns.Spec.Pcitopo).To(Equal(""))
			Expect(ns.Spec.SpyreInterfaces).To(HaveLen(0))
			By("deleting dummy nodestate")
			err = K8sClient.Delete(ctx, ns)
			Expect(err).To(BeNil())
		})
	})

	Context("spyre-card-management", func() {

		AfterEach(func() {
			m, err := filepath.Glob("../../assets/state-plugin-components/spyre-card-management/*_daemonset_*.yaml")
			Expect(err).To(BeNil())
			for _, f := range m {
				err := os.Remove(f)
				Expect(err).To(BeNil())
			}
			m, err = filepath.Glob("../../assets/state-plugin-components/spyre-card-management/*.tmp")
			Expect(err).To(BeNil())
			for _, f := range m {
				err := os.Remove(f)
				Expect(err).To(BeNil())
			}
		})

		It("can delete Pods with spyrecardmanager label at disabling cardmgmt", func() {

			ctx := context.Background()
			p := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "spyrecardmanager1",
					Namespace: OpNs,
					Labels:    map[string]string{"spyrecardmanager": "1"},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "c1", Image: "image"}},
				},
			}
			err := K8sClient.Create(ctx, p)
			Expect(err).To(BeNil())
			p = &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "spyrecardmanager2",
					Namespace: OpNs,
					Labels:    map[string]string{"spyrecardmanager": "1"},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "c1", Image: "image"}},
				},
			}
			err = K8sClient.Create(ctx, p)
			Expect(err).To(BeNil())

			c := ControlledComponent{}
			c.SetDisable(true)
			c.ExportSetName(spyreconst.CardManagementResourceName)
			c.ExportSetClient(K8sClient)
			_, msg, _ := c.Sync(ctx)
			Expect(msg).Should(Equal(""))

			err = K8sClient.Get(ctx, client.ObjectKey{Name: "aiucardmanager1", Namespace: OpNs}, p)
			Expect(err.(*errors.StatusError).ErrStatus.Code).Should(Equal(int32(404)))
			err = K8sClient.Get(ctx, client.ObjectKey{Name: "aiucardmanager2", Namespace: OpNs}, p)
			Expect(err.(*errors.StatusError).ErrStatus.Code).Should(Equal(int32(404)))
		})
		It("ensures Pods of DaemonSet and card management runners are gone after Clear", func() {
			podLabels := map[string]string{"app": "clear-wait-test"}
			podSpec := corev1.PodSpec{Containers: []corev1.Container{{Name: "c1", Image: "image"}}}
			ds := &appsv1.DaemonSet{
				TypeMeta:   metav1.TypeMeta{Kind: "DaemonSet", APIVersion: "apps/v1"},
				ObjectMeta: metav1.ObjectMeta{Name: "clear-wait-test", Namespace: OpNs},
				Spec: appsv1.DaemonSetSpec{
					Selector: &metav1.LabelSelector{MatchLabels: podLabels},
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Labels: podLabels},
						Spec:       podSpec,
					},
				},
			}
			defaultObj, err := NewDefaultObject(ctx, ds.Kind, OpNs, ds)
			Expect(err).To(BeNil())
			controlledObj, err := NewDaemonSet(defaultObj, ds, OpNs)
			Expect(err).To(BeNil())

			// envtest has no garbage collector, so the Pods are created by hand
			dsPod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "clear-wait-test-pod", Namespace: OpNs, Labels: podLabels},
				Spec:       podSpec,
			}
			Expect(K8sClient.Create(ctx, dsPod)).To(Succeed())
			runnerPod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "clear-wait-test-runner",
					Namespace: OpNs,
					Labels: map[string]string{
						spyreconst.CardManagementRunnerLabelKey: spyreconst.CardManagementRunnerLabelValue},
				},
				Spec: podSpec,
			}
			Expect(K8sClient.Create(ctx, runnerPod)).To(Succeed())

			c := ControlledComponent{}
			c.ExportSetName(spyreconst.CardManagementResourceName)
			c.ExportSetNamespace(OpNs)
			c.ExportSetClient(K8sClient)
			c.SetObjects([]ControlledObject{controlledObj})

			Expect(c.Clear(ctx)).To(Succeed())

			By("expecting the Pods are already gone right after Clear returns")
			for _, pod := range []*corev1.Pod{dsPod, runnerPod} {
				err = K8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{})
				Expect(errors.IsNotFound(err)).To(BeTrue(), pod.Name)
			}
		})

		It("can skip update", func() {
			serviceAccountName := "spyre-card-management"
			c := ControlledComponent{}
			c.ExportSetClient(K8sClient)
			runtimeObj := &corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{
					Name:      serviceAccountName,
					Namespace: OpNs,
				},
			}
			defaultObj, err := NewDefaultObject(ctx, runtimeObj.Kind, OpNs, runtimeObj)
			Expect(err).To(BeNil())
			controlledObj, err := NewServiceAccount(defaultObj, runtimeObj, OpNs)
			Expect(err).To(BeNil())
			c.SetObjects([]ControlledObject{controlledObj})
			// object create
			_, msg, _ := c.Sync(ctx)
			Expect(msg).Should(Equal(""))
			var sa corev1.ServiceAccount
			err = K8sClient.Get(ctx, client.ObjectKey{Name: serviceAccountName, Namespace: OpNs}, &sa)
			Expect(err).To(BeNil())
			// object unsync
			runtimeObj.ImagePullSecrets = []corev1.LocalObjectReference{
				{Name: "default"},
			}
			// should be able to skip update if skipUpdate=true
			c.SetSkipUpdate(true)
			_, msg, _ = c.Sync(ctx)
			Expect(msg).Should(Equal(""))
			err = K8sClient.Get(ctx, client.ObjectKey{Name: serviceAccountName, Namespace: OpNs}, &sa)
			Expect(err).To(BeNil())
			Expect(sa.ImagePullSecrets).To(HaveLen(0))
			// should be able to update if skipUpdate=false
			c.SetSkipUpdate(false)
			_, msg, _ = c.Sync(ctx)
			Expect(msg).Should(Equal(""))
			err = K8sClient.Get(ctx, client.ObjectKey{Name: serviceAccountName, Namespace: OpNs}, &sa)
			Expect(err).To(BeNil())
			Expect(sa.ImagePullSecrets).To(HaveLen(1))
			Expect(sa.ImagePullSecrets[0].Name).To(BeEquivalentTo("default"))
			// clean up
			K8sClient.Delete(ctx, controlledObj.GetObject())
		})

		DescribeTable("can apply num of spyre cards at transform",
			func(interfaces []spyrev1alpha1.SpyreInterface, expectLimits bool, expectTransformError bool) {
				stateName := "state-plugin-components"
				nodeNames := []string{"node1", "node2"}

				By("creating Node and SpyreNodeState resources")
				for _, n := range nodeNames {
					node := &corev1.Node{
						ObjectMeta: metav1.ObjectMeta{
							Name: n,
							Labels: map[string]string{
								"node-role.kubernetes.io/worker": "",
								"node-role.kubernetes.io/vf":     "",
							},
						},
					}
					err := K8sClient.Get(ctx, client.ObjectKey{Name: n}, node)
					if err != nil {
						opt := &client.CreateOptions{}
						err = K8sClient.Create(ctx, node, opt)
						Expect(err).To(BeNil())
					} else if _, ok := node.Labels[spyreconst.VfNodeRoleLabelKey]; !ok {
						// the Node may have been created by another test without the VF role
						if node.Labels == nil {
							node.Labels = map[string]string{}
						}
						node.Labels[spyreconst.VfNodeRoleLabelKey] = ""
						Expect(K8sClient.Update(ctx, node)).To(Succeed())
					}

					// The number of the requested devices follows the cards in SpyreNodeState, not the capacity.
					nodeState := &spyrev1alpha1.SpyreNodeState{
						ObjectMeta: metav1.ObjectMeta{Name: n},
						Spec:       spyrev1alpha1.SpyreNodeStateSpec{NodeName: n, SpyreInterfaces: interfaces},
					}
					Expect(K8sClient.Create(ctx, nodeState)).To(Succeed())
					DeferCleanup(func() { Expect(K8sClient.Delete(ctx, nodeState)).To(Succeed()) })
				}

				path := filepath.Join(AssetsPath, stateName)
				deployState, err := NewDeploymentState(ctx, StateClient, StateScheme, path, OpNs)
				Expect(err).To(BeNil())
				Expect(deployState).NotTo(BeNil())
				Expect(deployState.GetName()).To(BeEquivalentTo(stateName))

				By("creating component")
				componentName := spyreconst.CardManagementResourceName
				componentPath := filepath.Join(AssetsPath, stateName, componentName)
				component, err := NewControlledComponent(ctx, StateClient, StateScheme, componentPath, OpNs, componentName)
				Expect(err).To(BeNil())

				By("transforming and synchronizing component")
				cp := &spyrev1alpha1.SpyreClusterPolicy{}
				err = K8sClient.Get(ctx, client.ObjectKey{Name: cpName}, cp)
				Expect(err).To(BeNil())
				clusterState, err := state.NewClusterState(ctx, K8sClient)
				Expect(err).To(BeNil())

				// the pod must also tolerate the taint of the component of the later states
				component.SetHoldTolerated([]string{spyreconst.MonitorResourceName})

				err = component.Transform(cp, clusterState)
				if expectTransformError {
					// a VF-labeled node must have a card with the first VF: retry until it does
					Expect(err).To(HaveOccurred())
					return
				}
				Expect(err).To(BeNil())

				By("creating")
				_, _, err = component.Sync(ctx)
				Expect(err).To(BeNil())
				DeferCleanup(func() {
					for _, obj := range component.GetObjects() {
						_ = StateClient.Delete(ctx, obj.GetObject())
					}
				})

				for _, obj := range component.GetObjects() {
					runtimeObj := obj.GetObject()
					if ds, ok := runtimeObj.(*appsv1.DaemonSet); ok {
						Expect(len(ds.Spec.Template.Spec.Containers)).Should(BeNumerically(">=", 1))
						// the pod must tolerate the degraded taint (NoSchedule) of its node to recover from it
						Expect(ds.Spec.Template.Spec.Tolerations).To(ContainElement(SatisfyAll(
							HaveField("Key", DegradedTaintKey(componentName)),
							HaveField("Operator", corev1.TolerationOpExists),
							HaveField("Effect", corev1.TaintEffectNoSchedule))))
						Expect(ds.Spec.Template.Spec.Tolerations).To(ContainElement(
							HaveField("Key", DegradedTaintKey(spyreconst.MonitorResourceName))))
						limits := ds.Spec.Template.Spec.Containers[0].Resources.Limits

						if expectLimits {
							// Pattern 1: 2 cards have the first VF
							for _, name := range []string{"ibm.com/spyre_pf", "ibm.com/spyre_vf"} {
								Expect(limits).To(HaveKey(corev1.ResourceName(name)))
								limit := limits[corev1.ResourceName(name)]
								Expect(limit.Value()).To(Equal(int64(2)))
							}
						} else {
							// no limits should exist
							Expect(limits).NotTo(HaveKey(corev1.ResourceName("ibm.com/spyre_pf")))
							Expect(limits).NotTo(HaveKey(corev1.ResourceName("ibm.com/spyre_vf")))
						}
					}
				}
			},
			Entry("when 2 cards have the first VF", []spyrev1alpha1.SpyreInterface{
				{PciAddress: "0001:01:00.0", NumVfs: 1, Vfs: []string{"0001:01:00.1"}},
				{PciAddress: "0001:02:00.0", NumVfs: 2, Vfs: []string{"0001:02:00.1", "0001:02:00.2"}},
				{PciAddress: "0001:03:00.0"},
			}, true, false),
			Entry("when no card has the first VF", []spyrev1alpha1.SpyreInterface{
				{PciAddress: "0001:01:00.0"},
				{PciAddress: "0001:02:00.0", NumVfs: 1, Vfs: []string{"0001:02:00.2"}},
			}, false, true),
			Entry("when the node has no Spyre card", nil, false, true),
		)
	})

	Context("GetControlledObjects", func() {
		It("can get controlled objects from path", func() {
			componentName := spyreconst.DevicePluginResourceName
			componentPath := filepath.Join(AssetsPath, "state-core-components", componentName)
			component, err := NewControlledComponent(ctx, StateClient, StateScheme, componentPath, OpNs, componentName)
			Expect(err).To(BeNil())

			objects, err := component.GetControlledObjects(ctx, StateScheme, componentPath, "")
			Expect(err).To(BeNil())
			Expect(len(objects)).To(BeNumerically(">", 0))
		})

		It("should handle invalid path", func() {
			componentPath := filepath.Join(AssetsPath, "non-existent-path")
			component := &ControlledComponent{}
			component.ExportSetClient(K8sClient)

			_, err := component.GetControlledObjects(ctx, StateScheme, componentPath, "")
			Expect(err).NotTo(BeNil())
		})
	})

	Context("health override ConfigMap of the health checker", func() {
		var component *ControlledComponent
		var policy *spyrev1alpha1.SpyreClusterPolicy
		overrideKey := client.ObjectKey{Name: spyreconst.HealthOverrideConfigName, Namespace: OpNs}

		BeforeEach(func() {
			componentName := spyreconst.HealthCheckerResourceName
			componentPath := filepath.Join(AssetsPath, "state-init", componentName)
			var err error
			component, err = NewControlledComponent(ctx, StateClient, StateScheme, componentPath, OpNs, componentName)
			Expect(err).To(BeNil())

			policy = &spyrev1alpha1.SpyreClusterPolicy{}
			Expect(K8sClient.Get(ctx, client.ObjectKey{Name: cpName}, policy)).To(Succeed())
			policy.Spec.HealthChecker = spyrev1alpha1.HealthCheckerSpec{
				Enabled:          true,
				DeploymentConfig: ValidDeploymentConfig("health-checker"),
			}
			Expect(component.Transform(policy, &ClusterState{OperatorNamespace: OpNs})).To(Succeed())
			DeferCleanup(func() {
				// the component is deleted with its objects, and the ConfigMap if it is still there
				_ = component.DeleteAll(ctx)
				_ = K8sClient.Delete(ctx, &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: overrideKey.Name, Namespace: overrideKey.Namespace}})
			})
		})

		getOverride := func() *corev1.ConfigMap {
			cm := &corev1.ConfigMap{}
			ExpectWithOffset(1, K8sClient.Get(ctx, overrideKey, cm)).To(Succeed())
			return cm
		}

		// sync is one reconcile of the component. The status it returns is not the point here, and a DaemonSet that
		// is not ready yet makes it say so, so only an error is checked.
		sync := func() {
			_, _, err := component.Sync(ctx)
			ExpectWithOffset(1, err).To(BeNil())
		}

		It("creates the ConfigMap with the _README key and the owner of the policy when it does not exist", func() {
			sync()
			cm := getOverride()
			Expect(cm.Data).To(HaveKey("_README"))
			Expect(cm.Data).To(HaveLen(1))
			Expect(cm.OwnerReferences).To(HaveLen(1))
			Expect(cm.OwnerReferences[0].Kind).To(Equal("SpyreClusterPolicy"))
			Expect(cm.OwnerReferences[0].Name).To(Equal(cpName))
		})

		It("keeps the entries of the administrator, however often the component is synchronized", func() {
			sync()
			cm := getOverride()
			cm.Data["worker-3"] = "0000:1a:00.0 unhealthy\n"
			cm.Data["worker-5"] = "healthy"
			Expect(K8sClient.Update(ctx, cm)).To(Succeed())

			for i := 0; i < 3; i++ {
				sync()
			}
			cm = getOverride()
			Expect(cm.Data).To(HaveKeyWithValue("worker-3", "0000:1a:00.0 unhealthy\n"))
			Expect(cm.Data).To(HaveKeyWithValue("worker-5", "healthy"))
			Expect(cm.Data).To(HaveKey("_README"))
		})

		It("puts the shipped _README back when it was edited or removed, and a removed entry stays removed", func() {
			sync()
			shipped := getOverride().Data["_README"]
			Expect(shipped).NotTo(BeEmpty())

			By("replacing the README by the administrator's own text")
			cm := getOverride()
			cm.Data["_README"] = "my own notes"
			cm.Data["worker-3"] = "unhealthy"
			Expect(K8sClient.Update(ctx, cm)).To(Succeed())
			sync()
			cm = getOverride()
			Expect(cm.Data).To(HaveKeyWithValue("_README", shipped))
			Expect(cm.Data).To(HaveKeyWithValue("worker-3", "unhealthy"))

			By("removing the README and an entry")
			delete(cm.Data, "_README")
			delete(cm.Data, "worker-3")
			Expect(K8sClient.Update(ctx, cm)).To(Succeed())
			sync()
			Expect(getOverride().Data).To(Equal(map[string]string{"_README": shipped}))
		})

		It("keeps the labels and annotations of the administrator", func() {
			sync()
			cm := getOverride()
			cm.Labels = map[string]string{"team": "gpu-ops"}
			cm.Annotations = map[string]string{"note": "owned by the on-call admin"}
			Expect(K8sClient.Update(ctx, cm)).To(Succeed())
			sync()

			cm = getOverride()
			Expect(cm.Labels).To(HaveKeyWithValue("team", "gpu-ops"))
			Expect(cm.Annotations).To(HaveKeyWithValue("note", "owned by the on-call admin"))
		})

		It("puts the _README back into a ConfigMap that has no data at all, without failing", func() {
			// all entries and the README removed: the live ConfigMap has a nil data map, which a plain loop over the
			// shipped keys would write into and panic
			sync()
			shipped := getOverride().Data["_README"]
			cm := getOverride()
			cm.Data = nil
			Expect(K8sClient.Update(ctx, cm)).To(Succeed())
			Expect(getOverride().Data).To(BeNil())

			sync()
			Expect(getOverride().Data).To(Equal(map[string]string{"_README": shipped}))
		})

		It("creates it again if the administrator deleted it", func() {
			sync()
			Expect(K8sClient.Delete(ctx, getOverride())).To(Succeed())
			sync()
			Expect(getOverride().Data).To(HaveKey("_README"))
		})

		It("is removed, entries included, when the health checker is disabled", func() {
			sync()
			cm := getOverride()
			cm.Data["worker-3"] = "unhealthy"
			Expect(K8sClient.Update(ctx, cm)).To(Succeed())

			component.SetDisable(true)
			sync()
			err := K8sClient.Get(ctx, overrideKey, &corev1.ConfigMap{})
			Expect(errors.IsNotFound(err)).To(BeTrue(), "the ConfigMap must be deleted with the component, got: %v", err)

			By("coming back, empty, when the health checker is enabled again")
			component.SetDisable(false)
			sync()
			Expect(getOverride().Data).To(Equal(map[string]string{"_README": getOverride().Data["_README"]}))
		})

		It("puts the owner of the policy back when the live ConfigMap has lost it", func() {
			// The owner is what removes the ConfigMap with the policy. A ConfigMap that was created by hand before the
			// operator, or whose owner was removed, is adopted again at the next reconcile, and its entries stay.
			sync()
			cm := getOverride()
			cm.OwnerReferences = nil
			cm.Data["worker-3"] = "unhealthy"
			Expect(K8sClient.Update(ctx, cm)).To(Succeed())
			Expect(getOverride().OwnerReferences).To(BeEmpty())

			sync()
			cm = getOverride()
			Expect(cm.OwnerReferences).To(HaveLen(1))
			Expect(cm.OwnerReferences[0].Kind).To(Equal("SpyreClusterPolicy"))
			Expect(cm.Data).To(HaveKeyWithValue("worker-3", "unhealthy"))
		})

		It("adopts a ConfigMap that the administrator created before the operator did: owner and README added, entries kept", func() {
			Expect(K8sClient.Create(ctx, &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: overrideKey.Name, Namespace: overrideKey.Namespace},
				Data:       map[string]string{"worker-1": "0000:1a:00.0 unhealthy\n"},
			})).To(Succeed())

			sync()
			cm := getOverride()
			Expect(cm.Data).To(HaveLen(2))
			Expect(cm.Data).To(HaveKeyWithValue("worker-1", "0000:1a:00.0 unhealthy\n"))
			Expect(cm.Data).To(HaveKey("_README"))
			Expect(cm.OwnerReferences).To(HaveLen(1))
		})

		It("does not take an entry of the administrator along when another ConfigMap of the component is synchronized", func() {
			// a plain ConfigMap would have its data replaced. This one is not a plain ConfigMap, whatever else changes.
			sync()
			cm := getOverride()
			cm.Data["worker-9"] = "unhealthy"
			Expect(K8sClient.Update(ctx, cm)).To(Succeed())
			policy.Spec.HealthChecker.Args = []string{"--timer", "5s"}
			Expect(component.Transform(policy, &ClusterState{OperatorNamespace: OpNs})).To(Succeed())
			sync()
			Expect(getOverride().Data).To(HaveKeyWithValue("worker-9", "unhealthy"))
		})
	})

	Context("Component state management", func() {
		It("can check if component is ready when disabled", func() {
			component := &ControlledComponent{}
			component.SetDisable(true)
			ready := component.Ready(ctx)
			Expect(ready).To(BeTrue())
		})

		It("can get component name", func() {
			componentName := "test-component"
			component := &ControlledComponent{}
			component.ExportSetName(componentName)
			Expect(component.GetName()).To(Equal(componentName))
		})

		It("can clear cert secret", func() {
			certName := "dummy-cert"
			secretName := "dummy-secret"

			cert := &certmanagerv1.Certificate{
				ObjectMeta: metav1.ObjectMeta{
					Name:      certName,
					Namespace: OpNs,
				},
				Spec: certmanagerv1.CertificateSpec{
					SecretName: secretName,
				},
			}
			err := K8sClient.Create(ctx, cert)
			Expect(err).To(BeNil())

			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      secretName,
					Namespace: OpNs,
				},
			}
			err = K8sClient.Create(ctx, secret)
			Expect(err).To(BeNil())

			// Construct a controlled object for the certificate
			defaultObj, err := NewDefaultObject(ctx, "Certificate", OpNs, cert)
			Expect(err).To(BeNil())
			controlledObj, err := NewCertificate(defaultObj, cert, OpNs)
			Expect(err).To(BeNil())

			component := &ControlledComponent{}
			component.ExportSetName("common")
			component.ExportSetNamespace(OpNs)
			component.ExportSetClient(K8sClient)
			component.SetObjects([]ControlledObject{controlledObj})

			// Running Clear should delete both the Certificate and the Secret
			err = component.Clear(ctx)
			Expect(err).To(BeNil())

			// Verify they are deleted
			checkCert := &certmanagerv1.Certificate{}
			err = K8sClient.Get(ctx, client.ObjectKey{Name: certName, Namespace: OpNs}, checkCert)
			Expect(errors.IsNotFound(err)).To(BeTrue())

			checkSecret := &corev1.Secret{}
			err = K8sClient.Get(ctx, client.ObjectKey{Name: secretName, Namespace: OpNs}, checkSecret)
			Expect(errors.IsNotFound(err)).To(BeTrue())

			// No error when not found
			err = component.Clear(ctx)
			Expect(err).To(BeNil())
		})

		It("can clear validator serving cert secret", func() {
			serviceName := "spyre-webhook-validator-test"
			secretName := "spyre-validator-webhook-secret-test"

			service := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      serviceName,
					Namespace: OpNs,
					Annotations: map[string]string{
						"service.beta.openshift.io/serving-cert-secret-name": secretName,
					},
				},
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{Port: 443},
					},
				},
			}
			err := K8sClient.Create(ctx, service)
			Expect(err).To(BeNil())

			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      secretName,
					Namespace: OpNs,
				},
			}
			err = K8sClient.Create(ctx, secret)
			Expect(err).To(BeNil())

			// Construct a controlled object for the Service
			defaultObj, err := NewDefaultObject(ctx, "Service", OpNs, service)
			Expect(err).To(BeNil())
			controlledObj, err := NewService(defaultObj, service, OpNs)
			Expect(err).To(BeNil())

			component := &ControlledComponent{}
			component.ExportSetName(spyreconst.ValidatorResourceName)
			component.ExportSetNamespace(OpNs)
			component.ExportSetClient(K8sClient)
			component.SetObjects([]ControlledObject{controlledObj})

			// Running Clear should delete both the Service and the Secret
			err = component.Clear(ctx)
			Expect(err).To(BeNil())

			// Verify they are deleted
			checkService := &corev1.Service{}
			err = K8sClient.Get(ctx, client.ObjectKey{Name: serviceName, Namespace: OpNs}, checkService)
			Expect(errors.IsNotFound(err)).To(BeTrue())

			checkSecret := &corev1.Secret{}
			err = K8sClient.Get(ctx, client.ObjectKey{Name: secretName, Namespace: OpNs}, checkSecret)
			Expect(errors.IsNotFound(err)).To(BeTrue())

			// No error when not found
			err = component.Clear(ctx)
			Expect(err).To(BeNil())
		})
	})

})

func updateNumberUnavailable(ctx context.Context, component *ControlledComponent, unavailable int) {
	By("setting number of unavailable")
	objects := component.GetObjects()
	Expect(len(objects)).To(BeNumerically(">", 0))
	obj := objects[len(objects)-1]
	runtimeObj := obj.GetObject()
	deploy, ok := runtimeObj.(*appsv1.DaemonSet)
	Expect(ok).To(BeTrue())

	// expected
	deploy.Status.ObservedGeneration = deploy.Generation
	deploy.Status.DesiredNumberScheduled = 1

	// actual
	deploy.Status.NumberUnavailable = int32(unavailable)
	n := int32(1 - unavailable)
	deploy.Status.NumberReady = n
	deploy.Status.CurrentNumberScheduled = n
	deploy.Status.UpdatedNumberScheduled = n
	deploy.Status.NumberAvailable = n

	err := K8sClient.Status().Update(ctx, deploy)
	Expect(err).To(BeNil())
}
