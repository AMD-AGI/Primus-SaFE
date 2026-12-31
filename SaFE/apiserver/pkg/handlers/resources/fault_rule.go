/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonfaults "github.com/AMD-AIG-AIMA/SAFE/common/pkg/faults"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
)

// ListFaultRule lists the fault rules.
func (h *Handler) ListFaultRule(c *gin.Context) { handle(c, h.listFaultRule) }

// GetFaultRule returns one fault rule.
func (h *Handler) GetFaultRule(c *gin.Context) { handle(c, h.getFaultRule) }

// GetFaultRuleOptions returns the fixed choices of the rule forms.
func (h *Handler) GetFaultRuleOptions(c *gin.Context) { handle(c, h.getFaultRuleOptions) }

// CreateFaultRule creates a fault rule.
func (h *Handler) CreateFaultRule(c *gin.Context) { handle(c, h.createFaultRule) }

// UpdateFaultRule replaces a fault rule's spec.
func (h *Handler) UpdateFaultRule(c *gin.Context) { handle(c, h.updateFaultRule) }

// UpdateFaultRuleOverrides replaces a fault rule's overrides, a built-in one's too.
func (h *Handler) UpdateFaultRuleOverrides(c *gin.Context) { handle(c, h.updateFaultRuleOverrides) }

// DeleteFaultRule deletes a fault rule.
func (h *Handler) DeleteFaultRule(c *gin.Context) { handle(c, h.deleteFaultRule) }

// ValidateFaultRule checks a rule as creating it would, without creating it.
func (h *Handler) ValidateFaultRule(c *gin.Context) { handle(c, h.validateFaultRule) }

// queryBool reads a bool of the query, nil when it is absent.
func queryBool(c *gin.Context, name string) (*bool, error) {
	s := c.Query(name)
	if s == "" {
		return nil, nil
	}
	b, err := strconv.ParseBool(s)
	if err != nil {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("%s %q is not a bool", name, s))
	}
	return &b, nil
}

func isBuiltin(obj client.Object) bool { return v1.GetLabel(obj, v1.BuiltinRuleLabel) == "true" }

func (h *Handler) listFaultRule(c *gin.Context) (interface{}, error) {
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
	ctx := c.Request.Context()
	var cluster *v1.Cluster
	if name := c.Query("cluster"); name != "" {
		cluster = &v1.Cluster{}
		if err := h.Get(ctx, client.ObjectKey{Name: name}, cluster); err != nil {
			return nil, notFound(err, v1.ClusterKind, name)
		}
	}
	rules := &v1.FaultRuleList{}
	if err := h.List(ctx, rules); err != nil {
		return nil, err
	}
	sort.Slice(rules.Items, func(i, j int) bool { return rules.Items[i].Name < rules.Items[j].Name })
	var kept []*v1.FaultRule
	for i := range rules.Items {
		r := &rules.Items[i]
		if s := c.Query("severity"); s != "" && string(r.Spec.Severity) != s || disabled != nil && r.Spec.Disabled != *disabled ||
			builtin != nil && isBuiltin(r) != *builtin || cluster != nil && !r.SelectsCluster(cluster) {
			continue
		}
		kept = append(kept, r)
	}
	start, end := pageOf(len(kept), limit, offset)
	items, err := h.faultRuleItems(ctx, kept[start:end]...)
	if err != nil {
		return nil, err
	}
	return view.ListFaultRuleResponse{TotalCount: len(kept), Items: items}, nil
}

func (h *Handler) faultRule(ctx context.Context, name string) (*v1.FaultRule, error) {
	rule := &v1.FaultRule{}
	if err := h.Get(ctx, client.ObjectKey{Name: name}, rule); err != nil {
		return nil, notFound(err, v1.FaultRuleKind, name)
	}
	return rule, nil
}

func (h *Handler) getFaultRule(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdminRead(c); err != nil {
		return nil, err
	}
	rule, err := h.faultRule(c.Request.Context(), c.GetString(common.Name))
	if err != nil {
		return nil, err
	}
	return h.faultRuleItem(c.Request.Context(), rule)
}

func (h *Handler) createFaultRule(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	req := &view.FaultRuleSpec{}
	if body, err := apiutils.ParseRequestBody(c.Request, req); err != nil {
		klog.ErrorS(err, "failed to parse request", "body", string(body))
		return nil, err
	}
	if req.Name == "" {
		return nil, fieldErrors(apiutils.FieldError{Field: "name", Message: "name is required"})
	}
	spec, wrong := faultRuleSpecOf(req)
	if len(wrong) > 0 {
		return nil, fieldErrors(wrong...)
	}
	rule := &v1.FaultRule{ObjectMeta: metav1.ObjectMeta{Name: req.Name}, Spec: *spec}
	if err := h.Create(c.Request.Context(), rule); err != nil {
		return nil, withFields(err)
	}
	return h.faultRuleItem(c.Request.Context(), rule)
}

func (h *Handler) updateFaultRule(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	name := c.GetString(common.Name)
	req := &view.FaultRuleSpec{}
	if body, err := apiutils.ParseRequestBody(c.Request, req); err != nil {
		klog.ErrorS(err, "failed to parse request", "body", string(body))
		return nil, err
	}
	if req.Name != "" && req.Name != name {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("the body names rule %s, the path %s", req.Name, name))
	}
	rule, err := h.faultRule(c.Request.Context(), name)
	if err != nil {
		return nil, err
	}
	if isBuiltin(rule) {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("rule %s is built in: only its overrides can be changed", name))
	}
	if req.Generation != 0 && req.Generation != rule.Generation {
		return nil, commonerrors.NewConflict(fmt.Sprintf("rule %s changed since it was read", name))
	}
	spec, wrong := faultRuleSpecOf(req)
	if len(wrong) > 0 {
		return nil, fieldErrors(wrong...)
	}
	if req.Overrides == nil {
		spec.Overrides = rule.Spec.Overrides
	}
	rule.Spec = *spec
	if err := h.Update(c.Request.Context(), rule); err != nil {
		return nil, withFields(err)
	}
	return h.faultRuleItem(c.Request.Context(), rule)
}

func (h *Handler) updateFaultRuleOverrides(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	req := &view.FaultRuleOverridesRequest{}
	if body, err := apiutils.ParseRequestBody(c.Request, req); err != nil {
		klog.ErrorS(err, "failed to parse request", "body", string(body))
		return nil, err
	}
	rule, err := h.faultRule(c.Request.Context(), c.GetString(common.Name))
	if err != nil {
		return nil, err
	}
	p := &fieldParser{}
	overrides := p.overrides(req.Overrides)
	if len(p.errs) > 0 {
		return nil, fieldErrors(p.errs...)
	}
	rule.Spec.Overrides = overrides
	if err := h.Update(c.Request.Context(), rule); err != nil {
		return nil, withFields(err)
	}
	return h.faultRuleItem(c.Request.Context(), rule)
}

// deleteFaultRule deletes a rule; its open faults end, and what it rendered is removed from the data planes first.
func (h *Handler) deleteFaultRule(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	rule, err := h.faultRule(c.Request.Context(), c.GetString(common.Name))
	if err != nil {
		return nil, err
	}
	if isBuiltin(rule) {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("rule %s is built in and cannot be deleted; an override can disable it", rule.Name))
	}
	return nil, client.IgnoreNotFound(h.Delete(c.Request.Context(), rule))
}

// validateFaultRule creates the rule with a dry run, so the webhook and the CRD's rules check it exactly as they would a
// real one. A rule that exists is checked as an update of it, since its name and ID are taken by itself.
func (h *Handler) validateFaultRule(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	req := &view.FaultRuleSpec{}
	if body, err := apiutils.ParseRequestBody(c.Request, req); err != nil {
		klog.ErrorS(err, "failed to parse request", "body", string(body))
		return nil, err
	}
	ctx := c.Request.Context()
	spec, wrong := faultRuleSpecOf(req)
	if len(wrong) == 0 {
		name := req.Name
		if name == "" {
			name = "validate-" + randomSuffix()
		}
		rule := &v1.FaultRule{}
		err := h.Get(ctx, client.ObjectKey{Name: name}, rule)
		switch {
		case err == nil:
			rule.Spec = *spec
			err = h.Update(ctx, rule, client.DryRunAll)
		case client.IgnoreNotFound(err) == nil:
			err = h.Create(ctx, &v1.FaultRule{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: *spec}, client.DryRunAll)
		}
		if err != nil {
			wrong = append(wrong, fieldOf(strings.ReplaceAll(apiErrorMessage(err), name, "the rule")))
		}
	}
	if wrong == nil {
		wrong = []apiutils.FieldError{}
	}
	return view.ValidateFaultRuleResponse{Valid: len(wrong) == 0, Errors: wrong}, nil
}

func (h *Handler) getFaultRuleOptions(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdminRead(c); err != nil {
		return nil, err
	}
	isTrue := []string{"True"}
	out := view.FaultRuleOptions{
		Severities:   []v1.AlertSeverity{v1.AlertSeverityCritical, v1.AlertSeverityWarning, v1.AlertSeverityInfo},
		SubjectKinds: []v1.FaultSubjectKind{v1.FaultSubjectNode, v1.FaultSubjectWorkload},
		Actions:      []v1.FaultAction{v1.FaultActionIsolate},
		NodeConditions: []view.NodeConditionOption{{Type: "Ready", Statuses: []string{"False", "Unknown"}}, {Type: "DiskPressure", Statuses: isTrue},
			{Type: "MemoryPressure", Statuses: isTrue}, {Type: "PIDPressure", Statuses: isTrue}, {Type: "NetworkUnavailable", Statuses: isTrue},
			{Type: v1.NodeConditionGPUMissing, Statuses: []string{}}},
		NodeChecks:    commonfaults.NodeChecks,
		FailureCauses: []v1.FailureCause{v1.FailureNodeLost, v1.FailureNodeShutdown, v1.FailureEvicted, v1.FailurePreempted},
		OutcomeCauses: []v1.OutcomeCause{v1.OutcomeStartFailed, v1.OutcomeCause(v1.FailureNodeLost), v1.OutcomeCause(v1.FailureNodeShutdown),
			v1.OutcomeCause(v1.FailureEvicted), v1.OutcomeCause(v1.FailurePreempted)},
	}
	for source, fields := range v1.LogRuleFields {
		out.LogSources = append(out.LogSources, view.LogSourceOption{Source: source, Fields: fields})
	}
	sort.Slice(out.LogSources, func(i, j int) bool { return out.LogSources[i].Source < out.LogSources[j].Source })
	for _, scope := range policy.RuntimeScopes() {
		out.WorkloadScopes = append(out.WorkloadScopes, view.WorkloadScopeOption{Scope: scope, Kinds: policy.KindsOfScope(v1.WorkspaceScope(scope))})
	}
	return out, nil
}

// fieldErrors is the 400 of a request with wrong fields.
func fieldErrors(wrong ...apiutils.FieldError) error {
	messages := make([]string, 0, len(wrong))
	for _, w := range wrong {
		messages = append(messages, w.Message)
	}
	return &apiutils.PrimusApiError{HttpCode: http.StatusBadRequest, ErrorCode: commonerrors.BadRequest, ErrorMessage: strings.Join(messages, "; "), Errors: wrong}
}

// withFields adds the field to an error of the API server or a webhook that says a request is wrong.
func withFields(err error) error {
	var status interface{ Status() metav1.Status }
	if !errors.As(err, &status) {
		return err
	}
	switch status.Status().Code {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return fieldErrors(fieldOf(apiErrorMessage(err)))
	}
	return err
}

// specField finds the first field of the spec, or the name, that a message of the API server or a webhook names.
var specField = regexp.MustCompile(`\b(?:spec\.([A-Za-z0-9_.\[\]]*[A-Za-z0-9_\]])|metadata\.(name))`)

func fieldOf(message string) apiutils.FieldError {
	e := apiutils.FieldError{Message: message}
	if m := specField.FindStringSubmatch(message); m != nil {
		e.Field = m[1] + m[2]
	}
	return e
}

// fieldParser reads the durations of a request and collects those that are not.
type fieldParser struct{ errs []apiutils.FieldError }

func (p *fieldParser) duration(field, s string) *metav1.Duration {
	if s == "" {
		return nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		p.errs = append(p.errs, apiutils.FieldError{Field: field, Message: fmt.Sprintf("%s %q is not a duration", field, s)})
		return nil
	}
	return &metav1.Duration{Duration: d}
}

// window is the duration of a window, which has to be there.
func (p *fieldParser) window(field, s string) metav1.Duration {
	if s == "" {
		p.errs = append(p.errs, apiutils.FieldError{Field: field, Message: field + " is required"})
	}
	if d := p.duration(field, s); d != nil {
		return *d
	}
	return metav1.Duration{}
}

func (p *fieldParser) overrides(in []view.FaultRuleOverride) []v1.FaultRuleOverride {
	var out []v1.FaultRuleOverride
	for i, o := range in {
		x := v1.FaultRuleOverride{Clusters: o.Clusters, Disabled: o.Disabled, Severity: o.Severity, RecoverAfter: o.RecoverAfter, Channels: o.Channels}
		for j, s := range o.Sources {
			x.Sources = append(x.Sources, v1.FaultSourceOverride{Name: s.Name, Observe: s.Observe, Threshold: s.Threshold,
				For: p.duration(fmt.Sprintf("overrides[%d].sources[%d].for", i, j), s.For)})
		}
		out = append(out, x)
	}
	return out
}

// faultRuleSpecOf is the spec a request asks for, and the fields of it that cannot be read.
func faultRuleSpecOf(req *view.FaultRuleSpec) (*v1.FaultRuleSpec, []apiutils.FieldError) {
	p := &fieldParser{}
	spec := &v1.FaultRuleSpec{Description: req.Description, Disabled: req.Disabled, Severity: req.Severity, Clusters: req.Clusters, Subject: req.Subject,
		Workloads: req.Workloads, RecoverAfter: req.RecoverAfter, ID: req.ID}
	for i, s := range req.Sources {
		at := fmt.Sprintf("sources[%d]", i)
		x := v1.FaultSource{Name: s.Name, FailureCause: s.FailureCause, Action: s.Action, Observe: s.Observe}
		if m := s.Metric; m != nil {
			x.Metric = &v1.MetricRule{Expr: m.Expr, For: p.duration(at+".metric.for", m.For), KeepFiringFor: p.duration(at+".metric.keepFiringFor", m.KeepFiringFor)}
		}
		if l := s.Log; l != nil {
			x.Log = &v1.LogRule{Source: l.Source, Pattern: l.Pattern, PatternType: l.PatternType, TargetField: l.TargetField, Threshold: l.Threshold,
				Window: p.window(at+".log.window", l.Window)}
		}
		if n := s.NodeCondition; n != nil {
			x.NodeCondition = &v1.NodeConditionSource{Type: n.Type, Status: n.Status, Check: n.Check, For: p.duration(at+".nodeCondition.for", n.For)}
		}
		spec.Sources = append(spec.Sources, x)
	}
	if n := req.Notification; n != nil {
		spec.Notification = &v1.FaultNotification{Channels: n.Channels, DefaultChannels: n.DefaultChannels, Template: n.Template, Owners: n.Owners, Silent: n.Silent,
			After: p.duration("notification.after", n.After)}
	}
	if req.Overrides != nil {
		spec.Overrides = p.overrides(*req.Overrides)
	}
	return spec, p.errs
}

func (h *Handler) faultRuleItem(ctx context.Context, rule *v1.FaultRule) (interface{}, error) {
	items, err := h.faultRuleItems(ctx, rule)
	if err != nil {
		return nil, err
	}
	return items[0], nil
}

// faultRuleItems are rules as the API shows them, with their open faults counted.
func (h *Handler) faultRuleItems(ctx context.Context, rules ...*v1.FaultRule) ([]view.FaultRuleItem, error) {
	faults := &v1.FaultList{}
	if err := h.List(ctx, faults); err != nil {
		return nil, err
	}
	open, isolated := map[string]int{}, map[string]map[string]bool{}
	for i := range faults.Items {
		f := &faults.Items[i]
		if !f.IsFromRule() || !f.DeletionTimestamp.IsZero() || f.Spec.StoppedBy != "" {
			continue
		}
		open[f.Spec.Rule]++
		if f.Spec.Node != nil && commonfaults.HasTaintAction(f.Spec.Action) {
			if isolated[f.Spec.Rule] == nil {
				isolated[f.Spec.Rule] = map[string]bool{}
			}
			isolated[f.Spec.Rule][f.Spec.Node.AdminName] = true
		}
	}
	items := make([]view.FaultRuleItem, 0, len(rules))
	for _, r := range rules {
		item := view.FaultRuleItem{FaultRuleSpec: faultRuleView(r), Builtin: isBuiltin(r), CreationTime: formatTime(r.CreationTimestamp.Time),
			ClusterStatus: []view.FaultRuleClusterStatus{}, SignalsWithoutSubject: int(r.Status.SignalsWithoutSubject), FaultsNotRecorded: int(r.Status.FaultsNotRecorded), OpenFaults: open[r.Name],
			IsolatedNodes: len(isolated[r.Name])}
		for _, s := range r.Status.Clusters {
			item.ClusterStatus = append(item.ClusterStatus, view.FaultRuleClusterStatus{Name: s.Name, Synced: s.Synced, Message: s.Message, HasData: s.HasData})
		}
		items = append(items, item)
	}
	return items, nil
}

func faultRuleView(r *v1.FaultRule) view.FaultRuleSpec {
	s := r.Spec
	out := view.FaultRuleSpec{Name: r.Name, Description: s.Description, Disabled: s.Disabled, Severity: s.Severity, Clusters: s.Clusters, Subject: s.Subject,
		Workloads: s.Workloads, Sources: []view.FaultRuleSource{}, RecoverAfter: s.RecoverAfter, ID: s.ID, Generation: r.Generation,
		Notification: &view.FaultRuleNotification{Channels: []string{}}}
	defaults := s.Notification == nil || s.Notification.DefaultChannels == nil || *s.Notification.DefaultChannels
	if out.RecoverAfter == "" {
		out.RecoverAfter = shortDuration(v1.DefaultRecoverAfter)
	}
	for _, x := range s.Sources {
		v := view.FaultRuleSource{Name: x.Name, FailureCause: x.FailureCause, Action: x.Action, Observe: x.Observe}
		if m := x.Metric; m != nil {
			v.Metric = &view.AlertRuleMetric{Expr: m.Expr, For: durationString(m.For), KeepFiringFor: durationString(m.KeepFiringFor)}
		}
		if l := x.Log; l != nil {
			v.Log = &view.AlertRuleLog{Source: l.Source, Pattern: l.Pattern, PatternType: l.PatternType, TargetField: l.TargetField, Threshold: l.Threshold,
				Window: shortDuration(l.Window.Duration)}
		}
		if n := x.NodeCondition; n != nil {
			v.NodeCondition = &view.FaultRuleNodeCondition{Type: n.Type, Status: n.Status, Check: n.Check, For: durationString(n.For)}
		}
		out.Sources = append(out.Sources, v)
	}
	if n := s.Notification; n != nil {
		out.Notification = &view.FaultRuleNotification{Channels: append([]string{}, n.Channels...), Template: n.Template, Owners: n.Owners,
			After: durationString(n.After), Silent: n.Silent}
	}
	out.Notification.DefaultChannels = &defaults
	overrides := []view.FaultRuleOverride{}
	for _, o := range s.Overrides {
		v := view.FaultRuleOverride{Clusters: append([]string{}, o.Clusters...), Disabled: o.Disabled, Severity: o.Severity, RecoverAfter: o.RecoverAfter, Channels: o.Channels}
		for _, x := range o.Sources {
			v.Sources = append(v.Sources, view.FaultRuleSourceOverride{Name: x.Name, Observe: x.Observe, For: overrideFor(x.For), Threshold: x.Threshold})
		}
		overrides = append(overrides, v)
	}
	out.Overrides = &overrides
	return out
}

// overrideFor writes the duration of an override, where 0s is not the same as none.
func overrideFor(d *metav1.Duration) string {
	if d == nil {
		return ""
	}
	return shortDuration(d.Duration)
}
