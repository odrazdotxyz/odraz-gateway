package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/odrazdotxyz/odraz-gateway/internal/jobs"
)

// again signs the same user in a second time: another session, the same server account.
func (r *archiveRig) again() (cookie *http.Cookie, id string) {
	first := r.srv.sessions["sid"]
	other := r.srv.newSession(httptest.NewRecorder())
	a := *first.accts["mem"]
	other.accts["mem"] = &a
	other.target = first.target
	return &http.Cookie{Name: cookieName, Value: other.id}, other.id
}

func TestLimitsFollowTheUserAcrossSessions(t *testing.T) {
	r := newArchiveRig(t)
	r.drive.Put("/b.png", r.photo)
	started, release := r.holdUpload()
	r.submit(jobBody("archive", item("path", photo)))
	await(t, started)
	cookie, sid := r.again()
	r.cook = cookie
	second := r.submit(jobBody("archive", item("path", "/b.png")))
	time.Sleep(50 * time.Millisecond)
	if j, _ := r.srv.jobs.Get(sid, second.ID); j.State != jobs.Queued {
		t.Errorf("the same user's second session has a worker of its own: %s", j.State)
	}
	for range 2 {
		r.submit(jobBody("rescan", item()))
	}
	if code, body := r.call("POST", jobsPath, jobBody("rescan", item())); code != 429 || !strings.Contains(body, `"busy"`) {
		t.Errorf("a fifth job of one user: %d %s", code, body)
	}
	release()
}

func TestQueuedThumbnailsAreBounded(t *testing.T) {
	r := newArchiveRig(t)
	started, release := r.holdUpload()
	r.submit(jobBody("archive", item("path", photo)))
	await(t, started)
	withThumbs := func(n int) map[string]any {
		items := make([]map[string]any, n)
		for i := range items {
			items[i] = map[string]any{"acct": "mem", "drive": "personal", "path": "/x.png", "thumbnail": make([]byte, 2<<20)}
		}
		return jobBody("archive", items...)
	}
	for range 2 {
		r.submit(withThumbs(5)) // 10 MiB each, waiting
	}
	if code, body := r.call("POST", jobsPath, withThumbs(5)); code != 202 {
		t.Fatalf("30 MiB waiting: %d %.200s", code, body)
	}
	r.srv.jobs.CancelWhere("sid", func(ref jobs.Ref) bool { return ref.Path == "/x.png" })
	r.srv.jobs.MaxGroupBytes = 3 << 20
	if code, body := r.call("POST", jobsPath, withThumbs(2)); code != 429 || !strings.Contains(body, `"busy"`) {
		t.Errorf("over the user's share: %d %.200s", code, body)
	}
	release()
	if r.srv.jobs.MaxBytes != 128<<20 || r.srv.jobs.MaxJobs != 100 || maxUserThumbs != 32<<20 {
		t.Error("the gateway-wide limits are not set")
	}
}

func TestItemThatTakesTooLongIsStopped(t *testing.T) {
	r := newArchiveRig(t)
	r.srv.itemBudget = func(string, string, int64) time.Duration { return 100 * time.Millisecond }
	started, release := r.holdUpload()
	j := r.submit(jobBody("archive", item("path", photo)))
	await(t, started)
	time.Sleep(250 * time.Millisecond)
	release()
	got := r.ended(j.ID)
	if i := got.Items[0]; i.State != "failed" || i.Code != "timed_out" {
		t.Errorf("%+v", got)
	}
	r.untouched("timed out")
}

// Each stage gets its own time, so a large file that keeps moving through them is not cut off.
func TestEachStageGetsItsOwnTime(t *testing.T) {
	r := newArchiveRig(t)
	var stages []string
	r.srv.itemBudget = func(kind, stage string, _ int64) time.Duration {
		stages = append(stages, kind+" "+stage)
		return time.Minute
	}
	r.archived()
	if got, want := strings.Join(stages, ","), "archive ,archive uploading,archive verifying,archive saving,archive removing"; got != want {
		t.Errorf("%s", got)
	}
}

func TestItemBudgetGrowsWithSize(t *testing.T) {
	small, large := itemBudget("archive", "uploading", 1<<20), itemBudget("archive", "uploading", 5<<30)
	if small < 10*time.Minute || small > 11*time.Minute {
		t.Errorf("small: %v", small)
	}
	// 5 GiB at 256 KiB/s is the slowest that finishes.
	if want := 10*time.Minute + (5<<30/(256<<10))*time.Second; large != want {
		t.Errorf("large: %v, want %v", large, want)
	}
	if got := itemBudget("rescan", "", 0); got != 2*time.Hour {
		t.Errorf("rescan: %v", got)
	}
}
