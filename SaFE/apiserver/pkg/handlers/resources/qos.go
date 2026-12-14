/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"fmt"
	"sort"

	"github.com/gin-gonic/gin"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
)

// ListQos returns every default ceiling. System administrators only.
func (h *Handler) ListQos(c *gin.Context) {
	handle(c, h.listQos)
}

// GetQos returns one workspace ceiling. The name is the workspace id.
func (h *Handler) GetQos(c *gin.Context) {
	handle(c, h.getQos)
}

// CreateQos is refused: the Qos no longer applies.
func (h *Handler) CreateQos(c *gin.Context) {
	handle(c, h.writeQos)
}

// UpdateQos is refused: the Qos no longer applies.
func (h *Handler) UpdateQos(c *gin.Context) {
	handle(c, h.writeQos)
}

// DeleteQos is refused: the Qos no longer applies.
func (h *Handler) DeleteQos(c *gin.Context) {
	handle(c, h.writeQos)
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
		items = append(items, view.NewQosResponse(&list.Items[i]))
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	return &view.ListQosResponse{Items: items, PolicyMaxRuntime: true}, nil
}

func (h *Handler) getQos(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	qos, err := h.getQosObject(c, c.GetString(common.Name))
	if err != nil {
		return nil, err
	}
	return view.NewQosResponse(qos), nil
}

func (h *Handler) writeQos(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	return nil, errQosRetired
}

// errQosRetired refuses writes of the Qos and the users' own Qos, which no longer apply.
var errQosRetired = commonerrors.NewBadRequest("the Qos no longer applies; set quotas through the tiers and " +
	"the member policies of the workspace (/api/v1/workspaces/:name/member-policies)")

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
