package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/odrazdotxyz/odraz-go-sdk/files"

	archive "github.com/odrazdotxyz/archive-companion"
)

const itemsPath, thumbPath = "/api/v1/archive/items", "/api/v1/archive/thumb"

type itemsReply struct {
	Items []struct {
		Acct, Drive, ID, OriginalPath, Kind, TakenAt, ModTime, ArchivedAt, Mime string
		Size                                                                    int64
		Width, Height                                                           int
		Placeholder, Rebuilt, Connected, OnServer                               bool
		ServerPath                                                              string
		Target                                                                  struct{ Endpoint, Bucket, Prefix string }
	}
	Problems  []struct{ Acct, Drive, Path, Error string }
	Errors    map[string]string
	Targets   []struct{ Acct, Drive, Endpoint, Bucket, Prefix string }
	Truncated bool
}

func (r *archiveRig) items() (itemsReply, string) {
	r.t.Helper()
	code, body := r.call("GET", itemsPath, nil)
	var out itemsReply
	if err := json.Unmarshal([]byte(body), &out); code != 200 || err != nil {
		r.t.Fatalf("%d %s", code, body)
	}
	return out, body
}

// second connects another server with one photo on it, archives that and the rig's own photo.
func (r *archiveRig) second() (drivesClient, string, string) {
	r.t.Helper()
	other := newDrives()
	other.fs["personal"].Put("/clip.mp4", []byte("a video"))
	other.fs["personal"].SetModTime("/clip.mp4", time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	r.connect("second", other)
	j := r.run(jobBody("archive", item("path", photo), map[string]any{"acct": "second", "drive": "personal", "path": "/clip.mp4"}))
	a, _ := j.Items[0].Result["id"].(string)
	b, _ := j.Items[1].Result["id"].(string)
	if a == "" || b == "" {
		r.t.Fatalf("%+v", j)
	}
	return other, a, b
}

func TestItemsAcrossDrivesWithoutTarget(t *testing.T) {
	r := newArchiveRig(t)
	if got, body := r.items(); len(got.Items) != 0 || !strings.Contains(body, `"items":[]`) || !strings.Contains(body, `"problems":[]`) || !strings.Contains(body, `"targets":[]`) {
		t.Errorf("empty: %s", body)
	}
	_, first, video := r.second()
	r.call("DELETE", targetPath, nil)
	got, _ := r.items()
	if len(got.Items) != 2 || len(got.Errors) != 0 || got.Truncated {
		t.Fatalf("%+v", got)
	}
	v, p := got.Items[0], got.Items[1] // newest first: the video is dated 2030
	if p.ID != first || p.Acct != "mem" || p.Drive != "personal" || p.OriginalPath != photo || p.Kind != "image" || p.Width != 60 || p.Height != 40 || p.Size != int64(len(r.photo)) || p.ModTime == "" || p.ArchivedAt == "" || p.Placeholder || p.Connected || p.Target.Bucket != "mine" {
		t.Errorf("photo: %+v", p)
	}
	if v.ID != video || v.Acct != "second" || v.Kind != "video" || !v.Placeholder {
		t.Errorf("video: %+v", v)
	}
	if len(got.Targets) != 2 || got.Targets[0].Acct != "mem" || got.Targets[0].Bucket != "mine" || got.Targets[0].Endpoint != "https://s3.example.invalid" || got.Targets[1].Acct != "second" {
		t.Errorf("targets: %+v", got.Targets)
	}
}

func TestItemsMarksConnected(t *testing.T) {
	r := newArchiveRig(t)
	r.archived()
	if got, _ := r.items(); len(got.Items) != 1 || !got.Items[0].Connected {
		t.Errorf("%+v", got)
	}
	r.call("PUT", targetPath, targetBody("other", goodSecret))
	if got, _ := r.items(); got.Items[0].Connected || got.Items[0].Target.Bucket != "mine" {
		t.Errorf("another target: %+v", got.Items[0])
	}
}

func TestOneBrokenDriveOrRecord(t *testing.T) {
	r := newArchiveRig(t)
	other, _, _ := r.second()
	other.fs["personal"].Before = func(op, p string) error {
		if op == "list" {
			return errors.New("the drive is broken")
		}
		return nil
	}
	r.drive.Put(archive.Dir+"/junk.json", []byte("{"))
	r.drive.Put("/.odraz/manifest.json", []byte("{"))
	got, body := r.items()
	if len(got.Items) != 1 || got.Items[0].Acct != "mem" {
		t.Fatalf("%s", body)
	}
	if !strings.Contains(got.Errors["second"], "broken") {
		t.Errorf("errors: %v", got.Errors)
	}
	paths := ""
	for _, p := range got.Problems {
		paths += p.Acct + " " + p.Drive + " " + p.Path + ";"
	}
	if !strings.Contains(paths, "mem personal "+archive.Dir+"/junk.json;") || !strings.Contains(paths, "/.odraz/manifest.json;") {
		t.Errorf("problems: %v", got.Problems)
	}
}

func TestItemsNeverShowCredentials(t *testing.T) {
	r := newArchiveRig(t)
	id := r.archived()
	data := strings.Replace(string(r.drive.Data(archive.RecordPath(id))), "https://s3.example.invalid", "https://k:MARKER@s3.example.invalid", 1)
	r.drive.Put(archive.RecordPath(id), []byte(data))
	got, body := r.items()
	if strings.Contains(body, "MARKER") || len(got.Items) != 1 || got.Items[0].Target.Endpoint != "" || got.Items[0].Connected {
		t.Errorf("%s", body)
	}
}

// counting counts the calls that ask a server for its drives.
type counting struct {
	drivesClient
	asked *atomic.Int64
}

func (c counting) Drives(ctx context.Context) ([]files.Drive, error) {
	c.asked.Add(1)
	return c.drivesClient.Drives(ctx)
}

func TestSecondListingReadsNoRecordAgain(t *testing.T) {
	r := newArchiveRig(t)
	id := r.archived()
	before := r.drive.Reads(archive.RecordPath(id))
	r.items()
	r.items()
	if n := r.drive.Reads(archive.RecordPath(id)) - before; n != 1 {
		t.Errorf("read %d times", n)
	}
}

func TestThumb(t *testing.T) {
	r := newArchiveRig(t)
	id := r.archived()
	c := counting{newDrives(), &atomic.Int64{}}
	c.fs["personal"] = r.drive
	r.srv.sessions["sid"].accts["mem"].client = c
	r.srv.sessions["sid"].accts["mem"].browsers = nil
	get := func(q string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", thumbPath+"?"+q, nil)
		req.AddCookie(r.cook)
		rec := httptest.NewRecorder()
		r.handler.ServeHTTP(rec, req)
		return rec
	}
	q := "acct=mem&drive=personal&id=" + id
	for range 3 {
		rec := get(q)
		if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/jpeg" || rec.Header().Get("Cache-Control") != "private, max-age=300" || rec.Header().Get("X-Content-Type-Options") != "nosniff" || rec.Body.Len() == 0 {
			t.Fatalf("%d %v", rec.Code, rec.Header())
		}
	}
	if n := c.asked.Load(); n != 1 {
		t.Errorf("a gallery's thumbnails asked the server for its drives %d times", n)
	}
	for query, want := range map[string]struct {
		code int
		name string
	}{
		"acct=mem&drive=personal&id=../../x":                    {422, "bad_record"},
		"acct=mem&drive=personal&id=01BX5ZZKBKACTAV9WEVGEMMVRZ": {404, "not_found"},
		"acct=mem&drive=team&id=" + id:                          {403, "permission"},
		"acct=no&drive=personal&id=" + id:                       {404, "not_found"},
	} {
		if rec := get(query); rec.Code != want.code || !strings.Contains(rec.Body.String(), want.name) {
			t.Errorf("%s: %d %s", query, rec.Code, rec.Body)
		}
	}
	r.drive.Put(archive.ThumbPath(id), make([]byte, 1<<20+1))
	if rec := get(q); rec.Code != 422 || rec.Header().Get("Content-Type") == "image/jpeg" {
		t.Errorf("oversized: %d", rec.Code)
	}
	rec := httptest.NewRecorder()
	r.handler.ServeHTTP(rec, httptest.NewRequest("GET", itemsPath, nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("without a session: %d", rec.Code)
	}
}

func TestItemsSayWhatIsOnTheServer(t *testing.T) {
	r := newArchiveRig(t)
	id := r.archived()
	if got, body := r.items(); got.Items[0].OnServer || !strings.Contains(body, `"onServer":false`) || strings.Contains(body, "serverPath") {
		t.Fatalf("archived: %s", body)
	}
	r.run(jobBody("restore", item("id", id)))
	there := func(when string) {
		t.Helper()
		got, body := r.items()
		if len(got.Items) != 1 || !got.Items[0].OnServer || got.Items[0].ServerPath != photo {
			t.Fatalf("%s: %s", when, body)
		}
	}
	there("restored")
	r.call("DELETE", targetPath, nil)
	there("without a target")
	r.srv.cfg.ReadOnly = true
	there("read-only gateway")
	r.drive.Put(photo, []byte("edited"))
	if got, body := r.items(); got.Items[0].OnServer || strings.Contains(body, "serverPath") {
		t.Fatalf("edited: %s", body)
	}
}

func TestItemsWithAnUnreadableFolder(t *testing.T) {
	r := newArchiveRig(t)
	id := r.archived()
	r.run(jobBody("restore", item("id", id)))
	r.drive.Before = func(op, p string) error {
		if op == "list" && p == "/Pictures" {
			return errors.New("the folder is broken")
		}
		return nil
	}
	got, body := r.items()
	if len(got.Items) != 1 || got.Items[0].OnServer || len(got.Problems) != 1 || got.Problems[0].Path != "/Pictures" {
		t.Fatalf("%s", body)
	}
}
