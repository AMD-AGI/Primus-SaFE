/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

type serviceAction int

const (
	actionNone serviceAction = iota
	actionCreate
	actionUpdate
)

// serviceStep is one service of one cluster in one reconcile.
type serviceStep struct {
	svc      *v1.SuiteService
	enabled  bool
	template string
	values   string
	addon    *v1.Addon
	prev     *v1.SuiteServiceStatus
	status   v1.SuiteServiceStatus
	action   serviceAction
	// waitSince is when the current wait began; nil until the service waits. Only a wait still running in the
	// previous status carries over, so a timeout always counts from the start of this install, upgrade or wait.
	waitSince *metav1.Time
	// ready means deployed at the desired spec and ready; dependents may start.
	ready bool
	// busy means an install or upgrade is running and holds one of the cluster's slots.
	busy bool
}

// reconcileCluster moves one cluster one step: it evaluates every service, then creates or updates the Addons of
// services whose dependencies are ready, as long as slots are free, and uninstalls services that are off.
// blockedBy names a cluster earlier in the rollout order that is not settled, and holds this cluster's upgrades
// until it is; new installs go ahead anyway.
func (r *AddonSuiteController) reconcileCluster(ctx context.Context, suite *v1.AddonSuite, order []string, cluster *v1.Cluster,
	addons map[string]*v1.Addon, prev *v1.SuiteClusterStatus, blockedBy string, retry bool) (v1.SuiteClusterStatus, error) {
	if !cluster.IsReady() {
		out := v1.SuiteClusterStatus{Name: cluster.Name, Phase: v1.SuiteClusterPending, Message: "the cluster is not ready"}
		if prev != nil {
			out.Services = make([]v1.SuiteServiceStatus, len(prev.Services))
			for i, s := range prev.Services {
				// The time the cluster was away does not count against a wait.
				if s.Phase == v1.SuiteServiceInstalling {
					s.StartedAt = nil
				}
				out.Services[i] = s
			}
		}
		return out, nil
	}
	if addons == nil {
		addons = map[string]*v1.Addon{}
	}
	prevByName := map[string]*v1.SuiteServiceStatus{}
	if prev != nil {
		for i := range prev.Services {
			prevByName[prev.Services[i].Name] = &prev.Services[i]
		}
	}
	now := r.now()
	spec := &suite.Spec
	steps := make(map[string]*serviceStep, len(order))
	var held map[string]string

	for _, name := range order {
		svc := spec.Service(name)
		s := &serviceStep{svc: svc, enabled: spec.EnabledOn(svc, cluster.Name), addon: addons[name], prev: prevByName[name]}
		s.status = v1.SuiteServiceStatus{Name: name, Addon: v1.SuiteAddonName(cluster.Name, suite.Name, name),
			Version: deployedVersion(s.addon, suite.Name, name)}
		if s.status.Version == "" && s.prev != nil {
			// While helm is not reporting a deployed release (failed, pending), the last version seen deployed stands.
			s.status.Version = s.prev.Version
		}
		if s.prev != nil {
			s.status.StartedAt, s.status.FinishedAt = s.prev.StartedAt, s.prev.FinishedAt
			switch {
			case retry && s.prev.Phase == v1.SuiteServiceFailed:
				// A retry by hand waits for the service again from now.
				s.status.StartedAt, s.status.FinishedAt = nil, nil
			case s.prev.Phase == v1.SuiteServiceInstalling || s.prev.Phase == v1.SuiteServiceFailed && timedOut(s.prev):
				// A wait still running, or one that timed out, keeps its start; the other failures have none.
				s.waitSince = s.prev.StartedAt
			}
		}
		steps[name] = s
		if !s.enabled {
			continue
		}
		s.template = v1.SuiteAddonTemplateName(suite.Name, name, svc.Chart.Version)
		values, err := renderSuiteValues(spec, svc, cluster.Name)
		if err != nil {
			s.fail(v1.SuiteServiceInvalidValues, err.Error(), now)
			continue
		}
		s.values = values
		switch {
		case s.addon == nil:
			if held == nil {
				var err error
				if held, err = r.foreignReleases(ctx, suite.Name, cluster.Name); err != nil {
					return v1.SuiteClusterStatus{}, err
				}
			}
			if by := held[v1.SuiteRelease(cluster.Name, spec.ServiceNamespace(svc), name)]; by != "" {
				s.fail(v1.SuiteServiceReleaseConflict, fmt.Sprintf("helm release %s/%s is driven by Addon %s; the suite does not install over it",
					spec.ServiceNamespace(svc), name, by), now)
				continue
			}
			s.action = actionCreate
		case !s.addon.DeletionTimestamp.IsZero():
			s.wait("waiting for the previous Addon to be removed", suiteDefaultWaitTimeout, now)
		case addonNamespace(s.addon) != "" && addonNamespace(s.addon) != spec.ServiceNamespace(svc):
			// An update keeps the Addon's release namespace, so the release would stay where it is while the probe
			// and the release checks looked for it in the new one.
			s.fail(v1.SuiteServiceNamespaceMoved, fmt.Sprintf(
				"Addon %s runs helm release %s in namespace %s, not %s; set the namespace back, or remove the service and add it again once the Addon is gone",
				s.addon.Name, name, addonNamespace(s.addon), spec.ServiceNamespace(svc)), now)
		case addonSpecDiffers(s.addon, s.template, s.values, svc.Chart.PlainHTTP):
			s.action = actionUpdate
		default:
			r.evaluate(ctx, spec, cluster, s, now)
		}
	}

	busy := 0
	for _, s := range steps {
		if s.busy {
			busy++
		}
	}
	slots := spec.MaxParallel() - busy
	for _, name := range order {
		s := steps[name]
		if !s.enabled {
			continue
		}
		switch {
		case s.action != actionNone:
			if dep := firstUnready(s.svc, steps); dep != "" {
				s.status.Phase, s.status.Message = v1.SuiteServiceBlocked, "waiting for "+dep
				continue
			}
			if s.action == actionUpdate && blockedBy != "" {
				s.status.Phase = v1.SuiteServicePending
				s.status.Message = "the upgrade waits for cluster " + blockedBy
				continue
			}
			if slots <= 0 {
				s.status.Phase = v1.SuiteServicePending
				s.status.Message = fmt.Sprintf("waiting for a free slot (%d services at a time)", spec.MaxParallel())
				continue
			}
			if err := r.apply(ctx, suite, cluster, s); err != nil {
				if !apierrors.IsAlreadyExists(err) {
					return v1.SuiteClusterStatus{}, err
				}
				s.fail(v1.SuiteServiceNameConflict, fmt.Sprintf("Addon %s already exists and does not belong to this suite", s.status.Addon), now)
				continue
			}
			slots--
			s.status.Phase, s.status.StartedAt, s.status.FinishedAt = v1.SuiteServiceInstalling, &metav1.Time{Time: now}, nil
			s.status.Message = map[serviceAction]string{actionCreate: "installing", actionUpdate: "upgrading"}[s.action]
		}
	}

	off := map[string]*v1.Addon{}
	for name, addon := range addons {
		if s := steps[name]; s == nil || !s.enabled {
			off[name] = addon
		}
	}
	if err := r.uninstall(ctx, suite, cluster.Name, off); err != nil {
		return v1.SuiteClusterStatus{}, err
	}
	uninstalling := len(off)

	out := v1.SuiteClusterStatus{Name: cluster.Name}
	allReady, unhealthy, upgrading := true, false, false
	for _, name := range order {
		s := steps[name]
		if !s.enabled {
			s.status = v1.SuiteServiceStatus{Name: name, Phase: v1.SuiteServiceDisabled}
			if addons[name] != nil {
				s.status.Phase, s.status.Addon = v1.SuiteServiceUninstalling, addons[name].Name
			}
			out.Services = append(out.Services, s.status)
			continue
		}
		out.Services = append(out.Services, s.status)
		if s.status.Phase == v1.SuiteServiceFailed && out.Phase != v1.SuiteClusterFailed {
			out.Phase, out.Message = v1.SuiteClusterFailed, name+": "+s.status.Message
		}
		if s.status.Phase != v1.SuiteServiceReady {
			allReady = false
			if out.Message == "" {
				out.Message = name + ": " + s.status.Message
			}
		}
		if s.status.Healthy != nil && !*s.status.Healthy {
			unhealthy = true
			if out.Message == "" {
				out.Message = name + ": " + s.status.Message
			}
		}
		if s.action == actionUpdate {
			upgrading = true
		}
	}
	switch {
	case out.Phase == v1.SuiteClusterFailed:
	case allReady && uninstalling > 0:
		out.Phase, out.Message = v1.SuiteClusterUninstalling, fmt.Sprintf("%d services left to uninstall", uninstalling)
	case allReady && unhealthy:
		out.Phase = v1.SuiteClusterDegraded
	case allReady:
		out.Phase, out.Message = v1.SuiteClusterReady, ""
	case upgrading:
		out.Phase = v1.SuiteClusterUpgrading
	default:
		out.Phase = v1.SuiteClusterInstalling
	}
	return out, nil
}

// evaluate decides where an installed service at its desired spec stands: failed, still coming up, or ready.
// It is ready once helm has deployed the desired template and values and the service is healthy: by the
// Addon's Healthy condition when the health probe reports one and the service waits for the default targets,
// which are what the probe checks; otherwise by the objects of the release its targets cover, on the data plane.
// A service that was ready and turns unhealthy stays ready, with healthy false.
func (r *AddonSuiteController) evaluate(ctx context.Context, spec *v1.AddonSuiteSpec, cluster *v1.Cluster, s *serviceStep, now time.Time) {
	timeout := suiteDefaultWaitTimeout
	var targets []v1.SuiteWaitTarget
	if s.svc.Wait != nil {
		targets = s.svc.Wait.For
		if s.svc.Wait.Timeout != nil {
			timeout = s.svc.Wait.Timeout.Duration
		}
	}
	wasReady := s.prev != nil && s.prev.Phase == v1.SuiteServiceReady
	switch s.addon.Status.Phase {
	case v1.AddonError, v1.AddonFailed:
		// The Addon controller keeps running helm again with its own backoff; the service follows the Addon, and once
		// helm succeeds its wait starts from then.
		s.fail(v1.SuiteServiceHelmFailed, helmFailureMessage(s.addon), now)
		return
	}
	if !addonDeployed(s.addon, s.template, s.values) {
		// An Addon whose recorded release is of another template or values is being upgraded, even when the suite's
		// status does not say so: the status written after the upgrade was applied can have been lost.
		hs := s.addon.Status.AddonSourceStatus.HelmRepositoryStatus
		changing := hs != nil && hs.Template != nil && (hs.Template.Name != s.template || hs.Values != s.values)
		if wasReady && !changing {
			// A ready service whose Addon briefly left running (its status was reset, say) is degraded, not a new
			// install with a timeout.
			s.markReady(false, "waiting for helm to report the release again", true, now)
			return
		}
		s.wait("waiting for helm to deploy the release", timeout, now)
		return
	}
	if healthy, known := s.addon.IsHealthy(); known && waitsByDefault(targets) {
		if healthy {
			s.markReady(true, "", wasReady, now)
			return
		}
		reason := "the Addon reports Healthy=False"
		if c := meta.FindStatusCondition(s.addon.Status.Conditions, v1.AddonConditionHealthy); c != nil && c.Message != "" {
			reason += ": " + c.Message
		}
		if wasReady {
			s.markReady(false, reason, true, now)
			return
		}
		s.wait(reason, timeout, now)
		return
	}
	ok, reason, err := r.prober.probe(ctx, cluster, spec.ServiceNamespace(s.svc), s.svc.Name, targets)
	if err != nil {
		reason = "cannot read the cluster: " + err.Error()
	}
	switch {
	case ok:
		s.status.Healthy = nil
		s.markReadyKeepingHealth(wasReady, now)
	case wasReady:
		s.markReady(false, reason, true, now)
	default:
		s.wait(reason, timeout, now)
	}
}

func (s *serviceStep) markReady(healthy bool, message string, wasReady bool, now time.Time) {
	s.status.Healthy = &healthy
	s.status.Message = message
	s.markReadyKeepingHealth(wasReady, now)
}

func (s *serviceStep) markReadyKeepingHealth(wasReady bool, now time.Time) {
	s.status.Phase, s.ready = v1.SuiteServiceReady, true
	if !wasReady || s.status.FinishedAt == nil {
		s.status.FinishedAt = &metav1.Time{Time: now}
	}
}

// wait keeps the service installing until its timeout, counted from the start of this wait, then fails it.
func (s *serviceStep) wait(reason string, timeout time.Duration, now time.Time) {
	if s.waitSince == nil {
		s.waitSince = &metav1.Time{Time: now}
		s.status.StartedAt, s.status.FinishedAt = s.waitSince, nil
	}
	if now.Sub(s.waitSince.Time) > timeout {
		s.fail(v1.SuiteServiceTimeout, fmt.Sprintf("not ready after %s: %s", timeout, reason), now)
		return
	}
	s.status.Phase, s.status.Message, s.busy = v1.SuiteServiceInstalling, reason, true
}

// deployedVersion is the chart version helm deployed for the service, read from the name of the AddonTemplate the
// Addon was deployed from, or "" when the status does not say: the Addon controller records the spec's template
// whatever state the release is in, so the template counts only while helm reports the release deployed.
func deployedVersion(addon *v1.Addon, suite, service string) string {
	if addon == nil {
		return ""
	}
	hs := addon.Status.AddonSourceStatus.HelmRepositoryStatus
	if hs == nil || hs.Status != v1.AddonDeployed || hs.Template == nil {
		return ""
	}
	prefix := v1.SuiteAddonTemplateName(suite, service, "")
	if !strings.HasPrefix(hs.Template.Name, prefix) {
		return ""
	}
	return strings.TrimPrefix(hs.Template.Name, prefix)
}

// helmFailureMessage says that helm failed the service's release, with helm's error when the Addon controller
// recorded one.
func helmFailureMessage(addon *v1.Addon) string {
	cause := fmt.Sprintf("the cause is in the resource-manager log of Addon %s", addon.Name)
	if hs := addon.Status.AddonSourceStatus.HelmRepositoryStatus; hs != nil && hs.Description != "" {
		// helm's own description of a failed release quotes the same errors.
		cause = helmErrorSummary(hs.Description)
	}
	return fmt.Sprintf("helm reports the release as %s; the Addon controller retries it: %s", addon.Status.Phase, cause)
}

// timedOut reports whether a failed service failed its wait. A failure without a reason was written before the
// controller recorded reasons.
func timedOut(status *v1.SuiteServiceStatus) bool {
	return status.Reason == v1.SuiteServiceTimeout || status.Reason == ""
}

// fail marks the service failed. FinishedAt keeps the time of the first failure. Only a timeout keeps the start of
// its wait: a service failed for another reason waits afresh once the cause is gone.
func (s *serviceStep) fail(reason v1.SuiteServiceReason, message string, now time.Time) {
	s.status.Phase, s.status.Reason, s.status.Message = v1.SuiteServiceFailed, reason, message
	if reason != v1.SuiteServiceTimeout {
		s.status.StartedAt, s.waitSince = nil, nil
	}
	if s.prev == nil || s.prev.Phase != v1.SuiteServiceFailed || s.status.FinishedAt == nil {
		s.status.FinishedAt = &metav1.Time{Time: now}
	}
}

func firstUnready(svc *v1.SuiteService, steps map[string]*serviceStep) string {
	for _, d := range svc.DependsOn {
		if dep := steps[d]; dep == nil || !dep.ready {
			return d
		}
	}
	return ""
}

// addonNamespace is the namespace the Addon's helm release runs in, empty when the Addon names none.
func addonNamespace(addon *v1.Addon) string {
	if h := addon.Spec.AddonSource.HelmRepository; h != nil {
		return h.Namespace
	}
	return ""
}

func addonSpecDiffers(addon *v1.Addon, template, values string, plainHTTP bool) bool {
	h := addon.Spec.AddonSource.HelmRepository
	return h == nil || h.Template == nil || h.Template.Name != template || h.Values != values || h.PlainHTTP != plainHTTP
}

// addonDeployed reports whether helm has deployed the Addon from the given template and values.
func addonDeployed(addon *v1.Addon, template, values string) bool {
	hs := addon.Status.AddonSourceStatus.HelmRepositoryStatus
	return addon.Status.Phase == v1.AddonRunning && hs != nil && hs.Template != nil &&
		hs.Template.Name == template && hs.Values == values
}

// apply creates the service's Addon, or points the existing one at the desired template and values.
func (r *AddonSuiteController) apply(ctx context.Context, suite *v1.AddonSuite, cluster *v1.Cluster, s *serviceStep) error {
	if s.action == actionUpdate {
		patch := client.MergeFrom(s.addon.DeepCopy())
		h := s.addon.Spec.AddonSource.HelmRepository
		if h == nil {
			h = &v1.HelmRepository{ReleaseName: s.svc.Name, Namespace: suite.Spec.ServiceNamespace(s.svc)}
			s.addon.Spec.AddonSource.HelmRepository = h
		}
		h.Template = &corev1.ObjectReference{Kind: v1.AddOnTemplateKind, APIVersion: v1.SchemeGroupVersion.String(), Name: s.template}
		h.Values, h.PlainHTTP = s.values, s.svc.Chart.PlainHTTP
		return r.Patch(ctx, s.addon, patch)
	}
	addon := &v1.Addon{
		ObjectMeta: metav1.ObjectMeta{Name: s.status.Addon, Labels: suiteLabels(suite.Name, s.svc.Name)},
		Spec: v1.AddonSpec{
			Cluster: &corev1.ObjectReference{Kind: v1.ClusterKind, APIVersion: v1.SchemeGroupVersion.String(), Name: cluster.Name, UID: cluster.UID},
			AddonSource: v1.AddonSource{HelmRepository: &v1.HelmRepository{
				ReleaseName: s.svc.Name,
				Namespace:   suite.Spec.ServiceNamespace(s.svc),
				Values:      s.values,
				PlainHTTP:   s.svc.Chart.PlainHTTP,
				Template:    &corev1.ObjectReference{Kind: v1.AddOnTemplateKind, APIVersion: v1.SchemeGroupVersion.String(), Name: s.template},
			}},
		},
	}
	if err := controllerutil.SetControllerReference(suite, addon, r.scheme); err != nil {
		return err
	}
	return r.Create(ctx, addon)
}

// foreignReleases returns the helm releases on a cluster that Addons outside the suite drive, by release, with the
// Addon's name. The webhook refuses such overlaps when a suite is written; this covers clusters that a selector
// matches later and Addons created since.
func (r *AddonSuiteController) foreignReleases(ctx context.Context, suite, cluster string) (map[string]string, error) {
	list := &v1.AddonList{}
	if err := r.List(ctx, list); err != nil {
		return nil, err
	}
	held := map[string]string{}
	for i := range list.Items {
		addon := &list.Items[i]
		if addon.Spec.Cluster == nil || addon.Spec.Cluster.Name != cluster || v1.GetLabel(addon, v1.AddonSuiteLabel) == suite {
			continue
		}
		if release := commonutils.AddonRelease(addon); release != "" {
			held[release] = addon.Name
		}
	}
	return held, nil
}
