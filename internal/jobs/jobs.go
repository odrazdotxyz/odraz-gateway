// Package jobs runs work that outlives the request that asked for it: a job is a list of items, each done on its
// own, within limits for everyone and for each owner. Jobs live in memory: they end with the process.
package jobs

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
)

// State of a job or of one of its items.
type State string

// The states. A job is Done when it has ended, however its items did, unless all of them were cancelled.
const (
	Queued    State = "queued"
	Running   State = "running"
	Done      State = "done"
	Failed    State = "failed"
	Cancelled State = "cancelled"
)

// Ref says what an item works on.
type Ref struct{ Acct, Drive, Path, ID string }

// Progress reports how far an item is.
type Progress func(stage string, done, total int64)

// Task is the work of one item. It must return when ctx ends.
type Task struct {
	Ref Ref
	// Group is whose share of the runner the item takes (a user who may own jobs under several names); empty
	// means the job's owner.
	Group string
	// Bytes is the memory Run holds until the item is over.
	Bytes int64
	Run   func(ctx context.Context, p Progress) (any, error)
}

// Item is how one item stands.
type Item struct {
	Ref         Ref
	State       State
	Stage       string
	Done, Total int64
	Err         error
	Result      any
}

// Job is a snapshot of a job.
type Job struct {
	ID, Kind string
	State    State
	Created  time.Time
	Items    []Item
}

var (
	// ErrBusy: there is too much unfinished work, of the owner, of a group or in all.
	ErrBusy = errors.New("jobs: too much unfinished work")
	// ErrClosed: the runner has been closed.
	ErrClosed = errors.New("jobs: closed")
)

// maxKept is how many finished jobs of one owner are remembered.
const maxKept = 20

type item struct {
	Item
	group  string
	bytes  int64                                        // held until the item is over
	run    func(context.Context, Progress) (any, error) // dropped once used: it may hold a lot
	cancel context.CancelFunc                           // set while running
}

type job struct {
	id, kind, owner   string
	created, finished time.Time
	items             []*item
	ctx               context.Context
	stop              context.CancelFunc // ends the waiting for workers
}

// Runner runs jobs.
type Runner struct {
	// MaxJobs bounds the unfinished jobs of everyone, MaxBytes and MaxGroupBytes the memory their items hold, in
	// all and for one group. Zero means no bound. Set them before the first Submit.
	MaxJobs                 int
	MaxBytes, MaxGroupBytes int64

	perOwner, maxUnfinished int
	keep                    time.Duration
	workers                 chan struct{}
	ctx                     context.Context
	stop                    context.CancelFunc
	wg                      sync.WaitGroup
	now                     func() time.Time // for tests

	mu     sync.Mutex
	closed bool
	jobs   map[string]*job
	order  []*job                   // oldest first
	slots  map[string]chan struct{} // of the groups with unfinished jobs
	held   int64                    // bytes of the items not yet over
	heldBy map[string]int64         // the same, by group
}

// New returns a runner doing at most workers items at once, and perOwner for one group. An owner, and a group,
// may have maxUnfinished jobs at a time. Finished jobs are forgotten after keep.
func New(workers, perOwner, maxUnfinished int, keep time.Duration) *Runner {
	ctx, stop := context.WithCancel(context.Background())
	return &Runner{perOwner: perOwner, maxUnfinished: maxUnfinished, keep: keep, workers: make(chan struct{}, workers),
		ctx: ctx, stop: stop, now: time.Now, jobs: map[string]*job{}, slots: map[string]chan struct{}{}, heldBy: map[string]int64{}}
}

// Submit queues a job of owner.
func (r *Runner) Submit(owner, kind string, tasks []Task) (Job, error) {
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return Job{}, fmt.Errorf("jobs: %w", err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return Job{}, ErrClosed
	}
	r.prune()
	j := &job{id: base64.RawURLEncoding.EncodeToString(id), kind: kind, owner: owner, created: r.now()}
	for _, t := range tasks {
		group := t.Group
		if group == "" {
			group = owner
		}
		j.items = append(j.items, &item{Item: Item{Ref: t.Ref, State: Queued}, group: group, bytes: t.Bytes, run: t.Run})
	}
	if err := r.room(j); err != nil {
		return Job{}, err
	}
	j.ctx, j.stop = context.WithCancel(r.ctx)
	r.jobs[j.id] = j
	r.order = append(r.order, j)
	for _, it := range j.items {
		if r.slots[it.group] == nil {
			r.slots[it.group] = make(chan struct{}, r.perOwner)
		}
		r.held += it.bytes
		if it.bytes > 0 {
			r.heldBy[it.group] += it.bytes
		}
	}
	r.wg.Add(1)
	go r.dispatch(j)
	r.settle(j) // a job without items is over at once
	return j.snapshot(), nil
}

// room reports ErrBusy if j is more than may be unfinished. Called with mu held.
func (r *Runner) room(j *job) error {
	all, owned, ofGroup := 0, 0, map[string]int{}
	for _, o := range r.order {
		if !o.finished.IsZero() {
			continue
		}
		all++
		if o.owner == j.owner {
			owned++
		}
		for g := range o.groups() {
			ofGroup[g]++
		}
	}
	if owned >= r.maxUnfinished || (r.MaxJobs > 0 && all >= r.MaxJobs) {
		return ErrBusy
	}
	var total int64
	bytes := map[string]int64{}
	for _, it := range j.items {
		total += it.bytes
		bytes[it.group] += it.bytes
	}
	if r.MaxBytes > 0 && total > 0 && r.held+total > r.MaxBytes {
		return ErrBusy
	}
	for g, n := range bytes {
		if ofGroup[g] >= r.maxUnfinished || (r.MaxGroupBytes > 0 && n > 0 && r.heldBy[g]+n > r.MaxGroupBytes) {
			return ErrBusy
		}
	}
	return nil
}

func (j *job) groups() map[string]bool {
	out := map[string]bool{}
	for _, it := range j.items {
		out[it.group] = true
	}
	return out
}

// release lets go of what an item holds, once it is over. Called with mu held.
func (r *Runner) release(it *item) {
	it.run = nil
	if it.bytes == 0 {
		return
	}
	r.held -= it.bytes
	if r.heldBy[it.group] -= it.bytes; r.heldBy[it.group] == 0 {
		delete(r.heldBy, it.group)
	}
	it.bytes = 0
}

// dispatch starts the items of j in order, each when its group and a worker are free.
func (r *Runner) dispatch(j *job) {
	defer r.wg.Done()
	for _, it := range j.items {
		if !r.start(j, it) {
			break
		}
	}
	// Whatever was not started when the job was stopped is cancelled.
	r.mu.Lock()
	defer r.mu.Unlock()
	if j.ctx.Err() != nil {
		for _, it := range j.items {
			if it.State == Queued {
				it.State = Cancelled
				r.release(it)
			}
		}
		r.settle(j)
	}
}

// start waits for room and starts it. It reports false when the job was stopped.
func (r *Runner) start(j *job, it *item) bool {
	r.mu.Lock()
	queued, group := it.State == Queued, r.slots[it.group]
	r.mu.Unlock()
	if !queued {
		return true
	}
	select {
	case group <- struct{}{}:
	case <-j.ctx.Done():
		return false
	}
	select {
	case r.workers <- struct{}{}:
	case <-j.ctx.Done():
		<-group
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if j.ctx.Err() != nil || it.State != Queued {
		<-r.workers
		<-group
		return j.ctx.Err() == nil
	}
	ctx, cancel := context.WithCancel(r.ctx)
	run := it.run
	it.State, it.run, it.cancel = Running, nil, cancel
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		result, err := r.runItem(ctx, it, run)
		r.mu.Lock()
		switch {
		case err == nil:
			it.State, it.Result = Done, result
		case ctx.Err() != nil:
			it.State, it.Err = Cancelled, err
		default:
			it.State, it.Err = Failed, err
		}
		it.cancel = nil
		cancel()
		r.release(it)
		// The worker first: another group that waits for one gets it before this one asks again.
		<-r.workers
		<-group
		r.settle(j)
		r.mu.Unlock()
	}()
	return true
}

func (r *Runner) runItem(ctx context.Context, it *item, run func(context.Context, Progress) (any, error)) (result any, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("jobs: the item could not be processed: %v", p)
		}
	}()
	return run(ctx, func(stage string, done, total int64) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if it.State == Running {
			it.Stage, it.Done, it.Total = stage, done, total
		}
	})
}

func (j *job) over() bool {
	return !slices.ContainsFunc(j.items, func(it *item) bool { return it.State == Queued || it.State == Running })
}

// settle notes that j has ended, once. Called with mu held.
func (r *Runner) settle(j *job) {
	if !j.finished.IsZero() || !j.over() {
		return
	}
	j.finished = r.now()
	j.stop()
	// Forget the slots of groups with nothing left.
	left := j.groups()
	for _, o := range r.order {
		if o.finished.IsZero() {
			for g := range o.groups() {
				delete(left, g)
			}
		}
	}
	for g := range left {
		delete(r.slots, g)
	}
}

// prune forgets finished jobs that are old, and all but the newest of each owner. Called with mu held.
func (r *Runner) prune() {
	now, kept := r.now(), map[string]int{}
	drop := map[*job]bool{}
	for _, j := range slices.Backward(r.order) {
		if j.finished.IsZero() {
			continue
		}
		kept[j.owner]++
		if kept[j.owner] > maxKept || now.Sub(j.finished) > r.keep {
			drop[j] = true
			delete(r.jobs, j.id)
		}
	}
	r.order = slices.DeleteFunc(r.order, func(j *job) bool { return drop[j] })
}

func (j *job) snapshot() Job {
	out := Job{ID: j.id, Kind: j.kind, Created: j.created, Items: make([]Item, len(j.items))}
	count := map[State]int{}
	for i, it := range j.items {
		out.Items[i] = it.Item
		count[it.State]++
	}
	switch n := len(j.items); {
	case n > 0 && count[Cancelled] == n:
		out.State = Cancelled
	case count[Queued]+count[Running] == 0:
		out.State = Done
	case count[Queued] == n:
		out.State = Queued
	default:
		out.State = Running
	}
	return out
}

// Get returns the job id of owner.
func (r *Runner) Get(owner, id string) (Job, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.prune()
	j := r.jobs[id]
	if j == nil || j.owner != owner {
		return Job{}, false
	}
	return j.snapshot(), true
}

// List returns the jobs of owner, newest first.
func (r *Runner) List(owner string) []Job {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.prune()
	var out []Job
	for _, j := range slices.Backward(r.order) {
		if j.owner == owner {
			out = append(out, j.snapshot())
		}
	}
	return out
}

// cancelItems cancels the matching items of j: queued ones at once, running ones by ending their context. Called
// with mu held.
func (r *Runner) cancelItems(j *job, match func(Ref) bool) {
	for _, it := range j.items {
		switch {
		case !match(it.Ref):
		case it.State == Queued:
			it.State = Cancelled
			r.release(it)
		case it.State == Running:
			it.cancel()
		}
	}
	r.settle(j)
}

// Cancel cancels the job id of owner. It reports whether there is such a job.
func (r *Runner) Cancel(owner, id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	j := r.jobs[id]
	if j == nil || j.owner != owner {
		return false
	}
	j.stop()
	r.cancelItems(j, func(Ref) bool { return true })
	return true
}

// CancelWhere cancels the items of owner's jobs that match, queued or running.
func (r *Runner) CancelWhere(owner string, match func(Ref) bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, j := range r.order {
		if j.owner == owner && j.finished.IsZero() {
			r.cancelItems(j, match)
		}
	}
}

// Close cancels everything and waits for the running items, which may be cleaning up, until ctx ends.
func (r *Runner) Close(ctx context.Context) error {
	r.mu.Lock()
	r.closed = true
	r.stop()
	for _, j := range r.order {
		if j.finished.IsZero() {
			r.cancelItems(j, func(Ref) bool { return true })
		}
	}
	r.mu.Unlock()
	over := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(over)
	}()
	select {
	case <-over:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
