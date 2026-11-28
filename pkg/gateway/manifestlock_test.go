package gateway

import (
	"testing"
	"time"
)

func TestManifestLockTakesTurnsPerDrive(t *testing.T) {
	s := New(Config{})
	unlock := s.lockManifest("nc", "alice", "personal")
	s.lockManifest("nc", "alice", "other")() // another drive does not wait
	got := make(chan struct{})
	go func() {
		s.lockManifest("nc", "alice", "personal")()
		close(got)
	}()
	select {
	case <-got:
		t.Fatal("the second writer did not wait")
	case <-time.After(30 * time.Millisecond):
	}
	unlock()
	select {
	case <-got:
	case <-time.After(time.Second):
		t.Fatal("the lock was not released")
	}
}
