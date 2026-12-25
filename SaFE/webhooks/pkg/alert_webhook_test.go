/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"gotest.tools/assert"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

func alertClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(objs...).Build()
}

// unreachableClient fails every Get and List.
func unreachableClient(t *testing.T) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(newScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return errors.New("apiserver unavailable")
		},
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("apiserver unavailable")
		},
	}).Build()
}

func teamsChannel(name, defaultTemplate string) *v1.NotificationChannel {
	ref := &v1.URLChannel{URLSecretRef: v1.SecretKeyReference{Namespace: "primus-safe", Name: "teams", Key: "url"}}
	return &v1.NotificationChannel{ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1.NotificationChannelSpec{Type: v1.NotificationChannelTeams, Teams: ref, DefaultTemplate: defaultTemplate}}
}

func notificationTemplate(name string, channelType v1.NotificationChannelType, format v1.NotificationTemplateFormat, body string) *v1.NotificationTemplate {
	return &v1.NotificationTemplate{ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1.NotificationTemplateSpec{ChannelType: channelType, Format: format, Body: body}}
}

func metricRule(name, expr string) *v1.AlertRule {
	return &v1.AlertRule{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.AlertRuleSpec{
		Type: v1.AlertRuleMetric, Severity: v1.AlertSeverityWarning, Metric: &v1.MetricRule{Expr: expr}}}
}

// logRule is a log rule over a 5-minute window unless log names another.
func logRule(name string, log v1.LogRule) *v1.AlertRule {
	if log.Window.Duration == 0 {
		log.Window = metav1.Duration{Duration: 5 * time.Minute}
	}
	return &v1.AlertRule{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.AlertRuleSpec{
		Type: v1.AlertRuleLog, Severity: v1.AlertSeverityCritical, Log: &log}}
}

func withNotification(rule *v1.AlertRule, template string, channels ...string) *v1.AlertRule {
	rule.Spec.Notification = &v1.AlertNotification{Channels: channels, Template: template}
	return rule
}

// badRequest is a request whose object does not decode.
func badRequest(op admissionv1.Operation) admission.Request {
	return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Operation: op, Object: runtime.RawExtension{Raw: []byte("{")}}}
}

func deleteRequest(name string) admission.Request {
	return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{Operation: admissionv1.Delete, Name: name}}
}

func assertRefused(t *testing.T, resp admission.Response, want string) {
	t.Helper()
	assert.Assert(t, !resp.Allowed, "want refused with %q", want)
	assert.Assert(t, strings.Contains(resp.Result.Message, want), "message %q does not mention %q", resp.Result.Message, want)
}

// The taint of a node is named after the rule, so a rule with a fault block has a shorter name; one without may keep
// the CRD's 63 characters.
func TestAlertRuleValidatorBoundsTheNameOfARuleWithAFault(t *testing.T) {
	v := &AlertRuleValidator{Client: alertClient(t), decoder: newDecoder(t)}
	for _, tc := range []struct {
		length  int
		fault   bool
		refused bool
	}{{v1.MaxFaultRuleName, true, false}, {v1.MaxFaultRuleName + 1, true, true}, {63, false, false}} {
		rule := metricRule(strings.Repeat("a", tc.length), "up == 0")
		if tc.fault {
			rule.Spec.Fault = &v1.AlertFault{Action: "taint"}
		}
		resp := v.Handle(context.Background(), newRequest(t, admissionv1.Create, rule, nil))
		if tc.refused {
			assertRefused(t, resp, "at most 45 characters")
		} else {
			assert.Assert(t, resp.Allowed, "%d characters: %v", tc.length, resp.Result)
		}
	}
}

func TestAlertRuleValidator(t *testing.T) {
	mail := &v1.NotificationChannel{ObjectMeta: metav1.ObjectMeta{Name: "mail"}, Spec: v1.NotificationChannelSpec{
		Type: v1.NotificationChannelEmail, Email: &v1.EmailChannel{Recipients: []string{"oncall@example.com"}}}}
	cli := alertClient(t, teamsChannel("oncall", ""), mail, notificationTemplate("card", v1.NotificationChannelTeams, v1.NotificationTemplateJSON, `{}`))
	v := &AlertRuleValidator{Client: cli, decoder: newDecoder(t)}
	ctx := context.Background()

	bySelector := metricRule("gpu-hot", "max(gpu_temp) > 90")
	bySelector.Spec.Clusters.Selector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
		{Key: "tier", Operator: metav1.LabelSelectorOpIn, Values: []string{"prod"}}}}
	badSelector := metricRule("gpu-hot", "max(gpu_temp) > 90")
	badSelector.Spec.Clusters.Selector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
		{Key: "tier", Operator: "Near"}}}
	subject := metricRule("gpu-hot", "max by (node) (gpu_temp) > 90")
	subject.Spec.Subject = &v1.AlertRuleSubject{Key: "node"}
	badSubject := metricRule("gpu-hot", "max by (node) (gpu_temp) > 90")
	badSubject.Spec.Subject = &v1.AlertRuleSubject{Key: "node-name"}
	badLabel := metricRule("gpu-hot", "max(gpu_temp) > 90")
	badLabel.Spec.Labels = map[string]string{"team": "infra", "on call": "yes"}
	platformLabel := metricRule("gpu-hot", "max(gpu_temp) > 90")
	platformLabel.Spec.Labels = map[string]string{"team": "infra", "severity": "info"}
	annotated := metricRule("gpu-hot", "max by (node) (gpu_temp) > 90")
	annotated.Spec.Annotations = map[string]string{"summary": "GPU of {{ $labels.node }} at {{ $value | humanize }}"}
	badAnnotation := metricRule("gpu-hot", "max by (node) (gpu_temp) > 90")
	badAnnotation.Spec.Annotations = map[string]string{"summary": "GPU of {{ $labels.node "}
	longValue := metricRule("gpu-hot", "max by (node) (gpu_temp) > 90")
	longValue.Spec.Annotations = map[string]string{"runbook": strings.Repeat("r", maxRuleValueBytes+1)}
	largeText := metricRule("gpu-hot", "max by (node) (gpu_temp) > 90")
	largeText.Spec.Annotations = map[string]string{}
	for i := range 5 {
		largeText.Spec.Annotations["a"+strconv.Itoa(i)] = strings.Repeat("t", maxRuleValueBytes)
	}
	rangeAnnotation := metricRule("gpu-hot", "max by (node) (gpu_temp) > 90")
	rangeAnnotation.Spec.Annotations = map[string]string{"summary": "{{ range 9223372036854775807 }}{{ end }}"}
	nestedRange := metricRule("gpu-hot", "max by (node) (gpu_temp) > 90")
	nestedRange.Spec.Annotations = map[string]string{"summary": "{{ if true }}{{ with $labels }}{{ range $i := 99999999 }}x{{ end }}{{ end }}{{ end }}"}
	labelRange := metricRule("gpu-hot", "max by (node) (gpu_temp) > 90")
	labelRange.Spec.Annotations = map[string]string{"summary": "{{ range $k, $v := $labels }}{{ $k }}={{ $v }} {{ end }}"}
	templatedLabel := metricRule("gpu-hot", "max by (node) (gpu_temp) > 90")
	templatedLabel.Spec.Labels = map[string]string{"team": "infra", "host": "{{ $labels.node }}"}
	badLabelValue := metricRule("gpu-hot", "max by (node) (gpu_temp) > 90")
	badLabelValue.Spec.Labels = map[string]string{"team": "{{ $labels.node "}
	duration := func(d time.Duration) *metav1.Duration { return &metav1.Duration{Duration: d} }
	negativeFor := metricRule("gpu-hot", "up == 0")
	negativeFor.Spec.Metric.For = duration(-time.Minute)
	negativeKeep := metricRule("gpu-hot", "up == 0")
	negativeKeep.Spec.Metric.KeepFiringFor = duration(-time.Minute)
	positive := metricRule("gpu-hot", "up == 0")
	positive.Spec.Metric.For, positive.Spec.Metric.KeepFiringFor = duration(5*time.Minute), duration(0)
	window := func(d time.Duration) *v1.AlertRule {
		r := logRule("oom", v1.LogRule{Source: v1.LogRuleContainer, Pattern: "OOM"})
		r.Spec.Log.Window.Duration = d
		return r
	}

	cases := []struct {
		name string
		rule *v1.AlertRule
		want string
	}{
		{name: "a MetricsQL expression", rule: metricRule("gpu-hot", `rate(node_cpu_seconds_total{mode!="idle"}[5m]) > 0.9`)},
		{name: "an expression that does not parse", rule: metricRule("gpu-hot", "max(gpu_temp > "), want: "spec.metric.expr does not parse"},
		{name: "a cluster selector", rule: bySelector},
		{name: "a cluster selector with an unknown operator", rule: badSelector, want: "spec.clusters.selector"},
		{name: "a subject key", rule: subject},
		{name: "a subject key that is not a label name", rule: badSubject, want: `spec.subject.key "node-name"`},
		{name: "a label that is not a label name", rule: badLabel, want: `spec.labels: "on call"`},
		{name: "a log rule on the message", rule: logRule("oom", v1.LogRule{Source: v1.LogRuleContainer, Pattern: "OOM"})},
		{name: "a log rule on an event field",
			rule: logRule("evicted", v1.LogRule{Source: v1.LogRuleEvent, Pattern: "Evicted", TargetField: "reason"})},
		{name: "a log rule on a field its source lacks",
			rule: logRule("evicted", v1.LogRule{Source: v1.LogRuleContainer, Pattern: "Evicted", TargetField: "reason"}),
			want: `spec.log.targetField "reason" is not a field of container`},
		{name: "a regular expression pattern",
			rule: logRule("xid", v1.LogRule{Source: v1.LogRuleContainer, Pattern: `Xid \d+`, PatternType: v1.LogPatternRegex})},
		{name: "a pattern that does not compile",
			rule: logRule("xid", v1.LogRule{Source: v1.LogRuleContainer, Pattern: `Xid (\d+`, PatternType: v1.LogPatternRegex}),
			want: "spec.log.pattern is not a regular expression"},
		{name: "a contains pattern is not compiled",
			rule: logRule("xid", v1.LogRule{Source: v1.LogRuleContainer, Pattern: `Xid (`, PatternType: v1.LogPatternContains})},
		{name: "a channel and a template that exist", rule: withNotification(metricRule("gpu-hot", "up == 0"), "card", "oncall")},
		{name: "a channel that does not exist",
			rule: withNotification(metricRule("gpu-hot", "up == 0"), "", "oncall", "pager"),
			want: "spec.notification.channels: NotificationChannel pager does not exist"},
		{name: "a template that does not exist",
			rule: withNotification(metricRule("gpu-hot", "up == 0"), "plain", "oncall"),
			want: "spec.notification.template: NotificationTemplate plain does not exist"},
		{name: "a template for another type than a channel's",
			rule: withNotification(metricRule("gpu-hot", "up == 0"), "card", "oncall", "mail"),
			want: "NotificationTemplate card is for teams channels, and channel mail is email"},
		{name: "channels of two types without a template", rule: withNotification(metricRule("gpu-hot", "up == 0"), "", "oncall", "mail")},
		{name: "a label the platform sets", rule: platformLabel, want: `spec.labels: "severity" is set by the platform`},
		{name: "an annotation with vmalert's variables and functions", rule: annotated},
		{name: "an annotation that does not parse", rule: badAnnotation, want: "spec.annotations[summary] is not a template"},
		{name: "an annotation that ranges over a number", rule: rangeAnnotation, want: "spec.annotations[summary] is not a template"},
		{name: "a nested range over a number", rule: nestedRange, want: "spec.annotations[summary] is not a template"},
		{name: "a range over the labels", rule: labelRange},
		{name: "an annotation over 4096 bytes", rule: longValue, want: "spec.annotations[runbook] is longer than 4096 bytes"},
		{name: "annotations over 16 KiB together", rule: largeText, want: "longer than 16384 bytes together"},
		{name: "label values as literals and as templates", rule: templatedLabel},
		{name: "a label value that does not parse", rule: badLabelValue, want: "spec.labels[team] is not a template"},
		{name: "a negative for", rule: negativeFor, want: "spec.metric.for is negative"},
		{name: "a negative keepFiringFor", rule: negativeKeep, want: "spec.metric.keepFiringFor is negative"},
		{name: "a for and a keepFiringFor of zero or more", rule: positive},
		{name: "a window of zero", rule: window(0), want: "spec.log.window 0s is not in (0, 24h0m0s]"},
		{name: "a negative window", rule: window(-time.Minute), want: "spec.log.window -1m0s"},
		{name: "a window of a day", rule: window(24 * time.Hour)},
		{name: "a window of more than a day", rule: window(25 * time.Hour), want: "spec.log.window 25h0m0s"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for _, op := range []admissionv1.Operation{admissionv1.Create, admissionv1.Update} {
				resp := v.Handle(ctx, newRequest(t, op, c.rule, c.rule))
				if c.want == "" {
					assert.Assert(t, resp.Allowed, "%s: %v", op, resp.Result)
				} else {
					assertRefused(t, resp, c.want)
				}
			}
		})
	}

	t.Run("a rule being deleted is not checked", func(t *testing.T) {
		rule := metricRule("gpu-hot", "max(")
		now := metav1.Now()
		rule.DeletionTimestamp = &now
		rule.Finalizers = []string{"primus-safe.amd.com/alert"}
		assert.Assert(t, v.Handle(ctx, newRequest(t, admissionv1.Update, rule, rule)).Allowed)
	})
	t.Run("a delete is not checked", func(t *testing.T) {
		assert.Assert(t, v.Handle(ctx, deleteRequest("gpu-hot")).Allowed)
	})
	t.Run("an object that does not decode", func(t *testing.T) {
		assert.Assert(t, !v.Handle(ctx, badRequest(admissionv1.Create)).Allowed)
	})
	t.Run("a lookup that fails", func(t *testing.T) {
		failing := &AlertRuleValidator{Client: unreachableClient(t), decoder: newDecoder(t)}
		rule := withNotification(metricRule("gpu-hot", "up == 0"), "", "oncall")
		assertRefused(t, failing.Handle(ctx, newRequest(t, admissionv1.Create, rule, nil)), "apiserver unavailable")
	})
}

func silence(annotations, labels map[string]string, matchers ...v1.AlertMatcher) *v1.AlertSilence {
	start := metav1.NewTime(time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC))
	return &v1.AlertSilence{
		ObjectMeta: metav1.ObjectMeta{Name: "maintenance", Annotations: annotations, Labels: labels},
		Spec:       v1.AlertSilenceSpec{Matchers: matchers, StartsAt: start, EndsAt: metav1.NewTime(start.Add(time.Hour))},
	}
}

// patched applies resp's patches to the silence in req and returns the result.
func patched(t *testing.T, req admission.Request, resp admission.Response) *v1.AlertSilence {
	t.Helper()
	assert.Assert(t, resp.Allowed, "%v", resp.Result)
	doc := map[string]any{}
	assert.NilError(t, json.Unmarshal(req.Object.Raw, &doc))
	for _, p := range resp.Patches {
		applyPatch(t, doc, p.Operation, p.Path, p.Value)
	}
	raw, err := json.Marshal(doc)
	assert.NilError(t, err)
	out := &v1.AlertSilence{}
	assert.NilError(t, json.Unmarshal(raw, out))
	return out
}

// applyPatch applies one JSON patch operation on an object path, enough for metadata maps.
func applyPatch(t *testing.T, doc map[string]any, op, path string, value any) {
	t.Helper()
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	for i := range parts {
		parts[i] = strings.ReplaceAll(strings.ReplaceAll(parts[i], "~1", "/"), "~0", "~")
	}
	node := doc
	for _, p := range parts[:len(parts)-1] {
		next, ok := node[p].(map[string]any)
		if !ok {
			next = map[string]any{}
			node[p] = next
		}
		node = next
	}
	last := parts[len(parts)-1]
	switch op {
	case "remove":
		delete(node, last)
	case "add", "replace":
		node[last] = value
	default:
		t.Fatalf("unexpected patch operation %s", op)
	}
}

func TestAlertSilenceMutatorRecordsTheCreator(t *testing.T) {
	m := &AlertSilenceMutator{decoder: newDecoder(t)}
	ctx := context.Background()
	kubeUser := authenticationv1.UserInfo{Username: "system:serviceaccount:ops:sre-bot"}

	t.Run("a silence written directly records the Kubernetes user", func(t *testing.T) {
		req := newRequest(t, admissionv1.Create, silence(nil, nil), nil)
		req.UserInfo = kubeUser
		got := patched(t, req, m.Handle(ctx, req))
		assert.Equal(t, v1.GetAnnotation(got, v1.UserNameAnnotation), kubeUser.Username)
	})
	t.Run("a silence the apiserver wrote keeps the signed-in user", func(t *testing.T) {
		req := newRequest(t, admissionv1.Create, silence(map[string]string{v1.UserNameAnnotation: "alice"}, map[string]string{v1.UserIdLabel: "u-1"}), nil)
		req.UserInfo = authenticationv1.UserInfo{Username: "system:serviceaccount:primus-safe:apiserver"}
		got := patched(t, req, m.Handle(ctx, req))
		assert.Equal(t, v1.GetAnnotation(got, v1.UserNameAnnotation), "alice")
		assert.Equal(t, v1.GetLabel(got, v1.UserIdLabel), "u-1")
	})
	t.Run("anyone else cannot name another creator", func(t *testing.T) {
		req := newRequest(t, admissionv1.Create, silence(map[string]string{v1.UserNameAnnotation: "alice"}, map[string]string{v1.UserIdLabel: "u-1"}), nil)
		req.UserInfo = kubeUser
		got := patched(t, req, m.Handle(ctx, req))
		assert.Equal(t, v1.GetAnnotation(got, v1.UserNameAnnotation), kubeUser.Username)
		assert.Equal(t, v1.GetLabel(got, v1.UserIdLabel), "")
	})
	t.Run("the platform without a name records itself", func(t *testing.T) {
		req := newRequest(t, admissionv1.Create, silence(nil, nil), nil)
		req.UserInfo = authenticationv1.UserInfo{Username: "system:serviceaccount:primus-safe:apiserver"}
		got := patched(t, req, m.Handle(ctx, req))
		assert.Equal(t, v1.GetAnnotation(got, v1.UserNameAnnotation), "system:serviceaccount:primus-safe:apiserver")
	})
	t.Run("an update cannot change the creator", func(t *testing.T) {
		old := silence(map[string]string{v1.UserNameAnnotation: "alice"}, map[string]string{v1.UserIdLabel: "u-1"})
		changed := silence(map[string]string{v1.UserNameAnnotation: "mallory", "note": "kept"}, nil)
		req := newRequest(t, admissionv1.Update, changed, old)
		got := patched(t, req, m.Handle(ctx, req))
		assert.Equal(t, v1.GetAnnotation(got, v1.UserNameAnnotation), "alice")
		assert.Equal(t, v1.GetLabel(got, v1.UserIdLabel), "u-1")
		assert.Equal(t, v1.GetAnnotation(got, "note"), "kept")
	})
	t.Run("an update cannot add a creator the silence did not have", func(t *testing.T) {
		old := silence(nil, nil)
		changed := silence(map[string]string{v1.UserNameAnnotation: "mallory"}, map[string]string{v1.UserIdLabel: "u-2"})
		req := newRequest(t, admissionv1.Update, changed, old)
		got := patched(t, req, m.Handle(ctx, req))
		assert.Equal(t, v1.GetAnnotation(got, v1.UserNameAnnotation), "")
		assert.Equal(t, v1.GetLabel(got, v1.UserIdLabel), "")
	})
	t.Run("a delete is let through", func(t *testing.T) {
		req := newRequest(t, admissionv1.Delete, silence(nil, nil), nil)
		resp := m.Handle(ctx, req)
		assert.Assert(t, resp.Allowed)
		assert.Equal(t, len(resp.Patches), 0)
	})
	t.Run("objects that do not decode", func(t *testing.T) {
		assert.Assert(t, !m.Handle(ctx, badRequest(admissionv1.Create)).Allowed)
		req := newRequest(t, admissionv1.Update, silence(nil, nil), nil)
		req.OldObject = runtime.RawExtension{Raw: []byte("{")}
		assert.Assert(t, !m.Handle(ctx, req).Allowed)
	})
}

func TestAlertSilenceValidator(t *testing.T) {
	v := &AlertSilenceValidator{decoder: newDecoder(t)}
	ctx := context.Background()
	cases := []struct {
		name     string
		matchers []v1.AlertMatcher
		want     string
	}{
		{name: "an equality matcher", matchers: []v1.AlertMatcher{{Name: "alertname", Value: "GPU (hot"}}},
		{name: "a regular expression matcher", matchers: []v1.AlertMatcher{{Name: "node", Value: "gpu-0[1-4]", IsRegex: true}}},
		{name: "a matcher name that is not a label name", matchers: []v1.AlertMatcher{{Name: "alert name", Value: "x"}},
			want: `spec.matchers[0].name "alert name"`},
		{name: "a regular expression that does not compile",
			matchers: []v1.AlertMatcher{{Name: "alertname", Value: "x"}, {Name: "node", Value: "gpu-(", IsRegex: true}},
			want:     "spec.matchers[1].value is not a regular expression"},
		{name: "only matchers of the empty value",
			matchers: []v1.AlertMatcher{{Name: "team", Value: ".*", IsRegex: true}, {Name: "owner", Value: ""}},
			want:     "at least one matcher must not match an empty value"},
		{name: "an empty-value matcher beside a selective one",
			matchers: []v1.AlertMatcher{{Name: "team", Value: ""}, {Name: "node", Value: "gpu-.+", IsRegex: true}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resp := v.Handle(ctx, newRequest(t, admissionv1.Create, silence(nil, nil, c.matchers...), nil))
			if c.want == "" {
				assert.Assert(t, resp.Allowed, "%v", resp.Result)
			} else {
				assertRefused(t, resp, c.want)
			}
		})
	}
	assert.Assert(t, v.Handle(ctx, deleteRequest("maintenance")).Allowed)
	assert.Assert(t, !v.Handle(ctx, badRequest(admissionv1.Update)).Allowed)
}

func TestNotificationChannelValidator(t *testing.T) {
	cli := alertClient(t,
		notificationTemplate("card", v1.NotificationChannelTeams, v1.NotificationTemplateJSON, `{}`),
		notificationTemplate("payload", v1.NotificationChannelWebhook, v1.NotificationTemplateJSON, `{}`),
		withNotification(metricRule("gpu-hot", "up == 0"), "", "oncall"),
		withNotification(metricRule("disk-full", "up == 0"), "", "storage", "oncall"),
		metricRule("silent", "up == 0"),
	)
	v := &NotificationChannelValidator{Client: cli, decoder: newDecoder(t)}
	ctx := context.Background()

	email := func(recipients ...string) *v1.NotificationChannel {
		return &v1.NotificationChannel{ObjectMeta: metav1.ObjectMeta{Name: "mail"}, Spec: v1.NotificationChannelSpec{
			Type: v1.NotificationChannelEmail, Email: &v1.EmailChannel{Recipients: recipients}}}
	}
	cases := []struct {
		name    string
		channel *v1.NotificationChannel
		want    string
	}{
		{name: "a channel without a default template", channel: teamsChannel("oncall", "")},
		{name: "a default template for its type", channel: teamsChannel("oncall", "card")},
		{name: "a default template that does not exist", channel: teamsChannel("oncall", "plain"),
			want: "spec.defaultTemplate: NotificationTemplate plain does not exist"},
		{name: "a default template for another type", channel: teamsChannel("oncall", "payload"),
			want: "NotificationTemplate payload is for webhook channels, not teams"},
		{name: "e-mail addresses", channel: email("oncall@amd.com", "SRE <sre@amd.com>")},
		{name: "a recipient that is not an e-mail address", channel: email("oncall@amd.com", "sre team"),
			want: `spec.email.recipients[1] "sre team"`},
		{name: "a URL in a Secret of another namespace", channel: func() *v1.NotificationChannel {
			ch := teamsChannel("oncall", "")
			ch.Spec.Teams.URLSecretRef.Namespace = "kube-system"
			return ch
		}(), want: `spec.teams.urlSecretRef.namespace "kube-system": the Secret must be in primus-safe`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for _, op := range []admissionv1.Operation{admissionv1.Create, admissionv1.Update} {
				resp := v.Handle(ctx, newRequest(t, op, c.channel, c.channel))
				if c.want == "" {
					assert.Assert(t, resp.Allowed, "%s: %v", op, resp.Result)
				} else {
					assertRefused(t, resp, c.want)
				}
			}
		})
	}

	t.Run("a channel rules send to cannot be deleted", func(t *testing.T) {
		resp := v.Handle(ctx, deleteRequest("oncall"))
		assertRefused(t, resp, "NotificationChannel oncall is still referenced by AlertRule disk-full, gpu-hot")
		assert.Equal(t, resp.Result.Code, int32(409))
	})
	t.Run("a channel no rule sends to can be deleted", func(t *testing.T) {
		assert.Assert(t, v.Handle(ctx, deleteRequest("pager")).Allowed)
	})
	t.Run("a connect is let through", func(t *testing.T) {
		req := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{Operation: admissionv1.Connect}}
		assert.Assert(t, v.Handle(ctx, req).Allowed)
	})
	t.Run("an object that does not decode", func(t *testing.T) {
		assert.Assert(t, !v.Handle(ctx, badRequest(admissionv1.Create)).Allowed)
	})
	t.Run("lookups that fail", func(t *testing.T) {
		failing := &NotificationChannelValidator{Client: unreachableClient(t), decoder: newDecoder(t)}
		assertRefused(t, failing.Handle(ctx, deleteRequest("oncall")), "apiserver unavailable")
		assertRefused(t, failing.Handle(ctx, newRequest(t, admissionv1.Create, teamsChannel("oncall", "card"), nil)), "apiserver unavailable")
	})
}

func TestNotificationTemplateValidator(t *testing.T) {
	cli := alertClient(t,
		teamsChannel("oncall", "card"),
		teamsChannel("infra", "card"),
		teamsChannel("storage", ""),
		withNotification(metricRule("gpu-hot", "up == 0"), "card", "storage"),
		withNotification(metricRule("disk-full", "up == 0"), "", "storage"),
	)
	v := &NotificationTemplateValidator{Client: cli, decoder: newDecoder(t)}
	ctx := context.Background()

	cases := []struct {
		name string
		tmpl *v1.NotificationTemplate
		want string
	}{
		{name: "a text template", tmpl: notificationTemplate("plain", v1.NotificationChannelEmail, v1.NotificationTemplateText,
			"[{{ .Severity }}] {{ .Title }} on {{ .Cluster }}")},
		{name: "a JSON template that escapes its values", tmpl: notificationTemplate("card", v1.NotificationChannelTeams,
			v1.NotificationTemplateJSON, `{"title": {{ json .Title }}, "text": {{ json .Message }}}`)},
		{name: "a JSON template that leaves a value unescaped", tmpl: notificationTemplate("card", v1.NotificationChannelTeams,
			v1.NotificationTemplateJSON, `{"text": "{{ .Message }}"}`), want: "spec.body, rendered for a firing alert: the rendered template is not valid JSON"},
		{name: "a JSON template that breaks only on a resolved alert without the label", tmpl: notificationTemplate("card", v1.NotificationChannelTeams,
			v1.NotificationTemplateJSON, `{"text": {{ json .Message }}{{ if eq .Status "resolved" }}, "resolved": {{ .FiredAt }}{{ end }}, "gpu": {{ .Labels.gpu }}}`),
			want: "spec.body, rendered for a resolved alert: the rendered template is not valid JSON"},
		{name: "a template that does not parse", tmpl: notificationTemplate("plain", v1.NotificationChannelEmail,
			v1.NotificationTemplateText, "{{ .Title "), want: "spec.body"},
		{name: "a range over a number behind a condition no sample meets", tmpl: notificationTemplate("plain", v1.NotificationChannelEmail,
			v1.NotificationTemplateText, `{{ if eq .Cluster "never" }}{{ range 1000000000 }}x{{ end }}{{ end }}`),
			want: "a range over a number is not allowed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resp := v.Handle(ctx, newRequest(t, admissionv1.Create, c.tmpl, nil))
			if c.want == "" {
				assert.Assert(t, resp.Allowed, "%v", resp.Result)
			} else {
				assertRefused(t, resp, c.want)
			}
		})
	}

	t.Run("a template channels and rules use cannot be deleted", func(t *testing.T) {
		assertRefused(t, v.Handle(ctx, deleteRequest("card")),
			"NotificationTemplate card is still referenced by AlertRule gpu-hot; NotificationChannel infra, oncall")
	})
	t.Run("an unused template can be deleted", func(t *testing.T) {
		assert.Assert(t, v.Handle(ctx, deleteRequest("plain")).Allowed)
	})
	t.Run("a connect is let through", func(t *testing.T) {
		req := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{Operation: admissionv1.Connect}}
		assert.Assert(t, v.Handle(ctx, req).Allowed)
	})
	t.Run("an object that does not decode", func(t *testing.T) {
		assert.Assert(t, !v.Handle(ctx, badRequest(admissionv1.Update)).Allowed)
	})
	t.Run("lookups that fail", func(t *testing.T) {
		failing := &NotificationTemplateValidator{Client: unreachableClient(t), decoder: newDecoder(t)}
		assertRefused(t, failing.Handle(ctx, deleteRequest("card")), "apiserver unavailable")
		onlyRules := &NotificationTemplateValidator{decoder: newDecoder(t), Client: fake.NewClientBuilder().WithScheme(newScheme(t)).
			WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*v1.AlertRuleList); ok {
						return errors.New("apiserver unavailable")
					}
					return c.List(ctx, list, opts...)
				},
			}).Build()}
		assertRefused(t, onlyRules.Handle(ctx, deleteRequest("card")), "apiserver unavailable")
	})
}
