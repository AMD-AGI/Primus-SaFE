/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package alerting

import (
	"reflect"
	"testing"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// The SaFE cluster's name is the cluster, and a cluster label of the alert's own that differs stays matchable as
// exported_cluster; the name and severity are the alert's.
func TestSilenceLabels(t *testing.T) {
	labels := map[string]string{"node": "gpu-1", "alertname": "stale"}
	got := SilenceLabels("ccs300", "gpu-hang", "critical", labels)
	want := map[string]string{"node": "gpu-1", "alertname": "gpu-hang", "severity": "critical", "cluster": "ccs300"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if labels["alertname"] != "stale" {
		t.Fatal("the alert's labels are left alone")
	}
	own := SilenceLabels("ccs300", "r", "info", map[string]string{"cluster": "prod-east"})
	if own["cluster"] != "ccs300" || own["exported_cluster"] != "prod-east" {
		t.Fatalf("labels = %v", own)
	}
	if _, ok := SilenceLabels("ccs300", "r", "info", map[string]string{"cluster": "ccs300"})["exported_cluster"]; ok {
		t.Fatal("an alert's cluster label that is the SaFE name is not exported")
	}
}

// A matcher's expression is compiled once, and the cache stays bounded.
func TestSilenceRegexpsAreCached(t *testing.T) {
	var c regexCache
	if c.get("gpu-.*") != c.get("gpu-.*") {
		t.Fatal("compiled again")
	}
	if c.get("(") != nil {
		t.Fatal("a bad expression compiled")
	}
	for i := 0; i <= maxCachedRegexps; i++ {
		c.get("p" + string(rune('a'+i%26)) + string(rune('0'+i/26%10)) + string(rune('0'+i/260)))
	}
	if len(c.byPat) > maxCachedRegexps {
		t.Fatalf("%d cached", len(c.byPat))
	}
}

func TestSilenceMatches(t *testing.T) {
	labels := map[string]string{"node": "gpu-12", "severity": "critical"}
	for name, c := range map[string]struct {
		matchers []v1.AlertMatcher
		want     bool
	}{
		"none":              {nil, false},
		"equal":             {[]v1.AlertMatcher{{Name: "node", Value: "gpu-12"}}, true},
		"not equal":         {[]v1.AlertMatcher{{Name: "node", Value: "gpu-1"}}, false},
		"every one":         {[]v1.AlertMatcher{{Name: "node", Value: "gpu-12"}, {Name: "severity", Value: "warning"}}, false},
		"regex":             {[]v1.AlertMatcher{{Name: "node", Value: "gpu-1[0-9]", IsRegex: true}}, true},
		"regex is anchored": {[]v1.AlertMatcher{{Name: "node", Value: "gpu-1", IsRegex: true}}, false},
		"bad regex":         {[]v1.AlertMatcher{{Name: "node", Value: "(", IsRegex: true}}, false},
		"missing label":     {[]v1.AlertMatcher{{Name: "rack", Value: ""}}, true},
	} {
		if got := SilenceMatches(c.matchers, labels); got != c.want {
			t.Errorf("%s: got %v", name, got)
		}
	}
}
