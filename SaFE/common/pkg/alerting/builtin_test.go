/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package alerting

import (
	"encoding/json"
	"strings"
	"testing"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// The built-in templates render both samples, the JSON ones as valid JSON, the e-mail with its values escaped.
func TestBuiltinTemplatesRenderTheSamples(t *testing.T) {
	for _, typ := range []v1.NotificationChannelType{v1.NotificationChannelTeams, v1.NotificationChannelWebhook, v1.NotificationChannelEmail} {
		format, body := BuiltinTemplate(typ)
		for _, sample := range Samples() {
			out, err := Render(format, body, sample)
			if err != nil {
				t.Fatalf("%s, %s: %v", typ, sample.Status, err)
			}
			if !strings.Contains(out, "Cluster") && typ != v1.NotificationChannelWebhook {
				t.Errorf("%s: no cluster fact in %s", typ, out)
			}
		}
	}
	_, body := BuiltinTemplate(v1.NotificationChannelWebhook)
	out, _ := Render(v1.NotificationTemplateJSON, body, SampleData())
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil || got["message"] != SampleData().Message || got["labels"].(map[string]any)["gpu"] != "3" {
		t.Errorf("webhook payload %s: %v", out, err)
	}
	_, body = BuiltinTemplate(v1.NotificationChannelEmail)
	out, _ = Render(v1.NotificationTemplateText, body, SampleData())
	if !strings.Contains(out, "&#34;gpu942b&#34;") || strings.Contains(out, `"gpu942b"`) {
		t.Errorf("e-mail not escaped: %s", out)
	}
	_, body = BuiltinTemplate(v1.NotificationChannelTeams)
	out, _ = Render(v1.NotificationTemplateJSON, body, SampleResolvedData())
	if !strings.Contains(out, `"style":"good"`) || strings.Contains(out, `"title":"Node"`) {
		t.Errorf("resolved card %s", out)
	}
}

func TestWording(t *testing.T) {
	cases := map[string]string{
		Title("gpu-hang", "firing"): "[FIRING] gpu-hang", Title("gpu-hang", "resolved"): "[RESOLVED] gpu-hang",
		SourceTitle("metric"): "metric rule", SourceTitle("log"): "log rule", SourceTitle("agent"): "node check",
		SourceTitle("dataplane-api"): "data plane", SourceTitle("other"): "other",
		ContentType(v1.NotificationTemplateJSON): "application/json", ContentType(v1.NotificationTemplateText): "text/plain; charset=utf-8",
		Truncate("abc", 5): "abc", Truncate("abé", 3): "ab",
	}
	for got, want := range cases {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
