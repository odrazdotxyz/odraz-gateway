package jobs

import (
	"errors"
	"testing"
	"time"
)

// A group is a user: whoever opens many sessions still gets one user's share.
func TestGroupLimitsAcrossOwners(t *testing.T) {
	r := runner(t, 3, 1, 4)
	one, started, release := blocked(Ref{})
	one.Group = "alice"
	two, started2, release2 := blocked(Ref{})
	two.Group = "alice"
	other, startedOther, releaseOther := blocked(Ref{})
	other.Group = "bob"
	a := submit(t, r, "session1", one)
	wait(t, started)
	b := submit(t, r, "session2", two)
	c := submit(t, r, "session3", other)
	wait(t, startedOther) // another user is not held up
	select {
	case <-started2:
		t.Fatal("a second session of the same user got a worker of its own")
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	wait(t, started2)
	close(release2)
	close(releaseOther)
	for owner, id := range map[string]string{"session1": a.ID, "session2": b.ID, "session3": c.ID} {
		finished(t, r, owner, id)
	}
}

func grouped(group string, bytes int64) Task {
	t := quick(nil, nil)
	t.Group, t.Bytes = group, bytes
	return t
}

func TestUnfinishedJobsPerGroup(t *testing.T) {
	r := runner(t, 1, 1, 2)
	hold, _, release := blocked(Ref{})
	hold.Group = "alice"
	a := submit(t, r, "s1", hold)
	b := submit(t, r, "s2", grouped("alice", 0))
	if _, err := r.Submit("s3", "test", []Task{grouped("bob", 0), grouped("alice", 0)}); !errors.Is(err, ErrBusy) {
		t.Errorf("a third job of one user: %v", err)
	}
	c := submit(t, r, "s3", grouped("bob", 0))
	close(release)
	finished(t, r, "s1", a.ID)
	finished(t, r, "s2", b.ID)
	finished(t, r, "s3", c.ID)
	submit(t, r, "s3", grouped("alice", 0))
}

func TestUnfinishedJobsInAll(t *testing.T) {
	r := runner(t, 1, 1, 4)
	r.MaxJobs = 2
	hold, _, release := blocked(Ref{})
	a := submit(t, r, "s1", hold)
	submit(t, r, "s2", quick(nil, nil))
	if _, err := r.Submit("s3", "test", []Task{quick(nil, nil)}); !errors.Is(err, ErrBusy) {
		t.Errorf("%v", err)
	}
	close(release)
	finished(t, r, "s1", a.ID)
}

func TestHeldBytes(t *testing.T) {
	r := runner(t, 1, 1, 10)
	r.MaxBytes, r.MaxGroupBytes = 100, 60
	hold, started, release := blocked(Ref{})
	hold.Group, hold.Bytes = "alice", 40
	a := submit(t, r, "s1", hold)
	wait(t, started)
	refused := func(why string, tasks ...Task) {
		t.Helper()
		if _, err := r.Submit("s2", "test", tasks); !errors.Is(err, ErrBusy) {
			t.Errorf("%s: %v", why, err)
		}
	}
	refused("over the user's share", grouped("alice", 21))
	refused("over it in one job", grouped("carol", 31), grouped("carol", 30))
	b := submit(t, r, "s2", grouped("bob", 50)) // waits for the worker
	refused("over the whole", grouped("carol", 11))
	submit(t, r, "s3", grouped("carol", 0)) // holding nothing is always possible
	r.Cancel("s2", b.ID)                    // a queued item lets go at once
	c := submit(t, r, "s2", grouped("carol", 60))
	close(release)
	finished(t, r, "s1", a.ID)
	finished(t, r, "s2", c.ID)
	// Everything has run: nothing is held.
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.held != 0 || len(r.heldBy) != 0 || len(r.slots) != 0 {
		t.Errorf("held %d, by %v, slots %d", r.held, r.heldBy, len(r.slots))
	}
}
