/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

const (
	suiteRequeueBusy        = 15 * time.Second
	suiteRequeueSettled     = time.Minute
	suiteDefaultWaitTimeout = 15 * time.Minute
	suiteTemplateCategory   = "dataplane"
)

// AddonSuiteController installs the services of an AddonSuite on its clusters through AddonTemplates and Addons.
// Progress lives in the suite's status, so every reconcile starts from what is there and a restart loses nothing.
type AddonSuiteController struct {
	client.Client
	// apiReader reads the suite straight from the API server. Every step is decided from the status the last
	// reconcile wrote, and the cache can lag behind that write: the Addon change an upgrade makes requeues the suite
	// at once, and from the cached status the service would still be ready at the old version, so the next cluster
	// would be upgraded before this one is done.
	apiReader client.Reader
	scheme    *runtime.Scheme
	prober    suiteProber
	now       func() time.Time
}

// SetupAddonSuiteController initializes and registers the AddonSuiteController with the controller manager.
func SetupAddonSuiteController(mgr manager.Manager) error {
	r := &AddonSuiteController{
		Client:    mgr.GetClient(),
		apiReader: mgr.GetAPIReader(),
		scheme:    mgr.GetScheme(),
		prober:    newDataPlaneProber(),
		now:       time.Now,
	}
	return ctrlruntime.NewControllerManagedBy(mgr).
		For(&v1.AddonSuite{}, builder.WithPredicates(predicate.Or(
			predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{}, predicate.LabelChangedPredicate{}))).
		Owns(&v1.Addon{}).
		Watches(&v1.Cluster{}, handler.EnqueueRequestsFromMapFunc(r.allSuites)).
		Complete(r)
}

// allSuites enqueues every suite, since a cluster change can add it to or remove it from a selector.
func (r *AddonSuiteController) allSuites(ctx context.Context, _ client.Object) []reconcile.Request {
	suites := &v1.AddonSuiteList{}
	if err := r.List(ctx, suites); err != nil {
		klog.Errorf("[addonsuite] list suites: %v", err)
		return nil
	}
	requests := make([]reconcile.Request, 0, len(suites.Items))
	for i := range suites.Items {
		requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Name: suites.Items[i].Name}})
	}
	return requests
}

// Reconcile moves an AddonSuite one step towards its spec on every selected cluster.
func (r *AddonSuiteController) Reconcile(ctx context.Context, req ctrlruntime.Request) (ctrlruntime.Result, error) {
	suite := &v1.AddonSuite{}
	if err := r.apiReader.Get(ctx, req.NamespacedName, suite); err != nil {
		return ctrlruntime.Result{}, client.IgnoreNotFound(err)
	}
	if !suite.DeletionTimestamp.IsZero() {
		return r.delete(ctx, suite)
	}
	if controllerutil.AddFinalizer(suite, v1.AddonSuiteFinalizer) {
		// The predicates drop a finalizer-only change, so ask for the next pass here.
		return ctrlruntime.Result{Requeue: true}, commonutils.PatchObjectFinalizer(ctx, r.Client, suite)
	}
	if suite.Spec.Paused {
		return ctrlruntime.Result{}, nil
	}
	original := suite.DeepCopy()
	busy, err := r.reconcileSuite(ctx, suite)
	if err != nil {
		return ctrlruntime.Result{}, err
	}
	if !equality.Semantic.DeepEqual(original.Status, suite.Status) {
		if err := r.Status().Patch(ctx, suite, client.MergeFrom(original)); err != nil {
			return ctrlruntime.Result{}, err
		}
	}
	if v1.HasAnnotation(suite, v1.AddonSuiteRetryAnnotation) {
		patch := client.MergeFrom(suite.DeepCopy())
		delete(suite.Annotations, v1.AddonSuiteRetryAnnotation)
		if err := r.Patch(ctx, suite, patch); err != nil {
			return ctrlruntime.Result{}, err
		}
	}
	if busy {
		return ctrlruntime.Result{RequeueAfter: suiteRequeueBusy}, nil
	}
	return ctrlruntime.Result{RequeueAfter: suiteRequeueSettled}, nil
}

// reconcileSuite does one step and writes the result into suite.Status. It reports whether anything is still moving.
func (r *AddonSuiteController) reconcileSuite(ctx context.Context, suite *v1.AddonSuite) (bool, error) {
	layers, err := v1.SuiteLayers(suite.Spec.Services)
	if err != nil {
		setSuiteReady(suite, metav1.ConditionFalse, "InvalidSpec", err.Error())
		return false, nil
	}
	var order []string
	for _, layer := range layers {
		order = append(order, layer...)
	}
	templates, err := r.ensureTemplates(ctx, suite)
	if err != nil {
		setSuiteReady(suite, metav1.ConditionFalse, "TemplateConflict", err.Error())
		return true, nil
	}
	clusters, missing, err := r.selectClusters(ctx, suite)
	if err != nil {
		return false, err
	}
	addons, err := r.suiteAddons(ctx, suite.Name)
	if err != nil {
		return false, err
	}
	previous := map[string]*v1.SuiteClusterStatus{}
	for i := range suite.Status.Clusters {
		previous[suite.Status.Clusters[i].Name] = &suite.Status.Clusters[i]
	}
	retryCluster := v1.GetAnnotation(suite, v1.AddonSuiteRetryAnnotation)

	var statuses []v1.SuiteClusterStatus
	selected := map[string]bool{}
	// A cluster earlier in the rollout order holds the upgrades of the ones after it until its services settle.
	// A cluster that does not exist or cannot be reached is not held against them: it would stop the rollout of
	// every other cluster for as long as it is away.
	blockedBy := ""
	for _, cluster := range clusters {
		selected[cluster.Name] = true
		var cs v1.SuiteClusterStatus
		if missing[cluster.Name] {
			cs := v1.SuiteClusterStatus{Name: cluster.Name, Phase: v1.SuiteClusterPending, Message: "the cluster does not exist"}
			// Addons left from before the cluster went have nothing to run on; they are removed like those of an
			// unselected cluster, and the Addon controller lets them go without helm.
			if left := addons[cluster.Name]; len(left) > 0 {
				if err := r.uninstall(ctx, suite, cluster.Name, left); err != nil {
					return false, err
				}
				cs.Message = fmt.Sprintf("the cluster does not exist; %d Addons left to remove", len(left))
			}
			statuses = append(statuses, cs)
			continue
		}
		cs, err = r.reconcileCluster(ctx, suite, order, cluster, addons[cluster.Name], previous[cluster.Name], blockedBy, retryCluster == cluster.Name)
		if err != nil {
			return false, err
		}
		if blockedBy == "" && cluster.IsReady() && cs.Phase != v1.SuiteClusterReady && cs.Phase != v1.SuiteClusterDegraded {
			blockedBy = cluster.Name
		}
		statuses = append(statuses, cs)
	}
	var removed []string
	for name := range addons {
		if !selected[name] {
			removed = append(removed, name)
		}
	}
	sort.Strings(removed)
	for _, name := range removed {
		if err := r.uninstall(ctx, suite, name, addons[name]); err != nil {
			return false, err
		}
		statuses = append(statuses, v1.SuiteClusterStatus{
			Name: name, Phase: v1.SuiteClusterUninstalling,
			Message: fmt.Sprintf("the cluster is no longer selected, or is being deleted or released; %d services left to uninstall",
				len(addons[name])),
		})
	}
	if err := r.deleteUnusedTemplates(ctx, suite, templates); err != nil {
		return false, err
	}

	suite.Status.ObservedGeneration = suite.Generation
	suite.Status.Templates = templates
	suite.Status.Clusters = statuses
	busy := len(removed) > 0
	ready := len(clusters) > 0 && len(removed) == 0
	message := ""
	for i := range statuses {
		cs := &statuses[i]
		if cs.Phase != v1.SuiteClusterReady {
			ready = false
			if message == "" {
				message = cs.Name + ": " + cs.Message
			}
		}
		if cs.Phase != v1.SuiteClusterReady && cs.Phase != v1.SuiteClusterDegraded {
			busy = true
		}
	}
	switch {
	case ready:
		setSuiteReady(suite, metav1.ConditionTrue, "AllClustersReady", "")
	case len(clusters) == 0:
		setSuiteReady(suite, metav1.ConditionFalse, "NoClusters", "no cluster is selected")
	default:
		setSuiteReady(suite, metav1.ConditionFalse, "NotReady", message)
	}
	return busy, nil
}

func setSuiteReady(suite *v1.AddonSuite, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&suite.Status.Conditions, metav1.Condition{
		Type:               v1.AddonSuiteConditionReady,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: suite.Generation,
	})
}

func suiteLabels(suite, service string) map[string]string {
	return map[string]string{
		v1.AddonSuiteLabel:   suite,
		v1.AddonServiceLabel: service,
		// The suite decides when each cluster moves to a new version, not the template controller.
		v1.AddonAutoUpgradeLabel: "false",
	}
}

func ownedBySuite(obj client.Object, suite, service string) bool {
	return v1.GetLabel(obj, v1.AddonSuiteLabel) == suite && v1.GetLabel(obj, v1.AddonServiceLabel) == service
}

// ensureTemplates creates the AddonTemplate of every service at its current version.
func (r *AddonSuiteController) ensureTemplates(ctx context.Context, suite *v1.AddonSuite) ([]v1.SuiteTemplateStatus, error) {
	var out []v1.SuiteTemplateStatus
	for i := range suite.Spec.Services {
		svc := &suite.Spec.Services[i]
		name := v1.SuiteAddonTemplateName(suite.Name, svc.Name, svc.Chart.Version)
		want := v1.AddonTemplateSpec{
			Type:                 v1.AddonTemplateHelm,
			Category:             suiteTemplateCategory,
			URL:                  svc.Chart.URL,
			Version:              svc.Chart.Version,
			Description:          fmt.Sprintf("%s of AddonSuite %s", svc.Name, suite.Name),
			HelmDefaultNamespace: suite.Spec.ServiceNamespace(svc),
		}
		existing := &v1.AddonTemplate{}
		err := r.Get(ctx, types.NamespacedName{Name: name}, existing)
		switch {
		case apierrors.IsNotFound(err):
			template := &v1.AddonTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: name, Labels: suiteLabels(suite.Name, svc.Name)},
				Spec:       want,
			}
			if err := controllerutil.SetControllerReference(suite, template, r.scheme); err != nil {
				return nil, err
			}
			if err := r.Create(ctx, template); err != nil && !apierrors.IsAlreadyExists(err) {
				return nil, err
			}
		case err != nil:
			return nil, err
		case !ownedBySuite(existing, suite.Name, svc.Name):
			return nil, fmt.Errorf("AddonTemplate %s already exists and does not belong to this suite", name)
		case existing.Spec.URL != want.URL:
			// Patching the url would reach no Addon: the template name, and so the Addons, stay the same and helm
			// is not run again. The webhook refuses such a change; this reports one that got past it.
			return nil, fmt.Errorf("AddonTemplate %s is %s, not %s; a new chart url needs a new version", name, existing.Spec.URL, want.URL)
		}
		out = append(out, v1.SuiteTemplateStatus{Service: svc.Name, AddonTemplate: name, Version: svc.Chart.Version})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Service < out[j].Service })
	return out, nil
}

// deleteUnusedTemplates deletes the suite's templates of earlier versions once no Addon points at them, the suite's
// or any other: a suite template is an ordinary AddonTemplate, and an Addon can be created from it by hand.
func (r *AddonSuiteController) deleteUnusedTemplates(ctx context.Context, suite *v1.AddonSuite, current []v1.SuiteTemplateStatus) error {
	keep := map[string]bool{}
	for _, t := range current {
		keep[t.AddonTemplate] = true
	}
	addons := &v1.AddonList{}
	if err := r.List(ctx, addons); err != nil {
		return err
	}
	for i := range addons.Items {
		addon := &addons.Items[i]
		if h := addon.Spec.AddonSource.HelmRepository; h != nil && h.Template != nil {
			keep[h.Template.Name] = true
		}
		if hs := addon.Status.AddonSourceStatus.HelmRepositoryStatus; hs != nil && hs.Template != nil {
			keep[hs.Template.Name] = true
		}
	}
	templates := &v1.AddonTemplateList{}
	if err := r.List(ctx, templates, client.MatchingLabels{v1.AddonSuiteLabel: suite.Name}); err != nil {
		return err
	}
	for i := range templates.Items {
		t := &templates.Items[i]
		if keep[t.Name] || !t.DeletionTimestamp.IsZero() {
			continue
		}
		if err := r.Delete(ctx, t); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

// selectClusters returns the selected clusters in rollout order: the clusters of rollout.order first, then the
// rest by name. A cluster named in clusters.names that does not exist is returned too, and reported in missing.
// A cluster being deleted or released is not selected: ClusterReconciler removes its Addons, and a suite must not
// create them again.
func (r *AddonSuiteController) selectClusters(ctx context.Context, suite *v1.AddonSuite) ([]*v1.Cluster, map[string]bool, error) {
	clusters, missing, err := selectedClusters(ctx, r.Client, &suite.Spec.Clusters)
	if err != nil {
		return nil, nil, err
	}
	rank := map[string]int{}
	if suite.Spec.Rollout != nil {
		for i, name := range suite.Spec.Rollout.Order {
			rank[name] = i + 1
		}
	}
	sort.SliceStable(clusters, func(i, j int) bool {
		ri, rj := rank[clusters[i].Name], rank[clusters[j].Name]
		switch {
		case ri != 0 && rj != 0:
			return ri < rj
		case ri != 0 || rj != 0:
			return ri != 0
		default:
			return clusters[i].Name < clusters[j].Name
		}
	})
	return clusters, missing, nil
}

// selectedClusters returns the clusters sel selects, by name. A cluster named in sel.Names that does not exist is
// returned too, with its name only, and reported in missing. A cluster being deleted or released is not selected.
func selectedClusters(ctx context.Context, c client.Reader, sel *v1.SuiteClusterSelector) ([]*v1.Cluster, map[string]bool, error) {
	var clusters []*v1.Cluster
	missing := map[string]bool{}
	if sel.Selector != nil {
		selector, err := metav1.LabelSelectorAsSelector(sel.Selector)
		if err != nil {
			return nil, nil, err
		}
		list := &v1.ClusterList{}
		if err := c.List(ctx, list, client.MatchingLabelsSelector{Selector: selector}); err != nil {
			return nil, nil, err
		}
		for i := range list.Items {
			if !clusterGoing(&list.Items[i]) {
				clusters = append(clusters, &list.Items[i])
			}
		}
	} else {
		for _, name := range sel.Names {
			cluster := &v1.Cluster{}
			err := c.Get(ctx, types.NamespacedName{Name: name}, cluster)
			if apierrors.IsNotFound(err) {
				missing[name] = true
				cluster = &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: name}}
			} else if err != nil {
				return nil, nil, err
			} else if clusterGoing(cluster) {
				continue
			}
			clusters = append(clusters, cluster)
		}
	}
	sort.SliceStable(clusters, func(i, j int) bool { return clusters[i].Name < clusters[j].Name })
	return clusters, missing, nil
}

// clusterGoing reports whether a cluster is being deleted, or released when it was adopted.
func clusterGoing(cluster *v1.Cluster) bool {
	return !cluster.DeletionTimestamp.IsZero() || cluster.IsInDeletion()
}

// clusterGone reports whether a cluster no longer exists.
func (r *AddonSuiteController) clusterGone(ctx context.Context, name string) (bool, error) {
	err := r.Get(ctx, types.NamespacedName{Name: name}, &v1.Cluster{})
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	return false, err
}

// suiteAddons returns the suite's Addons by cluster and service.
func (r *AddonSuiteController) suiteAddons(ctx context.Context, suite string) (map[string]map[string]*v1.Addon, error) {
	list := &v1.AddonList{}
	if err := r.List(ctx, list, client.MatchingLabels{v1.AddonSuiteLabel: suite}); err != nil {
		return nil, err
	}
	out := map[string]map[string]*v1.Addon{}
	for i := range list.Items {
		addon := &list.Items[i]
		if addon.Spec.Cluster == nil {
			continue
		}
		cluster := addon.Spec.Cluster.Name
		if out[cluster] == nil {
			out[cluster] = map[string]*v1.Addon{}
		}
		out[cluster][v1.GetLabel(addon, v1.AddonServiceLabel)] = addon
	}
	return out, nil
}

// uninstall deletes the Addons of a cluster in reverse dependency order: an Addon is deleted once no Addon of a
// service that depends on it is left. It is called again on every reconcile until nothing is left.
func (r *AddonSuiteController) uninstall(ctx context.Context, suite *v1.AddonSuite, cluster string, addons map[string]*v1.Addon) error {
	var errs []error
	for service, addon := range addons {
		if hasDependentAddon(&suite.Spec, service, addons) || !addon.DeletionTimestamp.IsZero() {
			continue
		}
		if err := r.deleteAddon(ctx, suite, cluster, addon); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// deleteAddon uninstalls one service from a cluster and keeps its data, unless the suite names the service in
// AddonSuitePurgeDataAnnotation. Then the release's volume claims are deleted first, so that a failure is retried
// while the Addon still exists to mark the work. A release the Addon does not own, such as one it refused to take
// over, is not uninstalled, and its data is kept too.
func (r *AddonSuiteController) deleteAddon(ctx context.Context, suite *v1.AddonSuite, clusterName string, addon *v1.Addon) error {
	h := addon.Spec.AddonSource.HelmRepository
	purge := h != nil && suite.PurgesData(clusterName, v1.GetLabel(addon, v1.AddonServiceLabel))
	if purge && !ownsRelease(addon) {
		klog.Infof("[addonsuite] %s: Addon %s does not own helm release %s, so its volume claims are kept",
			suite.Name, addon.Name, h.ReleaseName)
		purge = false
	}
	if purge {
		cluster := &v1.Cluster{}
		switch err := r.Get(ctx, types.NamespacedName{Name: clusterName}, cluster); {
		case apierrors.IsNotFound(err):
			klog.Warningf("[addonsuite] %s: cluster %s is gone, so the volume claims of %s are not deleted",
				suite.Name, clusterName, h.ReleaseName)
		case err != nil:
			return err
		case clusterGoing(cluster):
			// A released adopted cluster keeps its releases, and so its data.
			klog.Infof("[addonsuite] %s: cluster %s is being deleted or released, so the volume claims of %s are kept",
				suite.Name, clusterName, h.ReleaseName)
		default:
			if err := r.prober.deleteVolumeClaims(ctx, cluster, h.Namespace, h.ReleaseName); err != nil {
				return fmt.Errorf("delete the volume claims of %s on %s: %w", h.ReleaseName, clusterName, err)
			}
		}
	}
	return client.IgnoreNotFound(r.Delete(ctx, addon))
}

func hasDependentAddon(spec *v1.AddonSuiteSpec, service string, addons map[string]*v1.Addon) bool {
	for i := range spec.Services {
		s := &spec.Services[i]
		if addons[s.Name] == nil {
			continue
		}
		for _, d := range s.DependsOn {
			if d == service {
				return true
			}
		}
	}
	return false
}

// delete uninstalls every service of a suite that is being deleted, then lets it go.
func (r *AddonSuiteController) delete(ctx context.Context, suite *v1.AddonSuite) (ctrlruntime.Result, error) {
	if !controllerutil.ContainsFinalizer(suite, v1.AddonSuiteFinalizer) {
		return ctrlruntime.Result{}, nil
	}
	addons, err := r.suiteAddons(ctx, suite.Name)
	if err != nil {
		return ctrlruntime.Result{}, err
	}
	left := 0
	for cluster, byService := range addons {
		if err := r.uninstall(ctx, suite, cluster, byService); err != nil {
			return ctrlruntime.Result{}, err
		}
		// An Addon of a cluster that no longer exists has nothing to uninstall. The Addon controller lets
		// such an Addon go, but the suite does not wait for it either: otherwise a cluster deleted during
		// the uninstall would keep the suite, and its finalizer, forever.
		gone, err := r.clusterGone(ctx, cluster)
		if err != nil {
			return ctrlruntime.Result{}, err
		}
		if !gone {
			left += len(byService)
		}
	}
	if left > 0 {
		return ctrlruntime.Result{RequeueAfter: suiteRequeueBusy}, nil
	}
	controllerutil.RemoveFinalizer(suite, v1.AddonSuiteFinalizer)
	return ctrlruntime.Result{}, commonutils.PatchObjectFinalizer(ctx, r.Client, suite)
}
