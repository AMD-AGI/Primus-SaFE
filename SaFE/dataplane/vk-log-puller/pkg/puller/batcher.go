/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package puller

import (
	"time"

	"k8s.io/klog/v2"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/vk-log-puller/pkg/doc"
)

// checkpointEvery is how often Run writes the checkpoints to disk.
const checkpointEvery = 5 * time.Second

// batch reads the lines channel and puts the lines into the sink in batches of
// at most cfg.BatchMaxLines, each sent at the latest cfg.BatchMaxWait after its
// first line. When stop is closed it drains what is left in the channel,
// flushes it and returns. Close stop only after the followers have ended, so
// nothing is added behind the drain.
func (p *Puller) batch(stop <-chan struct{}) {
	var buf []line
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	var wait <-chan time.Time // nil while the batch is empty

	flush := func() {
		timer.Stop()
		wait = nil
		p.flush(buf)
		buf = buf[:0]
	}
	add := func(l line) {
		buf = append(buf, l)
		if len(buf) == 1 {
			timer.Reset(p.cfg.BatchMaxWait)
			wait = timer.C
		}
		if len(buf) >= p.cfg.BatchMaxLines {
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
// only after the Put succeeded. When the Put fails the lines are lost to the
// spool, but their checkpoints stay at the old value, so a restart reads them
// from the kubelet again; the sender _id makes a re-send idempotent.
func (p *Puller) flush(buf []line) {
	if len(buf) == 0 {
		return
	}
	entries := make([]doc.Entry, len(buf))
	latest := map[string]time.Time{}
	for i, l := range buf {
		entries[i] = l.entry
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
		return
	}
	for k, ts := range latest {
		p.ck.Set(k, ts)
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
		case <-t.C:
			if err := p.ck.Flush(); err != nil {
				klog.Warningf("checkpoint flush: %v", err)
			}
		case <-stop:
			return
		}
	}
}
