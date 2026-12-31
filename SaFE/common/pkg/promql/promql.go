/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package promql reads and changes the MetricsQL expressions of the metric rules.
package promql

import (
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/VictoriaMetrics/metricsql"
)

const (
	// workloadPrefix starts the names of the series that are about workloads.
	workloadPrefix = "workload_"
	// workloadTypeLabel is the label of those series with the workload's kind in SaFE, the topmost workload's.
	workloadTypeLabel = "workload_type"
	nameLabel         = "__name__"
)

// Parse checks that an expression parses.
func Parse(expr string) error {
	_, err := metricsql.Parse(expr)
	return err
}

func nameOf(filters []metricsql.LabelFilter) string {
	for _, f := range filters {
		if f.Label == nameLabel && !f.IsNegative && !f.IsRegexp {
			return f.Value
		}
	}
	return ""
}

// Metrics are the names of the metrics an expression reads, sorted, without the ALERTS vmalert writes itself.
func Metrics(expr string) ([]string, error) {
	e, err := metricsql.Parse(expr)
	if err != nil {
		return nil, err
	}
	var out []string
	metricsql.VisitAll(e, func(x metricsql.Expr) {
		m, ok := x.(*metricsql.MetricExpr)
		if !ok {
			return
		}
		for _, filters := range m.LabelFilterss {
			if name := nameOf(filters); name != "" && !strings.HasPrefix(name, "ALERTS") && !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
	})
	sort.Strings(out)
	return out, nil
}

// LimitToKinds adds to every workload_* series of an expression that the workload is of one of kinds, and reports whether
// there is such a series.
func LimitToKinds(expr string, kinds []string) (string, bool, error) {
	e, err := metricsql.Parse(expr)
	if err != nil {
		return "", false, err
	}
	quoted := make([]string, 0, len(kinds))
	for _, k := range kinds {
		quoted = append(quoted, regexp.QuoteMeta(k))
	}
	sort.Strings(quoted)
	filter := metricsql.LabelFilter{Label: workloadTypeLabel, Value: strings.Join(quoted, "|"), IsRegexp: true}
	found := false
	metricsql.VisitAll(e, func(x metricsql.Expr) {
		m, ok := x.(*metricsql.MetricExpr)
		if !ok {
			return
		}
		for i, filters := range m.LabelFilterss {
			if strings.HasPrefix(nameOf(filters), workloadPrefix) {
				m.LabelFilterss[i], found = append(slices.Clone(filters), filter), true
			}
		}
	})
	return string(e.AppendString(nil)), found, nil
}

// Lookback is how far back an expression reads at most: its longest range with its offset, those of the subqueries around
// it added.
func Lookback(expr string) (time.Duration, error) {
	e, err := metricsql.Parse(expr)
	if err != nil {
		return 0, err
	}
	return time.Duration(lookback(e)) * time.Millisecond, nil
}

func lookback(e metricsql.Expr) int64 {
	longest := int64(0)
	each := func(xs ...metricsql.Expr) {
		for _, x := range xs {
			longest = max(longest, lookback(x))
		}
	}
	switch x := e.(type) {
	case *metricsql.RollupExpr:
		each(x.Expr)
		const step = 60000
		if x.Window != nil {
			longest += x.Window.Duration(step)
		}
		if x.Offset != nil {
			longest += max(x.Offset.Duration(step), 0)
		}
	case *metricsql.FuncExpr:
		each(x.Args...)
	case *metricsql.AggrFuncExpr:
		each(x.Args...)
	case *metricsql.BinaryOpExpr:
		each(x.Left, x.Right)
	}
	return longest
}

// LacksLabel reports whether what an expression returns is known not to have a label: it is aggregated by others. An
// expression that keeps the labels of its series may or may not.
func LacksLabel(expr, label string) (bool, error) {
	e, err := metricsql.Parse(expr)
	if err != nil {
		return false, err
	}
	return lacks(e, label), nil
}

func lacks(e metricsql.Expr, label string) bool {
	switch x := e.(type) {
	case *metricsql.AggrFuncExpr:
		switch strings.ToLower(x.Modifier.Op) {
		case "by":
			return !slices.Contains(x.Modifier.Args, label)
		case "without":
			return slices.Contains(x.Modifier.Args, label)
		}
		return true
	case *metricsql.BinaryOpExpr:
		if strings.EqualFold(x.Op, "or") {
			return lacks(x.Left, label) || lacks(x.Right, label)
		}
		if _, scalar := x.Left.(*metricsql.NumberExpr); scalar {
			return lacks(x.Right, label)
		}
		return lacks(x.Left, label)
	case *metricsql.RollupExpr:
		return lacks(x.Expr, label)
	case *metricsql.NumberExpr, *metricsql.StringExpr:
		return true
	}
	return false
}
