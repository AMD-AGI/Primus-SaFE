/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"fmt"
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
)

const poolCapacityCondition = "AtCapacity"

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
// the pool's capacity state, the size of its nodes, its QoS levels, and the account each pod is submitted as.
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
// namespace once, then the account of each pod.
func siteContextLinesOf(ctx context.Context, clientSet kubernetes.Interface, dynamicClient dynamic.Interface, workloadID string) []string {
	pods := pendingExternalPods(ctx, clientSet, workloadID)
	var lines []string
	pools := map[string]poolFacts{}
	for i := range pods {
		namespace := pods[i].Namespace
		pool, seen := pools[namespace]
		if !seen {
			var havePool bool
			if pool, havePool = readPoolFacts(ctx, dynamicClient, namespace); havePool {
				lines = append(lines, poolLines(ctx, dynamicClient, pool)...)
			}
			pools[namespace] = pool
		}
		if line := submitAccountLine(&pods[i], pool); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// poolLines formats the capacity state of a pool, the size of its nodes, and its QoS levels.
func poolLines(ctx context.Context, dynamicClient dynamic.Interface, pool poolFacts) []string {
	var lines []string
	if pool.capacity != "" {
		lines = append(lines, clipText(fmt.Sprintf("pool %s capacity %s", pool.name, pool.capacity), pendingEvidenceLineLimit))
	}
	if size := nodeSizeOf(ctx, dynamicClient, pool.nodeClass); size != "" {
		lines = append(lines, fmt.Sprintf("pool %s nodes each have %s", pool.name, size))
	}
	if len(pool.qosLadder) > 0 {
		lines = append(lines, fmt.Sprintf("pool %s submits under QoS %s", pool.name, strings.Join(pool.qosLadder, ", ")))
	}
	return lines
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

// nodeSizeOf returns the GPUs and CPUs of one node of a node class, or "" when the class is not readable.
func nodeSizeOf(ctx context.Context, dynamicClient dynamic.Interface, nodeClass string) string {
	if dynamicClient == nil || nodeClass == "" {
		return ""
	}
	obj, err := dynamicClient.Resource(nodeClassGVR).Get(ctx, nodeClass, metav1.GetOptions{})
	if err != nil {
		klog.ErrorS(err, "failed to get node class for pending evidence", "nodeClass", nodeClass)
		return ""
	}
	var parts []string
	if gpus, ok, _ := unstructured.NestedInt64(obj.Object, "spec", "capacity", "gpuCount"); ok && gpus > 0 {
		parts = append(parts, fmt.Sprintf("%d GPU", gpus))
	}
	if millis, ok, _ := unstructured.NestedInt64(obj.Object, "spec", "capacity", "cpuMillis"); ok && millis > 0 {
		parts = append(parts, strconv.FormatFloat(float64(millis)/1000, 'f', -1, 64)+" CPU")
	}
	return strings.Join(parts, ", ")
}
