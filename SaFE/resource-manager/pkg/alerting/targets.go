/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package alerting

import (
	"context"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/alerting"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/model"
	alerttopic "github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/topic/alert"
)

const topicAlert = model.TopicAlert

var deliveryUID = alerttopic.UID

// AlertID is an alert's id in the alert center: its cluster and the object's name without its prefix.
func AlertID(cluster, object string) string {
	return cluster + "." + strings.TrimPrefix(object, v1.AlertNamePrefix)
}

// silenced reports whether a silence active at now matches every one of its matchers to labels.
func (d *Dispatcher) silenced(ctx context.Context, set labels.Set, now time.Time) (bool, error) {
	silences := &v1.AlertSilenceList{}
	if err := d.client.List(ctx, silences); err != nil {
		return false, err
	}
	at := metav1.NewTime(now)
	for i := range silences.Items {
		s := &silences.Items[i]
		if s.Active(at) && d.silences.matchesAll(s.Spec.Matchers, set) {
			return true, nil
		}
	}
	return false, nil
}

// maxCachedRegexps bounds the compiled matchers kept; the cache starts again once it is full.
const maxCachedRegexps = 1000

// regexCache keeps the silences' regular expressions compiled, anchored as Alertmanager anchors them; nil for one
// that does not compile.
type regexCache struct {
	mu    sync.Mutex
	byPat map[string]*regexp.Regexp
}

// get is the expression of a pattern, compiled once; nil when it does not compile.
func (c *regexCache) get(pattern string) *regexp.Regexp {
	c.mu.Lock()
	defer c.mu.Unlock()
	if re, ok := c.byPat[pattern]; ok {
		return re
	}
	if c.byPat == nil || len(c.byPat) >= maxCachedRegexps {
		c.byPat = map[string]*regexp.Regexp{}
	}
	re, err := regexp.Compile("^(?:" + pattern + ")$")
	if err != nil {
		re = nil
	}
	c.byPat[pattern] = re
	return re
}

// matchesAll reports whether every matcher matches set; a silence without matchers matches nothing.
func (c *regexCache) matchesAll(matchers []v1.AlertMatcher, set labels.Set) bool {
	if len(matchers) == 0 {
		return false
	}
	for _, m := range matchers {
		value := set[m.Name]
		if !m.IsRegex {
			if value != m.Value {
				return false
			}
			continue
		}
		re := c.get(m.Value)
		if re == nil || !re.MatchString(value) {
			return false
		}
	}
	return true
}

// target is one destination of an alert's notifications.
type target struct {
	// destination identifies it in the notification's uid: channel/<name> or email/<address>.
	destination string
	channel     string
	channelType v1.NotificationChannelType
	urlSecret   *v1.SecretKeyReference
	recipients  []string
	format      v1.NotificationTemplateFormat
	body        string
}

// targets are the destinations of an alert: the channels of its rule, or the default channels for an alert that
// does not come from an AlertRule, each with the rule's template, else the channel's, else the built-in one of its
// type; and, for an alert about a SaFE Workload, its owner and the managers of its workspace by e-mail. An alert of
// an AlertRule that was deleted, which carries the rule label the alert controller renders, has no channel: it
// does not fall back to the default ones.
func (d *Dispatcher) targets(ctx context.Context, alert *v1.Alert, rule *v1.AlertRule) ([]target, error) {
	var names []string
	ruleTemplate := ""
	if rule != nil {
		if n := rule.Spec.Notification; n != nil {
			names, ruleTemplate = n.Channels, n.Template
		}
	} else if alert.Status.Labels["rule"] == "" {
		channels := &v1.NotificationChannelList{}
		if err := d.client.List(ctx, channels, client.MatchingLabels{v1.NotificationChannelDefaultLabel: "true"}); err != nil {
			return nil, err
		}
		for i := range channels.Items {
			names = append(names, channels.Items[i].Name)
		}
		sort.Strings(names)
	}
	var out []target
	for _, name := range names {
		ch := &v1.NotificationChannel{}
		if err := d.client.Get(ctx, client.ObjectKey{Name: name}, ch); apierrors.IsNotFound(err) {
			klog.V(2).Infof("[alert-dispatch] channel %s of rule %s does not exist", name, alert.Status.Rule)
			continue
		} else if err != nil {
			return nil, err
		}
		if ch.Spec.Disabled {
			continue
		}
		t := target{destination: "channel/" + name, channel: name, channelType: ch.Spec.Type, urlSecret: ch.Spec.URLSecretRef()}
		if ch.Spec.Email != nil {
			t.recipients = ch.Spec.Email.Recipients
		}
		var err error
		if t.format, t.body, err = d.template(ctx, ch, ruleTemplate); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	if d.cfg.WorkloadRecipients && alert.Status.Subject.Kind == v1.AlertSubjectWorkload && alert.Status.Subject.ID != "" {
		emails, err := d.workloadRecipients(ctx, alert.Status.Subject.ID)
		if err != nil {
			return nil, err
		}
		format, body := alerting.BuiltinTemplate(v1.NotificationChannelEmail)
		for _, email := range emails {
			out = append(out, target{destination: "email/" + email, channelType: v1.NotificationChannelEmail,
				recipients: []string{email}, format: format, body: body})
		}
	}
	return out, nil
}

// maxFiringRecords bounds the delivery records of an alert read to find where its firing went.
const maxFiringRecords = 500

// firedTargets are the destinations a firing was sent to, from its delivery records: the channel's current template
// when the channel is still there, else the built-in one of its type. A channel disabled since is left out.
func (d *Dispatcher) firedTargets(ctx context.Context, alertID, firing string, rule *v1.AlertRule) ([]target, error) {
	records, err := d.db.ListNotificationsByName(ctx, topicAlert, alertID, maxFiringRecords)
	if err != nil {
		return nil, err
	}
	ruleTemplate := ""
	if rule != nil && rule.Spec.Notification != nil {
		ruleTemplate = rule.Spec.Notification.Template
	}
	seen := map[string]bool{}
	var out []target
	for _, r := range records {
		del, err := alerttopic.Decode(r.Data)
		if err != nil || del.Kind != alerttopic.KindAlert || del.State != v1.AlertStateFiring || del.Firing != firing ||
			del.Destination == "" || seen[del.Destination] {
			continue
		}
		seen[del.Destination] = true
		t := target{destination: del.Destination, channel: del.Channel, channelType: del.ChannelType, urlSecret: del.URLSecret,
			recipients: del.Recipients}
		t.format, t.body = alerting.BuiltinTemplate(t.channelType)
		if t.channel != "" {
			ch := &v1.NotificationChannel{}
			if err := d.client.Get(ctx, client.ObjectKey{Name: t.channel}, ch); err == nil {
				if ch.Spec.Disabled {
					continue
				}
				if ch.Spec.Type == t.channelType {
					if t.format, t.body, err = d.template(ctx, ch, ruleTemplate); err != nil {
						return nil, err
					}
				}
			} else if !apierrors.IsNotFound(err) {
				return nil, err
			}
		}
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].destination < out[j].destination })
	return out, nil
}

// template is the template of a channel: the rule's when it is for the channel's type, else the channel's default,
// else the built-in one of the type. A template that does not exist falls through to the next.
func (d *Dispatcher) template(ctx context.Context, ch *v1.NotificationChannel, ruleTemplate string) (v1.NotificationTemplateFormat, string, error) {
	for _, name := range []string{ruleTemplate, ch.Spec.DefaultTemplate} {
		if name == "" {
			continue
		}
		tmpl := &v1.NotificationTemplate{}
		if err := d.client.Get(ctx, client.ObjectKey{Name: name}, tmpl); apierrors.IsNotFound(err) {
			continue
		} else if err != nil {
			return "", "", err
		}
		if tmpl.Spec.ChannelType == ch.Spec.Type {
			format := tmpl.Spec.Format
			if format == "" {
				format = v1.NotificationTemplateText
			}
			return format, tmpl.Spec.Body, nil
		}
	}
	format, body := alerting.BuiltinTemplate(ch.Spec.Type)
	return format, body, nil
}

// workloadRecipients are the e-mail addresses of a workload's owner and the managers of its workspace who take
// notifications; none when the workload is gone.
func (d *Dispatcher) workloadRecipients(ctx context.Context, id string) ([]string, error) {
	workload := &v1.Workload{}
	if err := d.client.Get(ctx, client.ObjectKey{Name: id}, workload); apierrors.IsNotFound(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	users := []string{v1.GetUserId(workload)}
	if ws := workload.Spec.Workspace; ws != "" {
		workspace := &v1.Workspace{}
		if err := d.client.Get(ctx, client.ObjectKey{Name: ws}, workspace); err == nil {
			users = append(users, workspace.Spec.Managers...)
		} else if !apierrors.IsNotFound(err) {
			return nil, err
		}
	}
	seen := map[string]bool{}
	var out []string
	for _, id := range users {
		if id == "" {
			continue
		}
		user := &v1.User{}
		if err := d.client.Get(ctx, client.ObjectKey{Name: id}, user); apierrors.IsNotFound(err) {
			continue
		} else if err != nil {
			return nil, err
		}
		email := v1.GetUserEmail(user)
		if email == "" || seen[email] || !v1.IsUserEnableNotification(user) {
			continue
		}
		seen[email] = true
		out = append(out, email)
	}
	return out, nil
}

// templateData is what an alert's notifications render from.
func templateData(cluster string, alert *v1.Alert, rule *v1.AlertRule, now time.Time) alerting.TemplateData {
	st := alert.Status
	data := alerting.TemplateData{
		Title:         alerting.Title(st.Rule, st.State),
		AlertName:     st.Rule,
		Severity:      st.Severity,
		SeverityColor: alerting.SeverityColor(st.Severity, st.State),
		Status:        st.State,
		Source:        alerting.SourceTitle(st.Source),
		Cluster:       cluster,
		NodeName:      st.Subject.Node,
		WorkloadID:    st.Subject.ID,
		Component:     st.Labels["component"],
		Message:       st.Message,
		FiredAt:       st.StartsAt.UTC().Format(time.RFC3339),
		SentAt:        now.UTC().Format(time.RFC3339),
		Labels:        st.Labels,
		Annotations:   st.Annotations,
	}
	switch {
	case rule != nil && rule.Spec.Subject != nil:
		data.SubjectKey, data.SubjectTitle, data.SubjectValue = rule.Spec.Subject.Key, rule.Spec.Subject.Title, st.Labels[rule.Spec.Subject.Key]
		if data.SubjectTitle == "" {
			data.SubjectTitle = rule.Spec.Subject.Key
		}
	case st.Subject.Kind == v1.AlertSubjectWorkload:
		data.SubjectKey, data.SubjectTitle, data.SubjectValue = "workload", "Workload", firstOf(st.Subject.ID, st.Subject.Name, st.Subject.UID)
	case st.Subject.Kind == v1.AlertSubjectNode:
		data.SubjectKey, data.SubjectTitle, data.SubjectValue = "node", "Node", st.Subject.Name
	}
	if data.SubjectValue == "" {
		data.SubjectKey, data.SubjectTitle = "", ""
	}
	return data
}

// firstOf is the first value that is not empty.
func firstOf(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// submit renders a target's notification and stores it. A template that fails to render falls back to the
// built-in one of the channel's type, so the alert is still sent.
func (d *Dispatcher) submit(ctx context.Context, uid, alertID, firing, state string, t target, data alerting.TemplateData, now time.Time) error {
	format, body := t.format, t.body
	rendered, err := alerting.Render(format, body, data)
	if err != nil {
		klog.Warningf("[alert-dispatch] the template of %s does not render (%v); using the built-in one", t.destination, err)
		format, body = alerting.BuiltinTemplate(t.channelType)
		if rendered, err = alerting.Render(format, body, data); err != nil {
			return err
		}
	}
	return alerttopic.Submit(ctx, d.db, uid, &alerttopic.Delivery{
		Kind:        alerttopic.KindAlert,
		AlertID:     alertID,
		State:       state,
		Firing:      firing,
		Destination: t.destination,
		Channel:     t.channel,
		ChannelType: t.channelType,
		URLSecret:   t.urlSecret,
		Recipients:  t.recipients,
		Format:      format,
		Title:       data.Title,
		Body:        rendered,
	}, now)
}
