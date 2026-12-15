/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"bytes"
	"context"
	"encoding/base64"
	stderrors "errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"
	"k8s.io/utils/pointer"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	rmmetrics "github.com/AMD-AIG-AIMA/SAFE/resource-manager/pkg/metrics"
	"github.com/AMD-AIG-AIMA/SAFE/resource-manager/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/secure"
)

const (
	// DefaultHttpServiePort is the default port for HTTPS service
	DefaultHttpServiePort = 443
	// DefaultApiserverPort is the default port for Kubernetes API server
	DefaultApiserverPort           = 6443
	controlPlaneProbeBatchTimeout  = 15 * time.Second
	deprecatedDefaultNginxTemplate = "nginx.22.3.2"
	deprecatedDefaultNginxRelease  = "nginx"
	maxClusterUpgradeAttempts      = 3
	clusterUpgradeTimeout          = 6 * time.Hour
	upgradePodAttemptAnnotation    = v1.ClusterPrefix + "upgrade.attempt"
)

// guaranteeClusterControlPlane ensures the cluster control plane is in the desired state.
// It handles both creation and deletion of the control plane components.
func (r *ClusterReconciler) guaranteeClusterControlPlane(ctx context.Context, cluster *v1.Cluster) error {
	klog.Infof("cluster %s, phase %s", cluster.Name, cluster.Status.ControlPlaneStatus.Phase)

	if len(cluster.Spec.ControlPlane.Nodes) == 0 && len(bootstrapAdoptedNodes(cluster)) == 0 {
		return nil
	}

	if err := r.patchKubeControlPlanNodes(ctx, cluster); err != nil {
		klog.ErrorS(err, "failed to patch control plane nodes", "cluster", cluster.Name)
		return err
	}

	if err := r.fetchProvisionedClusterKubeConfig(ctx, cluster); err != nil {
		klog.ErrorS(err, "failed to fetch cluster kubeconfig", "cluster", cluster.Name)
		return err
	}

	if guaranteeControllerPlane(cluster) {
		return r.handleControlPlaneCreation(ctx, cluster)
	}
	if err := r.guaranteeClusterUpgrade(ctx, cluster); err != nil {
		return err
	}

	return r.clearPods(ctx, cluster)
}

// handleControlPlaneCreation manages the creation workflow for control plane.
// An adopted cluster already has its control plane and is never installed or reset here.
func (r *ClusterReconciler) handleControlPlaneCreation(ctx context.Context, cluster *v1.Cluster) error {
	if v1.IsAdoptedCluster(cluster) {
		return nil
	}
	hostsContent, err := r.generateHosts(ctx, cluster, nil)
	if err != nil {
		klog.ErrorS(err, "failed to generate hosts content", "cluster", cluster.Name)
		if !cluster.DeletionTimestamp.IsZero() {
			return r.reset(ctx, cluster, hostsContent)
		}
		return err
	}

	if cluster.Status.ControlPlaneStatus.Phase != v1.ReadyPhase && hostsContent == nil && cluster.DeletionTimestamp.IsZero() {
		klog.Infof("cluster %s Kube control plane nodes not ready, please wait", cluster.Name)
		return nil
	}

	if !cluster.DeletionTimestamp.IsZero() {
		return r.reset(ctx, cluster, hostsContent)
	}
	return r.createControlPlanePod(ctx, cluster, hostsContent)
}

// createControlPlanePod creates and manages the worker pod for cluster creation.
func (r *ClusterReconciler) createControlPlanePod(ctx context.Context, cluster *v1.Cluster, hostsContent *HostTemplateContent) error {
	if cluster.Spec.ControlPlane.SSHSecret == nil {
		if err := r.generateSSHSecret(ctx, cluster); err != nil {
			klog.ErrorS(err, "failed to generate ssh secret", "cluster", cluster.Name)
			return err
		}
	}

	pod, err := r.guaranteeCreateWorkerPodCreated(ctx, cluster, hostsContent)
	if err != nil {
		klog.ErrorS(err, "failed to create worker pod for cluster creation", "cluster", cluster.Name)
		return err
	}

	if pod == nil {
		return nil
	}

	return r.updatePodStatus(ctx, cluster, pod)
}

// updatePodStatus updates cluster phase based on pod status.
func (r *ClusterReconciler) updatePodStatus(ctx context.Context, cluster *v1.Cluster, pod *corev1.Pod) error {
	oldPhase := cluster.Status.ControlPlaneStatus.Phase
	originalCluster := client.MergeFrom(cluster.DeepCopy())
	cluster.Status.ControlPlaneStatus.Phase = v1.CreatingPhase

	if pod.Status.Phase == corev1.PodSucceeded {
		cluster.Status.ControlPlaneStatus.Phase = v1.CreatedPhase
	} else if pod.Status.Phase == corev1.PodFailed {
		cluster.Status.ControlPlaneStatus.Phase = v1.CreationFailed
	}

	if newPhase := cluster.Status.ControlPlaneStatus.Phase; newPhase != oldPhase {
		switch newPhase {
		case v1.CreatedPhase:
			rmmetrics.ClusterProvisionTotal.WithLabelValues("created").Inc()
			rmmetrics.ClusterProvisionDuration.WithLabelValues("created").Observe(time.Since(pod.CreationTimestamp.Time).Seconds())
		case v1.CreationFailed:
			rmmetrics.ClusterProvisionTotal.WithLabelValues("failed").Inc()
			rmmetrics.ClusterProvisionDuration.WithLabelValues("failed").Observe(time.Since(pod.CreationTimestamp.Time).Seconds())
		}
	}

	return r.Status().Patch(ctx, cluster, originalCluster)
}

// reset handles the reset process for a cluster's control plane.
// It manages the deletion phase and reset worker pod creation.
func (r *ClusterReconciler) reset(ctx context.Context, cluster *v1.Cluster, hostsContent *HostTemplateContent) error {
	originalCluster := client.MergeFrom(cluster.DeepCopy())

	if hostsContent == nil {
		cluster.Status.ControlPlaneStatus.Phase = v1.DeletedPhase
		return r.Status().Patch(ctx, cluster, originalCluster)
	}

	if cluster.Status.ControlPlaneStatus.Phase == v1.DeletedPhase {
		return r.patchKubeControlPlanNodes(ctx, cluster)
	}

	if cluster.Status.ControlPlaneStatus.Phase == v1.CreationFailed || cluster.Status.ControlPlaneStatus.Phase == v1.PendingPhase {
		cluster.Status.ControlPlaneStatus.Phase = v1.DeletedPhase
		return r.Status().Patch(ctx, cluster, originalCluster)
	}

	return r.handleResetPodCreation(ctx, cluster, originalCluster, hostsContent)
}

// handleResetPodCreation creates reset worker pod and updates cluster status.
func (r *ClusterReconciler) handleResetPodCreation(ctx context.Context, cluster *v1.Cluster, originalCluster client.Patch, hostsContent *HostTemplateContent) error {
	pod, err := r.guaranteeResetWorkPodCreated(ctx, cluster, hostsContent)
	if err != nil {
		return err
	}

	ownerRef := metav1.OwnerReference{
		APIVersion:         common.DefaultVersion,
		Kind:               common.PodKind,
		Name:               pod.Name,
		UID:                pod.UID,
		Controller:         pointer.Bool(true),
		BlockOwnerDeletion: pointer.Bool(true),
	}

	if _, err = r.guaranteeHostsConfigMapCreated(ctx, cluster.Name, ownerRef, hostsContent); err != nil {
		return err
	}

	r.updateResetPhase(cluster, pod)
	return r.Status().Patch(ctx, cluster, originalCluster)
}

// updateResetPhase updates cluster phase based on reset pod status.
func (r *ClusterReconciler) updateResetPhase(cluster *v1.Cluster, pod *corev1.Pod) {
	oldPhase := cluster.Status.ControlPlaneStatus.Phase
	if pod.Status.Phase == corev1.PodSucceeded {
		cluster.Status.ControlPlaneStatus.Phase = v1.DeletedPhase
	} else if pod.Status.Phase == corev1.PodFailed {
		cluster.Status.ControlPlaneStatus.Phase = v1.DeleteFailedPhase
	} else {
		cluster.Status.ControlPlaneStatus.Phase = v1.DeletingPhase
	}
	if newPhase := cluster.Status.ControlPlaneStatus.Phase; newPhase != oldPhase {
		switch newPhase {
		case v1.DeletedPhase:
			rmmetrics.ClusterDeprovisionTotal.WithLabelValues("deleted").Inc()
		case v1.DeleteFailedPhase:
			rmmetrics.ClusterDeprovisionTotal.WithLabelValues("failed").Inc()
		}
	}
}

// getUsername retrieves the username for SSH access to the cluster's control plane node.
func (r *ClusterReconciler) getUsername(ctx context.Context, cluster *v1.Cluster) (string, error) {
	if len(cluster.Spec.ControlPlane.Nodes) == 0 {
		return "", fmt.Errorf("no control plane node specified")
	}

	node := &v1.Node{}
	err := r.Get(ctx, types.NamespacedName{Name: cluster.Spec.ControlPlane.Nodes[0]}, node)
	if err != nil {
		return "", err
	}

	return r.ClusterBaseReconciler.getUsername(ctx, node, cluster)
}

// guaranteeCreateWorkerPodCreated ensures the worker pod for cluster creation is created.
// It checks for existing pods and creates a new one if needed.
func (r *ClusterReconciler) guaranteeCreateWorkerPodCreated(ctx context.Context, cluster *v1.Cluster, hostsContent *HostTemplateContent) (*corev1.Pod, error) {
	podName := fmt.Sprintf("%s-%s", cluster.Name, v1.ClusterCreateAction)
	pod := new(corev1.Pod)
	err := r.Get(ctx, types.NamespacedName{Namespace: common.PrimusSafeNamespace, Name: podName}, pod)

	if err != nil && !errors.IsNotFound(err) {
		return nil, err
	}

	if err == nil {
		return r.handleExistingPod(ctx, cluster, pod, hostsContent)
	}

	return r.createNewWorkerPod(ctx, cluster, hostsContent)
}

// handleExistingPod processes an existing pod and creates hosts configmap if valid.
func (r *ClusterReconciler) handleExistingPod(ctx context.Context, cluster *v1.Cluster, pod *corev1.Pod, hostsContent *HostTemplateContent) (*corev1.Pod, error) {
	for _, owner := range pod.OwnerReferences {
		if owner.Kind == cluster.Kind && owner.UID == cluster.UID {
			ownerRef := metav1.OwnerReference{
				APIVersion:         common.DefaultVersion,
				Kind:               common.PodKind,
				Name:               pod.Name,
				UID:                pod.UID,
				Controller:         pointer.Bool(true),
				BlockOwnerDeletion: pointer.Bool(true),
			}
			_, err := r.guaranteeHostsConfigMapCreated(ctx, cluster.Name, ownerRef, hostsContent)
			return pod, err
		}
	}

	return nil, r.Delete(ctx, pod)
}

// createNewWorkerPod creates a new worker pod for cluster creation.
func (r *ClusterReconciler) createNewWorkerPod(ctx context.Context, cluster *v1.Cluster, hostsContent *HostTemplateContent) (*corev1.Pod, error) {
	username, err := r.getUsername(ctx, cluster)
	if err != nil {
		return nil, err
	}

	for _, node := range hostsContent.Controllers {
		if err = r.prepareSystemDisk(ctx, node); err != nil {
			return nil, err
		}
	}

	cmd := getKubeSprayCreateCMD(username, getKubeSprayEnv(cluster))
	pod := generateWorkerPod(v1.ClusterCreateAction, cluster, username, cmd, getKubesprayImage(cluster), cluster.Name, hostsContent)

	r.addOwnerReferences(pod, hostsContent)

	if err = r.Create(ctx, pod); err != nil {
		return nil, err
	}

	ownerRef := metav1.OwnerReference{
		APIVersion:         common.DefaultVersion,
		Kind:               common.PodKind,
		Name:               pod.Name,
		UID:                pod.UID,
		Controller:         pointer.Bool(true),
		BlockOwnerDeletion: pointer.Bool(true),
	}

	if _, err = r.guaranteeHostsConfigMapCreated(ctx, cluster.Name, ownerRef, hostsContent); err != nil {
		return nil, err
	}

	return pod, nil
}

// addOwnerReferences adds owner references to the pod from hosts content.
func (r *ClusterReconciler) addOwnerReferences(pod *corev1.Pod, hostsContent *HostTemplateContent) {
	for _, m := range hostsContent.Controllers {
		pod.OwnerReferences = append(pod.OwnerReferences, metav1.OwnerReference{
			APIVersion: m.APIVersion,
			Kind:       m.Kind,
			Name:       m.Name,
			UID:        m.UID,
		})
	}
}

// guaranteeResetWorkPodCreated ensures the worker pod for cluster reset is created.
// It checks for existing reset pods and creates a new one if needed.
func (r *ClusterReconciler) guaranteeResetWorkPodCreated(ctx context.Context, cluster *v1.Cluster, hostsContent *HostTemplateContent) (*corev1.Pod, error) {
	labelSelector := client.MatchingLabels{
		v1.ClusterManageActionLabel:  string(v1.ClusterResetAction),
		v1.ClusterManageClusterLabel: cluster.Name,
	}

	list := new(corev1.PodList)
	err := r.List(ctx, list, client.InNamespace(common.PrimusSafeNamespace), labelSelector)
	if err != nil {
		return nil, err
	}

	if len(list.Items) > 0 {
		return &list.Items[0], nil
	}

	return r.createResetPod(ctx, cluster, hostsContent)
}

// createResetPod creates a new reset worker pod.
func (r *ClusterReconciler) createResetPod(ctx context.Context, cluster *v1.Cluster, hostsContent *HostTemplateContent) (*corev1.Pod, error) {
	username, err := r.getUsername(ctx, cluster)
	if err != nil {
		return nil, err
	}

	cmd := getKubeSprayResetCMD(username, getKubeSprayEnv(cluster))
	pod := generateWorkerPod(v1.ClusterResetAction, cluster, username, cmd, getKubesprayImage(cluster), cluster.Name, hostsContent)

	if err = r.Create(ctx, pod); err != nil {
		return nil, err
	}

	return pod, nil
}

// guaranteeClusterUpgrade runs upgrade-cluster.yml when the desired pair differs from the applied pair.
// An adopted cluster is upgraded only after its KubeSpray image and version are recorded.
func (r *ClusterReconciler) guaranteeClusterUpgrade(ctx context.Context, cluster *v1.Cluster) error {
	if !cluster.DeletionTimestamp.IsZero() || lacksAdoptedKubeSpray(cluster) {
		return nil
	}
	phase := cluster.Status.ControlPlaneStatus.Phase
	if phase != v1.ReadyPhase && phase != v1.UpgradingPhase && phase != v1.UpgradeFailedPhase {
		return nil
	}

	if phase == v1.ReadyPhase {
		if err := r.ensureAppliedKubeSprayRecorded(ctx, cluster); err != nil {
			return err
		}
	}

	// Failures only count against the target they were recorded for.
	if clusterUpgradeRetryCount(cluster) > 0 && !retryCountBelongsToTarget(cluster) {
		if err := r.persistUpgradeRetryCount(ctx, cluster, 0); err != nil {
			return err
		}
	}

	podName := fmt.Sprintf("%s-%s", cluster.Name, v1.ClusterUpgradeAction)
	pod := new(corev1.Pod)
	err := r.Get(ctx, types.NamespacedName{Namespace: common.PrimusSafeNamespace, Name: podName}, pod)
	podExists := err == nil
	if err != nil && !errors.IsNotFound(err) {
		return err
	}

	if podExists && pod.Status.Phase == corev1.PodSucceeded {
		return r.reconcileExistingUpgradePod(ctx, cluster, pod)
	}

	if !needsClusterUpgrade(cluster) {
		if podExists {
			return r.deleteUpgradePod(ctx, pod)
		}
		if phase == v1.UpgradeFailedPhase || phase == v1.UpgradingPhase {
			return r.patchControlPlanePhase(ctx, cluster, v1.ReadyPhase)
		}
		return nil
	}
	if podExists {
		return r.reconcileExistingUpgradePod(ctx, cluster, pod)
	}
	if clusterUpgradeRetryCount(cluster) >= maxClusterUpgradeAttempts {
		klog.InfoS("cluster upgrade exhausted its retry budget for the desired target",
			"cluster", cluster.Name, "target", clusterUpgradeTarget(cluster),
			"attempts", maxClusterUpgradeAttempts)
		return r.patchControlPlanePhase(ctx, cluster, v1.UpgradeFailedPhase)
	}
	targetVersion := controlPlaneString(cluster.Spec.ControlPlane.KubeVersion)
	targetImage := controlPlaneString(cluster.Spec.ControlPlane.KubeSprayImage)
	versionOrImageChanged := appliedKubeVersion(cluster) != targetVersion ||
		appliedKubeSprayImage(cluster) != targetImage
	if versionOrImageChanged && (!isSupportedKubeSprayPair(targetImage, targetVersion) ||
		!isAllowedKubeVersionUpgrade(appliedKubeVersion(cluster), targetVersion)) {
		klog.Errorf("cluster %s has invalid kubespray upgrade target %s with %s",
			cluster.Name, targetVersion, targetImage)
		return r.patchControlPlanePhase(ctx, cluster, v1.ReadyPhase)
	}
	if maxPods := cluster.Spec.ControlPlane.KubeletMaxPods; maxPods != nil {
		limit := v1.KubeletMaxPodsLimit(cluster.Spec.ControlPlane.KubeNetworkNodePrefix)
		if *maxPods == 0 || *maxPods > limit {
			klog.Errorf("cluster %s has invalid kubeletMaxPods %d, limit is %d",
				cluster.Name, *maxPods, limit)
			return r.patchControlPlanePhase(ctx, cluster, v1.ReadyPhase)
		}
	}
	active, err := r.hasActiveScalePod(ctx, cluster.Name)
	if err != nil {
		return err
	}
	if active {
		return nil
	}

	hostsContent, err := r.generateUpgradeHosts(ctx, cluster, true)
	if err != nil {
		if stderrors.Is(err, errUpgradeWorkerNotReady) {
			klog.InfoS("cluster upgrade is waiting for ready workers", "cluster", cluster.Name, "error", err)
			return nil
		}
		return err
	}
	if err = r.patchControlPlanePhase(ctx, cluster, v1.UpgradingPhase); err != nil {
		return err
	}
	active, err = r.hasActiveScalePod(ctx, cluster.Name)
	if err != nil {
		return err
	}
	if active {
		return r.patchControlPlanePhase(ctx, cluster, v1.ReadyPhase)
	}
	upgradePod, err := r.createUpgradeWorkerPod(ctx, cluster, hostsContent)
	if err != nil {
		return err
	}
	return r.updateUpgradePodStatus(ctx, cluster, upgradePod)
}

// reconcileExistingUpgradePod updates cluster phase from an in-flight upgrade pod.
func (r *ClusterReconciler) reconcileExistingUpgradePod(ctx context.Context, cluster *v1.Cluster, pod *corev1.Pod) error {
	if !upgradePodOwnedByCluster(cluster, pod) {
		return r.deleteUpgradePod(ctx, pod)
	}
	if pod.Status.Phase == corev1.PodSucceeded {
		if err := r.persistAppliedClusterConfig(ctx, cluster, upgradePodTargetVersion(pod),
			upgradePodTargetImage(pod), upgradePodTargetMaxPods(pod)); err != nil {
			return err
		}
		if !upgradePodMatchesSpec(cluster, pod) {
			return r.deleteUpgradePod(ctx, pod)
		}
		return r.patchControlPlanePhase(ctx, cluster, v1.ReadyPhase)
	}
	if pod.Status.Phase == corev1.PodFailed || upgradePodTimedOut(pod, time.Now()) {
		if !upgradePodMatchesSpec(cluster, pod) {
			if err := r.persistUpgradeRetryCount(ctx, cluster, 0); err != nil {
				return err
			}
			return r.deleteUpgradePod(ctx, pod)
		}
		attempt := upgradePodAttempt(pod)
		retryCount := clusterUpgradeRetryCount(cluster)
		if retryCount < attempt-1 {
			return r.deleteUpgradePod(ctx, pod)
		}
		if err := r.persistUpgradeRetryCount(ctx, cluster, attempt); err != nil {
			return err
		}
		return r.deleteUpgradePod(ctx, pod)
	}
	hostsContent, err := r.generateUpgradeHosts(ctx, cluster, false)
	if err != nil {
		return err
	}
	if _, err = r.guaranteeHostsConfigMapCreated(ctx, cluster.Name,
		createKubernetesClusterOwnerReference(cluster), hostsContent); err != nil {
		return err
	}
	return r.updateUpgradePodStatus(ctx, cluster, pod)
}

// deleteUpgradePod requests deletion and waits for a later reconcile to advance the phase.
func (r *ClusterReconciler) deleteUpgradePod(ctx context.Context, pod *corev1.Pod) error {
	if !pod.GetDeletionTimestamp().IsZero() {
		return nil
	}
	return r.Delete(ctx, pod)
}

// upgradePodTimedOut reports whether a nonterminal upgrade pod exceeded its deadline.
func upgradePodTimedOut(pod *corev1.Pod, now time.Time) bool {
	if pod == nil || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return false
	}
	startedAt := pod.CreationTimestamp.Time
	if pod.Status.StartTime != nil {
		startedAt = pod.Status.StartTime.Time
	}
	return !startedAt.IsZero() && !now.Before(startedAt.Add(clusterUpgradeTimeout))
}

// createUpgradeWorkerPod creates the kubespray upgrade-cluster.yml worker pod.
func (r *ClusterReconciler) createUpgradeWorkerPod(ctx context.Context, cluster *v1.Cluster, hostsContent *HostTemplateContent) (*corev1.Pod, error) {
	username, err := r.getUsername(ctx, cluster)
	if err != nil {
		return nil, err
	}
	cmd := getKubeSprayUpgradeCMD(username, getKubeSprayEnv(cluster))
	pod := generateWorkerPod(v1.ClusterUpgradeAction, cluster, username, cmd, getKubesprayImage(cluster), cluster.Name, hostsContent)
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[v1.ClusterAppliedKubeVersionAnnotation] = controlPlaneString(cluster.Spec.ControlPlane.KubeVersion)
	pod.Annotations[v1.ClusterAppliedKubeSprayImageAnnotation] = controlPlaneString(cluster.Spec.ControlPlane.KubeSprayImage)
	pod.Annotations[v1.ClusterAppliedKubeletMaxPodsAnnotation] = desiredKubeletMaxPods(cluster)
	pod.Annotations[upgradePodAttemptAnnotation] = strconv.Itoa(clusterUpgradeRetryCount(cluster) + 1)
	pod.Spec.ActiveDeadlineSeconds = pointer.Int64(int64(clusterUpgradeTimeout / time.Second))
	r.addOwnerReferences(pod, hostsContent)
	if _, err = r.guaranteeHostsConfigMapCreated(ctx, cluster.Name,
		createKubernetesClusterOwnerReference(cluster), hostsContent); err != nil {
		return nil, err
	}
	if err = r.Create(ctx, pod); err != nil {
		return nil, err
	}
	return pod, nil
}

// updateUpgradePodStatus sets Upgrading / UpgradeFailed from the worker pod phase.
func (r *ClusterReconciler) updateUpgradePodStatus(ctx context.Context, cluster *v1.Cluster, pod *corev1.Pod) error {
	phase := v1.UpgradingPhase
	if pod.Status.Phase == corev1.PodFailed {
		phase = v1.UpgradeFailedPhase
	} else if pod.Status.Phase == corev1.PodSucceeded {
		if err := r.persistAppliedClusterConfig(ctx, cluster, upgradePodTargetVersion(pod),
			upgradePodTargetImage(pod), upgradePodTargetMaxPods(pod)); err != nil {
			return err
		}
		phase = v1.ReadyPhase
	}
	return r.patchControlPlanePhase(ctx, cluster, phase)
}

func (r *ClusterReconciler) patchControlPlanePhase(ctx context.Context, cluster *v1.Cluster, phase v1.ClusterPhase) error {
	if cluster.Status.ControlPlaneStatus.Phase == phase {
		return nil
	}
	originalCluster := client.MergeFrom(cluster.DeepCopy())
	cluster.Status.ControlPlaneStatus.Phase = phase
	return r.Status().Patch(ctx, cluster, originalCluster)
}

func (r *ClusterReconciler) ensureAppliedKubeSprayRecorded(ctx context.Context, cluster *v1.Cluster) error {
	if hasAppliedKubeSprayRecord(cluster) {
		return nil
	}
	image := controlPlaneString(cluster.Spec.ControlPlane.KubeSprayImage)
	version := controlPlaneString(cluster.Spec.ControlPlane.KubeVersion)
	if _, _, _, ok := v1.ParseKubeVersion(version); !ok {
		klog.Infof("cluster %s upgrade baseline is not available", cluster.Name)
		return nil
	}
	return r.persistAppliedClusterConfig(ctx, cluster, version, image, desiredKubeletMaxPods(cluster))
}

func (r *ClusterReconciler) persistAppliedClusterConfig(ctx context.Context, cluster *v1.Cluster,
	version, image, maxPods string) error {
	latest := &v1.Cluster{}
	if err := r.Get(ctx, types.NamespacedName{Name: cluster.Name}, latest); err != nil {
		return err
	}
	verChanged := v1.SetAnnotation(latest, v1.ClusterAppliedKubeVersionAnnotation, version)
	imgChanged := v1.SetAnnotation(latest, v1.ClusterAppliedKubeSprayImageAnnotation, image)
	maxPodsChanged := setOptionalAnnotation(latest, v1.ClusterAppliedKubeletMaxPodsAnnotation, maxPods)
	retryChanged := v1.SetAnnotation(latest, v1.ClusterUpgradeRetryCountAnnotation, "0")
	targetChanged := v1.RemoveAnnotation(latest, v1.ClusterUpgradeRetryTargetAnnotation)
	if !verChanged && !imgChanged && !maxPodsChanged && !retryChanged && !targetChanged {
		cluster.SetAnnotations(latest.GetAnnotations())
		return nil
	}
	if err := r.Update(ctx, latest); err != nil {
		return err
	}
	cluster.SetAnnotations(latest.GetAnnotations())
	cluster.SetResourceVersion(latest.GetResourceVersion())
	return nil
}

// setOptionalAnnotation stores non-empty values and removes empty values.
func setOptionalAnnotation(object metav1.Object, key, value string) bool {
	if value == "" {
		return v1.RemoveAnnotation(object, key)
	}
	return v1.SetAnnotation(object, key, value)
}

// persistUpgradeRetryCount records completed failures together with the target they belong to.
func (r *ClusterReconciler) persistUpgradeRetryCount(ctx context.Context, cluster *v1.Cluster, count int) error {
	latest := new(v1.Cluster)
	if err := r.Get(ctx, types.NamespacedName{Name: cluster.Name}, latest); err != nil {
		return err
	}
	countChanged := v1.SetAnnotation(latest, v1.ClusterUpgradeRetryCountAnnotation, strconv.Itoa(count))
	targetChanged := false
	if count > 0 {
		targetChanged = v1.SetAnnotation(latest, v1.ClusterUpgradeRetryTargetAnnotation, clusterUpgradeTarget(cluster))
	} else {
		targetChanged = v1.RemoveAnnotation(latest, v1.ClusterUpgradeRetryTargetAnnotation)
	}
	if !countChanged && !targetChanged {
		cluster.SetAnnotations(latest.GetAnnotations())
		return nil
	}
	if err := r.Update(ctx, latest); err != nil {
		return err
	}
	cluster.SetAnnotations(latest.GetAnnotations())
	cluster.SetResourceVersion(latest.GetResourceVersion())
	return nil
}

// hasActiveScalePod reports whether a scale operation is still running.
func (r *ClusterReconciler) hasActiveScalePod(ctx context.Context, clusterName string) (bool, error) {
	pods := new(corev1.PodList)
	if err := r.List(ctx, pods, client.InNamespace(common.PrimusSafeNamespace),
		client.MatchingLabels{v1.ClusterManageClusterLabel: clusterName}); err != nil {
		return false, err
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		action := pod.Labels[v1.ClusterManageActionLabel]
		if action != string(v1.ClusterScaleUpAction) && action != string(v1.ClusterScaleDownAction) {
			continue
		}
		if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
			return true, nil
		}
	}
	return false, nil
}

func upgradePodOwnedByCluster(cluster *v1.Cluster, pod *corev1.Pod) bool {
	for _, owner := range pod.OwnerReferences {
		if owner.Kind == cluster.Kind && owner.UID == cluster.UID {
			return true
		}
	}
	return false
}

func upgradePodMatchesSpec(cluster *v1.Cluster, pod *corev1.Pod) bool {
	return upgradePodTargetVersion(pod) == controlPlaneString(cluster.Spec.ControlPlane.KubeVersion) &&
		upgradePodTargetImage(pod) == controlPlaneString(cluster.Spec.ControlPlane.KubeSprayImage) &&
		upgradePodTargetMaxPods(pod) == desiredKubeletMaxPods(cluster)
}

func upgradePodTargetVersion(pod *corev1.Pod) string {
	return v1.GetAnnotation(pod, v1.ClusterAppliedKubeVersionAnnotation)
}

func upgradePodTargetImage(pod *corev1.Pod) string {
	return v1.GetAnnotation(pod, v1.ClusterAppliedKubeSprayImageAnnotation)
}

func upgradePodTargetMaxPods(pod *corev1.Pod) string {
	return v1.GetAnnotation(pod, v1.ClusterAppliedKubeletMaxPodsAnnotation)
}

func upgradePodAttempt(pod *corev1.Pod) int {
	attempt, _ := strconv.Atoi(v1.GetAnnotation(pod, upgradePodAttemptAnnotation))
	if attempt < 1 {
		return 1
	}
	return attempt
}

func clusterUpgradeRetryCount(cluster *v1.Cluster) int {
	count, _ := strconv.Atoi(v1.GetAnnotation(cluster, v1.ClusterUpgradeRetryCountAnnotation))
	if count < 0 {
		return 0
	}
	return count
}

// clusterUpgradeTarget identifies the desired image, version, and kubelet capacity.
func clusterUpgradeTarget(cluster *v1.Cluster) string {
	return controlPlaneString(cluster.Spec.ControlPlane.KubeSprayImage) + "|" +
		controlPlaneString(cluster.Spec.ControlPlane.KubeVersion) + "|" +
		desiredKubeletMaxPods(cluster)
}

// retryCountBelongsToTarget reports whether the recorded failures apply to the desired target.
func retryCountBelongsToTarget(cluster *v1.Cluster) bool {
	return v1.GetAnnotation(cluster, v1.ClusterUpgradeRetryTargetAnnotation) == clusterUpgradeTarget(cluster)
}

// getControllerPlaneNodes retrieves all control plane nodes for the cluster.
func (r *ClusterReconciler) getControllerPlaneNodes(ctx context.Context, cluster *v1.Cluster) ([]*v1.Node, error) {
	if len(cluster.Spec.ControlPlane.Nodes) == 0 {
		return bootstrapAdoptedNodes(cluster), nil
	}
	nodes := make([]*v1.Node, 0, len(cluster.Spec.ControlPlane.Nodes))

	for _, v := range cluster.Spec.ControlPlane.Nodes {
		node := new(v1.Node)
		if err := r.Get(ctx, types.NamespacedName{Name: v}, node); err != nil {
			// A pending adopted cluster may list control planes that are not registered yet.
			if apierrors.IsNotFound(err) && isAdoptedClusterPending(cluster) {
				continue
			}
			return nil, err
		}
		nodes = append(nodes, node.DeepCopy())
	}
	if len(nodes) == 0 {
		return bootstrapAdoptedNodes(cluster), nil
	}
	return nodes, nil
}

// fetchProvisionedClusterKubeConfig fetches and stores the kubeconfig for a provisioned cluster.
// It connects via SSH to retrieve the config and validates it.
func (r *ClusterReconciler) fetchProvisionedClusterKubeConfig(ctx context.Context, cluster *v1.Cluster) error {
	if !r.shouldFetchKubeConfig(cluster) {
		r.refreshClientCert(ctx, cluster)
		return nil
	}

	nodes, err := r.getControllerPlaneNodes(ctx, cluster)
	if err != nil || len(nodes) == 0 {
		return err
	}

	config, err := r.fetchConfigFromControlPlane(ctx, nodes)
	if err != nil {
		return err
	}
	// An adopted cluster must never fall through to installation when its kubeconfig is unreadable.
	if config == nil && isAdoptedClusterPending(cluster) {
		return fmt.Errorf("kubeconfig of adopted cluster %s is not readable from control plane", cluster.Name)
	}

	return r.updateClusterKubeConfig(ctx, cluster, nodes, config)
}

// isAdoptedClusterPending reports whether an adopted cluster is still being brought under management.
func isAdoptedClusterPending(cluster *v1.Cluster) bool {
	return cluster.GetDeletionTimestamp().IsZero() &&
		v1.GetAnnotation(cluster, v1.ClusterAdoptAnnotation) == v1.TrueStr
}

// fetchConfigFromControlPlane reads the provisioned kubeconfig from the first control plane that
// answers. Every control plane holds the same credentials, so one unreachable node must not block
// adoption while its peers are healthy.
func (r *ClusterReconciler) fetchConfigFromControlPlane(ctx context.Context,
	nodes []*v1.Node) (*rest.Config, error) {
	var lastErr error
	for _, node := range nodes {
		config, err := r.fetchConfigFromSSH(ctx, node)
		if err != nil {
			klog.ErrorS(err, "failed to read kubeconfig from control plane, trying peers",
				"node", node.Name)
			lastErr = err
			continue
		}
		// fetchConfigFromSSH reports an unusable kubeconfig as a nil config without an error.
		if config == nil {
			continue
		}
		return config, nil
	}
	return nil, lastErr
}

// shouldFetchKubeConfig determines if kubeconfig should be fetched.
func (r *ClusterReconciler) shouldFetchKubeConfig(cluster *v1.Cluster) bool {
	if cluster.Status.ControlPlaneStatus.Phase != v1.CreatedPhase && cluster.Status.ControlPlaneStatus.Phase != "" {
		return false
	}

	hasData := len(cluster.Status.ControlPlaneStatus.CAData) != 0 &&
		len(cluster.Status.ControlPlaneStatus.CertData) != 0 &&
		len(cluster.Status.ControlPlaneStatus.KeyData) != 0

	return !hasData
}

// kubeConfigReadTimeout bounds the read of the provisioned kubeconfig from a control plane.
const kubeConfigReadTimeout = 30 * time.Second

// errRunUnfinished is returned by runBounded when fn did not return in time.
var errRunUnfinished = stderrors.New("not finished in time")

// runBounded runs fn and returns its error. When fn has not returned within timeout or before ctx
// is done, it calls stop, which must make fn return, and returns an error wrapping errRunUnfinished.
func runBounded(ctx context.Context, timeout time.Duration, fn func() error, stop func()) error {
	done := make(chan error, 1)
	go func() { done <- fn() }()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		stop()
		return fmt.Errorf("%w: %v", errRunUnfinished, ctx.Err())
	case <-timer.C:
		stop()
		return fmt.Errorf("%w: no result after %s", errRunUnfinished, timeout)
	}
}

// fetchConfigFromSSH retrieves and validates kubeconfig via SSH.
func (r *ClusterReconciler) fetchConfigFromSSH(ctx context.Context, node *v1.Node) (*rest.Config, error) {
	sshClient, err := utils.GetSSHClient(ctx, r.Client, node)
	if err != nil {
		return nil, err
	}
	defer sshClient.Close()

	session, err := sshClient.NewSession()
	if err != nil {
		return nil, fmt.Errorf("new session failed %s", err)
	}
	defer session.Close()

	var b bytes.Buffer
	session.Stdout = &b

	err = runBounded(ctx, kubeConfigReadTimeout, func() error {
		return session.Run(fmt.Sprintf("sudo cat %s", ProvisionedKubeConfigPath))
	}, func() { _ = sshClient.Close() })
	if stderrors.Is(err, errRunUnfinished) {
		return nil, fmt.Errorf("read %s from node %s: %w", ProvisionedKubeConfigPath, node.Name, err)
	}
	if err != nil {
		klog.ErrorS(err, "failed to get config", "path", ProvisionedKubeConfigPath)
		return nil, nil
	}

	config, err := clientcmd.Load(b.Bytes())
	if err != nil {
		klog.ErrorS(err, "failed to load config")
		return nil, nil
	}

	conf, err := clientcmd.NewNonInteractiveClientConfig(*config, "", &clientcmd.ConfigOverrides{}, nil).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("parse config failed %+v", err)
	}

	conf.Host = fmt.Sprintf("https://%s:%d", node.Spec.PrivateIP, DefaultApiserverPort)
	return conf, err
}

// updateClusterKubeConfig updates cluster status with kubeconfig data.
func (r *ClusterReconciler) updateClusterKubeConfig(ctx context.Context, cluster *v1.Cluster, nodes []*v1.Node, restConfig *rest.Config) error {
	if restConfig == nil {
		return nil
	}
	if _, err := r.clientSet.CoreV1().Nodes().List(ctx, metav1.ListOptions{}); err != nil {
		klog.ErrorS(err, "failed to list node", "cluster", cluster.Name)
		return nil
	}

	image := controlPlaneString(cluster.Spec.ControlPlane.KubeSprayImage)
	version := controlPlaneString(cluster.Spec.ControlPlane.KubeVersion)
	if _, _, _, ok := v1.ParseKubeVersion(version); !ok {
		version, _ = v1.KubeVersionForKubeSprayImage(image)
	}
	if version != "" {
		if err := r.persistAppliedClusterConfig(ctx, cluster, version, image,
			desiredKubeletMaxPods(cluster)); err != nil {
			return err
		}
	}

	originalCluster := client.MergeFrom(cluster.DeepCopy())
	cluster.Status.ControlPlaneStatus.CertData = base64.StdEncoding.EncodeToString(restConfig.CertData)
	cluster.Status.ControlPlaneStatus.CAData = base64.StdEncoding.EncodeToString(restConfig.CAData)
	cluster.Status.ControlPlaneStatus.KeyData = base64.StdEncoding.EncodeToString(restConfig.KeyData)

	cluster.Status.ControlPlaneStatus.Endpoints = make([]string, 0, len(nodes))
	for _, n := range nodes {
		endpoint := fmt.Sprintf("https://%s:%d", n.Spec.PrivateIP, v1.GetApiserverPort(cluster))
		cluster.Status.ControlPlaneStatus.Endpoints = append(cluster.Status.ControlPlaneStatus.Endpoints, endpoint)
	}

	cluster.Status.ControlPlaneStatus.Phase = v1.ReadyPhase

	if err := r.Status().Patch(ctx, cluster, originalCluster); err != nil {
		return fmt.Errorf("failed load config %+v", err)
	}
	return nil
}

// patchKubeControlPlanNodes updates the control plane nodes with cluster ownership information.
func (r *ClusterReconciler) patchKubeControlPlanNodes(ctx context.Context, cluster *v1.Cluster) error {
	patch := func(ctx context.Context, name string) error {
		node, err := r.getNode(ctx, name)
		if err != nil {
			klog.Errorf("patch machine node failed %+v", err)
			if errors.IsNotFound(err) {
				return nil
			}
			return err
		}
		return r.patchMachineNode(ctx, cluster, node)
	}

	for _, name := range cluster.Spec.ControlPlane.Nodes {
		if err := patch(ctx, name); err != nil {
			return fmt.Errorf("KubeControlPlane %+v", err)
		}
	}

	return nil
}

// patchMachineNode updates a node's cluster ownership and owner references.
func (r *ClusterReconciler) patchMachineNode(ctx context.Context, cluster *v1.Cluster, node *v1.Node) error {
	if cluster.DeletionTimestamp.IsZero() {
		if node.Labels == nil {
			node.Labels = map[string]string{}
		}
		node.Labels[v1.KubernetesControlPlane] = ""
		node.Spec.Cluster = &cluster.Name
	} else if cluster.Status.ControlPlaneStatus.Phase == v1.DeletedPhase {
		node.Spec.Cluster = nil
		klog.Infof("nodes %s remove owner references", node.Name)
	} else {
		return nil
	}

	return r.Update(ctx, node)
}

// generateSSHSecret creates an SSH secret for cluster access if it doesn't exist.
func (r *ClusterReconciler) generateSSHSecret(ctx context.Context, cluster *v1.Cluster) error {
	secret := new(corev1.Secret)
	err := r.Get(ctx, types.NamespacedName{
		Namespace: common.PrimusSafeNamespace,
		Name:      cluster.Name,
	}, secret)

	if err == nil || !errors.IsNotFound(err) {
		return err
	}

	username, private, pub, err := r.createSSHKeyPair(ctx, cluster)
	if err != nil {
		return err
	}

	secret = &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            cluster.Name,
			Namespace:       common.PrimusSafeNamespace,
			OwnerReferences: []metav1.OwnerReference{createKubernetesClusterOwnerReference(cluster)},
		},
		Data: map[string][]byte{
			utils.Username:     []byte(username),
			utils.Authorize:    private,
			utils.AuthorizePub: pub,
		},
		Type: corev1.SecretTypeOpaque,
	}

	err = r.Create(ctx, secret)
	if err != nil {
		if errors.IsAlreadyExists(err) {
			return nil
		}
		return err
	}

	return nil
}

// createSSHKeyPair creates SSH key pair for the cluster.
func (r *ClusterReconciler) createSSHKeyPair(ctx context.Context, cluster *v1.Cluster) (string, []byte, []byte, error) {
	node := new(v1.Node)
	err := r.Get(ctx, types.NamespacedName{Name: cluster.Spec.ControlPlane.Nodes[0]}, node)
	if err != nil {
		return "", nil, nil, err
	}

	username, err := r.ClusterBaseReconciler.getUsername(ctx, node, cluster)
	if err != nil {
		return "", nil, nil, err
	}

	private, pub, err := secure.MakeSSHKeyPair()
	if err != nil {
		return "", nil, nil, err
	}

	return username, private, pub, nil
}

// clearPods cleans up succeeded pods that are older than one hour.
func (r *ClusterReconciler) clearPods(ctx context.Context, cluster *v1.Cluster) error {
	labelSelector := client.MatchingLabels{v1.ClusterManageClusterLabel: cluster.Name}
	list := new(corev1.PodList)
	err := r.List(ctx, list, client.InNamespace(common.PrimusSafeNamespace), labelSelector)
	if err != nil {
		return err
	}

	for _, pod := range list.Items {
		if pod.Status.Phase != corev1.PodSucceeded {
			continue
		}

		if time.Now().UTC().After(pod.CreationTimestamp.Add(time.Hour)) {
			if err = r.Delete(ctx, &pod); err != nil {
				klog.Errorf("cluster %s delete pod failed %+v", cluster.Name, err)
			}
		}
	}

	return nil
}

// guaranteeService creates the Kubernetes service and endpoints for the cluster.
func (r *ClusterReconciler) guaranteeService(ctx context.Context, cluster *v1.Cluster) error {
	if !cluster.IsReady() && cluster.Status.ControlPlaneStatus.Phase != v1.CreatedPhase {
		return nil
	}

	nodes, err := r.getControllerPlaneNodes(ctx, cluster)
	if err != nil {
		return err
	}

	if len(nodes) == 0 {
		return nil
	}

	if err = r.guaranteeEndpoints(ctx, cluster, nodes); err != nil {
		return err
	}

	return r.guaranteeServiceResource(ctx, cluster)
}

// filterHealthyControlPlaneAddresses keeps apiserver endpoints that respond to ServerVersion.
func (r *ClusterReconciler) filterHealthyControlPlaneAddresses(ctx context.Context, cluster *v1.Cluster,
	nodes []*v1.Node) []corev1.EndpointAddress {
	all := make([]corev1.EndpointAddress, 0, len(nodes))
	for _, node := range nodes {
		all = append(all, corev1.EndpointAddress{IP: node.Spec.PrivateIP})
	}
	cps := cluster.Status.ControlPlaneStatus
	if cps.CertData == "" || cps.KeyData == "" {
		return all
	}

	healthy := make([]corev1.EndpointAddress, 0, len(nodes))
	probeCtx, cancel := context.WithTimeout(ctx, controlPlaneProbeBatchTimeout)
	defer cancel()

	// Fan out over control plane nodes only, so per-cluster concurrency is bounded by the etcd
	// quorum size (typically 3 or 5) rather than by how many workers the cluster has. Reconciles
	// run at the manager's MaxConcurrentReconciles, keeping the aggregate in the tens, and each
	// batch is additionally capped by controlPlaneProbeBatchTimeout.
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, node := range nodes {
		if probeCtx.Err() != nil {
			break
		}
		wg.Add(1)
		go func(node *v1.Node) {
			defer wg.Done()
			if probeCtx.Err() != nil {
				return
			}
			endpoint := fmt.Sprintf("https://%s:%d", node.Spec.PrivateIP, v1.GetApiserverPort(cluster))
			_, restCfg, err := commonclient.NewClientSet(endpoint, cps.CertData, cps.KeyData, cps.CAData, true,
				commonclient.WithServerName(v1.GetApiserverServerName(cluster)))
			if err != nil {
				return
			}
			if err = commonclient.ProbeRESTConfigWithContext(probeCtx, restCfg); err != nil {
				klog.V(4).InfoS("control plane apiserver probe failed",
					"cluster", cluster.Name, "node", node.Name, "err", err)
				return
			}
			mu.Lock()
			healthy = append(healthy, corev1.EndpointAddress{IP: node.Spec.PrivateIP})
			mu.Unlock()
		}(node)
	}
	wg.Wait()
	if len(healthy) == 0 {
		if preserved := r.existingControlPlaneEndpointAddresses(ctx, cluster); len(preserved) > 0 {
			klog.Warningf("no healthy control plane endpoints for cluster %s, preserving %d existing backends",
				cluster.Name, len(preserved))
			return preserved
		}
		klog.Warningf("no healthy control plane endpoints for cluster %s, keeping all registered nodes", cluster.Name)
		return all
	}
	return healthy
}

// existingControlPlaneEndpointAddresses returns the current admin-plane backend pool.
func (r *ClusterReconciler) existingControlPlaneEndpointAddresses(ctx context.Context,
	cluster *v1.Cluster) []corev1.EndpointAddress {
	existing := new(corev1.Endpoints)
	err := r.Get(ctx, types.NamespacedName{Name: cluster.Name, Namespace: common.PrimusSafeNamespace}, existing)
	if err != nil {
		return nil
	}
	addresses := make([]corev1.EndpointAddress, 0)
	for _, subset := range existing.Subsets {
		for _, addr := range subset.Addresses {
			if addr.IP != "" {
				addresses = append(addresses, addr)
			}
		}
	}
	return addresses
}

// guaranteeEndpoints creates or syncs the endpoints resource for the cluster.
func (r *ClusterReconciler) guaranteeEndpoints(ctx context.Context, cluster *v1.Cluster, nodes []*v1.Node) error {
	addresses := r.filterHealthyControlPlaneAddresses(ctx, cluster, nodes)
	desiredPorts := []corev1.EndpointPort{{
		Name:     "https",
		Port:     int32(v1.GetApiserverPort(cluster)),
		Protocol: corev1.ProtocolTCP,
	}}
	desiredSubset := corev1.EndpointSubset{Addresses: addresses, Ports: desiredPorts}

	existing := new(corev1.Endpoints)
	err := r.Get(ctx, types.NamespacedName{Name: cluster.Name, Namespace: common.PrimusSafeNamespace}, existing)
	if err != nil && !errors.IsNotFound(err) {
		return err
	}
	if errors.IsNotFound(err) {
		endpoint := &corev1.Endpoints{
			ObjectMeta: metav1.ObjectMeta{
				Name:            cluster.Name,
				Namespace:       common.PrimusSafeNamespace,
				OwnerReferences: []metav1.OwnerReference{createKubernetesClusterOwnerReference(cluster)},
			},
			Subsets: []corev1.EndpointSubset{desiredSubset},
		}
		if err = r.Create(ctx, endpoint); err != nil {
			return fmt.Errorf("create cluster endpoint failed %+v", err)
		}
		return nil
	}

	isChanged := false
	if len(existing.Subsets) != 1 {
		existing.Subsets = []corev1.EndpointSubset{desiredSubset}
		isChanged = true
	} else {
		cur := existing.Subsets[0]
		if len(cur.Ports) != 1 || cur.Ports[0].Port != desiredPorts[0].Port {
			existing.Subsets[0].Ports = desiredPorts
			isChanged = true
		}
		if !endpointSubsetEqual(cur, desiredSubset) {
			existing.Subsets[0].Addresses = addresses
			isChanged = true
		}
	}
	if !isChanged {
		return nil
	}
	if err = r.Update(ctx, existing); err != nil {
		return fmt.Errorf("update cluster endpoint failed %+v", err)
	}
	klog.Infof("synced control plane endpoints for cluster %s, addresses: %d", cluster.Name, len(addresses))
	r.markClusterClientFactoryStale(cluster.Name, "control plane endpoints changed")
	return nil
}

// guaranteeServiceResource creates the service resource for the cluster.
func (r *ClusterReconciler) guaranteeServiceResource(ctx context.Context, cluster *v1.Cluster) error {
	service := new(corev1.Service)
	err := r.Get(ctx, types.NamespacedName{
		Name:      cluster.Name,
		Namespace: common.PrimusSafeNamespace,
	}, service)

	if err != nil && !errors.IsNotFound(err) {
		return err
	}

	if err == nil {
		return nil
	}

	service = &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:            cluster.Name,
			Namespace:       common.PrimusSafeNamespace,
			OwnerReferences: []metav1.OwnerReference{createKubernetesClusterOwnerReference(cluster)},
		},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{{
				Name:       "https",
				Protocol:   "TCP",
				Port:       DefaultHttpServiePort,
				TargetPort: intstr.IntOrString{IntVal: int32(v1.GetApiserverPort(cluster))},
			}},
			Type:            corev1.ServiceTypeClusterIP,
			SessionAffinity: corev1.ServiceAffinityNone,
		},
	}

	if err = r.Create(ctx, service); err != nil {
		return fmt.Errorf("create cluster service failed %+v", err)
	}

	return nil
}

// guaranteeNamespace: ensures a namespace exists in the cluster.
func (r *ClusterReconciler) guaranteeNamespace(ctx context.Context, client kubernetes.Interface, namespace string) error {
	_, err := client.CoreV1().Namespaces().Get(ctx, namespace, metav1.GetOptions{})
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
		ns := &corev1.Namespace{
			TypeMeta: metav1.TypeMeta{},
			ObjectMeta: metav1.ObjectMeta{
				Name: namespace,
			},
			Spec:   corev1.NamespaceSpec{},
			Status: corev1.NamespaceStatus{},
		}
		_, err = client.CoreV1().Namespaces().Create(ctx, ns, metav1.CreateOptions{})
		if err != nil {
			return err
		}
	}
	return nil
}

// guaranteeDefaultAddon ensures default addons are installed in the cluster.
// Creates Addon resources based on cluster configuration.
func (r *ClusterReconciler) guaranteeDefaultAddon(ctx context.Context, cluster *v1.Cluster) (ctrlruntime.Result, error) {
	if err := r.cleanupDeprecatedDefaultNginxAddon(ctx, cluster); err != nil {
		return reconcile.Result{}, err
	}

	selector := labels.NewSelector()
	labelsArr := []string{""}
	if cluster.Spec.ControlPlane.KubeVersion != nil {
		labelsArr = append(labelsArr, *cluster.Spec.ControlPlane.KubeVersion)
	}
	req, err := labels.NewRequirement(v1.AddonDefaultLabel, selection.In, labelsArr)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("new requirement failed %+v", err)
	}
	selector = selector.Add(*req)
	templates := new(v1.AddonTemplateList)
	err = r.List(ctx, templates, &client.ListOptions{
		LabelSelector: selector,
	})
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("list addon templates failed %+v", err)
	}
	var held map[string]string
	for _, template := range templates.Items {
		if isDefaultAddonSkipped(&template, cluster.Name) {
			continue
		}
		component := getComponentName(template.Name)
		name := fmt.Sprintf("%s-%s", cluster.Name, component)
		addon := new(v1.Addon)
		err = r.Get(ctx, types.NamespacedName{Name: name}, addon)
		if err != nil {
			if apierrors.IsNotFound(err) {
				namespace := template.Spec.HelmDefaultNamespace
				if namespace == "" {
					namespace = "default"
				}
				if held == nil {
					if held, err = clusterReleases(ctx, r.Client, cluster, releaseHolders{}); err != nil {
						return reconcile.Result{}, err
					}
				}
				// The release was handed over, such as to an AddonSuite; two Addons on one release would upgrade
				// it back and forth, and the webhook refuses an Addon on a suite's release.
				if by := held[v1.SuiteRelease(cluster.Name, namespace, component)]; by != "" {
					klog.V(4).Infof("default addon %s is not created: %s holds its release", name, by)
					continue
				}
				addon = &v1.Addon{
					TypeMeta: metav1.TypeMeta{},
					ObjectMeta: metav1.ObjectMeta{
						Name: name,
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion:         cluster.APIVersion,
								Kind:               cluster.Kind,
								Name:               cluster.Name,
								UID:                cluster.UID,
								Controller:         pointer.Bool(true),
								BlockOwnerDeletion: pointer.Bool(true),
							},
						},
					},
					Spec: v1.AddonSpec{
						Cluster: &corev1.ObjectReference{
							Kind:            cluster.Kind,
							Namespace:       cluster.Namespace,
							Name:            cluster.Name,
							UID:             cluster.UID,
							APIVersion:      cluster.APIVersion,
							ResourceVersion: cluster.ResourceVersion,
						},
						AddonSource: v1.AddonSource{
							HelmRepository: &v1.HelmRepository{
								ReleaseName:     component,
								PlainHTTP:       false,
								ChartVersion:    "",
								Namespace:       namespace,
								Values:          "",
								PreviousVersion: nil,
								Template: &corev1.ObjectReference{
									Kind:            template.Kind,
									Namespace:       template.Namespace,
									Name:            template.Name,
									UID:             template.UID,
									APIVersion:      template.APIVersion,
									ResourceVersion: template.ResourceVersion,
								},
							},
						},
					},
					Status: v1.AddonStatus{},
				}
				v1.InheritLabels(addon, &template)
				err = r.Create(ctx, addon)
				if err != nil {
					return reconcile.Result{}, fmt.Errorf("create addon %s failed %+v", name, err)
				}
				continue
			}
			klog.Errorf("get addon template %s failed %+v", name, err)
			continue
		}
		// Addon already exists: re-point it at the current AddonTemplate when the
		// template name changed (a version bump renames the template, e.g.
		// infera-operator.0.1.0 -> infera-operator.0.1.1). guaranteeDefaultAddon
		// historically only created Addons and never updated an existing one, so a
		// bumped template left the Addon referencing a now-deleted template name;
		// the AddonController's getHelm then failed to find it and never upgraded.
		// Patching the template ref bumps the Addon's resourceVersion, which the
		// AddonController watches, triggering a Helm upgrade to the new chart
		// version / default values. User-set spec values are left untouched.
		if hr := addon.Spec.AddonSource.HelmRepository; hr != nil && hr.Template != nil &&
			hr.Template.Name != template.Name {
			original := client.MergeFrom(addon.DeepCopy())
			hr.Template.Kind = template.Kind
			hr.Template.APIVersion = template.APIVersion
			hr.Template.Namespace = template.Namespace
			hr.Template.Name = template.Name
			hr.Template.UID = template.UID
			hr.Template.ResourceVersion = template.ResourceVersion
			if err = r.Patch(ctx, addon, original); err != nil {
				return reconcile.Result{}, fmt.Errorf("update addon %s template ref to %s failed %+v",
					name, template.Name, err)
			}
			klog.Infof("[addon] re-pointed addon %s template ref -> %s", name, template.Name)
		}
	}
	return reconcile.Result{}, nil
}

// releaseHolders narrows clusterReleases.
type releaseHolders struct {
	// exceptAddon and exceptSuite are left out: the Addon being deleted and the suite it belongs to.
	exceptAddon, exceptSuite string
	// strict fails on a suite whose selector is invalid; otherwise such a suite is logged and left out.
	strict bool
}

// clusterReleases returns the helm releases on a cluster that its Addons drive or that the AddonSuites selecting it
// install, by release, with who holds each. A suite counts before it has created its Addon, so that a release handed
// over to it is not taken back in between. Like the suite controller, it counts no suite on a cluster being deleted
// or released, and no suite being deleted, which uninstalls rather than installs.
func clusterReleases(ctx context.Context, c client.Client, cluster *v1.Cluster, opts releaseHolders) (map[string]string, error) {
	addons := &v1.AddonList{}
	if err := c.List(ctx, addons); err != nil {
		return nil, fmt.Errorf("list addons failed %+v", err)
	}
	held := map[string]string{}
	for i := range addons.Items {
		addon := &addons.Items[i]
		if addon.Spec.Cluster == nil || addon.Spec.Cluster.Name != cluster.Name || addon.Name == opts.exceptAddon {
			continue
		}
		if release := commonutils.AddonRelease(addon); release != "" {
			held[release] = "Addon " + addon.Name
		}
	}
	if clusterGoing(cluster) {
		return held, nil
	}
	suites := &v1.AddonSuiteList{}
	if err := c.List(ctx, suites); err != nil {
		return nil, fmt.Errorf("list addon suites failed %+v", err)
	}
	for i := range suites.Items {
		suite := &suites.Items[i]
		if suite.Name == opts.exceptSuite || !suite.DeletionTimestamp.IsZero() {
			continue
		}
		selected, err := suite.Spec.Clusters.Selects(cluster.Name, cluster.Labels)
		if err != nil {
			err = fmt.Errorf("AddonSuite %s: clusters.selector: %v", suite.Name, err)
			if opts.strict {
				return nil, err
			}
			klog.Warningf("%v; it is left out of the releases held on cluster %s", err, cluster.Name)
			continue
		}
		if !selected {
			continue
		}
		for j := range suite.Spec.Services {
			s := &suite.Spec.Services[j]
			release := v1.SuiteRelease(cluster.Name, suite.Spec.ServiceNamespace(s), s.Name)
			if _, ok := held[release]; !ok && suite.Spec.EnabledOn(s, cluster.Name) {
				held[release] = "AddonSuite " + suite.Name
			}
		}
	}
	return held, nil
}

// isDefaultAddonSkipped reports whether the template lists the cluster in its default skip annotation.
func isDefaultAddonSkipped(template *v1.AddonTemplate, clusterName string) bool {
	for _, name := range strings.Split(v1.GetAnnotation(template, v1.AddonDefaultSkipClustersAnnotation), ",") {
		if strings.TrimSpace(name) == clusterName {
			return true
		}
	}
	return false
}

// cleanupDeprecatedDefaultNginxAddon removes the legacy nginx addon that older
// SaFE releases auto-created for every cluster. The upstream chart defaults its
// Service to LoadBalancer, which is unsafe on bare-metal clusters because
// kube-proxy can bind a node's physical IP as a local service address.
func (r *ClusterReconciler) cleanupDeprecatedDefaultNginxAddon(ctx context.Context, cluster *v1.Cluster) error {
	addon := &v1.Addon{}
	name := fmt.Sprintf("%s-%s", cluster.Name, deprecatedDefaultNginxRelease)
	if err := r.Get(ctx, types.NamespacedName{Name: name}, addon); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !isLegacyAutoNginxAddon(cluster, addon) {
		return nil
	}
	if err := r.Delete(ctx, addon); err != nil {
		return client.IgnoreNotFound(err)
	}
	klog.Infof("[addon] deleted legacy default nginx addon %s for cluster %s", addon.Name, cluster.Name)
	return nil
}

func isLegacyAutoNginxAddon(cluster *v1.Cluster, addon *v1.Addon) bool {
	if !isOwnedByCluster(cluster, addon.OwnerReferences) {
		return false
	}
	helm := addon.Spec.AddonSource.HelmRepository
	if helm == nil || helm.ReleaseName != deprecatedDefaultNginxRelease || helm.Values != "" {
		return false
	}
	return helm.Template != nil && helm.Template.Name == deprecatedDefaultNginxTemplate
}

func isOwnedByCluster(cluster *v1.Cluster, refs []metav1.OwnerReference) bool {
	for _, ref := range refs {
		if ref.Kind == cluster.Kind && ref.Name == cluster.Name && ref.UID == cluster.UID {
			return true
		}
	}
	return false
}

// getComponentName extracts the component name from a full name by removing the part after the first dot.
func getComponentName(name string) string {
	if index := strings.Index(name, "."); index > 0 {
		return name[:index]
	}
	return name
}
