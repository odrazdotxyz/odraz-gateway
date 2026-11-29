package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	odraz "github.com/odrazdotxyz/odraz-go-sdk"
	"github.com/odrazdotxyz/odraz-go-sdk/files"

	archive "github.com/odrazdotxyz/archive-companion"
	"github.com/odrazdotxyz/archive-companion/fakefs"
)

// drivesClient is a storage server with drives in memory.
type drivesClient struct {
	drives []files.Drive
	fs     map[string]*fakefs.FS
}

func (c drivesClient) Drives(context.Context) ([]files.Drive, error) { return c.drives, nil }
func (c drivesClient) OpenDrive(_ context.Context, id string) (files.FS, error) {
	if f := c.fs[id]; f != nil {
		return f, nil
	}
	return nil, odraz.ErrNotFound
}

func newDrives() drivesClient {
	return drivesClient{
		drives: []files.Drive{
			{ID: "personal", Name: "Alice", Kind: files.DrivePersonal, OwnerID: "alice"},
			{ID: "team", Name: "Team", Kind: files.DriveProject},
			{ID: "locked", Name: "Locked", Kind: files.DrivePersonal, OwnerID: "alice", ReadOnly: true},
		},
		fs: map[string]*fakefs.FS{"personal": fakefs.New(), "team": fakefs.New(), "locked": fakefs.New()},
	}
}

type archiveRig struct {
	*targetRig
	drive  *fakefs.FS // the personal drive
	target *fakefs.FS // the bucket "mine"
	photo  []byte
}

const photo = "/Pictures/a.png"

func picture(w, h int) []byte {
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewGray(image.Rect(0, 0, w, h)))
	return b.Bytes()
}

// connect puts an in-memory server called id in the rig's session.
func (r *archiveRig) connect(id string, c drivesClient) {
	sess := r.srv.sessions["sid"]
	sess.mu.Lock()
	defer sess.mu.Unlock()
	sess.accts[id] = &account{backend: Backend{ID: id, Vendor: "nextcloud", URL: "https://cloud.example.org"}, user: "alice", client: c, drives: map[string]files.FS{}}
}

// newArchiveRig is a signed-in session with a photo on its drive and a connected target.
func newArchiveRig(t *testing.T) *archiveRig {
	t.Helper()
	r := &archiveRig{targetRig: newTargetRig(t), photo: picture(60, 40)}
	c := newDrives()
	r.drive, r.target = c.fs["personal"], r.buckets.get("mine")
	r.drive.Put(photo, r.photo)
	r.connect("mem", c)
	if code, body := r.call("PUT", targetPath, targetBody("mine", goodSecret)); code != 200 {
		t.Fatal(code, body)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = r.srv.Close(c)
	})
	return r
}

const jobsPath = "/api/v1/archive/jobs"

type jobItem struct {
	Acct, Drive, Path, ID, State, Stage, Error, Code string
	Result                                           map[string]any
}

type jobReply struct {
	ID, Kind, State, Created string
	Items                    []jobItem
}

func item(extra ...string) map[string]any {
	m := map[string]any{"acct": "mem", "drive": "personal"}
	for i := 0; i+1 < len(extra); i += 2 {
		m[extra[i]] = extra[i+1]
	}
	return m
}

func jobBody(kind string, items ...map[string]any) map[string]any {
	return map[string]any{"kind": kind, "items": items}
}

// submit starts a job and returns it as accepted.
func (r *archiveRig) submit(body any) jobReply {
	r.t.Helper()
	code, out := r.call("POST", jobsPath, body)
	var j jobReply
	if err := json.Unmarshal([]byte(out), &j); code != 202 || err != nil || j.ID == "" {
		r.t.Fatalf("submit: %d %s", code, out)
	}
	return j
}

// ended waits for a job, also of a session that is gone.
func (r *archiveRig) ended(id string) jobReply {
	r.t.Helper()
	for range 3000 {
		j, ok := r.srv.jobs.Get("sid", id)
		if !ok {
			r.t.Fatal("no such job")
		}
		if j.State == "done" || j.State == "cancelled" {
			data, _ := json.Marshal(toJobJSON(j))
			var out jobReply
			if err := json.Unmarshal(data, &out); err != nil {
				r.t.Fatal(err)
			}
			return out
		}
		time.Sleep(2 * time.Millisecond)
	}
	r.t.Fatal("the job did not end")
	return jobReply{}
}

func (r *archiveRig) run(body any) jobReply {
	r.t.Helper()
	return r.ended(r.submit(body).ID)
}

func (r *archiveRig) archived() string {
	r.t.Helper()
	j := r.run(jobBody("archive", item("path", photo)))
	if len(j.Items) != 1 || j.Items[0].State != "done" {
		r.t.Fatalf("%+v", j)
	}
	id, _ := j.Items[0].Result["id"].(string)
	if id == "" {
		r.t.Fatalf("no id: %+v", j)
	}
	return id
}

// holdUpload blocks the upload of an original: started is closed when it is there, release lets it go on.
func (r *archiveRig) holdUpload() (started chan struct{}, release func()) {
	started = make(chan struct{})
	gate := make(chan struct{})
	var once, open sync.Once
	r.target.Before = func(op, p string) error {
		if op == "write" && strings.HasSuffix(p, "/a.png") {
			once.Do(func() { close(started); <-gate })
		}
		return nil
	}
	release = func() { open.Do(func() { close(gate) }) }
	r.t.Cleanup(release)
	return started, release
}

func await(t *testing.T, c chan struct{}) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(3 * time.Second):
		t.Fatal("did not happen")
	}
}

func (r *archiveRig) untouched(when string) {
	r.t.Helper()
	if !bytes.Equal(r.drive.Data(photo), r.photo) {
		r.t.Fatalf("%s: the original is gone", when)
	}
	for _, p := range r.drive.Files() {
		if strings.HasPrefix(p, archive.Dir) {
			r.t.Errorf("%s: left on the drive: %s", when, p)
		}
	}
	if left := r.target.Files(); len(left) != 0 {
		r.t.Errorf("%s: left in the target: %v", when, left)
	}
}

func TestArchiveJobMovesTheFile(t *testing.T) {
	r := newArchiveRig(t)
	started, release := r.holdUpload()
	j := r.submit(jobBody("archive", item("path", photo)))
	if j.Kind != "archive" || j.Created == "" || j.Items[0].Path != photo || j.Items[0].Acct != "mem" || j.Items[0].Drive != "personal" {
		t.Errorf("%+v", j)
	}
	await(t, started)
	code, body := r.call("GET", jobsPath+"/"+j.ID, nil)
	if code != 200 || !strings.Contains(body, `"stage":"uploading"`) || !strings.Contains(body, `"state":"running"`) {
		t.Errorf("while uploading: %d %s", code, body)
	}
	release()
	done := r.ended(j.ID)
	id, _ := done.Items[0].Result["id"].(string)
	if done.Items[0].State != "done" || r.drive.Has(photo) || !r.drive.Has(archive.RecordPath(id)) {
		t.Fatalf("%+v, drive %v", done, r.drive.Files())
	}
	if d, ok, err := archive.ReadTarget(context.Background(), r.drive); !ok || err != nil || d.Bucket != "mine" || d.Endpoint != "https://s3.example.invalid" {
		t.Errorf("manifest: %+v %v %v", d, ok, err)
	}
	if code, body := r.call("GET", jobsPath, nil); code != 200 || !strings.Contains(body, j.ID) {
		t.Errorf("list: %d %s", code, body)
	}
}

func TestOneBadItemDoesNotStopTheRest(t *testing.T) {
	r := newArchiveRig(t)
	r.drive.Put("/note.txt", []byte("x"))
	j := r.run(jobBody("archive", item("path", "/gone.png"), item("path", "/note.txt"), item("path", photo)))
	got := []string{}
	for _, i := range j.Items {
		got = append(got, i.State+" "+i.Code)
	}
	if want := []string{"failed not_found", "failed not_media", "done "}; !slices.Equal(got, want) || j.State != "done" {
		t.Errorf("%v (%s)", got, j.State)
	}
}

func TestRestoreDeleteRescanJobs(t *testing.T) {
	r := newArchiveRig(t)
	id := r.archived()
	if err := r.drive.Delete(context.Background(), archive.RecordPath(id), false); err != nil {
		t.Fatal(err)
	}
	r.target.Put("/odraz/orphan-test", []byte("not ours"))
	j := r.run(jobBody("rescan", item()))
	if j.Items[0].State != "done" || j.Items[0].Result["rebuilt"] != float64(1) || j.Items[0].Result["orphans"] == nil || j.Items[0].Result["problems"] == nil || !r.drive.Has(archive.RecordPath(id)) {
		t.Fatalf("rescan: %+v", j)
	}
	j = r.run(jobBody("restore", item("id", id)))
	if j.Items[0].State != "done" || j.Items[0].Result["path"] != photo || j.Items[0].Result["copyKept"] != true || !bytes.Equal(r.drive.Data(photo), r.photo) || !r.drive.Has(archive.RecordPath(id)) {
		t.Fatalf("restore: %+v", j)
	}
	if again := r.archived(); again != id {
		t.Fatalf("archived again as %s, was %s", again, id)
	}
	j = r.run(jobBody("delete", item("id", id)))
	if j.Items[0].State != "done" || r.drive.Has(archive.RecordPath(id)) {
		t.Fatalf("delete: %+v", j)
	}
}

func TestCallerThumbnailArrives(t *testing.T) {
	r := newArchiveRig(t)
	r.drive.Put("/clip.mp4", []byte("not really a video"))
	it := map[string]any{"acct": "mem", "drive": "personal", "path": "/clip.mp4", "thumbnail": picture(20, 10)} // JSON: base64
	j := r.run(jobBody("archive", it))
	id, _ := j.Items[0].Result["id"].(string)
	rec, err := archive.ParseRecord(r.drive.Data(archive.RecordPath(id)), archive.DriveKey("https://cloud.example.org", "alice", "personal"))
	if err != nil || rec.Thumb.Placeholder || rec.Thumb.W != 20 || rec.Thumb.H != 10 {
		t.Errorf("%+v %v (%+v)", rec.Thumb, err, j)
	}
}

func TestJobRequestLimits(t *testing.T) {
	r := newArchiveRig(t)
	many := make([]map[string]any, 501)
	for i := range many {
		many[i] = item("path", photo)
	}
	big := item("path", photo)
	big["thumbnail"] = make([]byte, 2<<20+1)
	huge := item("path", strings.Repeat("a", 17<<20))
	thumbOnRestore := item("id", "x")
	thumbOnRestore["thumbnail"] = []byte("x")
	for name, c := range map[string]struct {
		body any
		code int
		want string
	}{
		"no items":          {jobBody("archive"), 400, "invalid_path"},
		"too many":          {jobBody("archive", many...), 400, "invalid_path"},
		"kind":              {jobBody("move", item("path", photo)), 400, "invalid_path"},
		"not JSON":          {"x", 400, "invalid_path"},
		"archive without":   {jobBody("archive", item()), 400, "invalid_path"},
		"archive with id":   {jobBody("archive", item("path", photo, "id", "x")), 400, "invalid_path"},
		"restore without":   {jobBody("restore", item()), 400, "invalid_path"},
		"delete with path":  {jobBody("delete", item("path", photo, "id", "x")), 400, "invalid_path"},
		"rescan with path":  {jobBody("rescan", item("path", photo)), 400, "invalid_path"},
		"restore thumbnail": {jobBody("restore", thumbOnRestore), 400, "invalid_path"},
		"big thumbnail":     {jobBody("archive", big), 413, "too_large"},
		"big body":          {jobBody("archive", huge), 413, "too_large"},
		"unknown server":    {jobBody("archive", map[string]any{"acct": "no", "drive": "personal", "path": photo}), 404, "not_found"},
		"unknown drive":     {jobBody("archive", item("path", photo), map[string]any{"acct": "mem", "drive": "no", "path": photo}), 404, "not_found"},
	} {
		code, body := r.call("POST", jobsPath, c.body)
		if code != c.code || !strings.Contains(body, `"`+c.want+`"`) {
			t.Errorf("%s: %d %.200s", name, code, body)
		}
	}
	if got := r.srv.jobs.List("sid"); len(got) != 0 {
		t.Fatalf("queued: %d", len(got))
	}
	started, release := r.holdUpload()
	r.submit(jobBody("archive", item("path", photo)))
	await(t, started)
	for range 3 {
		r.submit(jobBody("rescan", item()))
	}
	if code, body := r.call("POST", jobsPath, jobBody("rescan", item())); code != 429 || !strings.Contains(body, `"busy"`) {
		t.Errorf("a fifth job: %d %s", code, body)
	}
	release()
}

func TestNoTarget(t *testing.T) {
	r := newArchiveRig(t)
	r.call("DELETE", targetPath, nil)
	if code, body := r.call("POST", jobsPath, jobBody("archive", item("path", photo))); code != 409 || !strings.Contains(body, `"no_target"`) || len(r.srv.jobs.List("sid")) != 0 {
		t.Errorf("%d %s", code, body)
	}
}

func TestOnlyPersonalWritableDrives(t *testing.T) {
	r := newArchiveRig(t)
	for _, drive := range []string{"team", "locked"} {
		it := map[string]any{"acct": "mem", "drive": drive, "path": photo}
		if code, body := r.call("POST", jobsPath, jobBody("archive", it)); code != 403 || !strings.Contains(body, `"permission"`) {
			t.Errorf("%s: %d %s", drive, code, body)
		}
	}
}

func TestDriveKeyUsesOwnerAndCanonicalURL(t *testing.T) {
	s := New(Config{})
	key := func(vendor, url, canonical, owner, login string) (string, error) {
		c := newDrives()
		c.drives[0].OwnerID = owner
		sess := &session{accts: map[string]*account{"a": {backend: Backend{ID: "a", Vendor: vendor, URL: url, CanonicalURL: canonical}, user: login, client: c, drives: map[string]files.FS{}}}}
		src, err := s.archiveSource(context.Background(), sess, "a", "personal")
		return src.DriveKey, err
	}
	first, err := key("nextcloud", "https://cloud.example.org", "", "u1", "alice")
	if err != nil || first != archive.DriveKey("https://cloud.example.org", "u1", "personal") {
		t.Fatal(first, err)
	}
	if again, _ := key("nextcloud", "http://nextcloud:80", "https://cloud.example.org", "u1", "alice@example.org"); again != first {
		t.Error("the same user through another address and login has another key")
	}
	if other, _ := key("nextcloud", "https://cloud.example.org", "", "u2", "alice"); other == first {
		t.Error("two users share a key")
	}
	if _, err := key("nextcloud", "https://cloud.example.org", "", "", "alice"); !errors.Is(err, odraz.ErrUnsupported) {
		t.Errorf("a Nextcloud drive without an owner: %v", err)
	}
	if got, err := key("opencloud", "https://cloud.example.org", "", "", "alice"); err != nil || got != archive.DriveKey("https://cloud.example.org", "", "personal") {
		t.Errorf("OpenCloud drive ids are the users' own: %s %v", got, err)
	}
}

func TestTargetAuthIsNotSignOut(t *testing.T) {
	r := newArchiveRig(t)
	r.target.Before = func(string, string) error { return fmt.Errorf("revoked %s: %w", goodSecret, odraz.ErrAuth) }
	j := r.run(jobBody("archive", item("path", photo)))
	if i := j.Items[0]; i.State != "failed" || i.Code != "target_auth" || strings.Contains(i.Error, "MARKER") {
		t.Errorf("%+v", j)
	}
	if _, body := r.call("GET", "/api/v1/me", nil); !strings.Contains(body, `"authenticated":true`) {
		t.Error("signed out")
	}
	// A server that refuses the user is the user's sign-in.
	r.target.Before = nil
	r.drive.Before = func(op, p string) error {
		if op == "read" && p == photo {
			return odraz.ErrAuth
		}
		return nil
	}
	if j = r.run(jobBody("archive", item("path", photo))); j.Items[0].Code != "auth" {
		t.Errorf("the drive's refusal: %+v", j)
	}
}

func TestGuardedTargetKeepsTheTwoSidesApart(t *testing.T) {
	g := guardTarget(fakefs.New(), "k", "s")
	ctx := context.Background()
	// A source that fails while it is uploaded is not the target's failure.
	err := g.Write(ctx, "/x", iotest.ErrReader(fmt.Errorf("the drive: %w", odraz.ErrAuth)), files.WriteOptions{Size: 1})
	if !errors.Is(err, odraz.ErrAuth) || errors.Is(err, errTargetAuth) {
		t.Errorf("source: %v", err)
	}
	// A target that fails while it is downloaded is.
	rc := g.reader(io.NopCloser(iotest.ErrReader(fmt.Errorf("s: %w", odraz.ErrAuth))))
	if _, err = rc.Read(make([]byte, 1)); !errors.Is(err, errTargetAuth) || errors.Is(err, odraz.ErrAuth) {
		t.Errorf("download: %v", err)
	}
	// The end of a file stays the end of a file.
	if _, err = g.reader(io.NopCloser(strings.NewReader(""))).Read(make([]byte, 1)); err != io.EOF {
		t.Errorf("end: %v", err)
	}
}

func TestSessionEndStopsJobs(t *testing.T) {
	for name, event := range map[string]func(r *archiveRig) (int, string){
		"sign out":   func(r *archiveRig) (int, string) { return r.call("POST", "/auth/logout", nil) },
		"disconnect": func(r *archiveRig) (int, string) { return r.call("POST", "/auth/disconnect?backend=mem", nil) },
		"new target": func(r *archiveRig) (int, string) { return r.call("PUT", targetPath, targetBody("other", goodSecret)) },
		"no target":  func(r *archiveRig) (int, string) { return r.call("DELETE", targetPath, nil) },
	} {
		r := newArchiveRig(t)
		r.connect("other-server", newDrives()) // so that disconnecting one does not end the session
		started, release := r.holdUpload()
		j := r.submit(jobBody("archive", item("path", photo)))
		await(t, started)
		if code, body := event(r); code != 200 {
			t.Fatalf("%s: %d %s", name, code, body)
		}
		release()
		if got := r.ended(j.ID); got.Items[0].State != "cancelled" || got.Items[0].Code != "cancelled" {
			t.Errorf("%s: %+v", name, got)
		}
		r.untouched(name)
	}
}

// Disconnecting one server leaves the work on the others.
func TestDisconnectStopsOnlyThatServersItems(t *testing.T) {
	r := newArchiveRig(t)
	other := newDrives()
	other.fs["personal"].Put("/b.png", r.photo)
	r.connect("second", other)
	started, release := r.holdUpload()
	j := r.submit(jobBody("archive", item("path", photo), map[string]any{"acct": "second", "drive": "personal", "path": "/b.png"}))
	await(t, started)
	r.call("POST", "/auth/disconnect?backend=mem", nil)
	release()
	got := r.ended(j.ID)
	if got.Items[0].State != "cancelled" || got.Items[1].State != "done" || other.fs["personal"].Has("/b.png") {
		t.Errorf("%+v", got)
	}
}

func TestExpiredSessionStopsJobs(t *testing.T) {
	t.Run("its time runs out", func(t *testing.T) {
		r := newArchiveRig(t)
		r.srv.sessions["sid"].created = time.Now().Add(-sessionTTL + 300*time.Millisecond)
		started, release := r.holdUpload()
		j := r.submit(jobBody("archive", item("path", photo)))
		await(t, started)
		time.Sleep(400 * time.Millisecond)
		release()
		if got := r.ended(j.ID); got.Items[0].State == "done" {
			t.Errorf("%+v", got)
		}
		r.untouched("expired")
	})
	t.Run("swept by another sign-in", func(t *testing.T) {
		r := newArchiveRig(t)
		started, release := r.holdUpload()
		j := r.submit(jobBody("archive", item("path", photo)))
		await(t, started)
		r.srv.sessions["sid"].created = time.Now().Add(-sessionTTL - time.Minute)
		r.srv.newSession(httptest.NewRecorder())
		release()
		if got := r.ended(j.ID); got.Items[0].State != "cancelled" {
			t.Errorf("%+v", got)
		}
		r.untouched("swept")
	})
}

func TestAnotherSessionCannotSeeAJob(t *testing.T) {
	r := newArchiveRig(t)
	started, release := r.holdUpload()
	j := r.submit(jobBody("archive", item("path", photo)))
	await(t, started)
	other := r.srv.newSession(httptest.NewRecorder())
	other.accts["mem"] = r.srv.sessions["sid"].accts["mem"]
	mine := r.cook
	r.cook = &http.Cookie{Name: cookieName, Value: other.id}
	for _, method := range []string{"GET", "DELETE"} {
		if code, _ := r.call(method, jobsPath+"/"+j.ID, nil); code != 404 {
			t.Errorf("%s: %d", method, code)
		}
	}
	if _, body := r.call("GET", jobsPath, nil); strings.Contains(body, j.ID) {
		t.Errorf("listed: %s", body)
	}
	r.cook = mine
	if code, body := r.call("DELETE", jobsPath+"/"+j.ID, nil); code != 200 {
		t.Errorf("the owner cancels: %d %s", code, body)
	}
	release()
	if got := r.ended(j.ID); got.State != "cancelled" {
		t.Errorf("%+v", got)
	}
	r.untouched("cancelled")
}

func TestShutdownStopsJobs(t *testing.T) {
	r := newArchiveRig(t)
	r.srv.cfg.Listen = "127.0.0.1:0"
	started, release := r.holdUpload()
	j := r.submit(jobBody("archive", item("path", photo)))
	await(t, started)
	ctx, cancel := context.WithCancel(context.Background())
	ran := make(chan error, 1)
	go func() { ran <- r.srv.Run(ctx) }()
	cancel()
	select {
	case <-ran:
		t.Fatal("Run did not wait for the job to clean up")
	case <-time.After(100 * time.Millisecond):
	}
	release()
	select {
	case err := <-ran:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}
	if got := r.ended(j.ID); got.State != "cancelled" {
		t.Errorf("%+v", got)
	}
	r.untouched("shutdown")
}

func TestManifestWritesDoNotRace(t *testing.T) {
	r := newArchiveRig(t)
	if err := r.drive.Mkdir(context.Background(), "/Pictures"); err != nil {
		t.Fatal(err)
	}
	writing, gate := make(chan struct{}), make(chan struct{})
	var once sync.Once
	r.drive.Before = func(op, p string) error {
		if op == "write" && p == "/.odraz/manifest.json" {
			once.Do(func() { close(writing); <-gate })
		}
		return nil
	}
	j := r.submit(jobBody("archive", item("path", photo)))
	await(t, writing)
	set := make(chan struct{})
	go func() {
		defer close(set)
		if code, body := r.call("PUT", "/api/v1/photos/folder?acct=mem&drive=personal&folder=/Pictures", nil); code != 200 {
			t.Error(code, body)
		}
	}()
	time.Sleep(50 * time.Millisecond)
	close(gate)
	await(t, set)
	r.ended(j.ID)
	text := strings.Join(strings.Fields(string(r.drive.Data("/.odraz/manifest.json"))), "")
	if !strings.Contains(text, `"photos"`) || !strings.Contains(text, `"bucket":"mine"`) {
		t.Errorf("one change was lost: %s", text)
	}
}

func TestDeleteToldTheFileStays(t *testing.T) {
	r := newArchiveRig(t)
	id := r.archived()
	del := func() map[string]any {
		m := item("id", id)
		return map[string]any{"acct": m["acct"], "drive": m["drive"], "id": id, "keepsFile": true}
	}
	j := r.run(jobBody("delete", del()))
	if j.Items[0].State != "failed" || j.Items[0].Code != "file_gone" || !r.drive.Has(archive.RecordPath(id)) || len(r.target.Files()) == 0 {
		t.Fatalf("%+v %v", j, r.target.Files())
	}
	r.run(jobBody("restore", item("id", id)))
	j = r.run(jobBody("delete", del()))
	if j.Items[0].State != "done" || r.drive.Has(archive.RecordPath(id)) || len(r.target.Files()) != 0 || !bytes.Equal(r.drive.Data(photo), r.photo) {
		t.Fatalf("%+v %v", j, r.target.Files())
	}
	for kind, it := range map[string]map[string]any{
		"archive": {"acct": "mem", "drive": "personal", "path": photo, "keepsFile": true},
		"restore": del(),
		"rescan":  {"acct": "mem", "drive": "personal", "keepsFile": true},
	} {
		if code, body := r.call("POST", jobsPath, jobBody(kind, it)); code != 400 || !strings.Contains(body, `"invalid_path"`) {
			t.Errorf("%s: %d %s", kind, code, body)
		}
	}
}

func TestDeleteKeepingTheFileShowsTheCheck(t *testing.T) {
	r := newArchiveRig(t)
	id := r.archived()
	r.run(jobBody("restore", item("id", id)))
	started, gate := make(chan struct{}), make(chan struct{})
	var once, open sync.Once
	release := func() { open.Do(func() { close(gate) }) }
	t.Cleanup(release)
	r.drive.Before = func(op, p string) error {
		if op == "read" && p == photo {
			once.Do(func() { close(started); <-gate })
		}
		return nil
	}
	j := r.submit(jobBody("delete", map[string]any{"acct": "mem", "drive": "personal", "id": id, "keepsFile": true}))
	await(t, started)
	if code, body := r.call("GET", jobsPath+"/"+j.ID, nil); code != 200 || !strings.Contains(body, `"stage":"verifying"`) || !strings.Contains(body, fmt.Sprintf(`"total":%d`, len(r.photo))) {
		t.Errorf("while reading: %d %s", code, body)
	}
	release()
	if done := r.ended(j.ID); done.Items[0].State != "done" {
		t.Fatalf("%+v", done)
	}
}
