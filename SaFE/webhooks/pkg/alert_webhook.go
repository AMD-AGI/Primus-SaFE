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

	"github.com/VictoriaMetrics/metricsql"
	admissionv1 "k8s.io/api/admission/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/alerting"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
)

// alertLabelName is what an alert label may be named, as in Prometheus.
var alertLabelName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// AddAlertWebhooks registers the webhooks of the alert center's kinds: AlertRule, AlertSilence, NotificationChannel
// and NotificationTemplate.
func AddAlertWebhooks(mgr ctrlruntime.Manager, server *webhook.Server, decoder admission.Decoder) {
	cli := mgr.GetClient()
	(*server).Register(generateValidatePath(v1.AlertRuleKind), &webhook.Admission{Handler: &AlertRuleValidator{Client: cli, decoder: decoder}})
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
		if _, err := metricsql.Parse(spec.Metric.Expr); err != nil {
			return commonerrors.NewBadRequest(fmt.Sprintf("spec.metric.expr does not parse: %v", err))
		}
	}
	if spec.Log != nil {
		if err := validateLogRule(spec.Log); err != nil {
			return err
		}
	}
	if spec.Subject != nil && !alertLabelName.MatchString(spec.Subject.Key) {
		return commonerrors.NewBadRequest(fmt.Sprintf("spec.subject.key %q is not a label name", spec.Subject.Key))
	}
	for _, k := range sortedKeys(spec.Labels) {
		if !alertLabelName.MatchString(k) {
			return commonerrors.NewBadRequest(fmt.Sprintf("spec.labels: %q is not a label name", k))
		}
	}
	if n := spec.Notification; n != nil {
		for _, name := range n.Channels {
			if err := mustExist(ctx, v.Client, &v1.NotificationChannel{}, name, "spec.notification.channels"); err != nil {
				return err
			}
		}
		if n.Template != "" {
			if err := mustExist(ctx, v.Client, &v1.NotificationTemplate{}, n.Template, "spec.notification.template"); err != nil {
				return err
			}
		}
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

// AlertSilenceMutator records who created a silence and keeps it: on create, the Kubernetes user when the apiserver
// has not recorded the signed-in user; on update, the creator recorded on create.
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
		if v1.GetAnnotation(silence, v1.UserNameAnnotation) == "" {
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
	for i, m := range silence.Spec.Matchers {
		if !alertLabelName.MatchString(m.Name) {
			return handleError(v1.AlertSilenceKind, commonerrors.NewBadRequest(
				fmt.Sprintf("spec.matchers[%d].name %q is not a label name", i, m.Name)))
		}
		if m.IsRegex {
			if _, err := regexp.Compile("^(?:" + m.Value + ")$"); err != nil {
				return handleError(v1.AlertSilenceKind, commonerrors.NewBadRequest(
					fmt.Sprintf("spec.matchers[%d].value is not a regular expression: %v", i, err)))
			}
		}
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
			if n := rules.Items[i].Spec.Notification; n != nil && slices.Contains(n.Channels, req.Name) {
				refs = append(refs, rules.Items[i].Name)
			}
		}
		return refuseReferenced(v1.NotificationChannelKind, req.Name, map[string][]string{v1.AlertRuleKind: refs})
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

// NotificationTemplateValidator renders a template from the sample alert, which for the json format must give
// valid JSON, and refuses to delete a template that channels or rules still use.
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
	if _, err := alerting.Render(tmpl.Spec.Format, tmpl.Spec.Body, alerting.SampleData()); err != nil {
		return handleError(v1.NotificationTemplateKind, commonerrors.NewBadRequest("spec.body: "+err.Error()))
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
