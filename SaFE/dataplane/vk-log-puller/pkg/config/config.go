/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package config loads the log puller's settings from a YAML file.
//
// The bearer token for the store route is never a flag value and is never
// logged: TokenFile names a file (a mounted Secret) that holds it. The
// environment variable PUSH_TOKEN_FILE overrides TokenFile.
package config

import (
	"errors"
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

// TokenFileEnv overrides Config.TokenFile.
const TokenFileEnv = "PUSH_TOKEN_FILE"

// Defaults applied by Load to unset fields.
const (
	DefaultSpoolMaxBytes   int64 = 512 << 20
	DefaultRateLimitPerSec       = 2000
	DefaultBatchMaxLines         = 500
	DefaultBatchMaxWait          = 2 * time.Second
	DefaultBatchMaxBytes         = 4 << 20
	DefaultMetricsAddr           = ":9102"
	DefaultVKNodeLabel           = "type=virtual-kubelet"
	DefaultSpoolDir              = "/var/lib/vk-log-puller/spool"
	DefaultCheckpointDir         = "/var/lib/vk-log-puller/checkpoints"
)

// Config is the puller's configuration.
type Config struct {
	// StoreURL is the base URL of the gateway; the puller POSTs to
	// StoreURL + "/api/v1/logs/store".
	StoreURL string `yaml:"storeURL"`
	// TokenFile is the path of the mounted Secret that holds the bearer token.
	TokenFile string `yaml:"tokenFile"`
	// SpoolDir holds batches that could not be sent yet, up to SpoolMaxBytes.
	SpoolDir      string `yaml:"spoolDir"`
	SpoolMaxBytes int64  `yaml:"spoolMaxBytes"`
	// Namespaces limits the Pods followed; empty means all namespaces.
	Namespaces []string `yaml:"namespaces"`
	// RateLimitPerSec is the lines per second allowed for one container.
	RateLimitPerSec int `yaml:"rateLimitPerSec"`
	// BatchMaxLines, BatchMaxBytes and BatchMaxWait bound one request to the store. BatchMaxBytes counts the text of
	// the lines and their metadata, so it bounds the memory a batch takes whatever the length of the lines.
	BatchMaxLines int           `yaml:"batchMaxLines"`
	BatchMaxBytes int           `yaml:"batchMaxBytes"`
	BatchMaxWait  time.Duration `yaml:"batchMaxWait"`
	// CheckpointDir holds the last sent position of each container.
	CheckpointDir string `yaml:"checkpointDir"`
	MetricsAddr   string `yaml:"metricsAddr"`
	// VKNodeLabel is the "key=value" label of the virtual-kubelet nodes.
	VKNodeLabel string `yaml:"vkNodeLabel"`
	// InsecureSkipVerify turns off the server certificate checks of the push
	// client, like vmagent -remoteWrite.tlsInsecureSkipVerify. It is for a store
	// route whose certificate the image does not trust; the default is false.
	InsecureSkipVerify bool `yaml:"insecureSkipVerify"`

	// CAFile is a PEM bundle the push client trusts besides the system roots, for a store route whose
	// certificate an internal CA signed. Prefer it to InsecureSkipVerify.
	CAFile string `yaml:"caFile"`
}

// Load reads the YAML file at path, applies the environment override and the
// defaults, and validates the result.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var c Config
	if err := yaml.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	if v := os.Getenv(TokenFileEnv); v != "" {
		c.TokenFile = v
	}
	c.applyDefaults()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) applyDefaults() {
	if c.SpoolMaxBytes == 0 {
		c.SpoolMaxBytes = DefaultSpoolMaxBytes
	}
	if c.RateLimitPerSec == 0 {
		c.RateLimitPerSec = DefaultRateLimitPerSec
	}
	if c.BatchMaxLines == 0 {
		c.BatchMaxLines = DefaultBatchMaxLines
	}
	if c.BatchMaxBytes == 0 {
		c.BatchMaxBytes = DefaultBatchMaxBytes
	}
	if c.BatchMaxWait == 0 {
		c.BatchMaxWait = DefaultBatchMaxWait
	}
	if c.MetricsAddr == "" {
		c.MetricsAddr = DefaultMetricsAddr
	}
	if c.VKNodeLabel == "" {
		c.VKNodeLabel = DefaultVKNodeLabel
	}
	// Without them the spool and the checkpoints would land in the working directory.
	if c.SpoolDir == "" {
		c.SpoolDir = DefaultSpoolDir
	}
	if c.CheckpointDir == "" {
		c.CheckpointDir = DefaultCheckpointDir
	}
}

// Validate checks the settings the puller cannot run without.
func (c *Config) Validate() error {
	if c.StoreURL == "" {
		return errors.New("storeURL is required")
	}
	if c.TokenFile == "" {
		return fmt.Errorf("a token source is required: set tokenFile or $%s", TokenFileEnv)
	}
	if c.SpoolMaxBytes < 0 || c.RateLimitPerSec < 0 || c.BatchMaxLines < 0 || c.BatchMaxBytes < 0 || c.BatchMaxWait < 0 {
		return errors.New("spoolMaxBytes, rateLimitPerSec, batchMaxLines, batchMaxBytes and batchMaxWait must not be negative")
	}
	return nil
}
