//go:build e2e

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package addonsuite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/kube"
	"helm.sh/helm/v3/pkg/release"
	"helm.sh/helm/v3/pkg/storage/driver"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// service is a suite service installed from the e2e registry.
func service(name, version string, dependsOn ...string) v1.SuiteService {
	return v1.SuiteService{
		Name:      name,
		Chart:     v1.SuiteChart{URL: chartURL(name), Version: version, PlainHTTP: true},
		DependsOn: dependsOn,
	}
}

// eventually polls cond until it holds, and fails the test with cond's last reason after timeout.
func eventually(t *testing.T, timeout time.Duration, what string, cond func() (bool, string)) {
	t.Helper()
	start := time.Now()
	last := ""
	for {
		ok, why := cond()
		if ok {
			t.Logf("%s after %s", what, time.Since(start).Round(time.Second))
			return
		}
		if why != last {
			t.Logf("waiting for %s: %s", what, why)
			last = why
		}
		if time.Since(start) > timeout {
			t.Fatalf("timed out after %s waiting for %s: %s", timeout, what, why)
		}
		time.Sleep(time.Second)
	}
}

// consistently fails the test as soon as cond does not hold during d.
func consistently(t *testing.T, d time.Duration, what string, cond func() (bool, string)) {
	t.Helper()
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(2 * time.Second) {
		if ok, why := cond(); !ok {
			t.Fatalf("%s: %s", what, why)
		}
	}
}

func getSuite(t *testing.T, name string) *v1.AddonSuite {
	t.Helper()
	suite := &v1.AddonSuite{}
	err := mgmt.Get(ctx, client.ObjectKey{Name: name}, suite)
	if apierrors.IsNotFound(err) {
		return nil
	}
	require.NoError(t, err)
	return suite
}

func updateSuite(t *testing.T, name string, mutate func(*v1.AddonSuite)) {
	t.Helper()
	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		suite := &v1.AddonSuite{}
		if err := mgmt.Get(ctx, client.ObjectKey{Name: name}, suite); err != nil {
			return err
		}
		mutate(suite)
		return mgmt.Update(ctx, suite)
	}))
}

// deleteSuite deletes a suite and waits until it, its Addons and its AddonTemplates are gone.
func deleteSuite(t *testing.T, name string) {
	t.Helper()
	require.NoError(t, client.IgnoreNotFound(mgmt.Delete(ctx, &v1.AddonSuite{ObjectMeta: metav1.ObjectMeta{Name: name}})))
	eventually(t, 3*time.Minute, "suite "+name+" and what it generated to be gone", func() (bool, string) {
		if s := getSuite(t, name); s != nil {
			return false, "the suite is still there: " + suiteSummary(s)
		}
		addons := &v1.AddonList{}
		require.NoError(t, mgmt.List(ctx, addons, client.MatchingLabels{v1.AddonSuiteLabel: name}))
		if len(addons.Items) > 0 {
			return false, fmt.Sprintf("%d Addons are left, %s is %s", len(addons.Items), addons.Items[0].Name, addons.Items[0].Status.Phase)
		}
		templates := &v1.AddonTemplateList{}
		require.NoError(t, mgmt.List(ctx, templates, client.MatchingLabels{v1.AddonSuiteLabel: name}))
		if len(templates.Items) > 0 {
			return false, fmt.Sprintf("%d AddonTemplates are left", len(templates.Items))
		}
		return true, ""
	})
}

// labelCluster sets a label on a Cluster object, or removes it when value is empty.
func labelCluster(t *testing.T, cluster, key, value string) {
	t.Helper()
	var v any = value
	if value == "" {
		v = nil
	}
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"labels": map[string]any{key: v}}})
	require.NoError(t, err)
	require.NoError(t, mgmt.Patch(ctx, &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: cluster}}, client.RawPatch(types.MergePatchType, patch)))
}

func suiteCluster(suite *v1.AddonSuite, cluster string) *v1.SuiteClusterStatus {
	if suite == nil {
		return nil
	}
	for i := range suite.Status.Clusters {
		if suite.Status.Clusters[i].Name == cluster {
			return &suite.Status.Clusters[i]
		}
	}
	return nil
}

func suiteService(suite *v1.AddonSuite, cluster, service string) *v1.SuiteServiceStatus {
	cs := suiteCluster(suite, cluster)
	if cs == nil {
		return nil
	}
	for i := range cs.Services {
		if cs.Services[i].Name == service {
			return &cs.Services[i]
		}
	}
	return nil
}

func readyCondition(suite *v1.AddonSuite) *metav1.Condition {
	return meta.FindStatusCondition(suite.Status.Conditions, v1.AddonSuiteConditionReady)
}

// suiteSettled reports whether the status of the suite's current generation has every given cluster Ready, with
// each given service ready at its version, and the suite Ready.
func suiteSettled(suite *v1.AddonSuite, clusters []string, versions map[string]string) (bool, string) {
	if suite == nil {
		return false, "the suite does not exist"
	}
	if suite.Status.ObservedGeneration != suite.Generation {
		return false, fmt.Sprintf("the status is of generation %d, not %d", suite.Status.ObservedGeneration, suite.Generation)
	}
	for _, cluster := range clusters {
		cs := suiteCluster(suite, cluster)
		if cs == nil {
			return false, "cluster " + cluster + " is not in the status"
		}
		if cs.Phase != v1.SuiteClusterReady {
			return false, fmt.Sprintf("cluster %s is %s: %s", cluster, cs.Phase, cs.Message)
		}
		for svc, version := range versions {
			ss := suiteService(suite, cluster, svc)
			if ss == nil || ss.Phase != v1.SuiteServiceReady || ss.Version != version {
				return false, fmt.Sprintf("%s on %s is %+v, not ready at %s", svc, cluster, ss, version)
			}
		}
	}
	if c := readyCondition(suite); c == nil || c.Status != metav1.ConditionTrue {
		return false, fmt.Sprintf("the Ready condition is %+v", c)
	}
	return true, ""
}

func suiteSummary(suite *v1.AddonSuite) string {
	out, _ := json.Marshal(suite.Status)
	return string(out)
}

// dumpOnFailure logs the suites and their Addons when the test has failed.
func dumpOnFailure(t *testing.T, suites ...string) {
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		for _, name := range suites {
			suite := &v1.AddonSuite{}
			if err := mgmt.Get(context.Background(), client.ObjectKey{Name: name}, suite); err == nil {
				out, _ := yaml.Marshal(suite)
				t.Logf("AddonSuite %s:\n%s", name, out)
			}
			addons := &v1.AddonList{}
			if err := mgmt.List(context.Background(), addons, client.MatchingLabels{v1.AddonSuiteLabel: name}); err == nil {
				for i := range addons.Items {
					out, _ := yaml.Marshal(addons.Items[i].Status)
					t.Logf("Addon %s:\n%s", addons.Items[i].Name, out)
				}
			}
		}
	})
}

// helmHistory returns the revisions helm keeps of a release on a data plane, oldest first.
func helmHistory(t *testing.T, p *dataPlane, namespace, name string) []*release.Release {
	t.Helper()
	cfg := new(action.Configuration)
	getter := kube.GetConfig("", p.context, namespace)
	require.NoError(t, cfg.Init(getter, namespace, "secrets", func(string, ...interface{}) {}))
	history, err := action.NewHistory(cfg).Run(name)
	if errors.Is(err, driver.ErrReleaseNotFound) {
		return nil
	}
	require.NoError(t, err)
	sort.Slice(history, func(i, j int) bool { return history[i].Version < history[j].Version })
	return history
}

// helmRevision returns the latest revision of a release on a data plane, or 0 when helm has none.
func helmRevision(t *testing.T, p *dataPlane, namespace, name string) int {
	t.Helper()
	history := helmHistory(t, p, namespace, name)
	if len(history) == 0 {
		return 0
	}
	return history[len(history)-1].Version
}

// latestRelease returns the latest revision of a release on a data plane; the release must exist.
func latestRelease(t *testing.T, p *dataPlane, namespace, name string) *release.Release {
	t.Helper()
	history := helmHistory(t, p, namespace, name)
	require.NotEmpty(t, history, "helm has no release %s/%s on %s", namespace, name, p.name)
	return history[len(history)-1]
}

// recorder keeps every watch event of one kind on the management cluster, in the order the apiserver sent them.
// The order is that of the changes in etcd, which the order checks rely on.
type recorder struct {
	mu     sync.Mutex
	events []recorded
}

type recorded struct {
	typ watch.EventType
	obj client.Object
}

func startRecorder(t *testing.T, list client.ObjectList) *recorder {
	t.Helper()
	wctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	w, err := mgmt.Watch(wctx, list)
	require.NoError(t, err)
	r := &recorder{}
	go r.run(wctx, list, w)
	return r
}

func (r *recorder) run(wctx context.Context, list client.ObjectList, w watch.Interface) {
	resourceVersion := ""
	for {
		for ev := range w.ResultChan() {
			obj, ok := ev.Object.(client.Object)
			if !ok || ev.Type == watch.Error || ev.Type == watch.Bookmark {
				// A watch that is too old restarts from now; the checks look at events after a mark.
				resourceVersion = ""
				continue
			}
			resourceVersion = obj.GetResourceVersion()
			r.mu.Lock()
			r.events = append(r.events, recorded{typ: ev.Type, obj: obj.DeepCopyObject().(client.Object)})
			r.mu.Unlock()
		}
		for {
			if wctx.Err() != nil {
				return
			}
			var err error
			w, err = mgmt.Watch(wctx, list, &client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: resourceVersion}})
			if err == nil {
				break
			}
			klog.Warningf("[e2e] watch again: %v", err)
			time.Sleep(time.Second)
		}
	}
}

// mark returns the position of the next event.
func (r *recorder) mark() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.events)
}

// since returns the events from position from on.
func (r *recorder) since(from int) []recorded {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recorded(nil), r.events[from:]...)
}

// suiteAddon reports whether an Addon is the one of the service of the suite on the cluster.
func suiteAddon(addon *v1.Addon, suite, cluster, service string) bool {
	return addon.Labels[v1.AddonSuiteLabel] == suite && addon.Labels[v1.AddonServiceLabel] == service &&
		addon.Spec.Cluster != nil && addon.Spec.Cluster.Name == cluster
}

// deployedFrom reports whether helm runs the Addon's release, deployed from the template.
func deployedFrom(addon *v1.Addon, template string) bool {
	hs := addon.Status.AddonSourceStatus.HelmRepositoryStatus
	return addon.Status.Phase == v1.AddonRunning && hs != nil && hs.Template != nil && hs.Template.Name == template
}

// specTemplate is the AddonTemplate an Addon is to be deployed from.
func specTemplate(addon *v1.Addon) string {
	if h := addon.Spec.AddonSource.HelmRepository; h != nil && h.Template != nil {
		return h.Template.Name
	}
	return ""
}

// firstAddonEvent returns the position, among events, of the first Addon event that matches, or -1.
func firstAddonEvent(events []recorded, match func(*v1.Addon) bool) int {
	for i, ev := range events {
		if addon, ok := ev.obj.(*v1.Addon); ok && match(addon) {
			return i
		}
	}
	return -1
}

// creationOrder returns the services of a suite on a cluster in the order their Addons were created, and checks that
// each was created only once the Addons of the services it depends on were running.
func creationOrder(t *testing.T, events []recorded, suite, cluster string, dependsOn map[string][]string) []string {
	t.Helper()
	running := map[string]bool{}
	var created []string
	for _, ev := range events {
		addon, ok := ev.obj.(*v1.Addon)
		if !ok || addon.Labels[v1.AddonSuiteLabel] != suite || addon.Spec.Cluster == nil || addon.Spec.Cluster.Name != cluster {
			continue
		}
		svc := addon.Labels[v1.AddonServiceLabel]
		if ev.typ == watch.Added {
			created = append(created, svc)
			for _, dep := range dependsOn[svc] {
				if !running[dep] {
					t.Errorf("Addon %s was created before the Addon of %s, which it depends on, was running", addon.Name, dep)
				}
			}
		}
		if addon.Status.Phase == v1.AddonRunning {
			running[svc] = true
		}
	}
	return created
}

// sawService reports whether one of the suite statuses among events had the service on the cluster in the phase,
// with the message.
func sawService(events []recorded, suite, cluster, service string, phase v1.SuiteServicePhase, message string) bool {
	for _, ev := range events {
		s, ok := ev.obj.(*v1.AddonSuite)
		if !ok || s.Name != suite {
			continue
		}
		if ss := suiteService(s, cluster, service); ss != nil && ss.Phase == phase && ss.Message == message {
			return true
		}
	}
	return false
}
