/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/klog/v2"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

const (
	osdWeightTaskPrefix = "safe-osd-weight"
	// osdWeightIdsEnv names the storage daemons a weight task works on, as a comma separated list of ids.
	osdWeightIdsEnv = "OSD_IDS"
	// osdWeightWaitEnv names the seconds a weight task waits for its storage daemons to come up and to
	// report their size.
	osdWeightWaitEnv = "OSD_WAIT_SECONDS"
)

// recordAdditions notes on the status the nodes that are about to be given data disks, each with the
// storage daemons it has at that moment. A node that is already noted is kept as it is.
func (r *StorageClusterReconciler) recordAdditions(ctx context.Context, factory *storageClients,
	sc *v1.StorageCluster, requests []diskRequest, additions map[string][]string) error {
	osds, err := listCephOsds(ctx, factory.ClientSet(), sc.CephNamespace())
	if err != nil {
		return err
	}
	noted := map[string]struct{}{}
	for _, addition := range sc.Status.Additions {
		noted[addition.Node] = struct{}{}
	}
	changed := false
	for _, req := range requests {
		if _, ok := additions[req.k8sNode]; !ok {
			continue
		}
		if _, ok := noted[req.node]; ok {
			continue
		}
		addition := v1.StorageDiskAddition{Node: req.node}
		for _, osd := range osds[req.k8sNode] {
			addition.Osds = append(addition.Osds, osd.Id)
		}
		sc.Status.Additions = append(sc.Status.Additions, addition)
		changed = true
	}
	if !changed {
		return nil
	}
	return r.Status().Update(ctx, sc)
}

// weighAdditions gives the storage daemons that run on added data disks their weight, one task per node
// at a time. It returns the additions that are still open, the number of daemons being given their
// weight and the reasons a weight could not be given. An addition is closed once every data disk of its
// node has a running daemon and none of them waits for its weight.
func (r *StorageClusterReconciler) weighAdditions(ctx context.Context, factory *storageClients,
	sc *v1.StorageCluster, ceph *unstructured.Unstructured,
	observed []v1.StorageNodeStatus) ([]v1.StorageDiskAddition, int, []string, error) {
	if len(sc.Status.Additions) == 0 {
		return nil, 0, nil, nil
	}
	kube := factory.ClientSet()
	image := cephImage(ceph)
	byName := map[string]*v1.StorageNodeStatus{}
	for i := range observed {
		byName[observed[i].Name] = &observed[i]
	}
	var open []v1.StorageDiskAddition
	var problems []string
	weighing := 0
	for _, addition := range sc.Status.Additions {
		task := storageTaskName(osdWeightTaskPrefix, sc.Name, addition.Node)
		node := byName[addition.Node]
		if node == nil {
			if err := deleteStorageTask(ctx, kube, sc.CephNamespace(), task); err != nil {
				return nil, 0, nil, err
			}
			continue
		}
		weighed := map[string]struct{}{}
		for _, id := range addition.Osds {
			weighed[id] = struct{}{}
		}
		var started []string
		running := 0
		for _, osd := range node.Osds {
			if !osd.Ready {
				continue
			}
			running++
			if _, ok := weighed[osd.Id]; !ok {
				started = append(started, osd.Id)
			}
		}
		addition.Message = ""
		if len(started) > 0 {
			if image == "" {
				addition.Message = "the ceph cluster has no image to run the task with"
				problems = append(problems, addition.Message)
			} else {
				done, failed, message, err := weighOsds(ctx, factory, sc, image, task, started)
				if err != nil {
					return nil, 0, nil, err
				}
				addition.Osds = append(addition.Osds, done...)
				addition.Message = message
				if failed {
					problems = append(problems, fmt.Sprintf(
						"the storage daemons of the data disks added to node %s are not given their weight: %s",
						addition.Node, message))
				}
				for _, id := range done {
					weighed[id] = struct{}{}
				}
				pending := 0
				for _, id := range started {
					if _, ok := weighed[id]; !ok {
						pending++
					}
				}
				if pending > 0 {
					weighing += pending
					open = append(open, addition)
					continue
				}
			}
		}
		if addition.Message != "" || running < len(node.Devices) {
			open = append(open, addition)
		}
	}
	return open, weighing, problems, nil
}

// weighOsds runs the task that gives storage daemons their weight and returns the daemons the task has
// finished with, whether the task has failed and what it reports. A task that is already running for
// other daemons of the node is finished first.
func weighOsds(ctx context.Context, factory *storageClients, sc *v1.StorageCluster,
	image, task string, ids []string) ([]string, bool, string, error) {
	kube := factory.ClientSet()
	current, err := kube.CoreV1().Pods(sc.CephNamespace()).Get(ctx, task, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return nil, false, "", err
	default:
		ids = weightTaskOsds(current)
	}
	pod := newCephTaskPod(sc, sc.CephNamespace(), image, task, cephWeightScript,
		[]corev1.EnvVar{{Name: osdWeightIdsEnv, Value: strings.Join(ids, ",")}})
	result, err := runStorageTask(ctx, factory, pod, storageRetryInterval)
	if err != nil {
		return nil, false, "", err
	}
	if !result.done || !result.succeeded {
		return nil, result.done, result.message, nil
	}
	if err = deleteStorageTask(ctx, kube, sc.CephNamespace(), task); err != nil {
		return nil, false, "", err
	}
	klog.Infof("storage cluster %s: gave osd.%s of ceph cluster %s/%s on cluster %s their weight",
		sc.Name, strings.Join(ids, ", osd."), sc.CephNamespace(), sc.CephName(), sc.Spec.Cluster)
	return ids, false, "", nil
}

// weightTaskOsds returns the ids of the storage daemons a weight task was started for.
func weightTaskOsds(pod *corev1.Pod) []string {
	for _, container := range pod.Spec.Containers {
		for _, env := range container.Env {
			if env.Name == osdWeightIdsEnv && env.Value != "" {
				return strings.Split(env.Value, ",")
			}
		}
	}
	return nil
}
