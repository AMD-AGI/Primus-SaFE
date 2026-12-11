/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"sort"

	"github.com/gin-gonic/gin"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonpolicy "github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
	commonqos "github.com/AMD-AIG-AIMA/SAFE/common/pkg/qos"
)

// ListQos returns every default ceiling. System administrators only.
func (h *Handler) ListQos(c *gin.Context) {
	handle(c, h.listQos)
}

// GetQos returns one workspace ceiling. The name is the workspace id.
func (h *Handler) GetQos(c *gin.Context) {
	handle(c, h.getQos)
}

// CreateQos creates one workspace ceiling. System administrators only.
func (h *Handler) CreateQos(c *gin.Context) {
	handle(c, h.createQos)
}

// UpdateQos replaces one workspace ceiling. A timeout or resource left out of the request is cleared.
func (h *Handler) UpdateQos(c *gin.Context) {
	handle(c, h.updateQos)
}

// DeleteQos removes one default ceiling. System administrators only.
func (h *Handler) DeleteQos(c *gin.Context) {
	handle(c, h.deleteQos)
}

func (h *Handler) listQos(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	list := &v1.QosList{}
	if err := h.List(c.Request.Context(), list); err != nil {
		return nil, err
	}
	items := make([]view.QosResponse, 0, len(list.Items))
	for i := range list.Items {
		item, err := h.qosResponse(c.Request.Context(), &list.Items[i])
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	return &view.ListQosResponse{Items: items, PolicyMaxRuntime: commonconfig.IsWorkloadPolicyMaxRuntimeEnable()}, nil
}

func (h *Handler) getQos(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	name := c.GetString(common.Name)
	qos, err := h.getQosObject(c, name)
	if err != nil {
		return nil, err
	}
	return h.qosResponse(c.Request.Context(), qos)
}

// readQosRequest checks the caller and normalizes one create or update body.
func (h *Handler) readQosRequest(c *gin.Context) (string, *view.PutQosRequest, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return "", nil, err
	}
	req := &view.PutQosRequest{}
	if _, err := apiutils.ParseRequestBody(c.Request, req); err != nil {
		return "", nil, err
	}
	req.MaxResources = view.NormalizeQosResources(req.MaxResources)
	if len(req.MaxRuntime) == 0 {
		req.MaxRuntime = nil
	}
	if err := view.ValidateQosLimits(req.MaxResources, req.MaxRuntime); err != nil {
		return "", nil, err
	}
	teams, err := view.NormalizeQosTeams(req.Teams)
	if err != nil {
		return "", nil, err
	}
	req.Teams = teams
	name := c.GetString(common.Name)
	if name == "" {
		return "", nil, commonerrors.NewBadRequest("qos name is required")
	}
	return name, req, nil
}

// applyQosSpec copies a request onto a Qos. Nil fields clear that dimension.
func applyQosSpec(qos *v1.Qos, req *view.PutQosRequest) {
	qos.Spec.MaxResources = req.MaxResources
	qos.Spec.MaxRuntime = req.MaxRuntime
	qos.Spec.Teams = req.Teams
}

func (h *Handler) createQos(c *gin.Context) (interface{}, error) {
	name, req, err := h.readQosRequest(c)
	if err != nil {
		return nil, err
	}
	existing := &v1.Qos{}
	err = h.Get(c.Request.Context(), client.ObjectKey{Name: name}, existing)
	if err == nil {
		return nil, commonerrors.NewConflict(fmt.Sprintf("qos %s already exists", name))
	}
	if !apierrors.IsNotFound(err) {
		return nil, err
	}
	if err = h.rejectQosRuntimeChange(c.Request.Context(), name, nil, req.MaxRuntime); err != nil {
		return nil, err
	}
	if err = h.rejectQosQuotaChange(c.Request.Context(), name, nil, req.MaxResources, req.Teams); err != nil {
		return nil, err
	}
	qos := &v1.Qos{ObjectMeta: metav1.ObjectMeta{Name: name}}
	applyQosSpec(qos, req)
	if err = h.Create(c.Request.Context(), qos); err != nil {
		return nil, err
	}
	return h.qosResponse(c.Request.Context(), qos)
}

func (h *Handler) updateQos(c *gin.Context) (interface{}, error) {
	name, req, err := h.readQosRequest(c)
	if err != nil {
		return nil, err
	}
	qos, err := h.getQosObject(c, name)
	if err != nil {
		return nil, err
	}
	if err = h.rejectQosRuntimeChange(c.Request.Context(), name, qos.Spec.MaxRuntime, req.MaxRuntime); err != nil {
		return nil, err
	}
	if err = h.rejectQosQuotaChange(c.Request.Context(), name, qos, req.MaxResources, req.Teams); err != nil {
		return nil, err
	}
	applyQosSpec(qos, req)
	if err = h.Update(c.Request.Context(), qos); err != nil {
		klog.ErrorS(err, "failed to update qos", "name", name)
		return nil, err
	}
	return h.qosResponse(c.Request.Context(), qos)
}

func (h *Handler) deleteQos(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	qos, err := h.getQosObject(c, c.GetString(common.Name))
	if err != nil {
		return nil, err
	}
	if err = h.rejectQosRuntimeChange(c.Request.Context(), qos.Name, qos.Spec.MaxRuntime, nil); err != nil {
		return nil, err
	}
	if err = h.rejectQosQuotaChange(c.Request.Context(), qos.Name, qos, nil, nil); err != nil {
		return nil, err
	}
	if err = h.Delete(c.Request.Context(), qos); err != nil {
		return nil, err
	}
	return nil, nil
}

// qosResponse is the API response of a Qos.
func (h *Handler) qosResponse(ctx context.Context, qos *v1.Qos) (view.QosResponse, error) {
	resp := view.NewQosResponse(qos)
	var err error
	if resp.MaxRuntimeFromPolicies, err = h.qosRuntimeFromPolicies(ctx, qos.Name, qos.Spec.MaxRuntime); err != nil {
		return resp, err
	}
	resp.ResourcesFromPolicies, err = h.quotaFromPolicies(ctx, qos.Name, nil, qos)
	return resp, err
}

// quotaFromPolicies reports whether the resource ceilings and team totals of a user in a
// workspace come from Policies, so the workspace's Qos and the user's own ceiling in it do not
// apply: the workspace's config is marked for phase b, or neither sets one, see
// policy.QuotaOf. user may be nil. A workspace that is gone has none.
func (h *Handler) quotaFromPolicies(ctx context.Context, workspace string, user *v1.User, qos *v1.Qos) (bool, error) {
	if err := h.Get(ctx, client.ObjectKey{Name: workspace}, &v1.Workspace{}); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	if !commonqos.HasLegacyQuota(user, qos, workspace) {
		return true, nil
	}
	e, err := commonpolicy.Load(ctx, h.Client, workspace)
	if err != nil {
		return false, err
	}
	return commonpolicy.QuotaMigrated(e), nil
}

// rejectQosQuotaChange refuses to change or delete the resource ceiling or team totals of a Qos,
// current is nil on create, once they come from Policies. The unchanged values are accepted, so
// the other fields stay editable.
func (h *Handler) rejectQosQuotaChange(ctx context.Context, name string, current *v1.Qos,
	maxResources *v1.ResourceCap, teams map[string]v1.TeamQosScope) error {
	var currentMax *v1.ResourceCap
	var currentTeams map[string]v1.TeamQosScope
	if current != nil {
		currentMax = view.NormalizeQosResources(current.Spec.MaxResources)
		currentTeams, _ = view.NormalizeQosTeams(current.Spec.Teams)
	}
	if reflect.DeepEqual(currentMax, maxResources) && reflect.DeepEqual(currentTeams, teams) {
		return nil
	}
	fromPolicies, err := h.quotaFromPolicies(ctx, name, nil, current)
	if err != nil || !fromPolicies {
		return err
	}
	return commonerrors.NewBadRequest(fmt.Sprintf("the resource ceilings of workspace %s are set through Policies now; "+
		"send the current maxResources and teams of the qos unchanged and set them through /api/v1/policies", name))
}

// qosRuntimeFromPolicies reports whether, with workload.policy_max_runtime_enable on, the timeout
// ceilings of the workspace a Qos is named after come from Policies, so its maxRuntime does not
// apply. The Qos keeps them while it sets one and the workspace's config does not hold them yet,
// see policy.ResolveRuntime. A Qos whose workspace is gone applies to nothing.
func (h *Handler) qosRuntimeFromPolicies(ctx context.Context, name string, maxRuntime map[string]int) (bool, error) {
	if !commonconfig.IsWorkloadPolicyMaxRuntimeEnable() {
		return false, nil
	}
	if err := h.Get(ctx, client.ObjectKey{Name: name}, &v1.Workspace{}); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	if !commonpolicy.HasRuntime(maxRuntime) {
		return true, nil
	}
	e, err := commonpolicy.Load(ctx, h.Client, name)
	if err != nil {
		return false, err
	}
	return commonpolicy.RuntimeMigrated(e), nil
}

// rejectQosRuntimeChange refuses to change or delete the maxRuntime of a Qos once the timeout
// ceilings of its workspace come from Policies. The unchanged value is accepted, so the other
// fields stay editable.
func (h *Handler) rejectQosRuntimeChange(ctx context.Context, name string, current, requested map[string]int) error {
	if maps.Equal(current, requested) {
		return nil
	}
	fromPolicies, err := h.qosRuntimeFromPolicies(ctx, name, current)
	if err != nil || !fromPolicies {
		return err
	}
	return commonerrors.NewBadRequest(fmt.Sprintf("the timeout ceilings of workspace %s are set through Policies now; "+
		"send the current maxRuntime of the qos unchanged and set them through /api/v1/policies", name))
}

// requireSystemAdmin rejects every caller that is not a system administrator.
func (h *Handler) requireSystemAdmin(c *gin.Context) error {
	return h.accessController.AuthorizeSystemAdmin(authority.AccessInput{
		Context: c.Request.Context(),
		UserId:  c.GetString(common.UserId),
	}, false)
}

func (h *Handler) getQosObject(c *gin.Context, name string) (*v1.Qos, error) {
	qos := &v1.Qos{}
	if err := h.Get(c.Request.Context(), client.ObjectKey{Name: name}, qos); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, commonerrors.NewNotFoundWithMessage(fmt.Sprintf("qos %s is not found", name))
		}
		return nil, err
	}
	return qos, nil
}
