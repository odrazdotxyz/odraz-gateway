package jobs

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"
)

var ctx = context.Background()

func runner(t *testing.T, workers, perOwner, maxUnfinished int) *Runner {
	t.Helper()
	r := New(workers, perOwner, maxUnfinished, time.Hour)
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := r.Close(c); err != nil {
			t.Error("close:", err)
		}
	})
	return r
}

// finished waits for the job to end.
func finished(t *testing.T, r *Runner, owner, id string) Job {
	t.Helper()
	for range 5000 {
		j, ok := r.Get(owner, id)
		if !ok {
			t.Fatal("the job is gone")
		}
		if j.State == Done || j.State == Cancelled {
			return j
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("the job did not end")
	return Job{}
}

func submit(t *testing.T, r *Runner, owner string, tasks ...Task) Job {
	t.Helper()
	j, err := r.Submit(owner, "test", tasks)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func quick(result any, err error) Task {
	return Task{Run: func(context.Context, Progress) (any, error) { return result, err }}
}

// blocked is a task that says when it starts and runs until released or cancelled.
func blocked(ref Ref) (task Task, started chan struct{}, release chan struct{}) {
	started, release = make(chan struct{}), make(chan struct{})
	return Task{Ref: ref, Run: func(c context.Context, _ Progress) (any, error) {
		close(started)
		select {
		case <-release:
			return "released", nil
		case <-c.Done():
			return nil, c.Err()
		}
	}}, started, release
}

func wait(t *testing.T, c chan struct{}) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(2 * time.Second):
		t.Fatal("did not happen")
	}
}

func states(j Job) (out []State) {
	for _, i := range j.Items {
		out = append(out, i.State)
	}
	return out
}

func TestItemsRunAndReport(t *testing.T) {
	r := runner(t, 1, 1, 4)
	step, stepped := make(chan struct{}), make(chan struct{})
	j := submit(t, r, "a", Task{Ref: Ref{Acct: "nc", Path: "/a"}, Run: func(_ context.Context, p Progress) (any, error) {
		p("uploading", 3, 10)
		close(stepped)
		<-step
		return 42, nil
	}})
	if j.ID == "" || len(j.ID) < 20 || j.Kind != "test" || j.Created.IsZero() || len(j.Items) != 1 || j.Items[0].Ref.Path != "/a" {
		t.Fatalf("%+v", j)
	}
	wait(t, stepped)
	if got, _ := r.Get("a", j.ID); got.State != Running || got.Items[0].State != Running || got.Items[0].Stage != "uploading" || got.Items[0].Done != 3 || got.Items[0].Total != 10 {
		t.Errorf("%+v", got)
	}
	close(step)
	if got := finished(t, r, "a", j.ID); got.State != Done || got.Items[0].State != Done || got.Items[0].Result != 42 || got.Items[0].Err != nil {
		t.Errorf("%+v", got)
	}
}

func TestAFailedItemDoesNotStopTheOthers(t *testing.T) {
	r := runner(t, 1, 1, 4)
	boom := errors.New("boom")
	j := submit(t, r, "a", quick(nil, boom), quick("ok", nil))
	got := finished(t, r, "a", j.ID)
	if got.State != Done || !slices.Equal(states(got), []State{Failed, Done}) || !errors.Is(got.Items[0].Err, boom) {
		t.Errorf("%+v", got)
	}
}

func TestPanicFailsOnlyItsItem(t *testing.T) {
	r := runner(t, 1, 1, 4)
	j := submit(t, r, "a", Task{Run: func(context.Context, Progress) (any, error) { panic("a bad picture") }}, quick("ok", nil))
	got := finished(t, r, "a", j.ID)
	if !slices.Equal(states(got), []State{Failed, Done}) || got.Items[0].Err == nil {
		t.Errorf("%+v", got)
	}
}

func TestLimits(t *testing.T) {
	for _, c := range []struct{ workers, perOwner int }{{2, 1}, {3, 2}, {1, 1}} {
		r := runner(t, c.workers, c.perOwner, 4)
		var mu sync.Mutex
		running, most := map[string]int{}, map[string]int{}
		task := func(owner string) Task {
			return Task{Run: func(context.Context, Progress) (any, error) {
				mu.Lock()
				for _, k := range []string{owner, ""} {
					running[k]++
					most[k] = max(most[k], running[k])
				}
				mu.Unlock()
				time.Sleep(3 * time.Millisecond)
				mu.Lock()
				running[owner]--
				running[""]--
				mu.Unlock()
				return nil, nil
			}}
		}
		ids := map[string][]string{}
		for _, owner := range []string{"a", "b", "c"} {
			for range 2 {
				ids[owner] = append(ids[owner], submit(t, r, owner, task(owner), task(owner), task(owner), task(owner)).ID)
			}
		}
		for owner, list := range ids {
			for _, id := range list {
				finished(t, r, owner, id)
			}
		}
		if most[""] != c.workers {
			t.Errorf("%+v: %d at once", c, most[""])
		}
		for _, owner := range []string{"a", "b", "c"} {
			if most[owner] > c.perOwner {
				t.Errorf("%+v: %s ran %d at once", c, owner, most[owner])
			}
		}
	}
}

func TestOwnersTakeTurns(t *testing.T) {
	r := runner(t, 1, 1, 4)
	first, started, release := blocked(Ref{})
	var mu sync.Mutex
	var order []string
	note := func(s string) Task {
		return Task{Run: func(context.Context, Progress) (any, error) {
			mu.Lock()
			defer mu.Unlock()
			order = append(order, s)
			return nil, nil
		}}
	}
	a := submit(t, r, "a", first, note("a2"), note("a3"), note("a4"))
	wait(t, started)
	b := submit(t, r, "b", note("b1"))
	time.Sleep(20 * time.Millisecond) // b is waiting for the worker
	close(release)
	finished(t, r, "a", a.ID)
	finished(t, r, "b", b.ID)
	if i := slices.Index(order, "b1"); i < 0 || i > 1 {
		t.Errorf("b waited for all of a: %v", order)
	}
}

func TestTooManyUnfinishedJobs(t *testing.T) {
	r := runner(t, 1, 1, 2)
	one, _, release := blocked(Ref{})
	a := submit(t, r, "a", one)
	b := submit(t, r, "a", quick(nil, nil))
	if _, err := r.Submit("a", "test", []Task{quick(nil, nil)}); !errors.Is(err, ErrBusy) {
		t.Errorf("a third: %v", err)
	}
	other := submit(t, r, "b", quick(nil, nil))
	close(release)
	finished(t, r, "a", a.ID)
	finished(t, r, "a", b.ID)
	finished(t, r, "b", other.ID)
	submit(t, r, "a", quick(nil, nil))
}

func TestCancelStopsRunningAndQueued(t *testing.T) {
	r := runner(t, 1, 1, 4)
	one, started, _ := blocked(Ref{})
	ran := false
	j := submit(t, r, "a", one, Task{Run: func(context.Context, Progress) (any, error) { ran = true; return nil, nil }})
	wait(t, started)
	waiting := submit(t, r, "a", quick(nil, nil))
	if !r.Cancel("a", waiting.ID) {
		t.Fatal("cancel the waiting job")
	}
	// A cancelled job that never got a worker ends without one.
	if got := finished(t, r, "a", waiting.ID); got.State != Cancelled {
		t.Errorf("%+v", got)
	}
	if r.Cancel("a", "nope") || r.Cancel("b", j.ID) {
		t.Error("cancelled what is not there")
	}
	r.Cancel("a", j.ID)
	got := finished(t, r, "a", j.ID)
	if got.State != Cancelled || !slices.Equal(states(got), []State{Cancelled, Cancelled}) || ran {
		t.Errorf("%+v, ran %v", got, ran)
	}
}

func TestWorkThatFinishedDespiteCancelIsDone(t *testing.T) {
	r := runner(t, 1, 1, 4)
	started := make(chan struct{})
	j := submit(t, r, "a", Task{Run: func(c context.Context, _ Progress) (any, error) {
		close(started)
		<-c.Done()
		return "it was done already", nil
	}})
	wait(t, started)
	r.Cancel("a", j.ID)
	if got := finished(t, r, "a", j.ID); got.State != Done || got.Items[0].State != Done {
		t.Errorf("%+v", got)
	}
}

func TestCancelWhere(t *testing.T) {
	r := runner(t, 2, 2, 4)
	one, started, _ := blocked(Ref{Acct: "x"})
	two, started2, release := blocked(Ref{Acct: "y"})
	j := submit(t, r, "a", one, two, Task{Ref: Ref{Acct: "x"}, Run: quick(nil, nil).Run}, Task{Ref: Ref{Acct: "y"}, Run: quick(nil, nil).Run})
	wait(t, started)
	wait(t, started2)
	other, startedB, releaseB := blocked(Ref{Acct: "x"})
	r.CancelWhere("a", func(ref Ref) bool { return ref.Acct == "x" })
	close(release)
	got := finished(t, r, "a", j.ID)
	if got.State != Done || !slices.Equal(states(got), []State{Cancelled, Done, Cancelled, Done}) {
		t.Errorf("%+v", got)
	}
	// Only the named owner's.
	b := submit(t, r, "b", other)
	wait(t, startedB)
	r.CancelWhere("a", func(Ref) bool { return true })
	close(releaseB)
	if got := finished(t, r, "b", b.ID); got.State != Done {
		t.Errorf("another owner's item was cancelled: %+v", got)
	}
}

func TestOtherOwnersSeeNothing(t *testing.T) {
	r := runner(t, 1, 1, 4)
	j := submit(t, r, "a", quick(nil, nil))
	if _, ok := r.Get("b", j.ID); ok || len(r.List("b")) != 0 {
		t.Error("another owner sees the job")
	}
	second := submit(t, r, "a", quick(nil, nil))
	if got := r.List("a"); len(got) != 2 || got[0].ID != second.ID || got[1].ID != j.ID {
		t.Errorf("newest first: %+v", got)
	}
}

func TestSnapshotsAreCopies(t *testing.T) {
	r := runner(t, 1, 1, 4)
	j := submit(t, r, "a", quick(nil, nil))
	got := finished(t, r, "a", j.ID)
	got.Items[0].State = Failed
	if again, _ := r.Get("a", j.ID); again.Items[0].State != Done {
		t.Error("a snapshot changes the job")
	}
}

func TestCloseWaits(t *testing.T) {
	r := New(1, 1, 4, time.Hour)
	var done bool
	started := make(chan struct{})
	j := submit(t, r, "a", Task{Run: func(c context.Context, _ Progress) (any, error) {
		close(started)
		<-c.Done()
		time.Sleep(20 * time.Millisecond) // cleaning up
		done = true
		return nil, c.Err()
	}}, quick(nil, nil))
	wait(t, started)
	if err := r.Close(ctx); err != nil || !done {
		t.Fatalf("%v, cleaned up %v", err, done)
	}
	if got, _ := r.Get("a", j.ID); got.State != Cancelled {
		t.Errorf("%+v", got)
	}
	if _, err := r.Submit("a", "test", nil); !errors.Is(err, ErrClosed) {
		t.Errorf("after close: %v", err)
	}

	stuck := New(1, 1, 4, time.Hour)
	release, running := make(chan struct{}), make(chan struct{})
	defer close(release)
	submit(t, stuck, "a", Task{Run: func(context.Context, Progress) (any, error) { close(running); <-release; return nil, nil }})
	wait(t, running)
	c, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if err := stuck.Close(c); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a task that does not stop: %v", err)
	}
}

func TestOldJobsAreForgotten(t *testing.T) {
	r := runner(t, 1, 1, 100)
	var first, last Job
	for i := range maxKept + 5 {
		last = submit(t, r, "a", quick(nil, nil))
		finished(t, r, "a", last.ID)
		if i == 0 {
			first = last
		}
	}
	if got := r.List("a"); len(got) != maxKept || got[0].ID != last.ID {
		t.Errorf("%d jobs kept", len(got))
	}
	if _, ok := r.Get("a", first.ID); ok {
		t.Error("the oldest is still there")
	}
	now := time.Now()
	r.now = func() time.Time { return now.Add(2 * time.Hour) }
	if got := r.List("a"); len(got) != 0 {
		t.Errorf("old jobs: %d", len(got))
	}
}

func TestFinishedTaskIsDropped(t *testing.T) {
	r := runner(t, 1, 1, 4)
	j := submit(t, r, "a", quick(nil, nil))
	finished(t, r, "a", j.ID)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.jobs[j.ID].items[0].run != nil || len(r.owners) != 0 {
		t.Error("the task, or the owner's slot, is still held")
	}
}
