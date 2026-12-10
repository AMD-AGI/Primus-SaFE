/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package scheduler

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/gpuutilization"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	commonpolicy "github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/robustclient"
	commonuser "github.com/AMD-AIG-AIMA/SAFE/common/pkg/user"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	jmmetrics "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/metrics"
	"github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/syncer"
	jobutils "github.com/AMD-AIG-AIMA/SAFE/job-manager/pkg/utils"
)

const (
	lowUtilInterval    = time.Minute
	lowUtilStep        = robustclient.GPUWindowStep
	lowUtilEventReason = "LowGPUUtilization"

	// AdminLowUtilization condition reasons, suffixed with the 1-based idle
	// episode so each episode adds its own timeline entries.
	lowUtilReasonDetected  = "Detected_"
	lowUtilReasonWouldStop = "DryRunWouldStop_"
	lowUtilReasonRecovered = "Recovered_"
	// A dry-run policy switched to enforcement during the episode.
	lowUtilReasonEnforced = "Enforced_"
	// The owner was exempted in the workspace during the episode.
	lowUtilReasonExempted = "Exempted_"
)

var errLowUtilNoClient = errors.New("no Robust client for the cluster")

// gpuWindowSource returns the GPU utilization windows of workloads in one cluster.
type gpuWindowSource interface {
	GetWorkloadGPUWindow(ctx context.Context, cluster string,
		uids []string, window, step string) ([]robustclient.WorkloadGPUWindow, error)
}

type robustGPUWindowSource struct {
	rc *robustclient.Client
}

func (s robustGPUWindowSource) GetWorkloadGPUWindow(ctx context.Context, cluster string,
	uids []string, window, step string) ([]robustclient.WorkloadGPUWindow, error) {
	cc := s.rc.ForCluster(cluster)
	if cc == nil {
		return nil, errLowUtilNoClient
	}
	return cc.GetWorkloadGPUWindow(ctx, uids, window, step)
}

// windowsWriter writes the windows a cluster is asked for into its gpu-utilization-windows ConfigMap.
type windowsWriter interface {
	Write(ctx context.Context, cluster string, windows []string) error
}

// LowUtilizationController stops running workloads whose GPU utilization stays
// below the low utilization policy that resolves for their workspace and kind.
type LowUtilizationController struct {
	client.Client
	source   gpuWindowSource
	windows  windowsWriter
	recorder record.EventRecorder
	now      func() time.Time
}

// SetupLowUtilizationController registers the controller when it is enabled in the config. A
// cluster's windows are read from its GPUUtilization objects, watched through the client factory
// the syncer keeps for it, and from Robust while the cluster has none.
func SetupLowUtilizationController(mgr manager.Manager) error {
	if !commonconfig.IsWorkloadLowUtilizationEnable() {
		return nil
	}
	rc := robustclient.NewClient(robustclient.DefaultClientConfig())
	clusterSets := commonutils.NewObjectManagerSingleton()
	reader := gpuutilization.NewReader(gpuutilization.FromFactories(func(cluster string) (*commonclient.ClientFactory, error) {
		sets, err := syncer.GetClusterClientSets(clusterSets, cluster)
		if err != nil {
			return nil, err
		}
		return sets.ClientFactory(), nil
	}))
	r := &LowUtilizationController{
		Client:   mgr.GetClient(),
		source:   &gpuutilization.WindowSource{Reader: reader, Fallback: robustGPUWindowSource{rc: rc}},
		windows:  gpuutilization.NewWindowsWriter(reader, "job-manager"),
		recorder: mgr.GetEventRecorderFor("low-utilization-controller"),
		now:      time.Now,
	}
	err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		defer reader.Close()
		robustclient.NewDiscovery(mgr.GetClient(), rc, 30*time.Second).Start(ctx)
		ticker := time.NewTicker(lowUtilInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
				r.runOnce(ctx)
			}
		}
	}))
	if err != nil {
		return err
	}
	klog.Infof("Setup Workload Low Utilization Controller successfully")
	return nil
}

type lowUtilCandidate struct {
	workload *v1.Workload
	set      *commonpolicy.LowUtilSet
	// The policy the decision is made under, and where it is bound. Set by decideLowUtilSet.
	policy  *v1.LowUtilizationPolicy
	bound   commonpolicy.Bound
	cluster string
}

// lowUtilQuery groups the workloads that share one GPU window request.
type lowUtilQuery struct {
	cluster string
	window  string
}

type lowUtilState int

const (
	lowUtilUnknown lowUtilState = iota
	lowUtilActive
	lowUtilIdle
)

type lowUtilDecision struct {
	state    lowUtilState
	observed float64
	// The idle node in Min mode.
	node string
	// The rule the decision describes.
	rule v1.LowUtilizationRule
	// Every idle rule, set on an idle workload decision.
	idleRules []lowUtilDecision
}

func (r *LowUtilizationController) runOnce(ctx context.Context) {
	r.writeWindows(ctx)
	candidates, err := r.collectCandidates(ctx)
	if err != nil {
		klog.ErrorS(err, "[low-util] failed to collect workloads")
		return
	}
	now := r.now()
	checked := make([]lowUtilCandidate, 0, len(candidates))
	for _, c := range candidates {
		inGrace := func(lu *v1.LowUtilizationPolicy) bool {
			return now.Before(c.workload.Status.StartTime.Add(parseLowUtilDuration(lu.GracePeriod)))
		}
		var due []commonpolicy.Bound
		withRules := false
		for _, b := range c.set.AllOf {
			lu := b.Policy.Spec.Rules.LowUtilization
			if len(lu.EffectiveRules()) == 0 {
				continue
			}
			withRules = true
			if !inGrace(lu) {
				due = append(due, b)
			}
		}
		// A policy in oneOf still in its grace period passes the workload until the period ends.
		if slices.ContainsFunc(c.set.OneOf, func(b commonpolicy.Bound) bool {
			return inGrace(b.Policy.Spec.Rules.LowUtilization)
		}) {
			continue
		}
		if !withRules {
			if err = r.leavePolicy(ctx, c.workload); err != nil {
				klog.ErrorS(err, "[low-util] failed to clear the detected mark", "workload", c.workload.Name)
			}
			continue
		}
		if len(due) == 0 {
			continue
		}
		set := *c.set
		set.AllOf = due
		c.set = &set
		checked = append(checked, c)
	}
	results := r.queryGPUWindows(ctx, checked)
	for _, c := range checked {
		d, complete := decideLowUtilSet(&c, results)
		// Undecided for want of a query, not of samples: the state is kept and not counted as no data.
		if d.state == lowUtilUnknown && !complete {
			continue
		}
		if err = r.apply(ctx, c.cluster, c, d); err != nil {
			klog.ErrorS(err, "[low-util] failed to apply the decision", "workload", c.workload.Name)
		}
	}
}

// writeWindows writes, for each cluster, every distinct rule window of the low utilization
// policies that apply to its workspaces, so its data plane computes them before they are asked for.
func (r *LowUtilizationController) writeWindows(ctx context.Context) {
	if r.windows == nil {
		return
	}
	index, err := commonpolicy.LoadIndex(ctx, r)
	if err != nil {
		klog.ErrorS(err, "[low-util] failed to load the policies; windows not written this round")
		return
	}
	workspaces := &v1.WorkspaceList{}
	if err := r.List(ctx, workspaces); err != nil {
		klog.ErrorS(err, "[low-util] failed to list workspaces; windows not written this round")
		return
	}
	byCluster := map[string]map[string]bool{}
	for i := range workspaces.Items {
		cluster := workspaces.Items[i].Spec.Cluster
		if cluster == "" {
			continue
		}
		if byCluster[cluster] == nil {
			byCluster[cluster] = map[string]bool{}
		}
		for _, p := range index.For(workspaces.Items[i].Name).Policies {
			lu := p.Spec.Rules.LowUtilization
			if lu == nil || lu.Disabled {
				continue
			}
			for _, rule := range lu.EffectiveRules() {
				byCluster[cluster][rule.Window] = true
			}
		}
	}
	for cluster, set := range byCluster {
		windows := make([]string, 0, len(set))
		for w := range set {
			windows = append(windows, w)
		}
		slices.Sort(windows)
		if err := r.windows.Write(ctx, cluster, windows); err != nil {
			klog.ErrorS(err, "[low-util] failed to write the windows", "cluster", cluster)
		}
	}
}

// collectCandidates selects the started workloads under a policy. Workloads
// that left their policy lose the detected mark and the policy record. The users are listed once:
// their teams pick the team policies and their roles the owners exempt, so a failed list skips the
// round.
func (r *LowUtilizationController) collectCandidates(ctx context.Context) ([]lowUtilCandidate, error) {
	index, err := commonpolicy.LoadIndex(ctx, r)
	if err != nil {
		return nil, err
	}
	workloads := &v1.WorkloadList{}
	if err := r.List(ctx, workloads); err != nil {
		return nil, err
	}
	users := &v1.UserList{}
	if err := r.List(ctx, users); err != nil {
		return nil, err
	}
	exempt := userExemptions(users.Items)
	teams := commonpolicy.TeamsByUser(users.Items)

	var candidates []lowUtilCandidate
	for i := range workloads.Items {
		w := &workloads.Items[i]
		if !w.IsRunning() || !w.GetDeletionTimestamp().IsZero() {
			continue
		}
		var set *commonpolicy.LowUtilSet
		if index.Workspace(w.Spec.Workspace) != nil {
			set = index.For(w.Spec.Workspace).LowUtilization(v1.GetUserId(w), teams[v1.GetUserId(w)], w.SpecKind())
		}
		annotated := v1.GetAnnotation(w, v1.WorkloadLowUtilExemptAnnotation) == v1.TrueStr
		userExempt := !annotated && exempt[v1.GetUserId(w)][w.Spec.Workspace]
		if set == nil || annotated || userExempt {
			if set != nil && userExempt {
				if err := r.addExemptedCondition(ctx, w); err != nil {
					klog.ErrorS(err, "[low-util] failed to record the owner exemption", "workload", w.Name)
					continue
				}
			}
			if err := r.leavePolicy(ctx, w); err != nil {
				klog.ErrorS(err, "[low-util] failed to clear the detected mark", "workload", w.Name)
			}
			continue
		}
		if w.Status.StartTime == nil {
			continue
		}
		cluster := v1.GetClusterId(w)
		if cluster == "" {
			continue
		}
		candidates = append(candidates, lowUtilCandidate{workload: w, set: set, cluster: cluster})
	}
	return candidates, nil
}

// userExemptions returns, per user id, the workspaces where the user is exempt from the low
// utilization policy: the workspaces where the user is an important user or a manager.
func userExemptions(users []v1.User) map[string]map[string]bool {
	exempt := make(map[string]map[string]bool)
	for i := range users {
		u := &users[i]
		for _, workspace := range append(commonuser.GetImportantWorkspace(u), commonuser.GetManagedWorkspace(u)...) {
			if exempt[u.Name] == nil {
				exempt[u.Name] = make(map[string]bool)
			}
			exempt[u.Name][workspace] = true
		}
	}
	return exempt
}

// addExemptedCondition closes the open episode of a detected workload whose owner is exempt
// in its workspace. A workload without an open episode gets nothing.
func (r *LowUtilizationController) addExemptedCondition(ctx context.Context, w *v1.Workload) error {
	if _, ok := w.GetAnnotations()[v1.WorkloadLowUtilDetectedAtAnnotation]; !ok {
		return nil
	}
	episode, open := lowUtilEpisode(w)
	if !open {
		return nil
	}
	return client.IgnoreNotFound(r.addLowUtilCondition(ctx, w, lowUtilReasonExempted, episode,
		fmt.Sprintf("the owner %s is exempt from the low utilization policy in workspace %s; the workload is no longer checked",
			v1.GetUserId(w), w.Spec.Workspace)))
}

// queryGPUWindows asks the cluster's source once per cluster and distinct rule window
// for the candidates with a rule on that window. A query that failed has no entry, as
// does a cluster whose GPUUtilization objects are stale or lack the window yet.
func (r *LowUtilizationController) queryGPUWindows(ctx context.Context,
	candidates []lowUtilCandidate) map[lowUtilQuery]map[string]*robustclient.WorkloadGPUWindow {
	var queries []lowUtilQuery
	uids := make(map[lowUtilQuery][]string)
	for _, c := range candidates {
		seen := map[lowUtilQuery]bool{}
		for _, b := range append(slices.Clone(c.set.AllOf), c.set.OneOf...) {
			for _, rule := range b.Policy.Spec.Rules.LowUtilization.EffectiveRules() {
				q := lowUtilQuery{cluster: c.cluster, window: rule.Window}
				if seen[q] {
					continue
				}
				seen[q] = true
				if _, ok := uids[q]; !ok {
					queries = append(queries, q)
				}
				uids[q] = append(uids[q], string(c.workload.UID))
			}
		}
	}
	results := make(map[lowUtilQuery]map[string]*robustclient.WorkloadGPUWindow, len(queries))
	for _, q := range queries {
		windows, err := r.source.GetWorkloadGPUWindow(ctx, q.cluster, uids[q], q.window, lowUtilStep)
		if err != nil {
			reason := gpuutilization.SkipReason(err)
			switch {
			case robustclient.IsNotSupported(err):
				reason = "unsupported"
			case errors.Is(err, errLowUtilNoClient):
				reason = "no_client"
			}
			jmmetrics.LowUtilClusterSkippedTotal.WithLabelValues(q.cluster, reason).Inc()
			klog.Warningf("[low-util] skip cluster %s (window %s, %d workloads): %v", q.cluster, q.window, len(uids[q]), err)
			continue
		}
		byUID := make(map[string]*robustclient.WorkloadGPUWindow, len(windows))
		for i := range windows {
			byUID[windows[i].UID] = &windows[i]
		}
		results[q] = byUID
	}
	return results
}

// decideLowUtilSet judges one workload against its policies and sets the policy the decision is
// made under on c. The workload is idle when a policy in allOf finds it idle, the one that stops
// it soonest being the basis (see stopsSooner), and no policy in oneOf finds it active. It is active when a policy in
// oneOf finds it active, or every policy in allOf does. Otherwise, including when a policy in
// oneOf cannot tell, it is unknown.
func decideLowUtilSet(c *lowUtilCandidate,
	results map[lowUtilQuery]map[string]*robustclient.WorkloadGPUWindow) (lowUtilDecision, bool) {
	complete := true
	use := func(b commonpolicy.Bound) {
		c.bound, c.policy = b, b.Policy.Spec.Rules.LowUtilization
	}
	oneOfUnknown := false
	for _, b := range c.set.OneOf {
		d, ok := decideLowUtilRules(*c, b.Policy.Spec.Rules.LowUtilization, results)
		complete = complete && ok
		switch d.state {
		case lowUtilActive:
			use(b)
			return d, complete
		case lowUtilUnknown:
			oneOfUnknown = true
		}
	}
	var idle, active *lowUtilDecision
	var idleBound, activeBound commonpolicy.Bound
	actives := 0
	for _, b := range c.set.AllOf {
		d, ok := decideLowUtilRules(*c, b.Policy.Spec.Rules.LowUtilization, results)
		complete = complete && ok
		switch d.state {
		case lowUtilIdle:
			if idle == nil || stopsSooner(b.Policy.Spec.Rules.LowUtilization, idleBound.Policy.Spec.Rules.LowUtilization) {
				idle, idleBound = &d, b
			}
		case lowUtilActive:
			if active == nil {
				active, activeBound = &d, b
			}
			actives++
		}
	}
	switch {
	case idle != nil && !oneOfUnknown:
		use(idleBound)
		return *idle, complete
	case idle == nil && actives == len(c.set.AllOf):
		use(activeBound)
		return *active, complete
	default:
		use(c.set.AllOf[0])
		return lowUtilDecision{state: lowUtilUnknown}, complete
	}
}

// stopsSooner reports whether an idle workload is stopped sooner under policy a than under b:
// an enforced policy before one in dry run, then the shorter notice.
func stopsSooner(a, b *v1.LowUtilizationPolicy) bool {
	if a.DryRun != b.DryRun {
		return !a.DryRun
	}
	return parseLowUtilDuration(a.NotifyBefore) < parseLowUtilDuration(b.NotifyBefore)
}

// decideLowUtilRules judges one workload against every rule of a policy: idle
// when any rule is idle (described by the one with the lowest observed value,
// the first on a tie), active when every rule is active, unknown otherwise.
// complete is false when the window of a rule could not be queried.
func decideLowUtilRules(c lowUtilCandidate, policy *v1.LowUtilizationPolicy,
	results map[lowUtilQuery]map[string]*robustclient.WorkloadGPUWindow) (lowUtilDecision, bool) {
	rules := policy.EffectiveRules()
	var idle []lowUtilDecision
	var active lowUtilDecision
	actives, complete := 0, true
	for _, rule := range rules {
		byUID, ok := results[lowUtilQuery{cluster: c.cluster, window: rule.Window}]
		if !ok {
			complete = false
			continue
		}
		d := decideLowUtil(policy.Mode, rule, byUID[string(c.workload.UID)])
		d.rule = rule
		switch d.state {
		case lowUtilIdle:
			idle = append(idle, d)
		case lowUtilActive:
			if actives == 0 || d.observed < active.observed {
				active = d
			}
			actives++
		}
	}
	switch {
	case len(idle) > 0:
		lowest := idle[0]
		for _, d := range idle[1:] {
			if d.observed < lowest.observed {
				lowest = d
			}
		}
		lowest.idleRules = idle
		return lowest, complete
	case actives == len(rules):
		return active, complete
	default:
		return lowUtilDecision{state: lowUtilUnknown}, complete
	}
}

// decideLowUtil judges one workload against one rule. Without enough samples,
// or in Min mode without any covered node, the state is unknown. Robust reports
// Min nodes per physical host and leaves out hosts without an exporter, so a
// missing node cannot make the workload active.
func decideLowUtil(mode v1.LowUtilizationMode, rule v1.LowUtilizationRule,
	w *robustclient.WorkloadGPUWindow) lowUtilDecision {
	unknown := lowUtilDecision{state: lowUtilUnknown}
	if !w.Covered() {
		return unknown
	}
	threshold := float64(rule.Threshold)
	switch mode {
	case v1.LowUtilizationAverage:
		if w.Overall.Max < threshold {
			return lowUtilDecision{state: lowUtilIdle, observed: w.Overall.Max}
		}
		return lowUtilDecision{state: lowUtilActive, observed: w.Overall.Max}
	case v1.LowUtilizationMin:
		lowest := -1
		for i := range w.Nodes {
			if !robustclient.WindowCovered(w.Nodes[i].Samples, w.Overall.ExpectedSamples) {
				continue
			}
			if lowest < 0 || w.Nodes[i].Max < w.Nodes[lowest].Max {
				lowest = i
			}
		}
		if lowest < 0 {
			return unknown
		}
		d := lowUtilDecision{state: lowUtilActive, observed: w.Nodes[lowest].Max}
		if d.observed < threshold {
			d.state, d.node = lowUtilIdle, w.Nodes[lowest].Node
		}
		return d
	default:
		return unknown
	}
}

func (r *LowUtilizationController) apply(ctx context.Context,
	cluster string, c lowUtilCandidate, d lowUtilDecision) error {
	w := c.workload
	jmmetrics.LowUtilEvaluatedTotal.WithLabelValues(cluster, w.Spec.Workspace, string(c.set.Source)).Inc()
	if d.state == lowUtilUnknown {
		jmmetrics.LowUtilSkippedNoDataTotal.WithLabelValues(cluster, w.Spec.Workspace).Inc()
		return nil
	}
	_, detected := w.GetAnnotations()[v1.WorkloadLowUtilDetectedAtAnnotation]
	if d.state == lowUtilIdle {
		// A countdown belongs to the policy that started it: under another policy it starts
		// again, with its own notice and notifyBefore.
		if prev := commonpolicy.ReadLowUtilRecord(w); prev != nil && prev.Policy != c.bound.Name() {
			if err := r.removeLowUtilAnnotations(ctx, w, v1.WorkloadLowUtilEnforcedAtAnnotation); err != nil {
				return client.IgnoreNotFound(err)
			}
		}
	}
	// Written before the detected and notified marks, so the owner's notice reads the policy
	// this decision was made under. An active workload that keeps its detection keeps the
	// record of the policy it was found idle under.
	if d.state == lowUtilIdle || !detected {
		if err := r.recordPolicy(ctx, c, d); err != nil {
			return client.IgnoreNotFound(err)
		}
	}
	switch d.state {
	case lowUtilActive:
		if detected {
			// The detection is kept until the workload stays active for the cooldown, so a
			// workload hovering around a threshold keeps one episode and one countdown.
			now := r.now().UTC()
			since, err := time.Parse(time.RFC3339, v1.GetAnnotation(w, v1.WorkloadLowUtilActiveSinceAnnotation))
			if err != nil {
				since = now
			}
			if now.Before(since.Add(lowUtilCooldown(c.policy))) {
				if err == nil {
					return nil
				}
				orig := w.DeepCopy()
				v1.SetAnnotation(w, v1.WorkloadLowUtilActiveSinceAnnotation, since.Format(time.RFC3339))
				return client.IgnoreNotFound(r.Patch(ctx, w, client.MergeFrom(orig)))
			}
			if episode, open := lowUtilEpisode(w); open {
				if err := r.addLowUtilCondition(ctx, w, lowUtilReasonRecovered, episode,
					fmt.Sprintf("GPU utilization recovered: observed max %.1f%%", d.observed)); err != nil {
					return client.IgnoreNotFound(err)
				}
			}
			if err := r.recordPolicy(ctx, c, d); err != nil {
				return client.IgnoreNotFound(err)
			}
		}
		return r.clearDetected(ctx, w)
	}

	now := r.now().UTC()
	if err := r.removeLowUtilAnnotations(ctx, w, v1.WorkloadLowUtilActiveSinceAnnotation); err != nil {
		return err
	}
	notifyBefore := parseLowUtilDuration(c.policy.NotifyBefore)
	description := describeLowUtil(c.policy, d)
	detectedAt, err := time.Parse(time.RFC3339, v1.GetAnnotation(w, v1.WorkloadLowUtilDetectedAtAnnotation))
	firstDetection := err != nil
	if firstDetection {
		detectedAt = now
		if err = r.setDetected(ctx, w, detectedAt); err != nil {
			return err
		}
		jmmetrics.LowUtilDetectedTotal.WithLabelValues(cluster, w.Spec.Workspace).Inc()
		if c.policy.DryRun {
			r.recorder.Eventf(w, corev1.EventTypeWarning, lowUtilEventReason,
				"%s; dry run, the workload will not be stopped", description)
		}
	}
	// The countdown of an enforced policy starts at its own mark, so a workload detected in dry
	// run gets the full notifyBefore once the policy is enforced.
	enforcedAt, err := time.Parse(time.RFC3339, v1.GetAnnotation(w, v1.WorkloadLowUtilEnforcedAtAnnotation))
	startEnforcement := !c.policy.DryRun && err != nil
	if startEnforcement {
		enforcedAt = now
	}
	if c.policy.DryRun {
		if err = r.removeLowUtilAnnotations(ctx, w, v1.WorkloadLowUtilEnforcedAtAnnotation); err != nil {
			return err
		}
	}
	stopAt := enforcedAt.Add(notifyBefore)
	// The annotation is written before the condition, so an episode marked
	// without its Detected entry (a failed status patch) gets it on a later round.
	episode, open := lowUtilEpisode(w)
	newEpisode := firstDetection || !open
	if newEpisode {
		episode++
	}
	outcome := "dry run, the workload will not be stopped"
	if !c.policy.DryRun {
		outcome = fmt.Sprintf("the workload will be stopped at %s if it stays idle", stopAt.Format(time.RFC3339))
	}
	if len(c.policy.Rules) == 0 {
		if newEpisode {
			if err = r.addLowUtilCondition(ctx, w, lowUtilReasonDetected, episode,
				description+"; "+outcome); err != nil {
				return err
			}
		}
	} else {
		// Each rule gets its own entry the first time it is idle in the episode.
		for _, idle := range d.idleRules {
			if err = r.addCondition(ctx, w, jobutils.NewCondition(string(v1.AdminLowUtilization),
				describeLowUtil(c.policy, idle)+"; "+outcome, lowUtilRuleReason(episode, idle.rule))); err != nil {
				return err
			}
		}
	}
	// Written after the Detected entries: the owner's notice fires on these marks and lists them.
	if startEnforcement {
		if !newEpisode {
			if err = r.addLowUtilCondition(ctx, w, lowUtilReasonEnforced, episode,
				"the low utilization policy is enforced now; "+outcome); err != nil {
				return err
			}
		}
		if err = r.setEnforced(ctx, w, enforcedAt, lowUtilCooldown(c.policy)); err != nil {
			return err
		}
		r.recorder.Eventf(w, corev1.EventTypeWarning, lowUtilEventReason, "%s; %s", description, outcome)
	}
	if c.policy.DryRun && now.Before(detectedAt.Add(notifyBefore)) || !c.policy.DryRun && now.Before(stopAt) {
		return nil
	}
	if c.policy.DryRun {
		klog.Infof("[low-util] dry run, workload %s would be stopped: %s", w.Name, description)
		return r.addLowUtilCondition(ctx, w, lowUtilReasonWouldStop, episode,
			fmt.Sprintf("dry run: the workload would be stopped now (%s)", description))
	}
	if err = jobutils.MarkWorkloadStopped(ctx, r.Client, w,
		jobutils.StopReasonLowUtilization, "stopped for "+description); err != nil {
		return err
	}
	jmmetrics.LowUtilStoppedTotal.WithLabelValues(cluster, w.Spec.Workspace).Inc()
	if err = r.Delete(ctx, w); err != nil {
		klog.ErrorS(err, "failed to delete workload", "workload", w.Name)
		return client.IgnoreNotFound(err)
	}
	return nil
}

func describeLowUtil(policy *v1.LowUtilizationPolicy, d lowUtilDecision) string {
	msg := fmt.Sprintf("low GPU utilization: mode %s, threshold %d%%, window %s, observed max %.1f%%",
		policy.Mode, d.rule.Threshold, d.rule.Window, d.observed)
	if len(policy.Rules) > 0 {
		msg = fmt.Sprintf("low GPU utilization below %d%% for %s: mode %s, observed max %.1f%%",
			d.rule.Threshold, d.rule.Window, policy.Mode, d.observed)
	}
	if d.node != "" {
		msg += " on node " + d.node
	}
	return msg
}

// lowUtilEpisode returns the index of the last idle episode on the timeline of
// w, 0 for none, and whether that episode is still open: neither recovered nor
// closed by an owner exemption. The highest
// Detected index is used rather than a count, because the condition history
// may be trimmed. Both Detected_<n> and Detected_<n>_<rule> carry the index.
func lowUtilEpisode(w *v1.Workload) (int, bool) {
	episode := 0
	for _, c := range w.Status.Conditions {
		if c.Type != string(v1.AdminLowUtilization) {
			continue
		}
		suffix, ok := strings.CutPrefix(c.Reason, lowUtilReasonDetected)
		if !ok {
			continue
		}
		index, _, _ := strings.Cut(suffix, "_")
		if n, err := strconv.Atoi(index); err == nil && n > episode {
			episode = n
		}
	}
	if episode == 0 {
		return 0, false
	}
	for _, prefix := range []string{lowUtilReasonRecovered, lowUtilReasonExempted} {
		if jobutils.FindCondition(w, &metav1.Condition{
			Type: string(v1.AdminLowUtilization), Reason: lowUtilReason(prefix, episode)}) != nil {
			return episode, false
		}
	}
	return episode, true
}

func lowUtilReason(prefix string, episode int) string {
	return fmt.Sprintf("%s%d", prefix, episode)
}

// lowUtilRuleReason names the Detected entry of one rule in an episode by the
// rule's content, e.g. Detected_1_lt11_30m. Condition reasons allow only
// letters, digits and a few separators, so anything else becomes "_".
func lowUtilRuleReason(episode int, rule v1.LowUtilizationRule) string {
	window := strings.Map(func(r rune) rune {
		if r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			return r
		}
		return '_'
	}, rule.Window)
	return fmt.Sprintf("%s_lt%d_%s", lowUtilReason(lowUtilReasonDetected, episode), rule.Threshold, window)
}

func (r *LowUtilizationController) addLowUtilCondition(ctx context.Context, w *v1.Workload,
	prefix string, episode int, message string) error {
	return r.addCondition(ctx, w,
		jobutils.NewCondition(string(v1.AdminLowUtilization), message, lowUtilReason(prefix, episode)))
}

// addCondition appends a timeline entry unless one with the same type and reason exists.
func (r *LowUtilizationController) addCondition(ctx context.Context, w *v1.Workload, cond *metav1.Condition) error {
	if jobutils.FindCondition(w, cond) != nil {
		return nil
	}
	cond.LastTransitionTime = metav1.NewTime(r.now().UTC())
	conditions := append(append([]metav1.Condition(nil), w.Status.Conditions...), *cond)
	if err := jobutils.PatchWorkloadStatusFields(ctx, r.Client, w,
		map[string]any{"conditions": conditions}); err != nil {
		return err
	}
	w.Status.Conditions = conditions
	return nil
}

func (r *LowUtilizationController) setDetected(ctx context.Context, w *v1.Workload, at time.Time) error {
	orig := w.DeepCopy()
	v1.SetAnnotation(w, v1.WorkloadLowUtilDetectedAtAnnotation, at.Format(time.RFC3339))
	return r.Patch(ctx, w, client.MergeFrom(orig))
}

// setEnforced starts the stop countdown at at, and marks the owner notified unless a notice
// went out less than cooldown before.
func (r *LowUtilizationController) setEnforced(ctx context.Context, w *v1.Workload, at time.Time, cooldown time.Duration) error {
	orig := w.DeepCopy()
	v1.SetAnnotation(w, v1.WorkloadLowUtilEnforcedAtAnnotation, at.Format(time.RFC3339))
	notifiedAt, err := time.Parse(time.RFC3339, v1.GetAnnotation(w, v1.WorkloadLowUtilNotifiedAtAnnotation))
	if err != nil || !at.Before(notifiedAt.Add(cooldown)) {
		v1.SetAnnotation(w, v1.WorkloadLowUtilNotifiedAtAnnotation, at.Format(time.RFC3339))
	}
	return r.Patch(ctx, w, client.MergeFrom(orig))
}

// recordPolicy stores the policy the decision was made under and the idle rules on the
// workload, patching only when they changed.
func (r *LowUtilizationController) recordPolicy(ctx context.Context, c lowUtilCandidate, d lowUtilDecision) error {
	record := commonpolicy.NewLowUtilRecord(c.set, c.bound)
	for _, idle := range d.idleRules {
		if i := slices.Index(record.Rules, idle.rule); i >= 0 {
			record.Matched = append(record.Matched, i)
		}
	}
	slices.Sort(record.Matched)
	if record.SameAs(commonpolicy.ReadLowUtilRecord(c.workload)) {
		return nil
	}
	record.ResolvedAt = r.now().UTC().Format(time.RFC3339)
	orig := c.workload.DeepCopy()
	v1.SetAnnotation(c.workload, v1.WorkloadLowUtilPolicyAnnotation, record.Encode())
	return r.Patch(ctx, c.workload, client.MergeFrom(orig))
}

// leavePolicy clears the detection and the policy record of a workload no policy applies to.
func (r *LowUtilizationController) leavePolicy(ctx context.Context, w *v1.Workload) error {
	return client.IgnoreNotFound(r.removeLowUtilAnnotations(ctx, w, v1.WorkloadLowUtilDetectedAtAnnotation,
		v1.WorkloadLowUtilEnforcedAtAnnotation, v1.WorkloadLowUtilActiveSinceAnnotation, v1.WorkloadLowUtilPolicyAnnotation))
}

func (r *LowUtilizationController) clearDetected(ctx context.Context, w *v1.Workload) error {
	return client.IgnoreNotFound(r.removeLowUtilAnnotations(ctx, w, v1.WorkloadLowUtilDetectedAtAnnotation,
		v1.WorkloadLowUtilEnforcedAtAnnotation, v1.WorkloadLowUtilActiveSinceAnnotation))
}

// lowUtilCooldown returns the policy cooldown, by default the shortest rule window.
func lowUtilCooldown(policy *v1.LowUtilizationPolicy) time.Duration {
	if policy.Cooldown != "" {
		return parseLowUtilDuration(policy.Cooldown)
	}
	var cooldown time.Duration
	for _, rule := range policy.EffectiveRules() {
		if window := parseLowUtilDuration(rule.Window); window > 0 && (cooldown == 0 || window < cooldown) {
			cooldown = window
		}
	}
	return cooldown
}

// removeLowUtilAnnotations removes the given annotations, patching only when one is present.
func (r *LowUtilizationController) removeLowUtilAnnotations(ctx context.Context, w *v1.Workload, keys ...string) error {
	orig := w.DeepCopy()
	changed := false
	for _, key := range keys {
		if _, ok := w.GetAnnotations()[key]; ok {
			delete(w.Annotations, key)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return r.Patch(ctx, w, client.MergeFrom(orig))
}

// parseLowUtilDuration reads an optional policy duration; the webhook has
// already rejected malformed values, so anything unreadable counts as zero.
func parseLowUtilDuration(s string) time.Duration {
	if s == "" {
		return 0
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0
	}
	return d
}
