/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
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

// UpdateAlertRuleOverrides replaces an alert rule's overrides, a built-in one's too.
func (h *Handler) UpdateAlertRuleOverrides(c *gin.Context) { handle(c, h.updateAlertRuleOverrides) }

// DeleteAlertRule deletes an alert rule.
func (h *Handler) DeleteAlertRule(c *gin.Context) { handle(c, h.deleteAlertRule) }

// ValidateAlertRule checks a rule as creating it would, without creating it.
func (h *Handler) ValidateAlertRule(c *gin.Context) { handle(c, h.validateAlertRule) }

// listAlertRule pages the rules by name, filtered by type, severity, disabled and builtin.
func (h *Handler) listAlertRule(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdminRead(c); err != nil {
		return nil, err
	}
	limit, offset, err := page(c)
	if err != nil {
		return nil, err
	}
	disabled, err := queryBool(c, "disabled")
	if err != nil {
		return nil, err
	}
	builtin, err := queryBool(c, "builtin")
	if err != nil {
		return nil, err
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
			(disabled != nil && r.Spec.Disabled != *disabled) || (builtin != nil && isBuiltin(r) != *builtin) {
			continue
		}
		items = append(items, cvtToAlertRuleItem(r))
	}
	start, end := pageOf(len(items), limit, offset)
	return view.ListAlertRuleResponse{TotalCount: len(items), Items: items[start:end]}, nil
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
	return cvtToAlertRuleItem(rule), nil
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
	if req.Name == "" {
		return nil, fieldErrors(apiutils.FieldError{Field: "name", Message: "name is required"})
	}
	spec, wrong := alertRuleSpecOf(req)
	if len(wrong) > 0 {
		return nil, fieldErrors(wrong...)
	}
	rule := &v1.AlertRule{ObjectMeta: metav1.ObjectMeta{Name: req.Name}, Spec: *spec}
	if err := h.Create(c.Request.Context(), rule); err != nil {
		return nil, withFields(err)
	}
	return cvtToAlertRuleItem(rule), nil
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
	if isBuiltin(rule) {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("rule %s is built in: only its overrides can be changed", name))
	}
	spec, wrong := alertRuleSpecOf(req)
	if len(wrong) > 0 {
		return nil, fieldErrors(wrong...)
	}
	if req.Overrides == nil {
		spec.Overrides = rule.Spec.Overrides
	}
	if req.Generation != 0 && req.Generation != rule.Generation {
		return nil, commonerrors.NewConflict(fmt.Sprintf("rule %s changed since it was read", name))
	}
	rule.Spec = *spec
	if err := h.Update(c.Request.Context(), rule); err != nil {
		return nil, withFields(err)
	}
	return cvtToAlertRuleItem(rule), nil
}

// updateAlertRuleOverrides replaces the overrides of a rule, a built-in one's too.
func (h *Handler) updateAlertRuleOverrides(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	req := &view.AlertRuleOverridesRequest{}
	if body, err := apiutils.ParseRequestBody(c.Request, req); err != nil {
		klog.ErrorS(err, "failed to parse request", "body", string(body))
		return nil, err
	}
	name := c.GetString(common.Name)
	rule := &v1.AlertRule{}
	if err := h.Get(c.Request.Context(), client.ObjectKey{Name: name}, rule); err != nil {
		return nil, notFound(err, v1.AlertRuleKind, name)
	}
	p := &fieldParser{}
	overrides := p.alertOverrides(req.Overrides)
	if len(p.errs) > 0 {
		return nil, fieldErrors(p.errs...)
	}
	rule.Spec.Overrides = overrides
	if err := h.Update(c.Request.Context(), rule); err != nil {
		return nil, withFields(err)
	}
	return cvtToAlertRuleItem(rule), nil
}

// deleteAlertRule deletes a rule; the alert controller removes it from the data planes first.
func (h *Handler) deleteAlertRule(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	name := c.GetString(common.Name)
	rule := &v1.AlertRule{}
	if err := h.Get(c.Request.Context(), client.ObjectKey{Name: name}, rule); err != nil {
		return nil, notFound(err, v1.AlertRuleKind, name)
	}
	if isBuiltin(rule) {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("rule %s is built in and cannot be deleted; an override can disable it", name))
	}
	return nil, client.IgnoreNotFound(h.Delete(c.Request.Context(), rule))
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
	resp := &view.ValidateAlertRuleResponse{Valid: true, Errors: []string{}, FieldErrors: []apiutils.FieldError{}}
	fail := func(wrong ...apiutils.FieldError) {
		for _, w := range wrong {
			resp.Valid = false
			resp.Errors = append(resp.Errors, w.Message)
			resp.FieldErrors = append(resp.FieldErrors, w)
		}
	}
	// The name may be taken, or left out while the rule is being written: the dry run uses one of its own.
	name := "validate-" + randomSuffix()
	if spec, wrong := alertRuleSpecOf(&req.AlertRuleSpec); len(wrong) > 0 {
		fail(wrong...)
	} else if err := h.Create(c.Request.Context(), &v1.AlertRule{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: *spec}, client.DryRunAll); err != nil {
		fail(fieldOf(strings.ReplaceAll(apiErrorMessage(err), name, "the rule")))
	}
	if req.Sample != nil && req.Log != nil && req.Log.Pattern != "" {
		matched, err := logPatternMatches(req.Log, *req.Sample)
		if err != nil {
			fail(apiutils.FieldError{Field: "log.pattern", Message: err.Error()})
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

// alertRuleSpecOf is the spec a request asks for, and the fields of it that cannot be read.
func alertRuleSpecOf(req *view.AlertRuleSpec) (*v1.AlertRuleSpec, []apiutils.FieldError) {
	p := &fieldParser{}
	spec := &v1.AlertRuleSpec{
		Type: req.Type, Description: req.Description, Clusters: req.Clusters, Severity: req.Severity, Workloads: req.Workloads, Subject: req.Subject,
		Labels: req.Labels, Annotations: req.Annotations, Notification: req.Notification, Disabled: req.Disabled,
	}
	if m := req.Metric; m != nil {
		spec.Metric = &v1.MetricRule{Expr: m.Expr, For: p.duration("metric.for", m.For), KeepFiringFor: p.duration("metric.keepFiringFor", m.KeepFiringFor)}
	}
	if l := req.Log; l != nil {
		spec.Log = &v1.LogRule{Source: l.Source, Pattern: l.Pattern, PatternType: l.PatternType, TargetField: l.TargetField,
			Threshold: l.Threshold, Window: p.window("log.window", l.Window)}
	}
	if o := req.Outcome; o != nil {
		spec.Outcome = &v1.OutcomeRule{Causes: o.Causes, Window: p.window("outcome.window", o.Window), Threshold: o.Threshold}
		if o.Ratio != nil {
			spec.Outcome.Ratio = strconv.FormatFloat(*o.Ratio, 'f', -1, 64)
		}
	}
	if req.Overrides != nil {
		spec.Overrides = p.alertOverrides(*req.Overrides)
	}
	return spec, p.errs
}

func (p *fieldParser) alertOverrides(in []view.AlertRuleOverride) []v1.AlertRuleOverride {
	var out []v1.AlertRuleOverride
	for i, o := range in {
		out = append(out, v1.AlertRuleOverride{Clusters: o.Clusters, Disabled: o.Disabled, Severity: o.Severity, Threshold: o.Threshold, Channels: o.Channels,
			For: p.duration(fmt.Sprintf("overrides[%d].for", i), o.For)})
	}
	return out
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
	notification := &v1.AlertNotification{}
	if s.Notification != nil {
		notification = s.Notification.DeepCopy()
	}
	owners, defaults := s.Notification.TellsOwners(), notification.DefaultChannels == nil || *notification.DefaultChannels
	notification.Owners, notification.DefaultChannels = &owners, &defaults
	overrides := []view.AlertRuleOverride{}
	for _, o := range s.Overrides {
		overrides = append(overrides, view.AlertRuleOverride{Clusters: append([]string{}, o.Clusters...), Disabled: o.Disabled, Severity: o.Severity,
			For: overrideFor(o.For), Threshold: o.Threshold, Channels: o.Channels})
	}
	item := view.AlertRuleItem{
		AlertRuleSpec: view.AlertRuleSpec{Name: rule.Name, Type: s.Type, Description: s.Description, Severity: s.Severity, Clusters: s.Clusters,
			Workloads: s.Workloads, Subject: s.Subject, Labels: s.Labels, Annotations: s.Annotations, Notification: notification, Disabled: s.Disabled,
			Overrides: &overrides, Generation: rule.Generation},
		Builtin:       isBuiltin(rule),
		ClusterStatus: []view.AlertRuleClusterStatus{},
		CreationTime:  formatTime(rule.CreationTimestamp.Time),
	}
	if m := s.Metric; m != nil {
		item.Metric = &view.AlertRuleMetric{Expr: m.Expr, For: durationString(m.For), KeepFiringFor: durationString(m.KeepFiringFor)}
	}
	if l := s.Log; l != nil {
		item.Log = &view.AlertRuleLog{Source: l.Source, Pattern: l.Pattern, PatternType: l.PatternType, TargetField: l.TargetField,
			Threshold: l.Threshold, Window: shortDuration(l.Window.Duration)}
	}
	if o := s.Outcome; o != nil {
		item.Outcome = &view.AlertRuleOutcome{Causes: o.Causes, Window: shortDuration(o.Window.Duration), Threshold: o.Threshold}
		if ratio, err := strconv.ParseFloat(o.Ratio, 64); err == nil {
			item.Outcome.Ratio = &ratio
		}
	}
	for _, cs := range rule.Status.Clusters {
		item.ClusterStatus = append(item.ClusterStatus, view.AlertRuleClusterStatus{AlertRuleClusterStatus: cs, HasData: cs.HasData})
		item.ClusterCount++
		if cs.Synced {
			item.SyncedCount++
		}
	}
	return item
}
