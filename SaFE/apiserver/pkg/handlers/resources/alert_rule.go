/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonfaults "github.com/AMD-AIG-AIMA/SAFE/common/pkg/faults"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/timeutil"
)

// Page sizes of the alert center's lists.
const (
	alertCenterDefaultLimit = 100
	alertCenterMaxLimit     = 500
)

// page reads limit and offset: limit 100 when absent, at most 500.
func page(c *gin.Context) (int, int, error) {
	limit, offset := alertCenterDefaultLimit, 0
	if s := c.Query("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 {
			return 0, 0, commonerrors.NewBadRequest(fmt.Sprintf("limit %q is not a positive integer", s))
		}
		limit = min(n, alertCenterMaxLimit)
	}
	if s := c.Query("offset"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			return 0, 0, commonerrors.NewBadRequest(fmt.Sprintf("offset %q is not a non-negative integer", s))
		}
		offset = n
	}
	return limit, offset, nil
}

// pageOf returns the page [offset, offset+limit) of n items.
func pageOf(n, limit, offset int) (int, int) {
	start := min(offset, n)
	return start, min(start+limit, n)
}

// parseTime reads a time as the alert center writes them, in UTC, or as RFC 3339 with a zone.
func parseTime(name, s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), nil
	}
	t, err := timeutil.CvtStrToRFC3339Milli(s)
	if err != nil {
		return time.Time{}, commonerrors.NewBadRequest(fmt.Sprintf("%s %q is not a time", name, s))
	}
	return t.UTC(), nil
}

// formatTime is t as the alert center's answers write a time.
func formatTime(t time.Time) string { return timeutil.FormatRFC3339(t.UTC()) }

// referencedError is the 409 of deleting an object others still refer to, listing them.
func referencedError(kind, name string, refs []string) error {
	return &apiutils.PrimusApiError{HttpCode: 409, ErrorCode: commonerrors.StatusConflict, References: refs,
		ErrorMessage: fmt.Sprintf("%s %s is still referenced by %s; change them first", kind, name, strings.Join(refs, ", "))}
}

// notFound maps a missing object to the alert center's 404.
func notFound(err error, kind, name string) error {
	if apierrors.IsNotFound(err) {
		return commonerrors.NewNotFoundWithMessage(fmt.Sprintf("%s %s is not found", kind, name))
	}
	return err
}

// ListAlertRule lists the alert rules.
func (h *Handler) ListAlertRule(c *gin.Context) { handle(c, h.listAlertRule) }

// GetAlertRule returns one alert rule.
func (h *Handler) GetAlertRule(c *gin.Context) { handle(c, h.getAlertRule) }

// CreateAlertRule creates an alert rule.
func (h *Handler) CreateAlertRule(c *gin.Context) { handle(c, h.createAlertRule) }

// UpdateAlertRule replaces an alert rule's spec.
func (h *Handler) UpdateAlertRule(c *gin.Context) { handle(c, h.updateAlertRule) }

// DeleteAlertRule deletes an alert rule.
func (h *Handler) DeleteAlertRule(c *gin.Context) { handle(c, h.deleteAlertRule) }

// ValidateAlertRule checks a rule as creating it would, without creating it.
func (h *Handler) ValidateAlertRule(c *gin.Context) { handle(c, h.validateAlertRule) }

// listAlertRule pages the rules by name, filtered by type, severity and disabled.
func (h *Handler) listAlertRule(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdminRead(c); err != nil {
		return nil, err
	}
	limit, offset, err := page(c)
	if err != nil {
		return nil, err
	}
	var disabled *bool
	if s := c.Query("disabled"); s != "" {
		b, err := strconv.ParseBool(s)
		if err != nil {
			return nil, commonerrors.NewBadRequest(fmt.Sprintf("disabled %q is not a bool", s))
		}
		disabled = &b
	}
	rules := &v1.AlertRuleList{}
	if err := h.List(c.Request.Context(), rules); err != nil {
		return nil, err
	}
	sort.Slice(rules.Items, func(i, j int) bool { return rules.Items[i].Name < rules.Items[j].Name })
	items := []view.AlertRuleItem{}
	for i := range rules.Items {
		r := &rules.Items[i]
		if (c.Query("type") != "" && string(r.Spec.Type) != c.Query("type")) ||
			(c.Query("severity") != "" && string(r.Spec.Severity) != c.Query("severity")) ||
			(disabled != nil && r.Spec.Disabled != *disabled) {
			continue
		}
		items = append(items, cvtToAlertRuleItem(r))
	}
	start, end := pageOf(len(items), limit, offset)
	items, total := items[start:end], len(items)
	if err := h.countRuleFaults(c.Request.Context(), items); err != nil {
		return nil, err
	}
	return view.ListAlertRuleResponse{TotalCount: total, Items: items}, nil
}

// getAlertRule returns one rule with its rendering into the clusters.
func (h *Handler) getAlertRule(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdminRead(c); err != nil {
		return nil, err
	}
	name := c.GetString(common.Name)
	rule := &v1.AlertRule{}
	if err := h.Get(c.Request.Context(), client.ObjectKey{Name: name}, rule); err != nil {
		return nil, notFound(err, v1.AlertRuleKind, name)
	}
	return h.alertRuleItem(c.Request.Context(), rule)
}

// alertRuleItem is a rule as the API shows it, with its Faults counted.
func (h *Handler) alertRuleItem(ctx context.Context, rule *v1.AlertRule) (interface{}, error) {
	items := []view.AlertRuleItem{cvtToAlertRuleItem(rule)}
	if err := h.countRuleFaults(ctx, items); err != nil {
		return nil, err
	}
	return items[0], nil
}

// countRuleFaults counts, for the rules with a fault block, the Faults that have not ended and the nodes they isolate.
func (h *Handler) countRuleFaults(ctx context.Context, items []view.AlertRuleItem) error {
	byRule := map[string]*view.AlertRuleFaultStatus{}
	for i := range items {
		if items[i].FaultStatus != nil {
			byRule[items[i].Name] = items[i].FaultStatus
		}
	}
	if len(byRule) == 0 {
		return nil
	}
	faults := &v1.FaultList{}
	if err := h.List(ctx, faults); err != nil {
		return err
	}
	for i := range faults.Items {
		f := &faults.Items[i]
		if !f.IsFromAlerts() || !f.DeletionTimestamp.IsZero() || f.Spec.NotIsolatedReason == v1.FaultStopped {
			continue
		}
		if st := byRule[commonfaults.RuleOfMonitorId(f.Spec.MonitorId)]; st != nil {
			st.OpenFaults++
			// A rule has one Fault per node.
			if f.Spec.Action != "" {
				st.IsolatedNodes++
			}
		}
	}
	return nil
}

// createAlertRule creates a rule from its spec.
func (h *Handler) createAlertRule(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	req := &view.AlertRuleSpec{}
	if body, err := apiutils.ParseRequestBody(c.Request, req); err != nil {
		klog.ErrorS(err, "failed to parse request", "body", string(body))
		return nil, err
	}
	rule := &v1.AlertRule{ObjectMeta: metav1.ObjectMeta{Name: req.Name}}
	if err := applyAlertRuleSpec(rule, req); err != nil {
		return nil, err
	}
	if err := h.Create(c.Request.Context(), rule); err != nil {
		return nil, err
	}
	return h.alertRuleItem(c.Request.Context(), rule)
}

// updateAlertRule replaces a rule's spec. A request that carries the generation it read is refused when the spec
// changed since; the controller's writes of the status and the finalizer do not count.
func (h *Handler) updateAlertRule(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	name := c.GetString(common.Name)
	req := &view.AlertRuleSpec{}
	if body, err := apiutils.ParseRequestBody(c.Request, req); err != nil {
		klog.ErrorS(err, "failed to parse request", "body", string(body))
		return nil, err
	}
	if req.Name != "" && req.Name != name {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("the body names rule %s, the path %s", req.Name, name))
	}
	rule := &v1.AlertRule{}
	if err := h.Get(c.Request.Context(), client.ObjectKey{Name: name}, rule); err != nil {
		return nil, notFound(err, v1.AlertRuleKind, name)
	}
	req.Name = name
	if err := applyAlertRuleSpec(rule, req); err != nil {
		return nil, err
	}
	if req.Generation != 0 && req.Generation != rule.Generation {
		return nil, commonerrors.NewConflict(fmt.Sprintf("rule %s changed since it was read", name))
	}
	if err := h.Update(c.Request.Context(), rule); err != nil {
		return nil, err
	}
	return h.alertRuleItem(c.Request.Context(), rule)
}

// deleteAlertRule deletes a rule; the alert controller removes it from the data planes first.
func (h *Handler) deleteAlertRule(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	name := c.GetString(common.Name)
	if err := h.Delete(c.Request.Context(), &v1.AlertRule{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
		return nil, notFound(err, v1.AlertRuleKind, name)
	}
	return nil, nil
}

// validateAlertRule creates the rule with a dry run, so the webhook and the CRD's rules check it exactly as they
// would a real one, and matches a log rule's pattern against the sample.
func (h *Handler) validateAlertRule(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	req := &view.ValidateAlertRuleRequest{}
	if body, err := apiutils.ParseRequestBody(c.Request, req); err != nil {
		klog.ErrorS(err, "failed to parse request", "body", string(body))
		return nil, err
	}
	resp := &view.ValidateAlertRuleResponse{Valid: true, Errors: []string{}}
	fail := func(err error) {
		resp.Valid = false
		resp.Errors = append(resp.Errors, err.Error())
	}
	// The dry run's name is short, so the webhook does not see that the rule's is too long for a fault block.
	if req.Fault != nil && len(req.Name) > v1.MaxFaultRuleName {
		fail(fmt.Errorf("the name of a rule with a fault block has at most %d characters", v1.MaxFaultRuleName))
	}
	// The name may be taken, or left out while the rule is being written: the dry run uses one of its own.
	name := "validate-" + randomSuffix()
	rule := &v1.AlertRule{ObjectMeta: metav1.ObjectMeta{Name: name}}
	spec := req.AlertRuleSpec
	spec.Name = name
	if err := applyAlertRuleSpec(rule, &spec); err != nil {
		fail(err)
	} else if err := h.Create(c.Request.Context(), rule, client.DryRunAll); err != nil {
		fail(fmt.Errorf("%s", strings.ReplaceAll(apiErrorMessage(err), name, "the rule")))
	}
	if req.Sample != nil && req.Log != nil && req.Log.Pattern != "" {
		matched, err := logPatternMatches(req.Log, *req.Sample)
		if err != nil {
			fail(err)
		} else {
			resp.SampleMatched = &matched
		}
	}
	return resp, nil
}

// apiErrorMessage is the message of an error from the API server, without its status.
func apiErrorMessage(err error) string {
	if status, ok := err.(apierrors.APIStatus); ok {
		return status.Status().Message
	}
	return err.Error()
}

// randomSuffix is a short random string, for names that must not collide.
func randomSuffix() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// logPatternMatches reports whether a log rule's pattern matches a sample as dataplane-api's log rule module
// matches it: a substring in any case, or a Go regular expression.
func logPatternMatches(rule *view.AlertRuleLog, sample string) (bool, error) {
	if rule.PatternType == v1.LogPatternRegex {
		re, err := regexp.Compile(rule.Pattern)
		if err != nil {
			return false, fmt.Errorf("log.pattern is not a regular expression: %v", err)
		}
		return re.MatchString(sample), nil
	}
	return strings.Contains(strings.ToLower(sample), strings.ToLower(rule.Pattern)), nil
}

// applyAlertRuleSpec writes a request into the rule's spec, replacing it.
func applyAlertRuleSpec(rule *v1.AlertRule, req *view.AlertRuleSpec) error {
	if req.Name == "" {
		return commonerrors.NewBadRequest("name is required")
	}
	spec := v1.AlertRuleSpec{
		Type: req.Type, Clusters: req.Clusters, Severity: req.Severity, Subject: req.Subject,
		Labels: req.Labels, Annotations: req.Annotations, Notification: req.Notification, Disabled: req.Disabled,
		Fault: req.Fault,
	}
	if m := req.Metric; m != nil {
		spec.Metric = &v1.MetricRule{Expr: m.Expr}
		for field, s := range map[string]string{"metric.for": m.For, "metric.keepFiringFor": m.KeepFiringFor} {
			if s == "" {
				continue
			}
			d, err := time.ParseDuration(s)
			if err != nil {
				return commonerrors.NewBadRequest(fmt.Sprintf("%s %q is not a duration", field, s))
			}
			if field == "metric.for" {
				spec.Metric.For = &metav1.Duration{Duration: d}
			} else {
				spec.Metric.KeepFiringFor = &metav1.Duration{Duration: d}
			}
		}
	}
	if l := req.Log; l != nil {
		window, err := time.ParseDuration(l.Window)
		if err != nil {
			return commonerrors.NewBadRequest(fmt.Sprintf("log.window %q is not a duration", l.Window))
		}
		spec.Log = &v1.LogRule{Source: l.Source, Pattern: l.Pattern, PatternType: l.PatternType, TargetField: l.TargetField,
			Threshold: l.Threshold, Window: metav1.Duration{Duration: window}}
	}
	rule.Spec = spec
	return nil
}

// durationString is d as a short Go duration, "" when it is not set.
func durationString(d *metav1.Duration) string {
	if d == nil || d.Duration == 0 {
		return ""
	}
	return shortDuration(d.Duration)
}

// shortDuration writes a duration as a rule is written: 5m, 1h30m, rather than 5m0s.
func shortDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = s[:len(s)-2]
	}
	if strings.HasSuffix(s, "h0m") {
		s = s[:len(s)-2]
	}
	return s
}

// cvtToAlertRuleItem is a rule as the API shows it, with the count of clusters it is synced to.
func cvtToAlertRuleItem(rule *v1.AlertRule) view.AlertRuleItem {
	s := rule.Spec
	item := view.AlertRuleItem{
		AlertRuleSpec: view.AlertRuleSpec{Name: rule.Name, Type: s.Type, Severity: s.Severity, Clusters: s.Clusters,
			Subject: s.Subject, Labels: s.Labels, Annotations: s.Annotations, Notification: s.Notification, Disabled: s.Disabled,
			Fault: s.Fault, Generation: rule.Generation},
		ClusterStatus: append([]v1.AlertRuleClusterStatus{}, rule.Status.Clusters...),
		CreationTime:  formatTime(rule.CreationTimestamp.Time),
	}
	if m := s.Metric; m != nil {
		item.Metric = &view.AlertRuleMetric{Expr: m.Expr, For: durationString(m.For), KeepFiringFor: durationString(m.KeepFiringFor)}
	}
	if l := s.Log; l != nil {
		item.Log = &view.AlertRuleLog{Source: l.Source, Pattern: l.Pattern, PatternType: l.PatternType, TargetField: l.TargetField,
			Threshold: l.Threshold, Window: shortDuration(l.Window.Duration)}
	}
	if s.Fault != nil {
		item.FaultStatus = &view.AlertRuleFaultStatus{AlertsWithoutNode: int(rule.Status.AlertsWithoutNode)}
	}
	for _, cs := range rule.Status.Clusters {
		item.ClusterCount++
		if cs.Synced {
			item.SyncedCount++
		}
	}
	return item
}
