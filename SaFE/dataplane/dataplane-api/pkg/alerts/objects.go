/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package alerts

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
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

	// maxTextBytes bounds the message and each label and annotation value of an object and of its row,
	// maxKeyBytes each key (a label name's longest), and maxMapEntries and maxMapBytes the labels and
	// the annotations: with MaxObjects of 2000, the rows a sweep reads and the objects the informer
	// keeps are under 80 MiB each.
	maxTextBytes  = 4096
	maxKeyBytes   = 253
	maxMapEntries = 64
	maxMapBytes   = 16 << 10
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
		m.storeFailed(err)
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
	// The objects are listed before the rows are read: an alert that gets its object in between is in
	// the rows, and is not taken for one whose object should go.
	existing, err := m.lister.List(labels.Everything())
	if err != nil {
		return err
	}
	// The overflow alert's row, MaxObjects others and one more, which tells an overflow.
	records, err := m.store.current(ctx, m.cfg.ResolvedTTL, m.cfg.MaxObjects+2)
	if err != nil {
		m.storeFailed(err)
		return err
	}
	if records, err = m.raiseOverflow(ctx, records); err != nil {
		m.storeFailed(err)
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
		m.storeFailed(err)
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
		name, current := obj.Name, byName[obj.Name]
		delete(byName, name)
		if current != nil && objectIs(current, obj) {
			states[obj.Status.State]++
			continue
		}
		// The rows were read at the start of the sweep, and a report may have changed this one since:
		// the object is written from the row as it is now, as the workers write it.
		fresh, err := m.store.record(ctx, rec.Fingerprint)
		if err != nil {
			m.storeFailed(err)
			failed++
			klog.Warningf("[alerts] read %s: %v", rec.Fingerprint, err)
			continue
		}
		if fresh == nil || !m.wanted(fresh) {
			byName[name] = current
			continue
		}
		obj = m.object(fresh, workloads)
		if err := m.applyIfChanged(ctx, current, obj); err != nil {
			failed++
			klog.Warningf("[alerts] apply %s: %v", name, err)
		}
		states[obj.Status.State]++
	}
	for name, obj := range byName {
		if obj == nil {
			continue
		}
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
		// A row of another source with the overflow alert's fingerprint, written before the intake
		// refused that name, keeps it from firing; the objects are still written.
		_, err := m.store.fire(ctx, ev)
		if errors.Is(err, errRejected) {
			klog.Warningf("[alerts] the overflow alert's fingerprint fires from another source: %v", err)
			if self != nil {
				others = append(others, self)
			}
			return others, nil
		}
		if err != nil {
			return nil, err
		}
	case firing:
		if _, err := m.store.resolve(ctx, ev.Fingerprint, SourceSelf, time.Time{}, 0); err != nil {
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
// before resolved, the more severe first, and the earlier recorded first, by row, so the objects
// already written stay; not by startsAt, which the sender sets.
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
		if a.ID != b.ID {
			return a.ID < b.ID
		}
		return a.Fingerprint < b.Fingerprint
	})
}

func severityRank(s string) int {
	switch strings.ToLower(s) {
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
		Labels:      boundMap(r.Labels),
		Annotations: boundMap(r.Annotations),
		Message:     truncate(r.Message),
		StartsAt:    metav1.NewTime(starts),
		LastSeenAt:  metav1.NewTime(seen),
		Count:       r.count,
		FiringID:    r.ID,
	}
	if !r.firing() {
		status.State = amdv1.AlertStateResolved
		if m.stale(r) {
			objLabels[amdv1.AlertStaleLabel] = "true"
		}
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

// stale reports whether a resolved alert ended because its source stopped reporting it: resolveStale resolves an alert
// only once it has gone unreported for StaleAfter, and a resolved the source reports comes within that time of the
// last firing one, or, after a stale end, sets last_seen as well. A log rule's alert always ends so, once its lines stop: that is how it
// resolves, not a source gone quiet.
func (m *Module) stale(r *record) bool {
	return r.Source != SourceLog && r.ResolvedAt != nil && r.ResolvedAt.Sub(r.LastSeen) > m.cfg.StaleAfter
}

// subject is what an alert is about: its workload, else its node, else its workspace, else the cluster. A workload is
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
			s.SafeUID, s.ID, s.Name, s.UID, s.Namespace = r.WorkloadID, w.name, w.name, w.child, w.namespace
		default:
			s.UID, s.Name, s.Namespace = r.WorkloadID, w.name, w.namespace
		}
		return s
	case r.NodeName != "":
		return amdv1.AlertSubject{Kind: amdv1.AlertSubjectNode, Name: r.NodeName, Node: r.NodeName}
	case r.Labels["workspace"] != "":
		return amdv1.AlertSubject{Kind: amdv1.AlertSubjectWorkspace, Name: r.Labels["workspace"]}
	default:
		return amdv1.AlertSubject{Kind: amdv1.AlertSubjectCluster}
	}
}

func truncate(s string) string { return truncateTo(s, maxTextBytes) }

// truncateTo cuts s to at most n bytes, on a rune boundary.
func truncateTo(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// boundMap is a map of labels or annotations as an object holds it: the first entries by key, at most
// maxMapEntries of them and maxMapBytes in all, each key truncated to maxKeyBytes and each value to
// maxTextBytes, so a large report cannot make its object too big to write, even with every byte
// escaped six-fold in JSON. The intake stores a report's maps so bounded.
func boundMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]string, min(len(keys), maxMapEntries))
	total := 0
	for _, k := range keys {
		key, value := truncateTo(k, maxKeyBytes), truncate(m[k])
		if len(out) == maxMapEntries || total+len(key)+len(value) > maxMapBytes {
			break
		}
		out[key] = value
		total += len(key) + len(value)
	}
	return out
}

func validLabelValue(v string) bool {
	return v != "" && len(validation.IsValidLabelValue(v)) == 0
}

// objectIs reports whether existing already is obj. The annotations and the message move with
// lastSeenAt, as a rule may template them from its value, which changes at every report: while
// lastSeenAt stays, they are taken as written, so the object is not applied again at every sweep.
func objectIs(existing, obj *amdv1.Alert) bool {
	if !apiequality.Semantic.DeepEqual(existing.Labels, obj.Labels) {
		return false
	}
	st := existing.Status
	if st.LastSeenAt.Equal(&obj.Status.LastSeenAt) {
		st.Annotations, st.Message = obj.Status.Annotations, obj.Status.Message
	}
	return apiequality.Semantic.DeepEqual(st, obj.Status)
}

// errNameTaken refuses to write an alert over the object of another whose fingerprint starts with
// the same 16 hex digits, the part the name holds.
var errNameTaken = errors.New("the object's name is another alert's")

// applyIfChanged writes obj unless existing already is it, or is another alert's.
func (m *Module) applyIfChanged(ctx context.Context, existing, obj *amdv1.Alert) error {
	if existing != nil && objectIs(existing, obj) {
		return nil
	}
	if existing != nil && existing.Status.Fingerprint != "" && existing.Status.Fingerprint != obj.Status.Fingerprint {
		return fmt.Errorf("%w: %s holds %s, not %s", errNameTaken, obj.Name, existing.Status.Fingerprint, obj.Status.Fingerprint)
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
		WithLastSeenAt(st.LastSeenAt).WithCount(st.Count).WithFiringID(st.FiringID)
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
