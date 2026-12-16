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
)

// Config is dataplane-collector's configuration file.
type Config struct {
	Server    ServerConfig    `yaml:"server"`
	Database  DatabaseConfig  `yaml:"database"`
	LogParser LogParserConfig `yaml:"log_parser"`
	WandB     WandBConfig     `yaml:"wandb"`
	Inference InferenceConfig `yaml:"inference"`
}

type ServerConfig struct {
	Port         int           `yaml:"port"`
	ReadTimeout  time.Duration `yaml:"read_timeout"`
	WriteTimeout time.Duration `yaml:"write_timeout"`
	// MaxBodyBytes bounds the body of an ingest request.
	MaxBodyBytes int64 `yaml:"max_body_bytes"`
	// MaxConcurrentIngest bounds the ingest requests handled at once, each holding its body and its
	// decoded form; one more is answered 503.
	MaxConcurrentIngest int `yaml:"max_concurrent_ingest"`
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

// LogParserConfig enables POST /api/v1/logs/training, which telemetry-gateway forwards training
// log lines to, and the reload of the patterns from training_log_pattern.
type LogParserConfig struct {
	Enabled        bool          `yaml:"enabled"`
	ReloadInterval time.Duration `yaml:"reload_interval"`
}

// WandBConfig enables POST /api/v1/wandb/logs and /api/v1/wandb/metrics, which the wandb-exporter
// library in a training container posts to.
type WandBConfig struct {
	Enabled bool `yaml:"enabled"`
}

// InferenceConfig enables the scrape of the serving metrics of inference workloads, found every
// SyncInterval: the running pods of the workloads that carry the primus-safe.inference.* annotations,
// and, with IntentTargets, those of the inference workloads in Robust's workload_intent. The rows it
// stores are deleted once older than Retention; 0 keeps them.
type InferenceConfig struct {
	Enabled        bool          `yaml:"enabled"`
	ScrapeInterval time.Duration `yaml:"scrape_interval"`
	ScrapeTimeout  time.Duration `yaml:"scrape_timeout"`
	SyncInterval   time.Duration `yaml:"sync_interval"`
	IntentTargets  bool          `yaml:"intent_targets"`
	Retention      time.Duration `yaml:"retention"`
}

// DSN quotes every value, so a password with a space, a quote or a backslash, as PGO may generate,
// stays one value. An empty password is read from DB_PASSWORD.
func (d DatabaseConfig) DSN() string {
	pw := d.Password
	if pw == "" {
		pw = os.Getenv("DB_PASSWORD")
	}
	return fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s sslmode=%s",
		dsnValue(d.Host), d.Port, dsnValue(d.User), dsnValue(pw), dsnValue(d.DBName), dsnValue(d.SSLMode))
}

var dsnEscaper = strings.NewReplacer(`\`, `\\`, `'`, `\'`)

func dsnValue(v string) string {
	return "'" + dsnEscaper.Replace(v) + "'"
}

// DefaultConfig is the configuration a file overrides.
func DefaultConfig() *Config {
	return &Config{
		Server: ServerConfig{
			Port:                8085,
			ReadTimeout:         30 * time.Second,
			WriteTimeout:        30 * time.Second,
			MaxBodyBytes:        8 << 20,
			MaxConcurrentIngest: 4,
		},
		Database: DatabaseConfig{
			Port:         5432,
			SSLMode:      "require",
			MaxOpenConns: 10,
			MaxIdleConns: 3,
		},
		LogParser: LogParserConfig{Enabled: true, ReloadInterval: time.Minute},
		WandB:     WandBConfig{Enabled: true},
		Inference: InferenceConfig{
			Enabled:        true,
			ScrapeInterval: 30 * time.Second,
			ScrapeTimeout:  10 * time.Second,
			SyncInterval:   30 * time.Second,
			IntentTargets:  true,
			Retention:      7 * 24 * time.Hour,
		},
	}
}

// LoadConfig reads the configuration file at path over the defaults.
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	cfg := DefaultConfig()
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if cfg.Database.Host == "" || cfg.Database.User == "" || cfg.Database.DBName == "" {
		return nil, fmt.Errorf("database.host, database.user and database.dbname are required")
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// validate refuses the values the workers cannot run with: a ticker panics on an interval that is not
// positive, and a scrape timeout of 0 fails every scrape at once.
func (c *Config) validate() error {
	positive := []struct {
		name string
		on   bool
		d    time.Duration
	}{
		{"log_parser.reload_interval", c.LogParser.Enabled, c.LogParser.ReloadInterval},
		{"inference.scrape_interval", c.Inference.Enabled, c.Inference.ScrapeInterval},
		{"inference.scrape_timeout", c.Inference.Enabled, c.Inference.ScrapeTimeout},
		{"inference.sync_interval", c.Inference.Enabled, c.Inference.SyncInterval},
	}
	for _, p := range positive {
		if p.on && p.d <= 0 {
			return fmt.Errorf("%s must be positive, not %s", p.name, p.d)
		}
	}
	if c.Inference.Retention < 0 {
		return fmt.Errorf("inference.retention must not be negative, not %s", c.Inference.Retention)
	}
	if c.Server.MaxBodyBytes <= 0 {
		return fmt.Errorf("server.max_body_bytes must be positive, not %d", c.Server.MaxBodyBytes)
	}
	if c.Server.MaxConcurrentIngest <= 0 {
		return fmt.Errorf("server.max_concurrent_ingest must be positive, not %d", c.Server.MaxConcurrentIngest)
	}
	return nil
}
