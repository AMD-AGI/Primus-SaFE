/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/gin-gonic/gin"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/version"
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

// CreateAddon handles the creation of a new addon resource.
// It authorizes the request, parses the request body, generates an addon object,
// and creates it in the k8s cluster. Returns the created addon ID on success.
func (h *Handler) CreateAddon(c *gin.Context) {
	handle(c, h.createAddon)
}

// ListAddon handles listing all addon resources.
// Retrieves all addons and returns them in a sorted list with basic information.
func (h *Handler) ListAddon(c *gin.Context) {
	handle(c, h.listAddon)
}

// GetAddon retrieves detailed information about a specific addon.
// Returns comprehensive addon details including configuration and status.
func (h *Handler) GetAddon(c *gin.Context) {
	handle(c, h.getAddon)
}

// DeleteAddon handles the deletion of an addon resource.
// It performs authorization checks and deletes the addon from the cluster.
func (h *Handler) DeleteAddon(c *gin.Context) {
	handle(c, h.deleteAddon)
}

// PatchAddon handles partial updates to an addon resource.
// Authorizes the request, parses update parameters, and applies changes to the specified addon.
func (h *Handler) PatchAddon(c *gin.Context) {
	handle(c, h.patchAddon)
}

// createAddon implements the addon creation logic.
// Authorizes the request, parses the creation request, generates an addon object,
// and persists it in the k8s cluster. The reply, which the audit record keeps, has no Helm values.
func (h *Handler) createAddon(c *gin.Context) (interface{}, error) {
	if err := h.accessController.Authorize(authority.AccessInput{
		Context:      c.Request.Context(),
		ResourceKind: v1.AddonKind,
		Verb:         v1.CreateVerb,
		UserId:       c.GetString(common.UserId),
	}); err != nil {
		return nil, err
	}

	req := &view.CreateAddonRequestBody{}
	body, err := apiutils.ParseRequestBody(c.Request, req)
	if err != nil {
		klog.ErrorS(err, "failed to parse request")
		return nil, err
	}
	addon, err := h.generateAddon(c, req, body)
	if err != nil {
		klog.ErrorS(err, "failed to generate addon")
		return nil, err
	}

	if err = h.Create(c.Request.Context(), addon); err != nil {
		klog.ErrorS(err, "failed to create addon")
		return nil, err
	}
	klog.Infof("created addon %s", addon.Name)
	return cvtToReadAddonResponse(addon, false), nil
}

// generateAddon converts the CreateAddonRequestBody into a v1.Addon object.
// This function requires an AddonTemplate and uses it to configure the Helm repository.
// Users can optionally override specific Helm configurations via namespace and values.
func (h *Handler) generateAddon(c *gin.Context, req *view.CreateAddonRequestBody, body []byte) (*v1.Addon, error) {
	ctx := c.Request.Context()
	// cicd
	// Validate template is provided
	if req.Template == "" {
		return nil, commonerrors.NewBadRequest("template is required")
	}

	// Get cluster from URL path parameter
	clusterName := c.GetString(common.Name)
	if clusterName == "" {
		return nil, commonerrors.NewBadRequest("cluster parameter is required in URL path")
	}

	// Validate cluster exists
	cluster, err := h.getAdminCluster(ctx, clusterName)
	if err != nil {
		return nil, err
	}

	// Get AddonTemplate (required)
	addonTemplate, err := h.getAdminAddonTemplate(ctx, req.Template)
	if err != nil {
		klog.ErrorS(err, "failed to get addon template", "template", req.Template)
		return nil, err
	}

	// Validate template type is Helm
	if addonTemplate.Spec.Type != v1.AddonTemplateHelm {
		return nil, commonerrors.NewBadRequest("only helm type addon templates are supported")
	}

	addonName := genAddonName(clusterName, req.Namespace, req.ReleaseName)

	// Create addon with basic info
	addon := &v1.Addon{
		ObjectMeta: metav1.ObjectMeta{
			Name: addonName,
			Labels: map[string]string{
				v1.DisplayNameLabel: req.ReleaseName,
				v1.UserIdLabel:      c.GetString(common.UserId),
			},
		},
		Spec: v1.AddonSpec{
			Cluster: &corev1.ObjectReference{
				APIVersion: cluster.APIVersion,
				Kind:       cluster.Kind,
				Name:       cluster.Name,
			},
		},
	}
	// Template labels are copied onto the Addon. Labels this Addon already sets stay.
	v1.InheritLabels(addon, addonTemplate)

	// Determine namespace - use request value or template default
	namespace := req.Namespace
	if namespace == "" {
		namespace = addonTemplate.Spec.HelmDefaultNamespace
	}

	// Determine values - use request value or template default
	values := req.Values
	if values == "" {
		values = addonTemplate.Spec.HelmDefaultValues
	}

	// Initialize Helm repository with template configuration
	addon.Spec.AddonSource.HelmRepository = &v1.HelmRepository{
		ReleaseName:  req.ReleaseName, // Use addon name as release name
		URL:          addonTemplate.Spec.URL,
		ChartVersion: addonTemplate.Spec.Version,
		Namespace:    namespace,
		Values:       values,
		PlainHTTP:    false,
		Template: &corev1.ObjectReference{
			APIVersion: "amd.com/v1",
			Kind:       v1.AddOnTemplateKind,
			Name:       addonTemplate.Name,
		},
	}

	// Add description if provided
	if req.Description != "" {
		v1.SetAnnotation(addon, v1.DescriptionAnnotation, req.Description)
	}

	// An Addon created on a template below the highest version that automatic upgrades would choose keeps it
	if v, ok := v1.AutoUpgradeVersion(addonTemplate); ok {
		higher, err := h.hasHigherTemplate(ctx, addonTemplate, v)
		if err != nil {
			return nil, err
		}
		if higher {
			v1.SetLabel(addon, v1.AddonAutoUpgradeLabel, "false")
		}
	}

	return addon, nil
}

// listAddon implements the addon listing logic.
// Retrieves the addons of the cluster in the path, optionally of one suite, sorted by name.
func (h *Handler) listAddon(c *gin.Context) (interface{}, error) {
	ctx := c.Request.Context()
	if err := h.authorizeKind(c, v1.AddonKind, "", v1.ListVerb); err != nil {
		return nil, err
	}
	opts := []client.ListOption{}
	if suite := c.Query("suite"); suite != "" {
		if errs := validation.IsValidLabelValue(suite); len(errs) > 0 {
			return nil, commonerrors.NewBadRequest(fmt.Sprintf("invalid suite %q: %s", suite, strings.Join(errs, "; ")))
		}
		opts = append(opts, client.MatchingLabels{v1.AddonSuiteLabel: suite})
	}
	addonList := &v1.AddonList{}
	if err := h.List(ctx, addonList, opts...); err != nil {
		return nil, err
	}

	result := view.ListAddonResponse{Items: []view.AddonResponseBody{}}
	sort.Slice(addonList.Items, func(i, j int) bool {
		return addonList.Items[i].Name < addonList.Items[j].Name
	})
	cluster := c.GetString(common.Name)
	withValues := h.canReadAddonValues(c)
	for i := range addonList.Items {
		if item := &addonList.Items[i]; cluster == "" || addonOnCluster(item, cluster) {
			result.Items = append(result.Items, cvtToReadAddonResponse(item, withValues))
		}
	}
	result.TotalCount = len(result.Items)
	return result, nil
}

// addonOnCluster reports whether an Addon is installed on the cluster.
func addonOnCluster(addon *v1.Addon, cluster string) bool {
	return addon.Spec.Cluster != nil && addon.Spec.Cluster.Name == cluster
}

// getAddon implements the logic for retrieving a single addon's detailed information.
// Gets the addon by ID and converts it to a detailed response format.
func (h *Handler) getAddon(c *gin.Context) (interface{}, error) {
	if err := h.authorizeKind(c, v1.AddonKind, c.Param(common.AddonName), v1.GetVerb); err != nil {
		return nil, err
	}
	addon, err := h.getClusterAddon(c)
	if err != nil {
		return nil, err
	}
	return cvtToReadAddonResponse(addon, h.canReadAddonValues(c)), nil
}

// canReadAddonValues reports whether the caller gets what Helm holds of an addon that may be a
// credential (cvtToReadAddonResponse): a system administrator with a credential that is not limited.
func (h *Handler) canReadAddonValues(c *gin.Context) bool {
	return authority.RefuseLimitedCredential(c) == nil && h.requireSystemAdminRead(c) == nil
}

// cvtToReadAddonResponse converts an addon for a user who reads it. Every user may read addons, and
// the Helm values, the notes and Helm's description of the release may hold credentials, so these
// are left out unless withValues is set.
func cvtToReadAddonResponse(addon *v1.Addon, withValues bool) view.AddonResponseBody {
	result := cvtToAddonResponseBody(addon)
	if !withValues {
		result.Values, result.Status.Values, result.Status.Notes, result.Status.Description = "", "", "", ""
	}
	return result
}

// getClusterAddon gets the Addon named in the path, as not found when it is on another cluster than the path's.
func (h *Handler) getClusterAddon(c *gin.Context) (*v1.Addon, error) {
	addon, err := h.getAdminAddon(c.Request.Context(), c.Param(common.AddonName))
	if err != nil {
		return nil, err
	}
	if cluster := c.GetString(common.Name); cluster != "" && !addonOnCluster(addon, cluster) {
		return nil, commonerrors.NewNotFoundWithMessage(fmt.Sprintf("addon %s is not on cluster %s", addon.Name, cluster))
	}
	return addon, nil
}

// refuseSuiteAddon refuses a change to an Addon an AddonSuite generated: the suite owns it, and would put back
// whatever is changed.
func refuseSuiteAddon(addon *v1.Addon) error {
	if suite := v1.GetLabel(addon, v1.AddonSuiteLabel); suite != "" {
		return commonerrors.NewForbidden(fmt.Sprintf("addon %s is managed by AddonSuite %s; change it through the suite", addon.Name, suite))
	}
	return nil
}

// deleteAddon handles the deletion of an addon resource.
// It performs authorization checks and deletes the addon from the cluster.
func (h *Handler) deleteAddon(c *gin.Context) (interface{}, error) {
	ctx := c.Request.Context()
	addon, err := h.getClusterAddon(c)
	if err != nil {
		klog.ErrorS(err, "failed to get admin addon")
		return nil, err
	}
	if err = h.accessController.Authorize(authority.AccessInput{
		Context:  c.Request.Context(),
		Resource: addon,
		Verb:     v1.DeleteVerb,
		UserId:   c.GetString(common.UserId),
	}); err != nil {
		return nil, err
	}
	if err = refuseSuiteAddon(addon); err != nil {
		return nil, err
	}

	if err = h.Delete(ctx, addon); err != nil {
		klog.ErrorS(err, "failed to delete addon")
		return nil, err
	}
	klog.Infof("deleted addon %s", addon.Name)
	return nil, nil
}

// patchAddon implements partial update logic for an addon.
// Parses the patch request and applies specified changes to the addon.
func (h *Handler) patchAddon(c *gin.Context) (interface{}, error) {
	ctx := c.Request.Context()
	addon, err := h.getClusterAddon(c)
	if err != nil {
		klog.ErrorS(err, "failed to get admin addon")
		return nil, err
	}
	if err = h.accessController.Authorize(authority.AccessInput{
		Context:  c.Request.Context(),
		Resource: addon,
		Verb:     v1.UpdateVerb,
		UserId:   c.GetString(common.UserId),
	}); err != nil {
		return nil, err
	}
	if err = refuseSuiteAddon(addon); err != nil {
		return nil, err
	}

	req := &view.PatchAddonRequest{}
	if _, err = apiutils.ParseRequestBody(c.Request, req); err != nil {
		klog.ErrorS(err, "failed to parse request")
		return nil, err
	}

	previous := ""
	if helm := addon.Spec.AddonSource.HelmRepository; helm != nil && helm.Template != nil {
		previous = helm.Template.Name
	}
	isChanged := h.updateAddon(addon, req)
	if !isChanged {
		return nil, nil
	}
	if err = h.markTemplateChoice(ctx, addon, previous); err != nil {
		return nil, err
	}
	return nil, h.Update(ctx, addon)
}

// markTemplateChoice records an explicit template change: an Addon moved to a template below the highest version that
// automatic upgrades would choose, or below its previous template of the same chart, has automatic template upgrades
// turned off; an Addon moved to any other template has them turned back on.
func (h *Handler) markTemplateChoice(ctx context.Context, addon *v1.Addon, previous string) error {
	helm := addon.Spec.AddonSource.HelmRepository
	if helm == nil || helm.Template == nil || helm.Template.Name == previous {
		return nil
	}
	to := &v1.AddonTemplate{}
	if err := h.Get(ctx, client.ObjectKey{Name: helm.Template.Name}, to); err != nil {
		return client.IgnoreNotFound(err)
	}
	toVersion, ok := v1.AutoUpgradeVersion(to)
	if !ok {
		return nil
	}
	downgrade, err := h.isDowngrade(ctx, previous, to, toVersion)
	if err != nil {
		return err
	}
	higher := false
	if !downgrade {
		if higher, err = h.hasHigherTemplate(ctx, to, toVersion); err != nil {
			return err
		}
	}
	if downgrade || higher {
		v1.SetLabel(addon, v1.AddonAutoUpgradeLabel, "false")
	} else {
		v1.RemoveLabel(addon, v1.AddonAutoUpgradeLabel)
	}
	return nil
}

// isDowngrade reports whether a template is of a lower version than the previous template of an Addon, when the
// previous template exists and installs the same chart.
func (h *Handler) isDowngrade(ctx context.Context, previous string, to *v1.AddonTemplate, toVersion *version.Version) (bool, error) {
	if previous == "" {
		return false, nil
	}
	from := &v1.AddonTemplate{}
	if err := h.Get(ctx, client.ObjectKey{Name: previous}, from); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if !v1.IsSameChart(from, to) {
		return false, nil
	}
	fromVersion, err := version.ParseSemantic(from.Spec.Version)
	if err != nil {
		return false, nil
	}
	return toVersion.LessThan(fromVersion), nil
}

// hasHigherTemplate reports whether the chart of a template has a version above it that automatic upgrades would
// move an Addon to.
func (h *Handler) hasHigherTemplate(ctx context.Context, template *v1.AddonTemplate, current *version.Version) (bool, error) {
	templates := &v1.AddonTemplateList{}
	if err := h.List(ctx, templates); err != nil {
		return false, err
	}
	for i := range templates.Items {
		t := &templates.Items[i]
		if t.Name == template.Name || !v1.IsSameChart(t, template) {
			continue
		}
		if v, ok := v1.AutoUpgradeVersion(t); ok && v1.IsUpgradeTarget(t, v, current) {
			return true, nil
		}
	}
	return false, nil
}

// updateAddon applies updates to an addon based on the patch request.
// Handles changes to description, template and Helm values.
func (h *Handler) updateAddon(addon *v1.Addon, req *view.PatchAddonRequest) bool {
	isChanged := false

	// Update description
	if req.Description != nil && *req.Description != "" && *req.Description != v1.GetDescription(addon) {
		v1.SetAnnotation(addon, v1.DescriptionAnnotation, *req.Description)
		isChanged = true
	}

	// Template is required, update it
	if req.Template != nil && *req.Template != "" && addon.Spec.AddonSource.HelmRepository != nil {
		if addon.Spec.AddonSource.HelmRepository.Template != nil {
			if *req.Template != addon.Spec.AddonSource.HelmRepository.Template.Name {
				addon.Spec.AddonSource.HelmRepository.Template.Name = *req.Template
				isChanged = true
			}
		}
	}

	// Update values
	if req.Values != nil && *req.Values != "" && addon.Spec.AddonSource.HelmRepository != nil {
		if *req.Values != addon.Spec.AddonSource.HelmRepository.Values {
			addon.Spec.AddonSource.HelmRepository.Values = *req.Values
			isChanged = true
		}
	}

	return isChanged
}

// getAdminAddon retrieves an addon resource by ID from the k8s cluster.
// Returns an error if the addon doesn't exist or the ID is empty.
func (h *Handler) getAdminAddon(ctx context.Context, addonId string) (*v1.Addon, error) {
	if addonId == "" {
		return nil, commonerrors.NewBadRequest("the addonId is empty")
	}
	addon := &v1.Addon{}
	err := h.Get(ctx, client.ObjectKey{Name: addonId}, addon)
	if err != nil {
		klog.ErrorS(err, "failed to get admin addon")
		return nil, err
	}
	return addon.DeepCopy(), nil
}

// cvtToAddonResponseBody converts an addon object to AddonResponseBody format.
// Used for get response.
func cvtToAddonResponseBody(addon *v1.Addon) view.AddonResponseBody {
	result := view.AddonResponseBody{
		Name:         addon.Name,
		CreationTime: timeutil.FormatRFC3339(addon.CreationTimestamp.Time),
		Phase:        addon.Status.Phase,
	}

	if addon.Status.Phase == "" {
		result.Phase = v1.AddonCreating
	}

	// Set cluster
	if addon.Spec.Cluster != nil {
		result.Cluster = addon.Spec.Cluster.Name
	}
	result.Description = v1.GetDescription(addon)

	// Set template and namespace/values from Helm repository
	if addon.Spec.AddonSource.HelmRepository != nil {
		helmRepo := addon.Spec.AddonSource.HelmRepository
		result.ReleaseName = helmRepo.ReleaseName
		if helmRepo.Template != nil {
			result.Template = helmRepo.Template.Name
		}
		result.Namespace = helmRepo.Namespace
		result.Values = helmRepo.Values
	}

	// Convert status information
	if addon.Status.AddonSourceStatus.HelmRepositoryStatus != nil {
		status := addon.Status.AddonSourceStatus.HelmRepositoryStatus
		result.Status = view.AddonStatus{
			FirstDeployed:   status.FirstDeployed,
			LastDeployed:    status.LastDeployed,
			Deleted:         &status.Deleted,
			Description:     status.Description,
			Status:          status.Status,
			Notes:           status.Notes,
			Version:         status.Version,
			ChartVersion:    status.ChartVersion,
			Values:          status.Values,
			PreviousVersion: status.PreviousVersion,
		}
	}
	if result.Suite = v1.GetLabel(addon, v1.AddonSuiteLabel); result.Suite != "" {
		result.Service = v1.GetLabel(addon, v1.AddonServiceLabel)
	}
	if cond := meta.FindStatusCondition(addon.Status.Conditions, v1.AddonConditionHealthy); cond != nil {
		health := &view.AddonHealth{Status: string(cond.Status), Reason: cond.Reason, Message: cond.Message,
			LastTransitionTime: timeutil.FormatRFC3339(cond.LastTransitionTime.Time)}
		if cond.ObservedGeneration != 0 && cond.ObservedGeneration != addon.Generation {
			// The probe saw an earlier generation: what it found may no longer hold. A condition that records no
			// generation is taken as current.
			health.Status = string(metav1.ConditionUnknown)
		}
		result.Health = health
	}

	return result
}

func genAddonName(cluster, namespace, releaseName string) string {
	if namespace == "" {
		return fmt.Sprintf("%s-%s-%s", cluster, "default", releaseName)
	}
	return fmt.Sprintf("%s-%s-%s", cluster, namespace, releaseName)
}
