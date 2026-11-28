package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/odrazdotxyz/odraz-go-sdk/accounts"
	"github.com/odrazdotxyz/odraz-go-sdk/files"

	"github.com/odrazdotxyz/archive-companion/fakefs"
)

// 1. Two tabs saving a target at once: each target is opened with its own keys.
func TestTargetChangesTakeTurns(t *testing.T) {
	for _, second := range []string{"PUT", "DELETE"} {
		r := newTargetRig(t)
		sess := r.srv.sessions["sid"]
		var mu sync.Mutex
		used := map[string]string{} // bucket -> key id it was last opened with
		reached, gate := make(chan struct{}), make(chan struct{})
		var once sync.Once
		r.srv.openTarget = func(ctx context.Context, store accounts.SecretStore, acc accounts.Account) (files.FS, error) {
			if store == sess.store && acc.Config["bucket"] == "one" {
				once.Do(func() { close(reached); <-gate }) // the keys are saved, not yet read
			}
			id, err := store.Get(ctx, acc.ID, accounts.SecretUsername)
			if err != nil {
				return nil, err
			}
			mu.Lock()
			used[acc.Config["bucket"]] = string(id)
			mu.Unlock()
			return r.buckets.get(acc.Config["bucket"]), nil
		}
		body := func(bucket string) map[string]any {
			b := targetBody(bucket, goodSecret)
			b["accessKeyId"] = "id-" + bucket
			return b
		}
		first, other := make(chan struct{}), make(chan struct{})
		go func() { defer close(first); r.call("PUT", targetPath, body("one")) }()
		await(t, reached)
		go func() {
			defer close(other)
			if second == "PUT" {
				r.call("PUT", targetPath, body("two"))
			} else {
				r.call("DELETE", targetPath, nil)
			}
		}()
		time.Sleep(50 * time.Millisecond)
		close(gate)
		await(t, first)
		await(t, other)
		if used["one"] != "id-one" {
			t.Errorf("%s: bucket one was opened with %s", second, used["one"])
		}
		got := sess.storageTarget()
		stored, err := sess.store.Get(context.Background(), targetID, accounts.SecretUsername)
		switch {
		case second == "DELETE" && (got != nil || err == nil):
			t.Errorf("the removal was undone: %v, key %s", got, stored)
		case second == "PUT" && (got == nil || got.desc.Bucket != "two" || string(stored) != "id-two"):
			t.Errorf("the later target did not win: %+v, key %s", got, stored)
		}
	}
}

// 2. The rules hold after a restart too, and keys of a target that is not reopened are not kept.
func TestRestoredTargetObeysTheRules(t *testing.T) {
	for name, openFails := range map[string]bool{"now refused": false, "cannot be opened": true} {
		path, k := t.TempDir()+"/sessions", key(t)
		open := func(allow bool) (*Server, *buckets) {
			st, err := NewFileStore(path, k)
			if err != nil {
				t.Fatal(err)
			}
			s, b := New(Config{Store: st, Archive: ArchiveConfig{AllowPrivate: allow}}), &buckets{}
			s.openTarget = b.open
			return s, b
		}
		s, _ := open(true)
		sess := s.newSession(httptest.NewRecorder())
		s.persist(sess)
		endpoint := "http://s3.example.invalid"
		if openFails {
			endpoint = "https://s3.example.invalid"
		}
		req := httptest.NewRequest("PUT", targetPath, strings.NewReader(`{"endpoint":"`+endpoint+`","bucket":"mine","accessKeyId":"`+keyID+`","secretAccessKey":"`+goodSecret+`"}`))
		rec := httptest.NewRecorder()
		s.handleTargetPut(rec, req, sess)
		if rec.Code != 200 {
			t.Fatal(rec.Code, rec.Body)
		}
		again, b := open(false)
		if openFails {
			again.openTarget = func(context.Context, accounts.SecretStore, accounts.Account) (files.FS, error) {
				return nil, errors.New("no")
			}
		}
		restored := again.restore(context.Background(), sess.id)
		if restored == nil || restored.storageTarget() != nil || len(b.opened) != 0 {
			t.Fatalf("%s: %+v, opened %v", name, restored, b.opened)
		}
		if _, err := restored.store.Get(context.Background(), targetID, accounts.SecretPassword); err == nil {
			t.Errorf("%s: the keys stayed", name)
		}
	}
}

// 3. What was refused is not described: it would tell what internal names resolve to.
func TestBlockedAddressIsNotNamed(t *testing.T) {
	r := newArchiveRig(t)
	refusal := func(string, string) error {
		return fmt.Errorf("Put: dial tcp 10.9.8.7:443: %w", errTargetBlocked)
	}
	r.target.Before = refusal
	answers := []string{}
	_, body := r.call("POST", targetPath+"/check", nil)
	answers = append(answers, body)
	j := r.run(jobBody("archive", item("path", photo)))
	answers = append(answers, j.Items[0].Error+" "+j.Items[0].Code)
	blocked := fakefs.New()
	blocked.Before = refusal
	r.buckets.m["inside"] = blocked
	_, body = r.call("PUT", targetPath, targetBody("inside", goodSecret))
	for _, a := range append(answers, body) {
		if strings.Contains(a, "10.9.8.7") || !strings.Contains(a, "target_blocked") {
			t.Errorf("%s", a)
		}
	}
}

// 4. Users whose drives share an id do not wait for each other, and nothing is kept of a lock nobody holds.
func TestManifestLockIsPerUser(t *testing.T) {
	r := newArchiveRig(t)
	bob := newDrives()
	bob.drives[0].OwnerID = "bob"
	if err := bob.fs["personal"].Mkdir(context.Background(), "/Pictures"); err != nil {
		t.Fatal(err)
	}
	r.connect("mem", bob) // the same server and drive id, another user
	unlock := r.srv.lockManifest("mem", "alice", "personal")
	done := make(chan int, 1)
	go func() {
		code, _ := r.call("PUT", "/api/v1/photos/folder?acct=mem&drive=personal&folder=/Pictures", nil)
		done <- code
	}()
	select {
	case code := <-done:
		if code != http.StatusOK {
			t.Error(code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("bob waited for alice's manifest")
	}
	// And bob's own does hold bob up.
	mine := r.srv.lockManifest("mem", "bob", "personal")
	go func() {
		code, _ := r.call("DELETE", "/api/v1/photos/folder?acct=mem&drive=personal", nil)
		done <- code
	}()
	select {
	case <-done:
		t.Error("bob's change did not wait for bob's lock")
	case <-time.After(50 * time.Millisecond):
	}
	mine()
	<-done
	unlock()
	r.srv.manifestMu.Lock()
	defer r.srv.manifestMu.Unlock()
	if n := len(r.srv.manifests); n != 0 {
		t.Errorf("%d locks kept", n)
	}
}

// 5. A job with something wrong in it is refused whole.
func TestJobRefusesBadIDsAndRepeatedRescans(t *testing.T) {
	r := newArchiveRig(t)
	good := "01BX5ZZKBKACTAV9WEVGEMMVRZ"
	for name, c := range map[string]struct {
		body any
		code int
		want string
	}{
		"restore": {jobBody("restore", item("id", good), item("id", "not-an-id")), 422, "bad_record"},
		"delete":  {jobBody("delete", item("id", "../x")), 422, "bad_record"},
		"rescan":  {jobBody("rescan", item(), item()), 400, "invalid_path"},
	} {
		if code, body := r.call("POST", jobsPath, c.body); code != c.code || !strings.Contains(body, c.want) {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
	if n := len(r.srv.jobs.List("sid")); n != 0 {
		t.Errorf("%d queued", n)
	}
	// Two drives are two rescans.
	r.connect("second", newDrives())
	r.run(jobBody("rescan", item(), map[string]any{"acct": "second", "drive": "personal"}))
}

// 6. Every drive that cannot be read is told of.
func TestItemsReportsEveryBrokenDrive(t *testing.T) {
	r := newArchiveRig(t)
	c := newDrives()
	c.drives = []files.Drive{{ID: "one", Kind: files.DrivePersonal, OwnerID: "alice"}, {ID: "two", Kind: files.DrivePersonal, OwnerID: "alice"}}
	for _, id := range []string{"one", "two"} {
		broken := fakefs.New()
		broken.Before = func(op, _ string) error {
			if op == "list" {
				return errors.New("broken " + id)
			}
			return nil
		}
		c.fs[id] = broken
	}
	r.connect("mem", c)
	got, body := r.items()
	if msg := got.Errors["mem"]; !strings.Contains(msg, "one: broken one") || !strings.Contains(msg, "two: broken two") {
		t.Errorf("%s", body)
	}
}
