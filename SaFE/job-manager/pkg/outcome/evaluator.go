/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package outcome

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonfaults "github.com/AMD-AIG-AIMA/SAFE/common/pkg/faults"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/syncer"
)

const (
	// interval is how often the rules are evaluated, and a firing alert reported: the data plane takes an alert that is
	// not reported for a few minutes for ended.
	interval = 30 * time.Second
	// sendTimeout bounds the report to one cluster.
	sendTimeout = 10 * time.Second
	// intakePath is where a data plane takes alerts, as Alertmanager's v2 API, through the service proxy.
	intakePath = "/api/v1/namespaces/" + v1.AlertNamespace + "/services/dataplane-alert-intake:8082/proxy/api/v2/alerts"
)

// alert is an alert as Alertmanager's v2 API carries it.
type alert struct {
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations,omitempty"`
	StartsAt    time.Time         `json:"startsAt"`
	EndsAt      *time.Time        `json:"endsAt,omitempty"`
}

// intake sends alerts to the data plane of a cluster, which records them as those of vmalert.
type intake func(ctx context.Context, cluster string, alerts []alert) error

func intakeOf(clients *commonutils.ObjectManager) intake {
	return func(ctx context.Context, cluster string, alerts []alert) error {
		sets, err := syncer.GetClusterClientSets(clients, cluster)
		if err != nil {
			return err
		}
		body, err := json.Marshal(alerts)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(ctx, sendTimeout)
		defer cancel()
		return sets.ClientFactory().ClientSet().CoreV1().RESTClient().Post().AbsPath(intakePath).
			SetHeader("Content-Type", "application/json").Body(body).Do(ctx).Error()
	}
}

type alertKey struct{ rule, cluster, workspace string }

// evaluator raises the alerts of the outcome rules.
type evaluator struct {
	client client.Client
	ends   *Tracker
	send   intake
	now    func() time.Time
	// firing are the alerts that fire, with their labels and since when.
	firing map[alertKey]alert
}

func newEvaluator(c client.Client, t *Tracker, send intake) *evaluator {
	return &evaluator{client: c, ends: t, send: send, now: time.Now, firing: map[alertKey]alert{}}
}

// NeedLeaderElection makes the manager evaluate the rules on the leader only, which tracks the workloads.
func (e *evaluator) NeedLeaderElection() bool { return true }

// Start evaluates the rules every interval until ctx ends.
func (e *evaluator) Start(ctx context.Context) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := e.evaluate(ctx); err != nil && ctx.Err() == nil {
				klog.Warningf("[outcome] %v; the next round tries again", err)
			}
		}
	}
}

// evaluate reports every alert whose rule holds, and the end of those whose rule no longer does.
func (e *evaluator) evaluate(ctx context.Context) error {
	rules, clusters := &v1.AlertRuleList{}, &v1.ClusterList{}
	if err := e.client.List(ctx, rules); err != nil {
		return fmt.Errorf("list the rules: %w", err)
	}
	rules.Items = slices.DeleteFunc(rules.Items, func(r v1.AlertRule) bool { return r.Spec.Type != v1.AlertRuleOutcome || !r.DeletionTimestamp.IsZero() })
	if len(rules.Items) == 0 && len(e.firing) == 0 {
		return nil
	}
	if err := e.client.List(ctx, clusters); err != nil {
		return fmt.Errorf("list the clusters: %w", err)
	}
	now := e.now()
	holds := map[alertKey]alert{}
	for i := range rules.Items {
		r := &rules.Items[i]
		for j := range clusters.Items {
			c := &clusters.Items[j]
			if !r.SelectsCluster(c) {
				continue
			}
			if spec := r.SpecFor(c.Name); !spec.Disabled && spec.Outcome != nil {
				e.count(r.Name, spec, c.Name, now, holds)
			}
		}
	}
	byCluster := map[string][]alert{}
	for key, a := range holds {
		if before, ok := e.firing[key]; ok {
			a.StartsAt = before.StartsAt
		}
		e.firing[key] = a
		byCluster[key.cluster] = append(byCluster[key.cluster], a)
	}
	for key, a := range e.firing {
		if _, ok := holds[key]; !ok {
			a.EndsAt = &now
			byCluster[key.cluster] = append(byCluster[key.cluster], a)
		}
	}
	for _, cluster := range slices.Sorted(maps.Keys(byCluster)) {
		if err := e.send(ctx, cluster, byCluster[cluster]); err != nil {
			// The end of an alert is reported again until it is taken.
			klog.Warningf("[outcome] report %d alert(s) to cluster %s: %v", len(byCluster[cluster]), cluster, err)
			continue
		}
		for key := range e.firing {
			if _, ok := holds[key]; !ok && key.cluster == cluster {
				delete(e.firing, key)
			}
		}
	}
	return nil
}

// count adds to holds the workspaces of a cluster in which a rule holds.
func (e *evaluator) count(name string, spec *v1.AlertRuleSpec, cluster string, now time.Time, holds map[alertKey]alert) {
	o := spec.Outcome
	total, matched := map[string]int{}, map[string]int{}
	for _, x := range e.ends.since(now.Add(-o.Window.Duration)) {
		if x.cluster != cluster || x.workspace == "" || !commonfaults.MatchesWorkload(spec.Workloads, x.kind) {
			continue
		}
		total[x.workspace]++
		if x.cause != "" && slices.Contains(o.Causes, x.cause) {
			matched[x.workspace]++
		}
	}
	ratio, _ := strconv.ParseFloat(o.Ratio, 64)
	for ws, n := range matched {
		if n < int(o.Threshold) || o.Ratio != "" && float64(n) <= ratio*float64(total[ws]) {
			continue
		}
		labels := map[string]string{}
		maps.Copy(labels, spec.Labels)
		labels["alertname"], labels["rule"], labels["cluster"], labels["severity"], labels["workspace"] = name, name, cluster, string(spec.Severity), ws
		summary := fmt.Sprintf("%d of the %d workloads that ended in workspace %s within %s ended for %v", n, total[ws], ws, o.Window.Duration, o.Causes)
		if spec.Description != "" {
			summary = spec.Description + ": " + summary
		}
		holds[alertKey{name, cluster, ws}] = alert{Labels: labels, Annotations: map[string]string{"summary": summary}, StartsAt: now}
	}
}
