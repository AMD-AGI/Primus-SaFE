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
	"strings"
	"sync"

	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/kube"
	"helm.sh/helm/v3/pkg/storage/driver"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/cli-runtime/pkg/resource"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

// releaseInstanceLabel selects the volume claims of a helm release. Store charts of a suite must set it, which
// helm's chart template does by default.
const releaseInstanceLabel = "app.kubernetes.io/instance"

// defaultSuiteWait is what a service waits for when its spec does not say.
var defaultSuiteWait = []v1.SuiteWaitTarget{v1.SuiteWaitPods, v1.SuiteWaitWorkloads}

// waitKinds are the kinds each target covers. A resource of the release of any other kind, a Service or a
// ConfigMap say, is not waited for.
var waitKinds = map[v1.SuiteWaitTarget][]string{
	v1.SuiteWaitPods: {"Pod"},
	v1.SuiteWaitWorkloads: {
		"Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "ReplicationController", "Job",
	},
	v1.SuiteWaitCRDs: {"CustomResourceDefinition"},
}

// suiteProber checks on a data-plane cluster whether the objects of a release are ready, and deletes a
// release's data when the suite asks for it.
type suiteProber interface {
	// probe returns whether every target is ready and, when it is not, which object is not.
	probe(ctx context.Context, cluster *v1.Cluster, namespace, release string, targets []v1.SuiteWaitTarget) (bool, string, error)
	// deleteVolumeClaims deletes the persistent volume claims of a release. Store charts must label their claims
	// with releaseInstanceLabel. A claim still mounted by a Pod goes only after the Pod.
	deleteVolumeClaims(ctx context.Context, cluster *v1.Cluster, namespace, release string) error
}

// dataPlaneProber reads data-plane clusters through the client factory resource-manager keeps for each of them
// (built by ClusterReconciler, with the cluster's endpoint, fallback endpoints and refresh). Readiness is helm's
// own: the objects of the release manifest, checked by kube.ReadyChecker, so that a chart with labels of its own
// and objects outside the release namespace are covered like helm's --wait covers them.
type dataPlaneProber struct {
	clients *commonutils.ObjectManager

	mu      sync.Mutex
	getters map[string]*RESTClientGetter

	// callHealth GETs a Service's health path through the data-plane apiserver's service proxy.
	callHealth func(ctx context.Context, kube kubernetes.Interface, namespace, service, scheme, port, path string) error
}

func newDataPlaneProber() *dataPlaneProber {
	return &dataPlaneProber{clients: commonutils.NewObjectManagerSingleton(), getters: map[string]*RESTClientGetter{},
		callHealth: proxyGetHealth}
}

func proxyGetHealth(ctx context.Context, kube kubernetes.Interface, namespace, service, scheme, port, path string) error {
	_, err := kube.CoreV1().Services(namespace).ProxyGet(scheme, service, port, path, nil).DoRaw(ctx)
	return err
}

func (p *dataPlaneProber) clientsFor(cluster *v1.Cluster) (*commonclient.ClientFactory, error) {
	return commonutils.GetK8sClientFactory(p.clients, cluster.Name)
}

// helmConfig returns the helm action configuration of a release's namespace on a cluster. The discovery and REST
// mapper caches of a cluster's getter are worth keeping, so one getter is kept per cluster.
func (p *dataPlaneProber) helmConfig(factory *commonclient.ClientFactory, namespace string) (*action.Configuration, error) {
	cfg := factory.RestConfig()
	if cfg == nil {
		return nil, fmt.Errorf("no REST config for cluster %s", factory.Name())
	}
	p.mu.Lock()
	getter, ok := p.getters[factory.Name()]
	if !ok || getter.cfg != cfg {
		getter = NewRESTClientGetter(cfg)
		p.getters[factory.Name()] = getter
	}
	p.mu.Unlock()

	actionConfig := new(action.Configuration)
	if err := actionConfig.Init(getter.WithNamespace(namespace), namespace, helmDriver, klog.V(4).Infof); err != nil {
		return nil, fmt.Errorf("helm configuration for cluster %s: %w", factory.Name(), err)
	}
	return actionConfig, nil
}

func (p *dataPlaneProber) probe(ctx context.Context, cluster *v1.Cluster, namespace, release string,
	targets []v1.SuiteWaitTarget) (bool, string, error) {
	factory, resources, err := p.releaseObjects(cluster, namespace, release)
	if errors.Is(err, driver.ErrReleaseNotFound) {
		return false, releaseNotFoundMessage(namespace, release), nil
	}
	if err != nil {
		return false, "", err
	}
	reason, err := firstNotReady(ctx, newReadyChecker(factory), resources, wantedKinds(targets))
	return reason == "" && err == nil, reason, err
}

// releaseObjects returns the cluster's client factory and the objects of the release manifest helm deployed there.
// The error wraps driver.ErrReleaseNotFound when helm has no such release.
func (p *dataPlaneProber) releaseObjects(cluster *v1.Cluster, namespace, release string) (*commonclient.ClientFactory, kube.ResourceList, error) {
	factory, err := p.clientsFor(cluster)
	if err != nil {
		return nil, nil, err
	}
	actionConfig, err := p.helmConfig(factory, namespace)
	if err != nil {
		return nil, nil, err
	}
	rel, err := action.NewGet(actionConfig).Run(release)
	if err != nil {
		return nil, nil, err
	}
	resources, err := actionConfig.KubeClient.Build(strings.NewReader(rel.Manifest), false)
	if err != nil {
		return nil, nil, fmt.Errorf("read the objects of release %s: %w", release, err)
	}
	return factory, resources, nil
}

func releaseNotFoundMessage(namespace, release string) string {
	return fmt.Sprintf("helm has no release %s in namespace %s", release, namespace)
}

func newReadyChecker(factory *commonclient.ClientFactory) readyChecker {
	checker := kube.NewReadyChecker(factory.ClientSet(), klog.V(4).Infof, kube.CheckJobs(true), kube.PausedAsReady(true))
	return &checker
}

// waitsByDefault reports whether the targets cover the default kinds, the ones the Addon health probe checks.
func waitsByDefault(targets []v1.SuiteWaitTarget) bool {
	return maps.Equal(wantedKinds(targets), wantedKinds(nil))
}

// wantedKinds is the set of kinds the given targets cover.
func wantedKinds(targets []v1.SuiteWaitTarget) map[string]bool {
	if len(targets) == 0 {
		targets = defaultSuiteWait
	}
	wanted := map[string]bool{}
	for _, target := range targets {
		for _, kind := range waitKinds[target] {
			wanted[kind] = true
		}
	}
	return wanted
}

// readyChecker is the part of helm's kube.ReadyChecker the probe uses.
type readyChecker interface {
	IsReady(ctx context.Context, info *resource.Info) (bool, error)
}

// firstNotReady names the first object of the release, of a wanted kind, that is not ready, or "". helm's checker
// answers some states of an object with an error, which are reasons here rather than a cluster that cannot be read:
// a Job past its backoff limit, and an object that is gone. A Job that is gone counts as done, since it is most often
// one that finished and was removed by ttlSecondsAfterFinished; helm's --wait never sees that, as it checks once.
func firstNotReady(ctx context.Context, checker readyChecker, resources []*resource.Info, wanted map[string]bool) (string, error) {
	for _, info := range resources {
		kind := resourceKind(info)
		if !wanted[kind] {
			continue
		}
		object := strings.ToLower(kind) + " " + info.Name
		ready, err := checker.IsReady(ctx, info)
		switch {
		case apierrors.IsNotFound(err) && kind == "Job":
			continue
		case apierrors.IsNotFound(err):
			return object + " is missing", nil
		case err != nil && kind == "Job":
			return fmt.Sprintf("%s failed: %v", object, err), nil
		case err != nil:
			return "", err
		case !ready:
			return object + " is not ready", nil
		}
	}
	return "", nil
}

// resourceKind is the kind of an object of the release manifest.
func resourceKind(info *resource.Info) string {
	if info.Mapping != nil {
		return info.Mapping.GroupVersionKind.Kind
	}
	if info.Object != nil {
		return info.Object.GetObjectKind().GroupVersionKind().Kind
	}
	return ""
}

func (p *dataPlaneProber) deleteVolumeClaims(ctx context.Context, cluster *v1.Cluster, namespace, release string) error {
	factory, err := p.clientsFor(cluster)
	if err != nil {
		return err
	}
	return factory.ClientSet().CoreV1().PersistentVolumeClaims(namespace).DeleteCollection(ctx, metav1.DeleteOptions{},
		metav1.ListOptions{LabelSelector: releaseInstanceLabel + "=" + release})
}
