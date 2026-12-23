/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */
// v0.2.0-gin: migrated from chi to gin

package pkg

import (
	"fmt"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
	"k8s.io/klog/v2"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/cache"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/logstore"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/metrics"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/pods"
)

var Version = "dev"

type Config struct {
	Server   ServerConfig   `yaml:"server"`
	Database DatabaseConfig `yaml:"database"`
	Metrics  MetricsConfig  `yaml:"metrics"`
	Logs     LogsConfig     `yaml:"logs"`
	Events   EventsConfig   `yaml:"events"`
	Cache    CacheConfig    `yaml:"cache"`
	Pods     PodsConfig     `yaml:"pods"`
	Devices  DevicesConfig  `yaml:"devices"`
	Topology TopologyConfig `yaml:"topology"`
}

// TopologyConfig gates the subject_relation dependency-graph builder (Savior P1a).
// When enabled, a periodic builder derives typed-uid edges (node/gpu/rdma/pod/
// workload) from device / workload_instance_device / workload_instance_reference and upserts
// them into subject_relation, for topology-aware fault aggregation + triage.
type TopologyConfig struct {
	Enabled  bool          `yaml:"enabled"`
	Interval time.Duration `yaml:"interval"`
}

// DevicesConfig controls the gRPC server that ingests device-exporter pushes
// (device inventory + workload_instance_device bindings).
type DevicesConfig struct {
	Enabled bool `yaml:"enabled"`
	Port    int  `yaml:"port"`
}

type ServerConfig struct {
	Port         int           `yaml:"port"`
	ReadTimeout  time.Duration `yaml:"read_timeout"`
	WriteTimeout time.Duration `yaml:"write_timeout"`
}

type DatabaseConfig struct {
	Host         string `yaml:"host"`
	Port         int    `yaml:"port"`
	User         string `yaml:"user"`
	Password     string `yaml:"password"`
	DBName       string `yaml:"dbname"`
	SSLMode      string `yaml:"sslmode"`
	MaxOpenConns int    `yaml:"max_open_conns"`
	MaxIdleConns int    `yaml:"max_idle_conns"`
}

// DSN quotes every value, so a password with a space, a quote or a backslash, as PGO may generate,
// stays one value.
func (d *DatabaseConfig) DSN() string {
	password := d.Password
	if password == "${DB_PASSWORD}" {
		password = os.Getenv("DB_PASSWORD")
	}
	return fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s sslmode=%s",
		dsnValue(d.Host), d.Port, dsnValue(d.User), dsnValue(password), dsnValue(d.DBName), dsnValue(d.SSLMode))
}

var dsnEscaper = strings.NewReplacer(`\`, `\\`, `'`, `\'`)

func dsnValue(v string) string {
	return "'" + dsnEscaper.Replace(v) + "'"
}

type MetricsConfig struct {
	Enabled       bool   `yaml:"enabled"`
	ForwardURL    string `yaml:"forward_url"`
	RelabelPrefix string `yaml:"relabel_prefix"`

	// ForwardRaw re-sends every received series to ForwardURL unchanged, so the
	// original metric names reach storage and not just the enriched copies.
	//
	// Whether that is needed is a fact about the deployment, not about the
	// gateway: it is the only path for raw series when the vmagent in front of
	// us writes to us alone, and pure duplication when that vmagent also writes
	// directly to the same store. The gateway cannot tell the two apart from
	// what it receives, so the topology has to say. Defaults to on, which is
	// the safe half of the trade -- wrong here costs bandwidth, wrong the other
	// way loses every series no workload claims.
	ForwardRaw bool `yaml:"forward_raw"`

	// GlobalForwardURL, if set, receives a filtered subset of the ENRICHED
	// (relabeled) series in addition to ForwardURL — those whose __name__ is in
	// GlobalForwardMetrics. Used to push workload-level metrics (keyed by
	// workload_uid/name/namespace) to a remote/global VictoriaMetrics, so a
	// central store can roll up per-workload even for multi-pod workloads.
	// GlobalForwardInsecure skips TLS verification (self-signed ingress cert).
	GlobalForwardURL      string   `yaml:"global_forward_url"`
	GlobalForwardMetrics  []string `yaml:"global_forward_metrics"`
	GlobalForwardInsecure bool     `yaml:"global_forward_insecure"`
}

func (m MetricsConfig) handlerOptions() metrics.Options {
	return metrics.Options{
		ForwardURL:           m.ForwardURL,
		RelabelPrefix:        m.RelabelPrefix,
		ForwardRaw:           m.ForwardRaw,
		GlobalForwardURL:     m.GlobalForwardURL,
		GlobalForwardMetrics: m.GlobalForwardMetrics,
		GlobalInsecure:       m.GlobalForwardInsecure,
	}
}

type LogsConfig struct {
	Enabled    bool   `yaml:"enabled"`
	ForwardURL string `yaml:"forward_url"`
	// RulesURL receives every container log line, for dataplane-api's container log rules
	// (POST /api/v1/logs/lines on dataplane-alert-intake). Empty sends none.
	RulesURL string `yaml:"rules_url"`
	// Store is POST /api/v1/logs/store, which writes pushed log docs to
	// OpenSearch. Off unless configured.
	Store LogsStoreConfig `yaml:"store"`
}

// LogsStoreConfig configures the logs store route (see package logstore). The
// route is registered only when Enabled is set, the service token resolves to
// something and OpenSearchURL is set.
type LogsStoreConfig struct {
	Enabled            bool   `yaml:"enabled"`
	OpenSearchURL      string `yaml:"opensearch_url"`
	OpenSearchUsername string `yaml:"opensearch_username"`
	// OpenSearchPassword is a literal or a "${ENV}" placeholder.
	OpenSearchPassword string `yaml:"opensearch_password"`
	// ServiceToken must be a "${ENV}" placeholder, e.g. "${STORE_TOKEN}": a
	// literal is ignored, so the secret never sits in the config file.
	ServiceToken string `yaml:"service_token"`
	IndexPrefix  string `yaml:"index_prefix"`
	MaxBodyBytes int64  `yaml:"max_body_bytes"`
	// MaxInFlight bounds the requests handled at once; more get 429.
	MaxInFlight  int           `yaml:"max_in_flight"`
	BulkTimeout  time.Duration `yaml:"bulk_timeout"`
	OfferToSinks bool          `yaml:"offer_to_sinks"`
	// OpenSearchInsecureSkipVerify accepts a self-signed OpenSearch certificate.
	OpenSearchInsecureSkipVerify bool `yaml:"opensearch_insecure_skip_verify"`
}

// ResolvedServiceToken expands the "${ENV}" placeholder of the service token.
// A value that is not a placeholder resolves to empty.
func (s LogsStoreConfig) ResolvedServiceToken() string {
	token := strings.TrimSpace(s.ServiceToken)
	if strings.HasPrefix(token, "${") && strings.HasSuffix(token, "}") {
		return strings.TrimSpace(os.Getenv(token[2 : len(token)-1]))
	}
	return ""
}

// ResolvedOpenSearchPassword expands a "${ENV}" placeholder so the password
// can come from a mounted Secret.
func (s LogsStoreConfig) ResolvedOpenSearchPassword() string {
	password := s.OpenSearchPassword
	if strings.HasPrefix(password, "${") && strings.HasSuffix(password, "}") {
		return os.Getenv(password[2 : len(password)-1])
	}
	return password
}

func (s LogsStoreConfig) options() logstore.Options {
	return logstore.Options{
		Enabled:      s.Enabled,
		URL:          s.OpenSearchURL,
		Username:     s.OpenSearchUsername,
		Password:     s.ResolvedOpenSearchPassword(),
		Token:        s.ResolvedServiceToken(),
		IndexPrefix:  s.IndexPrefix,
		MaxBodyBytes: s.MaxBodyBytes,
		MaxInFlight:  s.MaxInFlight,
		BulkTimeout:  s.BulkTimeout,

		InsecureSkipVerify: s.OpenSearchInsecureSkipVerify,
	}
}

type EventsConfig struct {
	Enabled bool `yaml:"enabled"`
}

type CacheConfig struct {
	// ReconcileInterval is how often the whole index is reread from the
	// database, which catches whatever an event missed. Pod events and device
	// reports update it in between. Unset, it is 5m with the Pod informer on and
	// 20s without; with it on, the index is also reread every 20s until it syncs.
	ReconcileInterval time.Duration `yaml:"reconcile_interval"`
	// RefreshInterval is the name ReconcileInterval had, still read when that is unset.
	RefreshInterval time.Duration `yaml:"refresh_interval"`
	// PollInterval is how often what no event reports is reread: the Autopilot
	// bindings and the Slurm/Spur jobs. Zero leaves them to device reports and
	// the reconcile.
	PollInterval time.Duration `yaml:"poll_interval"`
	// BindingQueryURL turns on Autopilot's GPU-to-pod and NIC-to-pod bindings: an
	// instant-query endpoint queried once per poll and reconcile for each (see
	// cache.BindingConfig). Empty leaves both off. BindingMetric and BindingLabels
	// are the GPU binding's and default when empty; BindingMaxStale is for both.
	BindingQueryURL string              `yaml:"binding_query_url"`
	BindingMetric   string              `yaml:"binding_metric"`
	BindingMaxStale time.Duration       `yaml:"binding_max_stale"`
	BindingLabels   cache.BindingLabels `yaml:"binding_labels"`
}

// reconcileInterval is ReconcileInterval, or what it is when unset, with the Pod informer on or not.
func (c CacheConfig) reconcileInterval(podEvents bool) time.Duration {
	switch {
	case c.ReconcileInterval > 0:
		return c.ReconcileInterval
	case c.RefreshInterval > 0:
		klog.Warningf("cache.refresh_interval is deprecated; set cache.reconcile_interval instead")
		return c.RefreshInterval
	case podEvents:
		return cache.DefaultReconcileInterval
	default:
		return cache.RefreshInterval
	}
}

func (c CacheConfig) bindingConfig() cache.BindingConfig {
	return cache.BindingConfig{
		QueryURL: c.BindingQueryURL,
		Metric:   c.BindingMetric,
		MaxStale: c.BindingMaxStale,
		Labels:   c.BindingLabels,
	}
}

// nicBindingConfig reads the NIC bindings from where the GPU bindings are.
func (c CacheConfig) nicBindingConfig() cache.BindingConfig {
	return cache.BindingConfig{QueryURL: c.BindingQueryURL, MaxStale: c.BindingMaxStale}
}

// PodsConfig controls the Pod informer, which records the Pods SaFE dispatches
// (those with primus-safe.workload.id) as their workload, instances and links,
// and indexes them for attribution as their events arrive. It runs in the
// cluster and needs list and watch on pods and get on their owners' kinds.
type PodsConfig struct {
	Enabled bool `yaml:"enabled"`
	// GPUResource is the resource a Pod's GPUs are counted from.
	GPUResource string `yaml:"gpu_resource"`
	Workers     int    `yaml:"workers"`
	// ReconcileInterval is how often every Pod is checked again, and recorded
	// when it changed or its last write fell short, and the instances of Pods
	// that are gone are closed.
	ReconcileInterval time.Duration `yaml:"reconcile_interval"`
}

func (p PodsConfig) options() pods.Options {
	return pods.Options{GPUResource: p.GPUResource, Workers: p.Workers, ReconcileInterval: p.ReconcileInterval}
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
	return cfg, nil
}

func DefaultConfig() *Config {
	return &Config{
		Server: ServerConfig{
			Port:         8084,
			ReadTimeout:  30 * time.Second,
			WriteTimeout: 30 * time.Second,
		},
		Database: DatabaseConfig{
			Host:         "localhost",
			Port:         5432,
			User:         "postgres",
			Password:     "${DB_PASSWORD}",
			DBName:       "fault_manager",
			SSLMode:      "disable",
			MaxOpenConns: 10,
			MaxIdleConns: 3,
		},
		Metrics: MetricsConfig{
			Enabled:       true,
			ForwardURL:    "http://localhost:8428/api/v1/write",
			RelabelPrefix: "workload_",
			ForwardRaw:    true,
		},
		Logs: LogsConfig{
			Enabled: true,
			Store: LogsStoreConfig{
				IndexPrefix:  "node",
				MaxBodyBytes: 8 << 20,
				MaxInFlight:  4,
				BulkTimeout:  30 * time.Second,
			},
		},
		Events: EventsConfig{
			Enabled: true,
		},
		Cache: CacheConfig{
			PollInterval: cache.DefaultPollInterval,
		},
		Pods: PodsConfig{
			GPUResource:       pods.DefaultGPUResource,
			ReconcileInterval: pods.DefaultReconcileInterval,
		},
		Devices: DevicesConfig{
			Enabled: true,
			Port:    8085,
		},
		Topology: TopologyConfig{
			Enabled:  false,
			Interval: 60 * time.Second,
		},
	}
}
