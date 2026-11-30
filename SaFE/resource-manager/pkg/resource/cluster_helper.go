/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	_ "embed"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"html/template"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apitypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
	"k8s.io/utils/pointer"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	"github.com/AMD-AIG-AIMA/SAFE/resource-manager/pkg/utils"
)

const (
	DefaultKubeSprayImage        = "quay.io/kubespray/kubespray:v2.24.0"
	KubeletStatusUpdateFrequency = "60s"
)

var errUpgradeWorkerNotReady = stderrors.New("upgrade worker is not ready")

// ClusterBaseReconciler provides base functionality for cluster reconciliation operations.
type ClusterBaseReconciler struct {
	client.Client
	clientSet kubernetes.Interface
}

func newClusterBaseReconciler(mgr manager.Manager) (*ClusterBaseReconciler, error) {
	clientSet, err := k8sclient.NewClientSetWithRestConfig(mgr.GetConfig())
	if err != nil {
		return nil, err
	}
	return &ClusterBaseReconciler{
		Client:    mgr.GetClient(),
		clientSet: clientSet,
	}, nil
}

// getUsername retrieves the SSH username for a node, checking cluster, node, and default secrets.
func (r *ClusterBaseReconciler) getUsername(ctx context.Context, node *v1.Node, cluster *v1.Cluster) (string, error) {
	if cluster.Spec.ControlPlane.SSHSecret != nil {
		secret := new(corev1.Secret)
		err := r.Get(ctx, apitypes.NamespacedName{
			Namespace: cluster.Spec.ControlPlane.SSHSecret.Namespace,
			Name:      cluster.Spec.ControlPlane.SSHSecret.Name,
		}, secret)
		if err != nil {
			return "", err
		}
		if data, ok := secret.Data[utils.Username]; ok {
			return string(data), nil
		}
	}
	if node.Spec.SSHSecret != nil {
		secret := new(corev1.Secret)
		err := r.Get(ctx, apitypes.NamespacedName{Name: node.Spec.SSHSecret.Name, Namespace: node.Spec.SSHSecret.Namespace}, secret)
		if err != nil {
			return "", err
		}
		if data, ok := secret.Data[utils.Username]; ok {
			return string(data), nil
		} else {
			return "root", nil
		}
	}
	secret := new(corev1.Secret)
	err := r.Get(ctx, apitypes.NamespacedName{
		Namespace: common.PrimusSafeNamespace,
		Name:      cluster.Name,
	}, secret)
	if err != nil {
		return "", err
	}
	username := "root"
	if data, ok := secret.Data[utils.Username]; ok {
		username = string(data)
	}
	return username, nil
}

// getNode fetches node directly from the API.
func (r *ClusterBaseReconciler) getNode(ctx context.Context, nodeId string) (*v1.Node, error) {
	node := new(v1.Node)
	err := r.Get(ctx, apitypes.NamespacedName{
		Name: nodeId,
	}, node)
	if err != nil {
		return nil, err
	}
	return node, nil
}

// generateHosts creates host template content for cluster nodes, including controllers and optional worker.
func (r *ClusterBaseReconciler) generateHosts(ctx context.Context, cluster *v1.Cluster, worker *v1.Node) (*HostTemplateContent, error) {
	controllers := make([]*v1.Node, 0, len(cluster.Spec.ControlPlane.Nodes))
	for _, v := range cluster.Spec.ControlPlane.Nodes {
		node, err := r.getNode(ctx, v)
		if err != nil {
			return nil, err
		}
		if !node.IsMachineReady() {
			klog.Infof("machine node %s not ready status is %s", node.Name, node.Status.MachineStatus.Phase)
			continue
		}
		controllers = append(controllers, node)
	}

	if len(controllers) != len(cluster.Spec.ControlPlane.Nodes) {
		return nil, fmt.Errorf("The control plane node is not ready, please check the node status")
	}

	hostsContent := &HostTemplateContent{
		NodeAndIP:     make([]string, 0, len(controllers)+1),
		MasterName:    make([]string, 0, len(controllers)),
		NodeName:      make([]string, 0, 1),
		EtcdNodeName:  make([]string, 0, len(controllers)),
		Hosts:         make([]string, 0, len(controllers)+1),
		PodHostsAlias: map[string]string{},
		Labels:        map[string]string{},
		ClusterName:   cluster.Name,
		Controllers:   controllers,
		ClusterID:     "1.0.0.1",
	}
	for _, machine := range controllers {
		hostname := machine.Status.MachineStatus.HostName
		publicIP := machine.Spec.PublicIP
		if publicIP == "" {
			publicIP = machine.Spec.PrivateIP
		}
		username, err := r.getUsername(ctx, machine, cluster)
		if err != nil {
			return nil, err
		}
		nodeAndIp := fmt.Sprintf("%s ansible_host=%s ip=%s ansible_ssh_user=%s main_access_ip=%s", hostname, publicIP, machine.Spec.PrivateIP, username, machine.Spec.PrivateIP)
		hostsContent.MasterName = append(hostsContent.MasterName, hostname)
		hostsContent.EtcdNodeName = append(hostsContent.EtcdNodeName, hostname)
		hostsContent.NodeAndIP = append(hostsContent.NodeAndIP, nodeAndIp)
		if hostname != publicIP {
			hostsContent.Hosts = append(hostsContent.Hosts, fmt.Sprintf("%s %s", publicIP, hostname))
			hostsContent.PodHostsAlias[hostname] = publicIP
		}
		if l, ok := getNodeLabelsString(machine); ok {
			hostsContent.Labels[machine.Name] = l
		}
	}
	if worker != nil {
		node, err := r.getNode(ctx, worker.Name)
		if err != nil {
			return nil, err
		}
		if err = r.appendWorkerHost(ctx, cluster, hostsContent, node); err != nil {
			return nil, err
		}
	}
	if len(hostsContent.NodeName) == 0 {
		hostsContent.NodeName = append(hostsContent.NodeName, hostsContent.MasterName...)
	}
	return hostsContent, nil
}

// generateUpgradeHosts builds an inventory containing every managed node in the cluster.
func (r *ClusterBaseReconciler) generateUpgradeHosts(ctx context.Context, cluster *v1.Cluster,
	requireReady bool) (*HostTemplateContent, error) {
	hostsContent, err := r.generateHosts(ctx, cluster, nil)
	if err != nil {
		return nil, err
	}
	hostsContent.NodeName = nil

	nodeList := new(v1.NodeList)
	if err = r.List(ctx, nodeList); err != nil {
		return nil, err
	}
	for i := range nodeList.Items {
		node := &nodeList.Items[i]
		// An external node reports managed once it belongs to a cluster, because it never
		// joins through kubespray in the first place. Upgrading the cluster must skip it:
		// there is no host for ansible to reach.
		if node.GetSpecCluster() != cluster.Name || v1.IsControlPlane(node) ||
			!node.IsManaged() || node.IsExternal() {
			continue
		}
		if requireReady && !node.IsMachineReady() {
			return nil, fmt.Errorf("%w: %s", errUpgradeWorkerNotReady, node.Name)
		}
		if err = r.appendWorkerHost(ctx, cluster, hostsContent, node); err != nil {
			return nil, err
		}
	}
	if len(hostsContent.NodeName) == 0 {
		hostsContent.NodeName = append(hostsContent.NodeName, hostsContent.MasterName...)
	}
	return hostsContent, nil
}

// appendWorkerHost adds one worker node to a KubeSpray inventory.
func (r *ClusterBaseReconciler) appendWorkerHost(ctx context.Context, cluster *v1.Cluster,
	hostsContent *HostTemplateContent, node *v1.Node) error {
	// Last guard on the inventory. An external node has no address to reach and no SSH
	// user, so ansible would fail the whole run rather than skip the entry.
	if node.IsExternal() {
		return fmt.Errorf("external node %s cannot be added to a kubespray inventory", node.Name)
	}
	hostname := node.Status.MachineStatus.HostName
	publicIP := node.Spec.PublicIP
	if publicIP == "" {
		publicIP = node.Spec.PrivateIP
	}
	username, err := r.getUsername(ctx, node, cluster)
	if err != nil {
		return err
	}
	nodeAndIP := fmt.Sprintf("%s ansible_host=%s ip=%s ansible_ssh_user=%s",
		hostname, publicIP, node.Spec.PrivateIP, username)
	hostsContent.NodeName = append(hostsContent.NodeName, hostname)
	hostsContent.NodeAndIP = append(hostsContent.NodeAndIP, nodeAndIP)
	if hostname != publicIP {
		hostsContent.Hosts = append(hostsContent.Hosts, fmt.Sprintf("%s %s", publicIP, hostname))
		hostsContent.PodHostsAlias[hostname] = publicIP
	}
	if labels, ok := getNodeLabelsString(node); ok {
		hostsContent.Labels[node.Name] = labels
	}
	return nil
}

// guaranteeHostsConfigMapCreated ensures a ConfigMap with host information is created or updated.
func (r *ClusterBaseReconciler) guaranteeHostsConfigMapCreated(ctx context.Context, name string, owner metav1.OwnerReference, hostsContent *HostTemplateContent) (*corev1.ConfigMap, error) {
	kubesprayHostData := &strings.Builder{}
	tmpl := template.Must(template.New("").Parse(kubesprayHostsTemplate))
	if err := tmpl.Execute(kubesprayHostData, hostsContent); err != nil {
		return nil, err
	}

	hostData := &strings.Builder{}

	cm := new(corev1.ConfigMap)
	err := r.Get(ctx, apitypes.NamespacedName{
		Namespace: common.PrimusSafeNamespace,
		Name:      name,
	}, cm)
	if err != nil {
		if !errors.IsNotFound(err) {
			return nil, err
		}
		cm = &corev1.ConfigMap{
			TypeMeta: metav1.TypeMeta{
				Kind:       common.ConfigmapKind,
				APIVersion: common.DefaultVersion,
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: common.PrimusSafeNamespace,
				OwnerReferences: []metav1.OwnerReference{
					owner,
				},
			},
			Data: map[string]string{
				HostsYaml: strings.TrimSpace(kubesprayHostData.String()),
				Hosts:     strings.TrimSpace(hostData.String()),
			},
		}
		if err := r.Client.Create(ctx, cm); err != nil {
			return nil, err
		}
	} else {
		originalCM := client.MergeFrom(cm.DeepCopy())
		cm.Data[HostsYaml] = strings.TrimSpace(kubesprayHostData.String())
		cm.Data[Hosts] = strings.TrimSpace(hostData.String())
		cm.OwnerReferences = []metav1.OwnerReference{owner}
		err = r.Patch(ctx, cm, originalCM)
		if err != nil {
			return nil, err
		}
	}
	klog.Info("hostsContent.Hosts length", len(hostsContent.Hosts))
	return cm, nil
}

// getCluster retrieves a cluster by id from the API.
func getAdminCluster(ctx context.Context, cli client.Client, clusterId string) (*v1.Cluster, error) {
	if clusterId == "" {
		return nil, nil
	}
	cluster := new(v1.Cluster)
	err := cli.Get(ctx, apitypes.NamespacedName{Name: clusterId}, cluster)
	if err != nil {
		return nil, err
	}
	return cluster, nil
}

//go:embed kubespray_hosts.template
var kubesprayHostsTemplate string

const (
	ProvisionedKubeConfigPath = "/etc/kubernetes/admin.conf"
	ClusterKubeSprayHosts     = "cluster-kube-spray-hosts"
	ClusterSecret             = "cluster-secret"
	Hosts                     = "hosts"
	HostsYaml                 = "hosts.yaml"
	HarborCA                  = "HarborCa"
)

var DefaultKubeletConfigArgs = map[string]string{
	"node-status-update-frequency": KubeletStatusUpdateFrequency,
}

// HostTemplateContent holds the data structure for host template generation.
type HostTemplateContent struct {
	NodeAndIP     []string
	MasterName    []string
	NodeName      []string
	EtcdNodeName  []string
	Hosts         []string
	PodHostsAlias map[string]string
	Labels        map[string]string
	ClusterName   string
	ClusterID     string
	Controllers   []*v1.Node
}

// generateWorkerPod creates a worker pod for cluster operations (create/reset).
func generateWorkerPod(action v1.ClusterManageAction, cluster *v1.Cluster, username, cmd, image, config string, hostsContent *HostTemplateContent) *corev1.Pod {
	name := cluster.Name + "-" + string(action)
	hostsAlias := make([]corev1.HostAlias, 0, len(hostsContent.PodHostsAlias))
	for hostname, ip := range hostsContent.PodHostsAlias {
		hostsAlias = append(hostsAlias, corev1.HostAlias{
			IP: ip,
			Hostnames: []string{
				hostname,
			},
		})
	}
	mode := pointer.Int32(0400)

	if len(cluster.Spec.ControlPlane.KubeApiServerArgs) > 0 {
		replace := "kube_kubeadm_apiserver_extra_args:"
		for k, v := range cluster.Spec.ControlPlane.KubeApiServerArgs {
			replace = fmt.Sprintf("%s \n  %s: %s", replace, k, v)
		}
		cmd = fmt.Sprintf("sed -i \"/^kube_kubeadm_apiserver_extra_args: /d\" roles/kubernetes/control-plane/defaults/main/main.yml && echo %s >> roles/kubernetes/control-plane/defaults/main/main.yml && %s", shellQuote(replace), cmd)
	}

	kubeletArgs := "kubelet_config_extra_args:"
	for k, v := range DefaultKubeletConfigArgs {
		if _, ok := cluster.Spec.ControlPlane.KubeletConfigArgs[k]; ok {
			continue
		}
		kubeletArgs = fmt.Sprintf("%s \n  %s: %s", kubeletArgs, k, v)
	}

	for k, v := range cluster.Spec.ControlPlane.KubeletConfigArgs {
		kubeletArgs = fmt.Sprintf("%s \n  %s: %s", kubeletArgs, k, v)
	}
	cmd = fmt.Sprintf("sed -i \"/^kubelet_config_extra_args: /d\" roles/kubernetes/node/defaults/main.yml && echo %s >> roles/kubernetes/node/defaults/main.yml && %s", shellQuote(kubeletArgs), cmd)
	cmd = fmt.Sprintf("%s && %s", kubesprayPatchConntrackModprobeWhen(), cmd)

	sshSecretName := cluster.Name
	if cluster.Spec.ControlPlane.SSHSecret != nil {
		sshSecretName = cluster.Spec.ControlPlane.SSHSecret.Name
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: common.PrimusSafeNamespace,
			Labels: map[string]string{
				v1.ClusterManageClusterLabel: cluster.Name,
				v1.ClusterManageActionLabel:  string(action),
			},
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
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name:       string(action),
					Command:    []string{"/bin/bash", "-c"},
					Args:       []string{cmd},
					Image:      image,
					WorkingDir: "/kubespray",
					VolumeMounts: []corev1.VolumeMount{
						{
							Name:      ClusterKubeSprayHosts,
							ReadOnly:  true,
							MountPath: "kubespray/hosts",
						},
						{
							Name:      ClusterSecret,
							ReadOnly:  true,
							MountPath: "kubespray/.ssh",
						},
					},
				},
			},
			Volumes: []corev1.Volume{
				{
					Name: ClusterKubeSprayHosts,
					VolumeSource: corev1.VolumeSource{
						ConfigMap: &corev1.ConfigMapVolumeSource{
							LocalObjectReference: corev1.LocalObjectReference{
								Name: config,
							},
							Items: []corev1.KeyToPath{
								{
									Key:  HostsYaml,
									Path: HostsYaml,
								},
								{
									Key:  Hosts,
									Path: Hosts,
								},
							},
						},
					},
				},
				{
					Name: ClusterSecret,
					VolumeSource: corev1.VolumeSource{
						Secret: &corev1.SecretVolumeSource{
							SecretName:  sshSecretName,
							DefaultMode: mode,
							Items: []corev1.KeyToPath{
								{
									Key:  utils.Authorize,
									Path: utils.Authorize,
								},
							},
						},
					},
				},
			},
			HostAliases:   hostsAlias,
			RestartPolicy: corev1.RestartPolicyNever,
		},
		Status: corev1.PodStatus{},
	}
	if cluster.Spec.ControlPlane.ImageSecret != nil {
		pod.Spec.ImagePullSecrets = []corev1.LocalObjectReference{
			{
				Name: cluster.Spec.ControlPlane.ImageSecret.Name,
			},
		}
	}
	return pod
}

// kubesprayPatchConntrackModprobeWhen fixes the conntrack modprobe loop when-clause before ansible-playbook.
// The v2.24 .rc check breaks when register has no rc; the .get('rc',1) workaround still loops after success.
// Upstream uses "not defined or is failed" so the loop stops after nf_conntrack loads on kernel 6.x.
func kubesprayPatchConntrackModprobeWhen() string {
	conntrackWhenFix := "modprobe_conntrack_module is not defined or modprobe_conntrack_module is failed"
	return `cd /kubespray && ` +
		`sed -i 's#(modprobe_conntrack_module|default({'"'"'rc'"'"': 1})).rc != 0#` + conntrackWhenFix + `#g' roles/kubernetes/node/tasks/main.yml && ` +
		`sed -i 's#(modprobe_conntrack_module | default({})).get('"'"'rc'"'"', 1) | int != 0#` + conntrackWhenFix + `#g' roles/kubernetes/node/tasks/main.yml`
}

// generateScaleWorkerPod creates a worker pod for scaling operations.
func generateScaleWorkerPod(action v1.ClusterManageAction, cluster *v1.Cluster, node *v1.Node, useName, cmd, image, config string, hostsContent *HostTemplateContent) *corev1.Pod {
	pod := generateWorkerPod(action, cluster, useName, cmd, image, config, hostsContent)
	name := fmt.Sprintf("%s-%s-%s", cluster.Name, node.Name, action)
	if len(name) > 58 {
		name = name[:58]
	}
	pod.Name = name
	pod.Labels[v1.ClusterManageNodeLabel] = node.Name
	pod.OwnerReferences = append(pod.OwnerReferences, metav1.OwnerReference{
		APIVersion: node.APIVersion,
		Kind:       node.Kind,
		Name:       node.Name,
		UID:        node.UID,
	})
	return pod
}

// getKubeSprayCreateCMD generates the command for creating a cluster with KubeSpray.
func getKubeSprayCreateCMD(user, env string) string {
	return fmt.Sprintf("ansible-playbook -i hosts/hosts.yaml --private-key .ssh/%s cluster.yml --become-user=root %s -b -vvv", utils.Authorize, env)
}

// getKubeSprayHostsCMD generates the command for setting up hosts file.
func getKubeSprayHostsCMD(user string) string {
	cmd := fmt.Sprintf("ansible all -i hosts/hosts.yaml --private-key .ssh/%s -m copy -a \"src=inventory/hosts dest=/etc/hosts mode=u+x\" --become-user=root -b -vvv", utils.Authorize)
	if user == "" || user == "root" {
		return cmd
	}
	return fmt.Sprintf("groupadd -r kubespray && useradd -r -g kubespray %s && mkdir -p /home/%s && chmod -R 777 /home/%s && su %s -c '%s'",
		user, user, user, user, cmd)
}

// shellQuote returns s as one single-quoted shell word, with embedded single quotes escaped.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// appendKubeSprayVar appends one -e key=value option to a KubeSpray command, quoting the whole
// assignment so that the value reaches ansible as a literal word.
func appendKubeSprayVar(cmd, key, value string) string {
	return fmt.Sprintf("%s -e %s", cmd, shellQuote(key+"="+value))
}

// getKubeSprayEnv generates environment variables for KubeSpray operations.
func getKubeSprayEnv(cluster *v1.Cluster) string {
	cmd := ""
	if cluster.Spec.ControlPlane.KubeVersion != nil {
		cmd = appendKubeSprayVar(cmd, "kube_version", *cluster.Spec.ControlPlane.KubeVersion)
	}
	if cluster.Spec.ControlPlane.KubePodsSubnet != nil {
		cmd = appendKubeSprayVar(cmd, "kube_pods_subnet", *cluster.Spec.ControlPlane.KubePodsSubnet)
	}
	if cluster.Spec.ControlPlane.KubeServiceAddress != nil {
		cmd = appendKubeSprayVar(cmd, "kube_service_addresses", *cluster.Spec.ControlPlane.KubeServiceAddress)
	}
	if cluster.Spec.ControlPlane.KubeProxyMode != nil {
		cmd = appendKubeSprayVar(cmd, "kube_proxy_mode", *cluster.Spec.ControlPlane.KubeProxyMode)
		if *cluster.Spec.ControlPlane.KubeProxyMode == "ipvs" {
			// nf_conntrack_ipv4 was removed on kernel 6.x; nf_conntrack is sufficient.
			cmd = fmt.Sprintf(`%s -e '{"conntrack_modules":["nf_conntrack"]}'`, cmd)
		}
	}
	if cluster.Spec.ControlPlane.KubeNetworkPlugin != nil {
		cmd = appendKubeSprayVar(cmd, "kube_network_plugin", *cluster.Spec.ControlPlane.KubeNetworkPlugin)
	}
	if cluster.Spec.ControlPlane.NodeLocalDNSIP != nil {
		cmd = appendKubeSprayVar(cmd, "nodelocaldns_ip", *cluster.Spec.ControlPlane.NodeLocalDNSIP)
	}
	if cluster.Spec.ControlPlane.KubeletLogFilesMaxSize != nil {
		cmd = appendKubeSprayVar(cmd, "kubelet_logfiles_max_size", cluster.Spec.ControlPlane.KubeletLogFilesMaxSize.String())
	}
	if cluster.Spec.ControlPlane.KubeletMaxPods != nil {
		cmd = fmt.Sprintf("%s -e kubelet_max_pods=%d", cmd, *cluster.Spec.ControlPlane.KubeletMaxPods)
	}

	if cluster.Spec.ControlPlane.KubeNetworkNodePrefix != nil {
		cmd = fmt.Sprintf("%s -e kube_network_node_prefix=%d", cmd, *cluster.Spec.ControlPlane.KubeNetworkNodePrefix)
	}
	cmd = fmt.Sprintf("%s -e auto_renew_certificates=true -e nginx_image_repo=public.ecr.aws/docker/library/nginx", cmd)
	cmd = fmt.Sprintf("%s -e kube_controller_node_monitor_grace_period=5m -e kube_apiserver_pod_eviction_not_ready_timeout_seconds=60 -e kube_apiserver_pod_eviction_unreachable_timeout_seconds=60", cmd)
	return cmd
}

// getKubeSprayResetCMD generates the command for resetting a cluster with KubeSpray.
func getKubeSprayResetCMD(user, env string) string {
	return fmt.Sprintf("ansible-playbook -i hosts/hosts.yaml --private-key .ssh/%s reset.yml -e reset_confirmation=yes %s --become-user=root -b -vvv", utils.Authorize, env)
}

// getKubeSprayUpgradeCMD generates the command for upgrading a cluster with KubeSpray.
func getKubeSprayUpgradeCMD(user, env string) string {
	drainSelector := fmt.Sprintf("%s!=%s", v1.ClusterManageActionLabel, v1.ClusterUpgradeAction)
	return fmt.Sprintf(
		`ansible-playbook -i hosts/hosts.yaml --private-key .ssh/%s upgrade-cluster.yml --become-user=root %s -e '{"drain_pod_selector":"%s"}' -b -vvv`,
		utils.Authorize, env, drainSelector)
}

func controlPlaneString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func appliedKubeVersion(cluster *v1.Cluster) string {
	return v1.GetAnnotation(cluster, v1.ClusterAppliedKubeVersionAnnotation)
}

func appliedKubeSprayImage(cluster *v1.Cluster) string {
	return v1.GetAnnotation(cluster, v1.ClusterAppliedKubeSprayImageAnnotation)
}

func desiredKubeletMaxPods(cluster *v1.Cluster) string {
	if cluster == nil || cluster.Spec.ControlPlane.KubeletMaxPods == nil {
		return ""
	}
	return strconv.FormatUint(uint64(*cluster.Spec.ControlPlane.KubeletMaxPods), 10)
}

func appliedKubeletMaxPods(cluster *v1.Cluster) string {
	return v1.GetAnnotation(cluster, v1.ClusterAppliedKubeletMaxPodsAnnotation)
}

func hasAppliedKubeSprayRecord(cluster *v1.Cluster) bool {
	if cluster == nil {
		return false
	}
	ann := cluster.GetAnnotations()
	if ann == nil {
		return false
	}
	_, hasVer := ann[v1.ClusterAppliedKubeVersionAnnotation]
	_, hasImg := ann[v1.ClusterAppliedKubeSprayImageAnnotation]
	return hasVer && hasImg
}

// needsClusterUpgrade reports whether desired cluster configuration differs from last apply.
func needsClusterUpgrade(cluster *v1.Cluster) bool {
	if cluster == nil || !hasAppliedKubeSprayRecord(cluster) {
		return false
	}
	return appliedKubeVersion(cluster) != controlPlaneString(cluster.Spec.ControlPlane.KubeVersion) ||
		appliedKubeSprayImage(cluster) != controlPlaneString(cluster.Spec.ControlPlane.KubeSprayImage) ||
		appliedKubeletMaxPods(cluster) != desiredKubeletMaxPods(cluster)
}

// isAllowedKubeVersionUpgrade validates strict versions and permits one minor step.
func isAllowedKubeVersionUpgrade(from, to string) bool {
	return v1.IsAllowedKubeVersionUpgrade(from, to)
}

// isSupportedKubeSprayPair checks the product-supported image and version mapping.
func isSupportedKubeSprayPair(image, version string) bool {
	expected, ok := v1.KubeVersionForKubeSprayImage(image)
	return ok && expected == version
}

// getKubesprayImage returns the KubeSpray image to use, with fallback to default.
func getKubesprayImage(cluster *v1.Cluster) string {
	if cluster.Spec.ControlPlane.KubeSprayImage != nil && *cluster.Spec.ControlPlane.KubeSprayImage != "" {
		return *cluster.Spec.ControlPlane.KubeSprayImage
	}
	return DefaultKubeSprayImage
}

// hasKubeSprayConfig reports whether the cluster records the KubeSpray image and a strictly parsed
// Kubernetes version that scale and upgrade operations run with.
func hasKubeSprayConfig(cluster *v1.Cluster) bool {
	if cluster == nil || controlPlaneString(cluster.Spec.ControlPlane.KubeSprayImage) == "" {
		return false
	}
	_, _, _, ok := v1.ParseKubeVersion(controlPlaneString(cluster.Spec.ControlPlane.KubeVersion))
	return ok
}

// lacksAdoptedKubeSpray reports an adopted cluster whose KubeSpray settings are unknown, so KubeSpray
// must not run on it: the default image and settings may not match the existing installation.
func lacksAdoptedKubeSpray(cluster *v1.Cluster) bool {
	return v1.IsAdoptedCluster(cluster) && !hasKubeSprayConfig(cluster)
}

// getNodeLabelsString converts a node's labels to a JSON string representation.
// It removes the cluster management label and adds the node flavor label if present.
// This function is used to serialize node labels for use in cluster configuration.
func getNodeLabelsString(node *v1.Node) (string, bool) {
	if node.Labels == nil {
		return "", false
	}
	labels := node.Labels
	v1.RemoveLabel(node, v1.ClusterManageNodeClusterLabel)
	if node.Spec.NodeFlavor != nil {
		labels[v1.NodeFlavorIdLabel] = node.Spec.NodeFlavor.Name
	}
	l, err := json.Marshal(labels)
	if err != nil {
		return "", false
	}
	return string(l), true
}

// createKubernetesClusterOwnerReference creates an owner reference for a cluster.
func createKubernetesClusterOwnerReference(cluster *v1.Cluster) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion:         cluster.APIVersion,
		Kind:               cluster.Kind,
		Name:               cluster.Name,
		UID:                cluster.UID,
		Controller:         pointer.Bool(true),
		BlockOwnerDeletion: pointer.Bool(true),
	}
}

// guaranteeControllerPlane determines if control plane operations should be guaranteed.
func guaranteeControllerPlane(cluster *v1.Cluster) bool {
	if !cluster.DeletionTimestamp.IsZero() {
		return true
	}
	switch phase := cluster.Status.ControlPlaneStatus.Phase; phase {
	case "", v1.PendingPhase, v1.CreatingPhase, v1.CreationFailed:
		return true
	}
	return false
}
