package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	odraz "github.com/odrazdotxyz/odraz-go-sdk"
	"github.com/odrazdotxyz/odraz-go-sdk/files"
)

// guardedTarget is a target as the archive sees it: its errors say they are the target's (refused keys must not
// read as the user's own sign-in) and do not repeat the keys.
type guardedTarget struct {
	files.FS
	store files.ObjectStore
	keys  []string
}

// guardTarget wraps a target, which must be an object store for the archive to accept the result.
func guardTarget(fs files.FS, keys ...string) *guardedTarget {
	store, _ := fs.(files.ObjectStore)
	return &guardedTarget{FS: fs, store: store, keys: keys}
}

// ownError is err with its message made safe, and, for refused keys, without the SDK's sentinel for them.
type ownError struct {
	msg string
	is  error
}

func (e ownError) Error() string { return e.msg }
func (e ownError) Unwrap() error { return e.is }

func (g *guardedTarget) fail(err error) error {
	if err == nil || err == io.EOF {
		return err
	}
	if errors.Is(err, errTargetBlocked) {
		return errTargetBlocked
	}
	msg := err.Error()
	for _, k := range g.keys {
		if k != "" {
			msg = strings.ReplaceAll(msg, k, "[key]")
		}
	}
	if errors.Is(err, odraz.ErrAuth) {
		return ownError{errTargetAuth.Error() + ": " + msg, errTargetAuth}
	}
	return ownError{msg, err}
}

func (g *guardedTarget) Stat(ctx context.Context, p string) (files.Entry, error) {
	e, err := g.FS.Stat(ctx, p)
	return e, g.fail(err)
}

func (g *guardedTarget) List(ctx context.Context, p string) ([]files.Entry, error) {
	e, err := g.FS.List(ctx, p)
	return e, g.fail(err)
}

type guardedReader struct {
	io.ReadCloser
	g *guardedTarget
}

func (r guardedReader) Read(b []byte) (int, error) {
	n, err := r.ReadCloser.Read(b)
	return n, r.g.fail(err)
}

func (g *guardedTarget) reader(rc io.ReadCloser) io.ReadCloser { return guardedReader{rc, g} }

func (g *guardedTarget) Read(ctx context.Context, p string, off, length int64) (io.ReadCloser, error) {
	rc, err := g.FS.Read(ctx, p, off, length)
	if err != nil {
		return nil, g.fail(err)
	}
	return g.reader(rc), nil
}

// source remembers how the data being written failed: that is the other side's failure.
type source struct {
	r   io.Reader
	err error
}

func (s *source) Read(b []byte) (int, error) {
	n, err := s.r.Read(b)
	if err != nil && err != io.EOF {
		s.err = err
	}
	return n, err
}

func (g *guardedTarget) Write(ctx context.Context, p string, r io.Reader, o files.WriteOptions) error {
	from := &source{r: r}
	err := g.FS.Write(ctx, p, from, o)
	if err != nil && from.err != nil {
		return fmt.Errorf("reading what was to be stored: %w", from.err)
	}
	return g.fail(err)
}

func (g *guardedTarget) Mkdir(ctx context.Context, p string) error {
	return g.fail(g.FS.Mkdir(ctx, p))
}

func (g *guardedTarget) Delete(ctx context.Context, p string, recursive bool) error {
	return g.fail(g.FS.Delete(ctx, p, recursive))
}

func (g *guardedTarget) Purge(ctx context.Context, p string) error {
	return g.fail(g.store.Purge(ctx, p))
}

type guardedCheck struct {
	files.Check
	g *guardedTarget
}

func (c guardedCheck) Verify(ctx context.Context, p string) error {
	return c.g.fail(c.Check.Verify(ctx, p))
}

func (g *guardedTarget) NewCheck(size int64) files.Check {
	return guardedCheck{g.store.NewCheck(size), g}
}
