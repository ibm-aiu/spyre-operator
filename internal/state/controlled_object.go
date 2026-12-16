/*
 * +-------------------------------------------------------------------+
 * | Copyright (c) 2025, 2026 IBM Corp.                                |
 * | SPDX-License-Identifier: Apache-2.0                               |
 * +-------------------------------------------------------------------+
 */

package state

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	"github.com/go-logr/logr"
	spyrev1alpha1 "github.com/ibm-aiu/spyre-operator/api/v1alpha1"
	spyreconst "github.com/ibm-aiu/spyre-operator/const"
	spyreerr "github.com/ibm-aiu/spyre-operator/pkg/errors"
	secv1 "github.com/openshift/api/security/v1"
	nfdv1alpha1 "github.com/openshift/cluster-nfd-operator/api/v1alpha1"
	secondschedv1 "github.com/openshift/secondary-scheduler-operator/pkg/apis/secondaryscheduler/v1"
	promv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	errMsgFailedToGet = "failed to get %s: %w"
)

var (
	objectControllerMap = map[string]func(*DefaultControlledObject, runtime.Object, string) (ControlledObject, error){
		"ServiceAccount":                   NewServiceAccount,
		"Role":                             NewRole,
		"RoleBinding":                      NewRoleBinding,
		"ClusterRole":                      NewClusterRole,
		"ClusterRoleBinding":               NewClusterRoleBinding,
		"ConfigMap":                        NewConfigMap,
		"DaemonSet":                        NewDaemonSet,
		"Deployment":                       NewDeployment,
		"Service":                          NewService,
		"SecurityContextConstraints":       NewSecurityContextConstraints,
		"PrometheusRule":                   NewPrometheusRule,
		"ServiceMonitor":                   NewServiceMonitor,
		"Issuer":                           NewIssuer,
		"Certificate":                      NewCertificate,
		"SecondaryScheduler":               NewSecondScheduler,
		"ValidatingWebhookConfiguration":   NewValidatingWebhookConfiguration,
		"ValidatingAdmissionPolicy":        NewValidatingAdmissionPolicy,
		"ValidatingAdmissionPolicyBinding": NewValidatingAdmissionPolicyBinding,
		"NodeFeatureRule":                  NewNodeFeatureRule,
		"PersistentVolume":                 NewPersistentVolume,
		"PersistentVolumeClaim":            NewPersistentVolumeClaim,
		"DeviceClass":                      NewDeviceClass,
		"ResourceClaimTemplate":            NewResourceClaimTemplate,
	}
)

// ControlledObject defines abstract of controlled object
type ControlledObject interface {
	GetID() ControlledID
	GetObject() client.Object
	// Fetch gets object from API server and return
	Fetch(context.Context, client.Client) (client.Object, error)
	// Sync gets and checks whether the object is in sync or not, returns synced object
	Sync(context.Context, client.Client) (client.Object, error)
	// Ready checks whether the object is ready for next step
	Ready(context.Context, client.Client) bool
	// TransformByPolicy transform the object using the inputs from clusterPolicy
	TransformByPolicy(scheme *runtime.Scheme, clusterPolicy *spyrev1alpha1.SpyreClusterPolicy, cluster *ClusterState) error
}

// PatchableObject is implemented by controlled objects which must not be written back with Update,
// because the vendored types do not know every field the live object has (e.g., fields added by a newer
// operator) and Update would prune them. Such an object is updated by sending only its managed fields.
type PatchableObject interface {
	// SyncPatch returns the live object, the object modified in place to the desired state,
	// to be sent by client.MergeFrom(live).
	SyncPatch(context.Context, client.Client) (live client.Object, modified client.Object, err error)
}

// DegradedNode describes a node on which a per-node object is permanently unable to become ready
type DegradedNode struct {
	Name   string
	Reason string
}

// DegradableObject is implemented by controlled objects which can be permanently unable to become ready
// on some of the nodes they run on (e.g., a Pod stays unschedulable because no device is available on the node,
// or a container of the Pod keeps failing on creation or at runtime).
// Such an object must not block the other objects from being synced.
type DegradableObject interface {
	// Failing returns the nodes on which the object is failing right now, regardless of the grace period.
	// The failure might be transient. The nodes are held from deploying the later components
	// until the failure is confirmed as degraded or recovered.
	Failing(ctx context.Context, k8sClient client.Client) []DegradedNode
	// Degraded returns the nodes on which the object is permanently, not temporarily, unable to become ready.
	// Returns an empty list if there is no such node.
	Degraded(ctx context.Context, k8sClient client.Client) []DegradedNode
}

// ControlledID identifies controlled object by kind, name, and namespace
type ControlledID struct {
	Kind      string
	Name      string
	Namespace string
}

func (id ControlledID) String() string {
	return fmt.Sprintf("%s/%s (%s)", id.Namespace, id.Name, id.Kind)
}

// DefaultControlledObject defines common functions for default controlled object
type DefaultControlledObject struct {
	ControlledID
	client.Object
	logger logr.Logger
}

func (obj *DefaultControlledObject) GetID() ControlledID {
	return obj.ControlledID
}

// GetObject returns transformed object
func (obj *DefaultControlledObject) GetObject() client.Object {
	obj.SetResourceVersion("")
	return obj.Object
}

// Ready always returns true by default
func (obj *DefaultControlledObject) Ready(context.Context, client.Client) bool {
	return true
}

// TransformByPolicy commonly adds SpyreClusterPolicy as controller reference.
// This will prevent pending controlled object by always deleting the controlled object
// when the SpyreClusterPolicy is deleted.
func (obj *DefaultControlledObject) TransformByPolicy(scheme *runtime.Scheme,
	clusterPolicy *spyrev1alpha1.SpyreClusterPolicy, cluster *ClusterState) error {
	if err := controllerutil.SetControllerReference(clusterPolicy, obj.Object, scheme); err != nil {
		spyreerr.LogErrControllerReferenceSet(obj.logger, err)
		return fmt.Errorf("failed to set controller reference: %w", err)
	}
	return nil
}

// syncOwners commonly sync owner reference when Sync is called
func (obj *DefaultControlledObject) syncOwners(metadata *metav1.ObjectMeta) {
	metadata.OwnerReferences = obj.GetOwnerReferences()
}

// NewControlledObject calls new function according to objectControllerMap
func NewControlledObject(ctx context.Context,
	kind string, targetNamespace string, runtimeObj runtime.Object) (ControlledObject, error) {
	defaultObj, err := newDefaultObject(ctx, kind, targetNamespace, runtimeObj)
	if err != nil {
		return nil, fmt.Errorf("failed to get default object: %w", err)
	}
	newFunc, found := objectControllerMap[kind]
	if !found {
		return nil, fmt.Errorf("unsupported kind %s", kind)
	}
	return newFunc(defaultObj, runtimeObj, targetNamespace)
}

// newDefaultObject returns DefaultControlledObject set by runtime object
func newDefaultObject(ctx context.Context,
	kind string, targetNamespace string, runtimeObj runtime.Object) (*DefaultControlledObject, error) {
	clientObj, ok := runtimeObj.(client.Object)
	if !ok {
		return nil, fmt.Errorf("clientObj: %w", spyreerr.ErrParseFile)
	}
	namespace := clientObj.GetNamespace()
	if namespace == spyreconst.OPERATOR_FILLED {
		namespace = targetNamespace
	}
	controlledID := ControlledID{
		Kind:      kind,
		Name:      clientObj.GetName(),
		Namespace: namespace,
	}
	logger := log.FromContext(ctx).WithValues("id", controlledID)
	return &DefaultControlledObject{
		ControlledID: controlledID,
		logger:       logger,
	}, nil
}

// newSpecificDaemonSet returns name-specific controlled DaemonSet
func newSpecificDaemonSet(obj *appsv1.DaemonSet, ds *DaemonSet) ControlledObject {
	switch {
	case obj.Name == spyreconst.DevicePluginResourceName || obj.Name == spyreconst.DRADriverResourceName:
		return &DevicePluginDaemonset{
			DaemonSet: ds,
		}
	case obj.Name == spyreconst.MonitorResourceName:
		return &MetricsExporterDaemonset{
			DaemonSet: ds,
		}
	case obj.Name == spyreconst.HealthCheckerResourceName:
		return &HealthCheckerDaemonset{
			DaemonSet: ds,
		}
	case strings.HasPrefix(obj.Name, spyreconst.CardManagementResourceName):
		return &CardManagementDaemonset{
			DaemonSet: ds,
		}
	default:
		return ds
	}
}

// objects with corev1 API

type ServiceAccount struct {
	*DefaultControlledObject
	loadedObj *corev1.ServiceAccount
}

func NewServiceAccount(defaultObj *DefaultControlledObject,
	runtimeObj runtime.Object, targetNamespace string) (ControlledObject, error) {
	if obj, ok := runtimeObj.(*corev1.ServiceAccount); ok {
		obj.Namespace = defaultObj.Namespace
		defaultObj.Object = obj
		return &ServiceAccount{
			DefaultControlledObject: defaultObj,
			loadedObj:               obj,
		}, nil
	}
	return nil, spyreerr.ErrParseFile
}

func (obj *ServiceAccount) Fetch(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	fetchObj := &corev1.ServiceAccount{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, fetchObj)
	return fetchObj, err //nolint:wrapcheck
}

func (obj *ServiceAccount) Sync(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	getObj := &corev1.ServiceAccount{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, getObj)
	if err != nil {
		return nil, err //nolint:wrapcheck
	}
	obj.syncOwners(&getObj.ObjectMeta)
	for _, pullSecret := range obj.loadedObj.ImagePullSecrets { // pragma: allowlist secret
		if !slices.Contains(getObj.ImagePullSecrets, pullSecret) {
			getObj.ImagePullSecrets = append(getObj.ImagePullSecrets, pullSecret)
		}
	}
	return getObj, nil
}

type ConfigMap struct {
	*DefaultControlledObject
	loadedObj *corev1.ConfigMap
}

func NewConfigMap(defaultObj *DefaultControlledObject,
	runtimeObj runtime.Object, targetNamespace string) (ControlledObject, error) {
	if obj, ok := runtimeObj.(*corev1.ConfigMap); ok {
		obj.Namespace = defaultObj.Namespace
		defaultObj.Object = obj
		cmObj := ConfigMap{
			DefaultControlledObject: defaultObj,
			loadedObj:               obj,
		}
		switch obj.Name {
		case spyreconst.SenlibConfigTmplName:
			return &SenlibConfigTemplateConfigMap{
				ConfigMap: cmObj,
				data:      obj.DeepCopy().Data,
			}, nil
		case spyreconst.CardManagementConfigName:
			return &CardManagementConfigMap{
				ConfigMap: cmObj,
				data:      obj.DeepCopy().Data,
			}, nil
		case spyreconst.HealthOverrideConfigName:
			return &EditableConfigMap{ConfigMap: cmObj}, nil
		default:
			return &cmObj, nil
		}
	}
	return nil, spyreerr.ErrParseFile
}

func (obj *ConfigMap) Fetch(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	fetchObj := &corev1.ConfigMap{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, fetchObj)
	return fetchObj, err //nolint:wrapcheck
}

func (obj *ConfigMap) Sync(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	getObj := &corev1.ConfigMap{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, getObj)
	if err != nil {
		return nil, err //nolint:wrapcheck
	}
	obj.syncOwners(&getObj.ObjectMeta)
	getObj.Data = obj.loadedObj.Data
	return getObj, nil
}

// EditableConfigMap is a ConfigMap that the administrator edits: the operator creates it from the asset when it does
// not exist, and afterwards puts back only the keys that the asset ships (such as the _README of the health override)
// and refreshes the owner reference. Every other key, and the labels and annotations, belong to the administrator.
// A ConfigMap that is not editable has its whole data set to the asset's at every reconcile, which would erase what
// the administrator entered.
type EditableConfigMap struct {
	ConfigMap
}

// Sync returns the live ConfigMap with the owner references brought up to date and the keys of the asset put back.
// The other keys of the data, and the labels and annotations, of the live object are left as they are, so a key
// shipped by the asset cannot be removed by accident, and an entry of the administrator is never overwritten.
func (obj *EditableConfigMap) Sync(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	getObj := &corev1.ConfigMap{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	if err := k8sClient.Get(ctx, namespacedName, getObj); err != nil {
		return nil, err //nolint:wrapcheck
	}
	obj.syncOwners(&getObj.ObjectMeta)
	if getObj.Data == nil { // a ConfigMap whose entries were all removed has no data at all
		getObj.Data = map[string]string{}
	}
	for k, v := range obj.loadedObj.Data {
		getObj.Data[k] = v
	}
	return getObj, nil
}

type SenlibConfigTemplateConfigMap struct {
	data map[string]string
	ConfigMap
}

func (obj *SenlibConfigTemplateConfigMap) TransformByPolicy(scheme *runtime.Scheme,
	clusterPolicy *spyrev1alpha1.SpyreClusterPolicy, cluster *ClusterState) error {
	obj.loadedObj.Data = map[string]string{}
	for k, v := range obj.data {
		obj.loadedObj.Data[k] = v
	}
	if err := obj.ConfigMap.TransformByPolicy(scheme, clusterPolicy, cluster); err != nil {
		return fmt.Errorf("failed to transform config map: %w", err)
	}
	enabled := metricsExporterEnabled(clusterPolicy)
	if _, err := TransformSenlibConfigTemplate(enabled, obj.loadedObj,
		clusterPolicy.Spec.DevicePlugin.ConfigName); err != nil {
		return fmt.Errorf("failed to update senlib config template: %w", err)
	}
	return nil
}

type CardManagementConfigMap struct {
	data map[string]string
	ConfigMap
}

func (obj *CardManagementConfigMap) TransformByPolicy(scheme *runtime.Scheme,
	clusterPolicy *spyrev1alpha1.SpyreClusterPolicy, cluster *ClusterState) error {
	obj.loadedObj.Data = map[string]string{}
	for k, v := range obj.data {
		obj.loadedObj.Data[k] = v
	}
	if err := obj.ConfigMap.TransformByPolicy(scheme, clusterPolicy, cluster); err != nil {
		return fmt.Errorf("failed to transform config map: %w", err)
	}
	if data, found := obj.loadedObj.Data[spyreconst.CardManagementConfigFile]; found {
		newData := replaceWithNamespace(data, cluster.OperatorNamespace)
		if !clusterPolicy.ExperimentalModeEnabled(spyrev1alpha1.DisableVfMode) {
			newData = replaceFirstFalseWithTrue(newData)
		}
		var err error
		if newData, err = obj.replaceConfig(newData, clusterPolicy.Spec.CardManagement.Config); err != nil {
			return fmt.Errorf("failed to replace config: %w", err)
		}
		obj.loadedObj.Data[spyreconst.CardManagementConfigFile] = newData
	}
	return nil
}

func (obj *CardManagementConfigMap) replaceConfig(data string, config *spyrev1alpha1.CardManagementConfig) (string, error) {
	if config == nil || config.SpyreFilter == nil || config.PfRunnerImage == nil || config.VfRunnerImage == nil {
		return data, fmt.Errorf("some values in config is nil %v", config)
	}
	data = replacePlaceHolder(data, spyreconst.FILTER_OPERATOR_FILLED, *config.SpyreFilter)
	data = replacePlaceHolder(data, spyreconst.PFIMAGE_OPERATOR_FILLED, *config.PfRunnerImage)
	data = replacePlaceHolder(data, spyreconst.VFIMAGE_OPERATOR_FILLED, *config.VfRunnerImage)
	return data, nil
}

type Service struct {
	*DefaultControlledObject
	loadedObj *corev1.Service
}

func NewService(defaultObj *DefaultControlledObject,
	runtimeObj runtime.Object, targetNamespace string) (ControlledObject, error) {
	if obj, ok := runtimeObj.(*corev1.Service); ok {
		obj.Namespace = defaultObj.Namespace
		defaultObj.Object = obj
		svc := Service{
			DefaultControlledObject: defaultObj,
			loadedObj:               obj,
		}
		if obj.Name == spyreconst.MonitorResourceName {
			return &MetricsExporterService{
				spec:    obj.Spec,
				Service: svc,
			}, nil
		}
		return &svc, nil
	}
	return nil, spyreerr.ErrParseFile
}

func (obj *Service) Fetch(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	fetchObj := &corev1.Service{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, fetchObj)
	return fetchObj, err //nolint:wrapcheck
}

func (obj *Service) Sync(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	getObj, err := obj.get(ctx, k8sClient)
	if err != nil {
		return nil, err //nolint:wrapcheck
	}
	obj.syncOwners(&getObj.ObjectMeta)
	getObj.Spec = obj.loadedObj.Spec
	return getObj, nil
}

func (obj *Service) get(ctx context.Context,
	k8sClient client.Client) (*corev1.Service, error) {
	getObj := &corev1.Service{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, getObj)
	return getObj, err //nolint:wrapcheck
}

// dependsOnEndpoints tells that the service is ready only if the Pods behind it are serving
func (obj *Service) dependsOnEndpoints() {
	// Intentionally empty: the method only marks the Service as an endpointDependent.
}

func (obj *Service) Ready(ctx context.Context, k8sClient client.Client) bool {
	logger := log.FromContext(ctx)
	getObj, err := obj.get(ctx, k8sClient)
	if err != nil {
		logger.Info(errMsgFailedToGet, obj.GetID(), err)
		return false
	}

	// List EndpointSlices for the service
	endpointSliceList := &discoveryv1.EndpointSliceList{}
	listOpts := []client.ListOption{
		client.InNamespace(getObj.Namespace),
		client.MatchingLabels{
			discoveryv1.LabelServiceName: getObj.Name,
		},
	}

	err = k8sClient.List(ctx, endpointSliceList, listOpts...)
	if err != nil {
		spyreerr.LogErrGet(logger, err)
		return false
	}

	// A service whose DaemonSets have no pod desired (e.g., all the nodes are held by the taint of a failing
	// component, or no node is labeled) has no endpoint and never will, which is not a failure of the service.
	if obj.selectsOnlyEmptyDaemonSets(ctx, k8sClient, getObj) {
		logger.Info(fmt.Sprintf("%s is ready: the daemon sets behind it have no desired pod", obj.ControlledID))
		return true
	}

	if len(endpointSliceList.Items) == 0 {
		logger.Info("no endpoint slices found")
		return false
	}

	// Check if any endpoint slice has ready endpoints
	for _, endpointSlice := range endpointSliceList.Items {
		for _, endpoint := range endpointSlice.Endpoints {
			if endpoint.Conditions.Ready != nil && *endpoint.Conditions.Ready {
				if len(endpoint.Addresses) > 0 {
					logger.Info(fmt.Sprintf("%s is ready", obj.ControlledID))
					return true
				}
			}
		}
	}

	logger.Info("no ready endpoints with addresses found")
	return false
}

// selectsOnlyEmptyDaemonSets returns true if the service selects at least one DaemonSet and every selected
// DaemonSet has been observed by the controller with no pod desired.
func (obj *Service) selectsOnlyEmptyDaemonSets(ctx context.Context, k8sClient client.Client, svc *corev1.Service) bool {
	if len(svc.Spec.Selector) == 0 {
		return false
	}
	dsList := &appsv1.DaemonSetList{}
	if err := k8sClient.List(ctx, dsList, client.InNamespace(svc.Namespace)); err != nil {
		return false
	}
	selector := labels.SelectorFromSet(svc.Spec.Selector)
	selected := 0
	for i := range dsList.Items {
		ds := &dsList.Items[i]
		if !selector.Matches(labels.Set(ds.Spec.Template.Labels)) {
			continue
		}
		if ds.Status.ObservedGeneration < ds.Generation || ds.Status.DesiredNumberScheduled != 0 {
			return false
		}
		selected++
	}
	return selected > 0
}

type MetricsExporterService struct {
	spec corev1.ServiceSpec
	Service
}

func (obj *MetricsExporterService) TransformByPolicy(scheme *runtime.Scheme,
	clusterPolicy *spyrev1alpha1.SpyreClusterPolicy, cluster *ClusterState) error {
	obj.loadedObj.Spec = *obj.spec.DeepCopy()
	if err := obj.Service.TransformByPolicy(scheme, clusterPolicy, cluster); err != nil {
		return fmt.Errorf("failed to transform service: %w", err)
	}
	if port := clusterPolicy.Spec.MetricsExporter.Port; port != nil {
		for i, val := range obj.loadedObj.Spec.Ports {
			if val.Name != spyreconst.MonitorPortName {
				continue
			}
			obj.loadedObj.Spec.Ports[i].Port = *port
			return nil
		}
		newPort := corev1.ServicePort{
			Name:       spyreconst.MonitorPortName,
			Port:       *port,
			Protocol:   corev1.ProtocolTCP,
			TargetPort: intstr.FromString(spyreconst.MonitorPortName),
		}
		obj.loadedObj.Spec.Ports = append(obj.loadedObj.Spec.Ports, newPort)
	}
	return nil
}

type PersistentVolume struct {
	*DefaultControlledObject
	loadedObj *corev1.PersistentVolume
}

func NewPersistentVolume(defaultObj *DefaultControlledObject,
	runtimeObj runtime.Object, targetNamespace string) (ControlledObject, error) {
	if obj, ok := runtimeObj.(*corev1.PersistentVolume); ok {
		obj.Namespace = defaultObj.Namespace
		defaultObj.Object = obj
		pv := PersistentVolume{
			DefaultControlledObject: defaultObj,
			loadedObj:               obj,
		}
		return &pv, nil
	}
	return nil, spyreerr.ErrParseFile
}

func (obj *PersistentVolume) Fetch(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	fetchObj := &corev1.PersistentVolume{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, fetchObj)
	return fetchObj, err //nolint:wrapcheck
}

func (obj *PersistentVolume) Sync(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	getObj, err := obj.get(ctx, k8sClient)
	if err != nil {
		return nil, err //nolint:wrapcheck
	}
	obj.syncOwners(&getObj.ObjectMeta)
	getObj.Spec = obj.loadedObj.Spec
	return getObj, nil
}

func (obj *PersistentVolume) get(ctx context.Context,
	k8sClient client.Client) (*corev1.PersistentVolume, error) {
	getObj := &corev1.PersistentVolume{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, getObj)
	return getObj, err //nolint:wrapcheck
}

func (obj *PersistentVolume) Ready(ctx context.Context, k8sClient client.Client) bool {
	logger := log.FromContext(ctx)
	getObj, err := obj.get(ctx, k8sClient)
	if err != nil {
		logger.Info(errMsgFailedToGet, obj.GetID(), err)
		return false
	}
	pvObj := types.NamespacedName{
		Name:      getObj.Name,
		Namespace: getObj.Namespace,
	}
	pv := &corev1.PersistentVolume{}

	err = k8sClient.Get(ctx, pvObj, pv)
	if err != nil {
		spyreerr.LogErrGet(logger, err)
		return false
	}
	return pv.Status.Phase == corev1.VolumeAvailable || pv.Status.Phase == corev1.VolumeBound
}

type PersistentVolumeClaim struct {
	*DefaultControlledObject
	loadedObj *corev1.PersistentVolumeClaim
}

func NewPersistentVolumeClaim(defaultObj *DefaultControlledObject,
	runtimeObj runtime.Object, targetNamespace string) (ControlledObject, error) {
	if obj, ok := runtimeObj.(*corev1.PersistentVolumeClaim); ok {
		obj.Namespace = defaultObj.Namespace
		defaultObj.Object = obj
		pvc := PersistentVolumeClaim{
			DefaultControlledObject: defaultObj,
			loadedObj:               obj,
		}
		return &pvc, nil
	}
	return nil, spyreerr.ErrParseFile
}

func (obj *PersistentVolumeClaim) Fetch(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	fetchObj := &corev1.PersistentVolumeClaim{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, fetchObj)
	return fetchObj, err //nolint:wrapcheck
}

func (obj *PersistentVolumeClaim) Sync(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	getObj, err := obj.get(ctx, k8sClient)
	if err != nil {
		return nil, err //nolint:wrapcheck
	}
	obj.syncOwners(&getObj.ObjectMeta)
	getObj.Spec = obj.loadedObj.Spec
	return getObj, nil
}

func (obj *PersistentVolumeClaim) get(ctx context.Context,
	k8sClient client.Client) (*corev1.PersistentVolumeClaim, error) {
	getObj := &corev1.PersistentVolumeClaim{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, getObj)
	return getObj, err //nolint:wrapcheck
}

func (obj *PersistentVolumeClaim) Ready(ctx context.Context, k8sClient client.Client) bool {
	logger := log.FromContext(ctx)
	getObj, err := obj.get(ctx, k8sClient)
	if err != nil {
		logger.Info(errMsgFailedToGet, obj.GetID(), err)
		return false
	}
	pvcObj := types.NamespacedName{
		Name:      getObj.Name,
		Namespace: getObj.Namespace,
	}
	pvc := &corev1.PersistentVolumeClaim{}

	err = k8sClient.Get(ctx, pvcObj, pvc)
	if err != nil {
		spyreerr.LogErrGet(logger, err)
		return false
	}
	return pvc.Status.Phase == corev1.ClaimBound
}

// objects with appsv1 API

type DaemonSet struct {
	*DefaultControlledObject
	loadedObj *appsv1.DaemonSet
	spec      corev1.PodTemplateSpec
}

func NewDaemonSet(defaultObj *DefaultControlledObject,
	runtimeObj runtime.Object, targetNamespace string) (ControlledObject, error) {
	if obj, ok := runtimeObj.(*appsv1.DaemonSet); ok {
		obj.Namespace = defaultObj.Namespace
		defaultObj.Object = obj
		ds := &DaemonSet{
			DefaultControlledObject: defaultObj,
			loadedObj:               obj,
			spec:                    obj.Spec.Template,
		}
		return newSpecificDaemonSet(obj, ds), nil
	}
	return nil, spyreerr.ErrParseFile
}

func (obj *DaemonSet) get(ctx context.Context,
	k8sClient client.Client) (*appsv1.DaemonSet, error) {
	getObj := &appsv1.DaemonSet{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, getObj)
	return getObj, err //nolint:wrapcheck
}

func (obj *DaemonSet) Fetch(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	fetchObj := &appsv1.DaemonSet{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, fetchObj)
	return fetchObj, err //nolint:wrapcheck
}

func (obj *DaemonSet) Sync(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	getObj, err := obj.get(ctx, k8sClient)
	if err != nil {
		return nil, err //nolint:wrapcheck
	}
	obj.syncOwners(&getObj.ObjectMeta)
	getObj.Spec = obj.loadedObj.Spec
	return getObj, nil
}

var _ DegradableObject = &DaemonSet{}

// containerFailureGracePeriod is how long a container of a DaemonSet Pod must be continuously failing on creation
// before the failure is regarded as permanent. It absorbs transient failures
// (e.g., a ConfigMap or a Secret which is about to be created). A runtime crash does not wait for it.
var containerFailureGracePeriod = 1 * time.Minute

// containerCrashRestartThreshold is the number of restarts of a container which exits with a non-zero code
// at runtime (e.g., exit 1) before the crash is regarded as permanent (degraded), instantly.
const containerCrashRestartThreshold = 3

// containerFailingRestartThreshold is the number of restarts of a container which exits with a non-zero code
// at runtime before the container is regarded as failing, i.e., the node is held from deploying the later
// components while waiting for the failure to be confirmed as degraded.
const containerFailingRestartThreshold = 1

// containerCrashLoopReason is the waiting reason of a container which keeps crashing at runtime
const containerCrashLoopReason = "CrashLoopBackOff"

// containerCreationFailureReasons are the waiting reasons of a container which explicitly fail on creation
var containerCreationFailureReasons = []string{
	"CreateContainerConfigError",
	"CreateContainerError",
	"RunContainerError",
	"InvalidImageName",
}

// addDegradedToleration lets the Pod tolerate the NoSchedule taint put on a degraded node
// by the operator for the component so that the Pod is able to recover from it.
func (obj *DaemonSet) addDegradedToleration(component string) {
	podSpec := &obj.loadedObj.Spec.Template.Spec
	key := degradedTaintKey(component)
	for _, t := range podSpec.Tolerations {
		if t.Key == key {
			return
		}
	}
	podSpec.Tolerations = append(podSpec.Tolerations, corev1.Toleration{
		Key:      key,
		Operator: corev1.TolerationOpExists,
		Effect:   corev1.TaintEffectNoSchedule,
	})
}

// Failing returns the nodes on which a container of the DaemonSet Pod is failing right now on creation
// (e.g., CreateContainerConfigError) or at runtime (non-zero exit code, e.g., exit 1, restarted) regardless
// of the grace period. The failure might be transient and is confirmed later by Degraded.
func (obj *DaemonSet) Failing(ctx context.Context, k8sClient client.Client) []DegradedNode {
	return obj.failedNodes(ctx, k8sClient, false)
}

// Degraded returns the nodes on which a container of the DaemonSet Pod has been failing over the grace period
// on creation (e.g., CreateContainerConfigError) or at runtime (non-zero exit code, e.g., exit 1, repeatedly).
func (obj *DaemonSet) Degraded(ctx context.Context, k8sClient client.Client) []DegradedNode {
	return obj.failedNodes(ctx, k8sClient, true)
}

// heldByTaint returns true if the DaemonSet has no Pod only because every node it is meant for carries the
// degraded taint of another component which the Pod does not tolerate, i.e., the DaemonSet is held back
// from the nodes by the failure of an earlier component, and so can never become ready until they recover.
func (obj *DaemonSet) heldByTaint(ctx context.Context, k8sClient client.Client) bool {
	ds, err := obj.get(ctx, k8sClient)
	if err != nil || ds.Status.DesiredNumberScheduled != 0 {
		return false
	}
	nodeList := &corev1.NodeList{}
	if err := k8sClient.List(ctx, nodeList,
		client.MatchingLabels(ds.Spec.Template.Spec.NodeSelector)); err != nil || len(nodeList.Items) == 0 {
		return false
	}
	for i := range nodeList.Items {
		if !heldNode(&nodeList.Items[i], ds.Spec.Template.Spec.Tolerations) {
			return false
		}
	}
	return true
}

// heldNode returns true if the node has a degraded taint which none of the tolerations tolerates
func heldNode(node *corev1.Node, tolerations []corev1.Toleration) bool {
	for _, taint := range node.Spec.Taints {
		if taint.Effect != corev1.TaintEffectNoSchedule || !isDegradedTaintKey(taint.Key) {
			continue
		}
		if !slices.ContainsFunc(tolerations, func(t corev1.Toleration) bool { return t.Key == taint.Key }) {
			return true
		}
	}
	return false
}

// failedNodes returns the nodes on which a container of the DaemonSet Pod is failing.
// When confirmed is true, the failure must have lasted over the grace period and the restarts must have piled up.
func (obj *DaemonSet) failedNodes(ctx context.Context, k8sClient client.Client, confirmed bool) []DegradedNode {
	logger := log.FromContext(ctx)
	ds, err := obj.get(ctx, k8sClient)
	if err != nil {
		return nil
	}
	podList := &corev1.PodList{}
	if err := k8sClient.List(ctx, podList, client.InNamespace(ds.Namespace),
		client.MatchingLabels(ds.Spec.Template.Labels)); err != nil {
		logger.Info("failed to list daemon set pods", "name", ds.Name, "error", err)
		return nil
	}
	failed := []DegradedNode{}
	found := map[string]struct{}{}
	for i := range podList.Items {
		pod := &podList.Items[i]
		// a Pod on its way out is about to be replaced, its failures are stale
		if pod.Spec.NodeName == "" || pod.DeletionTimestamp != nil || !metav1.IsControlledBy(pod, ds) {
			continue
		}
		if _, dup := found[pod.Spec.NodeName]; dup {
			continue
		}
		if reason, failing := containerFailure(pod, confirmed); failing {
			logger.Info("daemon set pod has a failing container", "name", ds.Name,
				"node", pod.Spec.NodeName, "confirmed", confirmed, "reason", reason)
			found[pod.Spec.NodeName] = struct{}{}
			failed = append(failed, DegradedNode{Name: pod.Spec.NodeName, Reason: reason})
		}
	}
	return failed
}

// containerFailure returns the reason if a (init) container of the Pod is failing on creation or at runtime.
// When confirmed is true, a creation failure must have lasted over the grace period, and a runtime crash
// must have restarted the container enough, which is confirmed instantly without waiting for the grace period.
// A Pod in the Failed phase (e.g., rejected on admission with UnexpectedAdmissionError) is terminal and is never
// restarted, so it is regarded as failing and degraded immediately regardless of the grace period.
func containerFailure(pod *corev1.Pod, confirmed bool) (string, bool) {
	if pod.Status.Phase == corev1.PodFailed {
		return fmt.Sprintf("pod %s failed: %s: %s", pod.Name, pod.Status.Reason, pod.Status.Message), true
	}
	if pod.Status.Phase != corev1.PodPending && pod.Status.Phase != corev1.PodRunning {
		return "", false
	}
	restartThreshold := int32(containerFailingRestartThreshold)
	if confirmed {
		restartThreshold = containerCrashRestartThreshold
	}
	creationConfirmed := !confirmed || failingOverGracePeriod(pod)
	statuses := slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses)
	for i := range statuses {
		if reason, failing := containerStatusFailure(pod, &statuses[i], restartThreshold, creationConfirmed); failing {
			return reason, true
		}
	}
	return "", false
}

// containerStatusFailure returns the reason if the container is failing on creation (when creationConfirmed),
// or keeps exiting with a non-zero code at runtime after restarted the threshold times.
func containerStatusFailure(pod *corev1.Pod, status *corev1.ContainerStatus,
	restartThreshold int32, creationConfirmed bool) (string, bool) {
	waiting := status.State.Waiting
	if waiting != nil && slices.Contains(containerCreationFailureReasons, waiting.Reason) {
		if !creationConfirmed {
			return "", false
		}
		return fmt.Sprintf("container %s of pod %s failed on creation: %s: %s",
			status.Name, pod.Name, waiting.Reason, waiting.Message), true
	}
	if status.RestartCount < restartThreshold {
		return "", false
	}
	// the container is currently crashing: backing off after exit, or just exited with a non-zero code
	var terminated *corev1.ContainerStateTerminated
	switch {
	case waiting != nil && waiting.Reason == containerCrashLoopReason:
		terminated = status.LastTerminationState.Terminated
	case status.State.Terminated != nil:
		terminated = status.State.Terminated
	}
	if terminated == nil || terminated.ExitCode == 0 {
		return "", false
	}
	return fmt.Sprintf("container %s of pod %s keeps failing at runtime (restarts: %d): exit code %d: %s %s",
		status.Name, pod.Name, status.RestartCount, terminated.ExitCode, terminated.Reason, terminated.Message), true
}

// failingOverGracePeriod returns true if the Pod has not been ready over the grace period.
// The time is taken from the transition of the ContainersReady condition, or the start time of the Pod.
func failingOverGracePeriod(pod *corev1.Pod) bool {
	since := pod.CreationTimestamp.Time
	if pod.Status.StartTime != nil {
		since = pod.Status.StartTime.Time
	}
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.ContainersReady && cond.Status == corev1.ConditionFalse {
			since = cond.LastTransitionTime.Time
			break
		}
	}
	return time.Since(since) >= containerFailureGracePeriod
}

func (obj *DaemonSet) Ready(ctx context.Context, k8sClient client.Client) bool {
	logger := log.FromContext(ctx)
	getObj, err := obj.get(ctx, k8sClient)
	if err != nil {
		logger.Info(errMsgFailedToGet, obj.GetID(), err)
		return false
	}

	// New: spec has been written but the controller hasn't
	// observed the new generation yet — status is stale, not ready.
	if getObj.Status.ObservedGeneration < getObj.Generation {
		logger.Info("controller has not observed the latest generation yet",
			"name", getObj.Name,
			"generation", getObj.Generation,
			"observedGeneration", getObj.Status.ObservedGeneration)
		return false
	}

	if strings.HasPrefix(obj.Name, "spyre-card-management") {
		s := getObj.Status
		n := s.DesiredNumberScheduled
		ok := s.CurrentNumberScheduled == n && s.NumberReady == n &&
			s.UpdatedNumberScheduled == n && s.NumberAvailable == n
		if !ok {
			logger.Info("not in a desired status", "name", getObj.Name,
				"desired", n, "current", s.CurrentNumberScheduled,
				"ready", s.NumberReady, "up-to-date", s.UpdatedNumberScheduled,
				"available", getObj.Status.NumberAvailable)
		}
		return ok
	}

	if getObj.Status.NumberReady == 0 {
		logger.Info("number of ready pods in daemon set zero", "name", getObj.Name)
		return false
	}
	if getObj.Status.NumberUnavailable > 0 {
		logger.Info("number of unavailable pods in daemon set greater than zero",
			"name", getObj.Name, "unavailable", getObj.Status.NumberUnavailable)
		return false
	}
	if getObj.Status.UpdatedNumberScheduled != getObj.Status.DesiredNumberScheduled {
		logger.Info("number of updated pods in daemon is not equal to desired number yet",
			"name", getObj.Name, "updated", getObj.Status.UpdatedNumberScheduled)
		return false
	}
	return true
}

type DevicePluginDaemonset struct {
	*DaemonSet
}

func (obj *DevicePluginDaemonset) TransformByPolicy(scheme *runtime.Scheme,
	clusterPolicy *spyrev1alpha1.SpyreClusterPolicy, cluster *ClusterState) error {
	obj.loadedObj.Spec.Template = *obj.spec.DeepCopy()
	if err := obj.DefaultControlledObject.TransformByPolicy(scheme, clusterPolicy, cluster); err != nil {
		return fmt.Errorf("failed to transform default controlled object: %w", err)
	}
	if err := TransformDevicePlugin(obj.loadedObj, &clusterPolicy.Spec, cluster.nodeArchitecture,
		cluster.GetLogLevel(), cluster.topologyConfigMapExist); err != nil {
		return fmt.Errorf("failed to transform device plugin: %w", err)
	}
	return nil
}

type MetricsExporterDaemonset struct {
	*DaemonSet
}

func (obj *MetricsExporterDaemonset) TransformByPolicy(scheme *runtime.Scheme,
	clusterPolicy *spyrev1alpha1.SpyreClusterPolicy, cluster *ClusterState) error {
	obj.loadedObj.Spec.Template = *obj.spec.DeepCopy()
	if err := obj.DefaultControlledObject.TransformByPolicy(scheme, clusterPolicy, cluster); err != nil {
		return fmt.Errorf("failed to transform default controlled object: %w", err)
	}
	if err := TransformMetricsExporter(obj.loadedObj, &clusterPolicy.Spec, cluster.nodeArchitecture); err != nil {
		return fmt.Errorf("failed to transform metrics exporter: %w", err)
	}
	return nil
}

type HealthCheckerDaemonset struct {
	*DaemonSet
}

func (obj *HealthCheckerDaemonset) TransformByPolicy(scheme *runtime.Scheme,
	clusterPolicy *spyrev1alpha1.SpyreClusterPolicy, cluster *ClusterState) error {
	obj.loadedObj.Spec.Template = *obj.spec.DeepCopy()
	if err := obj.DefaultControlledObject.TransformByPolicy(scheme, clusterPolicy, cluster); err != nil {
		return fmt.Errorf("failed to transform default controlled object: %w", err)
	}
	if err := TransformHealthChecker(obj.loadedObj, &clusterPolicy.Spec, cluster.GetLogLevel()); err != nil {
		return fmt.Errorf("failed to transform device plugin: %w", err)
	}
	return nil
}

type Deployment struct {
	*DefaultControlledObject
	loadedObj *appsv1.Deployment
	spec      corev1.PodTemplateSpec
}

func NewDeployment(defaultObj *DefaultControlledObject,
	runtimeObj runtime.Object, targetNamespace string) (ControlledObject, error) {
	if obj, ok := runtimeObj.(*appsv1.Deployment); ok {
		obj.Namespace = defaultObj.Namespace
		defaultObj.Object = obj
		deploy := &Deployment{
			DefaultControlledObject: defaultObj,
			loadedObj:               obj,
			spec:                    obj.Spec.Template,
		}
		switch obj.Name {
		case spyreconst.ValidatorResourceName:
			return &PodValidatorDeployment{
				Deployment: deploy,
			}, nil
		default:
			return deploy, nil
		}
	}
	return nil, spyreerr.ErrParseFile
}

func (obj *Deployment) Fetch(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	fetchObj := &appsv1.Deployment{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, fetchObj)
	return fetchObj, err //nolint:wrapcheck
}

func (obj *Deployment) Sync(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	getObj, err := obj.get(ctx, k8sClient)
	if err != nil {
		return nil, err //nolint:wrapcheck
	}
	obj.syncOwners(&getObj.ObjectMeta)
	getObj.Spec = obj.loadedObj.Spec
	return getObj, nil
}

func (obj *Deployment) get(ctx context.Context,
	k8sClient client.Client) (*appsv1.Deployment, error) {
	getObj := &appsv1.Deployment{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, getObj)
	return getObj, err //nolint:wrapcheck
}

func (obj *Deployment) Ready(ctx context.Context, k8sClient client.Client) bool {
	logger := log.FromContext(ctx)
	getObj, err := obj.get(ctx, k8sClient)
	if err != nil {
		logger.Info("failed to get object", "id", obj.GetID(), "error", err)
		return false
	}
	return getObj.Status.UnavailableReplicas == 0 && getObj.Status.AvailableReplicas > 0
}

type PodValidatorDeployment struct {
	*Deployment
}

func (obj *PodValidatorDeployment) TransformByPolicy(scheme *runtime.Scheme,
	clusterPolicy *spyrev1alpha1.SpyreClusterPolicy, cluster *ClusterState) error {
	obj.loadedObj.Spec.Template = *obj.spec.DeepCopy()
	if err := obj.DefaultControlledObject.TransformByPolicy(scheme, clusterPolicy, cluster); err != nil {
		return fmt.Errorf("failed to transform default controlled object: %w", err)
	}
	if err := TransformPodValidator(obj.loadedObj, clusterPolicy); err != nil {
		return fmt.Errorf("failed to transform validator: %w", err)
	}
	return nil
}

// Ready of PodValidatorDeployment needs to skip to let service deployed next
func (obj *PodValidatorDeployment) Ready(ctx context.Context, k8sClient client.Client) bool {
	logger := log.FromContext(ctx)
	_, err := obj.get(ctx, k8sClient)
	if err != nil {
		logger.Info(errMsgFailedToGet, obj.GetID(), err)
		return false
	}
	return true
}

// cardMgmtUnschedulableGracePeriod is how long a card management Pod must be continuously unschedulable
// before the shortage of devices is regarded as permanent. It absorbs transient scheduling churn.
var cardMgmtUnschedulableGracePeriod = 2 * time.Minute

type CardManagementDaemonset struct {
	*DaemonSet
}

var _ DegradableObject = &CardManagementDaemonset{}

// Degraded returns the node when the card management Pod of this node is pending permanently
// because the Spyre devices requested by the Pod are not available on the node,
// i.e., the Pod has been unschedulable over the grace period and
// the free devices (allocatable - held by other Pods) are fewer than the requested.
// The node is also degraded when a container of the Pod is failing on creation.
func (obj *CardManagementDaemonset) Degraded(ctx context.Context, k8sClient client.Client) []DegradedNode {
	if degraded := obj.deviceShortageDegraded(ctx, k8sClient); len(degraded) > 0 {
		return degraded
	}
	return obj.DaemonSet.Degraded(ctx, k8sClient)
}

func (obj *CardManagementDaemonset) deviceShortageDegraded(ctx context.Context, k8sClient client.Client) []DegradedNode {
	logger := log.FromContext(ctx)
	nodeName := obj.loadedObj.Spec.Template.Spec.NodeSelector[kubernetesHostnameLabel]
	ds, err := obj.get(ctx, k8sClient)
	if err != nil || nodeName == "" {
		return nil
	}
	podList := &corev1.PodList{}
	if err := k8sClient.List(ctx, podList, client.InNamespace(ds.Namespace),
		client.MatchingLabels(ds.Spec.Template.Labels)); err != nil {
		logger.Info("failed to list card management pods", "name", ds.Name, "error", err)
		return nil
	}
	for i := range podList.Items {
		pod := &podList.Items[i]
		if !metav1.IsControlledBy(pod, ds) || !unschedulableOverGracePeriod(pod) {
			continue
		}
		if reason, short := deviceShortage(ctx, k8sClient, nodeName, pod); short {
			logger.Info("card management is degraded", "node", nodeName, "reason", reason)
			return []DegradedNode{{Name: nodeName, Reason: reason}}
		}
	}
	return nil
}

// unschedulableOverGracePeriod returns true if the Pod is pending as unschedulable over the grace period
func unschedulableOverGracePeriod(pod *corev1.Pod) bool {
	if pod.Status.Phase != corev1.PodPending {
		return false
	}
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodScheduled && cond.Status == corev1.ConditionFalse &&
			cond.Reason == corev1.PodReasonUnschedulable {
			return time.Since(cond.LastTransitionTime.Time) >= cardMgmtUnschedulableGracePeriod
		}
	}
	return false
}

// deviceShortage checks if free PF devices on the node are fewer than those requested by the Pod.
// The devices are short when they are not in the node's allocatable list or are held by other Pods.
func deviceShortage(ctx context.Context, k8sClient client.Client, nodeName string, pod *corev1.Pod) (string, bool) {
	logger := log.FromContext(ctx)
	pfName := corev1.ResourceName(spyreconst.ResourcePrefix + "/" + spyreconst.PfResourceName)
	requested := podExtendedResource(pod, pfName)
	if requested.IsZero() {
		return "", false
	}
	node := &corev1.Node{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, node); err != nil {
		logger.Info("failed to get node", "node", nodeName, "error", err)
		return "", false
	}
	nodePods := &corev1.PodList{}
	if err := k8sClient.List(ctx, nodePods, client.MatchingFields{"spec.nodeName": nodeName}); err != nil {
		logger.Info("failed to list pods on node", "node", nodeName, "error", err)
		return "", false
	}
	used := resource.Quantity{}
	for i := range nodePods.Items {
		p := &nodePods.Items[i]
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		used.Add(podExtendedResource(p, pfName))
	}
	allocatable := node.Status.Allocatable[pfName]
	free := allocatable.DeepCopy()
	free.Sub(used)
	if free.Cmp(requested) >= 0 {
		return "", false
	}
	return fmt.Sprintf("card management pod is unschedulable as devices are not available "+
		"(%s requested: %s, allocatable: %s, held by other pods: %s)",
		pfName, requested.String(), allocatable.String(), used.String()), true
}

// podExtendedResource sums up the quantity of the resource requested by the containers of the Pod
func podExtendedResource(pod *corev1.Pod, name corev1.ResourceName) resource.Quantity {
	total := resource.Quantity{}
	for _, c := range pod.Spec.Containers {
		if q, ok := c.Resources.Requests[name]; ok {
			total.Add(q)
		} else if q, ok := c.Resources.Limits[name]; ok {
			total.Add(q)
		}
	}
	return total
}

func (obj *CardManagementDaemonset) TransformByPolicy(scheme *runtime.Scheme,
	clusterPolicy *spyrev1alpha1.SpyreClusterPolicy, cluster *ClusterState) error {
	obj.loadedObj.Spec.Template = *obj.spec.DeepCopy()
	if err := obj.DefaultControlledObject.TransformByPolicy(scheme, clusterPolicy, cluster); err != nil {
		return fmt.Errorf("failed to transform default controlled object: %w", err)
	}
	if err := TransformCardManagement(obj.loadedObj, clusterPolicy, cluster, cluster.cardMgmtPvcExist); err != nil {
		return fmt.Errorf("failed to transform card management: %w", err)
	}
	return nil
}

// objects with rbacv1 API

type Role struct {
	*DefaultControlledObject
	loadedObj *rbacv1.Role
}

func NewRole(defaultObj *DefaultControlledObject,
	runtimeObj runtime.Object, targetNamespace string) (ControlledObject, error) {
	if obj, ok := runtimeObj.(*rbacv1.Role); ok {
		obj.Namespace = defaultObj.Namespace
		defaultObj.Object = obj
		return &Role{
			DefaultControlledObject: defaultObj,
			loadedObj:               obj,
		}, nil
	}
	return nil, spyreerr.ErrParseFile
}

func (obj *Role) Fetch(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	fetchObj := &rbacv1.Role{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, fetchObj)
	return fetchObj, err //nolint:wrapcheck
}

func (obj *Role) Sync(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	getObj := &rbacv1.Role{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, getObj)
	if err != nil {
		return nil, err //nolint:wrapcheck
	}
	obj.syncOwners(&getObj.ObjectMeta)
	getObj.Rules = obj.loadedObj.Rules
	return getObj, nil
}

type RoleBinding struct {
	*DefaultControlledObject
	loadedObj *rbacv1.RoleBinding
}

func NewRoleBinding(defaultObj *DefaultControlledObject,
	runtimeObj runtime.Object, targetNamespace string) (ControlledObject, error) {
	if obj, ok := runtimeObj.(*rbacv1.RoleBinding); ok {
		obj.Namespace = defaultObj.Namespace
		defaultObj.Object = obj
		for idx := range obj.Subjects {
			if obj.Subjects[idx].Namespace == spyreconst.OPERATOR_FILLED {
				obj.Subjects[idx].Namespace = targetNamespace
			}
		}
		return &RoleBinding{
			DefaultControlledObject: defaultObj,
			loadedObj:               obj,
		}, nil
	}
	return nil, spyreerr.ErrParseFile
}

func (obj *RoleBinding) Fetch(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	fetchObj := &rbacv1.RoleBinding{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, fetchObj)
	return fetchObj, err //nolint:wrapcheck
}

func (obj *RoleBinding) Sync(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	getObj := &rbacv1.RoleBinding{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, getObj)
	if err != nil {
		return nil, err //nolint:wrapcheck
	}
	obj.syncOwners(&getObj.ObjectMeta)
	getObj.Subjects = obj.loadedObj.Subjects
	getObj.RoleRef = obj.loadedObj.RoleRef
	return getObj, nil
}

type ClusterRole struct {
	*DefaultControlledObject
	loadedObj *rbacv1.ClusterRole
}

func NewClusterRole(defaultObj *DefaultControlledObject,
	runtimeObj runtime.Object, targetNamespace string) (ControlledObject, error) {
	if obj, ok := runtimeObj.(*rbacv1.ClusterRole); ok {
		defaultObj.Object = obj
		return &ClusterRole{
			DefaultControlledObject: defaultObj,
			loadedObj:               obj,
		}, nil
	}
	return nil, spyreerr.ErrParseFile
}

func (obj *ClusterRole) Fetch(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	fetchObj := &rbacv1.ClusterRole{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, fetchObj)
	return fetchObj, err //nolint:wrapcheck
}

func (obj *ClusterRole) Sync(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	getObj := &rbacv1.ClusterRole{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, getObj)
	if err != nil {
		return nil, err //nolint:wrapcheck
	}
	obj.syncOwners(&getObj.ObjectMeta)
	getObj.Rules = obj.loadedObj.Rules
	getObj.AggregationRule = obj.loadedObj.AggregationRule
	return getObj, nil
}

type ClusterRoleBinding struct {
	*DefaultControlledObject
	loadedObj *rbacv1.ClusterRoleBinding
}

func NewClusterRoleBinding(defaultObj *DefaultControlledObject,
	runtimeObj runtime.Object, targetNamespace string) (ControlledObject, error) {
	if obj, ok := runtimeObj.(*rbacv1.ClusterRoleBinding); ok {
		defaultObj.Object = obj
		for idx := range obj.Subjects {
			if obj.Subjects[idx].Namespace == spyreconst.OPERATOR_FILLED {
				obj.Subjects[idx].Namespace = targetNamespace
			}
		}
		return &ClusterRoleBinding{
			DefaultControlledObject: defaultObj,
			loadedObj:               obj,
		}, nil
	}
	return nil, spyreerr.ErrParseFile
}

func (obj *ClusterRoleBinding) Fetch(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	fetchObj := &rbacv1.ClusterRoleBinding{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, fetchObj)
	return fetchObj, err //nolint:wrapcheck
}

func (obj *ClusterRoleBinding) Sync(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	getObj := &rbacv1.ClusterRoleBinding{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, getObj)
	if err != nil {
		return nil, err //nolint:wrapcheck
	}
	obj.syncOwners(&getObj.ObjectMeta)
	getObj.Subjects = obj.loadedObj.Subjects
	getObj.RoleRef = obj.loadedObj.RoleRef
	return getObj, nil
}

// objects with secv1 API

type SecurityContextConstraints struct {
	*DefaultControlledObject
	loadedObj *secv1.SecurityContextConstraints
}

func NewSecurityContextConstraints(defaultObj *DefaultControlledObject,
	runtimeObj runtime.Object, targetNamespace string) (ControlledObject, error) {
	if obj, ok := runtimeObj.(*secv1.SecurityContextConstraints); ok {
		obj.Namespace = defaultObj.Namespace
		defaultObj.Object = obj
		return &SecurityContextConstraints{
			DefaultControlledObject: defaultObj,
			loadedObj:               obj,
		}, nil
	}
	return nil, spyreerr.ErrParseFile
}

func (obj *SecurityContextConstraints) Fetch(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	fetchObj := &secv1.SecurityContextConstraints{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, fetchObj)
	return fetchObj, err //nolint:wrapcheck
}

func (obj *SecurityContextConstraints) Sync(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	getObj := &secv1.SecurityContextConstraints{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, getObj)
	if err != nil {
		return nil, err //nolint:wrapcheck
	}
	obj.syncOwners(&getObj.ObjectMeta)
	// skip content sync
	return getObj, nil
}

// objects with promv1 API

type PrometheusRule struct {
	*DefaultControlledObject
	loadedObj *promv1.PrometheusRule
}

func NewPrometheusRule(defaultObj *DefaultControlledObject,
	runtimeObj runtime.Object, targetNamespace string) (ControlledObject, error) {
	if obj, ok := runtimeObj.(*promv1.PrometheusRule); ok {
		obj.Namespace = defaultObj.Namespace
		defaultObj.Object = obj
		return &PrometheusRule{
			DefaultControlledObject: defaultObj,
			loadedObj:               obj,
		}, nil
	}
	return nil, spyreerr.ErrParseFile
}

func (obj *PrometheusRule) Fetch(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	fetchObj := &promv1.PrometheusRule{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, fetchObj)
	return fetchObj, err //nolint:wrapcheck
}

func (obj *PrometheusRule) Sync(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	getObj := &promv1.PrometheusRule{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, getObj)
	if err != nil {
		return nil, err //nolint:wrapcheck
	}
	obj.syncOwners(&getObj.ObjectMeta)
	getObj.Spec = obj.loadedObj.Spec
	return getObj, nil
}

type ServiceMonitor struct {
	*DefaultControlledObject
	loadedObj *promv1.ServiceMonitor
}

func NewServiceMonitor(defaultObj *DefaultControlledObject,
	runtimeObj runtime.Object, targetNamespace string) (ControlledObject, error) {
	if obj, ok := runtimeObj.(*promv1.ServiceMonitor); ok {
		obj.Namespace = defaultObj.Namespace
		defaultObj.Object = obj
		for idx := range obj.Spec.NamespaceSelector.MatchNames {
			if obj.Spec.NamespaceSelector.MatchNames[idx] != spyreconst.OPERATOR_FILLED {
				continue
			}
			obj.Spec.NamespaceSelector.MatchNames[idx] = targetNamespace
		}
		return &ServiceMonitor{
			DefaultControlledObject: defaultObj,
			loadedObj:               obj,
		}, nil
	}
	return nil, spyreerr.ErrParseFile
}

func (obj *ServiceMonitor) Fetch(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	fetchObj := &promv1.ServiceMonitor{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, fetchObj)
	return fetchObj, err //nolint:wrapcheck
}

func (obj *ServiceMonitor) Sync(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	getObj := &promv1.ServiceMonitor{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, getObj)
	if err != nil {
		return nil, err //nolint:wrapcheck
	}
	obj.syncOwners(&getObj.ObjectMeta)
	getObj.Spec = obj.loadedObj.Spec
	return getObj, nil
}

// Issuer
type Issuer struct {
	*DefaultControlledObject
	loadedObj *certmanagerv1.Issuer
}

func NewIssuer(defaultObj *DefaultControlledObject,
	runtimeObj runtime.Object, targetNamespace string) (ControlledObject, error) {
	if obj, ok := runtimeObj.(*certmanagerv1.Issuer); ok {
		obj.Namespace = defaultObj.Namespace
		defaultObj.Object = obj
		return &Issuer{
			DefaultControlledObject: defaultObj,
			loadedObj:               obj,
		}, nil
	}
	return nil, spyreerr.ErrParseFile
}

func (obj *Issuer) Fetch(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	fetchObj := &certmanagerv1.Issuer{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, fetchObj)
	return fetchObj, err //nolint:wrapcheck
}

func (obj *Issuer) Sync(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	getObj := &certmanagerv1.Issuer{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, getObj)
	if err != nil {
		return nil, err //nolint:wrapcheck
	}
	obj.syncOwners(&getObj.ObjectMeta)
	getObj.Spec = obj.loadedObj.Spec
	return getObj, nil
}

// Certificate
type Certificate struct {
	*DefaultControlledObject
	loadedObj *certmanagerv1.Certificate
}

func NewCertificate(defaultObj *DefaultControlledObject,
	runtimeObj runtime.Object, targetNamespace string) (ControlledObject, error) {
	if obj, ok := runtimeObj.(*certmanagerv1.Certificate); ok {
		obj.Namespace = defaultObj.Namespace
		defaultObj.Object = obj
		return &Certificate{
			DefaultControlledObject: defaultObj,
			loadedObj:               obj,
		}, nil
	}
	return nil, spyreerr.ErrParseFile
}

func (obj *Certificate) Fetch(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	fetchObj := &certmanagerv1.Certificate{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, fetchObj)
	return fetchObj, err //nolint:wrapcheck
}

func (obj *Certificate) Sync(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	getObj := &certmanagerv1.Certificate{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, getObj)
	if err != nil {
		return nil, err //nolint:wrapcheck
	}
	obj.syncOwners(&getObj.ObjectMeta)
	getObj.Spec = obj.loadedObj.Spec
	return getObj, nil
}

// objects with admissionv1 API

type ValidatingWebhookConfiguration struct {
	*DefaultControlledObject
	loadedObj *admissionv1.ValidatingWebhookConfiguration
}

func NewValidatingWebhookConfiguration(defaultObj *DefaultControlledObject,
	runtimeObj runtime.Object, targetNamespace string) (ControlledObject, error) {
	if obj, ok := runtimeObj.(*admissionv1.ValidatingWebhookConfiguration); ok {
		for idx := range obj.Webhooks {
			if obj.Webhooks[idx].ClientConfig.Service.Namespace == spyreconst.OPERATOR_FILLED {
				obj.Webhooks[idx].ClientConfig.Service.Namespace = targetNamespace
			}
		}
		defaultObj.Object = obj
		return &ValidatingWebhookConfiguration{
			DefaultControlledObject: defaultObj,
			loadedObj:               obj,
		}, nil
	}
	return nil, spyreerr.ErrParseFile
}

func (obj *ValidatingWebhookConfiguration) Fetch(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	fetchObj := &admissionv1.ValidatingWebhookConfiguration{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, fetchObj)
	return fetchObj, err //nolint:wrapcheck
}

func (obj *ValidatingWebhookConfiguration) Sync(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	getObj := &admissionv1.ValidatingWebhookConfiguration{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, getObj)
	if err != nil {
		return nil, err //nolint:wrapcheck
	}
	obj.syncOwners(&getObj.ObjectMeta)
	getObj.Webhooks = obj.loadedObj.Webhooks
	return getObj, nil
}

type ValidatingAdmissionPolicy struct {
	*DefaultControlledObject
	loadedObj *admissionv1.ValidatingAdmissionPolicy
}

func NewValidatingAdmissionPolicy(defaultObj *DefaultControlledObject,
	runtimeObj runtime.Object, targetNamespace string) (ControlledObject, error) {
	if obj, ok := runtimeObj.(*admissionv1.ValidatingAdmissionPolicy); ok {
		defaultObj.Object = obj
		return &ValidatingAdmissionPolicy{
			DefaultControlledObject: defaultObj,
			loadedObj:               obj,
		}, nil
	}
	return nil, spyreerr.ErrParseFile
}

func (obj *ValidatingAdmissionPolicy) Fetch(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	fetchObj := &admissionv1.ValidatingAdmissionPolicy{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, fetchObj)
	return fetchObj, err //nolint:wrapcheck
}

func (obj *ValidatingAdmissionPolicy) Sync(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	getObj := &admissionv1.ValidatingAdmissionPolicy{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, getObj)
	if err != nil {
		return nil, err //nolint:wrapcheck
	}
	obj.syncOwners(&getObj.ObjectMeta)
	getObj.Spec = obj.loadedObj.Spec
	return getObj, nil
}

type ValidatingAdmissionPolicyBinding struct {
	*DefaultControlledObject
	loadedObj *admissionv1.ValidatingAdmissionPolicyBinding
}

func replacePolicyBindingNamespace(obj *admissionv1.ValidatingAdmissionPolicyBinding, targetNamespace string) {
	if obj.Spec.MatchResources == nil || obj.Spec.MatchResources.NamespaceSelector == nil {
		return
	}
	for idx := range obj.Spec.MatchResources.NamespaceSelector.MatchExpressions {
		expr := &obj.Spec.MatchResources.NamespaceSelector.MatchExpressions[idx]
		for vIdx := range expr.Values {
			if expr.Values[vIdx] == spyreconst.OPERATOR_FILLED {
				expr.Values[vIdx] = targetNamespace
			}
		}
	}
}

func NewValidatingAdmissionPolicyBinding(defaultObj *DefaultControlledObject,
	runtimeObj runtime.Object, targetNamespace string) (ControlledObject, error) {
	obj, ok := runtimeObj.(*admissionv1.ValidatingAdmissionPolicyBinding)
	if !ok {
		return nil, spyreerr.ErrParseFile
	}
	defaultObj.Object = obj
	replacePolicyBindingNamespace(obj, targetNamespace)
	return &ValidatingAdmissionPolicyBinding{
		DefaultControlledObject: defaultObj,
		loadedObj:               obj,
	}, nil
}

func (obj *ValidatingAdmissionPolicyBinding) Fetch(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	fetchObj := &admissionv1.ValidatingAdmissionPolicyBinding{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, fetchObj)
	return fetchObj, err //nolint:wrapcheck
}

func (obj *ValidatingAdmissionPolicyBinding) Sync(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	getObj := &admissionv1.ValidatingAdmissionPolicyBinding{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, getObj)
	if err != nil {
		return nil, err //nolint:wrapcheck
	}
	obj.syncOwners(&getObj.ObjectMeta)
	getObj.Spec = obj.loadedObj.Spec
	return getObj, nil
}

// objects with nfdv1alpha1 API

type NodeFeatureRule struct {
	*DefaultControlledObject
	loadedObj *nfdv1alpha1.NodeFeatureRule
}

func NewNodeFeatureRule(defaultObj *DefaultControlledObject,
	runtimeObj runtime.Object, targetNamespace string) (ControlledObject, error) {
	if obj, ok := runtimeObj.(*nfdv1alpha1.NodeFeatureRule); ok {
		obj.Namespace = defaultObj.Namespace
		defaultObj.Object = obj
		return &NodeFeatureRule{
			DefaultControlledObject: defaultObj,
			loadedObj:               obj,
		}, nil
	}
	return nil, spyreerr.ErrParseFile
}

func (obj *NodeFeatureRule) Fetch(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	fetchObj := &nfdv1alpha1.NodeFeatureRule{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, fetchObj)
	return fetchObj, err //nolint:wrapcheck
}

func (obj *NodeFeatureRule) Sync(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	getObj := &nfdv1alpha1.NodeFeatureRule{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, getObj)
	if err != nil {
		return nil, err //nolint:wrapcheck
	}
	obj.syncOwners(&getObj.ObjectMeta)
	getObj.Spec = obj.loadedObj.Spec
	return getObj, nil
}

// objects with secondschedv1 API

type SecondaryScheduler struct {
	*DefaultControlledObject
	loadedObj *secondschedv1.SecondaryScheduler
	spec      secondschedv1.SecondarySchedulerSpec
}

func NewSecondScheduler(defaultObj *DefaultControlledObject,
	runtimeObj runtime.Object, targetNamespace string) (ControlledObject, error) {
	if obj, ok := runtimeObj.(*secondschedv1.SecondaryScheduler); ok {
		obj.Namespace = defaultObj.Namespace
		defaultObj.Object = obj
		return &SecondaryScheduler{
			DefaultControlledObject: defaultObj,
			loadedObj:               obj,
			spec:                    obj.Spec,
		}, nil
	}
	return nil, spyreerr.ErrParseFile
}

func (obj *SecondaryScheduler) Fetch(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	fetchObj := &secondschedv1.SecondaryScheduler{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, fetchObj)
	return fetchObj, err //nolint:wrapcheck
}

func (obj *SecondaryScheduler) Sync(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	_, modified, err := obj.SyncPatch(ctx, k8sClient)
	return modified, err
}

// SyncPatch returns the live object and its copy modified to the desired state. The caller sends
// client.MergeFrom(live) so that only the managed fields are written, and the fields unknown to the vendored
// (old) secondschedv1 types, such as spec.topology added by Secondary Scheduler Operator 1.6, are untouched.
func (obj *SecondaryScheduler) SyncPatch(ctx context.Context,
	k8sClient client.Client) (client.Object, client.Object, error) {
	live := &secondschedv1.SecondaryScheduler{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	if err := k8sClient.Get(ctx, namespacedName, live); err != nil {
		return nil, nil, err //nolint:wrapcheck
	}
	modified := live.DeepCopy()
	obj.syncOwners(&modified.ObjectMeta)
	modified.Spec.SchedulerConfig = obj.loadedObj.Spec.SchedulerConfig
	modified.Spec.SchedulerImage = obj.loadedObj.Spec.SchedulerImage
	modified.Spec.ManagementState = obj.loadedObj.Spec.ManagementState
	modified.Spec.LogLevel = obj.loadedObj.Spec.LogLevel
	return live, modified, nil
}

func (obj *SecondaryScheduler) TransformByPolicy(scheme *runtime.Scheme,
	clusterPolicy *spyrev1alpha1.SpyreClusterPolicy, cluster *ClusterState) error {
	obj.loadedObj.Spec = *obj.spec.DeepCopy()
	if err := obj.DefaultControlledObject.TransformByPolicy(scheme, clusterPolicy, cluster); err != nil {
		return fmt.Errorf("failed to transform default controlled object: %w", err)
	}
	config := clusterPolicy.Spec.Scheduler
	image, err := spyrev1alpha1.ImagePath(config.Repository, config.Image, config.Version)
	if err != nil {
		obj.logger.Error(err, "failed to get scheduler image path")
		return fmt.Errorf("failed o get scheduler image path: %w", err)
	}
	obj.loadedObj.Spec.SchedulerImage = image
	obj.loadedObj.Spec.LogLevel = schedulerLogLevel(cluster.GetLogLevel())
	return nil
}

const (
	secondarySchedulerDeploymentName = "secondary-scheduler"
	// defaultLeaseDuration is used when the Lease does not specify leaseDurationSeconds.
	defaultLeaseDuration = 137 * time.Second
)

// leaderElectionConfig holds the leader election flags parsed from the secondary-scheduler Deployment.
type leaderElectionConfig struct {
	enabled        bool
	leaseName      string
	leaseNamespace string
}

// explicitLease returns true if leader election is enabled and the lease is explicitly named.
func (c leaderElectionConfig) explicitLease() bool {
	return c.enabled && c.leaseName != "" && c.leaseNamespace != ""
}

// parseLeaderElection reads the leader election flags from the Deployment's container command and args.
func parseLeaderElection(deploy *appsv1.Deployment) leaderElectionConfig {
	var cfg leaderElectionConfig
	for _, container := range deploy.Spec.Template.Spec.Containers {
		// slices.Concat allocates a new slice, so the Deployment's own slices are never modified.
		for _, arg := range slices.Concat(container.Command, container.Args) {
			switch {
			case strings.HasPrefix(arg, "--leader-elect="):
				cfg.enabled = strings.TrimPrefix(arg, "--leader-elect=") == spyreconst.TRUE
			case arg == "--leader-elect":
				cfg.enabled = true
			case strings.HasPrefix(arg, "--leader-elect-resource-name="):
				cfg.leaseName = strings.TrimPrefix(arg, "--leader-elect-resource-name=")
			case strings.HasPrefix(arg, "--leader-elect-resource-namespace="):
				cfg.leaseNamespace = strings.TrimPrefix(arg, "--leader-elect-resource-namespace=")
			}
		}
	}
	return cfg
}

// activeLeaseHolder returns the holder identity of the lease if the lease exists,
// has a holder, and has been renewed within its lease duration.
func activeLeaseHolder(ctx context.Context, k8sClient client.Client, name, namespace string) (string, bool) {
	logger := log.FromContext(ctx)

	lease := &coordinationv1.Lease{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, lease); err != nil {
		logger.Info("failed to get lease for secondary-scheduler", "name", name, "namespace", namespace, "error", err)
		return "", false
	}

	if lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity == "" {
		logger.Info("secondary-scheduler lease has no holder", "name", name, "namespace", namespace)
		return "", false
	}
	holder := *lease.Spec.HolderIdentity

	if lease.Spec.RenewTime == nil {
		logger.Info("secondary-scheduler lease has not been renewed", "name", name, "namespace", namespace)
		return "", false
	}

	leaseDuration := defaultLeaseDuration
	if lease.Spec.LeaseDurationSeconds != nil {
		leaseDuration = time.Duration(*lease.Spec.LeaseDurationSeconds) * time.Second
	}
	if time.Since(lease.Spec.RenewTime.Time) >= leaseDuration {
		logger.Info("secondary-scheduler lease held has expired",
			"name", name, "namespace", namespace, "holder", holder, "renewTime", lease.Spec.RenewTime.Time)
		return "", false
	}
	return holder, true
}

// isRunningPodHolder returns true if the lease holder identity (<pod name>_<uid>)
// belongs to a running pod in the namespace.
func isRunningPodHolder(ctx context.Context, k8sClient client.Client, namespace, holder string) bool {
	logger := log.FromContext(ctx)

	podList := &corev1.PodList{}
	if err := k8sClient.List(ctx, podList, client.InNamespace(namespace)); err != nil {
		logger.Info("failed to list pods to verify lease holder", "namespace", namespace, "error", err)
		return false
	}

	for _, pod := range podList.Items {
		if pod.Status.Phase == corev1.PodRunning && strings.HasPrefix(holder, pod.Name+"_") {
			return true
		}
	}
	logger.Info("secondary-scheduler lease holder is not a running pod", "holder", holder, "namespace", namespace)
	return false
}

// Ready returns true when the secondary-scheduler Deployment is available and, if leader election
// is enabled with an explicit lease, the lease is held by a running scheduler pod.
func (obj *SecondaryScheduler) Ready(ctx context.Context, k8sClient client.Client) bool {
	logger := log.FromContext(ctx)
	namespace := obj.loadedObj.Namespace

	deploy := &appsv1.Deployment{}
	key := types.NamespacedName{Name: secondarySchedulerDeploymentName, Namespace: namespace}
	if err := k8sClient.Get(ctx, key, deploy); err != nil {
		logger.Info("failed to get secondary-scheduler deployment", "namespace", namespace, "error", err)
		return false
	}

	// The deployment itself must be ready
	if deploy.Status.UnavailableReplicas != 0 || deploy.Status.AvailableReplicas == 0 {
		logger.Info("secondary-scheduler deployment is not fully available yet", "namespace", namespace)
		return false
	}

	// If leader election/lease is not present, or if leaseName/leaseNamespace are not explicitly provided, skip the lease check
	cfg := parseLeaderElection(deploy)
	if !cfg.explicitLease() {
		return true
	}

	holder, ok := activeLeaseHolder(ctx, k8sClient, cfg.leaseName, cfg.leaseNamespace)
	if !ok {
		return false
	}
	return isRunningPodHolder(ctx, k8sClient, namespace, holder)
}

func replaceWithNamespace(content string, namespace string) string {
	return strings.ReplaceAll(content, spyreconst.OPERATOR_FILLED, namespace)
}

func replaceFirstFalseWithTrue(content string) string {
	return strings.Replace(content, "False", "True", 1)
}

func replacePlaceHolder(content, placeHolder, value string) string {
	return strings.ReplaceAll(content, placeHolder, value)
}

// object with resourcev1

type DeviceClass struct {
	*DefaultControlledObject
	loadedObj *resourcev1.DeviceClass
	spec      resourcev1.DeviceClassSpec
}

func NewDeviceClass(defaultObj *DefaultControlledObject,
	runtimeObj runtime.Object, targetNamespace string) (ControlledObject, error) {
	if obj, ok := runtimeObj.(*resourcev1.DeviceClass); ok {
		obj.Namespace = defaultObj.Namespace
		defaultObj.Object = obj
		return &DeviceClass{
			DefaultControlledObject: defaultObj,
			loadedObj:               obj,
			spec:                    obj.Spec,
		}, nil
	}
	return nil, spyreerr.ErrParseFile
}

func (obj *DeviceClass) Fetch(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	fetchObj := &resourcev1.DeviceClass{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, fetchObj)
	return fetchObj, err //nolint:wrapcheck
}

func (obj *DeviceClass) Sync(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	getObj := &resourcev1.DeviceClass{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, getObj)
	if err != nil {
		return nil, err //nolint:wrapcheck
	}
	obj.syncOwners(&getObj.ObjectMeta)
	getObj.Spec = obj.loadedObj.Spec
	return getObj, nil
}

type ResourceClaimTemplate struct {
	*DefaultControlledObject
	loadedObj *resourcev1.ResourceClaimTemplate
	spec      resourcev1.ResourceClaimTemplateSpec
}

func NewResourceClaimTemplate(defaultObj *DefaultControlledObject,
	runtimeObj runtime.Object, targetNamespace string) (ControlledObject, error) {
	if obj, ok := runtimeObj.(*resourcev1.ResourceClaimTemplate); ok {
		obj.Namespace = defaultObj.Namespace
		defaultObj.Object = obj
		return &ResourceClaimTemplate{
			DefaultControlledObject: defaultObj,
			loadedObj:               obj,
			spec:                    obj.Spec,
		}, nil
	}
	return nil, spyreerr.ErrParseFile
}

func (obj *ResourceClaimTemplate) Fetch(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	fetchObj := &resourcev1.ResourceClaimTemplate{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, fetchObj)
	return fetchObj, err //nolint:wrapcheck
}

func (obj *ResourceClaimTemplate) Sync(ctx context.Context,
	k8sClient client.Client) (client.Object, error) {
	getObj := &resourcev1.ResourceClaimTemplate{}
	namespacedName := types.NamespacedName{Name: obj.loadedObj.Name, Namespace: obj.loadedObj.Namespace}
	err := k8sClient.Get(ctx, namespacedName, getObj)
	if err != nil {
		return nil, err //nolint:wrapcheck
	}
	obj.syncOwners(&getObj.ObjectMeta)
	getObj.Spec = obj.loadedObj.Spec
	return getObj, nil
}
