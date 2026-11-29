package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	odraz "github.com/odrazdotxyz/odraz-go-sdk"
	"github.com/odrazdotxyz/odraz-go-sdk/accounts"
	"github.com/odrazdotxyz/odraz-go-sdk/files"

	archive "github.com/odrazdotxyz/archive-companion"

	"github.com/odrazdotxyz/odraz-gateway/internal/jobs"
)

// Archiving, restoring, deleting and rescanning run as jobs: they go on when the page is closed. The gateway
// holds no rules of its own about them; the archive-companion library does.

const (
	maxJobBody      = 16 << 20
	maxJobItems     = 500
	maxThumbnail    = 2 << 20
	maxUnfinished   = 4         // jobs per session, and per user whatever the sessions
	maxAllJobs      = 100       // unfinished jobs of everyone
	maxQueuedThumbs = 128 << 20 // memory of the thumbnails waiting, for everyone
	maxUserThumbs   = 32 << 20  // and for one user
	keepJobs        = time.Hour // after they end
	maxReported     = 200       // orphans or problems of one rescan
	shutdownTimeout = 30 * time.Second
)

// How long one stage of an item may take: a fixed time, and the time its size takes at the slowest rate that is
// let finish. It frees the workers from a server or target that hangs.
const (
	stageTime  = 10 * time.Minute
	slowest    = 256 << 10 // bytes per second
	rescanTime = 2 * time.Hour
)

func itemBudget(kind, _ string, size int64) time.Duration {
	if kind == "rescan" {
		return rescanTime
	}
	return stageTime + time.Duration(max(size, 0)/slowest)*time.Second
}

var (
	errTooLarge = errors.New("the request is larger than this gateway accepts")
	errTimedOut = errors.New("it took too long, so it was stopped")
)

// canonical is the address every client of the server uses: it is part of what names a drive in a target.
func (b Backend) canonical() string {
	if b.CanonicalURL != "" {
		return b.CanonicalURL
	}
	return b.URL
}

// connected is the session's account for a backend.
func (sess *session) connected(acct string) (*account, error) {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if a := sess.accts[acct]; a != nil {
		return a, nil
	}
	return nil, fmt.Errorf("not connected to %q: %w", acct, odraz.ErrNotFound)
}

// archiveSource is a drive that can be archived from: one of the user's own, writable.
func (s *Server) archiveSource(ctx context.Context, sess *session, acct, drive string) (archive.Source, error) {
	src, _, err := s.ownedSource(ctx, sess, acct, drive)
	return src, err
}

// ownedSource is archiveSource with the drive's owner.
func (s *Server) ownedSource(ctx context.Context, sess *session, acct, drive string) (archive.Source, string, error) {
	a, err := sess.connected(acct)
	if err != nil {
		return archive.Source{}, "", err
	}
	drives, err := a.client.Drives(ctx)
	if err != nil {
		return archive.Source{}, "", err
	}
	for _, d := range drives {
		if d.ID != drive {
			continue
		}
		if d.Kind != files.DrivePersonal || d.ReadOnly {
			return archive.Source{}, "", fmt.Errorf("only your own drive can be archived from: %w", odraz.ErrPermission)
		}
		src, err := s.sourceOf(ctx, sess, a, d)
		return src, d.OwnerID, err
	}
	return archive.Source{}, "", fmt.Errorf("no drive %q: %w", drive, odraz.ErrNotFound)
}

// sourceOf names a personal drive for the archive.
func (s *Server) sourceOf(ctx context.Context, sess *session, a *account, d files.Drive) (archive.Source, error) {
	// Nextcloud calls every user's drive "personal": without the owner two users would share a name in a
	// target, and could delete each other's files.
	if a.backend.Vendor == "nextcloud" && d.OwnerID == "" {
		return archive.Source{}, fmt.Errorf("the server does not say whose drive this is: %w", odraz.ErrUnsupported)
	}
	fs, err := s.openFS(ctx, sess, a.backend.ID, d.ID)
	if err != nil {
		return archive.Source{}, err
	}
	return archive.Source{FS: fs, DriveKey: archive.DriveKey(a.backend.canonical(), d.OwnerID, d.ID)}, nil
}

type driveRef struct{ acct, drive string }

// archiveFor is the archive of one drive into the target t. It is kept with the target, as it remembers the
// records it has read; a reconnected server gets a new one.
func (s *Server) archiveFor(ctx context.Context, sess *session, t *target, ref driveRef) (openArchive, error) {
	none := openArchive{}
	src, owner, err := s.ownedSource(ctx, sess, ref.acct, ref.drive)
	if err != nil {
		return none, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if c, ok := t.archives[ref]; ok && c.source == src.FS {
		return c, nil
	}
	id, _ := sess.store.Get(ctx, targetID, accounts.SecretUsername)
	secret, _ := sess.store.Get(ctx, targetID, accounts.SecretPassword)
	a, err := archive.New(src, archive.Target{FS: guardTarget(t.fs, string(secret), string(id)), Descriptor: t.desc}, archive.Options{})
	if err != nil {
		return none, err
	}
	if t.archives == nil {
		t.archives = map[driveRef]openArchive{}
	}
	t.archives[ref] = openArchive{src.FS, src.DriveKey, owner, a}
	return t.archives[ref], nil
}

type jobRequest struct {
	Kind  string           `json:"kind"`
	Items []jobRequestItem `json:"items"`
}

type jobRequestItem struct {
	Acct      string `json:"acct"`
	Drive     string `json:"drive"`
	Path      string `json:"path"`
	ID        string `json:"id"`
	Thumbnail []byte `json:"thumbnail"` // base64 in JSON
	KeepsFile bool   `json:"keepsFile"` // delete: the user was told that the file on the server stays
}

// check refuses a request that does not have the shape of its kind.
func (q jobRequest) check() error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf(format+": %w", append(a, odraz.ErrInvalidPath)...)
	}
	var wantPath, wantID bool
	switch q.Kind {
	case "archive":
		wantPath = true
	case "restore", "delete":
		wantID = true
	case "rescan":
	default:
		return bad("kind must be archive, restore, delete or rescan")
	}
	if len(q.Items) == 0 || len(q.Items) > maxJobItems {
		return bad("a job has 1 to %d items", maxJobItems)
	}
	rescanned := map[driveRef]bool{}
	for i, it := range q.Items {
		ref := driveRef{it.Acct, it.Drive}
		switch {
		case it.Acct == "" || it.Drive == "":
			return bad("item %d: acct and drive are expected", i)
		case (it.Path != "") != wantPath || (it.ID != "") != wantID:
			return bad("item %d: archive takes a path, restore and delete an id, rescan neither", i)
		case it.Thumbnail != nil && q.Kind != "archive":
			return bad("item %d: only archive takes a thumbnail", i)
		case it.KeepsFile && q.Kind != "delete":
			return bad("item %d: only delete takes keepsFile", i)
		case len(it.Thumbnail) > maxThumbnail:
			return fmt.Errorf("item %d: the thumbnail is over 2 MiB: %w", i, errTooLarge)
		case wantID && !archive.ValidID(it.ID):
			return fmt.Errorf("item %d: not the id of an archived item: %w", i, archive.ErrBadRecord)
		case q.Kind == "rescan" && rescanned[ref]:
			return bad("item %d: a drive is rescanned once", i)
		}
		rescanned[ref] = true
	}
	return nil
}

// task is the work of one item. It does it only while what the request was made with is still in place.
func (s *Server) task(sess *session, a *account, t *target, open openArchive, kind string, it jobRequestItem) jobs.Task {
	ref := jobs.Ref{Acct: it.Acct, Drive: it.Drive, Path: it.Path, ID: it.ID}
	// The drive's key names one user's drive, whichever session asks: the limits are the user's.
	run := func(ctx context.Context, progress jobs.Progress) (any, error) {
		// Signing out and the like cancel what is running; this covers what was queued just then.
		sess.mu.Lock()
		same := sess.accts[it.Acct] == a && sess.target == t
		sess.mu.Unlock()
		if !same || !s.live(sess) {
			return nil, fmt.Errorf("the connection this was started with is gone: %w", context.Canceled)
		}
		ctx, cancel := context.WithDeadline(ctx, sess.created.Add(sessionTTL))
		defer cancel()
		ctx, stop := context.WithCancelCause(ctx)
		defer stop(nil)
		timer := time.AfterFunc(s.itemBudget(kind, "", 0), func() { stop(errTimedOut) })
		defer timer.Stop()
		var mu sync.Mutex
		var current archive.Stage
		report := func(stage archive.Stage, done, total int64) {
			mu.Lock()
			if stage != current { // each stage has its own time
				current = stage
				timer.Reset(s.itemBudget(kind, string(stage), total))
			}
			mu.Unlock()
			progress(string(stage), done, total)
		}
		result, err := s.process(ctx, sess, t, open, kind, it, report)
		if err != nil && errors.Is(context.Cause(ctx), errTimedOut) {
			return nil, fmt.Errorf("%w: %v", errTimedOut, err)
		}
		return result, err
	}
	return jobs.Task{Ref: ref, Group: open.driveKey, Bytes: int64(len(it.Thumbnail)), Run: run}
}

// process does what the job is for to one item.
func (s *Server) process(ctx context.Context, sess *session, t *target, open openArchive, kind string, it jobRequestItem, report func(archive.Stage, int64, int64)) (any, error) {
	arc, owner := open.archive, open.owner
	switch kind {
	case "archive":
		rec, err := arc.Archive(ctx, it.Path, archive.ArchiveInput{Thumbnail: it.Thumbnail, Progress: report})
		if err != nil {
			return nil, err
		}
		s.rememberTarget(ctx, sess, t, driveRef{it.Acct, it.Drive}, owner)
		return map[string]any{"id": rec.ID}, nil
	case "restore":
		res, err := arc.Restore(ctx, it.ID, archive.RestoreInput{Progress: report})
		if err != nil {
			return nil, err
		}
		// copyKept is always true now; it stays for clients that read it.
		return map[string]any{"path": res.Path, "copyKept": true}, nil
	case "delete":
		return nil, arc.Delete(ctx, it.ID, archive.DeleteInput{KeepsFile: it.KeepsFile, Progress: report})
	}
	res, err := arc.Rescan(ctx)
	if err != nil {
		return nil, err
	}
	return rescanJSON(res), nil
}

func rescanJSON(res archive.RescanResult) any {
	type orphan struct {
		Key    string `json:"key"`
		Reason string `json:"reason"`
	}
	type problem struct {
		Path  string `json:"path"`
		Error string `json:"error"`
	}
	orphans, problems := []orphan{}, []problem{}
	for _, o := range res.Orphans[:min(len(res.Orphans), maxReported)] {
		orphans = append(orphans, orphan{o.Key, o.Reason})
	}
	for _, p := range res.Problems[:min(len(res.Problems), maxReported)] {
		problems = append(problems, problem{p.Path, p.Err.Error()})
	}
	return map[string]any{"rebuilt": len(res.Rebuilt), "orphans": orphans, "problems": problems}
}

// rememberTarget notes in the drive's manifest which target its archive is in. The item is archived whether
// this works or not.
func (s *Server) rememberTarget(ctx context.Context, sess *session, t *target, ref driveRef, owner string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	fs, err := s.openFS(ctx, sess, ref.acct, ref.drive)
	if err == nil {
		unlock := s.lockManifest(ref.acct, owner, ref.drive)
		defer unlock()
		d, ok, rerr := archive.ReadTarget(ctx, fs)
		if rerr == nil && ok && d == t.desc {
			return
		}
		err = archive.SetTarget(ctx, fs, t.desc)
	}
	if err != nil {
		s.log.Warn("archive: the drive's manifest was not updated", "backend", ref.acct, "error", err.Error())
	}
}

type jobItemJSON struct {
	Acct   string `json:"acct"`
	Drive  string `json:"drive"`
	Path   string `json:"path,omitempty"`
	ID     string `json:"id,omitempty"`
	State  string `json:"state"`
	Stage  string `json:"stage,omitempty"`
	Done   int64  `json:"done"`
	Total  int64  `json:"total"`
	Error  string `json:"error,omitempty"`
	Code   string `json:"code,omitempty"`
	Result any    `json:"result,omitempty"`
}

type jobJSON struct {
	ID      string        `json:"id"`
	Kind    string        `json:"kind"`
	State   string        `json:"state"`
	Created string        `json:"created"`
	Items   []jobItemJSON `json:"items"`
}

func toJobJSON(j jobs.Job) jobJSON {
	out := jobJSON{ID: j.ID, Kind: j.Kind, State: string(j.State), Created: j.Created.UTC().Format(time.RFC3339), Items: make([]jobItemJSON, len(j.Items))}
	for i, it := range j.Items {
		x := jobItemJSON{Acct: it.Ref.Acct, Drive: it.Ref.Drive, Path: it.Ref.Path, ID: it.Ref.ID, State: string(it.State),
			Stage: it.Stage, Done: it.Done, Total: it.Total, Result: it.Result}
		switch {
		case it.State == jobs.Cancelled:
			x.Code = "cancelled"
		case it.Err != nil:
			x.Code = codeFor(it.Err)
		}
		if it.Err != nil {
			x.Error = it.Err.Error()
		}
		out.Items[i] = x
	}
	return out
}

// POST /api/v1/archive/jobs: start a job. A request with anything wrong in it is refused whole; what goes wrong
// while an item is processed is that item's, and the others go on.
func (s *Server) handleJobCreate(w http.ResponseWriter, r *http.Request, sess *session) {
	t := sess.storageTarget()
	if t == nil {
		writeError(w, errNoTarget)
		return
	}
	var q jobRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxJobBody)).Decode(&q); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, errTooLarge)
		} else {
			writeError(w, fmt.Errorf("the request is not a job: %w", odraz.ErrInvalidPath))
		}
		return
	}
	if err := q.check(); err != nil {
		writeError(w, err)
		return
	}
	type opened struct {
		a    *account
		open openArchive
	}
	drives := map[driveRef]opened{}
	tasks := make([]jobs.Task, 0, len(q.Items))
	for _, it := range q.Items {
		ref := driveRef{it.Acct, it.Drive}
		d, ok := drives[ref]
		if !ok {
			sess.mu.Lock()
			d.a = sess.accts[it.Acct]
			sess.mu.Unlock()
			var err error
			if d.open, err = s.archiveFor(r.Context(), sess, t, ref); err != nil {
				writeError(w, err)
				return
			}
			drives[ref] = d
		}
		tasks = append(tasks, s.task(sess, d.a, t, d.open, q.Kind, it))
	}
	j, err := s.jobs.Submit(sess.id, q.Kind, tasks)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, toJobJSON(j))
}

// GET /api/v1/archive/jobs: this session's jobs, newest first.
func (s *Server) handleJobList(w http.ResponseWriter, r *http.Request, sess *session) {
	out := []jobJSON{}
	for _, j := range s.jobs.List(sess.id) {
		out = append(out, toJobJSON(j))
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": out})
}

func (s *Server) writeJob(w http.ResponseWriter, sess *session, id string) {
	j, ok := s.jobs.Get(sess.id, id)
	if !ok {
		writeError(w, fmt.Errorf("no such job: %w", odraz.ErrNotFound))
		return
	}
	writeJSON(w, http.StatusOK, toJobJSON(j))
}

// GET /api/v1/archive/jobs/{id}: how a job stands.
func (s *Server) handleJobGet(w http.ResponseWriter, r *http.Request, sess *session) {
	s.writeJob(w, sess, r.PathValue("id"))
}

// DELETE /api/v1/archive/jobs/{id}: cancel a job. What is being processed stops and is undone where it can be.
func (s *Server) handleJobCancel(w http.ResponseWriter, r *http.Request, sess *session) {
	id := r.PathValue("id")
	s.jobs.Cancel(sess.id, id)
	s.writeJob(w, sess, id)
}

// stopJobs cancels all jobs of a session.
func (s *Server) stopJobs(session string) {
	s.jobs.CancelWhere(session, func(jobs.Ref) bool { return true })
}

// Close cancels the jobs and waits for what they are doing to be undone, until ctx ends. Run calls it; a program
// that serves Handler itself calls it when it shuts down.
func (s *Server) Close(ctx context.Context) error { return s.jobs.Close(ctx) }
