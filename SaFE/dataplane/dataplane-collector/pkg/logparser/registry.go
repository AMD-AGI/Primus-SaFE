/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package logparser implements a DB-driven regex pattern registry for training log parsing.
// Patterns are read from the training_log_pattern table on every reload tick and recompiled when they
// changed.
package logparser

import (
	"context"
	"reflect"
	"regexp"
	"sync"
	"time"

	"k8s.io/klog/v2"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-collector/pkg/performance"
)

// Pattern types stored in training_log_pattern.pattern_type
const (
	PatternTypePerformance     = "performance"
	PatternTypeBlacklist       = "blacklist"
	PatternTypeTrainingEvent   = "training_event"
	PatternTypeCheckpointEvent = "checkpoint_event"
)

// CompiledPattern holds a compiled regex with its metadata.
type CompiledPattern struct {
	ID         int64
	Name       string
	Pattern    *regexp.Regexp
	PatternStr string
	Priority   int
	Confidence float64
	Framework  string
	Subtype    string // event patterns only: "start_training", "save", ...
}

// MatchResult is returned by pattern matching.
type MatchResult struct {
	PatternID    int64
	PatternStr   string
	Groups       map[string]string // named capture groups → values
	Confidence   float64
	Framework    string
	EventSubtype string // for training/checkpoint events
}

// Registry is a thread-safe, hot-reloadable pattern registry.
type Registry struct {
	db             *performance.DB
	reloadInterval time.Duration

	mu                  sync.RWMutex
	performancePatterns []*CompiledPattern
	blacklistPatterns   []*CompiledPattern
	// Event patterns are held in priority order rather than keyed by subtype:
	// the subtype a line resolves to decides what gets written to
	// training_events, and ranging over a map would pick between two matching
	// subtypes at random and ignore priority entirely.
	trainingEventPatterns []*CompiledPattern
	checkpointPatterns    []*CompiledPattern
	// loaded is the rows the patterns were compiled from.
	loaded []performance.PatternRow

	hitsMu sync.Mutex
	// hits are the matches by pattern id since the last tick wrote them to hit_count.
	hits map[int64]int64
}

// flushTimeout bounds the write of the hits counted before shutdown.
const flushTimeout = 5 * time.Second

// NewRegistry creates and immediately loads a pattern registry.
func NewRegistry(db *performance.DB, reloadInterval time.Duration) *Registry {
	return &Registry{
		db:             db,
		reloadInterval: reloadInterval,
	}
}

// Start loads patterns, then on every tick writes the counted hits and reloads the patterns: the few
// dozen rows are read whole, so a deleted or disabled pattern goes as an added or edited one comes,
// whatever its updated_at. Blocks until ctx cancelled, and writes the hits counted until then.
func (r *Registry) Start(ctx context.Context) {
	if err := r.load(ctx); err != nil {
		klog.Errorf("LogParser: initial pattern load failed: %v", err)
	}

	ticker := time.NewTicker(r.reloadInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flushTimeout)
			r.flushHits(flushCtx)
			cancel()
			return
		case <-ticker.C:
			r.flushHits(ctx)
			if err := r.load(ctx); err != nil {
				klog.Errorf("LogParser: pattern reload failed: %v", err)
			}
		}
	}
}

// CountHit counts a match of a pattern, which the next tick adds to its hit_count.
func (r *Registry) CountHit(patternID int64) {
	r.hitsMu.Lock()
	defer r.hitsMu.Unlock()
	if r.hits == nil {
		r.hits = make(map[int64]int64)
	}
	r.hits[patternID]++
}

// flushHits adds the counted hits to hit_count, one statement per pattern; the counts of a failed write
// wait for the next tick.
func (r *Registry) flushHits(ctx context.Context) {
	r.hitsMu.Lock()
	hits := r.hits
	r.hits = nil
	r.hitsMu.Unlock()
	for id, n := range hits {
		if err := r.db.AddPatternHits(ctx, id, n); err != nil {
			klog.V(1).Infof("LogParser: hit count of pattern %d failed: %v", id, err)
			r.hitsMu.Lock()
			if r.hits == nil {
				r.hits = make(map[int64]int64)
			}
			r.hits[id] += n
			r.hitsMu.Unlock()
		}
	}
}

func (r *Registry) load(ctx context.Context) error {
	rows, err := r.db.ListEnabledPatterns(ctx)
	if err != nil {
		return err
	}
	if rows == nil {
		rows = []performance.PatternRow{}
	}
	r.mu.RLock()
	unchanged := r.loaded != nil && reflect.DeepEqual(rows, r.loaded)
	r.mu.RUnlock()
	if unchanged {
		return nil
	}

	var perf, black, trainEvt, ckptEvt []*CompiledPattern

	for _, row := range rows {
		re, err := regexp.Compile(row.Pattern)
		if err != nil {
			klog.V(1).Infof("LogParser: invalid pattern %q: %v", row.Pattern, err)
			continue
		}
		cp := &CompiledPattern{
			ID:         row.ID,
			Pattern:    re,
			PatternStr: row.Pattern,
			Priority:   row.Priority,
			Confidence: row.Confidence,
		}
		if row.Name != nil {
			cp.Name = *row.Name
		}
		if row.Framework != nil {
			cp.Framework = *row.Framework
		}
		if row.EventSubtype != nil {
			cp.Subtype = *row.EventSubtype
		}

		switch row.PatternType {
		case PatternTypePerformance:
			perf = append(perf, cp)
		case PatternTypeBlacklist:
			black = append(black, cp)
		case PatternTypeTrainingEvent:
			trainEvt = append(trainEvt, cp)
		case PatternTypeCheckpointEvent:
			ckptEvt = append(ckptEvt, cp)
		}
	}

	r.mu.Lock()
	r.performancePatterns = perf
	r.blacklistPatterns = black
	r.trainingEventPatterns = trainEvt
	r.checkpointPatterns = ckptEvt
	r.loaded = rows
	r.mu.Unlock()

	klog.Infof("LogParser: loaded %d patterns (perf=%d black=%d train_evt=%d ckpt=%d)",
		len(rows), len(perf), len(black), len(trainEvt), len(ckptEvt))
	if len(rows) == 0 {
		klog.Warning("LogParser: no enabled patterns, every log line will fail to match")
	}
	return nil
}

// IsBlacklisted returns true if the message matches any blacklist pattern.
func (r *Registry) IsBlacklisted(msg string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, p := range r.blacklistPatterns {
		if p.Pattern.MatchString(msg) {
			return true
		}
	}
	return false
}

// MatchPerformance returns the first matching performance pattern.
func (r *Registry) MatchPerformance(msg string) *MatchResult {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, p := range r.performancePatterns {
		if m := matchPattern(p, msg); m != nil {
			return m
		}
	}
	return nil
}

// MatchTrainingEvent returns the highest-priority training event pattern that
// matches, along with its subtype.
func (r *Registry) MatchTrainingEvent(msg string) (subtype string, result *MatchResult) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return matchFirst(r.trainingEventPatterns, msg)
}

// MatchCheckpointEvent returns the highest-priority checkpoint event pattern
// that matches, along with its subtype.
func (r *Registry) MatchCheckpointEvent(msg string) (subtype string, result *MatchResult) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return matchFirst(r.checkpointPatterns, msg)
}

func matchFirst(patterns []*CompiledPattern, msg string) (string, *MatchResult) {
	for _, p := range patterns {
		if m := matchPattern(p, msg); m != nil {
			m.EventSubtype = p.Subtype
			return p.Subtype, m
		}
	}
	return "", nil
}

func matchPattern(p *CompiledPattern, msg string) *MatchResult {
	match := p.Pattern.FindStringSubmatch(msg)
	if match == nil {
		return nil
	}
	return &MatchResult{
		PatternID:  p.ID,
		PatternStr: p.PatternStr,
		Groups:     extractNamedGroups(p.Pattern, match),
		Confidence: p.Confidence,
		Framework:  p.Framework,
	}
}

func extractNamedGroups(re *regexp.Regexp, match []string) map[string]string {
	groups := make(map[string]string)
	names := re.SubexpNames()
	for i, name := range names {
		if i > 0 && name != "" && i < len(match) && match[i] != "" {
			groups[name] = match[i]
		}
	}
	return groups
}
