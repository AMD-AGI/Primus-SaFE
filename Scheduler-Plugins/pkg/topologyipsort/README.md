# TopologyIPSort Plugin

## Overview

The TopologyIPSort plugin is a Kubernetes scheduler plugin that implements topology-aware pod scheduling based on node IP addresses. It provides intelligent pod placement by considering the network topology and IP address distribution across nodes in the cluster.

## Features

- **Topology-aware Scheduling**: Sorts nodes based on their IP addresses to optimize network locality
- **Pod Group Support**: Supports gang scheduling with PodGroup resources
- **Priority-based Queue Sorting**: Implements custom queue sorting logic for pods
- **Co-scheduling**: Ensures all pods in a group can be scheduled together
- **Replica Type Support**: Handles different replica types (master, worker) in distributed training workloads

## Architecture

The plugin implements multiple scheduler framework extension points:

- **PreScore Plugin**: Looks up the node of the scored pod once per scheduling cycle
- **Score Plugin**: Scores nodes based on IP topology
- **Queue Sort Plugin**: Sorts pods in the scheduling queue
- **Permit Plugin**: Controls pod admission with co-scheduling logic
- **Post Filter Plugin**: Provides scheduling failure diagnostics

## Configuration

### Scheduler Configuration

Add the plugin to your scheduler configuration:

```yaml
apiVersion: kubescheduler.config.k8s.io/v1
kind: KubeSchedulerConfiguration
profiles:
- schedulerName: topology-ip-scheduler
  plugins:
    multiPoint:
      enabled:
      - name: TopologyIPSort
    queueSort:
      enabled:
      - name: TopologyIPSort
      disabled:
      - name: "*"
    score:
      enabled:
      - name: TopologyIPSort
      disabled:
      - name: "*"
```

### Pod Annotations

The plugin supports topology configuration through pod annotations:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: example-pod
  annotations:
    scheduling.x-k8s.io.tp: "2"  # Topology count
    scheduling.x-k8s.io.ep: "3"  # Endpoint count
    scheduling.x-k8s.io.cp: "4"  # Connection count
    scheduling.x-k8s.io.pp: "5"  # Path count
spec:
  # ... pod spec
```

### Pod Group Support

For gang scheduling, create a PodGroup:

```yaml
apiVersion: scheduling.x-k8s.io/v1alpha1
kind: PodGroup
metadata:
  name: example-group
  namespace: default
spec:
  minMember: 3
```

Then label your pods with the PodGroup:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: example-pod
  labels:
    scheduling.x-k8s.io/pod-group: example-group
spec:
  # ... pod spec
```

## Usage Examples

### Basic Pod Scheduling

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: topology-pod
  namespace: default
spec:
  containers:
  - name: app
    image: nginx:latest
  schedulerName: topology-ip-scheduler
```

### Distributed Training Workload

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: training-master
  namespace: default
  labels:
    scheduling.x-k8s.io/pod-group: training-job
    training.kubeflow.org/replica-type: master
    training.kubeflow.org/replica-index: "0"
spec:
  containers:
  - name: training
    image: training:latest
  schedulerName: topology-ip-scheduler
---
apiVersion: v1
kind: Pod
metadata:
  name: training-worker-0
  namespace: default
  labels:
    scheduling.x-k8s.io/pod-group: training-job
    training.kubeflow.org/replica-type: worker
    training.kubeflow.org/replica-index: "0"
spec:
  containers:
  - name: training
    image: training:latest
  schedulerName: topology-ip-scheduler
```

## Algorithm Details

### IP Index Calculation

The IP index of a node is its internal IPv4 address read as a 32-bit number: `10.0.0.7` gives 167772167. A node
without an internal IPv4 address has the index 0. Nodes are ordered by this index.

### Scoring Logic

The plugin plans placement for the whole pod group. When the scheduler scores the planned node for a pod,
that node gets the maximum score and the other candidates get the minimum. A pod without a pod group has no plan.

1. **Candidates**: The nodes that pass the filters for the scored pod, and the nodes the group already holds
2. **Preferred nodes**: With preferred node affinity on the pod, the plan is selected among the candidates with
   the highest preferred score (the sum of the weights of the terms a node matches) when those can hold the
   whole group, then among the candidates with the next score or a higher one, and among all candidates when
   no such set can hold the group
3. **Racks** — The planner groups nodes by `topology.amd.com/rack` and treats unlabeled nodes as one rack.
   It prefers larger racks but counts capacity in whole units when possible. A group can span racks even
   when one rack has enough nodes. For example, with racks of three and two nodes and a unit of two, a
   request for three nodes takes two from the first rack and one from the second.
4. **IP order**: Inside a rack the nodes with the lowest IP index are taken first. The selected nodes go to the
   pods of the group in their order: the master first, then by replica index
5. **Units**: The topology annotations give a unit in nodes, the product of the four counts divided by 8 and
   rounded up. Whole units are taken from a rack where the racks allow it
6. **Placed pods**: A pod that already has a node keeps it. The group needs the nodes it holds plus one node
   for each pod without a node. When a pod is on another node than planned, or the planned node of the scored
   pod is taken or no longer passes the filters, the plan is built again around the placed pods
7. **Sampling**: On a cluster of more than 100 nodes, kube-scheduler by default scores only a part of the nodes
   when many pass the filters. When the planned node is not in that part, the rules above select a free node of
   it for that cycle. The next cycle scores other nodes, possibly none in the rack of the group, so a group can
   end on more racks than planned. `percentageOfNodesToScore: 100` in the scheduler configuration avoids this;
   the chart sets it by default (`profile.percentageOfNodesToScore`)

### Queue Sorting

The plugin implements custom queue sorting logic:

1. **Priority-based**: Higher priority pods come first
2. **Pod Group Ordering**: Pods within the same group are ordered by replica type and index, and by name when
   those are equal. Groups of the same name in different namespaces are different groups
3. **Creation Time**: PodGroups are ordered by creation timestamp, then by namespace and name. Pods without a
   PodGroup, and pods whose PodGroup is not found, come after them

### Co-scheduling

The permit plugin ensures gang scheduling:

1. **Group Validation**: Verifies all pods in the group are available
2. **Resource Check**: Ensures sufficient resources for all pods
3. **MinMember Validation**: Confirms the minimum member requirement is met

## Performance Considerations

- **IP Calculation**: IP index calculation is O(1) per node
- **Node Sorting**: Sorting is O(n log n) where n is the number of nodes
- **Pod Group Lookup**: Uses cached client for efficient PodGroup retrieval
- **Memory Usage**: Minimal additional memory overhead

## Troubleshooting

### Common Issues

1. **Pod Stuck in Pending**: Check if PodGroup exists and has correct MinMember
2. **Scheduling Failures**: Verify node resources and topology annotations
3. **Queue Sorting Issues**: Check pod priorities and labels

### Debug Logging

Enable debug logging to troubleshoot scheduling issues:

```bash
kubectl logs -n kube-system deployment/scheduler-plugins-scheduler -f
```

Look for logs with the prefix "TopologyIPSort" to understand scheduling decisions.

## Contributing

To contribute to the TopologyIPSort plugin:

1. Fork the repository
2. Create a feature branch
3. Make your changes
4. Add tests for new functionality
5. Submit a pull request

## License

This project is licensed under the Apache License 2.0. 