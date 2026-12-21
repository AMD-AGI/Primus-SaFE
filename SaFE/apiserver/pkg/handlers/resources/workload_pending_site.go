/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
)

const (
	poolCapacityCondition = "AtCapacity"
	// poolBelowLimits is how the capacity state of a pool that has not reached its own limits begins.
	poolBelowLimits = poolCapacityCondition + "=False"
	// poolAtLimit is how the capacity state of a pool that has reached one of its own limits begins.
	poolAtLimit = poolCapacityCondition + "=True"
)

// nodeSize is what one node of a node class holds. A dimension the class does not state is zero.
type nodeSize struct {
	gpus        int64
	gpuResource string
	cpuMillis   int64
	memoryBytes int64
}

// sitePool is the pool that serves one namespace, the size of its nodes, and whether its shared-site line
// has been written.
type sitePool struct {
	facts      poolFacts
	node       nodeSize
	sharedTold bool
}

var nodeClassGVR = schema.GroupVersionResource{Group: "autopilot.amd.com", Version: "v1alpha1", Resource: "nodeclasses"}

// requestLines states what a Pending workload asks for and how long ago it was created.
// It is empty for any other phase.
func requestLines(w *v1.Workload, now time.Time) []string {
	if w == nil || w.Status.Phase != v1.WorkloadPending {
		return nil
	}
	var lines []string
	var parts []string
	for i := range w.Spec.Resources {
		if part := resourceWords(&w.Spec.Resources[i]); part != "" {
			parts = append(parts, part)
		}
	}
	if len(parts) > 0 {
		lines = append(lines, clipText("requested: "+strings.Join(parts, "; "), pendingEvidenceLineLimit))
	}
	if created := w.CreationTimestamp.Time; !created.IsZero() && now.After(created) {
		lines = append(lines, fmt.Sprintf("created %s ago, at %s", runningFor(now.Sub(created)), created.UTC().Format(time.RFC3339)))
	}
	return lines
}

// resourceWords formats one resource entry of a workload: its replicas and what each replica asks for.
func resourceWords(res *v1.WorkloadResource) string {
	var asks []string
	if res.GPU != "" && res.GPU != "0" {
		asks = append(asks, res.GPU+" GPU")
	}
	if res.CPU != "" {
		asks = append(asks, res.CPU+" CPU")
	}
	if res.Memory != "" {
		asks = append(asks, res.Memory+" memory")
	}
	if len(asks) == 0 {
		return ""
	}
	return fmt.Sprintf("%d replica(s), each %s", max(res.Replica, 1), strings.Join(asks, ", "))
}

// siteContextLines describes the GPU pool behind the pods of the workload that wait for a node from it:
// the pool's capacity state, the size of its nodes, its QoS levels, the account each pod is submitted as,
// whether a pod asks for a whole node, whether a queued pod waits for the site and not for the pool, and
// whether a pod of a pool at its limit waits for room in the pool.
// It is empty when no pod of the workload waits for such a node.
func (h *Handler) siteContextLines(ctx context.Context, w *v1.Workload) []string {
	factory := h.dataPlaneFactory(w)
	if factory == nil {
		return nil
	}
	var dynamicClient dynamic.Interface
	if c := factory.DynamicClient(); c != nil {
		dynamicClient = c
	}
	return siteContextLinesOf(ctx, factory.ClientSet(), dynamicClient, w.Name)
}

// siteContextLinesOf reads the pods of the workload that wait for a node and describes the pool of each
// namespace once, then each pod: its account, whether it asks for a whole node, and, once for its pool,
// whether it waits for the site and not for the pool.
func siteContextLinesOf(ctx context.Context, clientSet kubernetes.Interface, dynamicClient dynamic.Interface, workloadID string) []string {
	pods := pendingExternalPods(ctx, clientSet, workloadID)
	var lines []string
	pools := map[string]*sitePool{}
	for i := range pods {
		pod := &pods[i]
		pool, seen := pools[pod.Namespace]
		if !seen {
			pool = &sitePool{}
			var havePool bool
			if pool.facts, havePool = readPoolFacts(ctx, dynamicClient, pod.Namespace); havePool {
				pool.node = readNodeSize(ctx, dynamicClient, pool.facts.nodeClass)
				lines = append(lines, poolLines(pool.facts, pool.node)...)
			}
			pools[pod.Namespace] = pool
		}
		for _, line := range []string{submitAccountLine(pod, pool.facts), wholeNodeLine(pod, pool.node),
			sharedSiteLine(pod, pool), poolLimitLine(pod, pool.facts)} {
			if line != "" {
				lines = append(lines, line)
			}
		}
	}
	return lines
}

// poolLines formats the capacity state of a pool, the size of its nodes, and its QoS levels.
func poolLines(pool poolFacts, node nodeSize) []string {
	var lines []string
	if pool.capacity != "" {
		lines = append(lines, clipText(fmt.Sprintf("pool %s capacity %s", pool.name, pool.capacity), pendingEvidenceLineLimit))
	}
	if size := node.words(); size != "" {
		lines = append(lines, fmt.Sprintf("pool %s nodes each have %s", pool.name, size))
	}
	if len(pool.qosLadder) > 0 {
		lines = append(lines, fmt.Sprintf("pool %s submits under QoS %s", pool.name, strings.Join(pool.qosLadder, ", ")))
	}
	return lines
}

// wholeNodeLine states that a pod asks for exactly every GPU or every CPU of one node of its pool, so that it
// starts only on a node where they are all free.
// A pod that asks for more than a node holds is stated to fit no node instead.
// It is empty when the pod asks for less, or the node size is not known.
func wholeNodeLine(pod *corev1.Pod, node nodeSize) string {
	var whole, over []string
	if asked, held := effectiveRequest(pod, corev1.ResourceName(node.gpuResource)), node.gpus*1000; held > 0 {
		if asked > held {
			over = append(over, fmt.Sprintf("%s GPU where a node has %d", unitWords(asked), node.gpus))
		} else if asked == held {
			whole = append(whole, fmt.Sprintf("all %d GPU", node.gpus))
		}
	}
	if asked, held := effectiveRequest(pod, corev1.ResourceCPU), node.cpuMillis; held > 0 {
		if asked > held {
			over = append(over, fmt.Sprintf("%s where a node has %s", cpuWords(asked), unitWords(held)))
		} else if asked == held {
			whole = append(whole, "all "+cpuWords(held))
		}
	}
	if len(over) > 0 {
		return fmt.Sprintf("pod/%s asks for more than one node holds (%s): no node of the pool fits it", pod.Name, strings.Join(over, ", "))
	}
	if len(whole) == 0 {
		return ""
	}
	return fmt.Sprintf("pod/%s asks for %s of one node: it starts only on a node where they are all free",
		pod.Name, strings.Join(whole, " and "))
}

// effectiveRequest returns what the scheduler counts for a pod of one resource, in thousandths: the request
// the pod states for itself, else the larger of its containers and sidecars running together and its largest
// init step, plus the pod overhead.
func effectiveRequest(pod *corev1.Pod, name corev1.ResourceName) int64 {
	millis := func(list corev1.ResourceList) int64 {
		quantity := list[name]
		return quantity.MilliValue()
	}
	var sidecars, initPeak int64
	for i := range pod.Spec.InitContainers {
		container := &pod.Spec.InitContainers[i]
		if container.RestartPolicy != nil && *container.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			sidecars += millis(container.Resources.Requests)
			continue
		}
		initPeak = max(initPeak, sidecars+millis(container.Resources.Requests))
	}
	running := sidecars
	for i := range pod.Spec.Containers {
		running += millis(pod.Spec.Containers[i].Resources.Requests)
	}
	request := max(running, initPeak)
	if pod.Spec.Resources != nil {
		if _, stated := pod.Spec.Resources.Requests[name]; stated {
			request = millis(pod.Spec.Resources.Requests)
		}
	}
	return request + millis(pod.Spec.Overhead)
}

// sharedSiteLine states, once for a pool, that a pod whose node is queued at the site waits in the queue of
// the site's scheduler, not in the Primus-SaFE queue and not for the pool, when the pool has not reached
// its own limits. It names how many other pools draw the same kind of node.
func sharedSiteLine(pod *corev1.Pod, pool *sitePool) string {
	if pool.sharedTold || !strings.HasPrefix(pool.facts.capacity, poolBelowLimits) {
		return ""
	}
	if wait, ok := commonworkload.NodeProvisioningWaitOf(pod); !ok || wait.Reason != commonworkload.QueuedAtSite {
		return ""
	}
	pool.sharedTold = true
	line := fmt.Sprintf("pool %s has not reached its own limits and the workload has left the Primus-SaFE queue: "+
		"the wait is in the queue of the site's scheduler, for a free node", pool.facts.name)
	if pool.facts.sameNodePools > 0 {
		line += fmt.Sprintf("; %d other pool(s) draw the same kind of node from the site", pool.facts.sameNodePools)
	}
	return line
}

// submitAccountLine states the account a pod is submitted to the site as, and whether it is one of the
// shared accounts of the pool. It is empty when the pod carries no such account.
func submitAccountLine(pod *corev1.Pod, pool poolFacts) string {
	account := strings.TrimSpace(pod.Annotations[submittedAsAnnotation])
	if account == "" {
		return ""
	}
	line := fmt.Sprintf("pod/%s is submitted to the site as account %s", pod.Name, account)
	if slices.Contains(pool.rotate, account) {
		line += ", a shared account of the pool"
	}
	return clipText(line, pendingEvidenceLineLimit)
}

// poolCapacityOf returns the status, reason and message of the capacity condition of a GPUPool, or "" when
// the condition is absent or states none of them.
func poolCapacityOf(pool *unstructured.Unstructured) string {
	conditions, _, _ := unstructured.NestedSlice(pool.Object, "status", "conditions")
	for _, item := range conditions {
		cond, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		if kind, _, _ := unstructured.NestedString(cond, "type"); kind != poolCapacityCondition {
			continue
		}
		var parts, why []string
		if status, _, _ := unstructured.NestedString(cond, "status"); strings.TrimSpace(status) != "" {
			parts = append(parts, poolCapacityCondition+"="+strings.TrimSpace(status))
		}
		for _, field := range []string{"reason", "message"} {
			if text, _, _ := unstructured.NestedString(cond, field); strings.TrimSpace(text) != "" {
				why = append(why, strings.TrimSpace(text))
			}
		}
		if len(why) > 0 {
			parts = append(parts, strings.Join(why, ": "))
		}
		return strings.Join(parts, ", ")
	}
	return ""
}

// poolLimitLine states whether a pod of a pool that has reached its own limit waits for room in the pool:
// a pod told that no node is requested for it does, and a pod told of any other wait, which has a node
// requested, does not. It is empty for a pod that is told of no wait, and for any other pool.
func poolLimitLine(pod *corev1.Pod, pool poolFacts) string {
	if !strings.HasPrefix(pool.capacity, poolAtLimit) {
		return ""
	}
	wait, told := commonworkload.NodeProvisioningWaitOf(pod)
	if !told {
		return ""
	}
	if wait.Reason != commonworkload.NodeRequestHeld {
		return fmt.Sprintf("pod/%s already has a node requested for it: it does not wait for room in pool %s, "+
			"though the pool has reached its own limit", pod.Name, pool.name)
	}
	return fmt.Sprintf("pod/%s has no node requested for it: it waits for room in pool %s, which has reached its own limit "+
		"and requests no further node until it holds fewer", pod.Name, pool.name)
}

// readNodeSize returns the size of one node of a node class, or an empty size when the class is not readable.
func readNodeSize(ctx context.Context, dynamicClient dynamic.Interface, nodeClass string) nodeSize {
	if dynamicClient == nil || nodeClass == "" {
		return nodeSize{}
	}
	obj, err := dynamicClient.Resource(nodeClassGVR).Get(ctx, nodeClass, metav1.GetOptions{})
	if err != nil {
		klog.ErrorS(err, "failed to get node class for pending evidence", "nodeClass", nodeClass)
		return nodeSize{}
	}
	var size nodeSize
	size.gpus, _, _ = unstructured.NestedInt64(obj.Object, "spec", "capacity", "gpuCount")
	size.gpuResource, _, _ = unstructured.NestedString(obj.Object, "spec", "capacity", "gpuResource")
	size.cpuMillis, _, _ = unstructured.NestedInt64(obj.Object, "spec", "capacity", "cpuMillis")
	size.memoryBytes, _, _ = unstructured.NestedInt64(obj.Object, "spec", "capacity", "memoryBytes")
	return size
}

// words formats the GPUs, CPUs and memory of a node, or "" when it states none of them.
func (n nodeSize) words() string {
	var parts []string
	if n.gpus > 0 {
		parts = append(parts, fmt.Sprintf("%d GPU", n.gpus))
	}
	if n.cpuMillis > 0 {
		parts = append(parts, cpuWords(n.cpuMillis))
	}
	if n.memoryBytes > 0 {
		gibibytes := math.Round(float64(n.memoryBytes)/(1<<30)*10) / 10
		parts = append(parts, strconv.FormatFloat(gibibytes, 'f', -1, 64)+"Gi memory")
	}
	return strings.Join(parts, ", ")
}

// cpuWords formats a number of CPUs given in thousandths, keeping a fraction of a core.
func cpuWords(millis int64) string {
	return unitWords(millis) + " CPU"
}

// unitWords formats an amount given in thousandths, keeping a fraction.
func unitWords(millis int64) string {
	return strconv.FormatFloat(float64(millis)/1000, 'f', -1, 64)
}
