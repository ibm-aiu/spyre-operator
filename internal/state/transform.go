/*
 * +-------------------------------------------------------------------+
 * | Copyright (c) 2025, 2026 IBM Corp.                                |
 * | SPDX-License-Identifier: Apache-2.0                               |
 * +-------------------------------------------------------------------+
 */

/*
 * Transforming order:
 * - initial asset
 * - indirect config (i.e., configuration based on other components) from SpyreClusterPolicy
 * - direct config (e.g., DeployConfig) from SpyreClusterPolicy
 */

package state

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	spyrev1alpha1 "github.com/ibm-aiu/spyre-operator/api/v1alpha1"
	spyreconst "github.com/ibm-aiu/spyre-operator/const"
	operatorv1 "github.com/openshift/api/operator/v1"
	"go.uber.org/zap/zapcore"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// HostPathMount contains mount name, host path, and container mount path
type HostPathMount struct {
	name          string
	hostPath      string
	containerPath string
}

const (
	blockingLabel = "spyre.ibm.com/card-management-disabled"

	kubernetesHostnameLabel = "kubernetes.io/hostname"

	archAMD64   = "amd64"
	archPPC64LE = "ppc64le"
	archS390X   = "s390x"

	yamlExtension = ".yaml"
)

var (
	defaultHwDataMnt = HostPathMount{name: "hwdata", hostPath: "/usr/share/hwdata", containerPath: "/usr/share/hwdata"}
	defaultVfioMnt   = HostPathMount{name: "vfio", hostPath: "/dev/vfio", containerPath: "/dev/vfio"}
)

var (
	// map hw-related host mount for each architecture
	// architecture is getting from the label "kubernetes.io/arch"
	hwHostPathMounts = map[string][]HostPathMount{
		archAMD64:   {defaultHwDataMnt},
		archPPC64LE: {defaultHwDataMnt},
		archS390X:   {defaultHwDataMnt},
	}

	// map device host mount for each architecture,
	// used by init container to discover devices and generate topology
	// architecture is getting from the label "kubernetes.io/arch"
	deviceHostPathMounts = map[string][]HostPathMount{
		archAMD64:   {defaultVfioMnt},
		archPPC64LE: {defaultVfioMnt},
		archS390X:   {defaultVfioMnt},
	}
)

// TransformMetricsExporter transforms metrics exporter daemonset with required config as per Spyre device
func TransformMetricsExporter(obj *appsv1.DaemonSet,
	config *spyrev1alpha1.SpyreClusterPolicySpec, nodeArchitecture string) error {
	if err := transformMetricsExporterInitContainer(obj, config); err != nil {
		return fmt.Errorf("failed to transform init container: %w", err)
	}

	if config.MetricsExporter.MetricsPath != "" {
		setContainerEnv(&obj.Spec.Template.Spec.Containers[0],
			spyreconst.MetricsContainerPathKey, config.MetricsExporter.MetricsPath)
	}

	if config.DevicePlugin.ConfigName != "" {
		setContainerEnv(&obj.Spec.Template.Spec.Containers[0],
			spyreconst.DeviceConfigFileNameKey, config.DevicePlugin.ConfigName)
	}

	// update env from experimental modes
	applyExperimentalModes(&(obj.Spec.Template.Spec.Containers[0]), config.ExperimentalMode)
	if config.MetricsExporter.Port != nil {
		applyPort(&(obj.Spec.Template.Spec.Containers[0]),
			*config.MetricsExporter.Port, spyreconst.ExporterPortKey, spyreconst.MonitorPortName)
	}
	if !config.ExperimentalModeEnabled(spyrev1alpha1.PseudoDeviceMode) {
		// If not pseudoDeviceMode, add architecture-specific hardware host path
		addHwHostPathVolume(&(obj.Spec.Template.Spec), nodeArchitecture)
	}

	// apply common deploy config
	if err := applyDeployConfig(&obj.Spec.Template, &config.MetricsExporter.DeploymentConfig); err != nil {
		return err
	}
	return nil
}

func transformMetricsExporterInitContainer(obj *appsv1.DaemonSet,
	config *spyrev1alpha1.SpyreClusterPolicySpec) error {
	noInitContainerTemplate := len(obj.Spec.Template.Spec.InitContainers) == 0
	// Skip if no init container template or no config provided or pseudomode
	if noInitContainerTemplate || config.MetricsExporter.Runtime == nil ||
		config.ExperimentalModeEnabled(spyrev1alpha1.PseudoDeviceMode) {
		obj.Spec.Template.Spec.InitContainers = []corev1.Container{}
		return nil
	}
	if err := applyContainerConfig(&obj.Spec.Template.Spec.InitContainers[0],
		config.MetricsExporter.Runtime); err != nil {
		obj.Spec.Template.Spec.InitContainers = []corev1.Container{}
		return fmt.Errorf("failed to apply: %w", err)
	}
	return nil
}

// TransformDevicePlugin transforms k8s-device-plugin daemonset with required config as per Spyre device
func TransformDevicePlugin(obj *appsv1.DaemonSet, config *spyrev1alpha1.SpyreClusterPolicySpec, nodeArchitecture string,
	logLevel zapcore.Level, topologyConfigMapExist bool) error {
	// gracefully warning, skip adding init container if error
	if err := transformDevicePluginInitContainer(obj, config, nodeArchitecture); err != nil {
		return fmt.Errorf("failed to transform init container: %w", err)
	}

	setIgnoreMetadataTopology(obj)

	transformDevicePluginLogLevel(obj, logLevel)

	transformDevicePluginPath(obj, config)

	// update env from experimental modes
	applyExperimentalModes(&(obj.Spec.Template.Spec.Containers[0]), config.ExperimentalMode)

	if !config.HealthChecker.Enabled {
		// reset SpyreHealthSocketEnvKey
		setContainerEnv(&obj.Spec.Template.Spec.Containers[0], spyreconst.SpyreHealthSocketEnvKey, "")
	}

	if config.CardManagement.Enabled {
		setContainerEnv(&obj.Spec.Template.Spec.Containers[0],
			spyreconst.CardManagementEnabledKey, spyreconst.ModeEnabledValue)
	}

	if config.DevicePlugin.P2PDMA {
		setContainerEnv(&obj.Spec.Template.Spec.Containers[0],
			spyreconst.P2PDMAKey, spyreconst.ModeEnabledValue)
	}

	if !config.ExperimentalModeEnabled(spyrev1alpha1.PseudoDeviceMode) {
		// If not pseudoDeviceMode, add architecture-specific hardware host path
		addHwHostPathVolume(&(obj.Spec.Template.Spec), nodeArchitecture)
	}

	if topologyConfigMapExist {
		mountTopologyConfig(&obj.Spec.Template, config.DevicePlugin.TopologyConfigMapName)
	}

	// apply common deploy config
	if err := applyDeployConfig(&obj.Spec.Template, &config.DevicePlugin.DeploymentConfig); err != nil {
		return fmt.Errorf("failed to apply config: %w", err)
	}
	return nil
}

// TransformHealthChecker transforms health checker daemonset
func TransformHealthChecker(obj *appsv1.DaemonSet, config *spyrev1alpha1.SpyreClusterPolicySpec,
	logLevel zapcore.Level) error {
	// update env from experimental modes
	applyExperimentalModes(&(obj.Spec.Template.Spec.Containers[0]), config.ExperimentalMode)

	// Inject --enabled-reporters from the cluster policy.
	// EnabledReporters defaults to "lspci" via the API server default. The fallback
	// to "lspci" only applies to pre-existing objects that predate the field.
	reporters := config.HealthChecker.EnabledReporters
	if reporters == "" {
		reporters = "lspci"
	}
	setOrReplaceArg(&obj.Spec.Template.Spec.Containers[0], "--enabled-reporters", reporters)

	// apply common deploy config
	if err := applyDeployConfig(&obj.Spec.Template, &config.HealthChecker.DeploymentConfig); err != nil {
		return fmt.Errorf("failed to apply config: %w", err)
	}
	return nil
}

// setOrReplaceArg sets a flag of the form "--name=value" on the container.
// If an existing "--name=..." or two-element "--name" "value" pair is found it
// is replaced in-place so reconciliation is idempotent; otherwise the
// "--name" "value" pair is appended.
func setOrReplaceArg(container *corev1.Container, name, value string) {
	prefix := name + "="
	for i, arg := range container.Args {
		// "--name=value" form
		if strings.HasPrefix(arg, prefix) {
			container.Args[i] = prefix + value
			return
		}
		// "--name" "value" two-element form
		if arg == name && i+1 < len(container.Args) {
			container.Args[i+1] = value
			return
		}
	}
	container.Args = append(container.Args, name, value)
}

// addHwHostPathVolume adds host path volumes to the pod spec based on the node architecture.
func addHwHostPathVolume(spec *corev1.PodSpec, nodeArchitecture string) {
	if mntPaths, found := hwHostPathMounts[nodeArchitecture]; found {
		for _, mnt := range mntPaths {
			hostVolumeSource := corev1.VolumeSource{
				HostPath: &corev1.HostPathVolumeSource{
					Path: mnt.hostPath,
				},
			}
			addVolume(spec, mnt.name, hostVolumeSource)
			addVolumeMount(&spec.Containers[0], mnt.name, mnt.containerPath, true)
		}
	}
}

// addDeviceHostPathMounts adds device path volumes to init container based on the node architecture.
// return true if device host path mounts are found for the given architecture.
func addDeviceHostPathMounts(spec *corev1.PodSpec, nodeArchitecture string) bool {
	mntPaths, found := deviceHostPathMounts[nodeArchitecture]
	if found {
		for _, mnt := range mntPaths {
			hostVolumeSource := corev1.VolumeSource{
				HostPath: &corev1.HostPathVolumeSource{
					Path: mnt.hostPath,
				},
			}
			addVolume(spec, mnt.name, hostVolumeSource)
			addVolumeMount(&spec.InitContainers[0], mnt.name, mnt.containerPath, true)
		}
	}
	return found
}

func transformDevicePluginLogLevel(obj *appsv1.DaemonSet, logLevel zapcore.Level) {
	hasLogLevel := false
	for _, arg := range obj.Spec.Template.Spec.Containers[0].Args {
		if strings.HasPrefix(arg, "--v=") {
			hasLogLevel = true
			break
		}
	}
	if !hasLogLevel {
		obj.Spec.Template.Spec.Containers[0].Args = append(obj.Spec.Template.Spec.Containers[0].Args,
			fmt.Sprintf("--v=%d", -logLevel)) // invert zap loglevel.
	}
}

// schedulerLogLevel maps the operator's log level onto the coarse levels the
// Secondary Scheduler Operator offers for the scheduler it deploys: debug becomes
// Debug (-v=4), and every less verbose level Normal (-v=2). At -v=4 the
// scheduler logs several lines per node for every scheduling attempt, which
// under load is enough to rotate its log away within minutes, so it is only
// worth having when asked for.
func schedulerLogLevel(logLevel zapcore.Level) operatorv1.LogLevel {
	if logLevel <= zapcore.DebugLevel {
		return operatorv1.Debug
	}
	return operatorv1.Normal
}

func transformDevicePluginPath(obj *appsv1.DaemonSet, config *spyrev1alpha1.SpyreClusterPolicySpec) {
	if config.DevicePlugin.ConfigPath != "" {
		setContainerEnv(&obj.Spec.Template.Spec.Containers[0],
			spyreconst.DeviceConfigOutputPathKey, config.DevicePlugin.ConfigPath)
	}

	if config.DevicePlugin.ConfigName != "" {
		setContainerEnv(&obj.Spec.Template.Spec.Containers[0],
			spyreconst.DeviceConfigFileNameKey, config.DevicePlugin.ConfigName)
	}

	if config.MetricsExporter.MetricsPath != "" {
		setContainerEnv(&obj.Spec.Template.Spec.Containers[0],
			spyreconst.MetricsContainerPathKey, config.MetricsExporter.MetricsPath)
	}

	setContainerEnv(&obj.Spec.Template.Spec.Containers[0],
		spyreconst.MetricsExportKey, fmt.Sprintf("%v", config.MetricsExporter.Enabled))
}

// transformDevicePluginInitContainer transforms the init container for device plugin.
func transformDevicePluginInitContainer(obj *appsv1.DaemonSet,
	config *spyrev1alpha1.SpyreClusterPolicySpec, nodeArchitecture string) error {
	noInitContainerTemplate := len(obj.Spec.Template.Spec.InitContainers) == 0
	// Skip if no init container template or no config provided
	if noInitContainerTemplate || config.DevicePlugin.InitContainer == nil {
		obj.Spec.Template.Spec.InitContainers = []corev1.Container{}
		return nil
	}
	dataInitIndex, err := transformRuntimeInitContainer(obj, config)
	if dataInitIndex == -1 {
		return fmt.Errorf("cannot find index of %s in init containers", spyreconst.DataInitContainerName)
	}

	// update env from experimental modes before applying the container config
	// so that the env of the policy can override them (same as the device plugin container)
	applyExperimentalModes(&(obj.Spec.Template.Spec.InitContainers[dataInitIndex]), config.ExperimentalMode)

	if err := applyContainerConfig(&obj.Spec.Template.Spec.InitContainers[dataInitIndex],
		&config.DevicePlugin.InitContainer.DeploymentConfig); err != nil {
		obj.Spec.Template.Spec.InitContainers = []corev1.Container{}
		return err
	}
	found := addDeviceHostPathMounts(&obj.Spec.Template.Spec, nodeArchitecture)
	if !found {
		obj.Spec.Template.Spec.InitContainers = []corev1.Container{}
		return fmt.Errorf("unsupported architecture %s, please remove .spec.devicePlugin.initContainer", nodeArchitecture)
	}
	if dataInitIndex >= 0 {
		mntPaths := deviceHostPathMounts[nodeArchitecture] // already check found
		for _, mnt := range mntPaths {
			addVolumeMount(&obj.Spec.Template.Spec.InitContainers[dataInitIndex], mnt.name, mnt.containerPath, true)
		}
	}
	applyExecutePolicy(&obj.Spec.Template.Spec.InitContainers[dataInitIndex],
		config.DevicePlugin.InitContainer.ExecutePolicy)
	applyVerifyP2P(&obj.Spec.Template.Spec.InitContainers[dataInitIndex], nodeArchitecture,
		config.DevicePlugin.P2PDMA)

	if err != nil {
		return fmt.Errorf("failed to transform runtime init container: %w", err)
	}
	return nil
}

// transformRuntimeInitContainer transforms the runtime init container for device plugin.
func transformRuntimeInitContainer(obj *appsv1.DaemonSet,
	config *spyrev1alpha1.SpyreClusterPolicySpec) (int, error) {
	dataInitIndex := -1
	senlibInitIndex := -1
	remove := false
	for i, container := range obj.Spec.Template.Spec.InitContainers {
		switch container.Name {
		case spyreconst.RuntimeInitContainerName:
			senlibInitIndex = i
			if config.ExperimentalModeEnabled(spyrev1alpha1.PseudoDeviceMode) ||
				config.DevicePlugin.InitContainer.Runtime == nil {
				remove = true
			} else if err := applyContainerConfig(&obj.Spec.Template.Spec.InitContainers[i],
				config.DevicePlugin.InitContainer.Runtime); err != nil {
				return dataInitIndex, fmt.Errorf("failed to apply runtime init container config: %w", err)
			}
		case spyreconst.DataInitContainerName:
			dataInitIndex = i
		}
		if senlibInitIndex >= 0 && dataInitIndex >= 0 {
			break
		}
	}
	if remove {
		obj.Spec.Template.Spec.InitContainers = slices.Delete(obj.Spec.Template.Spec.InitContainers, senlibInitIndex, senlibInitIndex+1)
		if senlibInitIndex < dataInitIndex {
			dataInitIndex--
		}
	}
	return dataInitIndex, nil
}

// TransformPodValidator transforms pod validator deployment
func TransformPodValidator(obj *appsv1.Deployment, clusterPolicy *spyrev1alpha1.SpyreClusterPolicy) error {
	c := &obj.Spec.Template.Spec.Containers[0]
	applyExperimentalModes(c, clusterPolicy.Spec.ExperimentalMode)
	setContainerEnv(c, "VF_MODE_ENABLED", boolEnvValue(clusterPolicy.Spec.CardManagement.Enabled))
	draEnabled := clusterPolicy.Spec.DevicePlugin.Mode == spyrev1alpha1.DevicePluginModeDRA
	setContainerEnv(c, "DRA_DRIVER_ENABLED", boolEnvValue(draEnabled))
	if err := TransformDeployment(obj, &clusterPolicy.Spec.PodValidator.DeploymentConfig,
		clusterPolicy.Spec.PodValidator.Replicas); err != nil {
		return fmt.Errorf("failed to transform deployment: %w", err)
	}
	return nil
}

// boolEnvValue renders a bool as the "1"/"0" convention used by the pod validator's env vars.
func boolEnvValue(enabled bool) string {
	if enabled {
		return spyreconst.ModeEnabledValue
	}
	return "0"
}

// TransformCardManagement transforms card management deployment
func TransformCardManagement(obj *appsv1.DaemonSet,
	clusterPolicy *spyrev1alpha1.SpyreClusterPolicy, cluster *ClusterState, pvcExists bool) error {
	if err := applyDeployConfig(&obj.Spec.Template, &clusterPolicy.Spec.CardManagement.DeploymentConfig); err != nil {
		return fmt.Errorf("failed to transform deployment: %w", err)
	}
	if err := transformCardManagementHealthApi(obj, clusterPolicy.Spec.CardManagement.HealthApi); err != nil {
		return fmt.Errorf("failed to transform health API sidecar: %w", err)
	}
	if pvcExists {
		mountCardManagementClaim(obj, spyreconst.CardManagementClaimName)
	}
	// update env from experimental modes
	applyExperimentalModes(&(obj.Spec.Template.Spec.Containers[0]), clusterPolicy.Spec.ExperimentalMode)

	// Apply spyreFilter logic before cluster check
	nodeName, exists := obj.Spec.Template.Spec.NodeSelector[kubernetesHostnameLabel]
	if !exists {
		return fmt.Errorf("failed to transform cardmgmt: no hostname is designated in Daemonset: %s", obj.Name)
	}

	allowed, err := applyCardManagementSpyreFilter(obj, clusterPolicy.Spec.CardManagement.Config, nodeName)
	if err != nil {
		return err
	}
	if !allowed {
		return nil
	}

	switch clusterPolicy.Spec.DevicePlugin.Mode {
	case spyrev1alpha1.DevicePluginModeClassic:
		return transformCardManagementDevicePluginResources(obj, cluster, nodeName)
	case spyrev1alpha1.DevicePluginModeDRA:
		// Request devices through the ResourceClaimTemplates instead of
		// device-plugin extended resources. Device selection is handled at
		// schedule time by the DeviceClass selectors, so this does not depend
		// on node capacity.
		injectCardManagementResourceClaim(obj)
		return nil
	default:
		return fmt.Errorf("unknown mode: %v", clusterPolicy.Spec.DevicePlugin.Mode)
	}
}

// applyCardManagementSpyreFilter matches nodeName against the configured
// spyreFilter regex (default "." matches all). When the node matches, the
// blocking node-selector label is removed and true is returned. Otherwise the
// blocking label is added so the Pod cannot be scheduled, and false is returned.
func applyCardManagementSpyreFilter(obj *appsv1.DaemonSet, config *spyrev1alpha1.CardManagementConfig,
	nodeName string) (bool, error) {
	spyreFilterPattern := "." // default pattern matches all
	if config != nil && config.SpyreFilter != nil {
		spyreFilterPattern = *config.SpyreFilter
	}

	spyreFilterRegex, err := regexp.Compile(spyreFilterPattern)
	if err != nil {
		return false, fmt.Errorf("failed to compile spyreFilter regex pattern \"%s\": %w", spyreFilterPattern, err)
	}

	podSpec := &obj.Spec.Template.Spec
	if spyreFilterRegex.MatchString(nodeName) {
		// Node matches the filter, remove blocking label if it exists
		delete(podSpec.NodeSelector, blockingLabel)
		return true, nil
	}

	// Node name doesn't match the filter, prevent Pod from running by adding
	// a node selector with a non-existent label
	if podSpec.NodeSelector == nil {
		podSpec.NodeSelector = make(map[string]string)
	}
	podSpec.NodeSelector[blockingLabel] = "true"
	return false, nil
}

// countCardsWithFirstVf returns the number of cards on the node which have the first VF,
// i.e. the VF whose address is the PF address with the suffix ".0" replaced with ".1".
//
// This is the number of PFs and of VFs the card management Pod requests. The spyre-scheduler
// hands the card management Pod the cards which have the first VF, so that the Pod is never given
// a VF which does not exist. The count must follow the same rule as the scheduler.
// Health is deliberately not considered: it changes more often than the structure of the cards,
// and every change of the count recreates the card management Pod.
func countCardsWithFirstVf(nodeState *spyrev1alpha1.SpyreNodeState) int {
	n := 0
	for _, sIf := range nodeState.Spec.SpyreInterfaces {
		if slices.Contains(sIf.Vfs, strings.Replace(sIf.PciAddress, ".0", ".1", 1)) {
			n++
		}
	}
	return n
}

// transformCardManagementDevicePluginResources sets the card-management
// container's extended-resource limits from the cards recorded in the SpyreNodeState of the node
// when the device plugin (not DRA) allocates devices.
func transformCardManagementDevicePluginResources(obj *appsv1.DaemonSet, cluster *ClusterState,
	nodeName string) error {
	// Device-plugin allocation relies on the spyre-scheduler extender to
	// account for extended resources across the PF/VF resource pools.
	obj.Spec.Template.Spec.SchedulerName = spyreconst.SpyreSchedulerName

	// update number of spyre cards
	if cluster == nil {
		return nil // tentatively skip
	}

	// The card management is deployed after the device plugin, so the SpyreNodeState of the node
	// is expected to exist. Otherwise return an error, so that the reconciliation is retried.
	// A SpyreNodeState is created for every node, including the worker nodes without Spyre cards.
	nodeState := &spyrev1alpha1.SpyreNodeState{}
	if err := cluster.k8sClient.Get(context.Background(), client.ObjectKey{Name: nodeName}, nodeState); err != nil {
		return fmt.Errorf("failed to transform cardmgmt: failed to get SpyreNodeState of node %s: %w", nodeName, err)
	}
	n := countCardsWithFirstVf(nodeState)
	if n == 0 {
		// Card management is deployed only to the nodes labeled as VF-enabled, so a node without any
		// card with the first VF is inconsistent. It is expected to be resolved eventually (e.g., VFs
		// are being created, or SpyreNodeState is not updated yet): return an error to retry.
		return fmt.Errorf("failed to transform cardmgmt: node %s is labeled %s but has no card with the first VF",
			nodeName, spyreconst.VfNodeRoleLabelKey)
	}
	q := *resource.NewQuantity(int64(n), resource.DecimalSI)
	m := map[corev1.ResourceName]resource.Quantity{
		corev1.ResourceName(spyreconst.ResourcePrefix + "/" + spyreconst.PfResourceName): q,
		corev1.ResourceName(spyreconst.ResourcePrefix + "/" + spyreconst.VfResourceName): q,
	}
	obj.Spec.Template.Spec.Containers[0].Resources = corev1.ResourceRequirements{Limits: m}
	return nil
}

// transformCardManagementHealthApi adds/configures or removes the health-api sidecar
// container (and its supporting init container and volume), based on whether it is
// enabled in the SpyreClusterPolicy. The container, init container, and volume are
// always present in the DaemonSet template; this either configures them for real or
// strips them back out before the object is ever synced.
func transformCardManagementHealthApi(obj *appsv1.DaemonSet, healthApi *spyrev1alpha1.HealthApiSpec) error {
	spec := &obj.Spec.Template.Spec
	containerIdx := -1
	for i, c := range spec.Containers {
		if c.Name == spyreconst.CardManagementHealthApiContainerName {
			containerIdx = i
			break
		}
	}

	if healthApi == nil || !healthApi.Enabled {
		if containerIdx >= 0 {
			spec.Containers = slices.Delete(spec.Containers, containerIdx, containerIdx+1)
		}
		for i, c := range spec.InitContainers {
			if c.Name == spyreconst.CardManagementHealthApiInitContainerName {
				spec.InitContainers = slices.Delete(spec.InitContainers, i, i+1)
				break
			}
		}
		for i, v := range spec.Volumes {
			if v.Name == spyreconst.CardManagementHealthApiSocketVolumeName {
				spec.Volumes = slices.Delete(spec.Volumes, i, i+1)
				break
			}
		}
		return nil
	}

	if containerIdx < 0 {
		return fmt.Errorf("cannot find %s container in card management DaemonSet template",
			spyreconst.CardManagementHealthApiContainerName)
	}
	if err := applyContainerConfig(&spec.Containers[containerIdx], &healthApi.DeploymentConfig); err != nil {
		return fmt.Errorf("failed to apply health API container config: %w", err)
	}

	// the chmod init container just needs to run the same image as the health API sidecar.
	for i, c := range spec.InitContainers {
		if c.Name == spyreconst.CardManagementHealthApiInitContainerName {
			spec.InitContainers[i].Image = spec.Containers[containerIdx].Image
			spec.InitContainers[i].ImagePullPolicy = spec.Containers[containerIdx].ImagePullPolicy
			break
		}
	}
	return nil
}

// injectCardManagementResourceClaim wires the card-management Pod to the DRA
// ResourceClaimTemplate, binding the container to the managed PF and managed
// VF device requests of a single claim. Only the container's resource claims
// are set; existing cpu/memory limits and requests from the manifest are
// preserved.
//
// The manifest leaves SchedulerName unset, so the Pod uses the default
// scheduler here: device selection is handled by the DRA scheduler plugin via
// the ResourceClaimTemplate, so the spyre-scheduler extender is not needed.
func injectCardManagementResourceClaim(obj *appsv1.DaemonSet) {
	templateName := spyreconst.CardManagementResourceClaimTemplateName
	obj.Spec.Template.Spec.ResourceClaims = []corev1.PodResourceClaim{
		{
			Name:                      spyreconst.CardManagementPodResourceClaimName,
			ResourceClaimTemplateName: &templateName,
		},
	}
	obj.Spec.Template.Spec.Containers[0].Resources.Claims = []corev1.ResourceClaim{
		{Name: spyreconst.CardManagementPodResourceClaimName, Request: spyreconst.DRADeviceRequestManagedPf},
		{Name: spyreconst.CardManagementPodResourceClaimName, Request: spyreconst.DRADeviceRequestManagedVf},
	}
}

// mountCardManagementClaim mounts a PersistentVolumeClaim to a Deployment.
func mountCardManagementClaim(obj *appsv1.DaemonSet, claimName string) {
	mntName := "cardmgmt"
	mntPath := "/cardmgmt"
	volumeSource := corev1.VolumeSource{
		PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
			ClaimName: claimName,
		},
	}
	addVolumeMount(&obj.Spec.Template.Spec.Containers[0], mntName, mntPath, false)
	addVolume(&obj.Spec.Template.Spec, mntName, volumeSource)
}

func TransformDeployment(deployment *appsv1.Deployment, config *spyrev1alpha1.DeploymentConfig, replicas *int32) error {
	if replicas != nil {
		deployment.Spec.Replicas = replicas
	}
	return applyDeployConfig(&deployment.Spec.Template, config)
}

// TransformService transforms metrics exporter service
func TransformMetricsExporterService(obj *corev1.Service, clusterPolicy *spyrev1alpha1.SpyreClusterPolicy) error {
	if clusterPolicy.Spec.MetricsExporter.Port == nil {
		return nil
	}
	config := clusterPolicy.Spec
	port := *config.MetricsExporter.Port
	for i, val := range obj.Spec.Ports {
		if val.Name != spyreconst.MonitorPortName {
			continue
		}
		obj.Spec.Ports[i].Port = port
		return nil
	}
	newPort := corev1.ServicePort{
		Name:       spyreconst.MonitorPortName,
		Port:       port,
		Protocol:   corev1.ProtocolTCP,
		TargetPort: intstr.FromString(spyreconst.MonitorPortName),
	}
	obj.Spec.Ports = append(obj.Spec.Ports, newPort)
	return nil
}

// applyExperimentalModes applies environment variables corresponding to enabled experimental modes.
func applyExperimentalModes(c *corev1.Container, modes []spyrev1alpha1.SpyreClusterPolicyExperimentalMode) {
	for _, mode := range modes {
		setContainerEnv(c, mode.EnvKey(), spyreconst.ModeEnabledValue)
	}
}

// applyPort applies port to specific container for specific env key and port name
func applyPort(c *corev1.Container, port int32, envKey string, portName string) {
	setContainerEnv(c, envKey, fmt.Sprintf("%d", port))
	setContainerPort(c, portName, port)
}

// mountTopologyConfig mounts config map
func mountTopologyConfig(template *corev1.PodTemplateSpec, configmapName string) {
	volumeSource := corev1.VolumeSource{
		ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{
				Name: configmapName,
			},
		},
	}
	addVolumeMount(&(template.Spec.Containers[0]), configmapName, spyreconst.DefaultTopologyFolder, false)
	addVolume(&(template.Spec), configmapName, volumeSource)
}

// addVolumeMounts replaces or appends volume mount if not exists
func addVolumeMount(container *corev1.Container, mntName, mntPath string, readOnly bool) {
	for index, mount := range container.VolumeMounts {
		if mount.Name == mntName {
			container.VolumeMounts[index].MountPath = mntPath
			return
		}
	}
	mnt := corev1.VolumeMount{
		Name:      mntName,
		MountPath: mntPath,
		ReadOnly:  readOnly,
	}
	container.VolumeMounts = append(container.VolumeMounts, mnt)
}

// addVolume replaces or appends volume if not exists
func addVolume(podSpec *corev1.PodSpec, mntName string, volumeSource corev1.VolumeSource) {
	for index, volume := range podSpec.Volumes {
		if volume.Name == mntName {
			podSpec.Volumes[index].VolumeSource = volumeSource
			return
		}
	}
	volume := corev1.Volume{
		Name:         mntName,
		VolumeSource: volumeSource,
	}
	podSpec.Volumes = append(podSpec.Volumes, volume)
}

// setIgnoreMetadataTopology set IgnoreMetadataKey to `true` if init container is not enabled.
// Otherwise, set to `false`.
func setIgnoreMetadataTopology(devicePlugin *appsv1.DaemonSet) {
	ignoreMetadata := fmt.Sprintf("%v", len(devicePlugin.Spec.Template.Spec.InitContainers) == 0)
	setContainerEnv(&devicePlugin.Spec.Template.Spec.Containers[0], spyreconst.IgnoreMetadataKey, ignoreMetadata)
}

func setContainerPort(c *corev1.Container, portName string, port int32) {
	for i, val := range c.Ports {
		if val.Name != portName {
			continue
		}
		c.Ports[i].ContainerPort = port
		return
	}
	newPort := corev1.ContainerPort{
		Name:          portName,
		ContainerPort: port,
		Protocol:      corev1.ProtocolTCP,
	}
	c.Ports = append(c.Ports, newPort)
}

func applyDeployConfig(template *corev1.PodTemplateSpec, config *spyrev1alpha1.DeploymentConfig) error {
	// apply container config to the first container
	if err := applyContainerConfig(&(template.Spec.Containers[0]), config); err != nil {
		return err
	}
	// set image pull secrets
	if len(config.ImagePullSecrets) > 0 {
		for _, secret := range config.ImagePullSecrets { // pragma: allowlist secret
			template.Spec.ImagePullSecrets = append(template.Spec.ImagePullSecrets,
				corev1.LocalObjectReference{Name: secret})
		}
	}
	// set node selector
	if config.NodeSelector != nil {
		template.Spec.NodeSelector = config.NodeSelector
	}

	return nil
}

// applyContainerConfig applies the provided configuration to the given container.
func applyContainerConfig(container *corev1.Container, config *spyrev1alpha1.DeploymentConfig) error {
	img, err := spyrev1alpha1.ImagePath(config.Repository, config.Image, config.Version)
	if err != nil {
		return fmt.Errorf("failed to get image path: %w", err)
	}
	container.Image = img
	// update image pull policy
	container.ImagePullPolicy = spyrev1alpha1.ImagePullPolicy(config.ImagePullPolicy)

	// set resource limits
	if config.Resources != nil {
		// apply resource limits to all containers
		container.Resources = *config.Resources
	}
	// set arguments if specified for driver container
	if len(config.Args) > 0 {
		container.Args = config.Args
	}

	// set/append environment variables for exporter container
	if len(config.Env) > 0 {
		for _, env := range config.Env {
			setContainerEnv(container, env.Name, env.Value)
		}
	}
	return nil
}

// applyExecutePolicy applies executePolicy (default is IfNotPresent)
// If executePolicy is IfNotPresent, inserts condition to skip execution if complete file exists.
func applyExecutePolicy(initContainer *corev1.Container, executePolicy *spyrev1alpha1.ExecutePolicy) {
	policy := spyrev1alpha1.ExecuteIfNotPresent
	if executePolicy != nil {
		policy = *executePolicy
	}
	if policy == spyrev1alpha1.ExecuteAlways {
		setContainerEnv(initContainer, "SKIP_IF_COMPLETED", "false")
	} else {
		setContainerEnv(initContainer, "SKIP_IF_COMPLETED", "true")
	}
}

// applyVerifyP2P
// Set architecture-aware defaults for VERIFY_P2P and privileged
// For amd64: if p2pDMA=true, set VERIFY_P2P=1 and privileged=true
// For other architectures: VERIFY_P2P=0 and privileged=false (defaults from YAML, regardless of p2pDMA flag)
// These defaults can be overridden by user config in applyContainerConfig below
func applyVerifyP2P(initContainer *corev1.Container, nodeArchitecture string, p2pDMA bool) {
	if nodeArchitecture == archAMD64 && p2pDMA {
		setContainerEnv(initContainer, "VERIFY_P2P", "1")
		if initContainer.SecurityContext == nil {
			initContainer.SecurityContext = &corev1.SecurityContext{}
		}
		privileged := true
		initContainer.SecurityContext.Privileged = &privileged
	} else {
		// For non-amd64 architectures, ensure VERIFY_P2P=0 (default from YAML) and privileged=false
		setContainerEnv(initContainer, "VERIFY_P2P", "0")
		if initContainer.SecurityContext == nil {
			initContainer.SecurityContext = &corev1.SecurityContext{}
		}
		privileged := false
		initContainer.SecurityContext.Privileged = &privileged
	}
}

func setContainerEnv(c *corev1.Container, key, value string) {
	for i, val := range c.Env {
		if val.Name != key {
			continue
		}
		c.Env[i].Value = value
		return
	}
	c.Env = append(c.Env, corev1.EnvVar{Name: key, Value: value})
}

func TransformSenlibConfigTemplate(enabled bool, obj *corev1.ConfigMap, configFileName string) (SenlibConfig, error) {
	var senlibConfig SenlibConfig
	senlibData, found := obj.Data[spyreconst.DefaultSenlibConfigFilename]
	if !found {
		return senlibConfig, fmt.Errorf("%s key not found in configmap", spyreconst.DefaultSenlibConfigFilename)
	}
	var err error
	if configFileName == "" {
		configFileName = spyreconst.DefaultSenlibConfigFilename
	}
	if err = json.Unmarshal([]byte(senlibData), &senlibConfig); err == nil {
		senlibConfig.Metric.General.Enable = enabled
		var updatedTemplate []byte
		if updatedTemplate, err = json.Marshal(senlibConfig); err == nil {
			obj.Data[configFileName] = string(updatedTemplate)
			return senlibConfig, nil
		}
	}
	return senlibConfig, fmt.Errorf("failed to decode: %w", err)
}
