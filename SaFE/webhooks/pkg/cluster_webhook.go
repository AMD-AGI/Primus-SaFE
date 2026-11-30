/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/pointer"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/sets"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/slice"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/stringutil"
)

// AddClusterWebhook registers the cluster validation and mutation webhooks.
func AddClusterWebhook(mgr ctrlruntime.Manager, server *webhook.Server, decoder admission.Decoder) {
	(*server).Register(generateMutatePath(v1.ClusterKind), &webhook.Admission{Handler: &ClusterMutator{
		Client:  mgr.GetClient(),
		decoder: decoder,
	}})
	(*server).Register(generateValidatePath(v1.ClusterKind), &webhook.Admission{Handler: &ClusterValidator{
		Client:  mgr.GetClient(),
		decoder: decoder,
	}})
}

// ClusterMutator handles mutation logic for Cluster resources on creation.
type ClusterMutator struct {
	client.Client
	decoder admission.Decoder
}

// Handle processes cluster creation requests and applies default network plugin and finalizer.
func (m *ClusterMutator) Handle(ctx context.Context, req admission.Request) admission.Response {
	if req.Operation != admissionv1.Create {
		return admission.Allowed("")
	}

	cluster := &v1.Cluster{}
	if err := m.decoder.Decode(req, cluster); err != nil {
		return handleError(v1.ClusterKind, err)
	}
	m.mutateOnCreation(ctx, cluster)
	data, err := json.Marshal(cluster)
	if err != nil {
		return handleError(v1.ClusterKind, err)
	}
	return admission.PatchResponseFromRaw(req.Object.Raw, data)
}

// mutateOnCreation applies default values and normalizations to the cluster during creation.
func (m *ClusterMutator) mutateOnCreation(_ context.Context, cluster *v1.Cluster) {
	cluster.Name = stringutil.NormalizeName(cluster.Name)
	controllerutil.AddFinalizer(cluster, v1.ClusterFinalizer)
	// Adopted clusters already have a network plugin. Do not record the install default.
	if adoptedCluster(cluster) {
		return
	}
	if cluster.Spec.ControlPlane.KubeNetworkPlugin == nil || *cluster.Spec.ControlPlane.KubeNetworkPlugin == "" {
		cluster.Spec.ControlPlane.KubeNetworkPlugin = pointer.String(v1.FlannelNetworkPlugin)
	}
}

// adoptedCluster reports a cluster that is registered from an existing installation.
func adoptedCluster(cluster *v1.Cluster) bool {
	return v1.GetAnnotation(cluster, v1.ClusterAdoptAnnotation) == v1.TrueStr
}

// ClusterValidator validates Cluster resources on create, update, and delete operations.
type ClusterValidator struct {
	client.Client
	decoder admission.Decoder
}

// Handle validates cluster resources on create, update, and delete operations.
func (v *ClusterValidator) Handle(ctx context.Context, req admission.Request) admission.Response {
	cluster := &v1.Cluster{}
	var err error
	switch req.Operation {
	case admissionv1.Create:
		if err = v.decoder.Decode(req, cluster); err != nil {
			break
		}
		if !cluster.GetDeletionTimestamp().IsZero() {
			return admission.Allowed("")
		}
		err = v.validateOnCreation(ctx, cluster)
	case admissionv1.Update:
		if err = v.decoder.Decode(req, cluster); err != nil {
			break
		}
		if !cluster.GetDeletionTimestamp().IsZero() {
			return admission.Allowed("")
		}
		oldCluster := &v1.Cluster{}
		if err = v.decoder.DecodeRaw(req.OldObject, oldCluster); err == nil {
			err = v.validateOnUpdate(cluster, oldCluster)
		}
	default:
	}
	if err != nil {
		return handleError(v1.ClusterKind, err)
	}
	return admission.Allowed("")
}

// validateOnCreation validates cluster display name and control plane configuration on creation.
func (v *ClusterValidator) validateOnCreation(ctx context.Context, cluster *v1.Cluster) error {
	if err := validateDisplayName(v1.GetDisplayName(cluster), ""); err != nil {
		return err
	}
	if adoptedCluster(cluster) {
		if err := v.validateAdoptedCluster(ctx, cluster); err != nil {
			return err
		}
		if err := v.validateAdoptNodeTemplate(ctx, cluster); err != nil {
			return err
		}
	} else if err := v.validateControlPlane(ctx, cluster); err != nil {
		return err
	}
	if err := validateLabels(cluster.GetLabels()); err != nil {
		return err
	}
	return validateApiserverAccess(cluster)
}

// validateApiserverAccess checks the apiserver port and TLS server name annotations when they are set.
func validateApiserverAccess(cluster *v1.Cluster) error {
	if raw, ok := cluster.GetAnnotations()[v1.ClusterApiserverPortAnnotation]; ok {
		port, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil || port <= 0 || port > 65535 {
			return fmt.Errorf("invalid apiserver port %q, it must be between 1 and 65535", raw)
		}
	}
	if raw, ok := cluster.GetAnnotations()[v1.ClusterApiserverServerNameAnnotation]; ok {
		if errs := validation.IsDNS1123Subdomain(strings.TrimSpace(raw)); len(errs) > 0 {
			return fmt.Errorf("invalid apiserver server name %q: %s", raw, strings.Join(errs, "; "))
		}
	}
	return nil
}

// validateAdoptedCluster checks the SSH targets of an existing cluster.
// Install settings already exist on that cluster and are not required here.
func (v *ClusterValidator) validateAdoptedCluster(ctx context.Context, cluster *v1.Cluster) error {
	if v1.HasLabel(cluster, v1.ClusterControlPlaneLabel) {
		return fmt.Errorf("an adopted cluster cannot be a management cluster")
	}
	if version := pointerValue(cluster.Spec.ControlPlane.KubeVersion); version != "" {
		if _, _, _, ok := v1.ParseKubeVersion(version); !ok {
			return fmt.Errorf("the KubernetesVersion must use x.y.z format")
		}
	}
	if err := validateKubeSprayPair(&cluster.Spec.ControlPlane); err != nil {
		return err
	}
	if err := validateKubeSprayNetworkSettings(&cluster.Spec.ControlPlane); err != nil {
		return err
	}
	if len(cluster.Spec.ControlPlane.Nodes) == 0 {
		return validateAdoptControlPlaneIPs(cluster)
	}
	if err := v.validateNodesInUse(ctx, cluster); err != nil {
		return err
	}
	return v.validateNodesReady(ctx, cluster)
}

// validateAdoptNodeTemplate checks that the NodeTemplate named for adopted nodes exists.
func (v *ClusterValidator) validateAdoptNodeTemplate(ctx context.Context, cluster *v1.Cluster) error {
	name := strings.TrimSpace(v1.GetAnnotation(cluster, v1.ClusterAdoptNodeTemplateAnnotation))
	if name == "" {
		return nil
	}
	if err := v.Get(ctx, client.ObjectKey{Name: name}, &v1.NodeTemplate{}); err != nil {
		return fmt.Errorf("failed to get node template %q: %v", name, err)
	}
	return nil
}

// validateAdoptControlPlaneIPs checks the bootstrap addresses used before control plane nodes are registered.
func validateAdoptControlPlaneIPs(cluster *v1.Cluster) error {
	ips := v1.GetAdoptControlPlaneIPs(cluster)
	if len(ips) == 0 {
		return fmt.Errorf("the control plane IPs of an adopted cluster are required")
	}
	if cluster.Spec.ControlPlane.SSHSecret == nil {
		return fmt.Errorf("the ssh secret of an adopted cluster is required to read its control plane")
	}
	for _, ip := range ips {
		if net.ParseIP(ip) == nil {
			return fmt.Errorf("invalid control plane IP %q", ip)
		}
	}
	return nil
}

// validateControlPlane validates control plane nodes and network configuration.
func (v *ClusterValidator) validateControlPlane(ctx context.Context, cluster *v1.Cluster) error {
	if len(cluster.Spec.ControlPlane.Nodes) == 0 {
		return fmt.Errorf("the KubeControlPlane nodes of spec are empty")
	}
	if err := v.validateNodesInUse(ctx, cluster); err != nil {
		return err
	}
	if err := v.validateNodesReady(ctx, cluster); err != nil {
		return err
	}
	if cluster.Spec.ControlPlane.KubePodsSubnet == nil || *cluster.Spec.ControlPlane.KubePodsSubnet == "" {
		return fmt.Errorf("the KubePodsSubnet of spec is empty")
	}
	if cluster.Spec.ControlPlane.KubeServiceAddress == nil || *cluster.Spec.ControlPlane.KubeServiceAddress == "" {
		return fmt.Errorf("the KubeServiceAddress of spec is empty")
	}
	if cluster.Spec.ControlPlane.NodeLocalDNSIP == nil || *cluster.Spec.ControlPlane.NodeLocalDNSIP == "" {
		return fmt.Errorf("the NodeLocalDNSIP of spec is empty")
	}
	if cluster.Spec.ControlPlane.KubeSprayImage == nil || *cluster.Spec.ControlPlane.KubeSprayImage == "" {
		return fmt.Errorf("the KubeSprayImage of spec is empty")
	}
	if err := validateKubeletMaxPods(cluster.Spec.ControlPlane.KubeletMaxPods,
		cluster.Spec.ControlPlane.KubeNetworkNodePrefix); err != nil {
		return err
	}
	if cluster.Spec.ControlPlane.KubeVersion != nil {
		if _, _, _, ok := v1.ParseKubeVersion(*cluster.Spec.ControlPlane.KubeVersion); !ok {
			return fmt.Errorf("the KubernetesVersion must use x.y.z format")
		}
	}
	return nil
}

// validateNodesInUse ensures the nodes are not already used by other clusters.
func (v *ClusterValidator) validateNodesInUse(ctx context.Context, cluster *v1.Cluster) error {
	clusterList := &v1.ClusterList{}
	if err := v.List(ctx, clusterList); err != nil {
		return err
	}
	currentNodesSet := sets.NewSet()
	for _, cl := range clusterList.Items {
		for _, n := range cl.Spec.ControlPlane.Nodes {
			currentNodesSet.Insert(n)
		}
	}
	for _, n := range cluster.Spec.ControlPlane.Nodes {
		if currentNodesSet.Has(n) {
			return commonerrors.NewAlreadyExist(fmt.Sprintf("the node(%s) is already in use", n))
		}
	}
	return nil
}

// validateNodesReady ensures all control plane nodes are in ready state.
func (v *ClusterValidator) validateNodesReady(ctx context.Context, cluster *v1.Cluster) error {
	for _, n := range cluster.Spec.ControlPlane.Nodes {
		adminNode, err := getNode(ctx, v.Client, n)
		if err != nil {
			return err
		}
		if !adminNode.IsMachineReady() {
			return commonerrors.NewConflict(fmt.Sprintf("the node(%s) is not ready", n))
		}
	}
	return nil
}

// validateOnUpdate validates immutable fields are not changed during cluster update.
func (v *ClusterValidator) validateOnUpdate(newCluster, oldCluster *v1.Cluster) error {
	if err := v.validateImmutableFields(newCluster, oldCluster); err != nil {
		return err
	}
	if err := validateLabels(newCluster.GetLabels()); err != nil {
		return err
	}
	if err := validateClusterUpgradeUpdate(newCluster, oldCluster); err != nil {
		return err
	}
	return nil
}

// validateClusterUpgradeUpdate validates direct CR updates to upgrade fields.
func validateClusterUpgradeUpdate(newCluster, oldCluster *v1.Cluster) error {
	if adoptedCluster(oldCluster) && kubeSprayNetworkChanged(&newCluster.Spec.ControlPlane, &oldCluster.Spec.ControlPlane) {
		if err := validateKubeSprayNetworkSettings(&newCluster.Spec.ControlPlane); err != nil {
			return err
		}
	}
	newImage := pointerValue(newCluster.Spec.ControlPlane.KubeSprayImage)
	oldImage := pointerValue(oldCluster.Spec.ControlPlane.KubeSprayImage)
	newVersion := pointerValue(newCluster.Spec.ControlPlane.KubeVersion)
	oldVersion := pointerValue(oldCluster.Spec.ControlPlane.KubeVersion)
	newMaxPods := uint32PointerValue(newCluster.Spec.ControlPlane.KubeletMaxPods)
	oldMaxPods := uint32PointerValue(oldCluster.Spec.ControlPlane.KubeletMaxPods)
	if newImage == oldImage && newVersion == oldVersion && newMaxPods == oldMaxPods {
		return nil
	}
	if adoptedCluster(oldCluster) && oldImage == "" && oldVersion == "" {
		return validateAdoptedKubeSprayFill(newCluster)
	}
	annotations := oldCluster.GetAnnotations()
	appliedImage, hasImage := annotations[v1.ClusterAppliedKubeSprayImageAnnotation]
	appliedVersion, hasVersion := annotations[v1.ClusterAppliedKubeVersionAnnotation]
	imageOrVersionChanged := newImage != oldImage || newVersion != oldVersion
	if imageOrVersionChanged && hasImage && hasVersion &&
		newImage == appliedImage && newVersion == appliedVersion {
		return nil
	}
	if err := validateKubeletMaxPods(newCluster.Spec.ControlPlane.KubeletMaxPods,
		newCluster.Spec.ControlPlane.KubeNetworkNodePrefix); err != nil {
		return err
	}
	if !hasImage || !hasVersion {
		return fmt.Errorf("the cluster upgrade baseline is not initialized")
	}
	if !imageOrVersionChanged {
		return nil
	}
	expectedVersion, ok := v1.KubeVersionForKubeSprayImage(newImage)
	if !ok || expectedVersion != newVersion {
		return fmt.Errorf("the KubeSprayImage and KubernetesVersion are not a supported pair")
	}
	if !v1.IsAllowedKubeVersionUpgrade(appliedVersion, newVersion) {
		return fmt.Errorf("the KubernetesVersion must be a patch upgrade or one minor version step")
	}
	return nil
}

// kubeSprayNamePattern matches a lowercase DNS-style name such as a proxy mode or network plugin.
var kubeSprayNamePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// validateKubeSprayPair checks the KubeSpray image and Kubernetes version are set together or not at all.
func validateKubeSprayPair(cp *v1.ControlPlane) error {
	if (pointerValue(cp.KubeSprayImage) == "") != (pointerValue(cp.KubeVersion) == "") {
		return fmt.Errorf("the KubeSprayImage and KubernetesVersion must be set together")
	}
	return nil
}

// validateKubeSprayNetworkSettings checks the network settings of a control plane that are set.
func validateKubeSprayNetworkSettings(cp *v1.ControlPlane) error {
	for _, field := range []struct {
		name  string
		value *string
	}{
		{"KubePodsSubnet", cp.KubePodsSubnet},
		{"KubeServiceAddress", cp.KubeServiceAddress},
	} {
		if value := pointerValue(field.value); value != "" {
			if _, _, err := net.ParseCIDR(value); err != nil {
				return fmt.Errorf("the %s must be a CIDR", field.name)
			}
		}
	}
	if ip := pointerValue(cp.NodeLocalDNSIP); ip != "" && net.ParseIP(ip) == nil {
		return fmt.Errorf("the NodeLocalDNSIP must be an IP address")
	}
	for _, field := range []struct {
		name  string
		value *string
	}{
		{"KubeProxyMode", cp.KubeProxyMode},
		{"KubeNetworkPlugin", cp.KubeNetworkPlugin},
	} {
		if value := pointerValue(field.value); value != "" && !kubeSprayNamePattern.MatchString(value) {
			return fmt.Errorf("the %s must be a lowercase name", field.name)
		}
	}
	return nil
}

// kubeSprayNetworkChanged reports whether an update changes a network setting of a control plane.
func kubeSprayNetworkChanged(newCP, oldCP *v1.ControlPlane) bool {
	return pointerValue(newCP.KubePodsSubnet) != pointerValue(oldCP.KubePodsSubnet) ||
		pointerValue(newCP.KubeServiceAddress) != pointerValue(oldCP.KubeServiceAddress) ||
		pointerValue(newCP.NodeLocalDNSIP) != pointerValue(oldCP.NodeLocalDNSIP) ||
		pointerValue(newCP.KubeProxyMode) != pointerValue(oldCP.KubeProxyMode) ||
		pointerValue(newCP.KubeNetworkPlugin) != pointerValue(oldCP.KubeNetworkPlugin)
}

// validateAdoptedKubeSprayFill checks the KubeSpray settings first recorded on an adopted cluster.
// The image and version are set together and describe the existing installation.
func validateAdoptedKubeSprayFill(cluster *v1.Cluster) error {
	if pointerValue(cluster.Spec.ControlPlane.KubeSprayImage) == "" {
		return fmt.Errorf("the KubeSprayImage and KubernetesVersion of an adopted cluster must be set together")
	}
	if _, _, _, ok := v1.ParseKubeVersion(pointerValue(cluster.Spec.ControlPlane.KubeVersion)); !ok {
		return fmt.Errorf("the KubernetesVersion must use x.y.z format")
	}
	return validateKubeletMaxPods(cluster.Spec.ControlPlane.KubeletMaxPods,
		cluster.Spec.ControlPlane.KubeNetworkNodePrefix)
}

// validateKubeletMaxPods checks kubelet capacity against the per-node IPv4 CIDR.
func validateKubeletMaxPods(maxPods, nodePrefix *uint32) error {
	if maxPods == nil {
		return nil
	}
	if *maxPods == 0 {
		return fmt.Errorf("the KubeletMaxPods must be greater than zero")
	}
	limit := v1.KubeletMaxPodsLimit(nodePrefix)
	if *maxPods > limit {
		return fmt.Errorf("the KubeletMaxPods must not exceed the per-node Pod CIDR capacity (%d)", limit)
	}
	return nil
}

// pointerValue returns an empty string for an unset string pointer.
func pointerValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// uint32PointerValue returns an empty string for an unset uint32 pointer.
func uint32PointerValue(value *uint32) string {
	if value == nil {
		return ""
	}
	return fmt.Sprintf("%d", *value)
}

// validateImmutableFields ensures the adopt and apiserver access annotations and control plane nodes cannot be modified.
// An adopted cluster records those nodes after it can list the data plane.
func (v *ClusterValidator) validateImmutableFields(newCluster, oldCluster *v1.Cluster) error {
	if v1.GetAnnotation(newCluster, v1.ClusterAdoptAnnotation) != v1.GetAnnotation(oldCluster, v1.ClusterAdoptAnnotation) {
		return field.Forbidden(field.NewPath("metadata").Key("annotations").
			Key(v1.ClusterAdoptAnnotation), "immutable")
	}
	for _, key := range []string{v1.ClusterApiserverPortAnnotation, v1.ClusterApiserverServerNameAnnotation} {
		if v1.GetAnnotation(newCluster, key) != v1.GetAnnotation(oldCluster, key) {
			return field.Forbidden(field.NewPath("metadata").Key("annotations").Key(key), "immutable")
		}
	}
	if adoptedCluster(oldCluster) {
		return nil
	}
	if !slice.EqualIgnoreOrder(newCluster.Spec.ControlPlane.Nodes, oldCluster.Spec.ControlPlane.Nodes) {
		return field.Forbidden(field.NewPath("spec").Key("controlPlane").
			Key("nodes"), "immutable")
	}
	return nil
}

// getCluster retrieves the requested information.
func getCluster(ctx context.Context, cli client.Client, clusterId string) (*v1.Cluster, error) {
	if clusterId == "" {
		return nil, nil
	}
	cluster := &v1.Cluster{}
	if err := cli.Get(ctx, client.ObjectKey{Name: clusterId}, cluster); err != nil {
		return nil, err
	}
	return cluster, nil
}
