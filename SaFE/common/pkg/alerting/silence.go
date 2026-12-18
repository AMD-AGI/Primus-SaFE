/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package alerting

import (
	"regexp"
	"sync"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// SilenceLabels are what a silence matches: an alert's labels with its name, severity and cluster. The cluster is
// always the SaFE cluster's name, so a silence on it holds every alert of the cluster; a cluster label of the alert's
// own that differs is kept as exported_cluster.
func SilenceLabels(cluster, rule, severity string, labels map[string]string) map[string]string {
	out := make(map[string]string, len(labels)+4)
	for k, v := range labels {
		out[k] = v
	}
	out["alertname"], out["severity"] = rule, severity
	if own := out["cluster"]; own != "" && own != cluster {
		out["exported_cluster"] = own
	}
	out["cluster"] = cluster
	return out
}

// SilenceMatches reports whether every matcher matches labels: a value equal to the label's, or a regular expression
// the whole label matches. A silence without matchers matches nothing.
func SilenceMatches(matchers []v1.AlertMatcher, labels map[string]string) bool {
	if len(matchers) == 0 {
		return false
	}
	for _, m := range matchers {
		value := labels[m.Name]
		if !m.IsRegex {
			if value != m.Value {
				return false
			}
			continue
		}
		re := silenceRegexps.get(m.Value)
		if re == nil || !re.MatchString(value) {
			return false
		}
	}
	return true
}

// maxCachedRegexps bounds the compiled matchers kept; the cache starts again once it is full.
const maxCachedRegexps = 1000

// silenceRegexps keeps the silences' regular expressions compiled, as every alert is matched against every silence.
var silenceRegexps regexCache

// regexCache maps a matcher's pattern to its expression, anchored as Alertmanager anchors it; nil for one that does
// not compile.
type regexCache struct {
	mu    sync.Mutex
	byPat map[string]*regexp.Regexp
}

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
