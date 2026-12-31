/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/gin-gonic/gin"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/alerting"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
)

// ListNotificationTemplate lists the templates.
func (h *Handler) ListNotificationTemplate(c *gin.Context) { handle(c, h.listNotificationTemplate) }

// GetNotificationTemplate returns one template.
func (h *Handler) GetNotificationTemplate(c *gin.Context) { handle(c, h.getNotificationTemplate) }

// CreateNotificationTemplate creates a template.
func (h *Handler) CreateNotificationTemplate(c *gin.Context) { handle(c, h.createNotificationTemplate) }

// UpdateNotificationTemplate replaces a template.
func (h *Handler) UpdateNotificationTemplate(c *gin.Context) { handle(c, h.updateNotificationTemplate) }

// DeleteNotificationTemplate deletes a template no channel or rule uses.
func (h *Handler) DeleteNotificationTemplate(c *gin.Context) { handle(c, h.deleteNotificationTemplate) }

// PreviewNotificationTemplate renders a template that is not saved.
func (h *Handler) PreviewNotificationTemplate(c *gin.Context) {
	handle(c, h.previewNotificationTemplate)
}

// templateReferences are the channels whose default the template is and the rules that use it.
func (h *Handler) templateReferences(ctx context.Context, name string) ([]string, error) {
	channels := &v1.NotificationChannelList{}
	if err := h.List(ctx, channels); err != nil {
		return nil, err
	}
	rules, faultRules := &v1.AlertRuleList{}, &v1.FaultRuleList{}
	if err := errors.Join(h.List(ctx, rules), h.List(ctx, faultRules)); err != nil {
		return nil, err
	}
	refs := []string{}
	for i := range channels.Items {
		if channels.Items[i].Spec.DefaultTemplate == name {
			refs = append(refs, channels.Items[i].Name)
		}
	}
	for i := range rules.Items {
		if n := rules.Items[i].Spec.Notification; n != nil && n.Template == name {
			refs = append(refs, rules.Items[i].Name)
		}
	}
	for i := range faultRules.Items {
		if n := faultRules.Items[i].Spec.Notification; n != nil && n.Template == name {
			refs = append(refs, faultRules.Items[i].Name)
		}
	}
	sort.Strings(refs)
	return refs, nil
}

// listNotificationTemplate pages the templates by name, filtered by channel type, with their references.
func (h *Handler) listNotificationTemplate(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdminRead(c); err != nil {
		return nil, err
	}
	limit, offset, err := page(c)
	if err != nil {
		return nil, err
	}
	ctx := c.Request.Context()
	templates := &v1.NotificationTemplateList{}
	if err := h.List(ctx, templates); err != nil {
		return nil, err
	}
	var selected []*v1.NotificationTemplate
	for i := range templates.Items {
		t := &templates.Items[i]
		if ct := c.Query("channelType"); ct != "" && string(t.Spec.ChannelType) != ct {
			continue
		}
		selected = append(selected, t)
	}
	sort.Slice(selected, func(i, j int) bool { return selected[i].Name < selected[j].Name })
	// The references, which read every channel and rule, are found for the page only.
	start, end := pageOf(len(selected), limit, offset)
	items := []view.NotificationTemplateItem{}
	for _, t := range selected[start:end] {
		item, err := h.cvtToNotificationTemplateItem(ctx, t)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return view.ListNotificationTemplateResponse{TotalCount: len(selected), Items: items}, nil
}

// getNotificationTemplate returns one template with its references.
func (h *Handler) getNotificationTemplate(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdminRead(c); err != nil {
		return nil, err
	}
	t, err := h.notificationTemplate(c)
	if err != nil {
		return nil, err
	}
	return h.cvtToNotificationTemplateItem(c.Request.Context(), t)
}

// notificationTemplate is the template the path names.
func (h *Handler) notificationTemplate(c *gin.Context) (*v1.NotificationTemplate, error) {
	name := c.GetString(common.Name)
	t := &v1.NotificationTemplate{}
	if err := h.Get(c.Request.Context(), client.ObjectKey{Name: name}, t); err != nil {
		return nil, notFound(err, v1.NotificationTemplateKind, name)
	}
	return t, nil
}

// parseTemplateRequest reads a template request; the format is text when left out.
func parseTemplateRequest(c *gin.Context) (*view.NotificationTemplateRequest, error) {
	req := &view.NotificationTemplateRequest{}
	if body, err := apiutils.ParseRequestBody(c.Request, req); err != nil {
		klog.ErrorS(err, "failed to parse request", "body", string(body))
		return nil, err
	}
	if req.Format == "" {
		req.Format = v1.NotificationTemplateText
	}
	return req, nil
}

// createNotificationTemplate creates a template; the webhook renders it from the samples first.
func (h *Handler) createNotificationTemplate(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	req, err := parseTemplateRequest(c)
	if err != nil {
		return nil, err
	}
	if req.Name == "" {
		return nil, commonerrors.NewBadRequest("name is required")
	}
	t := &v1.NotificationTemplate{ObjectMeta: metav1.ObjectMeta{Name: req.Name},
		Spec: v1.NotificationTemplateSpec{ChannelType: req.ChannelType, Format: req.Format, Body: req.Body}}
	if err := h.Create(c.Request.Context(), t); err != nil {
		return nil, err
	}
	return h.cvtToNotificationTemplateItem(c.Request.Context(), t)
}

// updateNotificationTemplate replaces a template's format and body; its channel type cannot change.
func (h *Handler) updateNotificationTemplate(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	t, err := h.notificationTemplate(c)
	if err != nil {
		return nil, err
	}
	req, err := parseTemplateRequest(c)
	if err != nil {
		return nil, err
	}
	if req.Name != "" && req.Name != t.Name {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("the body names template %s, the path %s", req.Name, t.Name))
	}
	if req.ChannelType != t.Spec.ChannelType {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("channelType cannot change from %s to %s; create another template",
			t.Spec.ChannelType, req.ChannelType))
	}
	t.Spec.Format, t.Spec.Body = req.Format, req.Body
	if req.ResourceVersion != "" {
		t.ResourceVersion = req.ResourceVersion
	}
	if err := h.Update(c.Request.Context(), t); err != nil {
		return nil, err
	}
	return h.cvtToNotificationTemplateItem(c.Request.Context(), t)
}

// deleteNotificationTemplate deletes a template no channel or rule uses.
func (h *Handler) deleteNotificationTemplate(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	name := c.GetString(common.Name)
	ctx := c.Request.Context()
	refs, err := h.templateReferences(ctx, name)
	if err != nil {
		return nil, err
	}
	if len(refs) > 0 {
		return nil, referencedError(v1.NotificationTemplateKind, name, refs)
	}
	if err := h.Delete(ctx, &v1.NotificationTemplate{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
		return nil, notFound(err, v1.NotificationTemplateKind, name)
	}
	return nil, nil
}

// previewNotificationTemplate renders a template from the sample alert, with the fields the request gives replaced.
func (h *Handler) previewNotificationTemplate(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	req := &view.PreviewNotificationTemplateRequest{}
	if body, err := apiutils.ParseRequestBody(c.Request, req); err != nil {
		klog.ErrorS(err, "failed to parse request", "body", string(body))
		return nil, err
	}
	format := req.Format
	if format == "" {
		format = v1.NotificationTemplateText
	}
	rendered, err := alerting.Render(format, req.Body, previewData(req.Alert))
	resp := view.PreviewNotificationTemplateResponse{Rendered: rendered, Valid: err == nil, Errors: []string{}}
	if err != nil {
		resp.Errors = append(resp.Errors, err.Error())
	}
	return resp, nil
}

// previewData is the sample alert with the given fields replaced; the title and colour follow the state and severity.
func previewData(fields map[string]string) alerting.TemplateData {
	data := alerting.SampleData()
	for k, v := range fields {
		switch k {
		case "state", "status":
			data.Status = v
		case "severity":
			data.Severity = v
		case "alertName", "rule":
			data.AlertName = v
		case "cluster":
			data.Cluster = v
		case "nodeName":
			data.NodeName = v
		case "workloadId":
			data.WorkloadID = v
		case "component":
			data.Component = v
		case "message":
			data.Message = v
		}
	}
	data.Title = alerting.Title(data.AlertName, data.Status)
	data.SeverityColor = alerting.SeverityColor(data.Severity, data.Status)
	return data
}

// cvtToNotificationTemplateItem is a template as the API shows it, with the channels and rules that use it.
func (h *Handler) cvtToNotificationTemplateItem(ctx context.Context, t *v1.NotificationTemplate) (view.NotificationTemplateItem, error) {
	item := view.NotificationTemplateItem{
		NotificationTemplateRequest: view.NotificationTemplateRequest{Name: t.Name, ChannelType: t.Spec.ChannelType,
			Format: t.Spec.Format, Body: t.Spec.Body, ResourceVersion: t.ResourceVersion},
		CreationTime: formatTime(t.CreationTimestamp.Time),
	}
	refs, err := h.templateReferences(ctx, t.Name)
	item.References = refs
	return item, err
}
