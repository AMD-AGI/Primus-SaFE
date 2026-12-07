/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"fmt"
	"slices"
	"sort"

	"github.com/gin-gonic/gin"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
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
	result := view.ListAddonSuiteResponse{Items: []view.AddonSuiteItem{}}
	for i := range suites.Items {
		suite := &suites.Items[i]
		if cluster != "" && !suiteSelects(suite, cluster) {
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
	return cvtToAddonSuiteResponse(suite, c.Query("cluster")), nil
}

// retryAddonSuite sets the suite's retry annotation to the cluster; the controller picks it up and removes it.
func (h *Handler) retryAddonSuite(c *gin.Context) (interface{}, error) {
	ctx := c.Request.Context()
	name := c.GetString(common.Name)
	suite := &v1.AddonSuite{}
	if err := h.Get(ctx, client.ObjectKey{Name: name}, suite); err != nil {
		return nil, err
	}
	if err := h.accessController.Authorize(authority.AccessInput{
		Context:  ctx,
		Resource: suite,
		Verb:     v1.UpdateVerb,
		UserId:   c.GetString(common.UserId),
	}); err != nil {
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
	progress := suiteCluster(suite, req.Cluster)
	if progress == nil {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("AddonSuite %s does not select cluster %s", suite.Name, req.Cluster))
	}
	if pending := v1.GetAnnotation(suite, v1.AddonSuiteRetryAnnotation); pending != "" {
		return nil, commonerrors.NewConflict(fmt.Sprintf("a retry of cluster %s is already waiting to be picked up", pending))
	}
	if !slices.ContainsFunc(progress.Services, func(s v1.SuiteServiceStatus) bool { return s.Phase == v1.SuiteServiceFailed }) {
		return nil, commonerrors.NewConflict(fmt.Sprintf("AddonSuite %s has no failed service on cluster %s", suite.Name, req.Cluster))
	}
	patch := client.MergeFrom(suite.DeepCopy())
	v1.SetAnnotation(suite, v1.AddonSuiteRetryAnnotation, req.Cluster)
	if err := h.Patch(ctx, suite, patch); err != nil {
		return nil, err
	}
	klog.Infof("retry of AddonSuite %s on cluster %s requested by user %s", suite.Name, req.Cluster, c.GetString(common.UserId))
	return nil, nil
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

// suiteSelects reports whether the suite selects a cluster: it reports progress there, or names it and has not
// reported yet.
func suiteSelects(suite *v1.AddonSuite, cluster string) bool {
	return suiteCluster(suite, cluster) != nil || slices.Contains(suite.Spec.Clusters.Names, cluster)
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
				Healthy: s.Healthy, Message: s.Message}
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
