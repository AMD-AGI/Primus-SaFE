/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pkg

import (
	"fmt"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/alerts"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/api"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/logrules"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/statistics"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/store"
)

// Config is the YAML configuration of dataplane-api.
type Config struct {
	Server          ServerConfig          `yaml:"server"`
	Postgres        PostgresConfig        `yaml:"postgres"`
	OpenSearch      OpenSearchConfig      `yaml:"opensearch"`
	VictoriaMetrics VictoriaMetricsConfig `yaml:"victoriametrics"`
	// Retention is how long each data class is kept, as GET /retention reports it: metrics,
	// container_logs, kernel_logs, service_logs, process_logs, k8s_events, workload_records. Empty
	// is kept until deleted.
	Retention  map[string]Duration `yaml:"retention"`
	Readiness  ReadinessConfig     `yaml:"readiness"`
	Statistics StatisticsConfig    `yaml:"statistics"`
	Alerts     AlertsConfig        `yaml:"alerts"`
	LogRules   LogRulesConfig      `yaml:"log_rules"`
}

// LogRulesConfig configures the log rule module, which runs with the alerts module: it reports into
// it, takes container log lines on its intake listener and reads its ConfigMap in its namespace.
type LogRulesConfig struct {
	Enabled        bool     `yaml:"enabled"`
	ConfigMap      string   `yaml:"configmap"`
	ReloadInterval Duration `yaml:"reload_interval"`
	Interval       Duration `yaml:"interval"`
	FlushInterval  Duration `yaml:"flush_interval"`
	MaxEventRows   int      `yaml:"max_event_rows"`
	MaxGroups      int      `yaml:"max_groups"`
	MaxBodyBytes   int64    `yaml:"max_body_bytes"`
}

// moduleConfig is the log rule module's configuration: the defaults with what is set here.
func (c LogRulesConfig) moduleConfig(namespace string) logrules.Config {
	out := logrules.DefaultConfig()
	out.Namespace = namespace
	setString(&out.ConfigMap, c.ConfigMap)
	for dst, d := range map[*time.Duration]Duration{
		&out.ReloadInterval: c.ReloadInterval, &out.Interval: c.Interval, &out.FlushInterval: c.FlushInterval,
	} {
		if d > 0 {
			*dst = d.D()
		}
	}
	for dst, n := range map[*int]int{&out.MaxEventRows: c.MaxEventRows, &out.MaxGroups: c.MaxGroups} {
		if n > 0 {
			*dst = n
		}
	}
	if c.MaxBodyBytes > 0 {
		out.MaxBodyBytes = c.MaxBodyBytes
	}
	return out
}

// AlertsConfig configures the alerts module, which every replica runs: the intake, alert_events
// and the Alert objects.
type AlertsConfig struct {
	Enabled bool `yaml:"enabled"`
	// IntakePort serves the intake routes alone, for the Service dataplane-alert-intake.
	IntakePort int `yaml:"intake_port"`
	// Namespace holds the Alert objects; empty is the pod's namespace, from POD_NAMESPACE.
	Namespace     string   `yaml:"namespace"`
	StaleAfter    Duration `yaml:"stale_after"`
	SweepInterval Duration `yaml:"sweep_interval"`
	SeenInterval  Duration `yaml:"seen_interval"`
	ResolvedTTL   Duration `yaml:"resolved_ttl"`
	MaxObjects    int      `yaml:"max_objects"`
	// Retention is how long alert_events keeps the alerts that ended.
	Retention    Duration `yaml:"retention"`
	MaxBodyBytes int64    `yaml:"max_body_bytes"`
	WriteWorkers int      `yaml:"write_workers"`
	// AgentToken is a literal or a "${ENV}" placeholder; empty closes POST /api/v1/alerts/agent.
	AgentToken string `yaml:"agent_token"`
	// KubeQPS and KubeBurst bound the module's requests to the kube-apiserver.
	KubeQPS      float32 `yaml:"kube_qps"`
	KubeBurst    int     `yaml:"kube_burst"`
	MaxOpenConns int     `yaml:"max_open_conns"`
	// MaxInFlight bounds the intake requests served at once; one more is answered 503. Each holds up to
	// max_body_bytes and records its alerts on the module's pool, under server.request_timeout.
	MaxInFlight int `yaml:"max_in_flight"`
}

// moduleConfig is the alerts module's configuration: the defaults with what is set here. A value that
// is set, negative ones included, goes to Validate; 0 cannot be told from absent and keeps the default.
func (c AlertsConfig) moduleConfig() alerts.Config {
	out := alerts.DefaultConfig()
	out.Namespace = c.Namespace
	if out.Namespace == "" {
		out.Namespace = os.Getenv("POD_NAMESPACE")
	}
	out.AgentToken = strings.TrimSpace(resolveEnv(c.AgentToken))
	for dst, d := range map[*time.Duration]Duration{
		&out.StaleAfter: c.StaleAfter, &out.SweepInterval: c.SweepInterval, &out.SeenInterval: c.SeenInterval,
		&out.ResolvedTTL: c.ResolvedTTL, &out.Retention: c.Retention,
	} {
		if d != 0 {
			*dst = d.D()
		}
	}
	for dst, n := range map[*int]int{&out.MaxObjects: c.MaxObjects, &out.WriteWorkers: c.WriteWorkers} {
		if n != 0 {
			*dst = n
		}
	}
	if c.MaxBodyBytes != 0 {
		out.MaxBodyBytes = c.MaxBodyBytes
	}
	return out
}

// StatisticsConfig configures the statistics module, which runs on the replica holding its Lease.
type StatisticsConfig struct {
	Enabled bool `yaml:"enabled"`
	// Namespace holds the Lease, the GPUUtilization objects and the windows ConfigMap; empty is
	// the pod's namespace, from POD_NAMESPACE.
	Namespace          string   `yaml:"namespace"`
	LeaseName          string   `yaml:"lease_name"`
	WindowsConfigMap   string   `yaml:"windows_configmap"`
	Interval           Duration `yaml:"interval"`
	ObjectInterval     Duration `yaml:"object_interval"`
	SlowObjectInterval Duration `yaml:"slow_object_interval"`
	SlowAbove          int      `yaml:"slow_above"`
	DeleteAfter        Duration `yaml:"delete_after"`
	MaxBackfill        Duration `yaml:"max_backfill"`
	EmptyHourAlert     int      `yaml:"empty_hour_alert"`
	WriteConcurrency   int      `yaml:"write_concurrency"`
	// KubeQPS and KubeBurst bound the module's requests to the kube-apiserver.
	KubeQPS            float32 `yaml:"kube_qps"`
	KubeBurst          int     `yaml:"kube_burst"`
	MaxOpenConns       int     `yaml:"max_open_conns"`
	WorkspaceNodeLabel string  `yaml:"workspace_node_label"`
	Metrics            struct {
		GPUUtilization         string `yaml:"gpu_utilization"`
		WorkloadGPUUtilization string `yaml:"workload_gpu_utilization"`
		Window                 string `yaml:"window"`
		NodeLabel              string `yaml:"node_label"`
		GPULabel               string `yaml:"gpu_label"`
		WorkloadUIDLabel       string `yaml:"workload_uid_label"`
		WorkloadNamespaceLabel string `yaml:"workload_namespace_label"`
	} `yaml:"metrics"`
}

// moduleConfig is the statistics module's configuration: the defaults with what is set here.
func (c StatisticsConfig) moduleConfig() statistics.Config {
	out := statistics.DefaultConfig()
	out.Namespace = c.Namespace
	if out.Namespace == "" {
		out.Namespace = os.Getenv("POD_NAMESPACE")
	}
	out.Identity = os.Getenv("POD_NAME")
	if out.Identity == "" {
		out.Identity, _ = os.Hostname()
	}
	setString(&out.LeaseName, c.LeaseName)
	setString(&out.WindowsConfigMap, c.WindowsConfigMap)
	setString(&out.WorkspaceNodeLabel, c.WorkspaceNodeLabel)
	for dst, d := range map[*time.Duration]Duration{
		&out.Interval: c.Interval, &out.ObjectInterval: c.ObjectInterval, &out.SlowObjectInterval: c.SlowObjectInterval,
		&out.DeleteAfter: c.DeleteAfter, &out.MaxBackfill: c.MaxBackfill,
	} {
		if d > 0 {
			*dst = d.D()
		}
	}
	for dst, n := range map[*int]int{&out.SlowAbove: c.SlowAbove, &out.EmptyHourAlert: c.EmptyHourAlert, &out.WriteConcurrency: c.WriteConcurrency} {
		if n > 0 {
			*dst = n
		}
	}
	m := &out.Metrics
	setString(&m.GPUUtilization, c.Metrics.GPUUtilization)
	setString(&m.WorkloadGPUUtilization, c.Metrics.WorkloadGPUUtilization)
	setString(&m.Window, c.Metrics.Window)
	setString(&m.NodeLabel, c.Metrics.NodeLabel)
	setString(&m.GPULabel, c.Metrics.GPULabel)
	setString(&m.WorkloadUIDLabel, c.Metrics.WorkloadUIDLabel)
	setString(&m.WorkloadNamespaceLabel, c.Metrics.WorkloadNamespaceLabel)
	return out
}

func setString(dst *string, v string) {
	if v = strings.TrimSpace(v); v != "" {
		*dst = v
	}
}

// Duration is a duration as PromQL writes one ("25s", "30d") or a number of seconds.
type Duration time.Duration

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	var s string
	if err := n.Decode(&s); err != nil {
		return err
	}
	if strings.TrimSpace(s) == "" {
		*d = 0
		return nil
	}
	v, err := api.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

func (d Duration) D() time.Duration { return time.Duration(d) }

type ServerConfig struct {
	Port int `yaml:"port"`
	// PrometheusPort serves the Prometheus routes alone, for a Service a metrics-only credential may
	// reach. None when 0.
	PrometheusPort int `yaml:"prometheus_port"`
	// RequestTimeout bounds a request, all its store calls together. It must stay below
	// WriteTimeout, or a slow request's 503 never reaches the caller.
	RequestTimeout Duration `yaml:"request_timeout"`
	ReadTimeout    Duration `yaml:"read_timeout"`
	WriteTimeout   Duration `yaml:"write_timeout"`
	MaxBodyBytes   int64    `yaml:"max_body_bytes"`
	// MaxInFlight bounds the /dataplane/v1 requests served at once, whoever sends them; one more
	// is answered 429. Callers are limited one by one by the kube-apiserver in front.
	MaxInFlight int `yaml:"max_in_flight"`
}

type PostgresConfig struct {
	Host string `yaml:"host"`
	Port int    `yaml:"port"`
	User string `yaml:"user"`
	// Password is a literal or a "${ENV}" placeholder, e.g. "${DB_PASSWORD}".
	Password     string   `yaml:"password"`
	DBName       string   `yaml:"dbname"`
	SSLMode      string   `yaml:"sslmode"`
	MaxOpenConns int      `yaml:"max_open_conns"`
	MaxIdleConns int      `yaml:"max_idle_conns"`
	Timeout      Duration `yaml:"timeout"`
}

// DSN quotes every value, so a password with a space, a quote or a backslash, as PGO may generate,
// stays one value. Sessions are read-only: the read interface never writes.
func (d PostgresConfig) DSN() string {
	return d.dsn("dataplane-api") + " default_transaction_read_only=" + dsnValue("on")
}

// WritableDSN is the statistics module's: the same database, sessions that may write.
func (d PostgresConfig) WritableDSN() string {
	return d.dsn("dataplane-api-statistics")
}

// AlertsDSN is the alerts module's: the same database, sessions that may write.
func (d PostgresConfig) AlertsDSN() string {
	return d.dsn("dataplane-api-alerts")
}

func (d PostgresConfig) dsn(application string) string {
	return fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s sslmode=%s application_name=%s",
		dsnValue(d.Host), d.Port, dsnValue(d.User), dsnValue(resolveEnv(d.Password)), dsnValue(d.DBName),
		dsnValue(d.SSLMode), dsnValue(application))
}

var dsnEscaper = strings.NewReplacer(`\`, `\\`, `'`, `\'`)

func dsnValue(v string) string {
	return "'" + dsnEscaper.Replace(v) + "'"
}

type OpenSearchConfig struct {
	URL string `yaml:"url"`
	// Username and Password are literals or "${ENV}" placeholders.
	Username string `yaml:"username"`
	Password string `yaml:"password"`
	// CAFile verifies the cluster's certificate, e.g. the ca.crt of the operator's <cluster>-http-cert.
	CAFile             string   `yaml:"ca_file"`
	InsecureSkipVerify bool     `yaml:"insecure_skip_verify"`
	Timeout            Duration `yaml:"timeout"`
	// MaxResponseBytes bounds a search answer; a larger one is answered 413 result_too_large.
	MaxResponseBytes int64 `yaml:"max_response_bytes"`
	// DateFormat is the day suffix of the daily indices, as a Go time layout.
	DateFormat string `yaml:"date_format"`
	// Indices maps each kind of POST /logs/search to its daily indices.
	Indices map[string]LogIndexConfig `yaml:"indices"`
}

type LogIndexConfig struct {
	Prefix string `yaml:"prefix"`
	// MaxRange is the longest range one search reads, counted back from its end.
	MaxRange Duration `yaml:"max_range"`
}

type VictoriaMetricsConfig struct {
	// URL is vmselect's Prometheus API, with the select path of the tenant.
	URL     string   `yaml:"url"`
	Timeout Duration `yaml:"timeout"`
}

type ReadinessConfig struct {
	// RequiredStores fail /readyz while one of them does not answer.
	RequiredStores []string `yaml:"required_stores"`
}

// resolveEnv expands a "${ENV}" placeholder, so a secret can come from a mounted Secret.
func resolveEnv(v string) string {
	t := strings.TrimSpace(v)
	if strings.HasPrefix(t, "${") && strings.HasSuffix(t, "}") {
		return os.Getenv(t[2 : len(t)-1])
	}
	return v
}

func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	cfg := DefaultConfig()
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}
	return cfg, nil
}

const defaultStoreTimeout = Duration(25 * time.Second)

func DefaultConfig() *Config {
	day := Duration(24 * time.Hour)
	return &Config{
		Server: ServerConfig{
			Port:           8080,
			RequestTimeout: Duration(28 * time.Second),
			ReadTimeout:    Duration(30 * time.Second),
			WriteTimeout:   Duration(40 * time.Second),
			MaxBodyBytes:   1 << 20,
			MaxInFlight:    api.DefaultMaxInFlight,
		},
		Postgres: PostgresConfig{
			Host:         "localhost",
			Port:         5432,
			User:         "robust",
			Password:     "${DB_PASSWORD}",
			DBName:       "robust",
			SSLMode:      "require",
			MaxOpenConns: 10,
			MaxIdleConns: 3,
			Timeout:      defaultStoreTimeout,
		},
		OpenSearch: OpenSearchConfig{
			Username:         "${OPENSEARCH_USERNAME}",
			Password:         "${OPENSEARCH_PASSWORD}",
			Timeout:          defaultStoreTimeout,
			MaxResponseBytes: store.DefaultMaxSearchBytes,
			DateFormat:       api.DefaultIndexDateFormat,
			Indices: map[string]LogIndexConfig{
				api.LogKindContainer: {Prefix: "node-", MaxRange: 30 * day},
				api.LogKindKernel:    {Prefix: "dmesg-", MaxRange: 30 * day},
				api.LogKindEvent:     {Prefix: "k8s-event-", MaxRange: 30 * day},
				api.LogKindService:   {Prefix: "service-", MaxRange: 30 * day},
				api.LogKindProcess:   {Prefix: "process-events-", MaxRange: 14 * day},
			},
		},
		VictoriaMetrics: VictoriaMetricsConfig{Timeout: defaultStoreTimeout},
		Retention: map[string]Duration{
			api.ClassMetrics:         30 * day,
			api.ClassContainerLogs:   30 * day,
			api.ClassKernelLogs:      30 * day,
			api.ClassServiceLogs:     30 * day,
			api.ClassProcessLogs:     14 * day,
			api.ClassK8sEvents:       30 * day,
			api.ClassWorkloadRecords: 0,
		},
		Statistics: StatisticsConfig{KubeQPS: 20, KubeBurst: 40, MaxOpenConns: 4},
		Alerts: AlertsConfig{IntakePort: 8082, AgentToken: "${ALERT_AGENT_TOKEN}", KubeQPS: 10, KubeBurst: 20,
			MaxOpenConns: 4, MaxInFlight: 8},
	}
}

var knownClasses = map[string]bool{
	api.ClassMetrics: true, api.ClassContainerLogs: true, api.ClassKernelLogs: true, api.ClassServiceLogs: true,
	api.ClassProcessLogs: true, api.ClassK8sEvents: true, api.ClassWorkloadRecords: true,
}

// Validate rejects a configuration the service would misread at run time.
func (c *Config) Validate() error {
	if c.Server.Port <= 0 || c.Server.Port > 65535 {
		return fmt.Errorf("server.port %d is not a port", c.Server.Port)
	}
	if c.Server.MaxInFlight <= 0 {
		return fmt.Errorf("server.max_in_flight must be positive")
	}
	if p := c.Server.PrometheusPort; p < 0 || p > 65535 || p == c.Server.Port {
		return fmt.Errorf("server.prometheus_port %d is not a port other than server.port", p)
	}
	if c.Server.RequestTimeout <= 0 || (c.Server.WriteTimeout > 0 && c.Server.RequestTimeout >= c.Server.WriteTimeout) {
		return fmt.Errorf("server.request_timeout %s must be positive and below server.write_timeout %s",
			c.Server.RequestTimeout.D(), c.Server.WriteTimeout.D())
	}
	kinds := map[string]bool{}
	for _, k := range api.LogKinds {
		kinds[k] = true
	}
	for kind, idx := range c.OpenSearch.Indices {
		if !kinds[kind] {
			return fmt.Errorf("opensearch.indices.%s is not a log kind (%s)", kind, strings.Join(api.LogKinds, ", "))
		}
		if idx.Prefix == "" || idx.MaxRange <= 0 {
			return fmt.Errorf("opensearch.indices.%s needs a prefix and a positive max_range", kind)
		}
	}
	for class := range c.Retention {
		if !knownClasses[class] {
			return fmt.Errorf("retention.%s is not a data class", class)
		}
	}
	for _, s := range c.Readiness.RequiredStores {
		if s != store.Postgres && s != store.OpenSearch && s != store.VictoriaMetrics {
			return fmt.Errorf("readiness.required_stores: %q is not a store", s)
		}
	}
	if c.Statistics.Enabled {
		if c.Postgres.Host == "" || c.VictoriaMetrics.URL == "" {
			return fmt.Errorf("statistics needs postgres.host and victoriametrics.url")
		}
		if c.Statistics.KubeQPS <= 0 || c.Statistics.KubeBurst <= 0 || c.Statistics.MaxOpenConns <= 0 {
			return fmt.Errorf("statistics.kube_qps, kube_burst and max_open_conns must be positive")
		}
		if err := c.Statistics.moduleConfig().Validate(); err != nil {
			return err
		}
	}
	if a := c.Alerts; a.Enabled {
		if c.Postgres.Host == "" {
			return fmt.Errorf("alerts needs postgres.host")
		}
		if p := a.IntakePort; p <= 0 || p > 65535 || p == c.Server.Port || p == c.Server.PrometheusPort {
			return fmt.Errorf("alerts.intake_port %d is not a port other than server.port and server.prometheus_port", p)
		}
		if a.KubeQPS <= 0 || a.KubeBurst <= 0 || a.MaxOpenConns <= 0 || a.MaxInFlight <= 0 {
			return fmt.Errorf("alerts.kube_qps, kube_burst, max_open_conns and max_in_flight must be positive")
		}
		if err := a.moduleConfig().Validate(); err != nil {
			return err
		}
	}
	if c.LogRules.Enabled {
		if !c.Alerts.Enabled {
			return fmt.Errorf("log_rules needs alerts: its alerts go into the alerts module")
		}
		a := c.Alerts.moduleConfig()
		r := c.LogRules.moduleConfig(a.Namespace)
		if err := r.Validate(); err != nil {
			return err
		}
		// Twice the interval within the stale timeout leaves one slow evaluation room before a firing
		// alert resolves and fires again.
		if 2*r.Interval > a.StaleAfter {
			return fmt.Errorf("log_rules.interval %s must be at most half of alerts.stale_after %s, or one slow evaluation resolves the firing alerts",
				r.Interval, a.StaleAfter)
		}
	}
	return nil
}

func (c *Config) apiConfig() api.Config {
	logs := api.LogsConfig{DateFormat: c.OpenSearch.DateFormat, Kinds: map[string]api.LogIndex{},
		SearchTimeout: searchTimeout(c.OpenSearch.Timeout.D())}
	for kind, idx := range c.OpenSearch.Indices {
		logs.Kinds[kind] = api.LogIndex{Prefix: idx.Prefix, MaxRange: idx.MaxRange.D()}
	}
	retention := map[string]time.Duration{}
	for class, d := range c.Retention {
		retention[class] = d.D()
	}
	return api.Config{
		MaxInFlight:    c.Server.MaxInFlight,
		MaxBodyBytes:   c.Server.MaxBodyBytes,
		RequestTimeout: c.Server.RequestTimeout.D(),
		Logs:           logs,
		Retention:      retention,
		RequiredStores: c.Readiness.RequiredStores,
	}
}

// searchTimeout is the timeout set in a search body: a little below the store timeout, so
// OpenSearch stops the search and answers before dataplane-api gives up on it.
func searchTimeout(storeTimeout time.Duration) time.Duration {
	if storeTimeout <= 0 {
		return 0
	}
	if t := storeTimeout - 5*time.Second; t >= time.Second {
		return t
	}
	return storeTimeout
}
