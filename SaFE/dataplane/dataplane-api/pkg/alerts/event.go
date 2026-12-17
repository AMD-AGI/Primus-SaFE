/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package alerts

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"net/url"
	"sort"
	"strings"
	"time"

	amdv1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// Sources of an alert.
const (
	SourceMetric = "metric"
	SourceLog    = "log"
	SourceAgent  = "agent"
	// SourceSelf is the alert dataplane-api raises when there are more alerts than objects.
	SourceSelf = "dataplane-api"
)

const defaultSeverity = "warning"

// Entity labels: alerts from every source carry them the same way, so they can be grouped by what
// they are about.
const (
	labelNode          = "node"
	labelGPUID         = "gpu_id"
	labelRDMADev       = "rdma_dev"
	labelWorkload      = "workload"
	labelEntityScope   = "entity_scope"
	labelEntityMissing = "entity_missing"
)

// Column sizes of alert_events: a longer value is not stored.
const (
	maxNameLen     = 255
	maxSeverityLen = 20
)

// Event is one report of an alert, and the row of alert_events it is recorded in.
type Event struct {
	ID          int64
	AlertName   string
	Severity    string
	Status      string
	Source      string
	WorkloadID  string
	NodeName    string
	Fingerprint string
	Message     string
	Labels      map[string]string
	Annotations map[string]string
	FiredAt     time.Time
	ResolvedAt  *time.Time
	LastSeen    time.Time
	// EndsAt is, on a resolved report, when the sender says the alert ended; zero when it does not.
	EndsAt time.Time
}

func (ev *Event) firing() bool { return ev.Status == amdv1.AlertStateFiring }

// valid reports whether the event fits the columns of alert_events.
func (ev *Event) valid() bool {
	return ev.AlertName != "" && len(ev.AlertName) <= maxNameLen && len(ev.Severity) <= maxSeverityLen &&
		len(ev.NodeName) <= maxNameLen && len(ev.WorkloadID) <= maxNameLen
}

// fingerprintIgnoredLabels name the scrape pipeline or the alert itself rather than what the alert is
// about. Hashing them would tie an alert to its exporter: an exporter pod rescheduled under a new
// address would turn one alert into a new one each time, each left firing. pod, container and
// namespace stay in: for kube-state-metrics they are what the alert is about; a rule about an
// exporter's own pod drops them itself.
var fingerprintIgnoredLabels = map[string]bool{
	"instance": true, "endpoint": true, "job": true, "service": true, "prometheus": true,
	// alertname is hashed as the name; severity is often templated from the value and changes while
	// the condition holds.
	"alertname": true, "alertgroup": true, "managed_by": true, "severity": true, "exported_severity": true,
}

// fingerprint identifies the alert: its name, node, workload and the labels that are not in
// fingerprintIgnoredLabels. It is the one Robust's telemetry-gateway computes, so the rows it wrote
// to alert_events are the same alerts; a change to it needs a migration closing the firing rows.
func (ev *Event) fingerprint() string {
	h := sha256.New()
	for _, s := range []string{ev.AlertName, ev.NodeName, ev.WorkloadID} {
		_, _ = io.WriteString(h, s)
		h.Write([]byte{0})
	}
	keys := make([]string, 0, len(ev.Labels))
	for k := range ev.Labels {
		if !fingerprintIgnoredLabels[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		_, _ = io.WriteString(h, k)
		h.Write([]byte{'='})
		_, _ = io.WriteString(h, ev.Labels[k])
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// normalize gives every source's alerts the same entity labels before the fingerprint: node and
// workload both as fields and labels, entity_scope the finest of gpu, rdma, workload and node, and
// entity_missing=true on an alert about none of them. It drops NUL characters, which Postgres refuses
// in text and jsonb, so such a report is stored rather than refused at every resend. It is idempotent.
func (ev *Event) normalize() {
	ev.dropNUL()
	if ev.Labels == nil {
		ev.Labels = map[string]string{}
	}
	if ev.Severity == "" {
		ev.Severity = defaultSeverity
	}
	if ev.Labels[labelNode] == "" && ev.NodeName != "" {
		ev.Labels[labelNode] = ev.NodeName
	} else if ev.NodeName == "" {
		ev.NodeName = ev.Labels[labelNode]
	}
	if ev.Labels[labelWorkload] == "" && ev.WorkloadID != "" {
		ev.Labels[labelWorkload] = ev.WorkloadID
	} else if ev.WorkloadID == "" {
		ev.WorkloadID = ev.Labels[labelWorkload]
	}
	scope := ""
	switch {
	case ev.Labels[labelGPUID] != "":
		scope = "gpu"
	case ev.Labels[labelRDMADev] != "":
		scope = "rdma"
	case ev.Labels[labelWorkload] != "":
		scope = "workload"
	case ev.Labels[labelNode] != "":
		scope = "node"
	}
	if scope == "" {
		ev.Labels[labelEntityScope] = "none"
		ev.Labels[labelEntityMissing] = "true"
	} else {
		ev.Labels[labelEntityScope] = scope
		delete(ev.Labels, labelEntityMissing)
	}
}

// dropNUL drops the NUL characters of the event's text, before anything reaches the database with it.
func (ev *Event) dropNUL() {
	for _, s := range []*string{&ev.AlertName, &ev.Severity, &ev.NodeName, &ev.WorkloadID, &ev.Message} {
		*s = dropNUL(*s)
	}
	ev.Labels, ev.Annotations = dropNULs(ev.Labels), dropNULs(ev.Annotations)
}

func dropNUL(s string) string {
	if strings.IndexByte(s, 0) < 0 {
		return s
	}
	return strings.ReplaceAll(s, "\x00", "")
}

func dropNULs(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	clean := true
	for k, v := range m {
		if strings.IndexByte(k, 0) >= 0 || strings.IndexByte(v, 0) >= 0 {
			clean = false
			break
		}
	}
	if clean {
		return m
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[dropNUL(k)] = dropNUL(v)
	}
	return out
}

// nodeNameFromInstance is the node in a scrape target's instance label, or "" when it names none. A
// target scraped by host name is "<node>:<port>"; a pod target is "<pod ip>:<port>", which is no
// node, and an alert given it as its node could be matched to nothing. A URL target
// ("https://host:port/path") names its host.
func nodeNameFromInstance(instance string) string {
	host := instance
	if strings.Contains(instance, "://") {
		u, err := url.Parse(instance)
		if err != nil {
			return ""
		}
		host = u.Hostname()
	} else if h, _, err := net.SplitHostPort(instance); err == nil {
		host = h
	}
	if host == "" || net.ParseIP(host) != nil {
		return ""
	}
	return host
}

// joinMessage is the message of an alert from its summary and description annotations.
func joinMessage(annotations map[string]string) string {
	var parts []string
	for _, k := range []string{"summary", "description"} {
		if v := strings.TrimSpace(annotations[k]); v != "" {
			parts = append(parts, v)
		}
	}
	return strings.Join(parts, " — ")
}
