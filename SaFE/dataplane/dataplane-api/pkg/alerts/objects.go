/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package alerts

import (
	"context"
	"fmt"
	"sort"
	"time"
	"unicode/utf8"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/klog/v2"

	amdv1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	amdapply "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/applyconfiguration/amd/v1"
)

const (
	// FieldManager owns every field of the objects.
	FieldManager   = "dataplane-api"
	managedByLabel = "app.kubernetes.io/managed-by"

	// OverflowAlert is the alert raised while there are more alerts than MaxObjects.
	OverflowAlert = "DataplaneAlertObjectsOverflow"

	// maxTextBytes bounds the message and each annotation of an object; the whole text is in
	// alert_events.
	maxTextBytes = 4096
	// maxWriteRetries is how often a failed write is retried before the next sweep is left to it.
	maxWriteRetries = 5
)

// overflowEvent is the alert raised while there are more alerts than objects.
func (m *Module) overflowEvent() *Event {
	ev := &Event{
		AlertName: OverflowAlert,
		Severity:  defaultSeverity,
		Status:    amdv1.AlertStateFiring,
		Source:    SourceSelf,
		Message: fmt.Sprintf("More than %d alerts are firing or resolved in the last %s; the rest have no Alert object and are only in alert_events.",
			m.cfg.MaxObjects, m.cfg.ResolvedTTL),
		Labels:  map[string]string{"alertname": OverflowAlert, "source": SourceSelf},
		FiredAt: m.now(),
	}
	ev.normalize()
	ev.Fingerprint = ev.fingerprint()
	return ev
}

// processNext writes the object of one alert that changed; false once the queue is shut down.
func (m *Module) processNext(ctx context.Context) bool {
	fp, quit := m.queue.Get()
	if quit {
		return false
	}
	defer m.queue.Done(fp)
	if err := m.sync(ctx, fp); err != nil {
		if m.queue.NumRequeues(fp) < maxWriteRetries {
			m.queue.AddRateLimited(fp)
			return true
		}
		klog.Warningf("[alerts] write the object of %s: %v; the next sweep tries again", fp, err)
	}
	m.queue.Forget(fp)
	return true
}

// sync writes the object of the alert with the fingerprint from its row. A new object is not
// created once there are MaxObjects; the sweep raises the overflow alert.
func (m *Module) sync(ctx context.Context, fp string) error {
	rec, err := m.store.record(ctx, fp)
	if err != nil {
		return err
	}
	name := amdv1.AlertName(fp)
	existing, _ := m.lister.Get(name)
	if rec == nil || !m.wanted(rec) {
		if existing == nil {
			return nil
		}
		return m.delete(ctx, name)
	}
	if overflow := amdv1.AlertName(m.overflowEvent().Fingerprint); existing == nil && name != overflow {
		all, _ := m.lister.List(labels.Everything())
		n := len(all)
		if _, err := m.lister.Get(overflow); err == nil {
			n--
		}
		if n >= m.cfg.MaxObjects {
			return nil
		}
	}
	workloads, err := m.store.workloads(ctx, workloadUIDs([]*record{rec}))
	if err != nil {
		return err
	}
	return m.applyIfChanged(ctx, existing, m.object(rec, workloads))
}

// wanted reports whether an alert has an object: it fires, or resolved within ResolvedTTL.
func (m *Module) wanted(r *record) bool {
	if r.firing() {
		return true
	}
	return r.ResolvedAt != nil && m.now().Sub(*r.ResolvedAt) < m.cfg.ResolvedTTL
}

// reconcile brings the objects in line with alert_events: one per alert firing or resolved within
// ResolvedTTL, at most MaxObjects of them, firing ones and the more severe first; the others are
// deleted. Beyond MaxObjects the overflow alert fires, with an object of its own besides, and
// resolves once there are no more.
func (m *Module) reconcile(ctx context.Context) error {
	records, err := m.store.current(ctx, m.cfg.ResolvedTTL)
	if err != nil {
		return err
	}
	if records, err = m.raiseOverflow(ctx, records); err != nil {
		return err
	}
	sortRecords(records)
	limit := m.cfg.MaxObjects
	if len(records) > 0 && records[0].Source == SourceSelf {
		limit++
	}
	if len(records) > limit {
		records = records[:limit]
	}
	workloads, err := m.store.workloads(ctx, workloadUIDs(records))
	if err != nil {
		return err
	}
	existing, err := m.lister.List(labels.Everything())
	if err != nil {
		return err
	}
	byName := make(map[string]*amdv1.Alert, len(existing))
	for _, obj := range existing {
		byName[obj.Name] = obj
	}
	var failed int
	states := map[string]int{amdv1.AlertStateFiring: 0, amdv1.AlertStateResolved: 0}
	for _, rec := range records {
		obj := m.object(rec, workloads)
		if err := m.applyIfChanged(ctx, byName[obj.Name], obj); err != nil {
			failed++
			klog.Warningf("[alerts] apply %s: %v", obj.Name, err)
		}
		delete(byName, obj.Name)
		states[obj.Status.State]++
	}
	for name := range byName {
		if err := m.delete(ctx, name); err != nil {
			failed++
			klog.Warningf("[alerts] delete %s: %v", name, err)
		}
	}
	for state, n := range states {
		m.metrics.objects.WithLabelValues(state).Set(float64(n))
	}
	if failed > 0 {
		return fmt.Errorf("%d object writes failed", failed)
	}
	return nil
}

// raiseOverflow fires the overflow alert while records, without it, are more than MaxObjects, and
// resolves it otherwise. It returns records with the overflow alert as it now is.
func (m *Module) raiseOverflow(ctx context.Context, records []*record) ([]*record, error) {
	ev := m.overflowEvent()
	others := records[:0:0]
	var self *record
	for _, r := range records {
		if r.Fingerprint == ev.Fingerprint {
			self = r
		} else {
			others = append(others, r)
		}
	}
	overflow := len(others) > m.cfg.MaxObjects
	if overflow {
		m.metrics.overflow.Set(1)
	} else {
		m.metrics.overflow.Set(0)
	}
	firing := self != nil && self.firing()
	switch {
	case overflow:
		if !firing {
			klog.Warningf("[alerts] more than %d alerts: the rest are only in alert_events", m.cfg.MaxObjects)
		}
		if _, err := m.store.fire(ctx, ev); err != nil {
			return nil, err
		}
	case firing:
		if _, err := m.store.resolve(ctx, ev.Fingerprint); err != nil {
			return nil, err
		}
	default:
		if self != nil {
			others = append(others, self)
		}
		return others, nil
	}
	r, err := m.store.record(ctx, ev.Fingerprint)
	if err != nil {
		return nil, err
	}
	if r != nil && m.wanted(r) {
		others = append(others, r)
	}
	return others, nil
}

// sortRecords orders the alerts by which keep an object first: dataplane-api's own, then firing
// before resolved, the more severe first, and the older first so the objects already written stay.
func sortRecords(records []*record) {
	sort.SliceStable(records, func(i, j int) bool {
		a, b := records[i], records[j]
		if (a.Source == SourceSelf) != (b.Source == SourceSelf) {
			return a.Source == SourceSelf
		}
		if a.firing() != b.firing() {
			return a.firing()
		}
		if ra, rb := severityRank(a.Severity), severityRank(b.Severity); ra != rb {
			return ra > rb
		}
		if !a.FiredAt.Equal(b.FiredAt) {
			return a.FiredAt.Before(b.FiredAt)
		}
		return a.Fingerprint < b.Fingerprint
	})
}

func severityRank(s string) int {
	switch s {
	case "critical":
		return 2
	case "warning":
		return 1
	default:
		return 0
	}
}

func workloadUIDs(records []*record) []string {
	seen := map[string]bool{}
	var out []string
	for _, r := range records {
		if r.WorkloadID != "" && !seen[r.WorkloadID] {
			seen[r.WorkloadID] = true
			out = append(out, r.WorkloadID)
		}
	}
	return out
}

// object is the Alert object of an alert. Its times are whole seconds, as the object stores them, so
// an object compares equal to the one built from the same row.
func (m *Module) object(r *record, workloads map[string]workloadRef) *amdv1.Alert {
	objLabels := map[string]string{managedByLabel: FieldManager}
	if validLabelValue(r.AlertName) {
		objLabels[amdv1.AlertRuleLabel] = r.AlertName
	}
	if validLabelValue(r.Severity) {
		objLabels[amdv1.AlertSeverityLabel] = r.Severity
	}
	starts := r.FiredAt.UTC().Truncate(time.Second)
	seen := r.LastSeen.UTC().Truncate(m.cfg.SeenInterval)
	if seen.Before(starts) {
		seen = starts
	}
	status := amdv1.AlertStatus{
		Fingerprint: r.Fingerprint,
		State:       amdv1.AlertStateFiring,
		Rule:        r.AlertName,
		Severity:    r.Severity,
		Source:      r.Source,
		Subject:     subject(r, workloads),
		Labels:      r.Labels,
		Annotations: truncateValues(r.Annotations),
		Message:     truncate(r.Message),
		StartsAt:    metav1.NewTime(starts),
		LastSeenAt:  metav1.NewTime(seen),
		Count:       r.count,
	}
	if !r.firing() {
		status.State = amdv1.AlertStateResolved
		if r.ResolvedAt != nil {
			ends := metav1.NewTime(r.ResolvedAt.UTC().Truncate(time.Second))
			status.EndsAt = &ends
		}
	}
	return &amdv1.Alert{
		ObjectMeta: metav1.ObjectMeta{Name: amdv1.AlertName(r.Fingerprint), Namespace: m.cfg.Namespace, Labels: objLabels},
		Status:     status,
	}
}

// subject is what an alert is about: its workload, else its node, else the cluster. A workload is
// named as the workload table knows it, by its SaFE identity for a SaFE Workload.
func subject(r *record, workloads map[string]workloadRef) amdv1.AlertSubject {
	switch {
	case r.WorkloadID != "":
		s := amdv1.AlertSubject{Kind: amdv1.AlertSubjectWorkload, Node: r.NodeName}
		w, ok := workloads[r.WorkloadID]
		switch {
		case !ok:
			s.UID = r.WorkloadID
			s.Namespace = r.Labels["workload_namespace"]
			if s.Namespace == "" {
				s.Namespace = r.Labels["namespace"]
			}
		case w.safe:
			s.SafeUID, s.ID, s.UID, s.Namespace = r.WorkloadID, w.name, w.child, w.namespace
		default:
			s.UID, s.Name, s.Namespace = r.WorkloadID, w.name, w.namespace
		}
		return s
	case r.NodeName != "":
		return amdv1.AlertSubject{Kind: amdv1.AlertSubjectNode, Name: r.NodeName, Node: r.NodeName}
	default:
		return amdv1.AlertSubject{Kind: amdv1.AlertSubjectCluster}
	}
}

func truncate(s string) string {
	if len(s) <= maxTextBytes {
		return s
	}
	s = s[:maxTextBytes]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

func truncateValues(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = truncate(v)
	}
	return out
}

func validLabelValue(v string) bool {
	return v != "" && len(validation.IsValidLabelValue(v)) == 0
}

// applyIfChanged writes obj unless existing already is it.
func (m *Module) applyIfChanged(ctx context.Context, existing, obj *amdv1.Alert) error {
	if existing != nil && apiequality.Semantic.DeepEqual(existing.Labels, obj.Labels) &&
		apiequality.Semantic.DeepEqual(existing.Status, obj.Status) {
		return nil
	}
	_, err := m.amd.AmdV1().Alerts(obj.Namespace).Apply(ctx, applyConfiguration(obj),
		metav1.ApplyOptions{FieldManager: FieldManager, Force: true})
	m.countWrite("apply", err)
	return err
}

func (m *Module) delete(ctx context.Context, name string) error {
	err := m.amd.AmdV1().Alerts(m.cfg.Namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		err = nil
	}
	m.countWrite("delete", err)
	return err
}

func (m *Module) countWrite(op string, err error) {
	result := "ok"
	if err != nil {
		result = "error"
	}
	m.metrics.objectWrites.WithLabelValues(op, result).Inc()
}

// applyConfiguration is obj as one apply: every field the module writes, so a field left out is
// removed.
func applyConfiguration(obj *amdv1.Alert) *amdapply.AlertApplyConfiguration {
	st := obj.Status
	subject := amdapply.AlertSubject().WithKind(st.Subject.Kind)
	for _, f := range []struct {
		value string
		set   func(string) *amdapply.AlertSubjectApplyConfiguration
	}{
		{st.Subject.Name, subject.WithName}, {st.Subject.Node, subject.WithNode}, {st.Subject.SafeUID, subject.WithSafeUID},
		{st.Subject.ID, subject.WithID}, {st.Subject.UID, subject.WithUID}, {st.Subject.Namespace, subject.WithNamespace},
	} {
		if f.value != "" {
			f.set(f.value)
		}
	}
	status := amdapply.AlertStatus().WithFingerprint(st.Fingerprint).WithState(st.State).WithRule(st.Rule).
		WithSeverity(st.Severity).WithSource(st.Source).WithSubject(subject).WithStartsAt(st.StartsAt).
		WithLastSeenAt(st.LastSeenAt).WithCount(st.Count)
	if len(st.Labels) > 0 {
		status.WithLabels(st.Labels)
	}
	if len(st.Annotations) > 0 {
		status.WithAnnotations(st.Annotations)
	}
	if st.Message != "" {
		status.WithMessage(st.Message)
	}
	if st.EndsAt != nil {
		status.WithEndsAt(*st.EndsAt)
	}
	return amdapply.Alert(obj.Name, obj.Namespace).WithLabels(obj.Labels).WithStatus(status)
}
