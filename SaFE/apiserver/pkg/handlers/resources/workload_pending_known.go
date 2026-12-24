/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

const (
	notTriggerScaleUpReason = "NotTriggerScaleUp"
	triggeredScaleUpReason  = "TriggeredScaleUp"
	submittedAsAnnotation   = v1.ExternalExecutionPrefix + "submitted-as"
	serviceSubmitAccount    = "Service"
	creatorSubmitAccount    = "Creator"
	slotHolderLimit         = 3
)

var gpuPoolGVR = schema.GroupVersionResource{Group: "autopilot.amd.com", Version: "v1alpha1", Resource: "gpupools"}

// accountLimitPattern matches the scale-up event stating that every submit account of a pool is full under one QoS.
var accountLimitPattern = regexp.MustCompile(`no submit account has room under QoS "([^"]+)": (.+)$`)

// accountClausePatterns match one full account of that event, in the current and the earlier wording.
var accountClausePatterns = []*regexp.Regexp{
	regexp.MustCompile(`^(\S+) (?:has|holds) (\d+) job\(s\) submitted and not yet ended(?: in this deployment's open generations)?, at the scheduler's limit of (\d+) per user`),
	regexp.MustCompile(`^(\S+) (?:has|holds) (\d+) of the scheduler's (\d+) per user`),
}

// poolLimitPattern matches the scale-up event stating that a group's nodes do not fit under a limit of its pool.
// The room is in group 2 or 3 for the limit on running nodes, and in group 3 with group 4, or in group 5, for the
// limit on nodes requested and not yet started.
var poolLimitPattern = regexp.MustCompile(`the Pod's group needs a job of (\d+) nodes and the pool` +
	`(?: has room for (\d+) more|'s resources have room for (\d+) more of them( in flight)?| may have (\d+) more submitted);`)

// accountLimit is a QoS whose submit accounts are all full, and the jobs those accounts may hold together.
type accountLimit struct {
	qos      string
	accounts []string
	limit    int
}

// poolLimit is a pool limit that the nodes of one group do not fit under.
type poolLimit struct {
	need      int
	room      int
	submitted bool
}

// scaleUpRefusal is the latest scale-up decision of one unbound pending pod, when it is a refusal.
type scaleUpRefusal struct {
	message   string
	namespace string
}

// poolFacts is the submit configuration of the GPUPool that serves one namespace, its node class,
// its capacity state as the pool reports it, and how many other pools use its node class.
type poolFacts struct {
	name          string
	submitAccount string
	rotate        []string
	qosLadder     []string
	nodeClass     string
	capacity      string
	sameNodePools int
}

// slotHolder is another workload running as one of the full accounts, with its earliest pod start.
type slotHolder struct {
	workload string
	since    time.Time
}

// knownPendingReason explains a pending cause that the data plane states in full, without a summary.
// It is empty when no such cause is found.
func (h *Handler) knownPendingReason(ctx context.Context, w *v1.Workload) string {
	if w == nil {
		return ""
	}
	factory := h.dataPlaneFactory(w)
	if factory == nil {
		return ""
	}
	clientSet := factory.ClientSet()
	refusals := scaleUpRefusalsOf(ctx, clientSet, w.Name)
	if len(refusals) == 0 {
		return ""
	}
	var dynamicClient dynamic.Interface
	if c := factory.DynamicClient(); c != nil {
		dynamicClient = c
	}
	if limit, namespace, ok := accountLimitIn(refusals); ok {
		pool, havePool := readPoolFacts(ctx, dynamicClient, namespace)
		var holders []slotHolder
		if holdersCountable(limit, pool, havePool) && namesHolders(w) {
			holders = slotHolders(ctx, clientSet, namespace, w.Name, limit.accounts)
		}
		return accountLimitSentence(limit, pool, havePool, holders, time.Now())
	}
	if limit, namespace, ok := poolLimitIn(refusals); ok {
		pool, havePool := readPoolFacts(ctx, dynamicClient, namespace)
		return poolLimitSentence(limit, pool, havePool)
	}
	return ""
}

// accountLimitIn returns the first refusal that is an account limit, parsed, with the namespace of its pod.
func accountLimitIn(refusals []scaleUpRefusal) (accountLimit, string, bool) {
	for _, refusal := range refusals {
		if limit, ok := parseAccountLimit(refusal.message); ok {
			return limit, refusal.namespace, true
		}
	}
	return accountLimit{}, "", false
}

// poolLimitIn returns the first refusal that is a pool limit, parsed, with the namespace of its pod.
func poolLimitIn(refusals []scaleUpRefusal) (poolLimit, string, bool) {
	for _, refusal := range refusals {
		if limit, ok := parsePoolLimit(refusal.message); ok {
			return limit, refusal.namespace, true
		}
	}
	return poolLimit{}, "", false
}

// scaleUpRefusalsOf lists the unbound pending external pods of the workload whose latest scale-up event is a
// refusal, with the message of that event.
func scaleUpRefusalsOf(ctx context.Context, clientSet kubernetes.Interface, workloadID string) []scaleUpRefusal {
	pods := pendingExternalPods(ctx, clientSet, workloadID)
	var refusals []scaleUpRefusal
	for i := range pods {
		ev := latestScaleUpEvent(ctx, clientSet, &pods[i])
		if ev == nil || ev.Reason != notTriggerScaleUpReason {
			continue
		}
		refusals = append(refusals, scaleUpRefusal{message: ev.Message, namespace: pods[i].Namespace})
	}
	return refusals
}

// pendingExternalPods lists the unbound pending external pods of the workload.
func pendingExternalPods(ctx context.Context, clientSet kubernetes.Interface, workloadID string) []corev1.Pod {
	if clientSet == nil || workloadID == "" {
		return nil
	}
	pods, err := clientSet.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{
		LabelSelector: labels.Set{v1.WorkloadIdLabel: workloadID, v1.ExternalExecutionLabel: v1.TrueStr}.String(),
		FieldSelector: fields.AndSelectors(
			fields.OneTermEqualSelector("status.phase", string(corev1.PodPending)),
			fields.OneTermEqualSelector("spec.nodeName", ""),
		).String(),
		Limit: pendingEvidencePodLimit,
	})
	if err != nil {
		klog.ErrorS(err, "failed to list pending pods for a known cause", "workload", workloadID)
		return nil
	}
	var unbound []corev1.Pod
	for i := range pods.Items {
		if pods.Items[i].Spec.NodeName == "" {
			unbound = append(unbound, pods.Items[i])
		}
	}
	return unbound
}

// latestScaleUpEvent returns the newest scale-up decision recorded on one pod, or nil.
func latestScaleUpEvent(ctx context.Context, clientSet kubernetes.Interface, pod *corev1.Pod) *corev1.Event {
	list, err := clientSet.CoreV1().Events(pod.Namespace).List(ctx, metav1.ListOptions{
		FieldSelector: fields.AndSelectors(
			fields.OneTermEqualSelector("involvedObject.name", pod.Name),
			fields.OneTermEqualSelector("involvedObject.kind", "Pod"),
		).String(),
	})
	if err != nil || list == nil {
		if err != nil {
			klog.ErrorS(err, "failed to list pod events for a known cause", "pod", pod.Name)
		}
		return nil
	}
	var latest *corev1.Event
	for i := range list.Items {
		ev := &list.Items[i]
		if ev.Reason != notTriggerScaleUpReason && ev.Reason != triggeredScaleUpReason {
			continue
		}
		if ev.InvolvedObject.UID != "" && pod.UID != "" && ev.InvolvedObject.UID != pod.UID {
			continue
		}
		if latest == nil || eventLastTime(ev).After(eventLastTime(latest)) {
			latest = ev
		}
	}
	return latest
}

// parseAccountLimit reads an account-limit event message. Every account clause must be understood.
func parseAccountLimit(message string) (accountLimit, bool) {
	m := accountLimitPattern.FindStringSubmatch(strings.TrimSpace(message))
	if m == nil {
		return accountLimit{}, false
	}
	result := accountLimit{qos: m[1]}
	for _, clause := range strings.Split(m[2], "; ") {
		account, limit, ok := parseAccountClause(clause)
		if !ok {
			return accountLimit{}, false
		}
		result.accounts = append(result.accounts, account)
		result.limit += limit
	}
	return result, len(result.accounts) > 0
}

// parseAccountClause reads one full account and its per-user limit.
func parseAccountClause(clause string) (string, int, bool) {
	for _, pattern := range accountClausePatterns {
		m := pattern.FindStringSubmatch(strings.TrimSpace(clause))
		if m == nil {
			continue
		}
		limit, err := strconv.Atoi(m[3])
		if err != nil || limit <= 0 {
			return "", 0, false
		}
		return m[1], limit, true
	}
	return "", 0, false
}

// parsePoolLimit reads a pool-limit event message: the nodes the group needs, the room left under the limit,
// and which limit it is.
func parsePoolLimit(message string) (poolLimit, bool) {
	m := poolLimitPattern.FindStringSubmatch(message)
	if m == nil {
		return poolLimit{}, false
	}
	room, submitted := m[2], false
	switch {
	case m[3] != "":
		room, submitted = m[3], m[4] != ""
	case m[5] != "":
		room, submitted = m[5], true
	}
	need, err := strconv.Atoi(m[1])
	if err != nil || need <= 0 {
		return poolLimit{}, false
	}
	left, err := strconv.Atoi(room)
	if err != nil {
		return poolLimit{}, false
	}
	return poolLimit{need: need, room: left, submitted: submitted}, true
}

// readPoolFacts reads the GPUPool whose spec.namespace is the namespace. It is false when none is readable.
func readPoolFacts(ctx context.Context, dynamicClient dynamic.Interface, namespace string) (poolFacts, bool) {
	if dynamicClient == nil || namespace == "" {
		return poolFacts{}, false
	}
	list, err := dynamicClient.Resource(gpuPoolGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		klog.ErrorS(err, "failed to list gpu pools for a known cause", "namespace", namespace)
		return poolFacts{}, false
	}
	for i := range list.Items {
		item := &list.Items[i]
		if ns, _, _ := unstructured.NestedString(item.Object, "spec", "namespace"); ns != namespace {
			continue
		}
		facts := poolFacts{name: item.GetName(), capacity: poolCapacityOf(item)}
		facts.nodeClass, _, _ = unstructured.NestedString(item.Object, "spec", "nodeClass")
		facts.submitAccount, _, _ = unstructured.NestedString(item.Object, "spec", "submitAccount")
		facts.rotate, _, _ = unstructured.NestedStringSlice(item.Object, "spec", "rotateAccounts")
		rungs, _, _ := unstructured.NestedSlice(item.Object, "spec", "layout", "qosLadder")
		for _, rung := range rungs {
			if r, ok := rung.(map[string]interface{}); ok {
				if qos, _, _ := unstructured.NestedString(r, "qos"); qos != "" {
					facts.qosLadder = append(facts.qosLadder, qos)
				}
			}
		}
		facts.sameNodePools = sameNodePoolsOf(list.Items, i)
		return facts, true
	}
	return poolFacts{}, false
}

// sameNodePoolsOf counts the pools other than the one at index self that use its node class.
// It is zero when that pool names no node class.
func sameNodePoolsOf(pools []unstructured.Unstructured, self int) int {
	nodeClass, _, _ := unstructured.NestedString(pools[self].Object, "spec", "nodeClass")
	if nodeClass == "" {
		return 0
	}
	count := 0
	for i := range pools {
		if other, _, _ := unstructured.NestedString(pools[i].Object, "spec", "nodeClass"); i != self && other == nodeClass {
			count++
		}
	}
	return count
}

// namesHolders reports whether the reason of a workload may name those of others. The owner of one without node volumes,
// an isolated user, may read their own workloads only.
func namesHolders(w *v1.Workload) bool {
	return !v1.IsNodeVolumesOff(w)
}

// slotHolders lists the other workloads in the namespace with a running pod submitted as one of the accounts,
// oldest first.
func slotHolders(ctx context.Context, clientSet kubernetes.Interface, namespace, self string, accounts []string) []slotHolder {
	if clientSet == nil || namespace == "" || len(accounts) == 0 {
		return nil
	}
	listOpts := metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("status.phase", string(corev1.PodRunning)).String(),
		Limit:         pendingEvidencePodListLimit,
	}
	since := map[string]time.Time{}
	for page := 0; page < pendingEvidencePodListPages; page++ {
		list, err := clientSet.CoreV1().Pods(namespace).List(ctx, listOpts)
		if err != nil {
			klog.ErrorS(err, "failed to list running pods for a known cause", "namespace", namespace)
			break
		}
		for i := range list.Items {
			recordSlotHolder(since, &list.Items[i], self, accounts)
		}
		if list.Continue == "" {
			break
		}
		listOpts.Continue = list.Continue
	}
	holders := make([]slotHolder, 0, len(since))
	for workload, at := range since {
		holders = append(holders, slotHolder{workload: workload, since: at})
	}
	sort.Slice(holders, func(i, j int) bool {
		if !holders[i].since.Equal(holders[j].since) {
			return holders[i].since.Before(holders[j].since)
		}
		return holders[i].workload < holders[j].workload
	})
	return holders
}

// recordSlotHolder keeps the earliest start of a running pod that another workload submitted as one of the accounts.
func recordSlotHolder(since map[string]time.Time, pod *corev1.Pod, self string, accounts []string) {
	workload := pod.Labels[v1.WorkloadIdLabel]
	if workload == "" || workload == self || pod.DeletionTimestamp != nil {
		return
	}
	account := pod.Annotations[submittedAsAnnotation]
	if account == "" || !slices.Contains(accounts, account) {
		return
	}
	at := pod.CreationTimestamp.Time
	if pod.Status.StartTime != nil {
		at = pod.Status.StartTime.Time
	}
	if prev, ok := since[workload]; !ok || at.Before(prev) {
		since[workload] = at
	}
}

// holdersCountable reports whether every job of the accounts in the pool's namespace runs under the limited QoS:
// the pool is known and that QoS is its only level.
func holdersCountable(limit accountLimit, pool poolFacts, havePool bool) bool {
	return havePool && len(pool.qosLadder) == 1 && pool.qosLadder[0] == limit.qos
}

// namedHolders returns the holders that may be named: they run under the limited QoS and fill every slot.
// It is nil otherwise, since some slots are then held by jobs that were not found.
func namedHolders(limit accountLimit, pool poolFacts, havePool bool, holders []slotHolder) []slotHolder {
	if !holdersCountable(limit, pool, havePool) || len(holders) < limit.limit {
		return nil
	}
	return holders
}

// accountLimitSentence explains an account limit with the pool's submit configuration and the slot holders.
// Its first line is the cause in one sentence; the line after it says when the workload starts.
func accountLimitSentence(limit accountLimit, pool poolFacts, havePool bool, holders []slotHolder, now time.Time) string {
	var b strings.Builder
	b.WriteString("This workload is waiting because ")
	if havePool {
		fmt.Fprintf(&b, "pool %s %s %s", pool.name, poolSubmitWords(pool, limit.accounts), poolQoSWords(pool, limit.qos))
	} else {
		fmt.Fprintf(&b, "it is submitted as %s under QoS %s,", strings.Join(limit.accounts, ", "), limit.qos)
	}
	who := "that account"
	if len(limit.accounts) > 1 {
		who = "those accounts together"
	}
	fmt.Fprintf(&b, " and the scheduler allows %s only %s running or queued under that QoS at a time; ", who, jobCount(limit.limit))
	named := namedHolders(limit, pool, havePool, holders)
	b.WriteString(slotHolderWords(limit.limit, named, now))
	ends := "one of them ends"
	switch {
	case len(named) == 1:
		ends = "that workload ends"
	case len(named) == 0 && limit.limit == 1:
		ends = "that job ends"
	}
	fmt.Fprintf(&b, ".\nIt starts when %s; to run more at once, an administrator can add accounts or QoS levels "+
		"to the pool, or raise the per-user limit.", ends)
	return b.String()
}

// poolLimitSentence explains a pool limit: which limit is reached, the nodes the workload needs, and when it starts.
// Its first line is the cause in one sentence; the lines after it hold the rest, one sentence each.
func poolLimitSentence(limit poolLimit, pool poolFacts, havePool bool) string {
	name := "its pool"
	if havePool {
		name = "pool " + pool.name
	}
	need := nodeCount(limit.need)
	var b strings.Builder
	b.WriteString("This workload is waiting because ")
	switch {
	case limit.submitted && limit.room <= 0:
		fmt.Fprintf(&b, "%s already has as many node requests waiting to start as it is allowed at once, so no node "+
			"can be requested for it now.\nThis workload needs %s and is retried when one of those requests starts or ends",
			name, need)
	case limit.submitted:
		fmt.Fprintf(&b, "it needs %s at once and %s may request only %d more under its limit of node requests waiting "+
			"to start.\nThis workload is retried when enough of those requests start or end", need, name, limit.room)
	case limit.room <= 0:
		fmt.Fprintf(&b, "%s already holds as many nodes as it is allowed to run at once, so no node can be added for "+
			"it now.\nA node counts until Autopilot has released it, which can be after its workload was stopped.\n"+
			"This workload needs %s and starts when the pool has room", name, need)
	default:
		fmt.Fprintf(&b, "it needs %s at once and %s has room for only %d more under its limit of nodes running at "+
			"once.\nA node counts until Autopilot has released it, which can be after its workload was stopped.\n"+
			"This workload starts when the pool has room for all of them", need, name, limit.room)
	}
	action := "run"
	if limit.submitted {
		action = "request"
	}
	fmt.Fprintf(&b, "; an administrator can raise the pool's limit to %s more at once.", action)
	return b.String()
}

// poolSubmitWords says which accounts the pool submits as.
func poolSubmitWords(pool poolFacts, accounts []string) string {
	if strings.EqualFold(pool.submitAccount, creatorSubmitAccount) {
		return fmt.Sprintf("submits each job as its creator's account, %s,", strings.Join(accounts, ", "))
	}
	shared := ""
	if strings.EqualFold(pool.submitAccount, serviceSubmitAccount) {
		shared = "shared service "
		if len(pool.rotate) > 0 {
			accounts = pool.rotate
		}
	}
	if len(accounts) == 1 {
		return fmt.Sprintf("submits every job as one %saccount, %s,", shared, accounts[0])
	}
	return fmt.Sprintf("submits jobs as %d %saccounts (%s),", len(accounts), shared, strings.Join(accounts, ", "))
}

// poolQoSWords says which QoS levels the pool submits under.
func poolQoSWords(pool poolFacts, qos string) string {
	switch len(pool.qosLadder) {
	case 0:
		return fmt.Sprintf("under QoS %s,", qos)
	case 1:
		return fmt.Sprintf("under a single QoS, %s,", qos)
	}
	return fmt.Sprintf("under QoS %s (the pool's QoS levels are %s),", qos, strings.Join(pool.qosLadder, ", "))
}

// slotHolderWords names the workloads that hold the slots, or says that other jobs hold them.
func slotHolderWords(limit int, holders []slotHolder, now time.Time) string {
	subject := "all of them are"
	if limit == 1 {
		subject = "that slot is"
	}
	if len(holders) == 0 {
		if limit == 1 {
			return subject + " in use by another job"
		}
		return subject + " in use by other jobs"
	}
	shown := holders
	if len(shown) > slotHolderLimit {
		shown = shown[:slotHolderLimit]
	}
	names := make([]string, 0, len(shown)+1)
	for _, holder := range shown {
		names = append(names, fmt.Sprintf("%s (running for %s)", holder.workload, runningFor(now.Sub(holder.since))))
	}
	if more := len(holders) - len(shown); more > 0 {
		names = append(names, fmt.Sprintf("and %d more", more))
	}
	return subject + " in use by " + strings.Join(names, ", ")
}

// jobCount formats a number of jobs.
func jobCount(n int) string {
	if n == 1 {
		return "1 job"
	}
	return fmt.Sprintf("%d jobs", n)
}

// nodeCount formats a number of nodes.
func nodeCount(n int) string {
	if n == 1 {
		return "1 node"
	}
	return fmt.Sprintf("%d nodes", n)
}

// runningFor formats a running time in whole minutes, hours, or days.
func runningFor(d time.Duration) string {
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%dm", max(int(d/time.Minute), 1))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d/time.Hour))
	default:
		return fmt.Sprintf("%dd", int(d/(24*time.Hour)))
	}
}
