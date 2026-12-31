/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/promql"
)

// FaultRuleValidator checks what the CRD schema cannot: that the signals fit the subject and parse, that an override
// names signals the rule has, that the channels and the template exist, and that no AlertRule has the name, since the
// data plane tells the rules apart by it.
type FaultRuleValidator struct {
	client.Client
	decoder admission.Decoder
}

func (v *FaultRuleValidator) Handle(ctx context.Context, req admission.Request) admission.Response {
	if req.Operation != admissionv1.Create && req.Operation != admissionv1.Update {
		return admission.Allowed("")
	}
	rule := &v1.FaultRule{}
	if err := v.decoder.Decode(req, rule); err != nil {
		return handleError(v1.FaultRuleKind, err)
	}
	if !rule.DeletionTimestamp.IsZero() {
		return admission.Allowed("")
	}
	if req.Operation == admissionv1.Create {
		if err := nameIsFree(ctx, v.Client, &v1.AlertRule{}, v1.AlertRuleKind, rule.Name); err != nil {
			return handleError(v1.FaultRuleKind, err)
		}
	}
	if err := v.idIsFree(ctx, rule); err != nil {
		return handleError(v1.FaultRuleKind, err)
	}
	if err := v.validate(ctx, &rule.Spec); err != nil {
		return handleError(v1.FaultRuleKind, err)
	}
	return admission.Allowed("")
}

// nameIsFree refuses a name that a rule of the other kind has.
func nameIsFree(ctx context.Context, cli client.Client, other client.Object, kind, name string) error {
	err := cli.Get(ctx, client.ObjectKey{Name: name}, other)
	if err == nil {
		return commonerrors.NewBadRequest(fmt.Sprintf("metadata.name: %s %s has this name, and an AlertRule and a FaultRule cannot share one", kind, name))
	}
	return client.IgnoreNotFound(err)
}

// checkID is an ID of three digits, which the checks of the node-agent and the platform's own taints have.
var checkID = regexp.MustCompile(`^[0-9]{3}$`)

// idIsFree refuses the ID of another rule: the two would share a taint, and the end of one's fault would remove it. The
// taint and the fault are named in lower case, so IDs that differ in case only are the same.
func (v *FaultRuleValidator) idIsFree(ctx context.Context, rule *v1.FaultRule) error {
	if checkID.MatchString(rule.RuleID()) {
		return commonerrors.NewBadRequest(fmt.Sprintf("spec.id: %s is of the form of a node check's ID", rule.RuleID()))
	}
	rules := &v1.FaultRuleList{}
	if err := v.List(ctx, rules); err != nil {
		return err
	}
	for i := range rules.Items {
		if other := &rules.Items[i]; other.Name != rule.Name && strings.EqualFold(other.RuleID(), rule.RuleID()) {
			return commonerrors.NewBadRequest(fmt.Sprintf("spec.id: FaultRule %s has the ID %q already, and the taint of a node is named after it", other.Name, rule.RuleID()))
		}
	}
	return nil
}

func (v *FaultRuleValidator) validate(ctx context.Context, spec *v1.FaultRuleSpec) error {
	if spec.Clusters.Selector != nil {
		if _, err := metav1.LabelSelectorAsSelector(spec.Clusters.Selector); err != nil {
			return commonerrors.NewBadRequest(fmt.Sprintf("spec.clusters.selector: %v", err))
		}
	}
	if err := validateRuleWorkloads(spec); err != nil {
		return err
	}
	logs := 0
	for i := range spec.Sources {
		if spec.Sources[i].Log != nil {
			logs++
		}
		if err := validateFaultSource(spec.Subject.Kind, &spec.Sources[i], fmt.Sprintf("spec.sources[%d]", i)); err != nil {
			return err
		}
	}
	if logs > 1 {
		return commonerrors.NewBadRequest("spec.sources: a rule has at most one log signal, since the data plane keeps one a rule")
	}
	if err := validateRecoverAfter("spec.recoverAfter", spec.RecoverAfter); err != nil {
		return err
	}
	for i := range spec.Overrides {
		if err := v.validateOverride(ctx, spec, i); err != nil {
			return err
		}
	}
	if n := spec.Notification; n != nil {
		if n.After != nil && n.After.Duration < 0 {
			return commonerrors.NewBadRequest("spec.notification.after is negative")
		}
		return validateNotification(ctx, v.Client, n.Channels, n.Template)
	}
	return nil
}

// validateRuleWorkloads checks the types a rule is limited to, which only a rule about workloads can be.
func validateRuleWorkloads(spec *v1.FaultRuleSpec) error {
	w := spec.Workloads
	if w == nil {
		return nil
	}
	if spec.Subject.Kind != v1.FaultSubjectWorkload {
		return commonerrors.NewBadRequest("spec.workloads: only a rule whose subject is Workload is limited to workload types")
	}
	return validateWorkloadTypes(w)
}

// validateWorkloadTypes checks that the kinds and the scopes are ones SaFE has.
func validateWorkloadTypes(w *v1.RuleWorkloads) error {
	for _, kind := range w.Kinds {
		if !policy.IsKnownKind(kind) {
			return commonerrors.NewBadRequest(fmt.Sprintf("spec.workloads.kinds: %q is not a workload kind; one of %s", kind, strings.Join(policy.Kinds(), ", ")))
		}
	}
	for _, scope := range w.Scopes {
		if len(policy.KindsOfScope(scope)) == 0 {
			return commonerrors.NewBadRequest(fmt.Sprintf("spec.workloads.scopes: %q is not a scope; one of %s", scope, strings.Join(policy.RuntimeScopes(), ", ")))
		}
	}
	return nil
}

func validateFaultSource(subject v1.FaultSubjectKind, s *v1.FaultSource, field string) error {
	bad := func(sub, format string, args ...any) error {
		return commonerrors.NewBadRequest(field + sub + ": " + fmt.Sprintf(format, args...))
	}
	if s.Action != "" && subject != v1.FaultSubjectNode {
		return bad(".action", "only a node can be isolated, and the subject is %s", subject)
	}
	if s.Observe && s.Action == "" {
		return bad(".observe", "there is no action to observe")
	}
	switch {
	case s.Metric != nil:
		if err := validateExpr(field+".metric.expr", s.Metric.Expr); err != nil {
			return err
		}
		label := map[v1.FaultSubjectKind]string{v1.FaultSubjectNode: "node", v1.FaultSubjectWorkload: "workload_id"}[subject]
		if lacks, err := promql.LacksLabel(s.Metric.Expr, label); err == nil && lacks {
			return bad(".metric.expr", "the result has no %s label, which subject.kind %s needs", label, subject)
		}
		if d := s.Metric.For; d != nil && d.Duration < 0 {
			return bad(".metric.for", "is negative")
		}
		if d := s.Metric.KeepFiringFor; d != nil && d.Duration < 0 {
			return bad(".metric.keepFiringFor", "is negative")
		}
	case s.Log != nil:
		if err := validateLogRule(s.Log); err != nil {
			return bad("", "%v", err)
		}
		if w := s.Log.Window.Duration; w <= 0 || w > maxLogRuleWindow {
			return bad(".log.window", "%s is not in (0, %s]", w, maxLogRuleWindow)
		}
	case s.NodeCondition != nil:
		if subject != v1.FaultSubjectNode {
			return bad(".nodeCondition", "is about a node, and the subject is %s", subject)
		}
		c := s.NodeCondition
		if needs := c.Type != "" && c.Type != v1.NodeConditionGPUMissing; needs != (len(c.Status) > 0) {
			return bad(".nodeCondition.status", "a condition of Kubernetes needs the statuses that count, and the others take none")
		}
		if c.For != nil && c.For.Duration < 0 {
			return bad(".nodeCondition.for", "is negative")
		}
	case s.FailureCause != nil:
		if subject != v1.FaultSubjectWorkload {
			return bad(".failureCause", "is about a workload, and the subject is %s", subject)
		}
	}
	return nil
}

func validateRecoverAfter(field, value string) error {
	if value == "" || value == v1.RecoverNever {
		return nil
	}
	if d, err := time.ParseDuration(value); err != nil || d < 0 {
		return commonerrors.NewBadRequest(fmt.Sprintf("%s: %q is neither a duration, such as 5m or 24h, nor %s", field, value, v1.RecoverNever))
	}
	return nil
}

// validateOverride checks the i-th override. A cluster is in one of them only, so their order does not matter.
func (v *FaultRuleValidator) validateOverride(ctx context.Context, spec *v1.FaultRuleSpec, i int) error {
	o, field := &spec.Overrides[i], fmt.Sprintf("spec.overrides[%d]", i)
	for j := range i {
		if err := overridesOverlap(field, j, o.Clusters, spec.Overrides[j].Clusters); err != nil {
			return err
		}
	}
	if err := validateRecoverAfter(field+".recoverAfter", o.RecoverAfter); err != nil {
		return err
	}
	for k, so := range o.Sources {
		sub, s := fmt.Sprintf("%s.sources[%d]", field, k), spec.Source(so.Name)
		switch {
		case s == nil:
			return commonerrors.NewBadRequest(fmt.Sprintf("%s: the rule has no signal %q", sub, so.Name))
		case so.For != nil && (so.For.Duration < 0 || s.Metric == nil && s.NodeCondition == nil):
			return commonerrors.NewBadRequest(sub + ".for: only a metric or a node condition has one, and it is not negative")
		case so.Threshold != nil && s.Log == nil:
			return commonerrors.NewBadRequest(sub + ".threshold: only a log signal has one")
		case so.Observe != nil && *so.Observe && s.Action == "":
			return commonerrors.NewBadRequest(sub + ".observe: the signal has no action to observe")
		}
	}
	return validateNotification(ctx, v.Client, o.Channels, "")
}
