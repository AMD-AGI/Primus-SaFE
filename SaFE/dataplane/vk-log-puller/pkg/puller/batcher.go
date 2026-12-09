/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package puller

import (
	"time"

	"k8s.io/klog/v2"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/vk-log-puller/pkg/doc"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/vk-log-puller/pkg/metrics"
)

// checkpointEvery is how often Run writes the checkpoints to disk.
const checkpointEvery = 5 * time.Second

// entryOverhead is what a line's id and metadata add to its text in a batch, roughly.
const entryOverhead = 512

// entrySize is about the bytes one entry takes in a batch.
func entrySize(e doc.Entry) int {
	n := len(e.ID) + entryOverhead
	if msg, ok := e.Doc["message"].(string); ok {
		n += len(msg)
	}
	return n
}

// batch reads the lines channel and puts the lines into the sink in batches of
// at most cfg.BatchMaxLines lines and about cfg.BatchMaxBytes, each sent at the
// latest cfg.BatchMaxWait after its first line. When stop is closed it drains what is left in the channel,
// flushes it and returns. Close stop only after the followers have ended, so
// nothing is added behind the drain.
func (p *Puller) batch(stop <-chan struct{}) {
	var buf []line
	size := 0
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	var wait <-chan time.Time // nil while the batch is empty

	flush := func() {
		timer.Stop()
		wait = nil
		p.flush(buf)
		buf = buf[:0]
		size = 0
	}
	add := func(l line) {
		n := entrySize(l.entry)
		if len(buf) > 0 && size+n > p.cfg.BatchMaxBytes {
			flush()
		}
		buf = append(buf, l)
		size += n
		if len(buf) == 1 {
			timer.Reset(p.cfg.BatchMaxWait)
			wait = timer.C
		}
		if len(buf) >= p.cfg.BatchMaxLines || size >= p.cfg.BatchMaxBytes {
			flush()
		}
	}
	for {
		select {
		case l := <-p.lines:
			add(l)
		case <-wait:
			flush()
		case <-stop:
			for {
				select {
				case l := <-p.lines:
					add(l)
				default:
					if len(buf) > 0 {
						flush()
					}
					return
				}
			}
		}
	}
}

// flush puts one batch into the sink, then calls Notify. The checkpoints move
// only after the Put succeeded. When the Put fails the lines are lost: the
// follower keeps streaming, and the next batch of the same container moves its
// checkpoint past them, so they are counted as dropped.
func (p *Puller) flush(buf []line) {
	if len(buf) == 0 {
		return
	}
	entries := make([]doc.Entry, len(buf))
	latest := map[string]time.Time{}
	podOf := map[string]string{}
	for i, l := range buf {
		entries[i] = l.entry
		podOf[l.ckKey] = l.podUID
		if l.ts.After(latest[l.ckKey]) {
			latest[l.ckKey] = l.ts
		}
	}
	data, err := doc.MarshalNDJSON(entries)
	if err != nil {
		klog.Errorf("batch of %d lines not marshaled: %v", len(buf), err)
		return
	}
	if err := p.sink.Put(data); err != nil {
		klog.Errorf("batch of %d lines not stored: %v", len(buf), err)
		p.m.AddDropped(metrics.DropSpoolError, len(buf))
		return
	}
	for k, ts := range latest {
		// A deleted Pod's checkpoints were deleted with it; lines read before the delete must not bring them back.
		if p.checkpointable(podOf[k]) {
			p.ck.Set(k, ts)
		}
	}
	if p.Notify != nil {
		p.Notify()
	}
}

// flushCheckpoints writes the checkpoints every checkpointEvery until stop is
// closed.
func (p *Puller) flushCheckpoints(stop <-chan struct{}) {
	t := time.NewTicker(checkpointEvery)
	defer t.Stop()
	for {
		select {
		case now := <-t.C:
			p.forgetDeleted(now)
			if err := p.ck.Flush(); err != nil {
				klog.Warningf("checkpoint flush: %v", err)
			}
		case <-stop:
			return
		}
	}
}
