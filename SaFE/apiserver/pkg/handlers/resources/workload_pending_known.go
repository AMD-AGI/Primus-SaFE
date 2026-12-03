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

// accountLimit is a QoS whose submit accounts are all full, and the jobs those accounts may hold together.
type accountLimit struct {
	qos      string
	accounts []string
	limit    int
}

// poolFacts is the submit configuration of the GPUPool that serves one namespace.
type poolFacts struct {
	name          string
	submitAccount string
	rotate        []string
	qosLadder     []string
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
	limit, namespace, ok := accountLimitOf(ctx, clientSet, w.Name)
	if !ok {
		return ""
	}
	var dynamicClient dynamic.Interface
	if c := factory.DynamicClient(); c != nil {
		dynamicClient = c
	}
	pool, havePool := readPoolFacts(ctx, dynamicClient, namespace)
	var holders []slotHolder
	if holdersCountable(limit, pool, havePool) {
		holders = slotHolders(ctx, clientSet, namespace, w.Name, limit.accounts)
	}
	return accountLimitSentence(limit, pool, havePool, holders, time.Now())
}

// accountLimitOf finds an unbound pending external pod of the workload whose latest scale-up event is an account
// limit. It returns the parsed limit and the namespace of that pod.
func accountLimitOf(ctx context.Context, clientSet kubernetes.Interface, workloadID string) (accountLimit, string, bool) {
	if clientSet == nil || workloadID == "" {
		return accountLimit{}, "", false
	}
	pods, err := clientSet.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{
		LabelSelector: labels.Set{v1.WorkloadIdLabel: workloadID, v1.ExternalExecutionLabel: v1.TrueStr}.String(),
		FieldSelector: fields.OneTermEqualSelector("status.phase", string(corev1.PodPending)).String(),
		Limit:         pendingEvidencePodLimit,
	})
	if err != nil {
		klog.ErrorS(err, "failed to list pending pods for a known cause", "workload", workloadID)
		return accountLimit{}, "", false
	}
	for i := range pods.Items {
		if pods.Items[i].Spec.NodeName != "" {
			continue
		}
		ev := latestScaleUpEvent(ctx, clientSet, &pods.Items[i])
		if ev == nil || ev.Reason != notTriggerScaleUpReason {
			continue
		}
		if limit, ok := parseAccountLimit(ev.Message); ok {
			return limit, pods.Items[i].Namespace, true
		}
	}
	return accountLimit{}, "", false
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
		facts := poolFacts{name: item.GetName()}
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
		return facts, true
	}
	return poolFacts{}, false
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
	fmt.Fprintf(&b, ". It starts when %s; to run more at once, an administrator can add accounts or QoS levels "+
		"to the pool, or raise the per-user limit.", ends)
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
