/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"crypto/sha256"
	"fmt"
	"sync"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
)

// releaseInstanceLabel selects the objects of a helm release. Service charts of a suite must set it, which
// helm's chart template does by default.
const releaseInstanceLabel = "app.kubernetes.io/instance"

// defaultSuiteWait is what a service waits for when its spec does not say.
var defaultSuiteWait = []v1.SuiteWaitTarget{v1.SuiteWaitPods, v1.SuiteWaitWorkloads}

var crdResource = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}

// suiteProber checks on a data-plane cluster whether the objects of a release are ready, and deletes a
// release's data when the suite asks for it.
type suiteProber interface {
	// probe returns whether every target is ready and, when it is not, which object is not.
	probe(ctx context.Context, cluster *v1.Cluster, namespace, release string, targets []v1.SuiteWaitTarget) (bool, string, error)
	// deleteVolumeClaims deletes the persistent volume claims of a release. Store charts must label their claims
	// with releaseInstanceLabel. A claim still mounted by a Pod goes only after the Pod.
	deleteVolumeClaims(ctx context.Context, cluster *v1.Cluster, namespace, release string) error
}

type dataPlaneClients struct {
	fingerprint [32]byte
	kube        kubernetes.Interface
	dynamic     dynamic.Interface
}

// dataPlaneProber reads data-plane clusters with the admin credentials stored on the Cluster.
type dataPlaneProber struct {
	sync.Mutex
	clients map[string]*dataPlaneClients
}

func newDataPlaneProber() *dataPlaneProber {
	return &dataPlaneProber{clients: map[string]*dataPlaneClients{}}
}

func (p *dataPlaneProber) clientsFor(cluster *v1.Cluster) (*dataPlaneClients, error) {
	cert := cluster.Status.ControlPlaneStatus
	fp := sha256.Sum256([]byte(cert.CertData + "\x00" + cert.KeyData + "\x00" + cert.CAData + "\x00" + v1.GetApiserverServerName(cluster)))
	p.Lock()
	defer p.Unlock()
	if c, ok := p.clients[cluster.Name]; ok && c.fingerprint == fp {
		return c, nil
	}
	kube, restCfg, err := commonclient.NewClientSet(fmt.Sprintf("https://%s", cluster.Name),
		cert.CertData, cert.KeyData, cert.CAData, true, commonclient.WithServerName(v1.GetApiserverServerName(cluster)))
	if err != nil {
		return nil, err
	}
	dyn, err := dynamic.NewForConfig(restCfg)
	if err != nil {
		return nil, err
	}
	c := &dataPlaneClients{fingerprint: fp, kube: kube, dynamic: dyn}
	p.clients[cluster.Name] = c
	return c, nil
}

func (p *dataPlaneProber) probe(ctx context.Context, cluster *v1.Cluster, namespace, release string, targets []v1.SuiteWaitTarget) (bool, string, error) {
	c, err := p.clientsFor(cluster)
	if err != nil {
		return false, "", err
	}
	if len(targets) == 0 {
		targets = defaultSuiteWait
	}
	opts := metav1.ListOptions{LabelSelector: releaseInstanceLabel + "=" + release}
	for _, target := range targets {
		var reason string
		var err error
		switch target {
		case v1.SuiteWaitPods:
			reason, err = podsNotReady(ctx, c.kube, namespace, opts)
		case v1.SuiteWaitWorkloads:
			reason, err = workloadsNotReady(ctx, c.kube, namespace, opts)
		case v1.SuiteWaitCRDs:
			reason, err = crdsNotEstablished(ctx, c.dynamic, opts)
		}
		if err != nil {
			return false, "", err
		}
		if reason != "" {
			return false, reason, nil
		}
	}
	return true, "", nil
}

func (p *dataPlaneProber) deleteVolumeClaims(ctx context.Context, cluster *v1.Cluster, namespace, release string) error {
	c, err := p.clientsFor(cluster)
	if err != nil {
		return err
	}
	return c.kube.CoreV1().PersistentVolumeClaims(namespace).DeleteCollection(ctx, metav1.DeleteOptions{},
		metav1.ListOptions{LabelSelector: releaseInstanceLabel + "=" + release})
}

func podsNotReady(ctx context.Context, kube kubernetes.Interface, namespace string, opts metav1.ListOptions) (string, error) {
	pods, err := kube.CoreV1().Pods(namespace).List(ctx, opts)
	if err != nil {
		return "", err
	}
	for i := range pods.Items {
		if reason := podNotReady(&pods.Items[i]); reason != "" {
			return reason, nil
		}
	}
	return "", nil
}

func podNotReady(pod *corev1.Pod) string {
	if !pod.DeletionTimestamp.IsZero() || pod.Status.Phase == corev1.PodSucceeded {
		return ""
	}
	if pod.Status.Phase == corev1.PodFailed {
		return fmt.Sprintf("pod %s failed", pod.Name)
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
			return ""
		}
	}
	return fmt.Sprintf("pod %s is not ready", pod.Name)
}

func workloadsNotReady(ctx context.Context, kube kubernetes.Interface, namespace string, opts metav1.ListOptions) (string, error) {
	deployments, err := kube.AppsV1().Deployments(namespace).List(ctx, opts)
	if err != nil {
		return "", err
	}
	for i := range deployments.Items {
		if reason := deploymentNotReady(&deployments.Items[i]); reason != "" {
			return reason, nil
		}
	}
	statefulSets, err := kube.AppsV1().StatefulSets(namespace).List(ctx, opts)
	if err != nil {
		return "", err
	}
	for i := range statefulSets.Items {
		if reason := statefulSetNotReady(&statefulSets.Items[i]); reason != "" {
			return reason, nil
		}
	}
	daemonSets, err := kube.AppsV1().DaemonSets(namespace).List(ctx, opts)
	if err != nil {
		return "", err
	}
	for i := range daemonSets.Items {
		if reason := daemonSetNotReady(&daemonSets.Items[i]); reason != "" {
			return reason, nil
		}
	}
	return "", nil
}

func replicasOf(r *int32) int32 {
	if r == nil {
		return 1
	}
	return *r
}

func deploymentNotReady(d *appsv1.Deployment) string {
	want := replicasOf(d.Spec.Replicas)
	if d.Status.ObservedGeneration < d.Generation || d.Status.UpdatedReplicas < want || d.Status.AvailableReplicas < want {
		return fmt.Sprintf("deployment %s has %d of %d replicas available", d.Name, d.Status.AvailableReplicas, want)
	}
	return ""
}

func statefulSetNotReady(s *appsv1.StatefulSet) string {
	want := replicasOf(s.Spec.Replicas)
	if s.Status.ObservedGeneration < s.Generation || s.Status.UpdatedReplicas < want || s.Status.ReadyReplicas < want {
		return fmt.Sprintf("statefulset %s has %d of %d replicas ready", s.Name, s.Status.ReadyReplicas, want)
	}
	return ""
}

func daemonSetNotReady(d *appsv1.DaemonSet) string {
	want := d.Status.DesiredNumberScheduled
	if d.Status.ObservedGeneration < d.Generation || d.Status.UpdatedNumberScheduled < want || d.Status.NumberAvailable < want {
		return fmt.Sprintf("daemonset %s has %d of %d pods available", d.Name, d.Status.NumberAvailable, want)
	}
	return ""
}

func crdsNotEstablished(ctx context.Context, dyn dynamic.Interface, opts metav1.ListOptions) (string, error) {
	crds, err := dyn.Resource(crdResource).List(ctx, opts)
	if err != nil {
		return "", err
	}
	for _, crd := range crds.Items {
		conditions, _, _ := unstructured.NestedSlice(crd.Object, "status", "conditions")
		established := false
		for _, c := range conditions {
			m, ok := c.(map[string]interface{})
			if ok && m["type"] == "Established" && m["status"] == "True" {
				established = true
			}
		}
		if !established {
			return fmt.Sprintf("crd %s is not established", crd.GetName()), nil
		}
	}
	return "", nil
}
