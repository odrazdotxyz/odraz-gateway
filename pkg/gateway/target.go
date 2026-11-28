package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	odraz "github.com/odrazdotxyz/odraz-go-sdk"
	"github.com/odrazdotxyz/odraz-go-sdk/accounts"
	"github.com/odrazdotxyz/odraz-go-sdk/drivers/s3" // registers the "s3" adapter
	"github.com/odrazdotxyz/odraz-go-sdk/files"

	archive "github.com/odrazdotxyz/archive-companion"

	"github.com/odrazdotxyz/odraz-gateway/internal/editor"
)

// The storage target is the S3 bucket a user archives to. It is an account of the SDK like the storage servers,
// kept apart from them: it is no drive of the session, and it does not sign anyone in. Its keys live in the
// session's secret store and nowhere else, so they last as long as the session.

// targetID is the target's account id in a session's secret store. Backend ids may not start with "@".
const targetID = "@archive-target"

// targetTimeout bounds trying a target out.
const targetTimeout = 30 * time.Second

// ArchiveConfig configures archiving to an S3 target.
type ArchiveConfig struct {
	// AllowPrivate lets users' targets be at private and internal addresses (a MinIO on your own network), over
	// http too. Without it a target must be https and public.
	AllowPrivate bool
	// Workers bounds how many items are processed at once, for everyone (default 2): each can take about 250 MiB
	// of memory. PerSession bounds it for one user, whatever the number of sessions (default 1). With one worker
	// a user can keep the others waiting.
	Workers, PerSession int
}

// TargetRecord is the connected target in the persistent part of a session; its keys are in the secret store.
type TargetRecord struct {
	Account accounts.Account `json:"account"`
}

type target struct {
	acc  accounts.Account
	desc archive.TargetDescriptor
	fs   files.FS

	mu       sync.Mutex
	archives map[driveRef]openArchive // see archiveFor
}

type openArchive struct {
	source   files.FS
	driveKey string
	owner    string // of the drive
	archive  *archive.Archive
}

var (
	errNoTarget      = errors.New("no storage target is connected")
	errTargetBlocked = errors.New("this storage address is not allowed")
	errTargetAuth    = errors.New("the storage target refused the keys")
	errTarget        = errors.New("the storage target did not work")
)

func (sess *session) storageTarget() *target {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return sess.target
}

// targetDialControl refuses internal addresses at the moment they are dialled, after name resolution.
func targetDialControl(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return errTargetBlocked
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || editor.IsBlocked(ip) {
		return errTargetBlocked
	}
	return nil
}

// openS3 opens a target whose keys are in store.
func (s *Server) openS3(ctx context.Context, store accounts.SecretStore, acc accounts.Account) (files.FS, error) {
	var opts []accounts.OpenOption
	if !s.cfg.Archive.AllowPrivate {
		opts = append(opts, accounts.WithDialControl(targetDialControl))
	}
	h, err := accounts.Open(ctx, acc, store, opts...)
	if err != nil {
		return nil, err
	}
	client, err := files.ForAccount(ctx, h)
	if err != nil {
		return nil, err
	}
	return client.OpenDrive(ctx, s3.DriveID)
}

// allowedTarget says early, and clearly, why an address will not be used. The dial control is what enforces it.
func (s *Server) allowedTarget(ctx context.Context, d archive.TargetDescriptor) error {
	if s.cfg.Archive.AllowPrivate || d.Endpoint == "" { // empty: AWS
		return nil
	}
	u, err := url.Parse(d.Endpoint)
	if err != nil || u.Scheme != "https" {
		return fmt.Errorf("%w: it must start with https://", errTargetBlocked)
	}
	if err := checkHostPublic(ctx, u.Hostname()); err != nil {
		return fmt.Errorf("%w: it is a private or internal address", errTargetBlocked)
	}
	return nil
}

// targetFailure names what a target answered. Refused keys must not read as "sign in again".
func targetFailure(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errTargetBlocked):
		return errTargetBlocked // without the address: it would tell what an internal name resolves to
	case errors.Is(err, odraz.ErrAuth):
		return fmt.Errorf("%w: %v", errTargetAuth, err) // %v: ErrAuth means the user's own sign-in
	case statusFor(err) != http.StatusInternalServerError:
		return err
	}
	return fmt.Errorf("%w: %w", errTarget, err)
}

// writeScrubbed is writeError for a message that came from a target, which must not repeat the keys.
func writeScrubbed(w http.ResponseWriter, err error, keys ...string) {
	msg := err.Error()
	for _, k := range keys {
		if k != "" {
			msg = strings.ReplaceAll(msg, k, "[key]")
		}
	}
	writeJSON(w, statusFor(err), map[string]any{"error": msg, "code": codeFor(err)})
}

type targetJSON struct {
	Configured bool   `json:"configured"`
	Endpoint   string `json:"endpoint,omitempty"`
	Bucket     string `json:"bucket,omitempty"`
	Prefix     string `json:"prefix,omitempty"`
	Region     string `json:"region,omitempty"`
	Persistent bool   `json:"persistent"`
}

func (s *Server) writeTarget(w http.ResponseWriter, sess *session) {
	out := targetJSON{Persistent: s.persistent}
	if t := sess.storageTarget(); t != nil {
		out.Configured, out.Endpoint, out.Bucket, out.Prefix = true, t.desc.Endpoint, t.desc.Bucket, t.desc.Prefix
		out.Region = t.acc.Config["region"]
	}
	writeJSON(w, http.StatusOK, out)
}

// GET /api/v1/archive/target: the connected target, without its keys.
func (s *Server) handleTargetGet(w http.ResponseWriter, r *http.Request, sess *session) {
	s.writeTarget(w, sess)
}

// PUT /api/v1/archive/target: try a target and, if it works, use it. A failure keeps the previous one.
func (s *Server) handleTargetPut(w http.ResponseWriter, r *http.Request, sess *session) {
	var in struct {
		Endpoint, Region, Bucket, Prefix string
		PathStyle                        *bool  `json:"pathStyle"`
		AccessKeyID                      string `json:"accessKeyId"`
		SecretAccessKey                  string `json:"secretAccessKey"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil || in.AccessKeyID == "" || in.SecretAccessKey == "" {
		writeError(w, fmt.Errorf("endpoint, bucket, accessKeyId and secretAccessKey are expected: %w", odraz.ErrInvalidPath))
		return
	}
	fail := func(err error) { writeScrubbed(w, err, in.SecretAccessKey, in.AccessKeyID) }
	desc, err := archive.NewTargetDescriptor(in.Endpoint, in.Bucket, in.Prefix)
	if err != nil {
		fail(err)
		return
	}
	// One change of the target at a time: two tabs must not mix one target's settings with the other's keys.
	sess.targetMu.Lock()
	defer sess.targetMu.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), targetTimeout)
	defer cancel()
	if err := s.allowedTarget(ctx, desc); err != nil {
		fail(err)
		return
	}
	values := map[string]string{"endpoint": desc.Endpoint, "bucket": desc.Bucket, "prefix": desc.Prefix,
		"region": strings.TrimSpace(in.Region), "username": in.AccessKeyID, "password": in.SecretAccessKey}
	if in.PathStyle != nil {
		values["path_style"] = strconv.FormatBool(*in.PathStyle)
	}
	configure := func(store accounts.SecretStore) (accounts.Account, files.FS, error) {
		acc, err := accounts.Configure(ctx, store, accounts.Account{ID: targetID, Label: "Archive target", Adapter: s3.Name}, "access-key", values)
		if err != nil {
			return acc, nil, fmt.Errorf("%v: %w", err, odraz.ErrInvalidPath)
		}
		fs, err := s.openTarget(ctx, store, acc)
		return acc, fs, err
	}
	// First with the keys set aside, so that those of a working target are not replaced by ones that fail.
	_, fs, err := configure(NewMemoryStore().Secrets("trial"))
	if err == nil {
		err = archive.CheckTarget(ctx, fs)
	}
	if err != nil {
		fail(targetFailure(err))
		return
	}
	acc, fs, err := configure(sess.store)
	if err != nil {
		fail(targetFailure(err))
		return
	}
	sess.mu.Lock()
	sess.target = &target{acc: acc, desc: desc, fs: fs}
	sess.mu.Unlock()
	s.stopJobs(sess.id) // they were started for the previous target or keys
	s.persist(sess)
	s.writeTarget(w, sess)
}

// DELETE /api/v1/archive/target: forget the target and its keys. Nothing in the bucket is touched.
func (s *Server) handleTargetDelete(w http.ResponseWriter, r *http.Request, sess *session) {
	sess.targetMu.Lock()
	defer sess.targetMu.Unlock()
	sess.mu.Lock()
	sess.target = nil
	sess.mu.Unlock()
	s.stopJobs(sess.id)
	if err := sess.store.Delete(r.Context(), targetID); err != nil {
		writeError(w, err)
		return
	}
	s.persist(sess)
	s.writeTarget(w, sess)
}

// POST /api/v1/archive/target/check: does the connected target still work?
func (s *Server) handleTargetCheck(w http.ResponseWriter, r *http.Request, sess *session) {
	t := sess.storageTarget()
	if t == nil {
		writeError(w, errNoTarget)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), targetTimeout)
	defer cancel()
	if err := archive.CheckTarget(ctx, t.fs); err != nil {
		id, _ := sess.store.Get(ctx, targetID, accounts.SecretUsername)
		secret, _ := sess.store.Get(ctx, targetID, accounts.SecretPassword)
		writeScrubbed(w, targetFailure(err), string(secret), string(id))
		return
	}
	s.writeTarget(w, sess)
}

// restoreTarget opens the target of a restored session again, if the gateway's rules still allow it. The keys
// of one that is not opened are of no further use and are forgotten.
func (s *Server) restoreTarget(ctx context.Context, sess *session, rec TargetRecord) {
	c := rec.Account.Config
	desc, err := archive.NewTargetDescriptor(c["endpoint"], c["bucket"], c["prefix"])
	if err == nil {
		err = s.allowedTarget(ctx, desc)
	}
	if err == nil {
		var fs files.FS
		if fs, err = s.openTarget(ctx, sess.store, rec.Account); err == nil {
			sess.target = &target{acc: rec.Account, desc: desc, fs: fs}
			return
		}
	}
	s.log.Warn("session restore: storage target not available", "error", err.Error())
	if err := sess.store.Delete(ctx, targetID); err != nil {
		s.log.Error("session store: delete", "error", err.Error())
	}
}
