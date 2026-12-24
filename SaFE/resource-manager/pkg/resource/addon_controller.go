/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/cli"
	"helm.sh/helm/v3/pkg/release"
	"helm.sh/helm/v3/pkg/storage/driver"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/robustclient"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

// AddonController manages Helm addon installations and updates for clusters.
type AddonController struct {
	client.Client
	clustersGetter *ClustersGetter
	grafanaSyncer  *GrafanaDatasourceSyncer
	recorder       record.EventRecorder
}

// SetupAddonController initializes and registers the AddonController with the controller manager.
func SetupAddonController(mgr manager.Manager) error {
	var gs *GrafanaDatasourceSyncer
	if restCfg := mgr.GetConfig(); restCfg != nil {
		var err error
		gs, err = NewGrafanaDatasourceSyncer(restCfg, "primus-safe")
		if err != nil {
			klog.Warningf("[addon] grafana datasource syncer init failed (non-blocking): %v", err)
		}
	}

	recorder := mgr.GetEventRecorderFor("addon-controller")
	addon := &AddonController{
		Client: mgr.GetClient(),
		clustersGetter: &ClustersGetter{
			Mutex:  sync.Mutex{},
			getter: map[string]*RESTClientGetter{},
		},
		grafanaSyncer: gs,
		recorder:      recorder,
	}
	err := ctrlruntime.NewControllerManagedBy(mgr).
		For(&v1.Addon{}, builder.WithPredicates(predicate.ResourceVersionChangedPredicate{})).Complete(addon)
	if err != nil {
		return err
	}
	return mgr.Add(newAddonHealthProber(mgr.GetClient(), recorder))
}

// Reconcile processes Addon resources by installing, upgrading, or uninstalling Helm charts.
func (r *AddonController) Reconcile(ctx context.Context, req ctrlruntime.Request) (ctrlruntime.Result, error) {
	startTime := time.Now().UTC()
	defer func() {
		klog.Infof("Finished reconcile addon %s cost (%v)", req.Name, time.Since(startTime))
	}()
	addon := &v1.Addon{}
	err := r.Get(ctx, req.NamespacedName, addon)
	if err != nil {
		if errors.IsNotFound(err) {
			return ctrlruntime.Result{}, nil
		}
		return ctrlruntime.Result{}, err
	}
	if err = r.guaranteeHelmAddon(ctx, addon); err != nil {
		return ctrlruntime.Result{}, err
	}
	return ctrlruntime.Result{}, nil
}

// guaranteeHelmAddon ensures the Helm addon is in the desired state based on its lifecycle.
func (r *AddonController) guaranteeHelmAddon(ctx context.Context, addon *v1.Addon) error {
	if addon.Spec.AddonSource.HelmRepository == nil {
		return nil
	}
	var cluster *v1.Cluster
	clusterGone := false
	if addon.Spec.Cluster != nil {
		var err error
		if cluster, err = getAdminCluster(ctx, r.Client, addon.Spec.Cluster.Name); err != nil {
			if !errors.IsNotFound(err) {
				return err
			}
			// Nothing can be installed on a cluster that is gone. An Addon being deleted still has to
			// lose its finalizer here, or it stays forever and holds up whoever waits for it.
			if addon.DeletionTimestamp.IsZero() {
				return nil
			}
			cluster, clusterGone = nil, true
		}
	}
	if !addon.DeletionTimestamp.IsZero() {
		if addon.Status.Phase == v1.AddonDeleted {
			if controllerutil.RemoveFinalizer(addon, v1.AddonFinalizer) {
				return commonutils.PatchObjectFinalizer(ctx, r.Client, addon)
			}
		} else if addon.Status.Phase != v1.AddonDeleting {
			originalAddon := client.MergeFrom(addon.DeepCopy())
			addon.Status.Phase = v1.AddonDeleting
			return r.Status().Patch(ctx, addon, originalAddon)
		}
		originalAddon := client.MergeFrom(addon.DeepCopy())
		// While an adopted cluster is released, its helm releases stay installed; a cluster that is gone
		// has nothing left to uninstall; and a release being handed over to another Addon stays.
		released := clusterGone || v1.IsReleasingAdoptedCluster(cluster)
		handover := false
		if !released {
			var err error
			if handover, err = r.handsReleaseOver(ctx, addon, cluster); err != nil {
				return err
			}
		}
		if !released && !handover {
			if err := r.helmUninstall(ctx, addon); err != nil {
				return err
			}
		}
		// A release that stays for another Addon still serves the datasources.
		if !handover {
			r.cleanupRobustGrafanaDatasources(ctx, addon)
		}
		addon.Status.Phase = v1.AddonDeleted
		err := r.Status().Patch(ctx, addon, originalAddon)
		if err != nil {
			return err
		}
		return nil
	}
	if controllerutil.AddFinalizer(addon, v1.AddonFinalizer) {
		return commonutils.PatchObjectFinalizer(ctx, r.Client, addon)
	}
	if v1.GetAnnotation(addon, v1.AddonPreinstalledAnnotation) == v1.TrueStr {
		return nil
	}
	if !helmReleaseRecorded(addon) {
		return r.helmInstall(ctx, addon, v1.IsAdoptedCluster(cluster))
	}
	return r.helmUpgrade(ctx, addon)
}

// handsReleaseOver reports whether a deleted Addon leaves its helm release installed: it carries
// primus-safe.addon.keep-release, and another Addon or a suite selecting the cluster claims the release. With the
// annotation but nobody to take the release over, the release is uninstalled as usual, so that it is not left behind
// with no controller to remove it.
func (r *AddonController) handsReleaseOver(ctx context.Context, addon *v1.Addon, cluster *v1.Cluster) (bool, error) {
	if v1.GetAnnotation(addon, v1.AddonKeepReleaseAnnotation) != v1.TrueStr || cluster == nil {
		return false, nil
	}
	release := commonutils.AddonRelease(addon)
	// The Addon's own suite is no taker: it deleted the Addon, either to uninstall the service or because it is
	// being deleted itself. A suite whose selector cannot be read fails the deletion rather than guess, since a wrong
	// guess uninstalls a release someone was to take over.
	held, err := clusterReleases(ctx, r.Client, cluster, releaseHolders{
		exceptAddon: addon.Name, exceptSuite: v1.GetLabel(addon, v1.AddonSuiteLabel), strict: true})
	if err != nil {
		return false, err
	}
	if by := held[release]; by != "" {
		klog.Infof("addon %s is deleted with %s, so its helm release %s stays installed for %s",
			addon.Name, v1.AddonKeepReleaseAnnotation, release, by)
		return true, nil
	}
	klog.Warningf("addon %s is deleted with %s, but nothing takes its helm release %s over; it is uninstalled",
		addon.Name, v1.AddonKeepReleaseAnnotation, release)
	if r.recorder != nil {
		r.recorder.Eventf(addon, corev1.EventTypeWarning, "KeepReleaseIgnored",
			"%s is set, but no Addon or AddonSuite takes helm release %s over, so it is uninstalled", v1.AddonKeepReleaseAnnotation, release)
	}
	return false, nil
}

// getHelm retrieves Helm chart information from either template or direct specification.
func (r *AddonController) getHelm(ctx context.Context, addon *v1.Addon) (string, string, string, string, error) {
	if addon.Spec.AddonSource.HelmRepository.Template != nil {
		template := new(v1.AddonTemplate)
		err := r.Get(ctx, types.NamespacedName{Name: addon.Spec.AddonSource.HelmRepository.Template.Name}, template)
		if err != nil {
			return "", "", "", "", fmt.Errorf("get addon template failed %s", err)
		}
		values := addon.Spec.AddonSource.HelmRepository.Values
		if values == "" {
			values = template.Spec.HelmDefaultValues
		}
		if strings.HasPrefix(template.Spec.URL, "oci://") {
			return template.Spec.URL, "", template.Spec.Version, values, nil
		}
		index := strings.LastIndex(template.Spec.URL, "/")
		if index == -1 || index == len(template.Spec.URL)-1 {
			return "", "", "", "", fmt.Errorf("get addon template url error ")
		}
		return template.Spec.URL[index+1:], template.Spec.URL[:index], template.Spec.Version, values, nil
	}
	return addon.Spec.AddonSource.HelmRepository.URL, "", addon.Spec.AddonSource.HelmRepository.ChartVersion, addon.Spec.AddonSource.HelmRepository.Values, nil
}

// parseHelmValues parses a YAML values string into map[string]interface{} using
// Helm's own ReadValues followed by a JSON round-trip to guarantee all nested
// structures are pure map[string]interface{} (avoids copystructure type drift).
func parseHelmValues(raw string) (map[string]interface{}, error) {
	if raw == "" {
		return map[string]interface{}{}, nil
	}
	vals, err := chartutil.ReadValues([]byte(raw))
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(vals)
	if err != nil {
		return nil, err
	}
	var out map[string]interface{}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// helmInstall installs a Helm chart for the addon. adopted reports whether the addon's cluster is adopted.
func (r *AddonController) helmInstall(ctx context.Context, addon *v1.Addon, adopted bool) error {
	name, url, version, values, err := r.getHelm(ctx, addon)
	if err != nil {
		return r.patchErrorStatus(ctx, addon, err)
	}
	actionConfig, settings, err := r.getActionConfig(ctx, addon)
	if err != nil {
		return err
	}
	installClient := action.NewInstall(actionConfig)
	installClient.Timeout = Timeout
	installClient.Namespace = GetReleaseNamespace(addon)
	installClient.ReleaseName = addon.Spec.AddonSource.HelmRepository.ReleaseName
	installClient.CreateNamespace = true
	installClient.Version = version
	installClient.PlainHTTP = addon.Spec.AddonSource.HelmRepository.PlainHTTP
	installClient.InsecureSkipTLSverify = true
	if url != "" {
		installClient.RepoURL = url
	}

	chartRequested, err := installClient.ChartPathOptions.LocateChart(name, settings)
	if err != nil {
		return r.patchErrorStatus(ctx, addon, fmt.Errorf("helm install helm chart download %s", err))
	}

	chart, err := loader.Load(chartRequested)
	if err != nil {
		return r.patchErrorStatus(ctx, addon, fmt.Errorf("helm install helm chart load %s", err))
	}
	valuesMap, err := parseHelmValues(values)
	if err != nil {
		return r.patchErrorStatus(ctx, addon, err)
	}

	resp, err := installClient.RunWithContext(ctx, chart, valuesMap)
	if err != nil {
		if err.Error() == installedMsg {
			return r.takeOverRelease(ctx, addon, actionConfig, chart.Metadata, valuesMap)
		}
		return r.handleInstallError(ctx, addon, adopted, resp, err)
	}
	return r.updateAddonHelmStatus(ctx, addon, resp)
}

// takeOverRelease handles a first install that finds the release name taken. An Addon outside a suite records the
// release as it is, as it always did; on an adopted cluster that release may be the customer's, and is not run. A
// suite's Addon takes it over by these rules. A release that this Addon's own failed first install left is recorded,
// so that the next reconcile upgrades it. Any other release is taken over only when helm reports it deployed: a
// pending or failed one is not, and the Addon records an error and no version, so it neither upgrades nor, when
// deleted, uninstalls a release it never deployed. A deployed release that runs another chart or another version than
// the Addon's, or other values, is recorded as taken over and upgraded to the Addon's chart and values at once, so a
// failed upgrade is retried as an upgrade of the Addon's own release.
func (r *AddonController) takeOverRelease(ctx context.Context, addon *v1.Addon, actionConfig *action.Configuration,
	want *chart.Metadata, values map[string]interface{}) error {
	if !v1.HasLabel(addon, v1.AddonSuiteLabel) {
		return r.helmStatus(ctx, addon)
	}
	name := addon.Spec.AddonSource.HelmRepository.ReleaseName
	rel, err := action.NewStatus(actionConfig).Run(name)
	if err != nil {
		return r.patchErrorStatus(ctx, addon, fmt.Errorf("helm release %s/%s exists, but its status cannot be read: %v",
			GetReleaseNamespace(addon), name, err))
	}
	hs := addon.Status.AddonSourceStatus.HelmRepositoryStatus
	ownFailedInstall := hs != nil && hs.Status == releaseInstallFailed && rel.Version == 1 &&
		rel.Info != nil && rel.Info.Status == release.StatusFailed
	if ownFailedInstall {
		return r.updateAddonHelmStatus(ctx, addon, rel)
	}
	if rel.Info == nil || rel.Info.Status != release.StatusDeployed {
		status := "unknown"
		if rel.Info != nil {
			status = string(rel.Info.Status)
		}
		return r.refuseTakeover(ctx, addon, fmt.Errorf("helm release %s/%s exists in state %s; it is not taken over",
			GetReleaseNamespace(addon), name, status))
	}
	sameChart := rel.Chart != nil && rel.Chart.Metadata != nil && want != nil &&
		rel.Chart.Metadata.Name == want.Name && rel.Chart.Metadata.Version == want.Version
	sameValues := sameHelmValues(rel.Config, values)
	if !sameChart || !sameValues {
		runs := releaseChart(rel)
		if sameChart {
			runs += " with other values"
		}
		klog.Infof("addon %s takes over helm release %s/%s, which runs %s; it is upgraded to %s %s with the Addon's values",
			addon.Name, GetReleaseNamespace(addon), name, runs, want.Name, want.Version)
		if err := r.recordTakenOver(ctx, addon, rel); err != nil {
			return err
		}
		return r.runUpgrade(ctx, addon)
	}
	return r.updateAddonHelmStatus(ctx, addon, rel)
}

// recordTakenOver records a release the Addon takes over before upgrading it: its version, so the Addon owns it from
// now on, but neither the Addon's template nor its values, which the release does not run yet. A failed upgrade then
// leaves an Addon whose next reconcile upgrades its release again.
func (r *AddonController) recordTakenOver(ctx context.Context, addon *v1.Addon, rel *release.Release) error {
	original := client.MergeFrom(addon.DeepCopy())
	if addon.Status.AddonSourceStatus.HelmRepositoryStatus == nil {
		addon.Status.AddonSourceStatus.HelmRepositoryStatus = &v1.HelmRepositoryStatus{}
	}
	hs := addon.Status.AddonSourceStatus.HelmRepositoryStatus
	hs.Version, hs.Status, hs.Template, hs.Values = rel.Version, string(rel.Info.Status), nil, ""
	hs.FirstDeployed = metav1.NewTime(rel.Info.FirstDeployed.Time)
	hs.LastDeployed = metav1.NewTime(rel.Info.LastDeployed.Time)
	return r.Status().Patch(ctx, addon, original)
}

// Marks in the release status of an Addon whose first install recorded no release. releaseNotTakenOver: the release
// name is taken by a release the Addon did not take over. releaseInstallFailed: helm install ran for the Addon and
// failed, so a revision-1 release left by it is the Addon's to upgrade or remove. Each replaces the other, since
// only the last attempt says whose a release of the name is.
const (
	releaseNotTakenOver  = "not-taken-over"
	releaseInstallFailed = "install-failed"
)

// ownsRelease reports whether the release of the Addon's name is the Addon's own: it recorded the release and did not
// refuse to take it over, or its first install ran helm and failed, which may have left one. helmUninstall also
// removes a failed first install that was recorded before these marks were kept, after asking helm for it; what
// cannot ask helm, such as purging the release's volume claims, takes this.
func ownsRelease(addon *v1.Addon) bool {
	hs := addon.Status.AddonSourceStatus.HelmRepositoryStatus
	if hs == nil {
		return false
	}
	return hs.Version > 0 && hs.Status != releaseNotTakenOver || hs.Status == releaseInstallFailed
}

// refuseTakeover records that the Addon does not take over the release that holds its name, as an error with no
// release version.
func (r *AddonController) refuseTakeover(ctx context.Context, addon *v1.Addon, err error) error {
	return r.patchMarkedError(ctx, addon, releaseNotTakenOver, err)
}

// patchMarkedError records err as patchErrorStatus does, with mark as the release status.
func (r *AddonController) patchMarkedError(ctx context.Context, addon *v1.Addon, mark string, err error) error {
	klog.Errorf("addon %s: %v", addon.Name, err)
	original := client.MergeFrom(addon.DeepCopy())
	addon.Status.Phase = v1.AddonError
	if addon.Status.AddonSourceStatus.HelmRepositoryStatus == nil {
		addon.Status.AddonSourceStatus.HelmRepositoryStatus = &v1.HelmRepositoryStatus{}
	}
	addon.Status.AddonSourceStatus.HelmRepositoryStatus.Status = mark
	addon.Status.AddonSourceStatus.HelmRepositoryStatus.Description = helmErrorSummary(err.Error())
	if patchErr := r.Status().Patch(ctx, addon, original); patchErr != nil {
		return patchErr
	}
	return err
}

// sameHelmValues reports whether a release's values are the given ones. Both are compared as JSON, which is how helm
// stores a release's values, so a number parsed from YAML equals the one helm read back; no values equal empty ones.
func sameHelmValues(deployed, values map[string]interface{}) bool {
	if len(deployed) == 0 || len(values) == 0 {
		return len(deployed) == len(values)
	}
	a, errA := json.Marshal(deployed)
	b, errB := json.Marshal(values)
	return errA == nil && errB == nil && bytes.Equal(a, b)
}

// releaseChart names the chart and version a release runs.
func releaseChart(rel *release.Release) string {
	if rel.Chart == nil || rel.Chart.Metadata == nil {
		return "an unknown chart"
	}
	return rel.Chart.Metadata.Name + " " + rel.Chart.Metadata.Version
}

// handleInstallError records a failed helm install. In an adopted cluster, resources owned by
// another release mean the chart is already installed there: the Addon is marked preinstalled
// and running, and it is neither installed, upgraded nor uninstalled afterwards. rel is what helm
// returned: it is nil when helm stopped before it checked that the release name is free, such as on
// a cluster it could not reach, and then a release of the name is not the Addon's, so the failure
// is recorded without the install-failed mark.
func (r *AddonController) handleInstallError(ctx context.Context, addon *v1.Addon, adopted bool, rel *release.Release, err error) error {
	if !adopted || !strings.Contains(err.Error(), ownershipConflictMsg) {
		err = fmt.Errorf("helm chart install %s", err)
		if rel == nil {
			return r.patchErrorStatus(ctx, addon, err)
		}
		return r.patchMarkedError(ctx, addon, releaseInstallFailed, err)
	}
	original := client.MergeFrom(addon.DeepCopy())
	v1.SetAnnotation(addon, v1.AddonPreinstalledAnnotation, v1.TrueStr)
	if patchErr := r.Patch(ctx, addon, original); patchErr != nil {
		return patchErr
	}
	original = client.MergeFrom(addon.DeepCopy())
	addon.Status.Phase = v1.AddonRunning
	klog.Infof("addon %s is already installed by another release, mark it preinstalled", addon.Name)
	return r.Status().Patch(ctx, addon, original)
}

// getActionConfig creates and configures Helm action configuration for the addon's cluster.
func (r *AddonController) getActionConfig(ctx context.Context, addon *v1.Addon) (*action.Configuration, *cli.EnvSettings, error) {
	settings := cli.New()
	actionConfig := new(action.Configuration)
	if err := r.configureHelmClient(ctx, actionConfig, settings, addon); err != nil {
		return nil, nil, r.patchErrorStatus(ctx, addon, fmt.Errorf("helm install initializ action failed %s", err))
	}
	return actionConfig, settings, nil
}

// helmUpgrade upgrades an existing Helm release for the addon.
func (r *AddonController) helmUpgrade(ctx context.Context, addon *v1.Addon) error {
	if shouldIgnoreUpgrade(addon) {
		return r.handleIgnoredUpgrade(ctx, addon)
	}
	return r.runUpgrade(ctx, addon)
}

// runUpgrade upgrades the addon's helm release to the chart and values of its spec.
func (r *AddonController) runUpgrade(ctx context.Context, addon *v1.Addon) error {
	name, url, version, values, err := r.getHelm(ctx, addon)
	if err != nil {
		return r.patchErrorStatus(ctx, addon, err)
	}

	upgradeClient, err := r.createUpgradeClient(ctx, addon, url, version)
	if err != nil {
		return err
	}

	return r.executeUpgrade(ctx, addon, upgradeClient, name, values)
}

// handleIgnoredUpgrade handles upgrade logic when upgrade should be ignored.
func (r *AddonController) handleIgnoredUpgrade(ctx context.Context, addon *v1.Addon) error {
	if addon.Spec.AddonSource.HelmRepository.PreviousVersion != nil &&
		addon.Status.AddonSourceStatus.HelmRepositoryStatus.PreviousVersion != *addon.Spec.AddonSource.HelmRepository.PreviousVersion {
		return r.helmRollback(ctx, addon)
	}
	return r.helmStatus(ctx, addon)
}

// createUpgradeClient creates and configures a Helm upgrade client.
func (r *AddonController) createUpgradeClient(ctx context.Context, addon *v1.Addon, url, version string) (*action.Upgrade, error) {
	actionConfig, _, err := r.getActionConfig(ctx, addon)
	if err != nil {
		return nil, err
	}

	upgradeClient := action.NewUpgrade(actionConfig)
	upgradeClient.Install = true
	upgradeClient.Timeout = Timeout
	upgradeClient.Namespace = GetReleaseNamespace(addon)
	upgradeClient.Version = version
	upgradeClient.PlainHTTP = addon.Spec.AddonSource.HelmRepository.PlainHTTP
	upgradeClient.MaxHistory = MaxHistory
	upgradeClient.InsecureSkipTLSverify = true
	upgradeClient.DisableHooks = true // Disable pre-upgrade hooks and all other hooks
	// A suite renders the complete values of its services. helm would otherwise carry the previous release's
	// values over whenever the new ones are empty, and a service whose values were all removed would keep them.
	upgradeClient.ResetValues = v1.HasLabel(addon, v1.AddonSuiteLabel)

	if url != "" {
		upgradeClient.RepoURL = url
	}

	return upgradeClient, nil
}

// executeUpgrade executes the Helm upgrade operation.
func (r *AddonController) executeUpgrade(ctx context.Context, addon *v1.Addon, upgradeClient *action.Upgrade, name, values string) error {
	settings := cli.New()
	chartRequested, err := upgradeClient.ChartPathOptions.LocateChart(name, settings)
	if err != nil {
		return r.patchErrorStatus(ctx, addon, fmt.Errorf("helm install helm chart download failed %s", err))
	}

	chart, err := loader.Load(chartRequested)
	if err != nil {
		return r.patchErrorStatus(ctx, addon, fmt.Errorf("helm install helm chart load failed %s", err))
	}

	valuesMap, err := parseHelmValues(values)
	if err != nil {
		return r.patchErrorStatus(ctx, addon, err)
	}

	resp, err := upgradeClient.RunWithContext(ctx, addon.Spec.AddonSource.HelmRepository.ReleaseName, chart, valuesMap)
	if err != nil {
		if err.Error() == installedMsg {
			return r.helmStatus(ctx, addon)
		}
		return r.patchErrorStatus(ctx, addon, fmt.Errorf("helm chart install failed %s", err))
	}

	return r.updateAddonHelmStatus(ctx, addon, resp)
}

// helmRollback rollback a Helm release to a previous version.
func (r *AddonController) helmRollback(ctx context.Context, addon *v1.Addon) error {
	if addon.Spec.AddonSource.HelmRepository.PreviousVersion == nil {
		return r.helmStatus(ctx, addon)
	}
	if addon.Status.AddonSourceStatus.HelmRepositoryStatus.PreviousVersion == *addon.Spec.AddonSource.HelmRepository.PreviousVersion {
		return r.helmStatus(ctx, addon)
	}
	actionConfig, _, err := r.getActionConfig(ctx, addon)
	if err != nil {
		return err
	}
	originalAddon := client.MergeFrom(addon.DeepCopy())
	rollback := action.NewRollback(actionConfig)
	rollback.Version = *addon.Spec.AddonSource.HelmRepository.PreviousVersion
	err = rollback.Run(addon.Spec.AddonSource.HelmRepository.ReleaseName)
	if err != nil {
		return err
	}

	statusClient := action.NewStatus(actionConfig)
	resp, err := statusClient.Run(addon.Spec.AddonSource.HelmRepository.ReleaseName)
	if err != nil {
		return err
	}
	values := rollbackValues(addon.Spec.AddonSource.HelmRepository.Values, resp.Config)
	addon.Spec.AddonSource.HelmRepository.Values = values
	addon.Spec.AddonSource.HelmRepository.ChartVersion = resp.Chart.Metadata.Version
	err = r.Patch(ctx, addon, originalAddon)
	if err != nil {
		return err
	}
	addon.Status.AddonSourceStatus.HelmRepositoryStatus.Values = values
	addon.Status.AddonSourceStatus.HelmRepositoryStatus.PreviousVersion = *addon.Spec.AddonSource.HelmRepository.PreviousVersion
	return r.Status().Patch(ctx, addon, originalAddon)
}

// helmUninstall uninstalls the Helm chart for the addon.
func (r *AddonController) helmUninstall(ctx context.Context, addon *v1.Addon) error {
	if addon.Spec.AddonSource.HelmRepository == nil {
		return nil
	}
	recorded := helmReleaseRecorded(addon)
	hs := addon.Status.AddonSourceStatus.HelmRepositoryStatus
	// Nothing was installed, or the release of the name is someone else's and was not taken over.
	if !recorded && (hs == nil || hs.Status == releaseNotTakenOver) {
		addon.Status.Phase = v1.AddonDeleted
		return nil
	}
	actionConfig, _, err := r.getActionConfig(ctx, addon)
	if err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if !recorded {
		// Only an error is recorded: a first install that failed. helm may have kept that install's release, which
		// is ours to remove; any other release of the name is left alone.
		left, err := failedFirstInstall(actionConfig, addon.Spec.AddonSource.HelmRepository.ReleaseName)
		if err != nil {
			return err
		}
		if !left {
			addon.Status.Phase = v1.AddonDeleted
			return nil
		}
	}
	uninstallClient := action.NewUninstall(actionConfig)
	uninstallClient.Timeout = Timeout
	uninstallClient.IgnoreNotFound = true

	_, err = uninstallClient.Run(addon.Spec.AddonSource.HelmRepository.ReleaseName)
	if err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		return err
	}
	return nil
}

// failedFirstInstall reports whether helm keeps a release of the name that is a first install which never deployed:
// one revision, failed or still pending install.
func failedFirstInstall(actionConfig *action.Configuration, releaseName string) (bool, error) {
	rel, err := action.NewStatus(actionConfig).Run(releaseName)
	if stderrors.Is(err, driver.ErrReleaseNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return rel.Version == 1 && rel.Info != nil &&
		(rel.Info.Status == release.StatusFailed || rel.Info.Status == release.StatusPendingInstall), nil
}

// markReleaseNotFound resets the status of an Addon whose helm release is not installed. Other conditions are kept,
// but Healthy turns Unknown, so a probe result from before the release was removed is not reported as current.
func markReleaseNotFound(addon *v1.Addon) {
	addon.Status = v1.AddonStatus{Conditions: addon.Status.Conditions}
	addon.SetHealthy(metav1.ConditionUnknown, v1.AddonHealthyReasonReleaseNotFound, "the helm release is not installed")
}

// helmStatus retrieves and updates the status of a Helm release.
func (r *AddonController) helmStatus(ctx context.Context, addon *v1.Addon) error {
	if addon.Spec.AddonSource.HelmRepository == nil {
		return nil
	}

	actionConfig, settings, err := r.getActionConfig(ctx, addon)
	if err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if err = r.configureHelmClient(ctx, actionConfig, settings, addon); err != nil {
		return err
	}
	statusClient := action.NewStatus(actionConfig)
	resp, err := statusClient.Run(addon.Spec.AddonSource.HelmRepository.ReleaseName)
	if err != nil {
		if errors.IsNotFound(err) {
			originalAddon := client.MergeFromWithOptions(addon.DeepCopy(), client.MergeFromWithOptimisticLock{})
			markReleaseNotFound(addon)
			return r.Status().Patch(ctx, addon, originalAddon)
		}
		return err
	}
	return r.updateAddonHelmStatus(ctx, addon, resp)
}

// updateAddonHelmStatus updates the addon's status based on Helm release information.
func (r *AddonController) updateAddonHelmStatus(ctx context.Context, addon *v1.Addon, resp *release.Release) error {
	originalAddon := client.MergeFrom(addon.DeepCopy())
	if addon.Status.AddonSourceStatus.HelmRepositoryStatus == nil {
		addon.Status.AddonSourceStatus.HelmRepositoryStatus = &v1.HelmRepositoryStatus{}
	}
	addon.Status.AddonSourceStatus.HelmRepositoryStatus.FirstDeployed = metav1.NewTime(resp.Info.FirstDeployed.Time)
	addon.Status.AddonSourceStatus.HelmRepositoryStatus.LastDeployed = metav1.NewTime(resp.Info.LastDeployed.Time)
	addon.Status.AddonSourceStatus.HelmRepositoryStatus.Deleted = metav1.NewTime(resp.Info.Deleted.Time)
	addon.Status.AddonSourceStatus.HelmRepositoryStatus.Description = helmErrorSummary(resp.Info.Description)
	addon.Status.AddonSourceStatus.HelmRepositoryStatus.Notes = resp.Info.Notes
	addon.Status.AddonSourceStatus.HelmRepositoryStatus.Status = string(resp.Info.Status)
	addon.Status.AddonSourceStatus.HelmRepositoryStatus.Version = resp.Version
	addon.Status.AddonSourceStatus.HelmRepositoryStatus.Values = addon.Spec.AddonSource.HelmRepository.Values
	// Record the AddonTemplate the release was deployed from so a later version
	// bump (which renames the template, e.g. infera-operator.0.1.0 ->
	// infera-operator.0.1.1) is detectable by isTemplateVersionEqual and not
	// silently ignored by shouldIgnoreUpgrade.
	if addon.Spec.AddonSource.HelmRepository.Template != nil {
		addon.Status.AddonSourceStatus.HelmRepositoryStatus.Template =
			addon.Spec.AddonSource.HelmRepository.Template.DeepCopy()
	}
	if addon.Status.AddonSourceStatus.HelmRepositoryStatus.Status == v1.AddonDeployed {
		addon.Status.Phase = v1.AddonRunning
		r.registerRobustEndpointIfApplicable(ctx, addon)
	} else {
		addon.Status.Phase = v1.AddonPhaseType(addon.Status.AddonSourceStatus.HelmRepositoryStatus.Status)
	}
	return r.Status().Patch(ctx, addon, originalAddon)
}

// helmReleaseRecorded reports whether the status records a release helm deployed. A status that holds only the error
// of a failed first install has no release version.
func helmReleaseRecorded(addon *v1.Addon) bool {
	hs := addon.Status.AddonSourceStatus.HelmRepositoryStatus
	return hs != nil && hs.Version > 0
}

// maxHelmErrorLength bounds the helm error kept in the status; the full error is in the log.
const maxHelmErrorLength = 2048

// quotedFieldValue matches the values Kubernetes validation errors quote ("data.password: Invalid value: ...").
var quotedFieldValue = regexp.MustCompile(`(Invalid|Unsupported|Duplicate) value: (?:"(?:[^"\\]|\\.)*"|[^\s:,]+)`)

// helmErrorSummary is a helm error as kept in the status and shown to every user who can read Addons and suites:
// the values validation errors quote are redacted, since rendered values can hold credentials, and it is cut to
// maxHelmErrorLength bytes at a character boundary.
func helmErrorSummary(message string) string {
	message = quotedFieldValue.ReplaceAllString(message, `$1 value: <redacted>`)
	if len(message) <= maxHelmErrorLength {
		return message
	}
	n := maxHelmErrorLength
	for n > 0 && !utf8.RuneStart(message[n]) {
		n--
	}
	return message[:n] + "..."
}

// patchErrorStatus updates the addon's status to indicate an error occurred, and keeps a summary of the error as the
// release's description until helm deploys it again.
func (r *AddonController) patchErrorStatus(ctx context.Context, addon *v1.Addon, err error) error {
	klog.Errorf("patch Error Status: %v", err)
	originalAddon := client.MergeFrom(addon.DeepCopy())
	addon.Status.Phase = v1.AddonError
	if addon.Status.AddonSourceStatus.HelmRepositoryStatus == nil {
		addon.Status.AddonSourceStatus.HelmRepositoryStatus = &v1.HelmRepositoryStatus{}
	}
	addon.Status.AddonSourceStatus.HelmRepositoryStatus.Description = helmErrorSummary(err.Error())
	patchErr := r.Status().Patch(ctx, addon, originalAddon)
	if patchErr != nil {
		klog.Errorf("Addon Failed : %v", err)
		return patchErr
	}
	return err
}

// getter retrieves or creates a REST client getter for the specified cluster.
func (r *AddonController) getter(ctx context.Context, addon *v1.Addon) (*RESTClientGetter, error) {
	return r.clustersGetter.get(ctx, addon.Spec.Cluster, r.getCluster)
}

// getCluster retrieves the REST configuration for a cluster.
func (r *AddonController) getCluster(ctx context.Context, cluster *corev1.ObjectReference) (*rest.Config, error) {
	c, err := getAdminCluster(ctx, r.Client, cluster.Name)
	if err != nil {
		return nil, err
	}
	cert := c.Status.ControlPlaneStatus
	_, restCfg, err := commonclient.NewClientSet(fmt.Sprintf("https://%s", c.Name),
		cert.CertData, cert.KeyData, cert.CAData, true, commonclient.WithServerName(v1.GetApiserverServerName(c)))
	if err != nil {
		return nil, err
	}
	restCfg.Insecure = true
	return restCfg, err
}

const (
	robustAddonPrefix           = "primus-robust"
	annotationRobustEndpoint    = "primus-safe.amd.com/robust-api-endpoint"
	annotationRobustTokenSecret = "primus-safe.amd.com/robust-service-token-secret"
	// The primus-robust chart serves the Robust API from the "robust-api"
	// Service on port 8085: a standalone robust-api Deployment, or
	// robust-manager's compatibility Service when that is enabled. Its
	// robust-analyzer runs as a worker and answers every API route with 404.
	defaultRobustAPIService = "robust-api"
	defaultRobustAPIPort    = "8085"
)

// registerRobustEndpointIfApplicable annotates the Cluster CR with the
// robust-api endpoint when a primus-robust addon is installed, but only
// when the annotation is not already set.
//
// Why respect an existing annotation:
//
// The endpoint we can infer from the addon is a ClusterIP Service DNS name
// that only resolves *inside* the data cluster. For a typical deployment
// (SaFE management cluster dialing the data cluster's robust-analyzer) the
// operator needs to override it with a NodePort / LoadBalancer / Ingress
// address. Anyone overriding the annotation by hand expected it to stick;
// unconditionally patching it back to the in-cluster DNS was the reason
// operators kept seeing dial-tcp failures after a reconcile.
func (r *AddonController) registerRobustEndpointIfApplicable(ctx context.Context, addon *v1.Addon) {
	templateName := ""
	if addon.Spec.AddonSource.HelmRepository != nil {
		templateName = addon.Spec.AddonSource.HelmRepository.ReleaseName
	}
	if templateName == "" {
		templateName = addon.Name
	}
	if !strings.HasPrefix(templateName, robustAddonPrefix) {
		return
	}

	clusterRef := addon.Spec.Cluster
	if clusterRef == nil {
		return
	}

	cluster := &v1.Cluster{}
	if err := r.Get(ctx, types.NamespacedName{Name: clusterRef.Name}, cluster); err != nil {
		klog.Warningf("[addon] failed to get cluster %s for robust endpoint registration: %v", clusterRef.Name, err)
		return
	}

	ns := "primus-robust"
	if addon.Spec.AddonSource.HelmRepository != nil && addon.Spec.AddonSource.HelmRepository.Namespace != "" {
		ns = addon.Spec.AddonSource.HelmRepository.Namespace
	}
	endpoint := fmt.Sprintf("http://%s.%s.svc:%s", defaultRobustAPIService, ns, defaultRobustAPIPort)

	if cluster.Annotations == nil {
		cluster.Annotations = make(map[string]string)
	}
	// Never overwrite an existing annotation; operators use this value to
	// point the management plane at a NodePort / Ingress that is reachable
	// across cluster boundaries. We only fill in a first-install default.
	if existing, ok := cluster.Annotations[annotationRobustEndpoint]; ok && existing != "" {
		// "none" keeps the cluster off robust-api: its data source is
		// dataplane-api's, which DataplaneGrafanaReconciler writes.
		if r.grafanaSyncer != nil && !robustclient.EndpointOptsOut(existing) {
			r.grafanaSyncer.SyncClusterDatasources(ctx, clusterRef.Name, existing, cluster.Annotations[annotationRobustTokenSecret])
		}
		return
	}

	originalCluster := client.MergeFrom(cluster.DeepCopy())
	cluster.Annotations[annotationRobustEndpoint] = endpoint
	if err := r.Patch(ctx, cluster, originalCluster); err != nil {
		klog.Warningf("[addon] failed to annotate cluster %s with robust endpoint: %v", clusterRef.Name, err)
		return
	}
	klog.Infof("[addon] registered robust-api endpoint for cluster %s: %s", clusterRef.Name, endpoint)

	if r.grafanaSyncer != nil {
		r.grafanaSyncer.SyncClusterDatasources(ctx, clusterRef.Name, endpoint, cluster.Annotations[annotationRobustTokenSecret])
	}
}

// cleanupRobustGrafanaDatasources removes Grafana datasources when a robust addon is deleted.
func (r *AddonController) cleanupRobustGrafanaDatasources(ctx context.Context, addon *v1.Addon) {
	if r.grafanaSyncer == nil {
		return
	}
	templateName := ""
	if addon.Spec.AddonSource.HelmRepository != nil {
		templateName = addon.Spec.AddonSource.HelmRepository.ReleaseName
	}
	if templateName == "" {
		templateName = addon.Name
	}
	if !strings.HasPrefix(templateName, robustAddonPrefix) {
		return
	}
	if addon.Spec.Cluster == nil {
		return
	}
	r.grafanaSyncer.RemoveClusterDatasources(ctx, addon.Spec.Cluster.Name)
}

// configureHelmClient configures the Helm client with registry and getter settings.
func (r *AddonController) configureHelmClient(ctx context.Context, actionConfig *action.Configuration, settings *cli.EnvSettings, addon *v1.Addon) error {
	var err error
	actionConfig.RegistryClient, err = newDefaultRegistryClient(addon.Spec.AddonSource.HelmRepository.PlainHTTP, settings)
	if err != nil {
		return err
	}
	getter, err := r.getter(ctx, addon)
	if err != nil {
		return err
	}

	releaseNamespace := GetReleaseNamespace(addon)
	if err = actionConfig.Init(getter.WithNamespace(releaseNamespace), releaseNamespace, helmDriver, klog.Infof); err != nil {
		return fmt.Errorf("helm initializ action failed %s", err)
	}
	settings.KubeInsecureSkipTLSVerify = true
	return nil
}
