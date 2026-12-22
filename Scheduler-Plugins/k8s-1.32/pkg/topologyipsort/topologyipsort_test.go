package topologyipsort

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	clientsetfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/klog/v2"
	"k8s.io/kubernetes/pkg/scheduler/framework"
	"k8s.io/utils/pointer"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/scheduler-plugins/apis/scheduling/v1alpha1"
)

func TestTopologyIPSort_Name(t *testing.T) {
	plugin := &TopologyIPSort{}
	if got := plugin.Name(); got != Name {
		t.Errorf("TopologyIPSort.Name() = %v, want %v", got, Name)
	}
}

func TestGetIPIndex(t *testing.T) {
	withAddresses := func(addresses ...corev1.NodeAddress) *framework.NodeInfo {
		nodeInfo := framework.NewNodeInfo()
		nodeInfo.SetNode(&corev1.Node{Status: corev1.NodeStatus{Addresses: addresses}})
		return nodeInfo
	}
	tests := []struct {
		name     string
		nodeInfo *framework.NodeInfo
		want     int
	}{
		{
			name: "node with valid internal IP",
			nodeInfo: func() *framework.NodeInfo {
				nodeInfo := framework.NewNodeInfo()
				node := &corev1.Node{
					Status: corev1.NodeStatus{
						Addresses: []corev1.NodeAddress{
							{
								Type:    corev1.NodeInternalIP,
								Address: "192.168.1.1",
							},
						},
					},
				}
				nodeInfo.SetNode(node)
				return nodeInfo
			}(),
			want: 3232235777, // 192.168.1.1 converted to int
		},
		{
			name: "node without internal IP",
			nodeInfo: func() *framework.NodeInfo {
				nodeInfo := framework.NewNodeInfo()
				node := &corev1.Node{
					Status: corev1.NodeStatus{
						Addresses: []corev1.NodeAddress{
							{
								Type:    corev1.NodeExternalIP,
								Address: "10.0.0.1",
							},
						},
					},
				}
				nodeInfo.SetNode(node)
				return nodeInfo
			}(),
			want: 0,
		},
		{
			name: "node with invalid IP format",
			nodeInfo: func() *framework.NodeInfo {
				nodeInfo := framework.NewNodeInfo()
				node := &corev1.Node{
					Status: corev1.NodeStatus{
						Addresses: []corev1.NodeAddress{
							{
								Type:    corev1.NodeInternalIP,
								Address: "invalid-ip",
							},
						},
					},
				}
				nodeInfo.SetNode(node)
				return nodeInfo
			}(),
			want: 0,
		},
		{
			name:     "an address of five parts is not an IPv4 address",
			nodeInfo: withAddresses(corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "1.2.3.4.0"}),
			want:     0,
		},
		{
			name: "the IPv4 address after an IPv6 address is used",
			nodeInfo: withAddresses(
				corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "fd00::1"},
				corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: "10.0.0.7"},
			),
			want: 167772167, // 10.0.0.7 converted to int
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := getIPIndex(tt.nodeInfo); got != tt.want {
				t.Errorf("getIPIndex() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestLess(t *testing.T) {
	tests := []struct {
		name string
		pod1 *corev1.Pod
		pod2 *corev1.Pod
		want *bool
	}{
		{
			name: "pods with different priorities",
			pod1: &corev1.Pod{
				Spec: corev1.PodSpec{
					Priority: pointer.Int32(10),
				},
			},
			pod2: &corev1.Pod{
				Spec: corev1.PodSpec{
					Priority: pointer.Int32(5),
				},
			},
			want: pointer.Bool(true), // higher priority should come first
		},
		{
			name: "pods with same priority, different pod groups",
			pod1: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						v1alpha1.PodGroupLabel: "group1",
					},
				},
				Spec: corev1.PodSpec{
					Priority: pointer.Int32(5),
				},
			},
			pod2: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						v1alpha1.PodGroupLabel: "group2",
					},
				},
				Spec: corev1.PodSpec{
					Priority: pointer.Int32(5),
				},
			},
			want: nil, // should return nil when pod groups are different
		},
		{
			name: "pods with same priority and pod group, different replica types",
			pod1: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						v1alpha1.PodGroupLabel: "group1",
						ReplicaTypeLabel:       ReplicaMaster,
					},
				},
				Spec: corev1.PodSpec{
					Priority: pointer.Int32(5),
				},
			},
			pod2: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						v1alpha1.PodGroupLabel: "group1",
						ReplicaTypeLabel:       "worker",
					},
				},
				Spec: corev1.PodSpec{
					Priority: pointer.Int32(5),
				},
			},
			want: pointer.Bool(true), // master should come before worker
		},
		{
			name: "pods of one group without replica labels, names in order",
			pod1: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "a",
					Labels: map[string]string{v1alpha1.PodGroupLabel: "group1"},
				},
			},
			pod2: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "b",
					Labels: map[string]string{v1alpha1.PodGroupLabel: "group1"},
				},
			},
			want: pointer.Bool(true), // the names order them
		},
		{
			name: "pods of one group without replica labels, names in reverse order",
			pod1: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "b",
					Labels: map[string]string{v1alpha1.PodGroupLabel: "group1"},
				},
			},
			pod2: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "a",
					Labels: map[string]string{v1alpha1.PodGroupLabel: "group1"},
				},
			},
			want: pointer.Bool(false),
		},
		{
			name: "pods of one group with different replica indexes",
			pod1: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "b",
					Labels: map[string]string{
						v1alpha1.PodGroupLabel: "group1",
						ReplicaTypeLabel:       "worker",
						ReplicaIndexLabel:      "0",
					},
				},
			},
			pod2: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "a",
					Labels: map[string]string{
						v1alpha1.PodGroupLabel: "group1",
						ReplicaTypeLabel:       "worker",
						ReplicaIndexLabel:      "1",
					},
				},
			},
			want: pointer.Bool(true), // the index comes before the name
		},
		{
			name: "pods of no group",
			pod1: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "a"}},
			pod2: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "b"}},
			want: pointer.Bool(false), // their names do not order them
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := less(tt.pod1, tt.pod2)
			if tt.want == nil {
				if got != nil {
					t.Errorf("less() = %v, want nil", got)
				}
			} else {
				if got == nil || *got != *tt.want {
					t.Errorf("less() = %v, want %v", got, tt.want)
				}
			}
		})
	}
}

func TestGetUnit(t *testing.T) {
	tests := []struct {
		name string
		pod  *corev1.Pod
		want int
	}{
		{
			name: "pod without annotations",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod",
				},
			},
			want: 1, // default value when no annotations
		},
		{
			name: "pod with topology annotations",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod",
					Annotations: map[string]string{
						TPCountAnnotation: "2",
						EPCountAnnotation: "3",
						CPCountAnnotation: "4",
						PPCountAnnotation: "5",
					},
				},
			},
			want: (2*3*4*5 + 7) / 8, // calculated unit
		},
		{
			name: "pod whose counts give a unit of zero",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod",
					Annotations: map[string]string{
						TPCountAnnotation: "-1",
					},
				},
			},
			want: 1, // a unit is at least one node
		},
		{
			name: "pod whose counts give a negative unit",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod",
					Annotations: map[string]string{
						TPCountAnnotation: "-24",
					},
				},
			},
			want: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := getUnit(tt.pod); got != tt.want {
				t.Errorf("getUnit() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGetPCount(t *testing.T) {
	tests := []struct {
		name string
		obj  metav1.Object
		key  string
		want int
	}{
		{
			name: "object without annotations",
			obj: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod",
				},
			},
			key:  "test-key",
			want: 1, // default value
		},
		{
			name: "object with valid annotation",
			obj: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod",
					Annotations: map[string]string{
						"test-key": "5",
					},
				},
			},
			key:  "test-key",
			want: 5,
		},
		{
			name: "object with invalid annotation",
			obj: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod",
					Annotations: map[string]string{
						"test-key": "invalid",
					},
				},
			},
			key:  "test-key",
			want: 1, // default value for invalid number
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := getPCount(tt.obj, tt.key); got != tt.want {
				t.Errorf("getPCount() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestAtoi(t *testing.T) {
	tests := []struct {
		name string
		str  string
		want int
	}{
		{
			name: "valid number",
			str:  "123",
			want: 123,
		},
		{
			name: "empty string",
			str:  "",
			want: 0,
		},
		{
			name: "invalid number",
			str:  "abc",
			want: 0,
		},
		{
			name: "zero",
			str:  "0",
			want: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := atoi(tt.str); got != tt.want {
				t.Errorf("atoi() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGetAnnotation(t *testing.T) {
	tests := []struct {
		name string
		obj  metav1.Object
		key  string
		want string
	}{
		{
			name: "object without annotations",
			obj: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod",
				},
			},
			key:  "test-key",
			want: "",
		},
		{
			name: "object with matching annotation",
			obj: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod",
					Annotations: map[string]string{
						"test-key": "test-value",
					},
				},
			},
			key:  "test-key",
			want: "test-value",
		},
		{
			name: "object with non-matching annotation",
			obj: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod",
					Annotations: map[string]string{
						"other-key": "other-value",
					},
				},
			},
			key:  "test-key",
			want: "",
		},
		{
			name: "nil object",
			obj:  nil,
			key:  "test-key",
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := getAnnotation(tt.obj, tt.key); got != tt.want {
				t.Errorf("getAnnotation() = %v, want %v", got, tt.want)
			}
		})
	}
}

// Test constants
func TestConstants(t *testing.T) {
	if Name != "TopologyIPSort" {
		t.Errorf("Name constant = %v, want TopologyIPSort", Name)
	}

	if TPCountAnnotation != "scheduling.x-k8s.io.tp" {
		t.Errorf("TPCountAnnotation = %v, want scheduling.x-k8s.io.tp", TPCountAnnotation)
	}

	if EPCountAnnotation != "scheduling.x-k8s.io.ep" {
		t.Errorf("EPCountAnnotation = %v, want scheduling.x-k8s.io.ep", EPCountAnnotation)
	}

	if CPCountAnnotation != "scheduling.x-k8s.io.cp" {
		t.Errorf("CPCountAnnotation = %v, want scheduling.x-k8s.io.cp", CPCountAnnotation)
	}

	if PPCountAnnotation != "scheduling.x-k8s.io.pp" {
		t.Errorf("PPCountAnnotation = %v, want scheduling.x-k8s.io.pp", PPCountAnnotation)
	}

	if ReplicaTypeLabel != "training.kubeflow.org/replica-type" {
		t.Errorf("ReplicaTypeLabel = %v, want training.kubeflow.org/replica-type", ReplicaTypeLabel)
	}

	if ReplicaIndexLabel != "training.kubeflow.org/replica-index" {
		t.Errorf("ReplicaIndexLabel = %v, want training.kubeflow.org/replica-index", ReplicaIndexLabel)
	}

	if ReplicaMaster != "master" {
		t.Errorf("ReplicaMaster = %v, want master", ReplicaMaster)
	}
}

func TestMinimizeVariance(t *testing.T) {
	tests := []struct {
		name      string
		rackNodes []rackNode
		count     int
		want      []node
	}{
		{
			name:      "empty rackNodes",
			rackNodes: []rackNode{},
			count:     5,
			want:      []node{},
		},
		{
			name: "zero count",
			rackNodes: []rackNode{
				{
					rack: "rack1",
					nodes: []node{
						{name: "node1", ip: 1},
						{name: "node2", ip: 2},
					},
				},
			},
			count: 0,
			want:  []node{},
		},
		{
			name: "single rack allocation",
			rackNodes: []rackNode{
				{
					rack: "rack1",
					nodes: []node{
						{name: "node1", ip: 1},
						{name: "node2", ip: 2},
						{name: "node3", ip: 3},
					},
				},
			},
			count: 2,
			want: []node{
				{name: "node1", ip: 1},
				{name: "node2", ip: 2},
			},
		},
		{
			name: "two racks equal allocation",
			rackNodes: []rackNode{
				{
					rack: "rack1",
					nodes: []node{
						{name: "node1", ip: 1},
						{name: "node2", ip: 2},
					},
				},
				{
					rack: "rack2",
					nodes: []node{
						{name: "node3", ip: 3},
						{name: "node4", ip: 4},
					},
				},
			},
			count: 4,
			want: []node{
				{name: "node1", ip: 1},
				{name: "node2", ip: 2},
				{name: "node3", ip: 3},
				{name: "node4", ip: 4},
			},
		},
		{
			name: "three racks with variance minimization",
			rackNodes: []rackNode{
				{
					rack: "rack1",
					nodes: []node{
						{name: "node1", ip: 1},
						{name: "node2", ip: 2},
					},
				},
				{
					rack: "rack2",
					nodes: []node{
						{name: "node3", ip: 3},
						{name: "node4", ip: 4},
						{name: "node5", ip: 5},
					},
				},
				{
					rack: "rack3",
					nodes: []node{
						{name: "node6", ip: 6},
					},
				},
			},
			count: 6,
			want: []node{
				{name: "node1", ip: 1},
				{name: "node2", ip: 2},
				{name: "node3", ip: 3},
				{name: "node4", ip: 4},
				{name: "node5", ip: 5},
				{name: "node6", ip: 6},
			},
		},
		{
			name: "insufficient nodes - should return empty",
			rackNodes: []rackNode{
				{
					rack: "rack1",
					nodes: []node{
						{name: "node1", ip: 1},
					},
				},
				{
					rack: "rack2",
					nodes: []node{
						{name: "node2", ip: 2},
					},
				},
			},
			count: 5,
			want:  []node{}, // Return empty when cannot allocate requested count
		},
		{
			name: "large count with multiple racks",
			rackNodes: []rackNode{
				{
					rack: "rack1",
					nodes: []node{
						{name: "node1", ip: 1},
						{name: "node2", ip: 2},
						{name: "node3", ip: 3},
					},
				},
				{
					rack: "rack2",
					nodes: []node{
						{name: "node4", ip: 4},
						{name: "node5", ip: 5},
					},
				},
				{
					rack: "rack3",
					nodes: []node{
						{name: "node6", ip: 6},
						{name: "node7", ip: 7},
						{name: "node8", ip: 8},
						{name: "node9", ip: 9},
					},
				},
			},
			count: 7,
			want: []node{
				{name: "node1", ip: 1},
				{name: "node2", ip: 2},
				{name: "node3", ip: 3},
				{name: "node4", ip: 4},
				{name: "node5", ip: 5},
				{name: "node6", ip: 6},
				{name: "node7", ip: 7},
			},
		},
		{
			name: "exact allocation possible",
			rackNodes: []rackNode{
				{
					rack: "rack1",
					nodes: []node{
						{name: "node1", ip: 1},
						{name: "node2", ip: 2},
					},
				},
				{
					rack: "rack2",
					nodes: []node{
						{name: "node3", ip: 3},
					},
				},
			},
			count: 3,
			want: []node{
				{name: "node1", ip: 1},
				{name: "node2", ip: 2},
				{name: "node3", ip: 3},
			},
		},
		{
			name: "partial allocation not possible - should return empty",
			rackNodes: []rackNode{
				{
					rack: "rack1",
					nodes: []node{
						{name: "node1", ip: 1},
					},
				},
				{
					rack: "rack2",
					nodes: []node{
						{name: "node2", ip: 2},
					},
				},
			},
			count: 3,
			want:  []node{}, // Return empty when cannot allocate requested count
		},
		{
			name: "two racks with three nodes each, count 4",
			rackNodes: []rackNode{
				{
					rack: "rack1",
					nodes: []node{
						{name: "node1", ip: 1},
						{name: "node2", ip: 2},
						{name: "node3", ip: 3},
					},
				},
				{
					rack: "rack2",
					nodes: []node{
						{name: "node4", ip: 4},
						{name: "node5", ip: 5},
						{name: "node6", ip: 6},
					},
				},
			},
			count: 4,
			want: []node{
				{name: "node1", ip: 1},
				{name: "node2", ip: 2},
				{name: "node4", ip: 4},
				{name: "node5", ip: 5},
			},
		},
		{
			name: "three racks with two nodes each, count 4",
			rackNodes: []rackNode{
				{
					rack: "rack1",
					nodes: []node{
						{name: "node1", ip: 1},
						{name: "node2", ip: 2},
					},
				},
				{
					rack: "rack2",
					nodes: []node{
						{name: "node3", ip: 3},
						{name: "node4", ip: 4},
					},
				},
				{
					rack: "rack3",
					nodes: []node{
						{name: "node5", ip: 5},
						{name: "node6", ip: 6},
					},
				},
			},
			count: 4,
			want: []node{
				{name: "node1", ip: 1},
				{name: "node2", ip: 2},
				{name: "node3", ip: 3},
				{name: "node4", ip: 4},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := minimizeVariance(tt.rackNodes, tt.count)

			// Check if we got the expected number of nodes
			if len(got) != len(tt.want) {
				t.Errorf("minimizeVariance() returned %d nodes, want %d", len(got), len(tt.want))
			}

			// For cases where we expect specific nodes, verify them
			if len(tt.want) > 0 {
				for i, expectedNode := range tt.want {
					if i >= len(got) {
						t.Errorf("minimizeVariance() returned fewer nodes than expected")
						break
					}
					if got[i].name != expectedNode.name {
						t.Errorf("minimizeVariance() node[%d].name = %v, want %v", i, got[i].name, expectedNode.name)
					}
					if got[i].ip != expectedNode.ip {
						t.Errorf("minimizeVariance() node[%d].ip = %v, want %v", i, got[i].ip, expectedNode.ip)
					}
				}
			}
		})
	}
}

func TestFindMinVarianceAllocation(t *testing.T) {
	tests := []struct {
		name       string
		rackCounts []int
		totalCount int
		want       []int
	}{
		{
			name:       "empty rack counts",
			rackCounts: []int{},
			totalCount: 5,
			want:       []int{},
		},
		{
			name:       "zero total count",
			rackCounts: []int{3, 2, 4},
			totalCount: 0,
			want:       []int{0, 0, 0},
		},
		{
			name:       "single rack",
			rackCounts: []int{5},
			totalCount: 3,
			want:       []int{3},
		},
		{
			name:       "two racks equal allocation",
			rackCounts: []int{3, 3},
			totalCount: 4,
			want:       []int{2, 2},
		},
		{
			name:       "three racks with remainder",
			rackCounts: []int{4, 4, 4},
			totalCount: 7,
			want:       []int{4, 3, 0}, // New algorithm behavior
		},
		{
			name:       "limited capacity",
			rackCounts: []int{2, 1, 3},
			totalCount: 5,
			want:       []int{2, 1, 2},
		},
		{
			name:       "insufficient capacity",
			rackCounts: []int{1, 1},
			totalCount: 5,
			want:       []int{1, 1},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := findMinVarianceAllocation(tt.rackCounts, tt.totalCount)

			// Check if we got the expected number of allocations
			if len(got) != len(tt.want) {
				t.Errorf("findMinVarianceAllocation() returned %d allocations, want %d", len(got), len(tt.want))
				return
			}

			// Check if the sum matches the total count (or is limited by capacity)
			sum := 0
			for _, alloc := range got {
				sum += alloc
			}

			// For empty rack counts, we expect 0 sum
			if len(tt.rackCounts) == 0 {
				if sum != 0 {
					t.Errorf("findMinVarianceAllocation() sum = %d, want 0 for empty rack counts", sum)
				}
				return
			}

			// For insufficient capacity, we expect the sum to be limited by available capacity
			if tt.name == "insufficient capacity" {
				maxPossible := 0
				for _, count := range tt.rackCounts {
					maxPossible += count
				}
				if sum != maxPossible {
					t.Errorf("findMinVarianceAllocation() sum = %d, want %d for insufficient capacity", sum, maxPossible)
				}
				return
			}

			// For other cases, check if the sum matches the total count
			if sum != tt.totalCount {
				t.Errorf("findMinVarianceAllocation() sum = %d, want %d", sum, tt.totalCount)
			}

			// Check individual allocations for non-empty cases
			if len(tt.rackCounts) > 0 {
				for i, expectedAlloc := range tt.want {
					if i < len(got) && got[i] != expectedAlloc {
						t.Errorf("findMinVarianceAllocation()[%d] = %d, want %d", i, got[i], expectedAlloc)
					}
				}
			}
		})
	}
}

func TestCalculateVariance(t *testing.T) {
	tests := []struct {
		name       string
		allocation []int
		want       float64
	}{
		{
			name:       "empty allocation",
			allocation: []int{},
			want:       0.0,
		},
		{
			name:       "all zeros",
			allocation: []int{0, 0, 0},
			want:       0.0,
		},
		{
			name:       "single value",
			allocation: []int{5},
			want:       0.0,
		},
		{
			name:       "two equal values",
			allocation: []int{3, 3},
			want:       0.0,
		},
		{
			name:       "two different values",
			allocation: []int{2, 4},
			want:       1.0, // variance of [2, 4] = ((2-3)² + (4-3)²) / 2 = (1 + 1) / 2 = 1
		},
		{
			name:       "three values with zeros",
			allocation: []int{0, 3, 0, 3},
			want:       0.0, // variance of [3, 3] = 0
		},
		{
			name:       "multiple different values",
			allocation: []int{1, 3, 5},
			want:       2.666666666666666, // variance of [1, 3, 5] = ((1-3)² + (3-3)² + (5-3)²) / 3 = (4 + 0 + 4) / 3 = 8/3
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := calculateVariance(tt.allocation)
			// Use approximate comparison for floating point values
			if math.Abs(got-tt.want) > 1e-10 {
				t.Errorf("calculateVariance() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMin(t *testing.T) {
	tests := []struct {
		name string
		a    int
		b    int
		want int
	}{
		{"positive numbers", 5, 3, 3},
		{"negative numbers", -5, -3, -5},
		{"mixed numbers", 5, -3, -3},
		{"equal numbers", 5, 5, 5},
		{"zero", 0, 5, 0},
		{"zero", 5, 0, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := min(tt.a, tt.b)
			if got != tt.want {
				t.Errorf("min(%d, %d) = %d, want %d", tt.a, tt.b, got, tt.want)
			}
		})
	}
}

// TestFilter checks the nodes filter selects from racks of the same and of different sizes.
func TestFilter(t *testing.T) {
	rack := func(name string, firstIP, size int) rackNode {
		r := rackNode{rack: name}
		for i := 0; i < size; i++ {
			r.nodes = append(r.nodes, node{name: fmt.Sprintf("%s%d", name, i+1), ip: firstIP + i})
		}
		return r
	}
	tests := []struct {
		name      string
		rackNodes []rackNode
		unit      int
		count     int
		want      string
	}{
		{"a rack too small for an exact fit is passed over", []rackNode{rack("a", 1, 3), rack("b", 11, 1)}, 1, 3, "a1 a2 a3"},
		{"two racks of the same size hold the group", []rackNode{rack("a", 1, 2), rack("b", 11, 2)}, 1, 4, "a1 a2 b1 b2"},
		{"two racks share the group evenly", []rackNode{rack("a", 1, 5), rack("b", 11, 3)}, 1, 6, "a1 a2 a3 b1 b2 b3"},
		{"an exact fit does not use more racks than the group needs", []rackNode{rack("a", 1, 4), rack("b", 11, 3), rack("c", 21, 1)}, 1, 3, "a1 a2 a3"},
		{"an exact fit is passed over when the racks before it hold the group exactly", []rackNode{rack("a", 1, 4), rack("b", 11, 2), rack("c", 21, 2)}, 1, 6, "a1 a2 a3 a4 b1 b2"},
		{"whole units are taken from each rack", []rackNode{rack("a", 1, 5), rack("b", 11, 3)}, 2, 6, "a1 a2 a3 a4 b1 b2"},
		{"fewer nodes than pods gives every node", []rackNode{rack("a", 1, 2), rack("b", 11, 1)}, 1, 5, "a1 a2 b1"},
		{"no pods", []rackNode{rack("a", 1, 2)}, 1, 0, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for _, n := range filter(tt.rackNodes, tt.unit, tt.count) {
				got = append(got, n.name)
			}
			if strings.Join(got, " ") != tt.want {
				t.Errorf("filter() = %v, want %v", got, tt.want)
			}
		})
	}
}

// planHandle is a framework handle with a fixed node snapshot; Filter passes on the nodes marked feasible.
type planHandle struct {
	framework.Handle
	nodes    []*framework.NodeInfo
	feasible map[string]bool
	// factory holds the pods the plugin lists; filterRuns counts the calls of RunFilterPlugins.
	factory    informers.SharedInformerFactory
	filterRuns atomic.Int32
}

// SnapshotSharedLister returns a lister of the fixed nodes.
func (h *planHandle) SnapshotSharedLister() framework.SharedLister {
	return &planLister{nodes: h.nodes}
}

// SharedInformerFactory returns the factory whose pod indexer the test fills.
func (h *planHandle) SharedInformerFactory() informers.SharedInformerFactory {
	return h.factory
}

// RunFilterPlugins passes on the nodes marked feasible.
func (h *planHandle) RunFilterPlugins(_ context.Context, _ *framework.CycleState, _ *corev1.Pod, nodeInfo *framework.NodeInfo) *framework.Status {
	h.filterRuns.Add(1)
	if h.feasible[nodeInfo.Node().Name] {
		return nil
	}
	return framework.NewStatus(framework.Unschedulable, "not feasible")
}

// planLister lists the nodes of a planHandle.
type planLister struct {
	framework.SharedLister
	framework.NodeInfoLister
	nodes []*framework.NodeInfo
}

// NodeInfos returns the lister itself.
func (l *planLister) NodeInfos() framework.NodeInfoLister {
	return l
}

// List returns the fixed nodes.
func (l *planLister) List() ([]*framework.NodeInfo, error) {
	return l.nodes, nil
}

// Get returns the node with the given name.
func (l *planLister) Get(name string) (*framework.NodeInfo, error) {
	for _, n := range l.nodes {
		if n.Node().Name == name {
			return n, nil
		}
	}
	return nil, fmt.Errorf("node %s not found", name)
}

// TestRackNodeCache checks the plan of a pod group on nodes n1 to n8 with ascending IPs: a new plan, a plan
// rebuilt while part of the group is placed, preferred nodes, and the order of the racks.
func TestRackNodeCache(t *testing.T) {
	const namespace, group = "default", "job"
	racks := func(firstOfB int) map[string]string {
		m := map[string]string{}
		for i := 1; i <= 8; i++ {
			m[fmt.Sprintf("n%d", i)] = "a"
			if i >= firstOfB {
				m[fmt.Sprintf("n%d", i)] = "b"
			}
		}
		return m
	}
	groupPod := func(name, podNamespace, podGroup string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: podNamespace, UID: types.UID(podNamespace + "/" + name),
			Labels: map[string]string{v1alpha1.PodGroupLabel: podGroup},
		}}
	}
	hostnames := func(operator corev1.NodeSelectorOperator, weight int32, values []string) corev1.PreferredSchedulingTerm {
		return corev1.PreferredSchedulingTerm{
			Weight: weight,
			Preference: corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{{
				Key: corev1.LabelHostname, Operator: operator, Values: values,
			}}},
		}
	}
	tests := []struct {
		name string
		// racks maps a node to its rack; nodes without an entry carry no rack label.
		racks map[string]string
		// bound maps a pod of the group to the node it is bound to.
		bound map[string]string
		// assumed maps a pod of the group to the node it is assumed on: in the snapshot, with no node name yet.
		assumed map[string]string
		// stranger is a node that holds a pod of another group; foreign one that holds a pod of a group of the
		// same name in another namespace; deleted one that still holds a pod of the group that is no longer listed.
		stranger   string
		foreign    string
		deleted    string
		infeasible []string
		// reversed lists the nodes from n8 to n1.
		reversed bool
		// preferred and avoided are the hostnames of the pods' preferred In and NotIn terms; the In term weighs
		// 100 and the NotIn term avoidedWeight, 100 when not set.
		preferred     []string
		avoided       []string
		avoidedWeight int32
		// unit is the number of nodes the pods' annotations ask for as one unit, 1 when not set.
		unit int
		// antiAffinity gives the pods an affinity without node affinity.
		antiAffinity bool
		pods         int
		want         string
	}{
		{name: "a new group takes the lowest IPs", pods: 2, want: "n1=p0 n2=p1"},
		{name: "a rebuilt plan passes over the node the group fills", pods: 2,
			bound: map[string]string{"p0": "n1"}, infeasible: []string{"n1"}, want: "n1=p0 n2=p1"},
		{name: "a rebuilt plan passes over a node the group shares", pods: 2,
			bound: map[string]string{"p0": "n1"}, want: "n1=p0 n2=p1"},
		{name: "a pod that is only assumed holds its node", pods: 2,
			assumed: map[string]string{"p0": "n1"}, want: "n1=p0 n2=p1"},
		{name: "pods that share a node need that node once", pods: 3,
			racks: map[string]string{"n1": "a", "n2": "b", "n3": "a"},
			bound: map[string]string{"p0": "n1", "p1": "n1"}, infeasible: []string{"n4", "n5", "n6", "n7", "n8"},
			want: "n1=p0 n1=p1 n3=p2"},
		{name: "a deleted pod that is still in the snapshot does not hold its node", pods: 2,
			bound: map[string]string{"p0": "n1"}, deleted: "n2", want: "n1=p0 n2=p1"},
		{name: "a pod bound to a node that is not listed is left out", pods: 2,
			bound: map[string]string{"p0": "n9"}, want: "n1=p1"},
		{name: "a pod bound to a node that is not listed needs no node", pods: 4,
			racks: map[string]string{"n1": "a", "n2": "a", "n3": "b", "n4": "b", "n5": "b"},
			bound: map[string]string{"p0": "n9"}, infeasible: []string{"n6", "n7", "n8"},
			want: "n3=p1 n4=p2 n5=p3"},
		{name: "a rebuilt plan stays in the rack of the group", pods: 2, racks: racks(5),
			bound: map[string]string{"p0": "n5"}, infeasible: []string{"n5"}, want: "n5=p0 n6=p1"},
		{name: "a pod between its placed peers gets the node between them", pods: 3,
			bound: map[string]string{"p0": "n1", "p2": "n3"}, infeasible: []string{"n1", "n3"}, want: "n1=p0 n2=p1 n3=p2"},
		{name: "the plan holds one node per pod", pods: 3,
			bound: map[string]string{"p0": "n5"}, infeasible: []string{"n5"}, want: "n5=p0 n1=p1 n2=p2"},
		{name: "a group whose rack lost a node stays in the rack", pods: 3, racks: racks(5),
			bound: map[string]string{"p0": "n5"}, infeasible: []string{"n5", "n8"}, want: "n5=p0 n6=p1 n7=p2"},
		{name: "a group whose rack cannot hold it any more fills that rack and continues in another", pods: 3,
			racks: racks(5), bound: map[string]string{"p0": "n1"}, infeasible: []string{"n1", "n3", "n4"},
			want: "n1=p0 n2=p1 n5=p2"},
		{name: "nodes of the group's rack and of another rack are assigned in IP order", pods: 3, racks: racks(5),
			bound: map[string]string{"p0": "n5"}, infeasible: []string{"n5", "n7", "n8"}, want: "n5=p0 n1=p1 n6=p2"},
		{name: "a group that holds nodes in two racks fills both before it takes a third", pods: 5,
			racks: map[string]string{"n1": "a", "n2": "a", "n3": "b", "n4": "b", "n5": "c", "n6": "c", "n7": "c", "n8": "c"},
			bound: map[string]string{"p0": "n1", "p1": "n3"}, infeasible: []string{"n1", "n3"},
			want: "n1=p0 n3=p1 n2=p2 n4=p3 n5=p4"},
		{name: "a group that leaves its rack keeps its other pods in one rack", pods: 3,
			racks: map[string]string{"n1": "a", "n2": "a", "n3": "b", "n4": "b", "n5": "c", "n6": "c"},
			bound: map[string]string{"p0": "n1"}, infeasible: []string{"n1", "n2", "n7", "n8"},
			want: "n1=p0 n3=p1 n4=p2"},
		{name: "preferred nodes that can hold the group are used", pods: 2,
			preferred: []string{"n5", "n6"}, want: "n5=p0 n6=p1"},
		{name: "a rebuilt plan stays inside the preferred nodes", pods: 2, preferred: []string{"n5", "n6"},
			bound: map[string]string{"p0": "n5"}, infeasible: []string{"n5"}, want: "n5=p0 n6=p1"},
		{name: "preferred nodes hold a group whose pods share one of them", pods: 4, preferred: []string{"n5", "n6"},
			bound: map[string]string{"p0": "n5", "p1": "n5", "p2": "n5"}, want: "n5=p0 n5=p1 n5=p2 n6=p3"},
		{name: "one preferred node short, the group goes elsewhere", pods: 2,
			preferred: []string{"n5", "n6"}, infeasible: []string{"n5"}, want: "n1=p0 n2=p1"},
		{name: "a group that holds a node outside its preferred nodes is planned without them", pods: 2,
			preferred: []string{"n5", "n6"}, bound: map[string]string{"p0": "n1"}, infeasible: []string{"n1"},
			want: "n1=p0 n2=p1"},
		{name: "nodes that match both preferred terms come first", pods: 2,
			preferred: []string{"n5", "n6"}, avoided: []string{"n3"}, want: "n5=p0 n6=p1"},
		{name: "avoided nodes are left out when the others can hold the group", pods: 2,
			avoided: []string{"n1"}, want: "n2=p0 n3=p1"},
		{name: "without enough nodes of both terms, the avoided nodes are still left out", pods: 2,
			preferred: []string{"n5", "n6"}, avoided: []string{"n1"}, infeasible: []string{"n5"}, want: "n2=p0 n3=p1"},
		{name: "the second set holds the nodes of both terms too", pods: 3,
			preferred: []string{"n1", "n2"}, avoided: []string{"n8"}, want: "n1=p0 n2=p1 n3=p2"},
		{name: "the nodes of both terms come first when the node list starts with them", pods: 2,
			preferred: []string{"n7", "n8"}, avoided: []string{"n1"}, reversed: true, want: "n7=p0 n8=p1"},
		{name: "a third set is tried when the first two cannot hold the group", pods: 3,
			preferred: []string{"n7", "n8"}, avoided: []string{"n1", "n8"}, avoidedWeight: 50, want: "n2=p0 n3=p1 n4=p2"},
		{name: "among its preferred nodes, a group whose rack lost a node stays in the rack", pods: 3, racks: racks(5),
			avoided: []string{"n4"}, bound: map[string]string{"p0": "n5"}, infeasible: []string{"n5", "n8"},
			want: "n5=p0 n6=p1 n7=p2"},
		{name: "a pod of another group does not hold a node", pods: 2, stranger: "n1", want: "n1=p0 n2=p1"},
		{name: "a group of the same name in another namespace does not hold a node", pods: 2, foreign: "n1",
			want: "n1=p0 n2=p1"},
		{name: "fewer nodes than pods", pods: 2,
			infeasible: []string{"n2", "n3", "n4", "n5", "n6", "n7", "n8"}, want: "n1=p0"},
		{name: "a smaller rack does not come first", pods: 3, racks: racks(4),
			infeasible: []string{"n5", "n6", "n7", "n8"}, want: "n1=p0 n2=p1 n3=p2"},
		{name: "of two racks of the same size the one with the higher IPs comes first", pods: 2, racks: racks(5),
			want: "n5=p0 n6=p1"},
		{name: "the rack with the higher IPs comes first when the nodes are listed in reverse order", pods: 2,
			racks: racks(5), reversed: true, want: "n5=p0 n6=p1"},
		{name: "pods that come in units of two nodes take whole units from each rack", pods: 4, unit: 2,
			racks: racks(4), infeasible: []string{"n7", "n8"}, want: "n1=p0 n2=p1 n4=p2 n5=p3"},
		{name: "a group that fits in one rack is not spread over three", pods: 3,
			racks: map[string]string{"n1": "a", "n2": "a", "n3": "a", "n4": "a", "n5": "b", "n6": "c", "n7": "c", "n8": "c"},
			want:  "n1=p0 n2=p1 n3=p2"},
		{name: "a rack too small for an exact fit is passed over", pods: 3, racks: racks(2),
			infeasible: []string{"n5", "n6", "n7", "n8"}, want: "n2=p0 n3=p1 n4=p2"},
		{name: "a group that holds nodes in two racks takes its next node in the larger one", pods: 3, racks: racks(3),
			bound: map[string]string{"p0": "n1", "p1": "n3"}, infeasible: []string{"n1", "n3"},
			want: "n1=p0 n3=p1 n4=p2"},
		{name: "a rebuilt plan takes whole units of two nodes inside the racks of the group", pods: 5, unit: 2,
			racks: racks(4), bound: map[string]string{"p0": "n2", "p1": "n4"}, infeasible: []string{"n2", "n4"},
			want: "n2=p0 n4=p1 n1=p2 n5=p3 n6=p4"},
		{name: "a group that leaves its rack takes whole units of two nodes from the other racks", pods: 5, unit: 2,
			racks: map[string]string{"n1": "a", "n2": "a", "n3": "b", "n4": "b", "n5": "b", "n6": "c", "n7": "c", "n8": "c"},
			bound: map[string]string{"p0": "n2"}, infeasible: []string{"n2"},
			want: "n2=p0 n1=p1 n3=p2 n6=p3 n7=p4"},
		{name: "a preferred term of weight 1 counts", pods: 2,
			avoided: []string{"n1"}, avoidedWeight: 1, want: "n2=p0 n3=p1"},
		{name: "pods with an affinity but no node affinity have no preferred nodes", pods: 2, antiAffinity: true,
			want: "n1=p0 n2=p1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var pods []*corev1.Pod
			var scored *corev1.Pod
			onNode := map[string][]*corev1.Pod{}
			for i := 0; i < tt.pods; i++ {
				pod := groupPod(fmt.Sprintf("p%d", i), namespace, group)
				pod.Spec.NodeName = tt.bound[pod.Name]
				if tt.unit > 0 {
					pod.Annotations = map[string]string{TPCountAnnotation: fmt.Sprintf("%d", tt.unit*8)}
				}
				var terms []corev1.PreferredSchedulingTerm
				if len(tt.preferred) > 0 {
					terms = append(terms, hostnames(corev1.NodeSelectorOpIn, 100, tt.preferred))
				}
				if len(tt.avoided) > 0 {
					weight := int32(100)
					if tt.avoidedWeight > 0 {
						weight = tt.avoidedWeight
					}
					terms = append(terms, hostnames(corev1.NodeSelectorOpNotIn, weight, tt.avoided))
				}
				if len(terms) > 0 {
					pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
						PreferredDuringSchedulingIgnoredDuringExecution: terms,
					}}
				}
				if tt.antiAffinity {
					pod.Spec.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{}}
				}
				pods = append(pods, pod)
				if nodeName := tt.bound[pod.Name] + tt.assumed[pod.Name]; nodeName != "" {
					onNode[nodeName] = append(onNode[nodeName], pod)
				} else if scored == nil {
					scored = pod
				}
			}
			if tt.stranger != "" {
				onNode[tt.stranger] = append(onNode[tt.stranger], groupPod("stranger", namespace, "other"))
			}
			if tt.foreign != "" {
				onNode[tt.foreign] = append(onNode[tt.foreign], groupPod("p0", "elsewhere", group))
			}
			if tt.deleted != "" {
				onNode[tt.deleted] = append(onNode[tt.deleted], groupPod("deleted", namespace, group))
			}
			handle := &planHandle{feasible: map[string]bool{}}
			for i := 1; i <= 8; i++ {
				name := fmt.Sprintf("n%d", i)
				labels := map[string]string{corev1.LabelHostname: name}
				if rack := tt.racks[name]; rack != "" {
					labels[NodeRackLabel] = rack
				}
				nodeInfo := framework.NewNodeInfo(onNode[name]...)
				nodeInfo.SetNode(&corev1.Node{
					ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
					Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{{
						Type: corev1.NodeInternalIP, Address: fmt.Sprintf("10.0.0.%d", i),
					}}},
				})
				if tt.reversed {
					handle.nodes = append([]*framework.NodeInfo{nodeInfo}, handle.nodes...)
				} else {
					handle.nodes = append(handle.nodes, nodeInfo)
				}
				handle.feasible[name] = true
			}
			for _, name := range tt.infeasible {
				handle.feasible[name] = false
			}

			plugin := &TopologyIPSort{handle: handle, cache: &nodeCache{}}
			plan, err := plugin.rackNodeCache(context.Background(), nil, scored, snapshotGroup(handle.nodes, scored, pods), klog.Background())
			if err != nil {
				t.Fatalf("rackNodeCache() error = %v", err)
			}
			var got []string
			for _, n := range plan.nodes {
				got = append(got, n.name+"="+n.pod)
			}
			if strings.Join(got, " ") != tt.want {
				t.Errorf("rackNodeCache() plan = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestGroupNodes checks which pods of a node snapshot count as placed pods of a group.
func TestGroupNodes(t *testing.T) {
	pod := func(name, namespace, group string) *corev1.Pod {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: namespace, UID: types.UID(namespace + "/" + name),
		}}
		if group != "" {
			p.Labels = map[string]string{v1alpha1.PodGroupLabel: group}
		}
		return p
	}
	nodeInfo := func(name string, pods ...*corev1.Pod) *framework.NodeInfo {
		n := framework.NewNodeInfo(pods...)
		n.SetNode(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}})
		return n
	}
	nodes := []*framework.NodeInfo{
		nodeInfo("n1", pod("p0", "default", "job"), pod("x", "default", "other")),
		nodeInfo("n2", pod("p0", "elsewhere", "job"), pod("solo", "default", "")),
		nodeInfo("n3", pod("p1", "default", "job"), pod("p2", "default", "job")),
	}
	tests := []struct {
		name      string
		namespace string
		group     string
		want      string
	}{
		{"the pods of the group in its namespace", "default", "job", "default/p0=n1 default/p1=n3 default/p2=n3"},
		{"a group of the same name in another namespace", "elsewhere", "job", "elsewhere/p0=n2"},
		{"a group without placed pods", "default", "none", ""},
		{"pods without a group are not a group", "default", "", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for uid, n := range groupNodes(nodes, tt.namespace, tt.group) {
				got = append(got, string(uid)+"="+n.name)
			}
			sort.Strings(got)
			if strings.Join(got, " ") != tt.want {
				t.Errorf("groupNodes() = %v, want %v", got, tt.want)
			}
		})
	}
}

// scoreCluster returns a plugin on nodes n1 to n4 with ascending IPs whose pod lister holds the given pods. A
// pod with a node name is in the snapshot on that node.
func scoreCluster(t *testing.T, infeasible []string, pods ...*corev1.Pod) (*TopologyIPSort, *planHandle) {
	t.Helper()
	handle := &planHandle{
		feasible: map[string]bool{},
		factory:  informers.NewSharedInformerFactory(clientsetfake.NewSimpleClientset(), 0),
	}
	onNode := map[string][]*corev1.Pod{}
	for _, pod := range pods {
		if err := handle.factory.Core().V1().Pods().Informer().GetIndexer().Add(pod); err != nil {
			t.Fatalf("add pod %s: %v", pod.Name, err)
		}
		if pod.Spec.NodeName != "" {
			onNode[pod.Spec.NodeName] = append(onNode[pod.Spec.NodeName], pod)
		}
	}
	for i := 1; i <= 4; i++ {
		handle.addNode(i, onNode[fmt.Sprintf("n%d", i)]...)
	}
	for _, name := range infeasible {
		handle.feasible[name] = false
	}
	return &TopologyIPSort{handle: handle, cache: &nodeCache{}}, handle
}

func (h *planHandle) addNode(i int, pods ...*corev1.Pod) {
	name := fmt.Sprintf("n%d", i)
	nodeInfo := framework.NewNodeInfo(pods...)
	nodeInfo.SetNode(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{{
			Type: corev1.NodeInternalIP, Address: fmt.Sprintf("10.0.0.%d", i),
		}}},
	})
	h.nodes = append(h.nodes, nodeInfo)
	h.feasible[name] = true
}

// scorePod returns a pod of the given group, or of no group, bound to nodeName when that is set.
func scorePod(name, namespace, group, nodeName string) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, UID: types.UID(namespace + "/" + name)},
		Spec:       corev1.PodSpec{NodeName: nodeName},
	}
	if group != "" {
		pod.Labels = map[string]string{v1alpha1.PodGroupLabel: group}
	}
	return pod
}

// TestScore checks which node of n1 to n4 gets the maximum score for a pod of the group of p0 and p1, and when
// the cached plan is used or built again. Each case runs with PreScore before Score and with Score alone.
func TestScore(t *testing.T) {
	const namespace, group = "default", "job"
	cached := func(podGroup, podNamespace string, entries ...string) *nodeCache {
		c := &nodeCache{podGroup: podGroup, namespace: podNamespace}
		for _, entry := range entries {
			nodeName, podName, _ := strings.Cut(entry, "=")
			c.nodes = append(c.nodes, node{name: nodeName, pod: podName})
		}
		return c
	}
	tests := []struct {
		name string
		// bound maps a pod of the group to the node it is bound to.
		bound map[string]string
		// assumed is the snapshot placement of p0 before the informer sees a binding.
		assumed string
		// cached is the plan the plugin holds before the pod is scored; none when nil.
		cached     *nodeCache
		infeasible []string
		// scored is the pod that is scored: p0, p1, or solo, a pod of no group.
		scored string
		// want is the node with the maximum score, "" when no node gets it; wantPlan the plan held afterwards.
		want     string
		wantPlan string
	}{
		{name: "the first pod of a group gets its node of a new plan", scored: "p0",
			want: "n1", wantPlan: "n1=p0 n2=p1"},
		{name: "a cached target shared with another namespace is still usable", bound: map[string]string{"p0": "n1"},
			cached: cached(group, namespace, "n1=p0", "n4=p1"), scored: "p1",
			want: "n4", wantPlan: "n1=p0 n4=p1"},
		{name: "the first pod has the plan of its group built again",
			cached: cached(group, namespace, "n3=p0", "n4=p1"), scored: "p0",
			want: "n1", wantPlan: "n1=p0 n2=p1"},
		{name: "the plan of another group is not used", bound: map[string]string{"p0": "n1"},
			cached: cached("other", namespace, "n4=p1"), scored: "p1",
			want: "n2", wantPlan: "n1=p0 n2=p1"},
		{name: "the plan of a group of the same name in another namespace is not used",
			bound: map[string]string{"p0": "n1"}, cached: cached(group, "elsewhere", "n4=p1"), scored: "p1",
			want: "n2", wantPlan: "n1=p0 n2=p1"},
		{name: "a peer bound on the cached target leaves it feasible but held",
			bound: map[string]string{"p0": "n2"}, cached: cached(group, namespace, "n1=p0", "n2=p1"),
			scored: "p1", want: "n1", wantPlan: "n2=p0 n1=p1"},
		{name: "the assumed first pod holds a feasible target of the second",
			assumed: "n2", cached: cached(group, namespace, "n1=p0", "n2=p1"), infeasible: []string{"n1"},
			scored: "p1", want: "n3", wantPlan: "n2=p0 n3=p1"},
		{name: "a plan whose node for the pod is not feasible any more is built again",
			bound: map[string]string{"p0": "n1"}, cached: cached(group, namespace, "n1=p0", "n4=p1"),
			infeasible: []string{"n4"}, scored: "p1",
			want: "n2", wantPlan: "n1=p0 n2=p1"},
		{name: "a plan whose node for the pod is not in the snapshot any more is built again",
			bound: map[string]string{"p0": "n1"}, cached: cached(group, namespace, "n1=p0", "n9=p1"), scored: "p1",
			want: "n2", wantPlan: "n1=p0 n2=p1"},
		{name: "a plan without a node for the pod is built again", bound: map[string]string{"p0": "n1"},
			cached: cached(group, namespace, "n1=p0"), scored: "p1",
			want: "n2", wantPlan: "n1=p0 n2=p1"},
		{name: "a pod the plan has no node for gets the maximum score nowhere",
			bound: map[string]string{"p0": "n1"}, infeasible: []string{"n2", "n3", "n4"}, scored: "p1",
			want: "", wantPlan: "n1=p0"},
		{name: "a pod of no group gets the maximum score nowhere and ends the cached plan",
			cached: cached(group, namespace, "n1=p0", "n2=p1"), scored: "solo",
			want: "", wantPlan: ""},
	}

	for _, tt := range tests {
		for _, preScore := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, PreScore %v", tt.name, preScore), func(t *testing.T) {
				pods := []*corev1.Pod{
					scorePod("p0", namespace, group, tt.bound["p0"]),
					scorePod("p1", namespace, group, tt.bound["p1"]),
					scorePod("solo", namespace, "", ""),
					scorePod("peer", "elsewhere", group, "n4"),
				}
				plugin, handle := scoreCluster(t, tt.infeasible, pods...)
				if tt.assumed != "" {
					for i, n := range handle.nodes {
						if n.Node().Name == tt.assumed {
							assumed := framework.NewNodeInfo(pods[0])
							assumed.SetNode(n.Node())
							handle.nodes[i] = assumed
						}
					}
				}
				if tt.cached != nil {
					plugin.cache = tt.cached
				}
				var pod *corev1.Pod
				for _, p := range pods {
					if p.Name == tt.scored {
						pod = p
					}
				}
				ctx := context.Background()
				state := framework.NewCycleState()
				if preScore {
					if status := plugin.PreScore(ctx, state, pod, handle.nodes); !status.IsSuccess() {
						t.Fatalf("PreScore() status = %v", status)
					}
				}
				var got []string
				for _, n := range handle.nodes {
					score, status := plugin.Score(ctx, state, pod, n.Node().Name)
					if !status.IsSuccess() {
						t.Fatalf("Score() on %s status = %v", n.Node().Name, status)
					}
					switch score {
					case framework.MaxNodeScore:
						got = append(got, n.Node().Name)
					case framework.MinNodeScore:
					default:
						t.Errorf("Score() on %s = %d, want the maximum or the minimum score", n.Node().Name, score)
					}
				}
				if strings.Join(got, " ") != tt.want {
					t.Errorf("nodes with the maximum score = %v, want %q", got, tt.want)
				}
				var plan []string
				for _, n := range plugin.cache.nodes {
					plan = append(plan, n.name+"="+n.pod)
				}
				if strings.Join(plan, " ") != tt.wantPlan {
					t.Errorf("plan after Score() = %v, want %q", plan, tt.wantPlan)
				}
				if tt.scored == "solo" && plugin.cache.podGroup != "" {
					t.Errorf("plan after Score() belongs to group %q, want no group", plugin.cache.podGroup)
				}
			})
		}
	}
}

func checkSample(t *testing.T, plugin *TopologyIPSort, pod *corev1.Pod, want string, sample ...*framework.NodeInfo) {
	t.Helper()
	ctx, state := context.Background(), framework.NewCycleState()
	if status := plugin.PreScore(ctx, state, pod, sample); !status.IsSuccess() {
		t.Fatal(status)
	}
	for _, n := range sample {
		score, status := plugin.Score(ctx, state, pod, n.Node().Name)
		expected := int64(framework.MinNodeScore)
		if n.Node().Name == want {
			expected = framework.MaxNodeScore
		}
		if !status.IsSuccess() || score != expected {
			t.Errorf("Score(%s, %s) = %d, %v, want %d", pod.Name, n.Node().Name, score, status, expected)
		}
	}
}

// The scheduler may score only a sample of the feasible nodes. A fallback belongs to one cycle.
func TestScoreSample(t *testing.T) {
	for _, tt := range []struct {
		name   string
		bound  string
		sample []int
		want   string
	}{
		{"the sample omits the target", "", []int{4, 3}, "n3"},
		{"the sample contains the target", "", []int{4, 1}, "n1"},
		{"the sample includes a held node", "n1", []int{1, 4}, "n4"},
		{"the sample contains only a held node", "n1", []int{1}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p0 := scorePod("p0", "default", "job", tt.bound)
			p1 := scorePod("p1", "default", "job", "")
			pod := p0
			if tt.bound != "" {
				pod = p1
			}
			plugin, handle := scoreCluster(t, nil, p0, p1)
			var sample []*framework.NodeInfo
			for _, i := range tt.sample {
				sample = append(sample, handle.nodes[i-1])
			}
			checkSample(t, plugin, pod, tt.want, sample...)
			if plugin.cache.node("p0") != "n1" || plugin.cache.node("p1") != "n2" {
				t.Errorf("sample changed the group plan: %+v", plugin.cache.nodes)
			}
		})
	}
}

// Rack A has n1, n2 and n3. Rack B has n4 and n5. The full plan starts on n1 and n2.
func TestScoreSampleRacks(t *testing.T) {
	newCluster := func(t *testing.T, bound string) (*TopologyIPSort, *planHandle, *corev1.Pod, *corev1.Pod) {
		t.Helper()
		p0 := scorePod("p0", "default", "job", bound)
		p1 := scorePod("p1", "default", "job", "")
		plugin, h := scoreCluster(t, nil, p0, p1)
		h.addNode(5)
		for i, n := range h.nodes {
			rack := "A"
			if i >= 3 {
				rack = "B"
			}
			n.Node().Labels = map[string]string{NodeRackLabel: rack}
		}
		return plugin, h, p0, p1
	}

	t.Run("full peer node outside the sample", func(t *testing.T) {
		plugin, h, _, p1 := newCluster(t, "n1")
		h.feasible["n1"] = false
		checkSample(t, plugin, p1, "n3", h.nodes[2:]...)
		if got := plugin.cache.node("p1"); got != "n2" {
			t.Errorf("group plan changed to %s, want n2", got)
		}
		// Without a new placement, the next sample can still use the original plan.
		before := h.filterRuns.Load()
		checkSample(t, plugin, p1, "n2", h.nodes[1:]...)
		if got := h.filterRuns.Load() - before; got != 1 {
			t.Errorf("ran filters %d times for a valid plan, want one target check", got)
		}
	})
	for _, bound := range []bool{false, true} {
		t.Run(fmt.Sprintf("fallback applied to snapshot, bound %v", bound), func(t *testing.T) {
			plugin, h, p0, p1 := newCluster(t, "")
			checkSample(t, plugin, p0, "n4", h.nodes[3:]...)
			if plugin.cache.node("p0") != "n1" || plugin.cache.node("p1") != "n2" {
				t.Fatalf("premature plan change: %+v", plugin.cache.nodes)
			}
			// Both placements reach the snapshot. Only a binding has reached the informer.
			onB := p0.DeepCopy()
			onB.Spec.NodeName = "n4"
			if bound {
				if err := h.factory.Core().V1().Pods().Informer().GetIndexer().Update(onB); err != nil {
					t.Fatal(err)
				}
			}
			n4 := framework.NewNodeInfo(onB)
			n4.SetNode(h.nodes[3].Node())
			h.nodes[3] = n4
			h.feasible["n4"] = false
			checkSample(t, plugin, p1, "n5", h.nodes[1], h.nodes[4])
			if plugin.cache.node("p0") != "n4" || plugin.cache.node("p1") != "n5" {
				t.Errorf("stale plan: %+v", plugin.cache.nodes)
			}
		})
	}
}

// TestScoreOncePerCycle scores the nodes of a group's first pod in parallel, as the scheduler does, and checks
// that the plan is built once per scheduling cycle: building it runs the filters once per node.
func TestScoreOncePerCycle(t *testing.T) {
	for _, preScore := range []bool{true, false} {
		t.Run(fmt.Sprintf("PreScore %v", preScore), func(t *testing.T) {
			pod := scorePod("p0", "default", "job", "")
			plugin, handle := scoreCluster(t, nil, pod, scorePod("p1", "default", "job", ""))
			ctx := context.Background()
			for cycle := 1; cycle <= 2; cycle++ {
				state := framework.NewCycleState()
				want := int32(cycle * len(handle.nodes))
				if preScore {
					plugin.PreScore(ctx, state, pod, handle.nodes)
					if got := handle.filterRuns.Load(); got != want {
						t.Errorf("filter runs after PreScore of cycle %d = %d, want %d", cycle, got, want)
					}
				}
				var maximum atomic.Int32
				var wg sync.WaitGroup
				for worker := 0; worker < 4; worker++ {
					for _, n := range handle.nodes {
						wg.Add(1)
						go func() {
							defer wg.Done()
							if score, _ := plugin.Score(ctx, state, pod, n.Node().Name); score == framework.MaxNodeScore {
								maximum.Add(1)
							}
						}()
					}
				}
				wg.Wait()
				if got := handle.filterRuns.Load(); got != want {
					t.Errorf("filter runs after cycle %d = %d, want %d", cycle, got, want)
				}
				if got := maximum.Load(); got != 4 {
					t.Errorf("maximum scores in cycle %d = %d, want 4, one per scoring of the planned node", cycle, got)
				}
			}
		})
	}
}

// groupClient serves the PodGroups of a test to Less and Permit.
type groupClient struct {
	client.Client
	minMember map[types.NamespacedName]int32
	created   map[types.NamespacedName]metav1.Time
}

// Get returns the creation time or minimum member count of a test group.
func (c *groupClient) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	if created, ok := c.created[key]; ok {
		obj.SetCreationTimestamp(created)
		return nil
	}
	minMember, ok := c.minMember[key]
	if !ok {
		return apierrors.NewNotFound(schema.GroupResource{Group: v1alpha1.SchemeGroupVersion.Group, Resource: "podgroups"}, key.Name)
	}
	obj.(*v1alpha1.PodGroup).Spec.MinMember = minMember
	return nil
}

func TestQueueSortNamespacedGroups(t *testing.T) {
	groups := &groupClient{created: map[types.NamespacedName]metav1.Time{}}
	plugin := &TopologyIPSort{client: groups}
	queued := func(namespace, group, name string, created int64) *framework.QueuedPodInfo {
		groups.created[types.NamespacedName{Namespace: namespace, Name: group}] = metav1.NewTime(time.Unix(created, 0))
		return &framework.QueuedPodInfo{PodInfo: &framework.PodInfo{Pod: scorePod(name, namespace, group, "")}}
	}
	// The first and last groups have the same label and pod names in reverse order.
	queue := []*framework.QueuedPodInfo{
		queued("ns1", "job", "z", 1),
		queued("ns2", "other", "m", 2),
		queued("ns3", "job", "a", 3),
	}
	check := func(order ...int) {
		t.Helper()
		for i, a := range order {
			for j, b := range order {
				if got := plugin.Less(queue[a], queue[b]); got != (i < j) {
					t.Errorf("order %v: Less(%d, %d) = %v, want %v", order, a, b, got, i < j)
				}
			}
		}
	}
	check(0, 1, 2)
	// Known groups stay in creation order. Missing groups follow in namespace/name order.
	delete(groups.created, types.NamespacedName{Namespace: "ns1", Name: "job"})
	check(1, 2, 0)
	delete(groups.created, types.NamespacedName{Namespace: "ns3", Name: "job"})
	check(1, 0, 2)
	delete(groups.created, types.NamespacedName{Namespace: "ns2", Name: "other"})
	check(0, 1, 2)

	// With equal creation times, compare group names even when the pod names sort differently.
	queue = []*framework.QueuedPodInfo{
		queued("ns", "alpha", "z", 4),
		queued("ns", "beta", "m", 4),
		queued("ns", "alpha", "a", 4),
	}
	check(2, 0, 1)
	delete(groups.created, types.NamespacedName{Namespace: "ns", Name: "alpha"})
	delete(groups.created, types.NamespacedName{Namespace: "ns", Name: "beta"})
	check(2, 0, 1)
}

// TestPermit checks which nodes Permit counts for a group of three pods with MinMember 3 whose first pod is
// assumed on n4, the only node with room.
func TestPermit(t *testing.T) {
	const namespace, group = "default", "job"
	tests := []struct {
		name string
		// peers is the namespace of the pods of a group named job that are bound to n1 and n2.
		peers string
		want  framework.Code
	}{
		{"the nodes of the group's bound pods count", namespace, framework.Success},
		{"the nodes of a group of the same name in another namespace do not count", "elsewhere", framework.Unschedulable},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := scorePod("p0", namespace, group, "")
			pods := []*corev1.Pod{pod}
			for i, nodeName := range []string{"n1", "n2"} {
				pods = append(pods, scorePod(fmt.Sprintf("p%d", i+1), tt.peers, group, nodeName))
				if tt.peers != namespace {
					pods = append(pods, scorePod(fmt.Sprintf("p%d", i+1), namespace, group, ""))
				}
			}
			plugin, _ := scoreCluster(t, []string{"n1", "n2", "n3"}, pods...)
			plugin.client = &groupClient{minMember: map[types.NamespacedName]int32{{Namespace: namespace, Name: group}: 3}}
			status, _ := plugin.Permit(context.Background(), framework.NewCycleState(), pod, "n4")
			if status.Code() != tt.want {
				t.Errorf("Permit() = %v %q, want %v", status.Code(), status.Message(), tt.want)
			}
		})
	}
}
