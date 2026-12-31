/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"encoding/json"
	"fmt"
	"net/mail"
	"regexp"
	"slices"
	"sort"
	"strings"
	"text/template/parse"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/alerting"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/promql"
)

// alertLabelName is what an alert label may be named, as in Prometheus.
var alertLabelName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// AddAlertWebhooks registers the webhooks of the alert center's kinds: AlertRule, FaultRule, AlertSilence, NotificationChannel
// and NotificationTemplate.
func AddAlertWebhooks(mgr ctrlruntime.Manager, server *webhook.Server, decoder admission.Decoder) {
	cli := mgr.GetClient()
	(*server).Register(generateValidatePath(v1.AlertRuleKind), &webhook.Admission{Handler: &AlertRuleValidator{Client: cli, decoder: decoder}})
	(*server).Register(generateValidatePath(v1.FaultRuleKind), &webhook.Admission{Handler: &FaultRuleValidator{Client: cli, decoder: decoder}})
	(*server).Register(generateMutatePath(v1.AlertSilenceKind), &webhook.Admission{Handler: &AlertSilenceMutator{decoder: decoder}})
	(*server).Register(generateValidatePath(v1.AlertSilenceKind), &webhook.Admission{Handler: &AlertSilenceValidator{decoder: decoder}})
	(*server).Register(generateValidatePath(v1.NotificationChannelKind), &webhook.Admission{Handler: &NotificationChannelValidator{Client: cli, decoder: decoder}})
	(*server).Register(generateValidatePath(v1.NotificationTemplateKind), &webhook.Admission{Handler: &NotificationTemplateValidator{Client: cli, decoder: decoder}})
}

// AlertRuleValidator checks what the CRD schema cannot: that a metric rule's expression parses as MetricsQL, which
// vmalert evaluates, that a log rule matches a field of its source with a pattern that compiles, that the label
// names are label names, and that the channels and the template the rule names exist.
type AlertRuleValidator struct {
	client.Client
	decoder admission.Decoder
}

func (v *AlertRuleValidator) Handle(ctx context.Context, req admission.Request) admission.Response {
	if req.Operation != admissionv1.Create && req.Operation != admissionv1.Update {
		return admission.Allowed("")
	}
	rule := &v1.AlertRule{}
	if err := v.decoder.Decode(req, rule); err != nil {
		return handleError(v1.AlertRuleKind, err)
	}
	if !rule.DeletionTimestamp.IsZero() {
		return admission.Allowed("")
	}
	if req.Operation == admissionv1.Create {
		if err := nameIsFree(ctx, v.Client, &v1.FaultRule{}, v1.FaultRuleKind, rule.Name); err != nil {
			return handleError(v1.AlertRuleKind, err)
		}
	}
	if err := v.validate(ctx, &rule.Spec); err != nil {
		return handleError(v1.AlertRuleKind, err)
	}
	return admission.Allowed("")
}

func (v *AlertRuleValidator) validate(ctx context.Context, spec *v1.AlertRuleSpec) error {
	if spec.Clusters.Selector != nil {
		if _, err := metav1.LabelSelectorAsSelector(spec.Clusters.Selector); err != nil {
			return commonerrors.NewBadRequest(fmt.Sprintf("spec.clusters.selector: %v", err))
		}
	}
	if spec.Metric != nil {
		if err := validateExpr("spec.metric.expr", spec.Metric.Expr); err != nil {
			return err
		}
	}
	if err := validateAlertWorkloads(spec); err != nil {
		return err
	}
	if o := spec.Outcome; o != nil && (o.Window.Duration <= 0 || o.Window.Duration > maxLogRuleWindow) {
		return commonerrors.NewBadRequest(fmt.Sprintf("spec.outcome.window: %s is not in (0, %s]", o.Window.Duration, maxLogRuleWindow))
	}
	for i := range spec.Overrides {
		if err := v.validateOverride(ctx, spec, i); err != nil {
			return err
		}
	}
	if spec.Log != nil {
		if err := validateLogRule(spec.Log); err != nil {
			return err
		}
	}
	if err := validateDurations(spec); err != nil {
		return err
	}
	if spec.Subject != nil && !alertLabelName.MatchString(spec.Subject.Key) {
		return commonerrors.NewBadRequest(fmt.Sprintf("spec.subject.key %q is not a label name", spec.Subject.Key))
	}
	for _, k := range sortedKeys(spec.Labels) {
		if !alertLabelName.MatchString(k) {
			return commonerrors.NewBadRequest(fmt.Sprintf("spec.labels: %q is not a label name", k))
		}
		if slices.Contains(reservedAlertLabels, k) {
			return commonerrors.NewBadRequest(fmt.Sprintf("spec.labels: %q is set by the platform; one of %s",
				k, strings.Join(reservedAlertLabels, ", ")))
		}
		if err := checkRuleTemplate(spec.Labels[k]); err != nil {
			return commonerrors.NewBadRequest(fmt.Sprintf("spec.labels[%s] is not a template: %v", k, err))
		}
	}
	for _, k := range sortedKeys(spec.Annotations) {
		if err := checkRuleTemplate(spec.Annotations[k]); err != nil {
			return commonerrors.NewBadRequest(fmt.Sprintf("spec.annotations[%s] is not a template: %v", k, err))
		}
	}
	if err := boundRuleText(spec); err != nil {
		return err
	}
	if n := spec.Notification; n != nil {
		return validateNotification(ctx, v.Client, n.Channels, n.Template)
	}
	return nil
}

// maxLookback is how far back an expression may read: every evaluation reads it all, and one over seven days once took the
// metrics store down.
const maxLookback = 24 * time.Hour

// validateExpr checks that an expression parses and does not read too much.
func validateExpr(field, expr string) error {
	back, err := promql.Lookback(expr)
	if err != nil {
		return commonerrors.NewBadRequest(fmt.Sprintf("%s does not parse: %v", field, err))
	}
	if back > maxLookback {
		return commonerrors.NewBadRequest(fmt.Sprintf("%s: it reads %s back, its ranges, offsets and subqueries together, and may %s", field, back, maxLookback))
	}
	return nil
}

// validateAlertWorkloads checks the types a rule is limited to, which its expression has to have series for.
func validateAlertWorkloads(spec *v1.AlertRuleSpec) error {
	if spec.Workloads == nil {
		return nil
	}
	if err := validateWorkloadTypes(spec.Workloads); err != nil {
		return err
	}
	switch spec.Type {
	case v1.AlertRuleLog:
		return commonerrors.NewBadRequest("spec.workloads: a log rule cannot be limited to types of workloads")
	case v1.AlertRuleMetric:
		if _, found, err := promql.LimitToKinds(spec.Metric.Expr, nil); err != nil || !found {
			return commonerrors.NewBadRequest("spec.workloads: the expression has no workload_* series, which alone say the type of a workload")
		}
	}
	return nil
}

// validateOverride checks the i-th override. A cluster is in one of them only, so their order does not matter.
func (v *AlertRuleValidator) validateOverride(ctx context.Context, spec *v1.AlertRuleSpec, i int) error {
	o, field := &spec.Overrides[i], fmt.Sprintf("spec.overrides[%d]", i)
	for j := range i {
		if err := overridesOverlap(field, j, o.Clusters, spec.Overrides[j].Clusters); err != nil {
			return err
		}
	}
	switch {
	case o.For != nil && (spec.Metric == nil || o.For.Duration < 0):
		return commonerrors.NewBadRequest(field + ".for: only a metric rule has one, and it is not negative")
	case o.Threshold != nil && spec.Metric != nil:
		return commonerrors.NewBadRequest(field + ".threshold: a metric rule has its threshold in the expression")
	}
	return validateNotification(ctx, v.Client, o.Channels, "")
}

// overridesOverlap refuses an override for a cluster that the j-th has already.
func overridesOverlap(field string, j int, clusters, before []string) error {
	if len(clusters) == 0 && len(before) == 0 {
		return commonerrors.NewBadRequest(fmt.Sprintf("%s: overrides[%d] is for every cluster already", field, j))
	}
	for _, c := range clusters {
		if slices.Contains(before, c) {
			return commonerrors.NewBadRequest(fmt.Sprintf("%s.clusters: %s is in overrides[%d] already", field, c, j))
		}
	}
	return nil
}

// validateNotification checks that a rule's channels and template exist, and that the template is for their type.
func validateNotification(ctx context.Context, cli client.Client, names []string, template string) error {
	channels := make([]*v1.NotificationChannel, 0, len(names))
	for _, name := range names {
		ch := &v1.NotificationChannel{}
		if err := mustExist(ctx, cli, ch, name, "spec.notification.channels"); err != nil {
			return err
		}
		channels = append(channels, ch)
	}
	if template == "" {
		return nil
	}
	tmpl := &v1.NotificationTemplate{}
	if err := mustExist(ctx, cli, tmpl, template, "spec.notification.template"); err != nil {
		return err
	}
	for _, ch := range channels {
		if ch.Spec.Type != tmpl.Spec.ChannelType {
			return commonerrors.NewBadRequest(fmt.Sprintf("spec.notification.template: NotificationTemplate %s is for %s channels, "+
				"and channel %s is %s; send a channel of another type with its own default template, in another rule",
				tmpl.Name, tmpl.Spec.ChannelType, ch.Name, ch.Spec.Type))
		}
	}
	return nil
}

// validateDurations checks a rule's windows: a log rule's window is positive and at most
// maxLogRuleWindow, a metric rule's for and keepFiringFor are not negative.
func validateDurations(spec *v1.AlertRuleSpec) error {
	if m := spec.Metric; m != nil {
		if m.For != nil && m.For.Duration < 0 {
			return commonerrors.NewBadRequest("spec.metric.for is negative")
		}
		if m.KeepFiringFor != nil && m.KeepFiringFor.Duration < 0 {
			return commonerrors.NewBadRequest("spec.metric.keepFiringFor is negative")
		}
	}
	if l := spec.Log; l != nil && (l.Window.Duration <= 0 || l.Window.Duration > maxLogRuleWindow) {
		return commonerrors.NewBadRequest(fmt.Sprintf("spec.log.window %s is not in (0, %s]", l.Window.Duration, maxLogRuleWindow))
	}
	return nil
}

// maxLogRuleWindow bounds how far back each evaluation of a log rule searches.
const maxLogRuleWindow = 24 * time.Hour

// maxRuleValueBytes bounds each label and annotation value, which the data plane keeps 4096 bytes of anyway, and
// maxRuleTextBytes all of them together: the log rules of a cluster share one ConfigMap of at most 1 MiB, so a few
// large rules would otherwise leave no room for the others.
const (
	maxRuleValueBytes = 4096
	maxRuleTextBytes  = 16 << 10
)

// boundRuleText refuses a rule whose labels or annotations are over maxRuleValueBytes each or maxRuleTextBytes in all.
func boundRuleText(spec *v1.AlertRuleSpec) error {
	total := 0
	for _, f := range []struct {
		name   string
		values map[string]string
	}{{"labels", spec.Labels}, {"annotations", spec.Annotations}} {
		for _, k := range sortedKeys(f.values) {
			if len(f.values[k]) > maxRuleValueBytes {
				return commonerrors.NewBadRequest(fmt.Sprintf("spec.%s[%s] is longer than %d bytes", f.name, k, maxRuleValueBytes))
			}
			total += len(k) + len(f.values[k])
		}
	}
	if total > maxRuleTextBytes {
		return commonerrors.NewBadRequest(fmt.Sprintf("spec.labels and spec.annotations are longer than %d bytes together", maxRuleTextBytes))
	}
	return nil
}

// reservedAlertLabels are the labels the alert controller sets on every alert of a rule: the rule's name,
// its severity and the cluster it fired on, and the one that tells the signals of a FaultRule from alerts.
var reservedAlertLabels = []string{"alertname", "cluster", "rule", "severity", v1.FaultSourceLabel}

// templateVariables are the variables vmalert defines for a rule's labels and annotations, declared so that
// the parse knows them.
const templateVariables = `{{$labels := .}}{{$value := .}}{{$expr := .}}{{$externalLabels := .}}{{$externalURL := .}}` +
	`{{$alertID := .}}{{$groupID := .}}{{$activeAt := .}}{{$for := .}}{{$isPartial := .}}`

// checkRuleTemplate parses a label or annotation value as the Go template vmalert expands it with, without
// checking the names of the functions it calls, which vmalert defines. A range over a number is refused:
// it runs that many times (Go 1.22 on), and one annotation could hold the evaluation of every rule.
func checkRuleTemplate(value string) error {
	t := parse.New("rule")
	t.Mode = parse.SkipFuncCheck
	if _, err := t.Parse(templateVariables+value, "", "", map[string]*parse.Tree{}); err != nil {
		return err
	}
	return refuseNumberRange(t.Root)
}

// refuseNumberRange refuses a range over a number anywhere in n.
func refuseNumberRange(n parse.Node) error {
	switch x := n.(type) {
	case *parse.ListNode:
		if x == nil {
			return nil
		}
		for _, c := range x.Nodes {
			if err := refuseNumberRange(c); err != nil {
				return err
			}
		}
	case *parse.RangeNode:
		if x.Pipe != nil {
			for _, cmd := range x.Pipe.Cmds {
				for _, arg := range cmd.Args {
					if _, ok := arg.(*parse.NumberNode); ok {
						return fmt.Errorf("a range over a number is not allowed")
					}
				}
			}
		}
		if err := refuseNumberRange(x.List); err != nil {
			return err
		}
		return refuseNumberRange(x.ElseList)
	case *parse.IfNode:
		if err := refuseNumberRange(x.List); err != nil {
			return err
		}
		return refuseNumberRange(x.ElseList)
	case *parse.WithNode:
		if err := refuseNumberRange(x.List); err != nil {
			return err
		}
		return refuseNumberRange(x.ElseList)
	}
	return nil
}

// validateLogRule checks a log rule's field and pattern.
func validateLogRule(rule *v1.LogRule) error {
	fields := v1.LogRuleFields[rule.Source]
	if field := rule.TargetField; field != "" && !slices.Contains(fields, field) {
		return commonerrors.NewBadRequest(fmt.Sprintf("spec.log.targetField %q is not a field of %s; a log rule of %s may match %s",
			field, rule.Source, rule.Source, strings.Join(fields, ", ")))
	}
	if rule.PatternType == v1.LogPatternRegex {
		if _, err := regexp.Compile(rule.Pattern); err != nil {
			return commonerrors.NewBadRequest(fmt.Sprintf("spec.log.pattern is not a regular expression: %v", err))
		}
	}
	return nil
}

// mustExist reports an object of name that does not exist as a bad request on field.
func mustExist(ctx context.Context, cli client.Client, obj client.Object, name, field string) error {
	err := cli.Get(ctx, client.ObjectKey{Name: name}, obj)
	switch {
	case apierrors.IsNotFound(err):
		return commonerrors.NewBadRequest(fmt.Sprintf("%s: %s %s does not exist", field, kindOf(obj), name))
	case err != nil:
		return err
	}
	return nil
}

func kindOf(obj client.Object) string {
	switch obj.(type) {
	case *v1.NotificationChannel:
		return v1.NotificationChannelKind
	default:
		return v1.NotificationTemplateKind
	}
}

// AlertSilenceMutator records who created a silence and keeps it. On create, the platform's service accounts,
// which the apiserver writes as on behalf of the signed-in user, set the creator's id label and name
// annotation themselves; from anyone else the name is the Kubernetes user and the id label is removed. On
// update, the creator recorded on create is kept.
type AlertSilenceMutator struct {
	decoder admission.Decoder
}

func (m *AlertSilenceMutator) Handle(_ context.Context, req admission.Request) admission.Response {
	silence := &v1.AlertSilence{}
	if err := m.decoder.Decode(req, silence); err != nil {
		return handleError(v1.AlertSilenceKind, err)
	}
	switch req.Operation {
	case admissionv1.Create:
		if !strings.HasPrefix(req.UserInfo.Username, platformUserPrefix) {
			v1.SetAnnotation(silence, v1.UserNameAnnotation, req.UserInfo.Username)
			v1.RemoveLabel(silence, v1.UserIdLabel)
		} else if v1.GetAnnotation(silence, v1.UserNameAnnotation) == "" {
			v1.SetAnnotation(silence, v1.UserNameAnnotation, req.UserInfo.Username)
		}
	case admissionv1.Update:
		old := &v1.AlertSilence{}
		if err := m.decoder.DecodeRaw(req.OldObject, old); err != nil {
			return handleError(v1.AlertSilenceKind, err)
		}
		keepAnnotation(silence, old, v1.UserNameAnnotation)
		keepLabel(silence, old, v1.UserIdLabel)
	default:
		return admission.Allowed("")
	}
	data, err := json.Marshal(silence)
	if err != nil {
		return handleError(v1.AlertSilenceKind, err)
	}
	return admission.PatchResponseFromRaw(req.Object.Raw, data)
}

// keepAnnotation sets key on obj to its value on old, or removes it when old has none.
func keepAnnotation(obj, old client.Object, key string) {
	if value, ok := old.GetAnnotations()[key]; ok {
		v1.SetAnnotation(obj, key, value)
	} else {
		v1.RemoveAnnotation(obj, key)
	}
}

// keepLabel sets key on obj to its value on old, or removes it when old has none.
func keepLabel(obj, old client.Object, key string) {
	if value, ok := old.GetLabels()[key]; ok {
		v1.SetLabel(obj, key, value)
	} else {
		v1.RemoveLabel(obj, key)
	}
}

// AlertSilenceValidator checks that each regular expression matcher compiles.
type AlertSilenceValidator struct {
	decoder admission.Decoder
}

func (v *AlertSilenceValidator) Handle(_ context.Context, req admission.Request) admission.Response {
	if req.Operation != admissionv1.Create && req.Operation != admissionv1.Update {
		return admission.Allowed("")
	}
	silence := &v1.AlertSilence{}
	if err := v.decoder.Decode(req, silence); err != nil {
		return handleError(v1.AlertSilenceKind, err)
	}
	selective := false
	for i, m := range silence.Spec.Matchers {
		if !alertLabelName.MatchString(m.Name) {
			return handleError(v1.AlertSilenceKind, commonerrors.NewBadRequest(
				fmt.Sprintf("spec.matchers[%d].name %q is not a label name", i, m.Name)))
		}
		matchesEmpty := m.Value == ""
		if m.IsRegex {
			re, err := regexp.Compile("^(?:" + m.Value + ")$")
			if err != nil {
				return handleError(v1.AlertSilenceKind, commonerrors.NewBadRequest(
					fmt.Sprintf("spec.matchers[%d].value is not a regular expression: %v", i, err)))
			}
			matchesEmpty = re.MatchString("")
		}
		selective = selective || !matchesEmpty
	}
	// A label an alert does not carry has the empty value, so a silence whose matchers all match it would hold
	// every alert; Alertmanager refuses it too.
	if !selective {
		return handleError(v1.AlertSilenceKind, commonerrors.NewBadRequest(
			"spec.matchers: at least one matcher must not match an empty value, or the silence would hold every alert"))
	}
	return admission.Allowed("")
}

// NotificationChannelValidator checks a channel's e-mail addresses and default template, and refuses to delete a
// channel that rules still send to.
type NotificationChannelValidator struct {
	client.Client
	decoder admission.Decoder
}

func (v *NotificationChannelValidator) Handle(ctx context.Context, req admission.Request) admission.Response {
	switch req.Operation {
	case admissionv1.Delete:
		rules := &v1.AlertRuleList{}
		if err := v.List(ctx, rules); err != nil {
			return handleError(v1.NotificationChannelKind, err)
		}
		var refs []string
		for i := range rules.Items {
			if rules.Items[i].SendsTo(req.Name) {
				refs = append(refs, rules.Items[i].Name)
			}
		}
		faultRules := &v1.FaultRuleList{}
		if err := v.List(ctx, faultRules); err != nil {
			return handleError(v1.NotificationChannelKind, err)
		}
		var faultRefs []string
		for i := range faultRules.Items {
			if faultRules.Items[i].SendsTo(req.Name) {
				faultRefs = append(faultRefs, faultRules.Items[i].Name)
			}
		}
		return refuseReferenced(v1.NotificationChannelKind, req.Name, map[string][]string{v1.AlertRuleKind: refs, v1.FaultRuleKind: faultRefs})
	case admissionv1.Create, admissionv1.Update:
	default:
		return admission.Allowed("")
	}
	channel := &v1.NotificationChannel{}
	if err := v.decoder.Decode(req, channel); err != nil {
		return handleError(v1.NotificationChannelKind, err)
	}
	if e := channel.Spec.Email; e != nil {
		for i, r := range e.Recipients {
			if _, err := mail.ParseAddress(r); err != nil {
				return handleError(v1.NotificationChannelKind, commonerrors.NewBadRequest(
					fmt.Sprintf("spec.email.recipients[%d] %q is not an e-mail address", i, r)))
			}
		}
	}
	if ref := channel.Spec.URLSecretRef(); ref != nil && ref.Namespace != common.PrimusSafeNamespace {
		return handleError(v1.NotificationChannelKind, commonerrors.NewBadRequest(fmt.Sprintf(
			"spec.%s.urlSecretRef.namespace %q: the Secret must be in %s", channel.Spec.Type, ref.Namespace, common.PrimusSafeNamespace)))
	}
	if name := channel.Spec.DefaultTemplate; name != "" {
		tmpl := &v1.NotificationTemplate{}
		if err := mustExist(ctx, v.Client, tmpl, name, "spec.defaultTemplate"); err != nil {
			return handleError(v1.NotificationChannelKind, err)
		}
		if tmpl.Spec.ChannelType != channel.Spec.Type {
			return handleError(v1.NotificationChannelKind, commonerrors.NewBadRequest(fmt.Sprintf(
				"spec.defaultTemplate: NotificationTemplate %s is for %s channels, not %s", name, tmpl.Spec.ChannelType, channel.Spec.Type)))
		}
	}
	return admission.Allowed("")
}

// NotificationTemplateValidator renders a template from two sample alerts, a firing one with every field and a
// resolved one with the optional fields empty, which for the json format must both give valid JSON, and refuses
// to delete a template that channels or rules still use. Its channel type cannot change (a rule of the CRD).
type NotificationTemplateValidator struct {
	client.Client
	decoder admission.Decoder
}

func (v *NotificationTemplateValidator) Handle(ctx context.Context, req admission.Request) admission.Response {
	switch req.Operation {
	case admissionv1.Delete:
		return v.refuseUsed(ctx, req.Name)
	case admissionv1.Create, admissionv1.Update:
	default:
		return admission.Allowed("")
	}
	tmpl := &v1.NotificationTemplate{}
	if err := v.decoder.Decode(req, tmpl); err != nil {
		return handleError(v1.NotificationTemplateKind, err)
	}
	for _, sample := range alerting.Samples() {
		if _, err := alerting.Render(tmpl.Spec.Format, tmpl.Spec.Body, sample); err != nil {
			return handleError(v1.NotificationTemplateKind, commonerrors.NewBadRequest(
				fmt.Sprintf("spec.body, rendered for a %s alert: %v", sample.Status, err)))
		}
	}
	return admission.Allowed("")
}

func (v *NotificationTemplateValidator) refuseUsed(ctx context.Context, name string) admission.Response {
	channels := &v1.NotificationChannelList{}
	if err := v.List(ctx, channels); err != nil {
		return handleError(v1.NotificationTemplateKind, err)
	}
	rules := &v1.AlertRuleList{}
	if err := v.List(ctx, rules); err != nil {
		return handleError(v1.NotificationTemplateKind, err)
	}
	refs := map[string][]string{}
	for i := range channels.Items {
		if channels.Items[i].Spec.DefaultTemplate == name {
			refs[v1.NotificationChannelKind] = append(refs[v1.NotificationChannelKind], channels.Items[i].Name)
		}
	}
	for i := range rules.Items {
		if n := rules.Items[i].Spec.Notification; n != nil && n.Template == name {
			refs[v1.AlertRuleKind] = append(refs[v1.AlertRuleKind], rules.Items[i].Name)
		}
	}
	faultRules := &v1.FaultRuleList{}
	if err := v.List(ctx, faultRules); err != nil {
		return handleError(v1.NotificationTemplateKind, err)
	}
	for i := range faultRules.Items {
		if n := faultRules.Items[i].Spec.Notification; n != nil && n.Template == name {
			refs[v1.FaultRuleKind] = append(refs[v1.FaultRuleKind], faultRules.Items[i].Name)
		}
	}
	return refuseReferenced(v1.NotificationTemplateKind, name, refs)
}

// refuseReferenced refuses to delete kind name while the objects in refs, by kind, refer to it.
func refuseReferenced(kind, name string, refs map[string][]string) admission.Response {
	var parts []string
	for _, k := range sortedKeys(refs) {
		if len(refs[k]) > 0 {
			sort.Strings(refs[k])
			parts = append(parts, fmt.Sprintf("%s %s", k, strings.Join(refs[k], ", ")))
		}
	}
	if len(parts) == 0 {
		return admission.Allowed("")
	}
	return handleError(kind, commonerrors.NewConflict(fmt.Sprintf("%s %s is still referenced by %s; change them first",
		kind, name, strings.Join(parts, "; "))))
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
