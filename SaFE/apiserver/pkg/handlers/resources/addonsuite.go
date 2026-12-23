/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/gin-gonic/gin"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/timeutil"
)

// ListAddonSuite lists the AddonSuites, optionally those that select one cluster.
func (h *Handler) ListAddonSuite(c *gin.Context) {
	handle(c, h.listAddonSuite)
}

// GetAddonSuite returns one AddonSuite with the progress of every service on every selected cluster.
func (h *Handler) GetAddonSuite(c *gin.Context) {
	handle(c, h.getAddonSuite)
}

// RetryAddonSuite makes the failed services of a suite on one cluster wait again.
func (h *Handler) RetryAddonSuite(c *gin.Context) {
	handle(c, h.retryAddonSuite)
}

func (h *Handler) listAddonSuite(c *gin.Context) (interface{}, error) {
	if err := h.authorizeKind(c, v1.AddonSuiteKind, "", v1.ListVerb); err != nil {
		return nil, err
	}
	suites := &v1.AddonSuiteList{}
	if err := h.List(c.Request.Context(), suites); err != nil {
		return nil, err
	}
	sort.Slice(suites.Items, func(i, j int) bool { return suites.Items[i].Name < suites.Items[j].Name })
	cluster := c.Query("cluster")
	var clusterObj *v1.Cluster
	if cluster != "" {
		clusterObj = &v1.Cluster{}
		if err := h.Get(c.Request.Context(), client.ObjectKey{Name: cluster}, clusterObj); apierrors.IsNotFound(err) {
			clusterObj = nil
		} else if err != nil {
			return nil, err
		}
	}
	result := view.ListAddonSuiteResponse{Items: []view.AddonSuiteItem{}}
	for i := range suites.Items {
		suite := &suites.Items[i]
		if cluster != "" && !suiteSelects(suite, cluster, clusterObj) {
			continue
		}
		result.Items = append(result.Items, cvtToAddonSuiteItem(suite, cluster))
	}
	result.TotalCount = len(result.Items)
	return result, nil
}

func (h *Handler) getAddonSuite(c *gin.Context) (interface{}, error) {
	name := c.GetString(common.Name)
	if err := h.authorizeKind(c, v1.AddonSuiteKind, name, v1.GetVerb); err != nil {
		return nil, err
	}
	suite := &v1.AddonSuite{}
	if err := h.Get(c.Request.Context(), client.ObjectKey{Name: name}, suite); err != nil {
		return nil, err
	}
	if !h.canReadAddonValues(c) {
		hideHelmErrors(suite)
	}
	return cvtToAddonSuiteResponse(suite, c.Query("cluster")), nil
}

// hiddenHelmError stands for a message that quotes Helm.
const hiddenHelmError = "the error is shown to system administrators"

// hideHelmErrors replaces the messages of a suite that quote Helm or the rendered values, which may
// hold credentials: those of the services, and those of the clusters and the suite that repeat them.
func hideHelmErrors(suite *v1.AddonSuite) {
	for i := range suite.Status.Clusters {
		cluster := &suite.Status.Clusters[i]
		for j := range cluster.Services {
			s := &cluster.Services[j]
			if s.Message == "" || s.Reason != v1.SuiteServiceHelmFailed && s.Reason != v1.SuiteServiceInvalidValues {
				continue
			}
			cluster.Message = strings.ReplaceAll(cluster.Message, s.Message, hiddenHelmError)
			for k := range suite.Status.Conditions {
				cond := &suite.Status.Conditions[k]
				cond.Message = strings.ReplaceAll(cond.Message, s.Message, hiddenHelmError)
			}
			s.Message = hiddenHelmError
		}
	}
}

// retryAddonSuite sets the suite's retry annotation to the cluster; the controller picks it up and removes it.
func (h *Handler) retryAddonSuite(c *gin.Context) (interface{}, error) {
	ctx := c.Request.Context()
	name := c.GetString(common.Name)
	if err := h.authorizeKind(c, v1.AddonSuiteKind, name, v1.UpdateVerb); err != nil {
		return nil, err
	}
	suite := &v1.AddonSuite{}
	if err := h.Get(ctx, client.ObjectKey{Name: name}, suite); err != nil {
		return nil, err
	}
	req := &view.RetryAddonSuiteRequest{}
	if body, err := apiutils.ParseRequestBody(c.Request, req); err != nil {
		klog.ErrorS(err, "failed to parse request", "body", string(body))
		return nil, err
	}
	if req.Cluster == "" {
		return nil, commonerrors.NewBadRequest("cluster is required")
	}
	if suite.Spec.Paused {
		// The controller skips a paused suite, so the retry would wait there and hold off every other cluster's.
		return nil, commonerrors.NewConflict(fmt.Sprintf("AddonSuite %s is paused; resume it before retrying", suite.Name))
	}
	progress := suiteCluster(suite, req.Cluster)
	if progress == nil {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("AddonSuite %s does not select cluster %s", suite.Name, req.Cluster))
	}
	if pending := v1.GetAnnotation(suite, v1.AddonSuiteRetryAnnotation); pending != "" {
		return nil, commonerrors.NewConflict(fmt.Sprintf("a retry of cluster %s is already waiting to be picked up", pending))
	}
	if progress.Phase != v1.SuiteClusterFailed {
		// A cluster that is not ready is Pending with the service states it had: the controller does not read the
		// retry there, and removes it.
		return nil, commonerrors.NewConflict(fmt.Sprintf("AddonSuite %s is %s on cluster %s, not Failed; "+
			"a retry applies to a failed cluster", suite.Name, progress.Phase, req.Cluster))
	}
	if !slices.ContainsFunc(progress.Services, retryable) {
		return nil, commonerrors.NewConflict(fmt.Sprintf("AddonSuite %s has no service on cluster %s that timed out; "+
			"other failures clear by themselves once their cause is gone", suite.Name, req.Cluster))
	}
	// The lock keeps a retry for another cluster, requested at the same time, from being overwritten.
	patch := client.MergeFromWithOptions(suite.DeepCopy(), client.MergeFromWithOptimisticLock{})
	v1.SetAnnotation(suite, v1.AddonSuiteRetryAnnotation, req.Cluster)
	if err := h.Patch(ctx, suite, patch); apierrors.IsConflict(err) {
		return nil, commonerrors.NewConflict(fmt.Sprintf("AddonSuite %s changed while the retry was requested; try again", suite.Name))
	} else if err != nil {
		return nil, err
	}
	klog.Infof("retry of AddonSuite %s on cluster %s requested by user %s", suite.Name, req.Cluster, c.GetString(common.UserId))
	return nil, nil
}

// retryable reports whether a retry acts on the service: one that timed out. A failure without a reason was written
// before the controller recorded reasons.
func retryable(s v1.SuiteServiceStatus) bool {
	return s.Phase == v1.SuiteServiceFailed && (s.Reason == v1.SuiteServiceTimeout || s.Reason == "")
}

// suiteCluster returns the progress the suite reports for a cluster, or nil.
func suiteCluster(suite *v1.AddonSuite, cluster string) *v1.SuiteClusterStatus {
	for i := range suite.Status.Clusters {
		if suite.Status.Clusters[i].Name == cluster {
			return &suite.Status.Clusters[i]
		}
	}
	return nil
}

// suiteSelects reports whether the suite selects a cluster: it reports progress there, or names it or its labels
// match the suite's selector and it has not reported yet. clusterObj is nil when the Cluster does not exist.
func suiteSelects(suite *v1.AddonSuite, cluster string, clusterObj *v1.Cluster) bool {
	if suiteCluster(suite, cluster) != nil || slices.Contains(suite.Spec.Clusters.Names, cluster) {
		return true
	}
	if suite.Spec.Clusters.Selector == nil || clusterObj == nil {
		return false
	}
	// The webhook refuses an invalid selector; one that got in anyway selects nothing in a listing.
	selected, err := suite.Spec.Clusters.Selects(cluster, clusterObj.Labels)
	return err == nil && selected
}

func suiteReady(suite *v1.AddonSuite) bool {
	return meta.IsStatusConditionTrue(suite.Status.Conditions, v1.AddonSuiteConditionReady)
}

func cvtToAddonSuiteItem(suite *v1.AddonSuite, cluster string) view.AddonSuiteItem {
	item := view.AddonSuiteItem{
		Name:          suite.Name,
		Namespace:     suite.Spec.TargetNamespace(),
		Paused:        suite.Spec.Paused,
		Ready:         suiteReady(suite),
		Services:      make([]string, 0, len(suite.Spec.Services)),
		ClusterPhases: map[string]int{},
		CreationTime:  timeutil.FormatRFC3339(suite.CreationTimestamp.Time),
	}
	for i := range suite.Spec.Services {
		item.Services = append(item.Services, suite.Spec.Services[i].Name)
	}
	for i := range suite.Status.Clusters {
		cs := &suite.Status.Clusters[i]
		if cluster != "" && cs.Name != cluster {
			continue
		}
		item.ClusterCount++
		item.ClusterPhases[string(cs.Phase)]++
	}
	return item
}

func cvtToAddonSuiteResponse(suite *v1.AddonSuite, cluster string) view.AddonSuiteResponse {
	result := view.AddonSuiteResponse{
		Name:            suite.Name,
		Namespace:       suite.Spec.TargetNamespace(),
		Paused:          suite.Spec.Paused,
		Ready:           suiteReady(suite),
		CreationTime:    timeutil.FormatRFC3339(suite.CreationTimestamp.Time),
		ClusterSelector: suite.Spec.Clusters,
		Services:        make([]view.AddonSuiteService, 0, len(suite.Spec.Services)),
		Clusters:        []view.AddonSuiteCluster{},
		Conditions:      make([]view.AddonSuiteCondition, 0, len(suite.Status.Conditions)),
	}
	for i := range suite.Spec.Services {
		s := &suite.Spec.Services[i]
		result.Services = append(result.Services, view.AddonSuiteService{
			Name:      s.Name,
			Namespace: suite.Spec.ServiceNamespace(s),
			Chart:     view.AddonSuiteChart{URL: s.Chart.URL, Version: s.Chart.Version},
			DependsOn: append([]string{}, s.DependsOn...),
			Enabled:   s.IsEnabled(),
		})
	}
	retry := v1.GetAnnotation(suite, v1.AddonSuiteRetryAnnotation)
	for i := range suite.Status.Clusters {
		cs := &suite.Status.Clusters[i]
		if cluster != "" && cs.Name != cluster {
			continue
		}
		out := view.AddonSuiteCluster{Name: cs.Name, Phase: string(cs.Phase), Message: cs.Message,
			RetryPending: retry == cs.Name, Services: make([]view.AddonSuiteServiceProgress, 0, len(cs.Services))}
		for _, s := range cs.Services {
			p := view.AddonSuiteServiceProgress{Name: s.Name, Phase: string(s.Phase), Addon: s.Addon, Version: s.Version,
				Healthy: s.Healthy, Reason: string(s.Reason), Message: s.Message}
			if s.StartedAt != nil {
				p.StartedAt = timeutil.FormatRFC3339(s.StartedAt.Time)
			}
			if s.FinishedAt != nil {
				p.FinishedAt = timeutil.FormatRFC3339(s.FinishedAt.Time)
			}
			out.Services = append(out.Services, p)
		}
		result.Clusters = append(result.Clusters, out)
	}
	for _, cond := range suite.Status.Conditions {
		result.Conditions = append(result.Conditions, view.AddonSuiteCondition{Type: cond.Type, Status: string(cond.Status),
			Reason: cond.Reason, Message: cond.Message, LastTransitionTime: timeutil.FormatRFC3339(cond.LastTransitionTime.Time)})
	}
	return result
}
