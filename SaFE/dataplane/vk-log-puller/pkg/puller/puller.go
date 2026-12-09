/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package puller follows the container logs of SaFE workload Pods on
// virtual-kubelet (VK) nodes.
//
// Each running or terminated container gets one follower that streams the log
// API with timestamps. All followers feed one channel that the batcher
// reads, so a follower never waits on the disk.
package puller

import (
	"bufio"
	"context"
	"io"
	"math/rand"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/vk-log-puller/pkg/checkpoint"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/vk-log-puller/pkg/config"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/vk-log-puller/pkg/doc"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/vk-log-puller/pkg/metrics"
)

const (
	// maxLineBytes caps one log line; the rest of it is dropped.
	maxLineBytes = 64 << 10
	// linesBuffer is the size of the channel between followers and batcher.
	linesBuffer = 4096
	// enqueueWait is how long a follower waits for room before it drops a line.
	enqueueWait = 100 * time.Millisecond
	// maxBackfillTries bounds reads of a previous instance (some kubelets
	// refuse previous=true).
	maxBackfillTries = 3
	// podResync re-offers every Pod, so one seen before its Node is judged again.
	podResync = time.Minute
	// maxEndedTries bounds the reads of an instance that has ended after its stream failed: its log may be gone.
	maxEndedTries = 3
	// tombstoneTTL is how long the checkpoints of a deleted Pod stay refused: the lines its followers had read
	// reach the batcher within a few seconds.
	tombstoneTTL = time.Minute
)

// Sink takes one NDJSON batch; pkg/spool's Spool satisfies it.
type Sink interface {
	Put(data []byte) error
}

// Checkpoints is the resume store; pkg/checkpoint's Store satisfies it.
type Checkpoints interface {
	Get(key string) (time.Time, bool)
	Set(key string, ts time.Time)
	Delete(key string)
	// Prune deletes the checkpoints of the Pods keep refuses and returns how many it deleted.
	Prune(keep func(podUID string) bool) int
	Flush() error
}

// fkey names one container instance of a Pod.
type fkey struct {
	container string
	restart   int
}

// podState is what the puller keeps of a followed Pod.
type podState struct {
	ctx     context.Context
	cancel  context.CancelFunc
	pod     *corev1.Pod // newest version seen
	started map[fkey]bool
}

// line is one entry on its way to the batcher.
type line struct {
	entry  doc.Entry
	ckKey  string
	podUID string
	ts     time.Time
}

// Puller follows the logs of the wanted Pods. Create it with New.
type Puller struct {
	// Notify, when set before Run, is called by the batcher after each Put.
	Notify func()

	cfg  *config.Config
	cs   kubernetes.Interface
	sink Sink
	ck   Checkpoints
	m    *metrics.Metrics

	lines      chan line
	minBackoff time.Duration
	maxBackoff time.Duration
	nodes      cache.Store

	mu      sync.Mutex
	ctx     context.Context
	closed  bool
	pods    map[string]*podState // by Pod uid
	deleted map[string]time.Time // Pod uids deleted lately, whose checkpoints are not set again
	running int
	wg      sync.WaitGroup
}

// New returns a Puller. An empty VKNodeLabel and zero batch limits in cfg get
// the config defaults.
func New(cfg *config.Config, cs kubernetes.Interface, sp Sink, ck Checkpoints, m *metrics.Metrics) *Puller {
	c := *cfg
	if c.VKNodeLabel == "" {
		c.VKNodeLabel = config.DefaultVKNodeLabel
	}
	if c.BatchMaxLines == 0 {
		c.BatchMaxLines = config.DefaultBatchMaxLines
	}
	if c.BatchMaxBytes == 0 {
		c.BatchMaxBytes = config.DefaultBatchMaxBytes
	}
	if c.BatchMaxWait == 0 {
		c.BatchMaxWait = config.DefaultBatchMaxWait
	}
	return &Puller{
		cfg: &c, cs: cs, sink: sp, ck: ck, m: m,
		lines:      make(chan line, linesBuffer),
		minBackoff: time.Second,
		maxBackoff: 30 * time.Second,
		pods:       map[string]*podState{},
		deleted:    map[string]time.Time{},
	}
}

// Run watches Pods and Nodes and follows logs until ctx ends, then stops the
// followers. The batcher then flushes the lines left and the checkpoints are
// written before Run returns. It fails only when an informer handler cannot
// be added.
func (p *Puller) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	p.mu.Lock()
	p.ctx = ctx
	p.mu.Unlock()

	stopBatch := make(chan struct{})
	stopCk := make(chan struct{})
	var bg sync.WaitGroup
	bg.Add(2)
	go func() { defer bg.Done(); p.batch(stopBatch) }()
	go func() { defer bg.Done(); p.flushCheckpoints(stopCk) }()

	err := p.watch(ctx)
	cancel()
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	p.wg.Wait()
	// The followers are gone, so the batcher can drain the channel for good.
	close(stopBatch)
	close(stopCk)
	bg.Wait()
	if ferr := p.ck.Flush(); ferr != nil {
		klog.Warningf("checkpoint flush: %v", ferr)
	}
	return err
}

func (p *Puller) watch(ctx context.Context) error {
	nf := informers.NewSharedInformerFactory(p.cs, 0)
	nodes := nf.Core().V1().Nodes().Informer()
	p.nodes = nodes.GetStore()
	nf.Start(ctx.Done())
	// Pods are judged against the Node cache, so it is filled first.
	cache.WaitForCacheSync(ctx.Done(), nodes.HasSynced)

	namespaces := p.cfg.Namespaces
	if len(namespaces) == 0 {
		namespaces = []string{metav1.NamespaceAll}
	}
	var podStores []cache.Store
	var synced []cache.InformerSynced
	for _, ns := range namespaces {
		f := informers.NewSharedInformerFactoryWithOptions(p.cs, podResync, informers.WithNamespace(ns))
		inf := f.Core().V1().Pods().Informer()
		podStores = append(podStores, inf.GetStore())
		synced = append(synced, inf.HasSynced)
		_, err := inf.AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc:    p.onPod,
			UpdateFunc: func(_, o any) { p.onPod(o) },
			DeleteFunc: p.onPodDelete,
		})
		if err != nil {
			return err
		}
		f.Start(ctx.Done())
	}
	// Pods deleted while the puller was down sent no delete event: their checkpoints go once the Pods are listed.
	if cache.WaitForCacheSync(ctx.Done(), synced...) {
		live := map[string]bool{}
		for _, s := range podStores {
			for _, o := range s.List() {
				if pod, ok := o.(*corev1.Pod); ok {
					live[string(pod.UID)] = true
				}
			}
		}
		if n := p.ck.Prune(func(uid string) bool { return live[uid] }); n > 0 {
			klog.Infof("dropped the checkpoints of %d container runs of Pods that are gone", n)
		}
	}
	<-ctx.Done()
	return nil
}

// checkpointable reports whether the checkpoint of a line of the Pod may be set: not after the Pod was deleted.
func (p *Puller) checkpointable(podUID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, gone := p.deleted[podUID]
	return !gone
}

// forgetDeleted ends the tombstones older than tombstoneTTL.
func (p *Puller) forgetDeleted(now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for uid, at := range p.deleted {
		if now.Sub(at) > tombstoneTTL {
			delete(p.deleted, uid)
		}
	}
}

func (p *Puller) onPod(obj any) {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return
	}
	var node *corev1.Node
	if o, exists, _ := p.nodes.GetByKey(pod.Spec.NodeName); exists {
		node, _ = o.(*corev1.Node)
	}
	if !Wanted(pod, node, p.cfg.VKNodeLabel) {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	uid := string(pod.UID)
	ps := p.pods[uid]
	if ps == nil {
		ps = &podState{started: map[fkey]bool{}}
		ps.ctx, ps.cancel = context.WithCancel(p.ctx)
		p.pods[uid] = ps
	}
	ps.pod = pod
	for _, cs := range allStatuses(pod) {
		if cs.State.Running == nil && cs.State.Terminated == nil {
			continue
		}
		k := fkey{cs.Name, int(cs.RestartCount)}
		if ps.started[k] {
			continue
		}
		ps.started[k] = true
		// A raised restart count means the previous instance ended: read it
		// again from its checkpoint, in case its follower lost the tail.
		// Lines sent twice have the same _id.
		backfill := k.restart > 0
		if backfill {
			ps.started[fkey{k.container, k.restart - 1}] = true
		}
		src := doc.Source{
			Namespace:     pod.Namespace,
			Pod:           pod.Name,
			PodUID:        uid,
			Container:     cs.Name,
			Node:          pod.Spec.NodeName,
			WorkloadID:    pod.Labels[doc.WorkloadIDLabel],
			DispatchCount: pod.Labels[doc.DispatchCountLabel],
			Restart:       k.restart,
		}
		p.running++
		p.m.SetFollowers(p.running)
		p.wg.Add(1)
		go p.follow(ps.ctx, src, backfill)
	}
}

func allStatuses(pod *corev1.Pod) []corev1.ContainerStatus {
	return append(append([]corev1.ContainerStatus{}, pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...)
}

func (p *Puller) onPodDelete(obj any) {
	if t, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = t.Obj
	}
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	ps := p.pods[string(pod.UID)]
	if ps == nil {
		return
	}
	ps.cancel()
	delete(p.pods, string(pod.UID))
	p.deleted[string(pod.UID)] = time.Now()
	for k := range ps.started {
		p.ck.Delete(checkpoint.Key(string(pod.UID), k.container, k.restart))
	}
}

// follow runs the followers of one container instance: the previous
// instance first when backfill is set, then the live one.
func (p *Puller) follow(ctx context.Context, src doc.Source, backfill bool) {
	defer p.wg.Done()
	defer func() {
		p.mu.Lock()
		p.running--
		p.m.SetFollowers(p.running)
		p.mu.Unlock()
	}()
	if backfill {
		prev := src
		prev.Restart--
		p.followOne(ctx, prev, true)
	}
	p.followOne(ctx, src, false)
}

// followOne streams one container instance until it ends, the Pod is gone or
// ctx ends. A failed stream is retried with a capped exponential backoff.
func (p *Puller) followOne(ctx context.Context, src doc.Source, previous bool) {
	f := &stream{p: p, src: src, key: checkpoint.Key(src.PodUID, src.Container, src.Restart), previous: previous, lastSeq: -1}
	if p.cfg.RateLimitPerSec > 0 {
		f.limit = rate.NewLimiter(rate.Limit(p.cfg.RateLimitPerSec), p.cfg.RateLimitPerSec)
	}
	f.last, _ = p.ck.Get(f.key)
	backoff := p.minBackoff
	endedTries := 0
	for tries := 1; ; tries++ {
		n, err := f.run(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil && noLog(err) {
			// VK never ran this container (an init container, say). The Pod
			// state marks it started, so it is not followed again until its
			// restart count changes.
			klog.Infof("log follow %s/%s/%s restart %d: the node holds no log, stopping: %v", src.Namespace, src.Pod, src.Container, src.Restart, err)
			p.m.IncNoLog()
			return
		}
		if err != nil {
			klog.Warningf("log follow %s/%s/%s restart %d: %v", src.Namespace, src.Pod, src.Container, src.Restart, err)
		}
		if previous && (err == nil || tries >= maxBackfillTries) {
			return
		}
		replaced, ended := p.instanceState(src)
		if replaced {
			// A new stream would be the next instance's, read under this restart. The next instance's follower
			// reads the rest of this one with Previous.
			return
		}
		if ended {
			if err == nil {
				return
			}
			if endedTries++; endedTries >= maxEndedTries {
				klog.Warningf("log follow %s/%s/%s restart %d: the container ended and its log cannot be read, stopping", src.Namespace, src.Pod, src.Container, src.Restart)
				return
			}
		}
		if n > 0 {
			backoff = p.minBackoff
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(jitter(backoff)):
		}
		backoff = min(backoff*2, p.maxBackoff)
	}
}

// noLog reports whether err says the node holds no log of the container.
func noLog(err error) bool {
	return strings.Contains(err.Error(), "LogUnavailable")
}

// jitter returns a duration in [d/2, d], so followers cut by a VK restart do
// not reconnect in step.
func jitter(d time.Duration) time.Duration {
	if d <= 1 {
		return d
	}
	return d/2 + time.Duration(rand.Int63n(int64(d/2)+1))
}

// instanceState reports whether the container instance of src was replaced by a restart (or its Pod or container
// is gone), and whether it has ended. A replaced instance is never read again by its own follower.
func (p *Puller) instanceState(src doc.Source) (replaced, ended bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ps := p.pods[src.PodUID]
	if ps == nil {
		return true, true
	}
	for _, cs := range allStatuses(ps.pod) {
		if cs.Name == src.Container {
			if int(cs.RestartCount) > src.Restart {
				return true, true
			}
			return false, cs.State.Terminated != nil
		}
	}
	return true, true
}

// stream is the reading state of one container instance.
type stream struct {
	p        *Puller
	src      doc.Source
	key      string
	previous bool
	limit    *rate.Limiter
	opened   time.Time // when the log stream was last opened
	last     time.Time // newest timestamp read, or the checkpoint
	lastSeq  int       // seq of that line; -1 when last is the checkpoint
}

// run opens the log stream once and reads it to its end. It returns the
// number of lines read.
func (f *stream) run(ctx context.Context) (int, error) {
	opts := &corev1.PodLogOptions{Container: f.src.Container, Follow: !f.previous, Timestamps: true, Previous: f.previous}
	if !f.last.IsZero() {
		t := metav1.NewTime(f.last)
		opts.SinceTime = &t
	}
	f.opened = time.Now()
	rc, err := f.p.cs.CoreV1().Pods(f.src.Namespace).GetLogs(f.src.Pod, opts).Stream(ctx)
	if err != nil {
		return 0, err
	}
	defer rc.Close()
	// Close the stream when ctx ends, so a blocked read returns.
	defer context.AfterFunc(ctx, func() { rc.Close() })()

	// sinceTime has 1s granularity, so the stream repeats lines of the last
	// second (same _id). Lines older than the checkpoint, and those already
	// read in an earlier stream, are skipped.
	var prevTS time.Time
	seq, n := 0, 0
	br := bufio.NewReaderSize(rc, 64<<10)
	for {
		raw, err := readLine(br)
		// Text cut off by a broken stream is left for the next stream, which reads the line whole: sending it would
		// mark the line read.
		if raw != "" && (err == nil || err == io.EOF) {
			n++
			ts, msg, perr := doc.ParseLine(raw)
			if perr == nil && msg != "" {
				if ts.Equal(prevTS) {
					seq++
				} else {
					prevTS, seq = ts, 0
				}
				if ts.After(f.last) || (ts.Equal(f.last) && seq > f.lastSeq) {
					// A dropped line counts as read: a new stream must not
					// offer it again.
					f.last, f.lastSeq = ts, seq
					f.send(ctx, ts, msg, seq)
				}
			}
		}
		if err == io.EOF {
			return n, nil
		}
		if err != nil {
			return n, err
		}
	}
}

// send passes one line on to the batcher, or drops and counts it. History (a
// previous instance, or a line stamped before the stream was opened) waits for
// the rate limiter, so a long backlog is read at the cap and loses nothing;
// only a live line over the cap is dropped and counted as "rate".
func (f *stream) send(ctx context.Context, ts time.Time, msg string, seq int) {
	if f.limit != nil {
		if f.previous || ts.Before(f.opened) {
			if f.limit.Wait(ctx) != nil {
				return // ctx ended
			}
		} else if !f.limit.Allow() {
			f.p.m.AddDropped(metrics.DropRate, 1)
			return
		}
	}
	l := line{entry: doc.Build(f.src, ts, msg, seq), ckKey: f.key, podUID: f.src.PodUID, ts: ts}
	select {
	case f.p.lines <- l:
		return
	default:
	}
	// The batcher is behind. Wait briefly so a short stall loses nothing,
	// then drop: a follower blocked for good would stall its stream and the
	// kubelet would cut it. Counted as "rate" like the cap, not "spool_full":
	// the spool did not refuse the line.
	t := time.NewTimer(enqueueWait)
	defer t.Stop()
	select {
	case f.p.lines <- l:
	case <-t.C:
		f.p.m.AddDropped(metrics.DropRate, 1)
	case <-ctx.Done():
	}
}

// readLine reads one line, keeping at most maxLineBytes of it. The text read
// before an error is returned with the error.
func readLine(r *bufio.Reader) (string, error) {
	var buf []byte
	for {
		chunk, err := r.ReadSlice('\n')
		if room := maxLineBytes - len(buf); room > 0 {
			buf = append(buf, chunk[:min(room, len(chunk))]...)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err == io.EOF && len(buf) > 0 {
			err = nil // a last line without newline
		}
		return string(buf), err
	}
}
