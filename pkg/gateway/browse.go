package gateway

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	odraz "github.com/odrazdotxyz/odraz-go-sdk"
	"github.com/odrazdotxyz/odraz-go-sdk/files"

	archive "github.com/odrazdotxyz/archive-companion"
	"github.com/odrazdotxyz/archive-companion/media"
)

// Browsing the archive reads only the drives: the records, the thumbnails and the restored files are there, so no
// target is needed.

const (
	maxArchived   = 5000
	maxThumbBytes = 1 << 20
)

// browser is the reader of one drive's archive, kept with the account so that records are read once. d is the
// drive if the caller has just listed it.
func (s *Server) browser(ctx context.Context, sess *session, a *account, drive string, d *files.Drive) (*archive.Browser, error) {
	sess.mu.Lock()
	b := a.browsers[drive]
	sess.mu.Unlock()
	if b != nil {
		return b, nil
	}
	if d == nil {
		drives, err := a.client.Drives(ctx)
		if err != nil {
			return nil, err
		}
		i := slices.IndexFunc(drives, func(x files.Drive) bool { return x.ID == drive })
		if i < 0 {
			return nil, fmt.Errorf("no drive %q: %w", drive, odraz.ErrNotFound)
		}
		d = &drives[i]
	}
	if d.Kind != files.DrivePersonal {
		return nil, fmt.Errorf("only your own drive has an archive: %w", odraz.ErrPermission)
	}
	src, err := s.sourceOf(ctx, sess, a, *d)
	if err != nil {
		return nil, err
	}
	b, err = archive.NewBrowser(src)
	if err != nil {
		return nil, err
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if kept := a.browsers[drive]; kept != nil {
		return kept, nil
	}
	if a.browsers == nil {
		a.browsers = map[string]*archive.Browser{}
	}
	a.browsers[drive] = b
	return b, nil
}

type targetPartJSON struct {
	Endpoint string `json:"endpoint"`
	Bucket   string `json:"bucket"`
	Prefix   string `json:"prefix"`
}

type archivedJSON struct {
	Acct         string         `json:"acct"`
	Drive        string         `json:"drive"`
	ID           string         `json:"id"`
	OriginalPath string         `json:"originalPath"`
	Size         int64          `json:"size"`
	Mime         string         `json:"mime,omitempty"`
	Kind         string         `json:"kind"` // "image" or "video"
	TakenAt      string         `json:"takenAt,omitempty"`
	ModTime      string         `json:"modTime"`
	ArchivedAt   string         `json:"archivedAt"`
	Width        int            `json:"width,omitempty"`
	Height       int            `json:"height,omitempty"`
	Placeholder  bool           `json:"placeholder"`
	Rebuilt      bool           `json:"rebuilt"`
	Target       targetPartJSON `json:"target"`
	Connected    bool           `json:"connected"`
	OnServer     bool           `json:"onServer"`             // its restored file is on the drive
	ServerPath   string         `json:"serverPath,omitempty"` // where, if it is

	when time.Time // taken, else changed: the order of the list
}

type driveProblemJSON struct {
	Acct  string `json:"acct"`
	Drive string `json:"drive"`
	Path  string `json:"path"`
	Error string `json:"error"`
}

type driveTargetJSON struct {
	Acct  string `json:"acct"`
	Drive string `json:"drive"`
	targetPartJSON
}

func archivedItem(acct, drive string, r archive.Record, t *target) archivedJSON {
	stamp := func(t time.Time) string { return t.UTC().Format(time.RFC3339) }
	j := archivedJSON{Acct: acct, Drive: drive, ID: r.ID, OriginalPath: r.OriginalPath, Size: r.Size, Mime: r.Mime, Kind: "image",
		ModTime: stamp(r.ModTime), ArchivedAt: stamp(r.ArchivedAt), Width: r.Width, Height: r.Height,
		Placeholder: r.Thumb.Placeholder, Rebuilt: r.Rebuilt, when: r.ModTime}
	if media.KindOf(path.Base(r.OriginalPath), r.Mime) == media.Video {
		j.Kind = "video"
	}
	if r.TakenAt != nil {
		j.TakenAt, j.when = stamp(*r.TakenAt), *r.TakenAt
	}
	// A record is read from the drive and may say anything: a target that could hold a credential is not shown.
	if d := r.Target.TargetDescriptor; d.Check() == nil {
		j.Target = targetPartJSON{d.Endpoint, d.Bucket, d.Prefix}
		j.Connected = t != nil && d == t.desc
	}
	return j
}

// GET /api/v1/archive/items: what is archived, from every personal drive, newest first.
func (s *Server) handleArchiveItems(w http.ResponseWriter, r *http.Request, sess *session) {
	drives, errs := s.personalDrives(r.Context(), sess)
	t := sess.storageTarget()
	items, problems, targets := []archivedJSON{}, []driveProblemJSON{}, []driveTargetJSON{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	failed := map[string][]string{} // account -> what its drives that cannot be read said
	for _, pd := range drives {
		wg.Add(1)
		go func() {
			defer wg.Done()
			acct, drive := pd.a.backend.ID, pd.d.ID
			var records []archive.Record
			var bad, unlisted []archive.Problem
			var onDrive map[string]string
			var named archive.TargetDescriptor
			var isNamed bool
			var manifestErr error
			b, err := s.browser(r.Context(), sess, pd.a, drive, &pd.d)
			if err == nil {
				records, bad, err = b.List(r.Context())
				onDrive, unlisted = b.OnDrive(r.Context(), records)
				var fs files.FS
				if fs, manifestErr = s.openFS(r.Context(), sess, acct, drive); manifestErr == nil {
					named, isNamed, manifestErr = archive.ReadTarget(r.Context(), fs)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failed[acct] = append(failed[acct], drive+": "+err.Error())
				return
			}
			for _, rec := range records {
				item := archivedItem(acct, drive, rec, t)
				item.ServerPath, item.OnServer = onDrive[rec.ID]
				items = append(items, item)
			}
			for _, p := range append(bad, unlisted...) {
				problems = append(problems, driveProblemJSON{acct, drive, p.Path, p.Err.Error()})
			}
			switch {
			case manifestErr != nil:
				problems = append(problems, driveProblemJSON{acct, drive, "/.odraz/manifest.json", manifestErr.Error()})
			case isNamed:
				targets = append(targets, driveTargetJSON{acct, drive, targetPartJSON{named.Endpoint, named.Bucket, named.Prefix}})
			}
		}()
	}
	wg.Wait()
	for acct, list := range failed {
		slices.Sort(list)
		errs[acct] = strings.Join(list, "; ")
	}
	slices.SortFunc(items, func(x, y archivedJSON) int {
		return cmp.Or(y.when.Compare(x.when), cmp.Compare(y.ID, x.ID))
	})
	truncated := len(items) > maxArchived
	if truncated {
		items = items[:maxArchived]
	}
	slices.SortFunc(problems, func(x, y driveProblemJSON) int {
		return cmp.Or(cmp.Compare(x.Acct, y.Acct), cmp.Compare(x.Drive, y.Drive), cmp.Compare(x.Path, y.Path))
	})
	slices.SortFunc(targets, func(x, y driveTargetJSON) int {
		return cmp.Or(cmp.Compare(x.Acct, y.Acct), cmp.Compare(x.Drive, y.Drive))
	})
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "problems": problems, "errors": errs, "targets": targets, "truncated": truncated})
}

// GET /api/v1/archive/thumb?acct=&drive=&id=: the thumbnail kept on the drive.
func (s *Server) handleArchiveThumb(w http.ResponseWriter, r *http.Request, sess *session) {
	q := r.URL.Query()
	a, err := sess.connected(q.Get("acct"))
	if err != nil {
		writeError(w, err)
		return
	}
	b, err := s.browser(r.Context(), sess, a, q.Get("drive"), nil)
	if err != nil {
		writeError(w, err)
		return
	}
	rc, err := b.Thumbnail(r.Context(), q.Get("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, maxThumbBytes+1))
	if err == nil && len(data) > maxThumbBytes {
		err = fmt.Errorf("%w: the thumbnail is too large", archive.ErrBadRecord)
	}
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg") // what the archive writes; nosniff keeps anything else inert
	w.Header().Set("Cache-Control", "private, max-age=300")
	_, _ = w.Write(data)
}
