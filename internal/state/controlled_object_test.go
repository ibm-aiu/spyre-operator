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
	"strings"
	"time"

	spyrev1alpha1 "github.com/ibm-aiu/spyre-operator/api/v1alpha1"
	spyreconst "github.com/ibm-aiu/spyre-operator/const"
	. "github.com/ibm-aiu/spyre-operator/internal/state"
	spyreerr "github.com/ibm-aiu/spyre-operator/pkg/errors"
	secondschedv1 "github.com/openshift/secondary-scheduler-operator/pkg/apis/secondaryscheduler/v1"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("ControlledObject", Ordered, func() {
	ctx := context.Background()
	cpName := "controlled-object-test-policy"
	devicePluginDaemonSetPath := filepath.Join(AssetsPath, "state-core-components", spyreconst.DevicePluginResourceName, "0500_daemonset.yaml")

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

	It("can apply and revert experimental modes", func() {
		runtimeObj, gvk, err := DecodeFromFile(StateScheme, devicePluginDaemonSetPath)
		Expect(err).To(BeNil())
		defaultObj, err := NewDefaultObject(ctx, gvk.Kind, OpNs, runtimeObj)
		Expect(err).To(BeNil())
		controlledObj, err := NewDaemonSet(defaultObj, runtimeObj, OpNs)
		Expect(err).To(BeNil())
		cp := &spyrev1alpha1.SpyreClusterPolicy{}
		err = K8sClient.Get(ctx, client.ObjectKey{Name: cpName}, cp)
		Expect(err).To(BeNil())
		By("adding mode")
		cp.Spec.ExperimentalMode = []spyrev1alpha1.SpyreClusterPolicyExperimentalMode{spyrev1alpha1.ReservationMode}
		err = controlledObj.TransformByPolicy(StateScheme, cp, &ClusterState{OperatorNamespace: OpNs})
		Expect(err).To(BeNil())
		transformedObj := controlledObj.GetObject()
		ds, ok := transformedObj.(*appsv1.DaemonSet)
		Expect(ok).To(BeTrue())
		checkModeEnable(ds, spyrev1alpha1.ReservationMode, true, spyreconst.ModeEnabledValue)
		By("removing mode")
		cp.Spec.ExperimentalMode = []spyrev1alpha1.SpyreClusterPolicyExperimentalMode{}
		err = controlledObj.TransformByPolicy(StateScheme, cp, &ClusterState{OperatorNamespace: OpNs})
		Expect(err).To(BeNil())
		transformedObj = controlledObj.GetObject()
		ds, ok = transformedObj.(*appsv1.DaemonSet)
		Expect(ok).To(BeTrue())
		checkModeEnable(ds, spyrev1alpha1.ReservationMode, false, "")
	})

	Context("card management", func() {
		cardManagementPath := filepath.Join(AssetsPath, "state-plugin-components", spyreconst.CardManagementResourceName)

		emptyStr := ""
		anSpyreFilter := "myfilter"
		pfImage := "pfimage"
		vfImage := "vfimage"
		defaultRunnerImage := ""

		DescribeTable("aiucardmgmt.ini", func(disableVfMode bool, cardMgmtConfig *spyrev1alpha1.CardManagementConfig,
			expectedSpyreFilter, expectedPfImage, expectedVfImage string) {
			configPath := filepath.Join(cardManagementPath, "0500_configmap.yaml")
			runtimeObj, gvk, err := DecodeFromFile(StateScheme, configPath)
			Expect(err).To(BeNil())
			defaultObj, err := NewDefaultObject(ctx, gvk.Kind, OpNs, runtimeObj)
			Expect(err).To(BeNil())
			controlledObj, err := NewConfigMap(defaultObj, runtimeObj, OpNs)
			Expect(err).To(BeNil())
			cp := &spyrev1alpha1.SpyreClusterPolicy{}
			err = K8sClient.Get(ctx, client.ObjectKey{Name: cpName}, cp)
			Expect(err).To(BeNil())
			cp.Spec.CardManagement.Enabled = true
			if disableVfMode {
				cp.Spec.ExperimentalMode = append(cp.Spec.ExperimentalMode, spyrev1alpha1.DisableVfMode)
			}
			cp.Spec.CardManagement.Config = cardMgmtConfig
			By("updating cluster policy to apply default values")
			err = K8sClient.Update(ctx, cp, &client.UpdateOptions{})
			Expect(err).To(BeNil())
			err = controlledObj.TransformByPolicy(StateScheme, cp, &ClusterState{OperatorNamespace: OpNs})
			Expect(err).To(BeNil())
			transformedObj := controlledObj.GetObject()
			config, ok := transformedObj.(*corev1.ConfigMap)
			Expect(ok).To(BeTrue())
			content, ok := config.Data[spyreconst.CardManagementConfigFile]
			Expect(ok).To(BeTrue())
			Expect(content).To(ContainSubstring(OpNs))
			if disableVfMode {
				Expect(strings.Contains(content, "False")).To(BeTrue())
				Expect(strings.Contains(content, "True")).To(BeFalse())
			} else {
				Expect(strings.Contains(content, "True")).To(BeTrue())
				Expect(strings.Contains(content, "False")).To(BeFalse())
			}
			Expect(content).Should(MatchRegexp("aiufilter\\s*=\\s*" + expectedSpyreFilter))
			Expect(content).Should(MatchRegexp("pfimage_URL\\s*=\\s*" + expectedPfImage))
			Expect(content).Should(MatchRegexp("vfimage_URL\\s*=\\s*" + expectedVfImage))
		},
			Entry("disableVF-nilSpyreFilter", true, nil, ".", defaultRunnerImage, defaultRunnerImage),
			Entry("enableVF-nilSpyreFilter", false, nil, ".", defaultRunnerImage, defaultRunnerImage),
			Entry("disableVF-emptySpyreFilter", true,
				&spyrev1alpha1.CardManagementConfig{
					SpyreFilter: &emptyStr,
				}, ".", defaultRunnerImage, defaultRunnerImage),
			Entry("enableVF-emptySpyreFilter", false,
				&spyrev1alpha1.CardManagementConfig{
					SpyreFilter: &emptyStr,
				}, ".", defaultRunnerImage, defaultRunnerImage),
			Entry("disableVF-customSpyreFilter", true,
				&spyrev1alpha1.CardManagementConfig{
					SpyreFilter: &anSpyreFilter,
				}, anSpyreFilter, defaultRunnerImage, defaultRunnerImage),
			Entry("enableVF-customSpyreFilter", false,
				&spyrev1alpha1.CardManagementConfig{
					SpyreFilter: &anSpyreFilter,
				}, anSpyreFilter, defaultRunnerImage, defaultRunnerImage),
			Entry("set PF runner image", false,
				&spyrev1alpha1.CardManagementConfig{
					PfRunnerImage: &pfImage,
				}, ".", pfImage, defaultRunnerImage),
			Entry("set VF runner image", false,
				&spyrev1alpha1.CardManagementConfig{
					VfRunnerImage: &vfImage,
				}, ".", defaultRunnerImage, vfImage),
			Entry("set both runner image with filter", false,
				&spyrev1alpha1.CardManagementConfig{
					SpyreFilter:   &anSpyreFilter,
					PfRunnerImage: &pfImage,
					VfRunnerImage: &vfImage,
				}, anSpyreFilter, pfImage, vfImage),
		)

		It("can handle DeviceClass object", func() {
			deviceClassPath := filepath.Join(AssetsPath, "state-core-components", "dra-driver-spyre", "0500_deviceclass_pf.yaml")
			runtimeObj, gvk, err := DecodeFromFile(StateScheme, deviceClassPath)
			Expect(err).To(BeNil())
			Expect(gvk.Kind).To(Equal("DeviceClass"))

			defaultObj, err := NewDefaultObject(ctx, gvk.Kind, OpNs, runtimeObj)
			Expect(err).To(BeNil())

			controlledObj, err := NewDeviceClass(defaultObj, runtimeObj, OpNs)
			Expect(err).To(BeNil())
			Expect(controlledObj).NotTo(BeNil())

			// Test GetID
			objID := controlledObj.GetID()
			Expect(objID.Kind).To(Equal("DeviceClass"))

			// Test GetObject
			obj := controlledObj.GetObject()
			Expect(obj).NotTo(BeNil())
		})
	})

	Context("card management assets", func() {
		It("has no Service", func() {
			// Card management runs one pod per node, each with its own DaemonSet, and the runners connect to
			// the pod IP of the same node. A Service selecting app=cardmgmt would span every node and could
			// route a runner to the pod of another node, and nothing connects through it.
			files, err := filepath.Glob(filepath.Join(AssetsPath, "state-plugin-components", "spyre-card-management", "*"))
			Expect(err).To(BeNil())
			Expect(files).NotTo(BeEmpty())
			for _, f := range files {
				data, err := os.ReadFile(f)
				Expect(err).To(BeNil())
				Expect(string(data)).NotTo(MatchRegexp(`(?m)^kind:\s*Service\s*$`),
					"%s defines a Service; card management must be reached through the pod IP", f)
			}
		})
	})

	Context("health checker DaemonSet", func() {
		var checker *corev1.Container
		var volumes []corev1.Volume

		BeforeEach(func() {
			runtimeObj, gvk, err := DecodeFromFile(StateScheme,
				filepath.Join(AssetsPath, "state-init", "spyre-health-checker", "0400_daemonset.yaml"))
			Expect(err).To(BeNil())
			Expect(gvk.Kind).To(Equal("DaemonSet"))
			ds, ok := runtimeObj.(*appsv1.DaemonSet)
			Expect(ok).To(BeTrue())
			volumes = ds.Spec.Template.Spec.Volumes
			checker = nil
			for i := range ds.Spec.Template.Spec.Containers {
				if ds.Spec.Template.Spec.Containers[i].Name == "checker" {
					checker = &ds.Spec.Template.Spec.Containers[i]
				}
			}
			Expect(checker).NotTo(BeNil())
		})

		It("mounts the optional node health override ConfigMap read-only, without subPath", func() {
			var mount *corev1.VolumeMount
			for i := range checker.VolumeMounts {
				if checker.VolumeMounts[i].MountPath == "/etc/spyre-health-checker/override" {
					mount = &checker.VolumeMounts[i]
				}
			}
			Expect(mount).NotTo(BeNil())
			Expect(mount.ReadOnly).To(BeTrue())
			// a plain directory mount: with a subPath kubelet would never refresh the file after a change
			Expect(mount.SubPath).To(BeEmpty())

			var source *corev1.ConfigMapVolumeSource
			for _, v := range volumes {
				if v.Name == mount.Name {
					source = v.ConfigMap
				}
			}
			Expect(source).NotTo(BeNil(), "the mount must refer to a ConfigMap volume of the pod")
			Expect(source.Name).To(Equal("spyre-health-override"))
			// optional: without the ConfigMap (the normal case) the pod must still start
			Expect(source.Optional).NotTo(BeNil())
			Expect(*source.Optional).To(BeTrue())
		})

		It("ships the override ConfigMap as an editable ConfigMap that holds only the _README key", func() {
			runtimeObj, gvk, err := DecodeFromFile(StateScheme,
				filepath.Join(AssetsPath, "state-init", "spyre-health-checker", "0350_health_override_configmap.yaml"))
			Expect(err).To(BeNil())
			Expect(gvk.Kind).To(Equal("ConfigMap"))

			By("being the editable type: a plain ConfigMap would have the entries of the administrator erased at each reconcile")
			controlled, err := NewControlledObject(context.Background(), gvk.Kind, OpNs, runtimeObj)
			Expect(err).To(BeNil())
			_, editable := controlled.(*EditableConfigMap)
			Expect(editable).To(BeTrue(), "spyre-health-override must be an EditableConfigMap, not a plain ConfigMap")
			Expect(controlled.GetID().Name).To(Equal(spyreconst.HealthOverrideConfigName))

			By("shipping only keys that no node can be called: an entry made up by the operator would exist everywhere")
			cm, ok := runtimeObj.(*corev1.ConfigMap)
			Expect(ok).To(BeTrue())
			for key := range cm.Data {
				Expect(key).To(HavePrefix("_"), "the shipped ConfigMap may only hold keys that no node can be called, got %q", key)
			}
			Expect(cm.Data).To(HaveKey("_README"))
			Expect(cm.Data["_README"]).NotTo(BeEmpty())
		})

		It("only mounts volumes that the pod defines", func() {
			defined := map[string]bool{}
			for _, v := range volumes {
				defined[v.Name] = true
			}
			for _, m := range checker.VolumeMounts {
				Expect(defined[m.Name]).To(BeTrue(), "mount %s has no volume", m.Name)
			}
		})
	})

	Context("card management DaemonSet template", func() {
		var app *corev1.Container
		var volumes []corev1.Volume

		BeforeEach(func() {
			runtimeObj, gvk, err := DecodeFromFile(StateScheme,
				filepath.Join(AssetsPath, "state-plugin-components", "spyre-card-management", "0600_daemonset.yaml.tmpl"))
			Expect(err).To(BeNil())
			Expect(gvk.Kind).To(Equal("DaemonSet"))
			ds, ok := runtimeObj.(*appsv1.DaemonSet)
			Expect(ok).To(BeTrue())
			volumes = ds.Spec.Template.Spec.Volumes
			app = nil
			for i := range ds.Spec.Template.Spec.Containers {
				if ds.Spec.Template.Spec.Containers[i].Name == "app" {
					app = &ds.Spec.Template.Spec.Containers[i]
				}
			}
			Expect(app).NotTo(BeNil())
		})

		It("mounts the ConfigMap at /etc/ibm/spyre and a writable emptyDir at its diags directory", func() {
			var etcMount, diagsMount *corev1.VolumeMount
			for i := range app.VolumeMounts {
				switch app.VolumeMounts[i].MountPath {
				case "/etc/ibm/spyre":
					etcMount = &app.VolumeMounts[i]
				case "/etc/ibm/spyre/diags":
					diagsMount = &app.VolumeMounts[i]
				}
			}
			Expect(etcMount).NotTo(BeNil())
			// a plain directory mount, no subPath: kubelet keeps refreshing the ini when the ConfigMap changes
			Expect(etcMount.SubPath).To(BeEmpty())
			Expect(diagsMount).NotTo(BeNil())
			Expect(diagsMount.ReadOnly).To(BeFalse())

			sources := map[string]corev1.VolumeSource{}
			for _, v := range volumes {
				sources[v.Name] = v.VolumeSource
			}
			Expect(sources[etcMount.Name].ConfigMap).NotTo(BeNil())
			Expect(sources[etcMount.Name].ConfigMap.Name).To(Equal("spyre-cardmgmt-config"))
			Expect(sources[diagsMount.Name].EmptyDir).NotTo(BeNil())
		})

		It("sets the listen address of card management to the pod IP", func() {
			var host *corev1.EnvVar
			for i := range app.Env {
				if app.Env[i].Name == "CARDMGMT_SVC_SERVICE_HOST" {
					host = &app.Env[i]
				}
			}
			Expect(host).NotTo(BeNil())
			Expect(host.Value).To(BeEmpty())
			Expect(host.ValueFrom).NotTo(BeNil())
			Expect(host.ValueFrom.FieldRef).NotTo(BeNil())
			Expect(host.ValueFrom.FieldRef.FieldPath).To(Equal("status.podIP"))
		})
	})

	Context("ResourceClaimTemplate", func() {
		cardmgmtDir := filepath.Join(AssetsPath, "state-plugin-components", "spyre-card-management")
		coreDir := filepath.Join(AssetsPath, "state-core-components", "dra-driver-spyre")

		// deviceClassNames returns the names of all DeviceClass assets of the DRA driver.
		deviceClassNames := func() []string {
			files, err := filepath.Glob(filepath.Join(coreDir, "*deviceclass*.yaml"))
			Expect(err).To(BeNil())
			Expect(files).NotTo(BeEmpty())
			names := make([]string, 0, len(files))
			for _, f := range files {
				runtimeObj, gvk, err := DecodeFromFile(StateScheme, f)
				Expect(err).To(BeNil())
				Expect(gvk.Kind).To(Equal("DeviceClass"))
				dc, ok := runtimeObj.(*resourcev1.DeviceClass)
				Expect(ok).To(BeTrue())
				names = append(names, dc.Name)
			}
			return names
		}

		It("can handle ResourceClaimTemplate object", func() {
			runtimeObj, gvk, err := DecodeFromFile(StateScheme,
				filepath.Join(cardmgmtDir, "0550_resourceclaimtemplate_managed.yaml"))
			Expect(err).To(BeNil())
			Expect(gvk.Kind).To(Equal("ResourceClaimTemplate"))

			defaultObj, err := NewDefaultObject(ctx, gvk.Kind, OpNs, runtimeObj)
			Expect(err).To(BeNil())
			controlledObj, err := NewResourceClaimTemplate(defaultObj, runtimeObj, OpNs)
			Expect(err).To(BeNil())
			Expect(controlledObj).NotTo(BeNil())
			Expect(controlledObj.GetID().Kind).To(Equal("ResourceClaimTemplate"))
			Expect(controlledObj.GetID().Name).To(Equal(spyreconst.CardManagementResourceClaimTemplateName))

			// the placeholder namespace in the asset must be replaced by the operator namespace
			obj, ok := controlledObj.GetObject().(*resourcev1.ResourceClaimTemplate)
			Expect(ok).To(BeTrue())
			Expect(obj.Namespace).To(Equal(OpNs))

			By("checking the PF and VF device requests in the single claim")
			requests := obj.Spec.Spec.Devices.Requests
			Expect(requests).To(HaveLen(2))
			expected := []struct{ request, deviceClass string }{
				{spyreconst.DRADeviceRequestManagedPf, "spyre-managed-pf"},
				{spyreconst.DRADeviceRequestManagedVf, "spyre-managed-vf"},
			}
			for i, e := range expected {
				Expect(requests[i].Name).To(Equal(e.request))
				Expect(requests[i].Exactly).NotTo(BeNil())
				Expect(requests[i].Exactly.DeviceClassName).To(Equal(e.deviceClass))
				// cardmgmt must hold every device of the class, not a single one
				Expect(requests[i].Exactly.AllocationMode).To(Equal(resourcev1.DeviceAllocationModeAll))

				By("checking that the DeviceClass is defined by the DRA driver assets")
				Expect(deviceClassNames()).To(ContainElement(e.deviceClass))
			}
		})

		It("rejects a non-ResourceClaimTemplate object", func() {
			runtimeObj := &resourcev1.DeviceClass{ObjectMeta: metav1.ObjectMeta{Name: "not-a-template"}}
			defaultObj, err := NewDefaultObject(ctx, "DeviceClass", OpNs, runtimeObj)
			Expect(err).To(BeNil())
			_, err = NewResourceClaimTemplate(defaultObj, runtimeObj, OpNs)
			Expect(err).To(MatchError(spyreerr.ErrParseFile))
		})

		It("keeps the PF and VF request names distinct", func() {
			Expect(spyreconst.DRADeviceRequestManagedPf).NotTo(Equal(spyreconst.DRADeviceRequestManagedVf))
		})
	})

	Context("DaemonSet.Ready", func() {
		var controlledObj ControlledObject
		var ds *appsv1.DaemonSet

		BeforeEach(func() {
			runtimeObj, gvk, err := DecodeFromFile(StateScheme, devicePluginDaemonSetPath)
			Expect(err).To(BeNil())
			defaultObj, err := NewDefaultObject(ctx, gvk.Kind, OpNs, runtimeObj)
			Expect(err).To(BeNil())
			controlledObj, err = NewDaemonSet(defaultObj, runtimeObj, OpNs)
			Expect(err).To(BeNil())
			ds = controlledObj.GetObject().(*appsv1.DaemonSet)
			err = K8sClient.Create(ctx, ds)
			Expect(err).To(BeNil())
		})

		AfterEach(func() {
			err := K8sClient.Delete(ctx, ds)
			Expect(err).To(BeNil())
		})

		DescribeTable("returns correct readiness",
			func(observedGeneration int64, desired, ready, unavailable, updated int32, expectedReady bool) {
				By("setting daemonset status")
				ds.Status.ObservedGeneration = observedGeneration
				ds.Status.DesiredNumberScheduled = desired
				ds.Status.NumberReady = ready
				ds.Status.NumberUnavailable = unavailable
				ds.Status.UpdatedNumberScheduled = updated
				err := K8sClient.Status().Update(ctx, ds)
				Expect(err).To(BeNil())
				Expect(controlledObj.Ready(ctx, K8sClient)).To(Equal(expectedReady))
			},
			Entry("not ready when ObservedGeneration lags Generation",
				int64(0), int32(2), int32(2), int32(0), int32(2), false),
			Entry("not ready when NumberReady is zero",
				int64(1), int32(2), int32(0), int32(0), int32(2), false),
			Entry("not ready when NumberUnavailable is greater than zero",
				int64(1), int32(2), int32(2), int32(1), int32(2), false),
			Entry("not ready when UpdatedNumberScheduled does not equal DesiredNumberScheduled",
				int64(1), int32(2), int32(2), int32(0), int32(1), false),
			Entry("ready when all conditions are satisfied",
				int64(1), int32(2), int32(2), int32(0), int32(2), true),
		)
	})

	Context("ValidatingAdmissionPolicy and Binding", func() {
		coreDir := filepath.Join(AssetsPath, "state-core-components", "dra-driver-spyre")

		DescribeTable("can handle admission registration objects",
			func(fileName, expectedKind, expectedName string) {
				objPath := filepath.Join(coreDir, fileName)
				runtimeObj, gvk, err := DecodeFromFile(StateScheme, objPath)
				Expect(err).To(BeNil())
				Expect(gvk.Kind).To(Equal(expectedKind))

				controlledObj, err := NewControlledObject(ctx, gvk.Kind, OpNs, runtimeObj)
				Expect(err).To(BeNil())
				Expect(controlledObj).NotTo(BeNil())
				Expect(controlledObj.GetID().Kind).To(Equal(expectedKind))
				Expect(controlledObj.GetID().Name).To(Equal(expectedName))
				Expect(controlledObj.Ready(ctx, K8sClient)).To(BeTrue())

				switch expectedKind {
				case "ValidatingAdmissionPolicy":
					policy, ok := controlledObj.GetObject().(*admissionv1.ValidatingAdmissionPolicy)
					Expect(ok).To(BeTrue())
					Expect(policy.Spec.MatchConstraints.ResourceRules).NotTo(BeEmpty())
					Expect(policy.Spec.Validations).NotTo(BeEmpty())
				case "ValidatingAdmissionPolicyBinding":
					binding, ok := controlledObj.GetObject().(*admissionv1.ValidatingAdmissionPolicyBinding)
					Expect(ok).To(BeTrue())
					Expect(binding.Spec.PolicyName).To(HavePrefix("block-restricted-device-classes"))
					Expect(binding.Spec.ValidationActions).To(ContainElement(admissionv1.Deny))
					Expect(binding.Spec.MatchResources.NamespaceSelector.MatchExpressions[0].Values).To(ContainElement(OpNs))
				}
			},
			Entry("ValidatingAdmissionPolicy (claim)", "0530_validatingadmissionpolicy_claim.yaml",
				"ValidatingAdmissionPolicy", "block-restricted-device-classes-claim"),
			Entry("ValidatingAdmissionPolicy (template)", "0531_validatingadmissionpolicy_template.yaml",
				"ValidatingAdmissionPolicy", "block-restricted-device-classes-template"),
			Entry("ValidatingAdmissionPolicyBinding (claim)", "0540_validatingadmissionpolicybinding_claim.yaml",
				"ValidatingAdmissionPolicyBinding", "block-restricted-device-classes-claim-binding"),
			Entry("ValidatingAdmissionPolicyBinding (template)", "0541_validatingadmissionpolicybinding_template.yaml",
				"ValidatingAdmissionPolicyBinding", "block-restricted-device-classes-template-binding"),
		)

	})

	Context("SecondaryScheduler.Ready", func() {
		var controlledObj ControlledObject
		var scheduler *secondschedv1.SecondaryScheduler
		const ns = "openshift-secondary-scheduler-operator"

		BeforeEach(func() {
			nsObj := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: ns,
				},
			}
			_ = K8sClient.Create(ctx, nsObj)

			scheduler = &secondschedv1.SecondaryScheduler{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cluster",
					Namespace: ns,
				},
				Spec: secondschedv1.SecondarySchedulerSpec{
					SchedulerConfig: "secondary-scheduler-config",
				},
			}
			var err error
			controlledObj, err = NewControlledObject(ctx, "SecondaryScheduler", ns, scheduler)
			Expect(err).To(BeNil())
		})

		AfterEach(func() {
			// clean up deployment
			deploy := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "secondary-scheduler",
					Namespace: ns,
				},
			}
			_ = K8sClient.Delete(ctx, deploy)

			// clean up lease
			lease := &coordinationv1.Lease{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "secondary-scheduler",
					Namespace: ns,
				},
			}
			_ = K8sClient.Delete(ctx, lease)

			// clean up pods
			podList := &corev1.PodList{}
			if err := K8sClient.List(ctx, podList, client.InNamespace(ns)); err == nil {
				for _, pod := range podList.Items {
					_ = K8sClient.Delete(ctx, &pod)
				}
			}
		})

		DescribeTable("evaluates readiness correctly",
			func(deployExists bool, available bool, args []string, createLease bool, leaseHasHolder bool, createPod bool, podRunning bool, leaseExpired bool, expectedReady bool) {
				if deployExists {
					deploy := &appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "secondary-scheduler",
							Namespace: ns,
						},
						Spec: appsv1.DeploymentSpec{
							Selector: &metav1.LabelSelector{
								MatchLabels: map[string]string{"app": "secondary-scheduler"},
							},
							Template: corev1.PodTemplateSpec{
								ObjectMeta: metav1.ObjectMeta{
									Labels: map[string]string{"app": "secondary-scheduler"},
								},
								Spec: corev1.PodSpec{
									Containers: []corev1.Container{
										{
											Name:  "secondary-scheduler",
											Image: "quay.io/ibm-aiu/spyre-scheduler:latest",
											Args:  args,
										},
									},
								},
							},
						},
					}
					Expect(K8sClient.Create(ctx, deploy)).To(Succeed())

					if available {
						deploy.Status.Replicas = 1
						deploy.Status.ReadyReplicas = 1
						deploy.Status.UnavailableReplicas = 0
						deploy.Status.AvailableReplicas = 1
					} else {
						deploy.Status.Replicas = 1
						deploy.Status.ReadyReplicas = 0
						deploy.Status.UnavailableReplicas = 1
						deploy.Status.AvailableReplicas = 0
					}
					Expect(K8sClient.Status().Update(ctx, deploy)).To(Succeed())
				}

				if createPod {
					pod := &corev1.Pod{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "scheduler-pod-12345",
							Namespace: ns,
						},
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{
									Name:  "scheduler",
									Image: "quay.io/ibm-aiu/spyre-scheduler:latest",
								},
							},
						},
					}
					Expect(K8sClient.Create(ctx, pod)).To(Succeed())
					if podRunning {
						pod.Status.Phase = corev1.PodRunning
					} else {
						pod.Status.Phase = corev1.PodFailed
					}
					Expect(K8sClient.Status().Update(ctx, pod)).To(Succeed())
				}

				if createLease {
					holder := "scheduler-pod-12345_some-uid"
					leaseDurationSeconds := int32(137)
					var now metav1.MicroTime
					if leaseExpired {
						now = metav1.NewMicroTime(time.Now().Add(-10 * time.Minute))
					} else {
						now = metav1.NewMicroTime(time.Now())
					}

					lease := &coordinationv1.Lease{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "secondary-scheduler",
							Namespace: ns,
						},
					}
					if leaseHasHolder {
						lease.Spec = coordinationv1.LeaseSpec{
							HolderIdentity:       &holder,
							LeaseDurationSeconds: &leaseDurationSeconds,
							RenewTime:            &now,
						}
					}
					Expect(K8sClient.Create(ctx, lease)).To(Succeed())
				}

				Expect(controlledObj.Ready(ctx, K8sClient)).To(Equal(expectedReady))
			},
			Entry("returns false when deployment does not exist",
				false, false, nil, false, false, false, false, false, false),
			Entry("returns false when deployment is not fully available",
				true, false, nil, false, false, false, false, false, false),
			Entry("returns true when deployment is ready and leader election is disabled",
				true, true, []string{"--leader-elect=false"}, false, false, false, false, false, true),
			Entry("returns false when leader election is enabled but lease does not exist",
				true, true, []string{"--leader-elect=true", "--leader-elect-resource-name=secondary-scheduler", "--leader-elect-resource-namespace=openshift-secondary-scheduler-operator"}, false, false, false, false, false, false),
			Entry("returns false when lease exists but has no holder",
				true, true, []string{"--leader-elect=true", "--leader-elect-resource-name=secondary-scheduler", "--leader-elect-resource-namespace=openshift-secondary-scheduler-operator"}, true, false, false, false, false, false),
			Entry("skips the lease check and returns true when leader election is enabled but no explicit lease name/namespace is specified",
				true, true, []string{"--leader-elect=true"}, false, false, false, false, false, true),
			Entry("returns true when deployment is ready, leader election is enabled, lease is active and owned by a running pod",
				true, true, []string{"--leader-elect=true", "--leader-elect-resource-name=secondary-scheduler", "--leader-elect-resource-namespace=openshift-secondary-scheduler-operator"}, true, true, true, true, false, true),
		)
	})

})

func checkModeEnable(ds *appsv1.DaemonSet, mode spyrev1alpha1.SpyreClusterPolicyExperimentalMode, expectedFound bool, expectedValue string) {
	expectedKey := mode.EnvKey()
	found := false
	var value string
	for _, env := range ds.Spec.Template.Spec.Containers[0].Env {
		if env.Name == expectedKey {
			found = true
			value = env.Value
			break
		}
	}
	Expect(found).To(Equal(expectedFound))
	Expect(value).To(BeEquivalentTo(expectedValue))
}
