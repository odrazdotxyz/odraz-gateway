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
	Run func(ctx context.Context, p Progress) (any, error)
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
	// ErrBusy: the owner has too many unfinished jobs.
	ErrBusy = errors.New("jobs: too many unfinished jobs")
	// ErrClosed: the runner has been closed.
	ErrClosed = errors.New("jobs: closed")
)

// maxKept is how many finished jobs of one owner are remembered.
const maxKept = 20

type item struct {
	Item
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
	owners map[string]chan struct{} // the slots of owners with unfinished jobs
}

// New returns a runner doing at most workers items at once, and perOwner for one owner, who may have
// maxUnfinished jobs at a time. Finished jobs are forgotten after keep.
func New(workers, perOwner, maxUnfinished int, keep time.Duration) *Runner {
	ctx, stop := context.WithCancel(context.Background())
	return &Runner{perOwner: perOwner, maxUnfinished: maxUnfinished, keep: keep, workers: make(chan struct{}, workers),
		ctx: ctx, stop: stop, now: time.Now, jobs: map[string]*job{}, owners: map[string]chan struct{}{}}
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
	if r.unfinished(owner) >= r.maxUnfinished {
		return Job{}, ErrBusy
	}
	j := &job{id: base64.RawURLEncoding.EncodeToString(id), kind: kind, owner: owner, created: r.now()}
	j.ctx, j.stop = context.WithCancel(r.ctx)
	for _, t := range tasks {
		j.items = append(j.items, &item{Item: Item{Ref: t.Ref, State: Queued}, run: t.Run})
	}
	r.jobs[j.id] = j
	r.order = append(r.order, j)
	if r.owners[owner] == nil {
		r.owners[owner] = make(chan struct{}, r.perOwner)
	}
	r.wg.Add(1)
	go r.dispatch(j, r.owners[owner])
	r.settle(j) // a job without items is over at once
	return j.snapshot(), nil
}

// dispatch starts the items of j in order, each when the owner and a worker are free.
func (r *Runner) dispatch(j *job, owner chan struct{}) {
	defer r.wg.Done()
	for _, it := range j.items {
		if !r.start(j, it, owner) {
			break
		}
	}
	// Whatever was not started when the job was stopped is cancelled.
	r.mu.Lock()
	defer r.mu.Unlock()
	if j.ctx.Err() != nil {
		for _, it := range j.items {
			if it.State == Queued {
				it.State, it.run = Cancelled, nil
			}
		}
		r.settle(j)
	}
}

// start waits for room and starts it. It reports false when the job was stopped.
func (r *Runner) start(j *job, it *item, owner chan struct{}) bool {
	r.mu.Lock()
	queued := it.State == Queued
	r.mu.Unlock()
	if !queued {
		return true
	}
	select {
	case owner <- struct{}{}:
	case <-j.ctx.Done():
		return false
	}
	select {
	case r.workers <- struct{}{}:
	case <-j.ctx.Done():
		<-owner
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if j.ctx.Err() != nil || it.State != Queued {
		<-r.workers
		<-owner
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
		// The worker first: another owner who waits for one gets it before this owner asks again.
		<-r.workers
		<-owner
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
	if r.unfinished(j.owner) == 0 {
		delete(r.owners, j.owner)
	}
}

func (r *Runner) unfinished(owner string) (n int) {
	for _, j := range r.order {
		if j.owner == owner && j.finished.IsZero() {
			n++
		}
	}
	return n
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
			it.State, it.run = Cancelled, nil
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
