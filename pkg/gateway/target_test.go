package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	odraz "github.com/odrazdotxyz/odraz-go-sdk"
	"github.com/odrazdotxyz/odraz-go-sdk/accounts"
	"github.com/odrazdotxyz/odraz-go-sdk/files"

	"github.com/odrazdotxyz/archive-companion/fakefs"
)

const (
	keyID      = "AKIA-MARKER-ID"
	goodSecret = "MARKER-good-secret"
	badSecret  = "MARKER-bad-secret"
)

// buckets fakes the object stores behind S3 targets, one per bucket name.
type buckets struct {
	mu     sync.Mutex
	m      map[string]*fakefs.FS
	opened []accounts.Account
}

func (b *buckets) get(name string) *fakefs.FS {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.m == nil {
		b.m = map[string]*fakefs.FS{}
	}
	if b.m[name] == nil {
		b.m[name] = fakefs.New()
	}
	return b.m[name]
}

// open stands in for the S3 adapter: the wrong secret is refused by every call, with a message that (unlike
// the real one) repeats the keys.
func (b *buckets) open(ctx context.Context, store accounts.SecretStore, acc accounts.Account) (files.FS, error) {
	id, err := store.Get(ctx, acc.ID, accounts.SecretUsername)
	if err != nil {
		return nil, err
	}
	secret, err := store.Get(ctx, acc.ID, accounts.SecretPassword)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	b.opened = append(b.opened, acc)
	b.mu.Unlock()
	if string(secret) != goodSecret {
		refused := fakefs.New()
		refused.Before = func(string, string) error { return fmt.Errorf("s3: %s/%s refused: %w", id, secret, odraz.ErrAuth) }
		return refused, nil
	}
	return b.get(acc.Config["bucket"]), nil
}

type targetRig struct {
	*rig
	buckets *buckets
	logs    *bytes.Buffer
	handler http.Handler
}

func newTargetRig(t *testing.T) *targetRig {
	t.Helper()
	r := &targetRig{rig: newRig(t, nil), buckets: &buckets{}, logs: &bytes.Buffer{}}
	r.srv.log = slog.New(slog.NewJSONHandler(r.logs, nil))
	r.srv.openTarget = r.buckets.open
	sess := r.srv.sessions["sid"]
	sess.id, sess.store = "sid", r.srv.store.Secrets("sid")
	r.handler = r.srv.Handler()
	return r
}

// call does one request as the signed-in browser.
func (r *targetRig) call(method, path string, body any) (int, string) {
	r.t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			r.t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rd)
	req.AddCookie(r.cook)
	req.Header.Set("X-Requested-With", "odraz")
	rec := httptest.NewRecorder()
	r.handler.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func targetBody(bucket, secret string) map[string]any {
	return map[string]any{"endpoint": "S3.Example.invalid/", "bucket": bucket, "prefix": "/photos/", "region": "eu",
		"accessKeyId": keyID, "secretAccessKey": secret}
}

const targetPath = "/api/v1/archive/target"

func TestTargetConnectCheckRemove(t *testing.T) {
	r := newTargetRig(t)
	if code, body := r.call("GET", targetPath, nil); code != 200 || !strings.Contains(body, `"configured":false`) {
		t.Fatalf("before: %d %s", code, body)
	}
	if code, body := r.call("POST", targetPath+"/check", nil); code != 409 || !strings.Contains(body, `"no_target"`) {
		t.Fatalf("check without a target: %d %s", code, body)
	}
	code, body := r.call("PUT", targetPath, targetBody("mine", goodSecret))
	var got map[string]any
	if err := json.Unmarshal([]byte(body), &got); code != 200 || err != nil {
		t.Fatalf("put: %d %s", code, body)
	}
	for k, want := range map[string]any{"configured": true, "endpoint": "https://s3.example.invalid", "bucket": "mine", "prefix": "photos", "region": "eu", "persistent": false} {
		if got[k] != want {
			t.Errorf("%s = %v, want %v", k, got[k], want)
		}
	}
	if acc := r.buckets.opened[len(r.buckets.opened)-1]; acc.ID != targetID || acc.Config["endpoint"] != "https://s3.example.invalid" || acc.Config["region"] != "eu" || acc.Config["prefix"] != "photos" {
		t.Errorf("account: %+v", acc)
	}
	if files := r.buckets.get("mine").Files(); len(files) != 0 {
		t.Errorf("the check left %v", files)
	}
	if code, body := r.call("POST", targetPath+"/check", nil); code != 200 {
		t.Errorf("check: %d %s", code, body)
	}
	if code, body := r.call("DELETE", targetPath, nil); code != 200 || !strings.Contains(body, `"configured":false`) {
		t.Errorf("delete: %d %s", code, body)
	}
	sess := r.srv.sessions["sid"]
	if _, err := sess.store.Get(context.Background(), targetID, accounts.SecretPassword); sess.storageTarget() != nil || err == nil {
		t.Error("the target or its secret stayed")
	}
}

func TestTargetNeedsSessionAndHeader(t *testing.T) {
	r := newTargetRig(t)
	for _, method := range []string{"GET", "PUT", "DELETE"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, targetPath, nil)
		req.Header.Set("X-Requested-With", "odraz")
		r.handler.ServeHTTP(rec, req)
		if rec.Code != 401 {
			t.Errorf("%s without a session: %d", method, rec.Code)
		}
		if method != "GET" {
			rec = httptest.NewRecorder()
			req = httptest.NewRequest(method, targetPath, nil)
			req.AddCookie(r.cook)
			r.handler.ServeHTTP(rec, req)
			if rec.Code != 403 {
				t.Errorf("%s without the header: %d", method, rec.Code)
			}
		}
	}
}

func TestTargetSecretNeverComesBack(t *testing.T) {
	r := newTargetRig(t)
	var seen []string
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{"PUT", targetPath, targetBody("mine", badSecret)},
		{"PUT", targetPath, targetBody("mine", goodSecret)},
		{"GET", targetPath, nil},
		{"POST", targetPath + "/check", nil},
		{"GET", "/api/v1/me", nil},
		{"PUT", targetPath, "not an object " + goodSecret},
		{"PUT", targetPath, map[string]any{"endpoint": "https://" + keyID + ":" + goodSecret + "@h", "bucket": "b", "accessKeyId": keyID, "secretAccessKey": goodSecret}},
		{"DELETE", targetPath, nil},
	} {
		_, body := r.call(c.method, c.path, c.body)
		seen = append(seen, body)
	}
	r.buckets.get("mine").Before = func(string, string) error { return errors.New("broken: " + keyID + " " + goodSecret) }
	_, body := r.call("PUT", targetPath, targetBody("mine", goodSecret))
	seen = append(seen, body, r.logs.String())
	for _, s := range seen {
		if strings.Contains(s, "MARKER") {
			t.Errorf("a key came back: %s", s)
		}
	}
}

func TestTargetWrongKeysKeepTheSession(t *testing.T) {
	r := newTargetRig(t)
	code, body := r.call("PUT", targetPath, targetBody("mine", badSecret))
	if code != 422 || !strings.Contains(body, `"target_auth"`) {
		t.Fatalf("%d %s", code, body)
	}
	if code, body := r.call("GET", "/api/v1/me", nil); code != 200 || !strings.Contains(body, `"authenticated":true`) {
		t.Errorf("signed out: %d %s", code, body)
	}
}

func TestFailedPutKeepsTheOldTarget(t *testing.T) {
	r := newTargetRig(t)
	if code, body := r.call("PUT", targetPath, targetBody("mine", goodSecret)); code != 200 {
		t.Fatal(code, body)
	}
	r.call("PUT", targetPath, targetBody("other", badSecret))
	_, body := r.call("GET", targetPath, nil)
	secret, err := r.srv.sessions["sid"].store.Get(context.Background(), targetID, accounts.SecretPassword)
	if !strings.Contains(body, `"bucket":"mine"`) || err != nil || string(secret) != goodSecret {
		t.Errorf("%s, secret %q %v", body, secret, err)
	}
	if code, body := r.call("POST", targetPath+"/check", nil); code != 200 {
		t.Errorf("check: %d %s", code, body)
	}
}

func TestTargetRequestIsChecked(t *testing.T) {
	r := newTargetRig(t)
	for name, change := range map[string]func(map[string]any){
		"no key id": func(b map[string]any) { delete(b, "accessKeyId") },
		"no secret": func(b map[string]any) { b["secretAccessKey"] = "" },
		"no bucket": func(b map[string]any) { b["bucket"] = " " },
		"a path":    func(b map[string]any) { b["endpoint"] = "https://h/path" },
		"huge":      func(b map[string]any) { b["prefix"] = strings.Repeat("p", 70<<10) },
	} {
		b := targetBody("mine", goodSecret)
		change(b)
		if code, body := r.call("PUT", targetPath, b); code != 400 || !strings.Contains(body, `"invalid_path"`) {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
	if len(r.buckets.opened) != 0 {
		t.Errorf("something was opened: %v", r.buckets.opened)
	}
}

var internalEndpoints = []string{"https://127.0.0.1", "https://[::1]:9000", "https://169.254.169.254", "https://10.0.0.5", "https://localhost:9000"}

func TestTargetRefusesInternalAddresses(t *testing.T) {
	r := newTargetRig(t)
	for _, endpoint := range internalEndpoints {
		b := targetBody("mine", goodSecret)
		b["endpoint"] = endpoint
		if code, body := r.call("PUT", targetPath, b); code != 400 || !strings.Contains(body, `"target_blocked"`) {
			t.Errorf("%s: %d %s", endpoint, code, body)
		}
	}
	if len(r.buckets.opened) != 0 {
		t.Errorf("opened: %v", r.buckets.opened)
	}
	r.srv.cfg.Archive.AllowPrivate = true
	for _, endpoint := range append([]string{"http://127.0.0.1:9000"}, internalEndpoints...) {
		b := targetBody("mine", goodSecret)
		b["endpoint"] = endpoint
		if code, body := r.call("PUT", targetPath, b); code != 200 {
			t.Errorf("allowed %s: %d %s", endpoint, code, body)
		}
	}
}

func TestTargetRefusesPlainHTTP(t *testing.T) {
	r := newTargetRig(t)
	b := targetBody("mine", goodSecret)
	b["endpoint"] = "http://s3.example.invalid"
	if code, body := r.call("PUT", targetPath, b); code != 400 || !strings.Contains(body, `"target_blocked"`) || len(r.buckets.opened) != 0 {
		t.Errorf("%d %s", code, body)
	}
}

// The real way of opening a target refuses the address when it is dialled, so a name that changes after it was
// looked up reaches nothing internal.
func TestRealTargetCannotDialInside(t *testing.T) {
	var reached atomic.Int64
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			reached.Add(1)
			c.Close()
		}
	}()
	s := New(Config{})
	store := s.store.Secrets("x")
	acc, err := accounts.Configure(context.Background(), store, accounts.Account{ID: targetID, Adapter: "s3"}, "access-key",
		map[string]string{"endpoint": "http://" + listener.Addr().String(), "bucket": "bucket", "username": "k", "password": "s"})
	if err != nil {
		t.Fatal(err)
	}
	fs, err := s.openTarget(context.Background(), store, acc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fs.List(context.Background(), "/"); !errors.Is(err, errTargetBlocked) {
		t.Errorf("got %v", err)
	}
	if n := reached.Load(); n != 0 {
		t.Errorf("%d connections were made", n)
	}
}

func TestTargetIsNotADrive(t *testing.T) {
	r := newTargetRig(t)
	if code, body := r.call("PUT", targetPath, targetBody("mine", goodSecret)); code != 200 {
		t.Fatal(code, body)
	}
	for _, path := range []string{"/api/v1/drives", "/api/v1/photos/config", "/api/v1/photos", "/api/v1/me"} {
		if _, body := r.call("GET", path, nil); strings.Contains(body, targetID) || strings.Contains(body, "mine") {
			t.Errorf("%s shows the target: %s", path, body)
		}
	}
	if code, _ := r.call("GET", "/api/v1/list?acct="+targetID+"&drive=default", nil); code != 404 {
		t.Errorf("listing the target: %d", code)
	}
	// A session with only a target is not signed in.
	sess := r.srv.sessions["sid"]
	sess.accts = map[string]*account{}
	if sess.signedIn() {
		t.Error("signed in by a target")
	}
}

func TestDisconnectCannotNameTheTarget(t *testing.T) {
	r := newTargetRig(t)
	if code, body := r.call("PUT", targetPath, targetBody("mine", goodSecret)); code != 200 {
		t.Fatal(code, body)
	}
	if code, _ := r.call("POST", "/auth/disconnect?backend="+targetID, nil); code != 400 {
		t.Errorf("disconnect: %d", code)
	}
	if code, body := r.call("POST", targetPath+"/check", nil); code != 200 {
		t.Errorf("the target was harmed: %d %s", code, body)
	}
}

func TestTargetSurvivesRestart(t *testing.T) {
	path, k := t.TempDir()+"/sessions", key(t)
	open := func() (*Server, *buckets) {
		st, err := NewFileStore(path, k)
		if err != nil {
			t.Fatal(err)
		}
		s, b := New(Config{Store: st}), &buckets{}
		s.openTarget = b.open
		return s, b
	}
	s, _ := open()
	sess := s.newSession(httptest.NewRecorder())
	s.persist(sess)
	req := httptest.NewRequest("PUT", targetPath, strings.NewReader(`{"endpoint":"s3.example.invalid","bucket":"mine","accessKeyId":"`+keyID+`","secretAccessKey":"`+goodSecret+`"}`))
	rec := httptest.NewRecorder()
	s.handleTargetPut(rec, req, sess)
	if rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body)
	}
	again, b := open()
	restored := again.restore(context.Background(), sess.id)
	if restored == nil || restored.storageTarget() == nil || restored.storageTarget().desc.Bucket != "mine" || restored.storageTarget().desc.Endpoint != "https://s3.example.invalid" || len(b.opened) != 1 {
		t.Fatalf("not restored: %+v, opened %v", restored, b.opened)
	}
}
