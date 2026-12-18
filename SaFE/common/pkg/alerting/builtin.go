/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package alerting

import (
	"unicode/utf8"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// Title is the headline of a notification: whether the alert fires or has resolved, then its name.
func Title(alertName, status string) string {
	if status == "resolved" {
		return "[RESOLVED] " + alertName
	}
	return "[FIRING] " + alertName
}

// SourceTitle is how a notification names what raised an alert.
func SourceTitle(source string) string {
	switch source {
	case "metric":
		return "metric rule"
	case "log":
		return "log rule"
	case "agent":
		return "node check"
	case "dataplane-api":
		return "data plane"
	default:
		return source
	}
}

// builtinTeams is Robust's default Teams card: a banner in the severity's colour, green once resolved, headed by
// the title, the message, and the facts an alert has.
const builtinTeams = `{"type":"message","attachments":[{"contentType":"application/vnd.microsoft.card.adaptive","content":{` +
	`"$schema":"http://adaptivecards.io/schemas/adaptive-card.json","type":"AdaptiveCard","version":"1.4","body":[` +
	`{"type":"Container","bleed":true,"style":{{.SeverityColor | json}},"items":[{"type":"TextBlock","text":{{.Title | json}},"weight":"Bolder","size":"Large","wrap":true}]},` +
	`{{if .Message}}{"type":"TextBlock","text":{{.Message | json}},"wrap":true,"spacing":"Medium"},{{end}}` +
	`{"type":"FactSet","facts":[{"title":"Cluster","value":{{.Cluster | json}}},` +
	`{{if .Component}}{"title":"Component","value":{{.Component | json}}},{{end}}` +
	`{"title":"Severity","value":{{.Severity | json}}},{"title":"Status","value":{{.Status | json}}},{"title":"Source","value":{{.Source | json}}},` +
	`{{if .SubjectValue}}{"title":{{.SubjectTitle | json}},"value":{{.SubjectValue | json}}},{{end}}` +
	`{{if and .NodeName (ne .SubjectKey "node")}}{"title":"Node","value":{{.NodeName | json}}},{{end}}` +
	`{{if .WorkloadID}}{"title":"Workload","value":{{.WorkloadID | json}}},{{end}}` +
	`{"title":"Fired At","value":{{.FiredAt | json}}},{"title":"Sent At","value":{{.SentAt | json}}}]}]}}]}`

// builtinWebhook is every variable as one JSON object.
const builtinWebhook = `{"title":{{.Title | json}},"alertName":{{.AlertName | json}},"severity":{{.Severity | json}},` +
	`"status":{{.Status | json}},"source":{{.Source | json}},"cluster":{{.Cluster | json}},"nodeName":{{.NodeName | json}},` +
	`"workloadId":{{.WorkloadID | json}},"component":{{.Component | json}},"subjectKey":{{.SubjectKey | json}},` +
	`"subjectTitle":{{.SubjectTitle | json}},"subjectValue":{{.SubjectValue | json}},"message":{{.Message | json}},` +
	`"firedAt":{{.FiredAt | json}},"sentAt":{{.SentAt | json}},"labels":{{.Labels | json}},"annotations":{{.Annotations | json}}}`

// builtinEmail is an HTML body; html/template is not used, so every value is escaped with html.
const builtinEmail = `<html><body style="font-family:Arial,sans-serif">` +
	`<h2 style="color:{{if eq .Status "resolved"}}#2f855a{{else if eq .Severity "critical"}}#c53030{{else}}#d69e2e{{end}}">{{html .Title}}</h2>` +
	`{{if .Message}}<p>{{html .Message}}</p>{{end}}<table cellpadding="4">` +
	`<tr><td><b>Cluster</b></td><td>{{html .Cluster}}</td></tr>` +
	`<tr><td><b>Severity</b></td><td>{{html .Severity}}</td></tr>` +
	`<tr><td><b>Status</b></td><td>{{html .Status}}</td></tr>` +
	`<tr><td><b>Source</b></td><td>{{html .Source}}</td></tr>` +
	`{{if .SubjectValue}}<tr><td><b>{{html .SubjectTitle}}</b></td><td>{{html .SubjectValue}}</td></tr>{{end}}` +
	`{{if .NodeName}}<tr><td><b>Node</b></td><td>{{html .NodeName}}</td></tr>{{end}}` +
	`{{if .WorkloadID}}<tr><td><b>Workload</b></td><td>{{html .WorkloadID}}</td></tr>{{end}}` +
	`<tr><td><b>Fired At</b></td><td>{{html .FiredAt}}</td></tr>` +
	`<tr><td><b>Sent At</b></td><td>{{html .SentAt}}</td></tr></table></body></html>`

// BuiltinTemplate is the template of a channel type that neither the rule nor the channel names one for.
func BuiltinTemplate(channelType v1.NotificationChannelType) (v1.NotificationTemplateFormat, string) {
	switch channelType {
	case v1.NotificationChannelTeams:
		return v1.NotificationTemplateJSON, builtinTeams
	case v1.NotificationChannelWebhook:
		return v1.NotificationTemplateJSON, builtinWebhook
	default:
		return v1.NotificationTemplateText, builtinEmail
	}
}

// ContentType is the content type a template's rendering is posted with.
func ContentType(format v1.NotificationTemplateFormat) string {
	if format == v1.NotificationTemplateJSON {
		return "application/json"
	}
	return "text/plain; charset=utf-8"
}

// Truncate cuts s to at most n bytes on a rune boundary.
func Truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}
