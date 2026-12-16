/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/pointer"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

const (
	storageTaskContainer = "task"
	// osdTaskAppName labels the pods that run Ceph commands for a storage cluster.
	osdTaskAppName = "primus-safe-osd-task"
	// diskWipeAppName labels the pods that erase a data disk.
	diskWipeAppName = "primus-safe-disk-wipe"

	// taskRefusedPrefix starts the output line that tells why a task did not carry out its work.
	taskRefusedPrefix = "REFUSED "
	// taskRefusedExitCode is the exit code of a task that refused before changing anything.
	taskRefusedExitCode = 3

	cephMonSecret          = "rook-ceph-mon"
	cephMonEndpointsConfig = "rook-ceph-mon-endpoints"

	// cephTaskPrelude writes the Ceph configuration and the admin keyring, then runs the Python task.
	cephTaskPrelude = `set -e
mon_endpoints=$(sed 's/[a-z0-9_-]\+=//g' /etc/rook/mon-endpoints)
cat > /etc/ceph/ceph.conf <<EOF
[global]
mon_host = ${mon_endpoints}

[client.admin]
keyring = /etc/ceph/keyring
EOF
cat > /etc/ceph/keyring <<EOF
[${ROOK_CEPH_USERNAME}]
key = $(cat /var/lib/rook-ceph-mon/secret.keyring)
EOF
exec python3 -c "$TASK_SCRIPT"`

	cephTaskBase = `import json, os, subprocess, sys, time

def ceph(*args):
    return json.loads(subprocess.check_output(("ceph",) + args + ("--format", "json")))

def refuse(message, code=3):
    print("REFUSED " + message, flush=True)
    sys.exit(code)
`

	cephTaskHelpers = cephTaskBase + `
def osd_state(osd):
    for item in ceph("osd", "dump")["osds"]:
        if item["osd"] == osd:
            return item
    return None

osd = int(os.environ["OSD_ID"])
host = os.environ["CRUSH_HOST"]
`

	// cephDrainScript checks that the storage can lose a storage daemon, marks the daemon out and waits
	// until all of its data has moved to the other daemons. It exits with 3 when it refuses before
	// marking the daemon out.
	cephDrainScript = cephTaskHelpers + `
limit = float(os.environ["FULL_RATIO"])
if osd not in ceph("osd", "ls"):
    print("RESULT gone", flush=True)
    sys.exit(0)
found = ceph("osd", "find", str(osd)).get("crush_location", {}).get("host")
if found != host:
    refuse("osd.%d is on host %s, not on %s" % (osd, found, host))
if osd_state(osd)["in"]:
    if ceph("health").get("status") == "HEALTH_ERR":
        refuse("the storage health is HEALTH_ERR")
    usage = ceph("osd", "df")["nodes"]
    rest = [n for n in usage if n["id"] != osd and n.get("reweight", 0) > 0 and n.get("status") == "up"]
    total = sum(n["kb"] for n in rest)
    used = sum(n["kb_used"] for n in usage)
    if total <= 0 or used > total * limit:
        refuse("the remaining data disks would be %d%% full, the limit is %d%%"
               % (100 * used // total if total > 0 else 100, int(limit * 100)))
    rest_ids = set(n["id"] for n in rest)
    hosts = sum(1 for n in ceph("osd", "tree")["nodes"]
                if n.get("type") == "host" and rest_ids.intersection(n.get("children", [])))
    rules = dict((r["rule_id"], r) for r in ceph("osd", "crush", "rule", "dump"))
    for pool in ceph("osd", "pool", "ls", "detail"):
        domain = "host"
        for step in rules.get(pool["crush_rule"], {}).get("steps", []):
            if step.get("op", "").startswith("choose"):
                domain = step.get("type", domain)
        have = len(rest) if domain == "osd" else hosts
        if have < pool["size"]:
            refuse("pool %s keeps %d copies on different %ss, only %d would remain"
                   % (pool["pool_name"], pool["size"], domain, have))
    subprocess.check_call(["ceph", "osd", "out", "osd.%d" % osd])
    print("osd.%d is marked out" % osd, flush=True)
while subprocess.call(["ceph", "osd", "safe-to-destroy", "osd.%d" % osd]) != 0:
    time.sleep(30)
print("RESULT drained", flush=True)
`

	// cephPurgeScript removes a storage daemon that holds no data from the storage, and the CRUSH entry
	// of its host when no daemon is left on it. A daemon that is still running is kept down while it is
	// removed.
	cephPurgeScript = cephTaskHelpers + `
name = "osd.%d" % osd
if osd in ceph("osd", "ls"):
    if subprocess.call(["ceph", "osd", "safe-to-destroy", name]) != 0:
        refuse("%s still holds data" % name, 4)
    for _ in range(5):
        subprocess.check_call(["ceph", "osd", "set-group", "noup", name])
        subprocess.check_call(["ceph", "osd", "down", name])
        for _ in range(30):
            if not osd_state(osd)["up"]:
                break
            time.sleep(2)
        subprocess.check_call(["ceph", "osd", "unset-group", "noup", name])
        if not osd_state(osd)["up"] and subprocess.call(
                ["ceph", "osd", "purge", name, "--yes-i-really-mean-it"]) == 0:
            break
    else:
        refuse("%s could not be stopped" % name, 4)
subprocess.call(["ceph", "osd", "crush", "rm", host], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
if osd in ceph("osd", "ls"):
    refuse("%s is still part of the storage" % name, 4)
print("RESULT purged", flush=True)
`

	// cephWeightScript gives the listed storage daemons that hold no CRUSH weight the weight of the size
	// of their data disk. A daemon that has a weight is left as it is, and so is a daemon that is no
	// longer part of the storage. It waits for the daemons to come up and to report their size, and exits
	// with 3 before changing anything when one of them does not.
	cephWeightScript = cephTaskBase + `
ids = [int(i) for i in os.environ["OSD_IDS"].split(",") if i]
deadline = time.time() + float(os.environ.get("OSD_WAIT_SECONDS", "120"))
while True:
    states = dict((item["osd"], item) for item in ceph("osd", "dump")["osds"])
    usage = dict((n["id"], n) for n in ceph("osd", "df")["nodes"])
    ids = [i for i in ids if i in states]
    down = [i for i in ids if not states[i]["up"]]
    light = [i for i in ids if usage.get(i, {}).get("crush_weight", 0) <= 0]
    unsized = [i for i in light if usage.get(i, {}).get("kb", 0) <= 0]
    if not down and not unsized or time.time() >= deadline:
        break
    time.sleep(5)
if down:
    refuse("osd.%d is not up" % down[0])
if unsized:
    refuse("osd.%d does not report its size" % unsized[0])
for i in light:
    weight = max(0.00001, usage[i]["kb"] / float(1 << 30))
    subprocess.check_call(["ceph", "osd", "crush", "reweight", "osd.%d" % i, "%.4f" % weight])
    print("osd.%d is given the weight %.4f" % (i, weight), flush=True)
print("RESULT weighted", flush=True)
`

	// diskWipeScript erases a data disk after checking that it holds the removed storage daemon of this
	// Ceph cluster and nothing else. It exits with 3 when it refuses to touch the disk.
	diskWipeScript = `dev=$(readlink -f "$DEVICE")
if [ ! -b "$dev" ]; then echo "REFUSED $DEVICE is not a block device"; exit 3; fi
read_label() {
  label=$(ceph-bluestore-tool show-label --dev "$dev" 2>/dev/null)
  id=$(echo "$label" | sed -n 's/.*"whoami": *"\([0-9]*\)".*/\1/p' | head -n 1)
  fsid=$(echo "$label" | sed -n 's/.*"ceph_fsid": *"\([^"]*\)".*/\1/p' | head -n 1)
}
read_label
if [ -z "$id" ] && [ -z "$fsid" ]; then
  if [ -z "$(lsblk --noheadings --output FSTYPE,MOUNTPOINT "$dev" | tr -d '[:space:]')" ]; then
    echo "RESULT wiped"; exit 0
  fi
  echo "REFUSED $DEVICE holds data that is not a storage daemon"; exit 3
fi
if [ "$id" != "$OSD_ID" ] || [ "$fsid" != "$CEPH_FSID" ]; then
  echo "REFUSED $DEVICE holds osd.$id of ceph cluster $fsid, not osd.$OSD_ID of $CEPH_FSID"; exit 3
fi
if [ -n "$(lsblk --noheadings --output MOUNTPOINT "$dev" | tr -d '[:space:]')" ]; then
  echo "REFUSED $DEVICE is mounted"; exit 3
fi
sgdisk --zap-all "$dev" || exit 4
dd if=/dev/zero of="$dev" bs=1K count=200 oflag=direct,dsync seek=0 || exit 4
for gb in 1 10 100 1000; do
  dd if=/dev/zero of="$dev" bs=1K count=200 oflag=direct,dsync seek=$((gb * 1024 * 1024)) 2>/dev/null
done
blkdiscard "$dev" 2>/dev/null
partprobe "$dev" 2>/dev/null
read_label
if [ -n "$id" ] || [ -n "$fsid" ]; then echo "REFUSED $DEVICE still holds a storage daemon"; exit 4; fi
echo "RESULT wiped"`
)

// storageTaskName returns the name of a one-shot pod of a storage cluster for the given subject.
func storageTaskName(prefix, storageCluster, subject string) string {
	sum := sha256.Sum256([]byte(storageCluster + "/" + subject))
	return prefix + "-" + hex.EncodeToString(sum[:])[:12]
}

// storageTaskMeta returns the metadata shared by the one-shot pods of a storage cluster.
func storageTaskMeta(sc *v1.StorageCluster, namespace, name, app string) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Name:      name,
		Namespace: namespace,
		Labels: map[string]string{
			diskProbeAppLabel:          app,
			v1.StorageClusterNameLabel: sc.Name,
		},
	}
}

// newNodeTaskPod builds a one-shot privileged pod that runs a shell script on a node with access to
// the block devices of the host.
func newNodeTaskPod(sc *v1.StorageCluster, namespace, k8sNode, image, name, app, script string, env []corev1.EnvVar) *corev1.Pod {
	hostPath := func(name, p string) corev1.Volume {
		return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{
			HostPath: &corev1.HostPathVolumeSource{Path: p}}}
	}
	return &corev1.Pod{
		ObjectMeta: storageTaskMeta(sc, namespace, name, app),
		Spec: corev1.PodSpec{
			NodeName:                      k8sNode,
			RestartPolicy:                 corev1.RestartPolicyNever,
			TerminationGracePeriodSeconds: pointer.Int64(0),
			Tolerations:                   []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
			Containers: []corev1.Container{{
				Name:            storageTaskContainer,
				Image:           image,
				ImagePullPolicy: corev1.PullIfNotPresent,
				Command:         []string{"/bin/sh", "-c", script},
				Env:             env,
				SecurityContext: &corev1.SecurityContext{Privileged: pointer.Bool(true)},
				VolumeMounts: []corev1.VolumeMount{
					{Name: "dev", MountPath: "/dev"},
					{Name: "udev", MountPath: "/run/udev", ReadOnly: true},
				},
			}},
			Volumes: []corev1.Volume{hostPath("dev", "/dev"), hostPath("udev", "/run/udev")},
		},
	}
}

// newCephTaskPod builds a one-shot pod that runs a Python script with the ceph command line and the
// admin key of the Ceph cluster in the namespace.
func newCephTaskPod(sc *v1.StorageCluster, namespace, image, name, script string, env []corev1.EnvVar) *corev1.Pod {
	env = append([]corev1.EnvVar{
		{Name: "TASK_SCRIPT", Value: script},
		{Name: "ROOK_CEPH_USERNAME", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: cephMonSecret}, Key: "ceph-username"}}},
	}, env...)
	return &corev1.Pod{
		ObjectMeta: storageTaskMeta(sc, namespace, name, osdTaskAppName),
		Spec: corev1.PodSpec{
			RestartPolicy:                 corev1.RestartPolicyNever,
			TerminationGracePeriodSeconds: pointer.Int64(0),
			Tolerations:                   []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
			Containers: []corev1.Container{{
				Name:            storageTaskContainer,
				Image:           image,
				ImagePullPolicy: corev1.PullIfNotPresent,
				Command:         []string{"/bin/bash", "-c", cephTaskPrelude},
				Env:             env,
				VolumeMounts: []corev1.VolumeMount{
					{Name: "ceph-config", MountPath: "/etc/ceph"},
					{Name: "mon-endpoints", MountPath: "/etc/rook"},
					{Name: "ceph-admin-secret", MountPath: "/var/lib/rook-ceph-mon", ReadOnly: true},
				},
			}},
			Volumes: []corev1.Volume{
				{Name: "ceph-config", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				{Name: "mon-endpoints", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: cephMonEndpointsConfig},
					Items:                []corev1.KeyToPath{{Key: "data", Path: "mon-endpoints"}}}}},
				{Name: "ceph-admin-secret", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
					SecretName: cephMonSecret,
					Items:      []corev1.KeyToPath{{Key: "ceph-secret", Path: "secret.keyring"}}}}},
			},
		},
	}
}

// taskResult is the state of a one-shot pod of a storage cluster.
type taskResult struct {
	// done is false while the pod has not finished
	done bool
	// succeeded tells whether a finished pod exited with 0
	succeeded bool
	// refused tells whether a finished pod stopped before changing anything
	refused bool
	// message describes a failure, or what a pod that has not started is waiting for
	message string
}

// runStorageTask creates the pod when it is missing and returns its state. A failed pod is removed once
// it has been finished for retryAfter, so that the next call starts it again.
func runStorageTask(ctx context.Context, factory *storageClients, pod *corev1.Pod, retryAfter time.Duration) (*taskResult, error) {
	kube := factory.ClientSet()
	pods := kube.CoreV1().Pods(pod.Namespace)
	current, err := pods.Get(ctx, pod.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = pods.Create(ctx, pod, metav1.CreateOptions{})
		return &taskResult{}, client.IgnoreAlreadyExists(err)
	}
	if err != nil {
		return nil, err
	}
	switch current.Status.Phase {
	case corev1.PodSucceeded:
		return &taskResult{done: true, succeeded: true}, nil
	case corev1.PodFailed:
		if time.Since(podFinishTime(current)) > retryAfter {
			return &taskResult{}, deleteStorageTask(ctx, kube, pod.Namespace, pod.Name)
		}
		result := &taskResult{done: true, refused: podExitCode(current) == taskRefusedExitCode, message: podFailureReason(current)}
		raw, err := factory.PodLogs(ctx, pod.Namespace, pod.Name, &corev1.PodLogOptions{
			Container: storageTaskContainer, TailLines: pointer.Int64(20)})
		if err == nil {
			if reason := taskRefusal(string(raw)); reason != "" {
				result.message = reason
			}
		}
		return result, nil
	}
	return &taskResult{message: podWaitingReason(current)}, nil
}

// deleteStorageTask removes a one-shot pod.
func deleteStorageTask(ctx context.Context, kube kubernetes.Interface, namespace, name string) error {
	err := kube.CoreV1().Pods(namespace).Delete(ctx, name, metav1.DeleteOptions{GracePeriodSeconds: pointer.Int64(0)})
	return client.IgnoreNotFound(err)
}

// taskRefusal returns the reason given by the last refusal line of a task output.
func taskRefusal(output string) string {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); strings.HasPrefix(line, taskRefusedPrefix) {
			return strings.TrimPrefix(line, taskRefusedPrefix)
		}
	}
	return ""
}

// podExitCode returns the exit code of the first terminated container of a pod, or -1.
func podExitCode(pod *corev1.Pod) int32 {
	for _, cs := range pod.Status.ContainerStatuses {
		if t := cs.State.Terminated; t != nil {
			return t.ExitCode
		}
	}
	return -1
}

// podFinishTime returns when the first terminated container of a pod finished, or the creation time.
func podFinishTime(pod *corev1.Pod) time.Time {
	for _, cs := range pod.Status.ContainerStatuses {
		if t := cs.State.Terminated; t != nil && !t.FinishedAt.IsZero() {
			return t.FinishedAt.Time
		}
	}
	return pod.CreationTimestamp.Time
}

// podWaitingReason returns why a pod has not started, or an empty string for a running pod.
func podWaitingReason(pod *corev1.Pod) string {
	for _, cs := range pod.Status.ContainerStatuses {
		if w := cs.State.Waiting; w != nil && w.Reason != "" && w.Reason != "ContainerCreating" {
			return fmt.Sprintf("the pod %s is waiting: %s", pod.Name, w.Reason)
		}
	}
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodScheduled && cond.Status == corev1.ConditionFalse {
			return fmt.Sprintf("the pod %s is not scheduled: %s", pod.Name, cond.Message)
		}
	}
	return ""
}
