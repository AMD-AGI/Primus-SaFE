/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package alerting

import (
	"fmt"
	"slices"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

const (
	// maxSignalAlerts bounds the alerts a signal lists.
	maxSignalAlerts = 20
	// signalLostAfter is how long a firing alert may go unreported before its signal is lost. dataplane-api writes when
	// it last saw an alert every 5 minutes at most, so an older one means that the data plane cannot be reached.
	signalLostAfter = 15 * time.Minute
)

// signalState is what a round sees of a signal on a node.
type signalState int

const (
	signalGone signalState = iota
	signalActive
	// signalHeld: the signal cannot be judged now, so one that was active stays so.
	signalHeld
	// signalLost: as signalHeld, because its source reports nothing any more.
	signalLost
)

type reading struct {
	state   signalState
	since   time.Time
	message string
	alerts  []string
}

// readAlerts reads a metric or a log signal from its alerts on a node. An alert that was firing and has no object any
// more, or whose source stopped reporting it, is not over: vmalert or the metrics store may be down, and dataplane-api
// deletes the objects of firing alerts too when there are too many. A log signal is over once its lines stop.
func readAlerts(s *v1.FaultSource, alerts []*v1.Alert, prev *v1.FaultSignal, now time.Time) reading {
	var firing []*v1.Alert
	resolved := map[string]bool{}
	for _, a := range alerts {
		if a.Status.State == v1.AlertStateFiring {
			firing = append(firing, a)
		} else if s.Log != nil || a.Labels[v1.AlertStaleLabel] != "true" {
			resolved[a.Name] = true
		}
	}
	sort.Slice(firing, func(i, j int) bool {
		x, y := &firing[i].Status.StartsAt, &firing[j].Status.StartsAt
		return x.Before(y) || x.Equal(y) && firing[i].Name < firing[j].Name
	})
	r := reading{state: signalLost}
	for _, a := range firing {
		if len(r.alerts) < maxSignalAlerts {
			r.alerts = append(r.alerts, a.Name)
		}
		if s.Log != nil || now.Sub(a.Status.LastSeenAt.Time) <= signalLostAfter {
			r.state = signalActive
		}
	}
	if len(firing) > 0 {
		r.since, r.message = firing[0].Status.StartsAt.Time, firing[0].Status.Message
	}
	if prev != nil && prev.Active && s.Log == nil {
		for _, name := range prev.Alerts {
			if !resolved[name] && !slices.Contains(r.alerts, name) && len(r.alerts) < maxSignalAlerts {
				r.alerts = append(r.alerts, name)
			}
		}
	}
	if len(r.alerts) == 0 {
		r.state = signalGone
	}
	return r
}

// readCondition reads a node condition of Kubernetes or a check of the node-agent. While a node is not reached its
// other conditions are Unknown, which tells nothing about them.
func readCondition(c *v1.NodeConditionSource, node *v1.Node, prev *v1.FaultSignal, now time.Time) reading {
	condition, statuses := c.Type, c.Status
	if c.Check != "" {
		condition, statuses = v1.PrimusSafePrefix+c.Check, []string{string(corev1.ConditionTrue)}
	}
	cond := nodeCondition(node, condition)
	switch {
	case cond == nil:
		return reading{}
	case slices.Contains(statuses, string(cond.Status)):
		if c.For != nil && now.Sub(cond.LastTransitionTime.Time) < c.For.Duration && (prev == nil || !prev.Active) {
			return reading{}
		}
		message := cond.Message
		if message == "" {
			message = fmt.Sprintf("%s is %s", condition, cond.Status)
		}
		return reading{state: signalActive, since: cond.LastTransitionTime.Time, message: message}
	case cond.Status == corev1.ConditionUnknown:
		return reading{state: signalHeld}
	}
	return reading{}
}

// readGPUs compares the GPUs a node can give to pods with those its flavor has. It is not judged while the node is not
// ready, since its device plugin is not either. since has when each node was first seen short of them.
func readGPUs(c *v1.NodeConditionSource, node *v1.Node, prev *v1.FaultSignal, since map[string]time.Time, now time.Time) reading {
	ready := nodeCondition(node, string(corev1.NodeReady))
	if ready == nil || ready.Status != corev1.ConditionTrue {
		delete(since, node.Name)
		return reading{state: signalHeld}
	}
	want, have := int64(v1.GetNodeGpuCount(node)), int64(0)
	for _, name := range []corev1.ResourceName{common.AmdGpu, common.NvidiaGpu} {
		q := node.Status.Resources[name]
		have += q.Value()
	}
	if have >= want {
		delete(since, node.Name)
		return reading{}
	}
	first, seen := since[node.Name]
	if !seen {
		first = now
		since[node.Name] = now
	}
	if c.For != nil && now.Sub(first) < c.For.Duration && (prev == nil || !prev.Active) {
		return reading{}
	}
	return reading{state: signalActive, since: first, message: fmt.Sprintf("%d of %d GPUs are usable", have, want)}
}

func nodeCondition(node *v1.Node, condition string) *corev1.NodeCondition {
	for i := range node.Status.Conditions {
		if string(node.Status.Conditions[i].Type) == condition {
			return &node.Status.Conditions[i]
		}
	}
	return nil
}

func signalOf(st *v1.FaultStatus, source string) *v1.FaultSignal {
	for i := range st.Signals {
		if st.Signals[i].Source == source {
			return &st.Signals[i]
		}
	}
	return nil
}

// applyReadings brings the signals of a Fault up to date and reports whether one is active. A signal that was removed
// from the rule, or is of another kind now, leaves the Fault.
func applyReadings(st *v1.FaultStatus, spec *v1.FaultRuleSpec, readings map[string]reading, now metav1.Time) bool {
	st.Signals = slices.DeleteFunc(st.Signals, func(s v1.FaultSignal) bool {
		source := spec.Source(s.Source)
		return source == nil || source.Kind() != s.Kind
	})
	active := false
	for i := range spec.Sources {
		source := &spec.Sources[i]
		r, sig := readings[source.Name], signalOf(st, source.Name)
		switch {
		case r.state == signalActive || r.state == signalLost && !r.since.IsZero():
			if sig == nil {
				st.Signals = append(st.Signals, v1.FaultSignal{Source: source.Name, Kind: source.Kind()})
				sig = &st.Signals[len(st.Signals)-1]
			}
			if !sig.Active {
				sig.Active, sig.StartsAt, sig.EndsAt, sig.Message = true, metav1.NewTime(r.since.UTC().Truncate(time.Second)), nil, r.message
			}
			sig.Lost, sig.Alerts = r.state == signalLost, r.alerts
		case sig == nil || !sig.Active:
		case r.state == signalGone:
			sig.Active, sig.Lost, sig.EndsAt, sig.Alerts = false, false, &now, nil
		case r.state == signalLost:
			sig.Lost = true
		}
		active = active || sig != nil && sig.Active
	}
	return active
}
