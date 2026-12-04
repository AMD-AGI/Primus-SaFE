/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"fmt"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

// releaseInstanceLabel selects the objects of a helm release. Service charts of a suite must set it, which
// helm's chart template does by default.
const releaseInstanceLabel = "app.kubernetes.io/instance"

const (
	// The read-only account that readiness checks and health probes use on each data-plane cluster.
	proberNamespace        = "primus-safe"
	proberAccount          = "primus-safe-addon-prober"
	proberTokenTTL         = time.Hour
	proberTokenRenewBefore = 10 * time.Minute
	proberRequestTimeout   = 5 * time.Second
)

// proberRules let the prober account read the objects of a release and GET services through the apiserver proxy.
var proberRules = []rbacv1.PolicyRule{
	{APIGroups: []string{""}, Resources: []string{"pods", "services"}, Verbs: []string{"get", "list"}},
	{APIGroups: []string{"apps"}, Resources: []string{"deployments", "statefulsets", "daemonsets"}, Verbs: []string{"get", "list"}},
	{APIGroups: []string{"apiextensions.k8s.io"}, Resources: []string{"customresourcedefinitions"}, Verbs: []string{"get", "list"}},
	{APIGroups: []string{""}, Resources: []string{"services/proxy"}, Verbs: []string{"get"}},
}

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

// dataPlaneProber reads data-plane clusters as a read-only account it sets up on each of them, through the client
// factory resource-manager keeps per cluster (built by ClusterReconciler, with the cluster's endpoint, fallback
// endpoints and refresh). Deleting a release's data uses the factory's own credentials.
type dataPlaneProber struct {
	clients *commonutils.ObjectManager

	mu      sync.Mutex
	readers map[string]*dataPlaneReader
	// newReader builds the clients of the read-only account from its REST configuration.
	newReader func(cfg *rest.Config) (kubernetes.Interface, dynamic.Interface, error)
	// callHealth GETs a Service's health path through the data-plane apiserver's service proxy.
	callHealth func(ctx context.Context, kube kubernetes.Interface, namespace, service, port, path string) error
	now        func() time.Time
}

// dataPlaneReader reads a data-plane cluster as its read-only prober account.
type dataPlaneReader struct {
	// factory is the cluster's factory the reader was built from; a new one means new credentials or endpoints.
	factory *commonclient.ClientFactory
	kube    kubernetes.Interface
	dynamic dynamic.Interface
	expires time.Time
}

func newDataPlaneProber() *dataPlaneProber {
	return &dataPlaneProber{
		clients: commonutils.NewObjectManagerSingleton(),
		readers: map[string]*dataPlaneReader{},
		newReader: func(cfg *rest.Config) (kubernetes.Interface, dynamic.Interface, error) {
			kube, err := kubernetes.NewForConfig(cfg)
			if err != nil {
				return nil, nil, err
			}
			dyn, err := dynamic.NewForConfig(cfg)
			return kube, dyn, err
		},
		callHealth: func(ctx context.Context, kube kubernetes.Interface, namespace, service, port, path string) error {
			_, err := kube.CoreV1().Services(namespace).ProxyGet("http", service, port, path, nil).DoRaw(ctx)
			return err
		},
		now: time.Now,
	}
}

func (p *dataPlaneProber) clientsFor(cluster *v1.Cluster) (*commonclient.ClientFactory, error) {
	return commonutils.GetK8sClientFactory(p.clients, cluster.Name)
}

// readerFor returns the clients of the cluster's read-only prober account, setting the account up and requesting a
// new token when there is none, its token expires within proberTokenRenewBefore, or the cluster's factory changed.
func (p *dataPlaneProber) readerFor(ctx context.Context, cluster *v1.Cluster) (*dataPlaneReader, error) {
	factory, err := p.clientsFor(cluster)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	r := p.readers[cluster.Name]
	p.mu.Unlock()
	if r != nil && r.factory == factory && p.now().Add(proberTokenRenewBefore).Before(r.expires) {
		return r, nil
	}
	admin := factory.ClientSet()
	if err = ensureProberAccess(ctx, admin); err != nil {
		return nil, fmt.Errorf("set up the read-only prober account: %w", err)
	}
	ttl := int64(proberTokenTTL.Seconds())
	token, err := admin.CoreV1().ServiceAccounts(proberNamespace).CreateToken(ctx, proberAccount,
		&authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{ExpirationSeconds: &ttl}}, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("request a token for the read-only prober account: %w", err)
	}
	cfg := &rest.Config{}
	if base := factory.RestConfig(); base != nil {
		cfg = rest.AnonymousClientConfig(base)
	}
	cfg.BearerToken = token.Status.Token
	cfg.Timeout = proberRequestTimeout
	kube, dyn, err := p.newReader(cfg)
	if err != nil {
		return nil, err
	}
	expires := token.Status.ExpirationTimestamp.Time
	if expires.IsZero() {
		expires = p.now().Add(proberTokenTTL)
	}
	r = &dataPlaneReader{factory: factory, kube: kube, dynamic: dyn, expires: expires}
	p.mu.Lock()
	p.readers[cluster.Name] = r
	p.mu.Unlock()
	return r, nil
}

// ensureProberAccess creates or repairs the read-only prober account on a data-plane cluster.
func ensureProberAccess(ctx context.Context, kube kubernetes.Interface) error {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: proberNamespace}}
	if _, err := kube.CoreV1().Namespaces().Create(ctx, ns, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: proberAccount, Namespace: proberNamespace}}
	if _, err := kube.CoreV1().ServiceAccounts(proberNamespace).Create(ctx, sa, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	roles := kube.RbacV1().ClusterRoles()
	role, err := roles.Get(ctx, proberAccount, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		role = &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: proberAccount}, Rules: proberRules}
		if _, err = roles.Create(ctx, role, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			return err
		}
	case err != nil:
		return err
	case !equality.Semantic.DeepEqual(role.Rules, proberRules):
		role.Rules = proberRules
		if _, err = roles.Update(ctx, role, metav1.UpdateOptions{}); err != nil {
			return err
		}
	}
	want := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: proberAccount},
		Subjects: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: proberAccount, Namespace: proberNamespace}},
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: proberAccount}}
	bindings := kube.RbacV1().ClusterRoleBindings()
	binding, err := bindings.Get(ctx, proberAccount, metav1.GetOptions{})
	switch {
	case err != nil && !apierrors.IsNotFound(err):
		return err
	case err == nil && equality.Semantic.DeepEqual(binding.Subjects, want.Subjects) && binding.RoleRef == want.RoleRef:
		return nil
	case err == nil:
		// roleRef cannot change in place, so a drifted binding is replaced.
		if err = bindings.Delete(ctx, proberAccount, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	if _, err = bindings.Create(ctx, want, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	return nil
}

func (p *dataPlaneProber) probe(ctx context.Context, cluster *v1.Cluster, namespace, release string, targets []v1.SuiteWaitTarget) (bool, string, error) {
	r, err := p.readerFor(ctx, cluster)
	if err != nil {
		return false, "", err
	}
	kube := r.kube
	if len(targets) == 0 {
		targets = defaultSuiteWait
	}
	opts := metav1.ListOptions{LabelSelector: releaseInstanceLabel + "=" + release}
	for _, target := range targets {
		var reason string
		var err error
		switch target {
		case v1.SuiteWaitPods:
			reason, err = podsNotReady(ctx, kube, namespace, opts)
		case v1.SuiteWaitWorkloads:
			reason, err = workloadsNotReady(ctx, kube, namespace, opts)
		case v1.SuiteWaitCRDs:
			reason, err = crdsNotEstablished(ctx, r.dynamic, opts)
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
	factory, err := p.clientsFor(cluster)
	if err != nil {
		return err
	}
	return factory.ClientSet().CoreV1().PersistentVolumeClaims(namespace).DeleteCollection(ctx, metav1.DeleteOptions{},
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

// podNotReady says why a Pod of a release is not ready, or "". A Job's Pods are its attempts and a failed Pod with a
// controller is replaced by it (an eviction, say), so neither counts: the Job or the workload is checked itself.
func podNotReady(pod *corev1.Pod) string {
	if !pod.DeletionTimestamp.IsZero() || pod.Status.Phase == corev1.PodSucceeded {
		return ""
	}
	if owner := metav1.GetControllerOf(pod); owner != nil && (owner.Kind == "Job" || pod.Status.Phase == corev1.PodFailed) {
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
