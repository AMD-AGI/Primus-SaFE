/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

const (
	knownTestQoS      = "amd-hyperloom-qos"
	knownTestAccount  = "a1_primus_safe"
	knownTestEarlier  = `pod didn't trigger scale-up: controller: no submit account has room under QoS "amd-hyperloom-qos": a1_primus_safe has 1 of the scheduler's 1 per user`
	knownTestCurrent  = `pod didn't trigger scale-up: no submit account has room under QoS "amd-hyperloom-qos": a1_primus_safe has 1 job(s) submitted and not yet ended, at the scheduler's limit of 1 per user`
	knownTestPoolFull = `pod didn't trigger scale-up: the Pod's group needs a job of 1 nodes and the pool's resources have room for 0 more of them; the Pod stays Pending`
	knownTestWorkload = "aka-test-z8c44"
)

// TestParseAccountLimit checks both autopilot wordings and that an unknown clause is refused.
func TestParseAccountLimit(t *testing.T) {
	tests := []struct {
		name     string
		message  string
		ok       bool
		accounts []string
		limit    int
	}{
		{name: "earlier wording", message: knownTestEarlier, ok: true, accounts: []string{knownTestAccount}, limit: 1},
		{name: "current wording", message: knownTestCurrent, ok: true, accounts: []string{knownTestAccount}, limit: 1},
		{
			name: "current wording from the local count",
			message: `pod didn't trigger scale-up: no submit account has room under QoS "q": a holds 2 job(s) submitted and ` +
				`not yet ended in this deployment's open generations, at the scheduler's limit of 2 per user ` +
				`(the scheduler's own count could not be read)`,
			ok: true, accounts: []string{"a"}, limit: 2,
		},
		{
			name: "two accounts",
			message: `pod didn't trigger scale-up: no submit account has room under QoS "q": a has 1 of the scheduler's 1 ` +
				`per user; b has 3 job(s) submitted and not yet ended, at the scheduler's limit of 2 per user`,
			ok: true, accounts: []string{"a", "b"}, limit: 3,
		},
		{
			name: "an unknown clause",
			message: `pod didn't trigger scale-up: no submit account has room under QoS "q": a has 1 of the scheduler's 1 ` +
				`per user; b was refused at its per-user limit`,
		},
		{name: "another cause", message: "pod didn't trigger scale-up: the pool's layout is refused"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseAccountLimit(tt.message)
			assert.Equal(t, tt.ok, ok)
			if tt.ok {
				assert.Equal(t, tt.accounts, got.accounts)
				assert.Equal(t, tt.limit, got.limit)
			}
		})
	}
}

// TestAccountLimitOfSkipsBoundPods checks that a bound pod is not explained by an earlier scale-up event.
func TestAccountLimitOfSkipsBoundPods(t *testing.T) {
	tests := []struct {
		name     string
		nodeName string
		ok       bool
	}{
		{name: "an unbound pod", ok: true},
		{name: "a bound pod", nodeName: "node-1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := knownTestPod(tt.nodeName)
			event := &corev1.Event{
				ObjectMeta:     metav1.ObjectMeta{Name: "scale-up", Namespace: pod.Namespace},
				InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: pod.Name, UID: pod.UID},
				Reason:         notTriggerScaleUpReason,
				Message:        knownTestEarlier,
				Type:           corev1.EventTypeWarning,
				LastTimestamp:  metav1.Now(),
			}
			_, _, ok := accountLimitIn(scaleUpRefusalsOf(context.Background(), k8sfake.NewSimpleClientset(pod, event), knownTestWorkload))
			assert.Equal(t, tt.ok, ok)
		})
	}
}

// TestPendingExternalPodsAsksForUnboundPods checks that the list is restricted to unbound pending pods, so
// that bound pods do not count toward its limit.
func TestPendingExternalPodsAsksForUnboundPods(t *testing.T) {
	clientSet := k8sfake.NewSimpleClientset(knownTestPod(""))
	var selector string
	clientSet.PrependReactor("list", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		selector = action.(k8stesting.ListAction).GetListRestrictions().Fields.String()
		return false, nil, nil
	})
	pods := pendingExternalPods(context.Background(), clientSet, knownTestWorkload)
	assert.Len(t, pods, 1)
	assert.Contains(t, selector, "status.phase=Pending")
	assert.Contains(t, selector, "spec.nodeName=")
}

// TestParsePoolLimit checks the four autopilot wordings of a pool limit and that other causes are refused.
func TestParsePoolLimit(t *testing.T) {
	const prefix = "pod didn't trigger scale-up: the Pod's group needs a job of "
	tests := []struct {
		name    string
		message string
		ok      bool
		want    poolLimit
	}{
		{name: "running nodes", message: prefix + "2 nodes and the pool has room for 1 more; the Pod stays Pending",
			ok: true, want: poolLimit{need: 2, room: 1}},
		{name: "running resources", message: knownTestPoolFull, ok: true, want: poolLimit{need: 1}},
		{name: "submitted resources",
			message: prefix + "4 nodes and the pool's resources have room for 2 more of them in flight; the Pod stays Pending",
			ok:      true, want: poolLimit{need: 4, room: 2, submitted: true}},
		{name: "submitted nodes", message: prefix + "1 nodes and the pool may have 0 more submitted; the Pod stays Pending",
			ok: true, want: poolLimit{need: 1, submitted: true}},
		{name: "an account limit", message: knownTestCurrent},
		{name: "another cause", message: "pod didn't trigger scale-up: the Pod's group has more members than the largest " +
			"job a pool buys (4 nodes); the Pod stays Pending"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parsePoolLimit(tt.message)
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestPoolLimitInReadsTheLatestRefusal checks that a pool limit is read from the scale-up event of a pending pod.
func TestPoolLimitInReadsTheLatestRefusal(t *testing.T) {
	pod := knownTestPod("")
	event := &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: "scale-up", Namespace: pod.Namespace},
		InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: pod.Name, UID: pod.UID},
		Reason:         notTriggerScaleUpReason,
		Message:        knownTestPoolFull,
		Type:           corev1.EventTypeWarning,
		LastTimestamp:  metav1.Now(),
	}
	refusals := scaleUpRefusalsOf(context.Background(), k8sfake.NewSimpleClientset(pod, event), knownTestWorkload)
	_, _, account := accountLimitIn(refusals)
	assert.False(t, account)
	limit, namespace, ok := poolLimitIn(refusals)
	assert.True(t, ok)
	assert.Equal(t, poolLimit{need: 1}, limit)
	assert.Equal(t, pod.Namespace, namespace)
}

// TestPoolLimitSentence checks the sentence of each limit, with and without room, and without a known pool.
func TestPoolLimitSentence(t *testing.T) {
	pool := poolFacts{name: "crusoe-oai"}
	tests := []struct {
		name     string
		limit    poolLimit
		havePool bool
		contains []string
		absent   []string
	}{
		{
			name: "running limit reached", limit: poolLimit{need: 1}, havePool: true,
			contains: []string{"pool crusoe-oai already holds as many nodes as it is allowed to run at once",
				"A node counts until Autopilot has released it", "needs 1 node and starts when the pool has room",
				"raise the pool's limit to run more at once."},
		},
		{
			name: "running limit with some room", limit: poolLimit{need: 4, room: 2}, havePool: true,
			contains: []string{"it needs 4 nodes at once and pool crusoe-oai has room for only 2 more",
				"starts when the pool has room for all of them"},
		},
		{
			name: "submitted limit reached", limit: poolLimit{need: 2, submitted: true}, havePool: true,
			contains: []string{"pool crusoe-oai already has as many node requests waiting to start as it is allowed at once",
				"needs 2 nodes and is retried when one of those requests starts or ends",
				"raise the pool's limit to request more at once."},
			absent: []string{"A node counts"},
		},
		{
			name: "submitted limit with some room", limit: poolLimit{need: 3, room: 1, submitted: true}, havePool: true,
			contains: []string{"it needs 3 nodes at once and pool crusoe-oai may request only 1 more"},
		},
		{
			name: "the pool is unknown", limit: poolLimit{need: 1},
			contains: []string{"its pool already holds as many nodes"},
			absent:   []string{"crusoe-oai"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := poolLimitSentence(tt.limit, pool, tt.havePool)
			for _, want := range tt.contains {
				assert.Contains(t, got, want)
			}
			for _, notWant := range tt.absent {
				assert.NotContains(t, got, notWant)
			}
		})
	}
}

// TestHoldersAreNotNamedToAnIsolatedUser checks that the holders of the slots are not read for a workload without node
// volumes, whose owner may read their own workloads only.
func TestHoldersAreNotNamedToAnIsolatedUser(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w"}}
	assert.True(t, namesHolders(w))
	v1.SetAnnotation(w, v1.WorkloadNodeVolumesOffAnnotation, v1.TrueStr)
	assert.False(t, namesHolders(w))
}

// TestAccountLimitSentenceNamesHolders checks when the slot holders are named.
func TestAccountLimitSentenceNamesHolders(t *testing.T) {
	now := time.Now()
	singleQoS := poolFacts{name: "crusoe-oai", submitAccount: serviceSubmitAccount,
		rotate: []string{knownTestAccount}, qosLadder: []string{knownTestQoS}}
	twoQoS := singleQoS
	twoQoS.qosLadder = []string{knownTestQoS, "amd-burst-qos"}
	holders := func(names ...string) []slotHolder {
		var out []slotHolder
		for i, name := range names {
			out = append(out, slotHolder{workload: name, since: now.Add(-time.Duration(i+21) * time.Hour)})
		}
		return out
	}
	limitOf := func(n int) accountLimit {
		return accountLimit{qos: knownTestQoS, accounts: []string{knownTestAccount}, limit: n}
	}
	tests := []struct {
		name     string
		limit    accountLimit
		pool     poolFacts
		havePool bool
		holders  []slotHolder
		contains []string
		absent   []string
	}{
		{
			name: "one holder fills one slot", limit: limitOf(1), pool: singleQoS, havePool: true, holders: holders("w1"),
			contains: []string{"pool crusoe-oai", "one shared service account, a1_primus_safe", "a single QoS, amd-hyperloom-qos",
				"that slot is in use by w1 (running for 21h)", "It starts when that workload ends"},
		},
		{
			name: "fewer holders than slots", limit: limitOf(4), pool: singleQoS, havePool: true, holders: holders("w1"),
			contains: []string{"all of them are in use by other jobs", "It starts when one of them ends"},
			absent:   []string{"w1", "that workload ends"},
		},
		{
			name: "more holders than are listed", limit: limitOf(5), pool: singleQoS, havePool: true,
			holders:  holders("w1", "w2", "w3", "w4", "w5"),
			contains: []string{"w1 (running for 21h), w2 (running for 22h), w3 (running for 23h), and 2 more"},
			absent:   []string{"w4"},
		},
		{
			name: "the pool has more than one QoS", limit: limitOf(1), pool: twoQoS, havePool: true, holders: holders("w1"),
			contains: []string{"that slot is in use by another job", "It starts when that job ends"},
			absent:   []string{"w1"},
		},
		{
			name: "the pool is unknown", limit: limitOf(1), holders: holders("w1"),
			contains: []string{"it is submitted as a1_primus_safe under QoS amd-hyperloom-qos", "that slot is in use by another job"},
			absent:   []string{"w1"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := accountLimitSentence(tt.limit, tt.pool, tt.havePool, tt.holders, now)
			for _, want := range tt.contains {
				assert.Contains(t, got, want)
			}
			for _, notWant := range tt.absent {
				assert.NotContains(t, got, notWant)
			}
		})
	}
}

// TestKnownCauseLeadsWithOneSentence checks that a known cause is one sentence on its first line, with the
// rest on the lines after it.
func TestKnownCauseLeadsWithOneSentence(t *testing.T) {
	pool := poolFacts{name: "crusoe-oai", submitAccount: serviceSubmitAccount,
		rotate: []string{knownTestAccount}, qosLadder: []string{knownTestQoS}}
	account := accountLimit{qos: knownTestQoS, accounts: []string{knownTestAccount}, limit: 1}
	causes := map[string]string{
		"account limit":            accountLimitSentence(account, pool, true, nil, time.Now()),
		"account limit, no pool":   accountLimitSentence(account, poolFacts{}, false, nil, time.Now()),
		"running limit reached":    poolLimitSentence(poolLimit{need: 1}, pool, true),
		"running limit with room":  poolLimitSentence(poolLimit{need: 4, room: 2}, pool, true),
		"submitted limit reached":  poolLimitSentence(poolLimit{need: 2, submitted: true}, pool, true),
		"submitted limit, no pool": poolLimitSentence(poolLimit{need: 3, room: 1, submitted: true}, pool, false),
	}
	for name, cause := range causes {
		t.Run(name, func(t *testing.T) {
			reason, detail := pendingReasonParts(cause)
			assert.True(t, strings.HasPrefix(reason, "This workload is waiting because "))
			assert.True(t, strings.HasSuffix(reason, "."))
			assert.NotContains(t, reason, ". ")
			assert.NotEmpty(t, detail)
			for _, line := range strings.Split(detail, "\n") {
				assert.True(t, strings.HasSuffix(line, "."), line)
			}
		})
	}
}

// knownTestPod returns a pending external pod of the test workload, bound to nodeName when it is set.
func knownTestPod(nodeName string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      knownTestWorkload + "-master-0",
			Namespace: "crusoe-oai",
			UID:       "pod-uid",
			Labels:    map[string]string{v1.WorkloadIdLabel: knownTestWorkload, v1.ExternalExecutionLabel: v1.TrueStr},
		},
		Spec:   corev1.PodSpec{NodeName: nodeName},
		Status: corev1.PodStatus{Phase: corev1.PodPending},
	}
}
