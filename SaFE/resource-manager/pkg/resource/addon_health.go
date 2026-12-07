/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"helm.sh/helm/v3/pkg/storage/driver"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/cli-runtime/pkg/resource"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	rmmetrics "github.com/AMD-AIG-AIMA/SAFE/resource-manager/pkg/metrics"
)

const (
	addonProbeInterval = 20 * time.Second
	// addonProbeDeadline bounds one Addon's probe; each health call inside it times out after healthCallTimeout.
	addonProbeDeadline = 15 * time.Second
	healthCallTimeout  = 5 * time.Second
	// addonProbeFailures failed probes in a row make an Addon unhealthy; one success makes it healthy again.
	addonProbeFailures = 3
	addonProbeWorkers  = 8
)

// healthResult is what one probe of a release found.
type healthResult struct {
	status  metav1.ConditionStatus
	reason  string
	message string
}

// addonChecker probes the services of a release on its data-plane cluster.
type addonChecker interface {
	checkRelease(ctx context.Context, cluster *v1.Cluster, namespace, release string) healthResult
}

// healthCaller GETs the health path of a Service on a port.
type healthCaller func(ctx context.Context, namespace, service, scheme, port, path string) error

// checkRelease probes the objects of the release manifest helm deployed, with the cluster's client factory, the
// credentials the Addon controller installs with.
func (p *dataPlaneProber) checkRelease(ctx context.Context, cluster *v1.Cluster, namespace, release string) healthResult {
	factory, resources, err := p.releaseObjects(cluster, namespace, release)
	if errors.Is(err, driver.ErrReleaseNotFound) {
		return healthResult{status: metav1.ConditionUnknown, reason: v1.AddonHealthyReasonReleaseNotFound,
			message: releaseNotFoundMessage(namespace, release)}
	}
	if err != nil {
		return unreachable(err)
	}
	call := func(ctx context.Context, namespace, service, scheme, port, path string) error {
		ctx, cancel := context.WithTimeout(ctx, healthCallTimeout)
		defer cancel()
		return p.callHealth(ctx, factory.ClientSet(), namespace, service, scheme, port, path)
	}
	return checkObjects(ctx, newReadyChecker(factory), resources, call)
}

// checkObjects probes a release in two levels: its Pods and workloads are ready, as a suite waits for them by
// default, and the health path of every Service that declares one answers.
func checkObjects(ctx context.Context, checker readyChecker, resources []*resource.Info, call healthCaller) healthResult {
	wanted := wantedKinds(nil)
	reason, err := firstNotReady(ctx, checker, resources, wanted)
	if err != nil {
		return unreachable(err)
	}
	if reason != "" {
		return healthResult{status: metav1.ConditionFalse, reason: v1.AddonHealthyReasonWorkloadsNotReady, message: reason}
	}
	found := 0
	for _, info := range resources {
		kind := resourceKind(info)
		if wanted[kind] {
			found++
			continue
		}
		if kind != "Service" {
			continue
		}
		svc, err := serviceOf(info)
		if err != nil {
			return checkFailed(err.Error())
		}
		path := v1.GetAnnotation(svc, v1.AddonHealthPathAnnotation)
		if path == "" {
			continue
		}
		found++
		port := healthPort(svc)
		if port == "" {
			return checkFailed(fmt.Sprintf("service %s declares a health path but has no port", info.Name))
		}
		scheme := v1.GetAnnotation(svc, v1.AddonHealthSchemeAnnotation)
		switch scheme {
		case "":
			scheme = "http"
		case "http", "https":
		default:
			return checkFailed(fmt.Sprintf("service %s: %s must be http or https, not %q", info.Name, v1.AddonHealthSchemeAnnotation, scheme))
		}
		if err = call(ctx, info.Namespace, info.Name, scheme, port, path); err != nil {
			if ctx.Err() != nil {
				// The probe as a whole ran out of time, which says nothing about this service.
				return unreachable(fmt.Errorf("the probe ran out of time at service %s: %w", info.Name, ctx.Err()))
			}
			where := path
			if scheme == "https" {
				where = "https " + path
			}
			return checkFailed(fmt.Sprintf("service %s, port %s, %s: %v", info.Name, port, where, err))
		}
	}
	if found == 0 {
		return healthResult{status: metav1.ConditionUnknown, reason: v1.AddonHealthyReasonNoWorkloads,
			message: "the release has no Pod, workload or Service with a health check"}
	}
	return healthResult{status: metav1.ConditionTrue, reason: v1.AddonHealthyReasonHealthy}
}

// serviceOf reads a Service of the release manifest, which helm builds as unstructured objects.
func serviceOf(info *resource.Info) (*corev1.Service, error) {
	if typed, ok := info.Object.(*corev1.Service); ok {
		return typed, nil
	}
	u, ok := info.Object.(runtime.Unstructured)
	if !ok {
		return nil, fmt.Errorf("service %s: unexpected object %T in the release manifest", info.Name, info.Object)
	}
	svc := &corev1.Service{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.UnstructuredContent(), svc); err != nil {
		return nil, fmt.Errorf("service %s: %w", info.Name, err)
	}
	return svc, nil
}

// healthPort is the port a Service's health path is called on: the one AddonHealthPortAnnotation names, or the
// Service's first port.
func healthPort(svc *corev1.Service) string {
	if port := v1.GetAnnotation(svc, v1.AddonHealthPortAnnotation); port != "" {
		return port
	}
	if len(svc.Spec.Ports) == 0 {
		return ""
	}
	if svc.Spec.Ports[0].Name != "" {
		return svc.Spec.Ports[0].Name
	}
	return strconv.Itoa(int(svc.Spec.Ports[0].Port))
}

func unreachable(err error) healthResult {
	return healthResult{status: metav1.ConditionUnknown, reason: v1.AddonHealthyReasonClusterUnreachable, message: err.Error()}
}

func checkFailed(message string) healthResult {
	return healthResult{status: metav1.ConditionFalse, reason: v1.AddonHealthyReasonHealthCheckFailed, message: message}
}

// addonHealthProber probes every running Addon every addonProbeInterval and keeps its Healthy condition, the
// safe_addon_healthy metric and an event on every change of status or reason. The Addon controller's reconcile writes
// the other parts of the status; the condition is patched with an optimistic lock, and a conflict waits for the next
// round.
type addonHealthProber struct {
	client.Client
	checker  addonChecker
	recorder record.EventRecorder
	interval time.Duration
	workers  int

	mu       sync.Mutex
	failures map[types.UID]int
	reported map[string]string
}

func newAddonHealthProber(cli client.Client, recorder record.EventRecorder) *addonHealthProber {
	return &addonHealthProber{
		Client:   cli,
		checker:  newDataPlaneProber(),
		recorder: recorder,
		interval: addonProbeInterval,
		workers:  addonProbeWorkers,
		failures: map[types.UID]int{},
		reported: map[string]string{},
	}
}

// NeedLeaderElection makes the prober run only on the elected leader.
func (p *addonHealthProber) NeedLeaderElection() bool { return true }

// Start probes every addonProbeInterval until ctx ends.
func (p *addonHealthProber) Start(ctx context.Context) error {
	for {
		p.probeAll(ctx)
		timer := time.NewTimer(p.interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}

// probeAll probes the running Addons, at most p.workers at a time, and forgets the ones that are gone.
func (p *addonHealthProber) probeAll(ctx context.Context) {
	addons := &v1.AddonList{}
	if err := p.List(ctx, addons); err != nil {
		klog.Errorf("[addon-health] list addons: %v", err)
		return
	}
	live := map[types.UID]bool{}
	sem := make(chan struct{}, p.workers)
	var wg sync.WaitGroup
	for i := range addons.Items {
		addon := &addons.Items[i]
		if !probeable(addon) {
			p.forgetHealth(ctx, addon)
			continue
		}
		live[addon.UID] = true
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			p.probeAddon(ctx, addon)
		}()
	}
	wg.Wait()
	p.forgetExcept(addons, live)
}

// probeable reports whether helm has deployed the Addon's current spec, so what a probe finds is about that spec.
// While an upgrade runs the phase can stay running with the previous release, so the deployed template and values
// must be the spec's too.
func probeable(addon *v1.Addon) bool {
	h, hs := addon.Spec.AddonSource.HelmRepository, addon.Status.AddonSourceStatus.HelmRepositoryStatus
	return helmAddonOnCluster(addon) && addon.Status.Phase == v1.AddonRunning && hs != nil &&
		(h.Template == nil || hs.Template != nil && hs.Template.Name == h.Template.Name) && h.Values == hs.Values
}

// helmAddonOnCluster reports whether the Addon installs a helm release on a named cluster, the Addons the prober
// keeps the Healthy condition of.
func helmAddonOnCluster(addon *v1.Addon) bool {
	return addon.DeletionTimestamp.IsZero() && addon.Spec.Cluster != nil && addon.Spec.Cluster.Name != "" &&
		addon.Spec.AddonSource.HelmRepository != nil
}

// forgetHealth sets the Healthy condition of an Addon whose current spec helm has not deployed to Unknown, so a True
// or False from before is not taken as current. It makes no event: an upgrade passes through this on every change.
func (p *addonHealthProber) forgetHealth(ctx context.Context, addon *v1.Addon) {
	if !helmAddonOnCluster(addon) {
		return
	}
	c := meta.FindStatusCondition(addon.Status.Conditions, v1.AddonConditionHealthy)
	if c == nil || c.Status == metav1.ConditionUnknown {
		return
	}
	patch := client.MergeFromWithOptions(addon.DeepCopy(), client.MergeFromWithOptimisticLock{})
	addon.SetHealthy(metav1.ConditionUnknown, v1.AddonHealthyReasonNotDeployed,
		fmt.Sprintf("helm has not deployed the current spec (phase %q)", addon.Status.Phase))
	if err := p.Status().Patch(ctx, addon, patch); err != nil {
		klog.V(1).Infof("[addon-health] addon %s: reset Healthy, retried next round: %v", addon.Name, err)
	}
}

func (p *addonHealthProber) probeAddon(ctx context.Context, addon *v1.Addon) {
	var res healthResult
	cluster, err := getAdminCluster(ctx, p.Client, addon.Spec.Cluster.Name)
	if err == nil && cluster == nil {
		err = fmt.Errorf("not found")
	}
	if err != nil {
		res = unreachable(fmt.Errorf("read Cluster %s: %w", addon.Spec.Cluster.Name, err))
	} else {
		probeCtx, cancel := context.WithTimeout(ctx, addonProbeDeadline)
		res = p.checker.checkRelease(probeCtx, cluster, GetReleaseNamespace(addon), addon.Spec.AddonSource.HelmRepository.ReleaseName)
		cancel()
	}
	if settled, ok := p.settle(addon.UID, res); ok {
		p.write(ctx, addon, settled)
	}
}

// settle turns probe results into a condition: a success or "nothing to probe" counts at once, a failure only after
// addonProbeFailures in a row.
func (p *addonHealthProber) settle(uid types.UID, res healthResult) (healthResult, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if res.status == metav1.ConditionTrue || res.reason == v1.AddonHealthyReasonNoWorkloads {
		delete(p.failures, uid)
		return res, true
	}
	p.failures[uid]++
	return res, p.failures[uid] >= addonProbeFailures
}

// write sets the Addon's Healthy condition, its metric and, when status or reason changed, an event.
func (p *addonHealthProber) write(ctx context.Context, addon *v1.Addon, res healthResult) {
	p.report(addon, res.status)
	var prev *metav1.Condition
	if c := meta.FindStatusCondition(addon.Status.Conditions, v1.AddonConditionHealthy); c != nil {
		// SetHealthy changes the condition in place, so keep what it was.
		before := *c
		prev = &before
	}
	if prev != nil && prev.Status == res.status && prev.Reason == res.reason && prev.Message == res.message &&
		prev.ObservedGeneration == addon.Generation {
		return
	}
	patch := client.MergeFromWithOptions(addon.DeepCopy(), client.MergeFromWithOptimisticLock{})
	addon.SetHealthy(res.status, res.reason, res.message)
	if err := p.Status().Patch(ctx, addon, patch); err != nil {
		klog.V(1).Infof("[addon-health] addon %s: write Healthy, retried next round: %v", addon.Name, err)
		return
	}
	if prev != nil && prev.Status == res.status && prev.Reason == res.reason {
		return
	}
	eventType, message := corev1.EventTypeWarning, res.message
	if res.status == metav1.ConditionTrue {
		eventType, message = corev1.EventTypeNormal, "the services of the release are ready"
	}
	if p.recorder != nil {
		p.recorder.Event(addon, eventType, res.reason, message)
	}
}

// report sets safe_addon_healthy: 1 healthy, 0 unhealthy, -1 unknown.
func (p *addonHealthProber) report(addon *v1.Addon, status metav1.ConditionStatus) {
	value := -1.0
	switch status {
	case metav1.ConditionTrue:
		value = 1
	case metav1.ConditionFalse:
		value = 0
	}
	cluster := addon.Spec.Cluster.Name
	p.mu.Lock()
	p.reported[addon.Name] = cluster
	p.mu.Unlock()
	rmmetrics.AddonHealthy.WithLabelValues(addon.Name, cluster).Set(value)
}

// forgetExcept drops the failure counts and metrics of Addons that are no longer probed.
func (p *addonHealthProber) forgetExcept(addons *v1.AddonList, live map[types.UID]bool) {
	names := map[string]bool{}
	for i := range addons.Items {
		if live[addons.Items[i].UID] {
			names[addons.Items[i].Name] = true
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for uid := range p.failures {
		if !live[uid] {
			delete(p.failures, uid)
		}
	}
	for name, cluster := range p.reported {
		if !names[name] {
			rmmetrics.AddonHealthy.DeleteLabelValues(name, cluster)
			delete(p.reported, name)
		}
	}
}

var _ addonChecker = (*dataPlaneProber)(nil)
