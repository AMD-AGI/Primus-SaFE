package topologyipsort

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"net"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"

	v1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientscheme "k8s.io/client-go/kubernetes/scheme"
	corev1helpers "k8s.io/component-helpers/scheduling/corev1"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"
	"k8s.io/klog/v2"
	"k8s.io/kubernetes/pkg/scheduler/framework"
	"k8s.io/utils/pointer"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/scheduler-plugins/apis/scheduling"
	"sigs.k8s.io/scheduler-plugins/apis/scheduling/v1alpha1"
	"sigs.k8s.io/scheduler-plugins/pkg/util"
)

const NodeRackLabel = "topology.amd.com/rack"

type rackNode struct {
	rack  string
	nodes []node
}

type node struct {
	name string
	ip   int
	pod  string
}

type nodeCache struct {
	podGroup  string
	namespace string
	nodes     []node
}

// node returns the name of the node the plan gives the pod, or "" when it gives none.
func (c *nodeCache) node(pod string) string {
	for _, n := range c.nodes {
		if n.pod == pod {
			return n.name
		}
	}
	return ""
}

// plannedNode is the node the plan gives the pod of one scheduling cycle, as kept in the cycle state.
type plannedNode string

// Clone returns the value itself: it is never changed.
func (n plannedNode) Clone() framework.StateData {
	return n
}

type TopologyIPSort struct {
	handle framework.Handle
	client client.Client
	logger klog.Logger
	// mu guards cache: the nodes of one pod are scored in parallel.
	mu    sync.Mutex
	cache *nodeCache
}

const (
	Name              = "TopologyIPSort"
	TPCountAnnotation = scheduling.GroupName + ".tp"
	EPCountAnnotation = scheduling.GroupName + ".ep"
	CPCountAnnotation = scheduling.GroupName + ".cp"
	PPCountAnnotation = scheduling.GroupName + ".pp"

	ReplicaTypeLabel  = "training.kubeflow.org/replica-type"
	ReplicaIndexLabel = "training.kubeflow.org/replica-index"
	ReplicaMaster     = "master"

	// planStateKey is the cycle state key of the plannedNode of the cycle's pod.
	planStateKey framework.StateKey = "PreScore" + Name
)

var _ framework.PreScorePlugin = &TopologyIPSort{}
var _ framework.ScorePlugin = &TopologyIPSort{}
var _ framework.QueueSortPlugin = &TopologyIPSort{}
var _ framework.PermitPlugin = &TopologyIPSort{}
var _ framework.PostFilterPlugin = &TopologyIPSort{}

// New initializes a new plugin and returns it.
func New(ctx context.Context, obj runtime.Object, handle framework.Handle) (framework.Plugin, error) {
	lh := klog.FromContext(ctx).WithValues("plugin", Name)
	lh.V(5).Info("creating new topologt ip sort plugin")
	scheme := runtime.NewScheme()
	_ = clientscheme.AddToScheme(scheme)
	_ = v1.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)
	c, _, err := util.NewClientWithCachedReader(ctx, handle.KubeConfig(), scheme)
	if err != nil {
		return nil, err
	}
	t := &TopologyIPSort{
		handle: handle,
		client: c,
		logger: lh,
		cache:  &nodeCache{},
	}
	return t, nil
}

func (t *TopologyIPSort) Name() string {
	return Name
}

// groupSnapshot describes actual placements for this cycle, including assumed pods.
// Match by UID before using pod names so a deleted pod cannot hold its replacement's node.
type groupSnapshot struct {
	pods   []*corev1.Pod
	nodes  []*framework.NodeInfo
	placed map[string]node
	held   map[string]struct{}
}

func snapshotGroup(nodes []*framework.NodeInfo, pod *corev1.Pod, pods []*corev1.Pod) groupSnapshot {
	byUID := groupNodes(nodes, pod.Namespace, util.GetPodGroupLabel(pod))
	g := groupSnapshot{
		pods:   pods,
		nodes:  nodes,
		placed: map[string]node{},
		held:   map[string]struct{}{},
	}
	for _, p := range pods {
		if n, ok := byUID[p.UID]; ok {
			g.placed[p.Name] = n
			g.held[n.name] = struct{}{}
		}
	}
	return g
}

// matches checks every placed peer against the plan. A sampled fallback can
// move a peer to another rack without taking the current pod's target.
func (c *nodeCache) matches(placed map[string]node) bool {
	remaining := len(placed)
	for _, n := range c.nodes {
		if remaining == 0 {
			return true
		}
		if actual, ok := placed[n.pod]; ok {
			if actual.name != n.name {
				return false
			}
			remaining--
		}
	}
	return remaining == 0
}

// rackNodeCache keeps the placed pods on their nodes and plans the remaining pods.
func (t *TopologyIPSort) rackNodeCache(ctx context.Context, state *framework.CycleState, pod *corev1.Pod, group groupSnapshot, lh klog.Logger) (*nodeCache, error) {
	preferred, err := preferredTerms(pod)
	if err != nil {
		return nil, err
	}
	// Include held nodes even when a peer has used up their capacity.
	candidates := []*framework.NodeInfo{}
	for _, n := range group.nodes {
		if _, ok := group.held[n.Node().Name]; ok || t.handle.RunFilterPlugins(ctx, state, pod, n).IsSuccess() {
			candidates = append(candidates, n)
		}
	}
	// The group needs the nodes it holds and one node for each pod that has none.
	count := len(group.held)
	for _, p := range group.pods {
		if _, ok := group.placed[p.Name]; !ok && p.Spec.NodeName == "" {
			count++
		}
	}
	free := planNodes(lh, candidates, group.held, preferred, getUnit(pod), count)
	// A placed pod keeps its node; the selected nodes go to the pods that have no node yet, in order.
	plan := []node{}
	for _, p := range group.pods {
		if n, ok := group.placed[p.Name]; ok {
			n.pod = p.Name
			plan = append(plan, n)
			continue
		}
		if p.Spec.NodeName != "" || len(free) == 0 {
			continue
		}
		free[0].pod = p.Name
		plan = append(plan, free[0])
		free = free[1:]
	}

	return &nodeCache{
		podGroup:  util.GetPodGroupLabel(pod),
		namespace: pod.Namespace,
		nodes:     plan,
	}, nil
}

// groupNodes returns, by pod UID, the node each placed pod of the group is on.
func groupNodes(nodes []*framework.NodeInfo, namespace, podGroup string) map[types.UID]node {
	placed := map[types.UID]node{}
	if podGroup == "" {
		return placed
	}
	for _, n := range nodes {
		for _, p := range n.Pods {
			if gp := p.Pod; gp.Namespace == namespace && util.GetPodGroupLabel(gp) == podGroup {
				placed[gp.UID] = node{name: n.Node().Name, ip: getIPIndex(n)}
			}
		}
	}
	return placed
}

// planNodes selects count nodes among the candidates and returns those the group does not hold yet.
// It selects inside the nodes with the highest preferred score that include every node the group holds and can
// hold the group, and among all candidates when no such set exists.
func planNodes(lh klog.Logger, candidates []*framework.NodeInfo, held map[string]struct{}, preferred *nodeaffinity.PreferredSchedulingTerms, unit, count int) []node {
	filters := []node{}
	if preferred != nil {
		scores := make([]int64, len(candidates))
		levels := []int64{}
		for i, n := range candidates {
			scores[i] = preferred.Score(n.Node())
			if scores[i] > 0 && !slices.Contains(levels, scores[i]) {
				levels = append(levels, scores[i])
			}
		}
		slices.Sort(levels)
		for l := len(levels) - 1; l >= 0 && len(filters) < count; l-- {
			inside := []*framework.NodeInfo{}
			heldInside := 0
			for i, n := range candidates {
				if scores[i] < levels[l] {
					continue
				}
				inside = append(inside, n)
				if _, ok := held[n.Node().Name]; ok {
					heldInside++
				}
			}
			if heldInside == len(held) && len(inside) >= count {
				filters = selectNodes(lh, inside, held, unit, count)
			}
		}
	}
	if len(filters) < count {
		filters = selectNodes(lh, candidates, held, unit, count)
	}
	free := []node{}
	for _, n := range filters {
		if _, ok := held[n.name]; !ok {
			free = append(free, n)
		}
	}
	return free
}

// selectNodes selects count nodes among the candidates. A selection that leaves out a node the group holds is
// made again inside the racks of the held nodes; when those cannot hold the group, all their candidates are
// taken and the rest is selected in the other racks.
func selectNodes(lh klog.Logger, candidates []*framework.NodeInfo, held map[string]struct{}, unit, count int) []node {
	rackNodes := buildRackNodes(candidates)
	if lh.V(4).Enabled() {
		lh.V(4).Info("RackNodeCache", "rackNodes", fmt.Sprintf("%+v", rackNodes))
	}
	filters := filter(rackNodes, unit, count)
	selected := 0
	for _, n := range filters {
		if _, ok := held[n.name]; ok {
			selected++
		}
	}
	if selected == len(held) {
		return filters
	}
	racks := map[string]struct{}{}
	for _, n := range candidates {
		if _, ok := held[n.Node().Name]; ok {
			racks[n.Node().Labels[NodeRackLabel]] = struct{}{}
		}
	}
	inside := []*framework.NodeInfo{}
	outside := []*framework.NodeInfo{}
	for _, n := range candidates {
		if _, ok := racks[n.Node().Labels[NodeRackLabel]]; ok {
			inside = append(inside, n)
		} else {
			outside = append(outside, n)
		}
	}
	if len(inside) >= count {
		return filter(buildRackNodes(inside), unit, count)
	}
	filters = filter(buildRackNodes(outside), unit, count-len(inside))
	for _, n := range inside {
		filters = append(filters, node{name: n.Node().Name, ip: getIPIndex(n)})
	}
	sort.Slice(filters, func(i, j int) bool {
		return filters[i].ip < filters[j].ip
	})
	return filters
}

// preferredTerms returns the pod's preferred node affinity terms, or nil when it has none.
func preferredTerms(pod *corev1.Pod) (*nodeaffinity.PreferredSchedulingTerms, error) {
	affinity := pod.Spec.Affinity
	if affinity == nil || affinity.NodeAffinity == nil ||
		len(affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution) == 0 {
		return nil, nil
	}
	return nodeaffinity.NewPreferredSchedulingTerms(affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution)
}

// buildRackNodes groups nodes by rack, sorts the nodes of each rack by IP and the racks by size, largest first.
func buildRackNodes(nodes []*framework.NodeInfo) []rackNode {
	rackNodes := []rackNode{}
	insertRack := func(rack string, n node) {
		insert := false
		for i := range rackNodes {
			if rackNodes[i].rack == rack {
				insert = true
				rackNodes[i].nodes = append(rackNodes[i].nodes, n)
			}
		}
		if !insert {
			rackNodes = append(rackNodes, rackNode{
				rack:  rack,
				nodes: []node{n},
			})
		}
	}
	for _, n := range nodes {
		insertRack(n.Node().Labels[NodeRackLabel], node{
			name: n.Node().Name,
			ip:   getIPIndex(n),
		})
	}
	for i := range rackNodes {
		sort.Slice(rackNodes[i].nodes, func(j, k int) bool {
			return rackNodes[i].nodes[j].ip < rackNodes[i].nodes[k].ip
		})
	}
	sort.Slice(rackNodes, func(i, j int) bool {
		if len(rackNodes[i].nodes) != len(rackNodes[j].nodes) {
			return len(rackNodes[i].nodes) > len(rackNodes[j].nodes)
		}
		return rackNodes[i].nodes[0].ip > rackNodes[j].nodes[0].ip
	})
	return rackNodes
}

// PreScore looks up the node the plan gives the pod, once, before the nodes of the pod are scored.
func (t *TopologyIPSort) PreScore(ctx context.Context, state *framework.CycleState, pod *corev1.Pod, nodes []*framework.NodeInfo) *framework.Status {
	if _, err := t.planned(ctx, state, pod, nodes); err != nil {
		return framework.NewStatus(framework.Error, err.Error())
	}
	return nil
}

// Score gives the maximum score to the target selected for this cycle.
func (t *TopologyIPSort) Score(ctx context.Context, state *framework.CycleState, pod *corev1.Pod, nodeName string) (int64, *framework.Status) {
	planned, err := t.planned(ctx, state, pod, nil)
	if err != nil {
		return framework.MinNodeScore, framework.NewStatus(framework.Error, err.Error())
	}
	if planned != "" && planned == nodeName {
		return framework.MaxNodeScore, framework.NewStatus(framework.Success, "success")
	}
	return framework.MinNodeScore, framework.NewStatus(framework.Success, "success")
}

// planned caches one target per cycle. Only PreScore knows which feasible nodes the scheduler sampled.
// A profile running Score alone uses the full group plan.
func (t *TopologyIPSort) planned(ctx context.Context, state *framework.CycleState, pod *corev1.Pod, scored []*framework.NodeInfo) (string, error) {
	if n, err := state.Read(planStateKey); err == nil {
		return string(n.(plannedNode)), nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if n, err := state.Read(planStateKey); err == nil {
		return string(n.(plannedNode)), nil
	}
	lh := klog.FromContext(klog.NewContext(ctx, t.logger)).WithValues("ExtensionPoint", "Score")
	pg := util.GetPodGroupLabel(pod)
	if pg == "" {
		t.cache = &nodeCache{}
		state.Write(planStateKey, plannedNode(""))
		return "", nil
	}
	pods, err := t.handle.SharedInformerFactory().Core().V1().Pods().Lister().Pods(pod.Namespace).List(labels.SelectorFromSet(map[string]string{
		v1alpha1.PodGroupLabel: pg,
	}))
	if err != nil {
		return "", err
	}
	sort.Slice(pods, func(i, j int) bool {
		if l := less(pods[i], pods[j]); l != nil {
			return *l
		}
		return false
	})
	lh.V(4).Info("TopologyIPSort Score", "PodName", pod.Name)
	nodes, err := t.handle.SnapshotSharedLister().NodeInfos().List()
	if err != nil {
		return "", err
	}
	group := snapshotGroup(nodes, pod, pods)
	rebuild := t.cache.namespace != pod.Namespace || t.cache.podGroup != pg || (len(pods) > 0 && pods[0].Name == pod.Name)
	if !rebuild {
		target := t.cache.node(pod.Name)
		_, held := group.held[target]
		rebuild = held || !t.cache.matches(group.placed) || !t.feasible(ctx, state, pod, target)
	}
	if rebuild {
		c, err := t.rackNodeCache(ctx, state, pod, group, lh)
		if err != nil {
			return "", err
		}
		if lh.V(4).Enabled() {
			lh.V(4).Info("RackNodeCache", "rackNodesCache", fmt.Sprintf("%+v score pod name %s", c, pod.Name))
		}
		t.cache = c
	}
	target, err := cycleTarget(lh, pod, t.cache.node(pod.Name), scored, group)
	if err != nil {
		return "", err
	}
	state.Write(planStateKey, plannedNode(target))
	return target, nil
}

// cycleTarget keeps the full group plan intact when the scheduler samples only some feasible nodes.
// If the sample omits the target, use the same placement rules for one more node beyond those held.
func cycleTarget(lh klog.Logger, pod *corev1.Pod, target string, scored []*framework.NodeInfo, group groupSnapshot) (string, error) {
	if target == "" || scored == nil {
		return target, nil
	}
	for _, n := range scored {
		if n.Node().Name == target {
			return target, nil
		}
	}
	preferred, err := preferredTerms(pod)
	if err != nil {
		return "", err
	}
	// Held nodes contribute rack context even if they failed the filters. Only the
	// free nodes of the scoring sample can become this cycle's target.
	candidates := make([]*framework.NodeInfo, 0, len(scored)+len(group.held))
	for _, n := range scored {
		if _, held := group.held[n.Node().Name]; !held {
			candidates = append(candidates, n)
		}
	}
	if len(group.held) > 0 {
		for _, n := range group.nodes {
			if _, held := group.held[n.Node().Name]; held {
				candidates = append(candidates, n)
			}
		}
	}
	free := planNodes(lh, candidates, group.held, preferred, getUnit(pod), len(group.held)+1)
	if len(free) == 0 {
		return "", nil
	}
	return free[0].name, nil
}

// feasible checks the current pod's filters on its cached target.
func (t *TopologyIPSort) feasible(ctx context.Context, state *framework.CycleState, pod *corev1.Pod, name string) bool {
	if name == "" {
		return false
	}
	n, err := t.handle.SnapshotSharedLister().NodeInfos().Get(name)
	if err != nil {
		return false
	}
	return t.handle.RunFilterPlugins(ctx, state, pod, n).IsSuccess()
}

func filter(rackNodes []rackNode, unit int, count int) []node {
	filters := []node{}
	// An exact fit over the first racks is taken only while the racks before them cannot hold the group.
	capacity := 0
	for i := range rackNodes {
		if capacity >= count {
			break
		}
		length := len(rackNodes[i].nodes) / unit * unit
		capacity += length
		if count == length*(i+1) {
			for j := len(rackNodes) - 1; j >= 0; j-- {
				c := len(rackNodes[j].nodes) / unit * unit
				if c >= length {
					filters = append(filters, rackNodes[j].nodes[:length]...)
				}
				if len(filters) == count {
					break
				}
			}
			break
		}
	}
	if len(filters) < count {
		filters = []node{}
		for i := range rackNodes {
			length := len(rackNodes[i].nodes) / unit * unit
			if count-len(filters) >= length {
				filters = append(filters, rackNodes[i].nodes[:length]...)
			} else {
				filters = append(filters, rackNodes[i].nodes[:count-len(filters)]...)
				break
			}
		}
	}
	if len(filters) < count {
		filters = minimizeVariance(rackNodes, count)
	}
	if len(filters) < count {
		for i := range rackNodes {
			filters = append(filters, rackNodes[i].nodes...)
		}
	}
	sort.Slice(filters, func(i, j int) bool {
		return filters[i].ip < filters[j].ip
	})
	return filters
}

func (t *TopologyIPSort) ScoreExtensions() framework.ScoreExtensions {
	return t
}

func (t *TopologyIPSort) NormalizeScore(ctx context.Context, state *framework.CycleState, pod *corev1.Pod, scores framework.NodeScoreList) *framework.Status {
	return nil
}

func (t *TopologyIPSort) Less(podInfo1, podInfo2 *framework.QueuedPodInfo) bool {
	pod1, pod2 := podInfo1.Pod, podInfo2.Pod
	if l := less(pod1, pod2); l != nil {
		return *l
	}
	name1, created1, found1 := t.groupOrder(pod1)
	name2, created2, found2 := t.groupOrder(pod2)
	if found1 != found2 {
		return found1
	}
	if !created1.Equal(created2) {
		return created1.Before(created2)
	}
	return name1 < name2
}

// Order groups with no cached creation time after known groups. Use one key
// per group so its members stay together even when timestamps tie.
func (t *TopologyIPSort) groupOrder(pod *corev1.Pod) (string, time.Time, bool) {
	name := util.GetPodGroupLabel(pod)
	if name == "" {
		return "", time.Time{}, false
	}
	key := types.NamespacedName{Namespace: pod.Namespace, Name: name}
	group := new(v1alpha1.PodGroup)
	if err := t.client.Get(context.TODO(), key, group); err != nil {
		return key.String(), time.Time{}, false
	}
	return key.String(), group.CreationTimestamp.Time, true
}

func (t *TopologyIPSort) Permit(ctx context.Context, state *framework.CycleState, pod *corev1.Pod, nodeName string) (*framework.Status, time.Duration) {
	lh := klog.FromContext(klog.NewContext(ctx, t.logger)).WithValues("ExtensionPoint", "Permit")
	pg := util.GetPodGroupLabel(pod)
	if pg == "" {
		return framework.NewStatus(framework.Success, "SUCCESSED"), 0
	}

	pods, err := t.handle.SharedInformerFactory().Core().V1().Pods().Lister().Pods(pod.Namespace).List(labels.SelectorFromSet(map[string]string{
		v1alpha1.PodGroupLabel: pg,
	}))
	if err != nil {
		return framework.NewStatus(framework.Unschedulable, "SCHEDULE FAILED at plugin TopologyIPSort"), 0
	}
	for _, p := range pods {
		if !p.DeletionTimestamp.IsZero() {
			return framework.NewStatus(framework.Unschedulable, "SCHEDULE FAILED at plugin TopologyIPSort"), 0
		}
	}
	nodes, err := t.handle.SnapshotSharedLister().NodeInfos().List()
	if err != nil {
		return framework.NewStatus(framework.Unschedulable, "SCHEDULE FAILED at plugin TopologyIPSort"), 0
	}

	scheduled := func(pre *corev1.Pod) bool {
		if pre.Spec.NodeName != "" {
			return true
		}
		for _, n := range nodes {
			for _, p := range n.Pods {
				if p.Pod.UID == pre.UID {
					return true
				}
			}
		}
		return false
	}
	sort.Slice(pods, func(i, j int) bool {
		if l := less(pods[i], pods[j]); l != nil {
			return *l
		}
		return false
	})
	for i := 1; i < len(pods); i++ {
		prePod := pods[i-1]
		if pods[i].Name == pod.Name && !scheduled(prePod) {
			lh.V(4).Info("PreviousPodUnscheduled", "Previous", prePod.Name, "Present", pod.Name)
			return framework.NewStatus(framework.Pending, "SCHEDULE FAILED at plugin TopologyIPSort, Previous pod Unscheduled"), 0
		}
	}
	allocate := map[string]struct{}{
		nodeName: {},
	}
	for _, p := range pods {
		if p.Name == pod.Name {
			continue
		}
		for _, n := range nodes {
			for _, pp := range n.Pods {
				if gp := pp.Pod; gp.Namespace == pod.Namespace && util.GetPodGroupLabel(gp) == pg {
					allocate[n.GetName()] = struct{}{}
				}
			}
			_, ok := allocate[n.GetName()]
			if ok {
				continue
			}
			s := t.handle.RunFilterPlugins(ctx, state, p, n)
			if s.IsSuccess() {
				allocate[n.GetName()] = struct{}{}
				break
			}
		}
	}
	podGroup := new(v1alpha1.PodGroup)
	err = t.client.Get(ctx, types.NamespacedName{Name: pg, Namespace: pod.Namespace}, podGroup)
	if err != nil {
		return framework.NewStatus(framework.Error, fmt.Sprintf("TopologyIPSort Coscheduler Failed %s", err.Error())), 0
	}
	if int(podGroup.Spec.MinMember) > len(allocate) {
		schedulNodes := []string{}
		for node := range allocate {
			schedulNodes = append(schedulNodes, node)
		}
		sort.Slice(schedulNodes, func(i, j int) bool {
			return schedulNodes[i] < schedulNodes[j]
		})
		return framework.NewStatus(framework.Unschedulable, fmt.Sprintf("TopologyIPSort Coscheduler Failed %+v", schedulNodes)), 0
	}

	lh.Info("TopologyIPSort Scheduled", "Pod", pod.Name, "NodeName", nodeName)
	return framework.NewStatus(framework.Success, "SUCCESSED"), 0
}

func (t *TopologyIPSort) PostFilter(ctx context.Context, state *framework.CycleState, pod *corev1.Pod,
	filteredNodeStatusReader framework.NodeToStatusReader) (*framework.PostFilterResult, *framework.Status) {
	lh := klog.FromContext(klog.NewContext(ctx, t.logger)).WithValues("ExtensionPoint", "PostFilter")
	pg := util.GetPodGroupLabel(pod)
	if pg == "" {
		return &framework.PostFilterResult{}, framework.NewStatus(framework.Unschedulable, "dose not exits pod group")
	}
	nodes, err := t.handle.SnapshotSharedLister().NodeInfos().List()
	schedulNodes := []string{}
	if err != nil {

	}
	for _, node := range nodes {
		s := t.handle.RunFilterPlugins(ctx, state, pod, node)
		if s.Code() != framework.Success {
			continue
		}
		schedulNodes = append(schedulNodes, node.GetName())
	}
	sort.Slice(schedulNodes, func(i, j int) bool {
		return schedulNodes[i] < schedulNodes[j]
	})
	reason := fmt.Sprintf("podgroup %s, %d nodes can be scheduled%+v.", pg, len(schedulNodes), schedulNodes)
	lh.Info(reason)
	return &framework.PostFilterResult{}, framework.NewStatus(framework.Pending, reason).WithPlugin(t.Name())
}

func getIPIndex(node *framework.NodeInfo) int {
	for _, v := range node.Node().Status.Addresses {
		if v.Type != corev1.NodeInternalIP {
			continue
		}
		if ip := net.ParseIP(v.Address).To4(); ip != nil {
			return int(binary.BigEndian.Uint32(ip))
		}
	}
	return 0
}

func less(pod1, pod2 *corev1.Pod) *bool {
	prio1 := corev1helpers.PodPriority(pod1)
	prio2 := corev1helpers.PodPriority(pod2)
	if prio1 != prio2 {
		return pointer.Bool(prio1 > prio2)
	}

	pg1 := util.GetPodGroupLabel(pod1)
	pg2 := util.GetPodGroupLabel(pod2)
	if pg1 == pg2 && (pg1 == "" || pod1.Namespace == pod2.Namespace) {
		replicaType1 := pod1.Labels[ReplicaTypeLabel]
		replicaType2 := pod2.Labels[ReplicaTypeLabel]
		if replicaType1 == replicaType2 {
			replicaIndex1 := atoi(pod1.Labels[ReplicaIndexLabel])
			replicaIndex2 := atoi(pod2.Labels[ReplicaIndexLabel])
			if replicaIndex1 == replicaIndex2 && pg1 != "" {
				// The replica labels do not order these pods of one group, as in a Ray cluster: their names do.
				return pointer.Bool(pod1.Name < pod2.Name)
			}
			return pointer.Bool(replicaIndex1 < replicaIndex2)

		}
		if replicaType1 == ReplicaMaster {
			return pointer.Bool(true)
		}
		return pointer.Bool(false)
	}
	return nil
}

func getUnit(pod *corev1.Pod) int {
	tp := getPCount(pod, TPCountAnnotation)
	ep := getPCount(pod, EPCountAnnotation)
	cp := getPCount(pod, CPCountAnnotation)
	pp := getPCount(pod, PPCountAnnotation)
	unit := (tp*ep*cp*pp + 7) / 8
	// filter divides by the unit, so a unit below one node counts as one.
	if unit < 1 {
		return 1
	}
	return unit
}

func getPCount(obj metav1.Object, key string) int {
	n := atoi(getAnnotation(obj, key))
	if n == 0 {
		n = 1
	}
	return n
}

func atoi(str string) int {
	if str == "" {
		return 0
	}
	n, err := strconv.Atoi(str)
	if err != nil {
		return 0
	}
	return n
}

func getAnnotation(obj metav1.Object, key string) string {
	if obj == nil || len(obj.GetAnnotations()) == 0 {
		return ""
	}
	val, ok := obj.GetAnnotations()[key]
	if !ok {
		return ""
	}
	return val
}

func variance(arr []int) float64 {
	n := len(arr)
	if n == 0 {
		return 0.0
	}
	var sum, sqSum float64
	for _, v := range arr {
		sum += float64(v)
		sqSum += float64(v * v)
	}
	mean := sum / float64(n)
	return sqSum/float64(n) - mean*mean
}

// Allocate count nodes from rackNodes, limiting each allocation to not exceed nodes[i], minimizing variance
func minimizeVariance(rackNodes []rackNode, count int) []node {
	// Build result
	result := []node{}

	// If no nodes need to be allocated, return directly
	if count <= 0 {
		return result
	}

	// If no rackNodes available, return empty
	if len(rackNodes) == 0 {
		return result
	}

	// Calculate available node count for each rack
	rackCounts := make([]int, len(rackNodes))
	for i, rack := range rackNodes {
		rackCounts[i] = len(rack.nodes)
	}

	// Use greedy algorithm to find allocation scheme with minimum variance
	allocation := findMinVarianceAllocation(rackCounts, count)

	// Build result according to allocation scheme
	for i, alloc := range allocation {
		if alloc > 0 && i < len(rackNodes) {
			// Take alloc nodes from this rack
			nodesToTake := alloc
			if nodesToTake > len(rackNodes[i].nodes) {
				nodesToTake = len(rackNodes[i].nodes)
			}
			result = append(result, rackNodes[i].nodes[:nodesToTake]...)
		}
	}

	// Check if allocation was successful - if we couldn't allocate the requested count, return empty
	if len(result) < count {
		return []node{}
	}

	return result
}

// findMinVarianceAllocation uses greedy algorithm to find allocation scheme with minimum variance
func findMinVarianceAllocation(rackCounts []int, totalCount int) []int {
	n := len(rackCounts)

	// Initialize allocation scheme
	allocation := make([]int, n)

	// If no racks available or total demand is 0, return directly
	if n == 0 || totalCount == 0 {
		return allocation
	}

	// Calculate maximum available nodes for each rack
	maxAlloc := make([]int, n)
	for i := range maxAlloc {
		maxAlloc[i] = min(rackCounts[i], totalCount)
	}

	// Strategy: Try to distribute nodes equally across racks
	// First, calculate how many racks we need to use
	racksNeeded := 0
	totalCapacity := 0
	for i := 0; i < n; i++ {
		totalCapacity += maxAlloc[i]
		if totalCapacity >= totalCount {
			racksNeeded = i + 1
			break
		}
	}
	if racksNeeded == 0 {
		racksNeeded = n
	}

	// Calculate allocation per rack
	if racksNeeded > 0 {
		avgPerRack := totalCount / racksNeeded
		remainder := totalCount % racksNeeded

		for i := 0; i < racksNeeded; i++ {
			allocation[i] = avgPerRack
			if i < remainder {
				allocation[i]++
			}
			// Ensure not exceeding maximum capacity
			if allocation[i] > maxAlloc[i] {
				allocation[i] = maxAlloc[i]
			}
		}
	}

	// If we still have remaining nodes, distribute them optimally
	allocated := 0
	for _, alloc := range allocation {
		allocated += alloc
	}

	if allocated < totalCount {
		remaining := totalCount - allocated
		for remaining > 0 {
			bestRack := -1
			bestVariance := math.Inf(1)

			// Try adding one node to each rack, find the scheme with minimum variance
			for i := range allocation {
				if allocation[i] < maxAlloc[i] {
					// Temporarily add one node
					allocation[i]++

					// Calculate variance
					variance := calculateVariance(allocation)

					// If variance is smaller, record this rack
					if variance < bestVariance {
						bestVariance = variance
						bestRack = i
					}

					// Restore original state
					allocation[i]--
				}
			}

			// If found the best rack, add one node
			if bestRack != -1 {
				allocation[bestRack]++
				remaining--
			} else {
				// Cannot allocate more, exit
				break
			}
		}
	}

	return allocation
}

// calculateVariance calculates variance of allocation scheme
func calculateVariance(allocation []int) float64 {
	// Filter out zero values, only calculate racks with allocation
	nonZero := []int{}
	for _, val := range allocation {
		if val > 0 {
			nonZero = append(nonZero, val)
		}
	}

	if len(nonZero) == 0 {
		return 0
	}

	// Calculate variance
	return variance(nonZero)
}

// min returns the smaller of two integers
func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
