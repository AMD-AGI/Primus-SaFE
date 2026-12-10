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

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/api"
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
	Retention map[string]Duration `yaml:"retention"`
	Readiness ReadinessConfig     `yaml:"readiness"`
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
// stays one value. Sessions are read-only: this service never writes.
func (d PostgresConfig) DSN() string {
	return fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s sslmode=%s application_name=%s default_transaction_read_only=%s",
		dsnValue(d.Host), d.Port, dsnValue(d.User), dsnValue(resolveEnv(d.Password)), dsnValue(d.DBName),
		dsnValue(d.SSLMode), dsnValue("dataplane-api"), dsnValue("on"))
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
