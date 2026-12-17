/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"fmt"
	"sort"
	"time"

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

// States of a silence.
const (
	silencePending = "pending"
	silenceActive  = "active"
	silenceExpired = "expired"
)

// alertCenterNow is the alert center's clock.
var alertCenterNow = time.Now

// ListAlertSilence lists the silences.
func (h *Handler) ListAlertSilence(c *gin.Context) { handle(c, h.listAlertSilence) }

// CreateAlertSilence creates a silence, recording the signed-in user as its creator.
func (h *Handler) CreateAlertSilence(c *gin.Context) { handle(c, h.createAlertSilence) }

// ExpireAlertSilence ends a silence now and keeps it.
func (h *Handler) ExpireAlertSilence(c *gin.Context) { handle(c, h.expireAlertSilence) }

// DeleteAlertSilence deletes a silence.
func (h *Handler) DeleteAlertSilence(c *gin.Context) { handle(c, h.deleteAlertSilence) }

// silenceState is whether a silence is pending, active or expired at now.
func silenceState(s *v1.AlertSilence, now time.Time) string {
	switch {
	case now.Before(s.Spec.StartsAt.Time):
		return silencePending
	case now.Before(s.Spec.EndsAt.Time):
		return silenceActive
	default:
		return silenceExpired
	}
}

// listAlertSilence pages the silences, newest start first, filtered by state: every silence to a system administrator,
// and to a member those that act on an alert of the last seven days the member may see.
func (h *Handler) listAlertSilence(c *gin.Context) (interface{}, error) {
	viewer, err := h.alertViewer(c)
	if err != nil {
		return nil, err
	}
	limit, offset, err := page(c)
	if err != nil {
		return nil, err
	}
	state := c.Query("state")
	if state != "" && state != silencePending && state != silenceActive && state != silenceExpired {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("state %q is not pending, active or expired", state))
	}
	silences := &v1.AlertSilenceList{}
	if err := h.List(c.Request.Context(), silences); err != nil {
		return nil, err
	}
	sort.Slice(silences.Items, func(i, j int) bool {
		a, b := silences.Items[i].Spec.StartsAt.Time, silences.Items[j].Spec.StartsAt.Time
		if !a.Equal(b) {
			return a.After(b)
		}
		return silences.Items[i].Name < silences.Items[j].Name
	})
	var visible []alertRecord
	var unavailable []view.UnavailableCluster
	var truncated []string
	if !viewer.admin {
		res, err := h.collectAlerts(c.Request.Context(), &alertQuery{start: alertCenterNow().Add(-alertDefaultRange),
			end: alertCenterNow()}, viewer)
		if err != nil {
			return nil, err
		}
		visible, unavailable, truncated = res.records, res.unavailable, res.truncated
	}
	now := alertCenterNow()
	items := []view.AlertSilenceItem{}
	for i := range silences.Items {
		item := cvtToAlertSilenceItem(&silences.Items[i], now)
		if (state == "" || item.State == state) && (viewer.admin || actsOnAny(&silences.Items[i], visible)) {
			items = append(items, item)
		}
	}
	start, end := pageOf(len(items), limit, offset)
	return view.ListAlertSilenceResponse{TotalCount: len(items), Items: items[start:end], UnavailableClusters: unavailable,
		TruncatedClusters: truncated}, nil
}

// createAlertSilence creates a silence from its matchers and its start and end.
func (h *Handler) createAlertSilence(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	req := &view.AlertSilenceRequest{}
	if body, err := apiutils.ParseRequestBody(c.Request, req); err != nil {
		klog.ErrorS(err, "failed to parse request", "body", string(body))
		return nil, err
	}
	if req.Name == "" {
		return nil, commonerrors.NewBadRequest("name is required")
	}
	startsAt, err := parseTime("startsAt", req.StartsAt)
	if err != nil {
		return nil, err
	}
	endsAt, err := parseTime("endsAt", req.EndsAt)
	if err != nil {
		return nil, err
	}
	silence := &v1.AlertSilence{
		ObjectMeta: metav1.ObjectMeta{Name: req.Name},
		Spec: v1.AlertSilenceSpec{Matchers: req.Matchers, StartsAt: metav1.NewTime(startsAt), EndsAt: metav1.NewTime(endsAt),
			Comment: req.Comment},
	}
	v1.SetLabel(silence, v1.UserIdLabel, c.GetString(common.UserId))
	v1.SetAnnotation(silence, v1.UserNameAnnotation, c.GetString(common.UserName))
	if err := h.Create(c.Request.Context(), silence); err != nil {
		return nil, err
	}
	return cvtToAlertSilenceItem(silence, alertCenterNow()), nil
}

// expireAlertSilence sets the end to now, and the start too for a silence that had not begun.
func (h *Handler) expireAlertSilence(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	name := c.GetString(common.Name)
	silence := &v1.AlertSilence{}
	if err := h.Get(c.Request.Context(), client.ObjectKey{Name: name}, silence); err != nil {
		return nil, notFound(err, v1.AlertSilenceKind, name)
	}
	now := alertCenterNow().UTC().Truncate(time.Second)
	if silenceState(silence, now) != silenceExpired {
		patch := client.MergeFrom(silence.DeepCopy())
		if now.Before(silence.Spec.StartsAt.Time) {
			silence.Spec.StartsAt = metav1.NewTime(now)
		}
		silence.Spec.EndsAt = metav1.NewTime(now)
		if err := h.Patch(c.Request.Context(), silence, patch); err != nil {
			return nil, err
		}
	}
	return cvtToAlertSilenceItem(silence, now), nil
}

// deleteAlertSilence deletes a silence, which ends it.
func (h *Handler) deleteAlertSilence(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	name := c.GetString(common.Name)
	if err := h.Delete(c.Request.Context(), &v1.AlertSilence{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
		return nil, notFound(err, v1.AlertSilenceKind, name)
	}
	return nil, nil
}

// actsOnAny reports whether a silence's matchers match one of the alerts.
func actsOnAny(s *v1.AlertSilence, alerts []alertRecord) bool {
	for _, a := range alerts {
		if alerting.SilenceMatches(s.Spec.Matchers, a.labels) {
			return true
		}
	}
	return false
}

// cvtToAlertSilenceItem is a silence as the API shows it, with its state at now.
func cvtToAlertSilenceItem(s *v1.AlertSilence, now time.Time) view.AlertSilenceItem {
	matchers := s.Spec.Matchers
	if matchers == nil {
		matchers = []v1.AlertMatcher{}
	}
	return view.AlertSilenceItem{
		Name: s.Name, Matchers: matchers, Comment: s.Spec.Comment,
		StartsAt: formatTime(s.Spec.StartsAt.Time), EndsAt: formatTime(s.Spec.EndsAt.Time),
		State: silenceState(s, now), CreatedBy: v1.GetAnnotation(s, v1.UserNameAnnotation),
		CreationTime: formatTime(s.CreationTimestamp.Time),
	}
}
