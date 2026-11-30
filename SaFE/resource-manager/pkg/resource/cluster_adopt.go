/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
	"k8s.io/utils/pointer"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/resource-manager/pkg/utils"
)

// runNodeSSH runs one command on a node. Tests replace it.
var runNodeSSH = defaultRunNodeSSH

func defaultRunNodeSSH(ctx context.Context, cli client.Client, node *v1.Node, cmd string) error {
	sshClient, err := utils.GetSSHClient(ctx, cli, node)
	if err != nil {
		return err
	}
	defer sshClient.Close()
	session, err := sshClient.NewSession()
	if err != nil {
		return err
	}
	defer session.Close()
	if out, err := session.CombinedOutput(cmd); err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// errAdoptedClientNotReady reports that the data plane client of an adopted cluster is unavailable.
var errAdoptedClientNotReady = errors.New("data plane client is not ready")

// adoptedSSHUserPattern limits the secret username before it is placed in a remote command.
var adoptedSSHUserPattern = regexp.MustCompile(`^[a-z_][a-z0-9_-]*$`)

// adoptClusterContents creates admin NodeFlavor, Workspace and Node objects for a cluster
// that already has a Kubernetes control plane. Existing admin objects are left unchanged.
func (r *ClusterReconciler) adoptClusterContents(ctx context.Context, cluster *v1.Cluster) error {
	if !isAdoptedClusterPending(cluster) || !cluster.IsReady() {
		return nil
	}
	factory, err := utils.GetK8sClientFactory(r.clientManager, cluster.Name)
	if err != nil || factory == nil || !factory.IsValid() {
		return fmt.Errorf("adopted cluster %s: %w", cluster.Name, errAdoptedClientNotReady)
	}
	nodeList, err := factory.ClientSet().CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	nodes := adoptableNodes(nodeList.Items)
	var dynamicClient dynamic.Interface
	if dc := factory.DynamicClient(); dc != nil {
		dynamicClient = dc
	}
	locals, err := dataPlaneWorkspaces(ctx, dynamicClient)
	if err != nil {
		return err
	}
	authorizeErr := r.authorizeAdoptedWorkers(ctx, cluster, nodes)
	if err = r.syncAdoptedInventory(ctx, cluster, factory.ClientSet(), nodes, locals); err != nil {
		return err
	}
	return errors.Join(authorizeErr, r.syncAdoptedKubeSprayConfig(ctx, cluster, dynamicClient))
}

// syncAdoptedKubeSprayConfig copies the KubeSpray settings of the data plane SaFE Cluster that
// installed the adopted cluster, so nodes can be scaled and the cluster upgraded with the same
// settings. The source must be settled, so the import never starts an upgrade.
func (r *ClusterReconciler) syncAdoptedKubeSprayConfig(ctx context.Context, cluster *v1.Cluster, dc dynamic.Interface) error {
	ips, err := r.adminControlPlaneIPs(ctx, cluster)
	if err != nil {
		return err
	}
	source, err := dataPlaneCluster(ctx, dc, ips)
	if err != nil || !sourceKubeSprayReady(source) {
		return err
	}
	before := cluster.DeepCopy()
	copyKubeSprayConfig(&cluster.Spec.ControlPlane, &source.Spec.ControlPlane)
	if !hasAppliedKubeSprayRecord(cluster) {
		for _, key := range []string{v1.ClusterAppliedKubeVersionAnnotation,
			v1.ClusterAppliedKubeSprayImageAnnotation, v1.ClusterAppliedKubeletMaxPodsAnnotation} {
			if val := v1.GetAnnotation(source, key); val != "" {
				v1.SetAnnotation(cluster, key, val)
			}
		}
	}
	if apiequality.Semantic.DeepEqual(before, cluster) {
		return nil
	}
	klog.Infof("adopted cluster %s: recorded kubespray image %s and kubernetes version %s from data plane cluster %s",
		cluster.Name, controlPlaneString(cluster.Spec.ControlPlane.KubeSprayImage),
		controlPlaneString(cluster.Spec.ControlPlane.KubeVersion), source.Name)
	return r.Patch(ctx, cluster, client.MergeFrom(before))
}

// adminControlPlaneIPs returns the private IPs of the admin Nodes forming the control plane of an
// adopted cluster. Missing nodes are skipped, so a partial set never matches a data plane cluster.
func (r *ClusterReconciler) adminControlPlaneIPs(ctx context.Context, cluster *v1.Cluster) ([]string, error) {
	ips := make([]string, 0, len(cluster.Spec.ControlPlane.Nodes))
	for _, name := range cluster.Spec.ControlPlane.Nodes {
		node, err := r.getNode(ctx, name)
		if err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, err
		}
		ips = append(ips, node.Spec.PrivateIP)
	}
	return ips, nil
}

// sourceKubeSprayReady reports a data plane cluster that is Ready, records its KubeSpray baseline,
// and whose desired settings match that baseline.
func sourceKubeSprayReady(source *v1.Cluster) bool {
	return source != nil && source.Status.ControlPlaneStatus.Phase == v1.ReadyPhase &&
		hasKubeSprayConfig(source) && hasAppliedKubeSprayRecord(source) && !needsClusterUpgrade(source)
}

// dataPlaneCluster returns the SaFE Cluster on the data plane whose control plane nodes have the
// given private IPs. Nodes are matched by address because the node names can differ between planes.
// It returns nil when there is none or the data plane has no Cluster CRD.
func dataPlaneCluster(ctx context.Context, dc dynamic.Interface, controlPlaneIPs []string) (*v1.Cluster, error) {
	if dc == nil || len(controlPlaneIPs) == 0 {
		return nil, nil
	}
	ipsByNode, err := dataPlaneNodeIPs(ctx, dc)
	if err != nil {
		return nil, err
	}
	list, err := dc.Resource(v1.SchemeGroupVersion.WithResource("clusters")).List(ctx, metav1.ListOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, err
	}
	for i := range list.Items {
		cluster := &v1.Cluster{}
		if err = runtime.DefaultUnstructuredConverter.FromUnstructured(list.Items[i].Object, cluster); err != nil {
			return nil, fmt.Errorf("decode data plane cluster %s: %w", list.Items[i].GetName(), err)
		}
		ips := make([]string, 0, len(cluster.Spec.ControlPlane.Nodes))
		for _, name := range cluster.Spec.ControlPlane.Nodes {
			if ip := ipsByNode[name]; ip != "" {
				ips = append(ips, ip)
			}
		}
		if len(ips) == len(cluster.Spec.ControlPlane.Nodes) && sameStringSet(ips, controlPlaneIPs) {
			return cluster, nil
		}
	}
	return nil, nil
}

// dataPlaneNodeIPs returns the private IPs of the data plane SaFE Nodes keyed by node name.
// It returns an empty map when the data plane has no Node CRD.
func dataPlaneNodeIPs(ctx context.Context, dc dynamic.Interface) (map[string]string, error) {
	result := map[string]string{}
	list, err := dc.Resource(v1.SchemeGroupVersion.WithResource("nodes")).List(ctx, metav1.ListOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return result, nil
		}
		return nil, err
	}
	for i := range list.Items {
		node := &v1.Node{}
		if err = runtime.DefaultUnstructuredConverter.FromUnstructured(list.Items[i].Object, node); err != nil {
			return nil, fmt.Errorf("decode data plane node %s: %w", list.Items[i].GetName(), err)
		}
		result[node.Name] = node.Spec.PrivateIP
	}
	return result, nil
}

// copyKubeSprayConfig fills the KubeSpray settings of dst that are unset or empty from src. The image
// and version are filled together and only when both are unset, so an explicit pair is kept as is.
// Network settings are filled independently and explicit values are kept.
func copyKubeSprayConfig(dst, src *v1.ControlPlane) {
	if controlPlaneString(dst.KubeSprayImage) == "" && controlPlaneString(dst.KubeVersion) == "" &&
		controlPlaneString(src.KubeSprayImage) != "" && controlPlaneString(src.KubeVersion) != "" {
		dst.KubeSprayImage = pointer.String(*src.KubeSprayImage)
		dst.KubeVersion = pointer.String(*src.KubeVersion)
	}
	for _, field := range []struct{ dst, src **string }{
		{&dst.KubePodsSubnet, &src.KubePodsSubnet},
		{&dst.KubeServiceAddress, &src.KubeServiceAddress},
		{&dst.KubeNetworkPlugin, &src.KubeNetworkPlugin},
		{&dst.KubeProxyMode, &src.KubeProxyMode},
		{&dst.NodeLocalDNSIP, &src.NodeLocalDNSIP},
	} {
		if controlPlaneString(*field.dst) == "" && controlPlaneString(*field.src) != "" {
			*field.dst = pointer.String(**field.src)
		}
	}
	if dst.KubeNetworkNodePrefix == nil && src.KubeNetworkNodePrefix != nil {
		dst.KubeNetworkNodePrefix = pointer.Uint32(*src.KubeNetworkNodePrefix)
	}
	if dst.KubeletMaxPods == nil && src.KubeletMaxPods != nil {
		dst.KubeletMaxPods = pointer.Uint32(*src.KubeletMaxPods)
	}
	if dst.KubeletLogFilesMaxSize == nil && src.KubeletLogFilesMaxSize != nil {
		size := src.KubeletLogFilesMaxSize.DeepCopy()
		dst.KubeletLogFilesMaxSize = &size
	}
	if len(dst.KubeApiServerArgs) == 0 && len(src.KubeApiServerArgs) > 0 {
		dst.KubeApiServerArgs = maps.Clone(src.KubeApiServerArgs)
	}
	if len(dst.KubeletConfigArgs) == 0 && len(src.KubeletConfigArgs) > 0 {
		dst.KubeletConfigArgs = maps.Clone(src.KubeletConfigArgs)
	}
}

// authorizeAdoptedWorkers appends the management public key to the SSH user of each pending node.
// The command runs on a control plane node, which already holds a key the workers accept.
// A secret with only a password has no key to install, so the step is skipped.
func (r *ClusterReconciler) authorizeAdoptedWorkers(ctx context.Context, cluster *v1.Cluster, nodes []corev1.Node) error {
	ips, err := r.pendingAdoptedWorkerIPs(ctx, cluster, nodes)
	if err != nil || len(ips) == 0 {
		return err
	}
	secret, err := r.getAdoptedSSHSecret(ctx, cluster)
	if err != nil {
		return err
	}
	pub, err := sshPublicKeyFromSecret(secret)
	if err != nil {
		return err
	}
	if pub == "" {
		klog.Infof("ssh secret of adopted cluster %s has no key, skip authorizing workers", cluster.Name)
		return nil
	}
	username := string(secret.Data[utils.Username])
	if username == "" {
		username = utils.Root
	}
	if !adoptedSSHUserPattern.MatchString(username) {
		return fmt.Errorf("invalid ssh username %q in secret %s/%s", username, secret.Namespace, secret.Name)
	}
	cmd := adoptedWorkerAuthorizeCommand(pub, username, ips)
	controlPlanes, err := r.getControllerPlaneNodes(ctx, cluster)
	if err != nil {
		return err
	}
	var lastErr error
	for _, node := range controlPlanes {
		if err = runNodeSSH(ctx, r.Client, node, cmd); err != nil {
			klog.ErrorS(err, "failed to authorize workers from control plane", "node", node.Name)
			lastErr = err
			continue
		}
		return nil
	}
	if lastErr == nil {
		return fmt.Errorf("no control plane node available to authorize workers of %s", cluster.Name)
	}
	return lastErr
}

// getAdoptedSSHSecret returns the SSH secret referenced by the adopted cluster control plane.
func (r *ClusterReconciler) getAdoptedSSHSecret(ctx context.Context, cluster *v1.Cluster) (*corev1.Secret, error) {
	ref := cluster.Spec.ControlPlane.SSHSecret
	if ref == nil || ref.Name == "" {
		return nil, fmt.Errorf("adopted cluster %s has no ssh secret", cluster.Name)
	}
	secret := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Name: ref.Name, Namespace: ref.Namespace}, secret); err != nil {
		return nil, err
	}
	return secret, nil
}

// sshPublicKeyFromSecret returns the authorized public key, or derives it from the private key.
// The key is returned as type and base64 data only, without comment or options.
// It returns an empty key without error when the secret only holds a password.
func sshPublicKeyFromSecret(secret *corev1.Secret) (string, error) {
	if raw := secret.Data[utils.AuthorizePub]; len(strings.TrimSpace(string(raw))) > 0 {
		key, _, _, _, err := ssh.ParseAuthorizedKey(raw)
		if err != nil {
			return "", fmt.Errorf("ssh secret %s/%s has an invalid public key: %v", secret.Namespace, secret.Name, err)
		}
		return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))), nil
	}
	key := secret.Data[utils.Authorize]
	if len(key) == 0 {
		if len(secret.Data[utils.Password]) > 0 {
			return "", nil
		}
		return "", fmt.Errorf("ssh secret %s/%s has no key or password", secret.Namespace, secret.Name)
	}
	signer, err := ssh.ParsePrivateKey(key)
	if err != nil {
		return "", fmt.Errorf("ssh secret %s/%s has an invalid private key: %v", secret.Namespace, secret.Name, err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))), nil
}

// bootstrapAdoptedNodes builds in-memory control plane nodes from the adopt IPs of a pending cluster.
// They are never persisted; they only carry the SSH address and secret used to read the kubeconfig.
func bootstrapAdoptedNodes(cluster *v1.Cluster) []*v1.Node {
	if !isAdoptedClusterPending(cluster) || cluster.Spec.ControlPlane.SSHSecret == nil {
		return nil
	}
	ips := v1.GetAdoptControlPlaneIPs(cluster)
	nodes := make([]*v1.Node, 0, len(ips))
	for _, ip := range ips {
		nodes = append(nodes, &v1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: ip},
			Spec: v1.NodeSpec{
				PrivateIP: ip,
				Port:      pointer.Int32(22),
				SSHSecret: cluster.Spec.ControlPlane.SSHSecret,
			},
		})
	}
	return nodes
}

// syncAdoptedInventory creates missing flavors, workspaces and nodes from the data plane.
// New workspaces keep the local configuration of the same-named entry in locals.
// Nodes that cannot be recorded are skipped, and a failure on one object does not stop the others.
func (r *ClusterReconciler) syncAdoptedInventory(ctx context.Context, cluster *v1.Cluster,
	clientSet kubernetes.Interface, nodes []corev1.Node, locals map[string]*v1.Workspace) error {
	nodes = adoptableNodes(nodes)
	grouped := groupNodesByWorkspace(nodes)
	if mixed := mixedFlavorWorkspaces(cluster, grouped); len(mixed) > 0 {
		return fmt.Errorf("adopted cluster %s has workspaces with nodes of multiple flavors: %s",
			cluster.Name, strings.Join(mixed, "; "))
	}
	var errs []error
	flavors := map[string]bool{}
	for i := range nodes {
		flavor := adoptedFlavor(cluster, &nodes[i])
		if flavor == nil || flavors[flavor.Name] {
			continue
		}
		flavors[flavor.Name] = true
		if err := r.ensureAdoptedFlavor(ctx, flavor); err != nil {
			errs = append(errs, err)
		}
	}
	for name, members := range grouped {
		pvcs, err := clientSet.CoreV1().PersistentVolumeClaims(name).List(ctx, metav1.ListOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, err)
			continue
		}
		var items []corev1.PersistentVolumeClaim
		if pvcs != nil {
			items = pvcs.Items
		}
		if err = r.ensureAdoptedWorkspace(ctx, cluster, name, members, items, locals[name]); err != nil {
			errs = append(errs, err)
		}
	}
	recorded := make([]corev1.Node, 0, len(nodes))
	for i := range nodes {
		if err := r.ensureAdoptedNode(ctx, cluster, &nodes[i]); err != nil {
			errs = append(errs, err)
			continue
		}
		recorded = append(recorded, nodes[i])
	}
	if err := r.syncAdoptedControlPlane(ctx, cluster, recorded); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// adoptedNodeNameRule is the admin Node display name rule enforced by the Node webhook.
var adoptedNodeNameRule = regexp.MustCompile(fmt.Sprintf(`^[a-z][-a-z0-9\.]{0,%d}[a-z0-9]$`,
	commonutils.MaxGeneratedNameLength))

// adoptableNodes returns the data plane nodes that can be recorded as admin Nodes:
// each needs an internal IP and a name that satisfies the admin Node naming rule.
func adoptableNodes(nodes []corev1.Node) []corev1.Node {
	result := make([]corev1.Node, 0, len(nodes))
	for i := range nodes {
		if net.ParseIP(internalIP(&nodes[i])) == nil || !adoptedNodeNameRule.MatchString(nodes[i].Name) {
			klog.Infof("skip adopted node %s, it has no internal IP or its name is not a valid node name", nodes[i].Name)
			continue
		}
		result = append(result, nodes[i])
	}
	return result
}

// syncAdoptedControlPlane records the data plane control plane nodes on the cluster.
func (r *ClusterReconciler) syncAdoptedControlPlane(ctx context.Context, cluster *v1.Cluster, nodes []corev1.Node) error {
	names := adoptedControlPlaneNames(nodes)
	if len(names) == 0 || sameStringSet(cluster.Spec.ControlPlane.Nodes, names) {
		return nil
	}
	original := client.MergeFrom(cluster.DeepCopy())
	cluster.Spec.ControlPlane.Nodes = names
	return r.Patch(ctx, cluster, original)
}

// ensureAdoptedFlavor creates the flavor, or adds the extended resources an existing flavor lacks.
// Fields already set on an existing flavor are left unchanged.
func (r *ClusterReconciler) ensureAdoptedFlavor(ctx context.Context, flavor *v1.NodeFlavor) error {
	if flavor == nil || flavor.Name == "" {
		return nil
	}
	existing := &v1.NodeFlavor{}
	err := r.Get(ctx, types.NamespacedName{Name: flavor.Name}, existing)
	if err == nil {
		original := client.MergeFrom(existing.DeepCopy())
		changed := false
		for name, quantity := range flavor.Spec.ExtendResources {
			if _, ok := existing.Spec.ExtendResources[name]; ok {
				continue
			}
			if existing.Spec.ExtendResources == nil {
				existing.Spec.ExtendResources = corev1.ResourceList{}
			}
			existing.Spec.ExtendResources[name] = quantity
			changed = true
		}
		if !changed {
			return nil
		}
		return r.Patch(ctx, existing, original)
	}
	if !apierrors.IsNotFound(err) {
		return err
	}
	return client.IgnoreAlreadyExists(r.Create(ctx, flavor))
}

// ensureAdoptedWorkspace creates the workspace when missing. When local, the same-named
// Workspace of the data plane, is given, its local configuration is kept; otherwise
// volumes are derived from the data plane PVCs.
func (r *ClusterReconciler) ensureAdoptedWorkspace(ctx context.Context, cluster *v1.Cluster, name string,
	members []corev1.Node, pvcs []corev1.PersistentVolumeClaim, local *v1.Workspace) error {
	if name == "" {
		return nil
	}
	existing := &v1.Workspace{}
	err := r.Get(ctx, types.NamespacedName{Name: name}, existing)
	if err == nil {
		if existing.Spec.Cluster != cluster.Name {
			klog.Infof("skip adopted workspace %s, it belongs to cluster %s", name, existing.Spec.Cluster)
		}
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return err
	}
	workspace := &v1.Workspace{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				v1.DisplayNameLabel: name,
				v1.ClusterIdLabel:   cluster.Name,
			},
		},
		Spec: v1.WorkspaceSpec{
			Cluster:     cluster.Name,
			NodeFlavor:  adoptedWorkspaceFlavor(cluster, members),
			Replica:     len(members),
			QueuePolicy: v1.QueueFifoPolicy,
			Volumes:     volumesFromPVCs(pvcs),
		},
	}
	if local != nil {
		applyLocalWorkspaceConfig(workspace, local)
	}
	v1.SetAnnotation(workspace, v1.WorkspaceAdoptAnnotation, v1.TrueStr)
	return client.IgnoreAlreadyExists(r.Create(ctx, workspace))
}

// applyLocalWorkspaceConfig copies volumes, scopes, queue policy, display name, description
// and GPU product from the data plane Workspace. Default flag and managers are not copied.
func applyLocalWorkspaceConfig(workspace, local *v1.Workspace) {
	workspace.Spec.Volumes = local.Spec.Volumes
	workspace.Spec.Scopes = local.Spec.Scopes
	if local.Spec.QueuePolicy != "" {
		workspace.Spec.QueuePolicy = local.Spec.QueuePolicy
	}
	if name := v1.GetLabel(local, v1.DisplayNameLabel); name != "" {
		workspace.Labels[v1.DisplayNameLabel] = name
	}
	for _, key := range []string{v1.DescriptionAnnotation, v1.GpuProductAnnotation} {
		if val := v1.GetAnnotation(local, key); val != "" {
			v1.SetAnnotation(workspace, key, val)
		}
	}
}

func (r *ClusterReconciler) ensureAdoptedNode(ctx context.Context, cluster *v1.Cluster, k8sNode *corev1.Node) error {
	if k8sNode == nil || k8sNode.Name == "" {
		return nil
	}
	workspace, err := r.adoptedNodeWorkspace(ctx, cluster, k8sNode)
	if err != nil {
		return err
	}
	existing := &v1.Node{}
	err = r.Get(ctx, types.NamespacedName{Name: k8sNode.Name}, existing)
	if err == nil {
		if existing.GetSpecCluster() != "" && existing.GetSpecCluster() != cluster.Name {
			klog.Infof("skip adopted node %s, it belongs to cluster %s", k8sNode.Name, existing.GetSpecCluster())
			return nil
		}
		// A node released from the cluster stays in the data plane until its scale-down completes.
		if existing.GetSpecCluster() == "" && existing.Status.ClusterStatus.Cluster != nil {
			klog.Infof("skip adopted node %s, it is leaving cluster %s", k8sNode.Name, *existing.Status.ClusterStatus.Cluster)
			return nil
		}
		original := client.MergeFrom(existing.DeepCopy())
		changed := false
		if existing.Labels == nil {
			existing.Labels = map[string]string{}
		}
		if existing.GetSpecCluster() == "" {
			existing.Spec.Cluster = pointer.String(cluster.Name)
			existing.Labels[v1.ClusterIdLabel] = cluster.Name
			changed = true
		}
		if isK8sControlPlaneNode(k8sNode) && !v1.IsControlPlane(existing) {
			existing.Labels[v1.KubernetesControlPlane] = ""
			changed = true
		}
		if workspace != "" && existing.GetSpecWorkspace() == "" {
			existing.Spec.Workspace = pointer.String(workspace)
			existing.Labels[v1.WorkspaceIdLabel] = workspace
			changed = true
		}
		if existing.Spec.NodeTemplate == nil {
			if ref := adoptedNodeTemplate(cluster); ref != nil {
				existing.Spec.NodeTemplate = ref
				changed = true
			}
		}
		if !changed {
			return nil
		}
		return r.Patch(ctx, existing, original)
	}
	if !apierrors.IsNotFound(err) {
		return err
	}
	ip := internalIP(k8sNode)
	flavorName := adoptedFlavor(cluster, k8sNode).Name
	node := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: k8sNode.Name,
			Labels: map[string]string{
				v1.DisplayNameLabel: k8sNode.Name,
				v1.NodeIdLabel:      k8sNode.Name,
				v1.ClusterIdLabel:   cluster.Name,
			},
		},
		Spec: v1.NodeSpec{
			Cluster:      pointer.String(cluster.Name),
			Hostname:     pointer.String(k8sNode.Name),
			PrivateIP:    ip,
			Port:         pointer.Int32(22),
			SSHSecret:    cluster.Spec.ControlPlane.SSHSecret,
			NodeFlavor:   &corev1.ObjectReference{Name: flavorName, Kind: v1.NodeFlavorKind, APIVersion: v1.SchemeGroupVersion.String()},
			NodeTemplate: adoptedNodeTemplate(cluster),
		},
	}
	if workspace != "" {
		node.Spec.Workspace = pointer.String(workspace)
		node.Labels[v1.WorkspaceIdLabel] = workspace
	}
	if isK8sControlPlaneNode(k8sNode) {
		node.Labels[v1.KubernetesControlPlane] = ""
	}
	return client.IgnoreAlreadyExists(r.Create(ctx, node))
}

// adoptedNodeTemplate returns the NodeTemplate reference named by the cluster annotation, or nil when unset.
func adoptedNodeTemplate(cluster *v1.Cluster) *corev1.ObjectReference {
	name := strings.TrimSpace(v1.GetAnnotation(cluster, v1.ClusterAdoptNodeTemplateAnnotation))
	if name == "" {
		return nil
	}
	return &corev1.ObjectReference{Name: name, Kind: v1.NodeTemplateKind, APIVersion: v1.SchemeGroupVersion.String()}
}

// adoptedNodeWorkspace returns the workspace named by the data plane node label when that
// workspace exists in the admin plane and belongs to the cluster, otherwise an empty name.
func (r *ClusterReconciler) adoptedNodeWorkspace(ctx context.Context, cluster *v1.Cluster, k8sNode *corev1.Node) (string, error) {
	name := v1.GetWorkspaceId(k8sNode)
	if name == "" {
		return "", nil
	}
	workspace := &v1.Workspace{}
	if err := r.Get(ctx, types.NamespacedName{Name: name}, workspace); err != nil {
		return "", client.IgnoreNotFound(err)
	}
	if workspace.Spec.Cluster != cluster.Name {
		return "", nil
	}
	return name, nil
}

// legacyControlPlaneLabel is the role label used before node-role.kubernetes.io/control-plane.
const legacyControlPlaneLabel = "node-role.kubernetes.io/master"

// isK8sControlPlaneNode reports a data plane node that serves the Kubernetes control plane.
func isK8sControlPlaneNode(node *corev1.Node) bool {
	if node == nil || len(node.Labels) == 0 {
		return false
	}
	if _, ok := node.Labels[v1.KubernetesControlPlane]; ok {
		return true
	}
	_, ok := node.Labels[legacyControlPlaneLabel]
	return ok
}

// adoptedControlPlaneNames returns the data plane control plane node names.
func adoptedControlPlaneNames(nodes []corev1.Node) []string {
	names := make([]string, 0)
	for i := range nodes {
		if isK8sControlPlaneNode(&nodes[i]) && nodes[i].Name != "" {
			names = append(names, nodes[i].Name)
		}
	}
	sort.Strings(names)
	return names
}

func sameStringSet(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	a := append([]string(nil), left...)
	b := append([]string(nil), right...)
	sort.Strings(a)
	sort.Strings(b)
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// adoptedFlavor names a flavor from the node label, the cluster annotation, or node capacity.
// A plain Kubernetes node has none of the SaFE labels, so nodes with the same capacity share one flavor.
func adoptedFlavor(cluster *v1.Cluster, node *corev1.Node) *v1.NodeFlavor {
	if node == nil {
		return nil
	}
	cpu := node.Status.Capacity[corev1.ResourceCPU]
	if cpu.IsZero() {
		cpu = resource.MustParse("1")
	}
	memory := roundDownToGi(node.Status.Capacity[corev1.ResourceMemory])
	name := v1.GetNodeFlavorId(node)
	if name == "" && cluster != nil {
		name = v1.GetAnnotation(cluster, v1.ClusterAdoptNodeFlavorAnnotation)
	}
	gpu, gpuResource := adoptedGPU(node)
	if name == "" {
		name = capacityFlavorName(cpu, memory, gpu, gpuResource)
	}
	flavor := &v1.NodeFlavor{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1.NodeFlavorSpec{
			Cpu:    v1.CpuChip{Quantity: cpu},
			Memory: memory,
		},
	}
	if gpuResource != "" {
		flavor.Spec.Gpu = &v1.GpuChip{ResourceName: gpuResource, Quantity: gpu}
	}
	if res := adoptedExtendedResources(node, commonconfig.GetRdmaName()); len(res) > 0 {
		flavor.Spec.ExtendResources = res
	}
	return flavor
}

// adoptedExtendedResources returns the node ephemeral storage, rounded down to whole GiB, and the
// allocatable RDMA resource when rdmaName is set.
func adoptedExtendedResources(node *corev1.Node, rdmaName string) corev1.ResourceList {
	res := corev1.ResourceList{}
	if storage, ok := node.Status.Capacity[corev1.ResourceEphemeralStorage]; ok && !storage.IsZero() {
		res[corev1.ResourceEphemeralStorage] = roundDownToGi(storage)
	}
	if rdmaName != "" {
		if rdma, ok := node.Status.Allocatable[corev1.ResourceName(rdmaName)]; ok && !rdma.IsZero() {
			res[corev1.ResourceName(rdmaName)] = rdma
		}
	}
	return res
}

// roundDownToGi rounds memory down to whole GiB, at least 1Gi, so that identical machines
// whose reported capacity differs by a few KiB share one flavor.
func roundDownToGi(memory resource.Quantity) resource.Quantity {
	gi := memory.Value() >> 30
	if gi < 1 {
		gi = 1
	}
	return *resource.NewQuantity(gi<<30, resource.BinarySI)
}

func adoptedGPU(node *corev1.Node) (resource.Quantity, string) {
	if node == nil {
		return resource.Quantity{}, ""
	}
	if gpu, ok := node.Status.Capacity[corev1.ResourceName(common.AmdGpu)]; ok && !gpu.IsZero() {
		return gpu, common.AmdGpu
	}
	if gpu, ok := node.Status.Capacity[corev1.ResourceName(common.NvidiaGpu)]; ok && !gpu.IsZero() {
		return gpu, common.NvidiaGpu
	}
	return resource.Quantity{}, ""
}

func capacityFlavorName(cpu, memory resource.Quantity, gpu resource.Quantity, gpuResource string) string {
	name := "adopted-c" + quantityToken(cpu) + "-m" + quantityToken(memory)
	if gpuResource != "" && !gpu.IsZero() {
		vendor := "gpu"
		switch gpuResource {
		case common.AmdGpu:
			vendor = "amd"
		case common.NvidiaGpu:
			vendor = "nvidia"
		}
		name += "-" + vendor + quantityToken(gpu)
	}
	return name
}

func quantityToken(q resource.Quantity) string {
	var b strings.Builder
	for _, r := range strings.ToLower(q.String()) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "0"
	}
	return b.String()
}

func groupNodesByWorkspace(nodes []corev1.Node) map[string][]corev1.Node {
	grouped := map[string][]corev1.Node{}
	for i := range nodes {
		name := v1.GetWorkspaceId(&nodes[i])
		if name == "" {
			continue
		}
		grouped[name] = append(grouped[name], nodes[i])
	}
	return grouped
}

// dataPlaneWorkspaces returns the SaFE Workspaces on the data plane, keyed by name.
// It returns an empty map when the data plane has no Workspace CRD.
func dataPlaneWorkspaces(ctx context.Context, dc dynamic.Interface) (map[string]*v1.Workspace, error) {
	result := map[string]*v1.Workspace{}
	if dc == nil {
		return result, nil
	}
	list, err := dc.Resource(v1.SchemeGroupVersion.WithResource("workspaces")).List(ctx, metav1.ListOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return result, nil
		}
		return nil, err
	}
	for i := range list.Items {
		workspace := &v1.Workspace{}
		if err = runtime.DefaultUnstructuredConverter.FromUnstructured(list.Items[i].Object, workspace); err != nil {
			return nil, fmt.Errorf("decode data plane workspace %s: %w", list.Items[i].GetName(), err)
		}
		result[workspace.Name] = workspace
	}
	return result, nil
}

// mixedFlavorWorkspaces describes each workspace whose members map to more than one flavor,
// as "workspace(flavorA,flavorB)", sorted by workspace name.
func mixedFlavorWorkspaces(cluster *v1.Cluster, grouped map[string][]corev1.Node) []string {
	mixed := make([]string, 0)
	for name, members := range grouped {
		seen := map[string]bool{}
		flavors := make([]string, 0)
		for i := range members {
			if flavor := adoptedFlavor(cluster, &members[i]); flavor != nil && !seen[flavor.Name] {
				seen[flavor.Name] = true
				flavors = append(flavors, flavor.Name)
			}
		}
		if len(flavors) > 1 {
			sort.Strings(flavors)
			mixed = append(mixed, fmt.Sprintf("%s(%s)", name, strings.Join(flavors, ",")))
		}
	}
	sort.Strings(mixed)
	return mixed
}

func adoptedWorkspaceFlavor(cluster *v1.Cluster, nodes []corev1.Node) string {
	counts := map[string]int{}
	for i := range nodes {
		name := adoptedFlavor(cluster, &nodes[i]).Name
		counts[name]++
	}
	best, bestCount := "", 0
	for name, count := range counts {
		if count > bestCount || (count == bestCount && (best == "" || name < best)) {
			best, bestCount = name, count
		}
	}
	return best
}

func volumesFromPVCs(pvcs []corev1.PersistentVolumeClaim) []v1.WorkspaceVolume {
	volumes := make([]v1.WorkspaceVolume, 0)
	for i := range pvcs {
		pvc := &pvcs[i]
		if !strings.HasPrefix(pvc.Name, string(v1.PFS)+"-") {
			continue
		}
		id, err := strconv.Atoi(strings.TrimPrefix(pvc.Name, string(v1.PFS)+"-"))
		if err != nil {
			continue
		}
		storageClass := ""
		if pvc.Spec.StorageClassName != nil {
			storageClass = *pvc.Spec.StorageClassName
		}
		if storageClass == "" {
			storageClass = "manual"
		}
		capacity := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
		if capacity.IsZero() {
			capacity = resource.MustParse("1Gi")
		}
		access := corev1.ReadWriteMany
		if len(pvc.Spec.AccessModes) > 0 {
			access = pvc.Spec.AccessModes[0]
		}
		volumes = append(volumes, v1.WorkspaceVolume{
			Id:           id,
			Type:         v1.PFS,
			MountPath:    "/mnt/" + pvc.Name,
			AccessMode:   access,
			Capacity:     capacity.String(),
			StorageClass: storageClass,
		})
	}
	sort.Slice(volumes, func(i, j int) bool { return volumes[i].Id < volumes[j].Id })
	return volumes
}

// pendingAdoptedWorkerIPs returns addresses of data plane nodes, control planes included, whose
// admin Node is missing or not machine-ready. Machine-ready nodes and nodes of another cluster
// are left alone, so later reconciles only repeat the SSH fan-out for nodes that still cannot be reached.
func (r *ClusterReconciler) pendingAdoptedWorkerIPs(ctx context.Context, cluster *v1.Cluster, nodes []corev1.Node) ([]string, error) {
	ips := make([]string, 0)
	for i := range nodes {
		ip := internalIP(&nodes[i])
		if net.ParseIP(ip) == nil {
			continue
		}
		existing := &v1.Node{}
		err := r.Get(ctx, types.NamespacedName{Name: nodes[i].Name}, existing)
		if err == nil {
			owner := existing.GetSpecCluster()
			if existing.IsMachineReady() || (owner != "" && cluster != nil && owner != cluster.Name) {
				continue
			}
		} else if !apierrors.IsNotFound(err) {
			return nil, err
		}
		ips = append(ips, ip)
	}
	sort.Strings(ips)
	return ips, nil
}

func internalIP(node *corev1.Node) string {
	for _, addr := range node.Status.Addresses {
		if addr.Type == corev1.NodeInternalIP {
			return addr.Address
		}
	}
	return ""
}

// adoptedWorkerAuthorizeCommand builds the remote script that installs one public key for the
// given user on every worker. It reports the workers that failed and exits non-zero if any did.
func adoptedWorkerAuthorizeCommand(pub, username string, ips []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "pub=$(cat <<'EOF'\n%s\nEOF\n)\nfailed=\"\"\n", strings.TrimSpace(pub))
	for _, ip := range ips {
		if net.ParseIP(ip) == nil {
			continue
		}
		fmt.Fprintf(&b, "ssh -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=8 %s@%s "+
			"\"mkdir -p ~/.ssh && chmod 700 ~/.ssh && touch ~/.ssh/authorized_keys && chmod 600 ~/.ssh/authorized_keys && "+
			"(grep -qxF \\\"$pub\\\" ~/.ssh/authorized_keys || echo \\\"$pub\\\" >> ~/.ssh/authorized_keys)\" "+
			"|| failed=\"$failed %s\"\n", username, ip, ip)
	}
	b.WriteString("if [ -n \"$failed\" ]; then echo \"failed to authorize workers:$failed\" >&2; exit 1; fi\n")
	return b.String()
}

// releaseAdoptedCluster deletes the admin records of an adopted cluster in order: Addons, Nodes,
// Workspaces, then the Cluster finalizer. The data plane is neither reset nor modified.
func (r *ClusterReconciler) releaseAdoptedCluster(ctx context.Context, cluster *v1.Cluster) (ctrlruntime.Result, error) {
	for _, list := range []func(context.Context, string) ([]client.Object, error){
		r.listClusterAddons, r.listClusterNodes, r.listClusterWorkspaces,
	} {
		objs, err := list(ctx, cluster.Name)
		if err != nil {
			return ctrlruntime.Result{}, err
		}
		if len(objs) == 0 {
			continue
		}
		for _, obj := range objs {
			if !obj.GetDeletionTimestamp().IsZero() {
				continue
			}
			if err = r.Delete(ctx, obj); client.IgnoreNotFound(err) != nil {
				return ctrlruntime.Result{}, err
			}
		}
		return ctrlruntime.Result{RequeueAfter: 3 * time.Second}, nil
	}
	if err := r.clientManager.Delete(cluster.Name); err != nil {
		klog.ErrorS(err, "failed to delete cluster clients", "cluster", cluster.Name)
	}
	return ctrlruntime.Result{}, utils.RemoveFinalizer(ctx, r.Client, cluster, v1.ClusterFinalizer)
}

// listClusterAddons returns the Addons that target the cluster.
func (r *ClusterReconciler) listClusterAddons(ctx context.Context, clusterName string) ([]client.Object, error) {
	list := &v1.AddonList{}
	if err := r.List(ctx, list); err != nil {
		return nil, err
	}
	objs := make([]client.Object, 0)
	for i := range list.Items {
		if list.Items[i].Spec.Cluster != nil && list.Items[i].Spec.Cluster.Name == clusterName {
			objs = append(objs, &list.Items[i])
		}
	}
	return objs, nil
}

// listClusterNodes returns the admin Nodes bound to the cluster.
func (r *ClusterReconciler) listClusterNodes(ctx context.Context, clusterName string) ([]client.Object, error) {
	list := &v1.NodeList{}
	if err := r.List(ctx, list); err != nil {
		return nil, err
	}
	objs := make([]client.Object, 0)
	for i := range list.Items {
		if getClusterId(&list.Items[i]) == clusterName {
			objs = append(objs, &list.Items[i])
		}
	}
	return objs, nil
}

// listClusterWorkspaces returns the Workspaces of the cluster.
func (r *ClusterReconciler) listClusterWorkspaces(ctx context.Context, clusterName string) ([]client.Object, error) {
	list := &v1.WorkspaceList{}
	if err := r.List(ctx, list); err != nil {
		return nil, err
	}
	objs := make([]client.Object, 0)
	for i := range list.Items {
		if list.Items[i].Spec.Cluster == clusterName {
			objs = append(objs, &list.Items[i])
		}
	}
	return objs, nil
}
