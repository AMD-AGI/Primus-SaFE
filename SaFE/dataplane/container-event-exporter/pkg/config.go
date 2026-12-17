/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pkg

import (
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Namespaces []string        `yaml:"namespaces"`
	Database   DatabaseConfig  `yaml:"database"`
	Server     ServerConfig    `yaml:"server"`
	Buffer     BufferConfig    `yaml:"buffer"`
	Retention  RetentionConfig `yaml:"retention"`
	Pods       PodsConfig      `yaml:"pods"`
}

// PodsConfig controls the watch of the pods' metadata that fills the pod of a controller event. Off, those events
// are stored without a pod uid, as before. The informer's first list holds the full metadata of every pod in scope
// before it is trimmed, about 5.5 KB of JSON per pod (most of it managedFields), so a cluster of tens of thousands
// of pods may need it off, or a higher memory limit.
type PodsConfig struct {
	Enabled bool `yaml:"enabled"`
}

// RetentionConfig bounds how long container_event keeps an event after it
// was last seen. MaxAgeDays of 0 or less keeps every event.
type RetentionConfig struct {
	MaxAgeDays      int `yaml:"max_age_days"`
	IntervalMinutes int `yaml:"interval_minutes"`
}

type DatabaseConfig struct {
	Host     string `yaml:"host"`
	Port     int    `yaml:"port"`
	User     string `yaml:"user"`
	Password string `yaml:"password"`
	DBName   string `yaml:"dbname"`
	SSLMode  string `yaml:"sslmode"`
}

type ServerConfig struct {
	Port int `yaml:"port"`
}

type BufferConfig struct {
	MaxSize       int `yaml:"max_size"`
	FlushInterval int `yaml:"flush_interval_seconds"`
}

// DSN quotes every value, so a password with a space, a quote or a backslash, as PGO may generate,
// stays one value.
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

func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	cfg := &Config{
		Server:    ServerConfig{Port: 8085},
		Buffer:    BufferConfig{MaxSize: 500, FlushInterval: 10},
		Retention: RetentionConfig{MaxAgeDays: 30, IntervalMinutes: 60},
		Pods:      PodsConfig{Enabled: true},
		Database: DatabaseConfig{
			Port:    5432,
			SSLMode: "require",
		},
	}
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	return cfg, nil
}
