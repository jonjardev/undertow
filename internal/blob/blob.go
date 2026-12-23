// Package blob stores immutable media objects by key.
package blob

import (
	"context"
	"io"
	"os"
	"path"
	"path/filepath"
	"time"
)

// Store is deliberately the subset of behaviour that S3 and GCS also offer:
// no rename, no append, no directory listing. Code written against it does not
// come to depend on having a local disk.
type Store interface {
	Put(ctx context.Context, key string, r io.Reader) error
	Open(ctx context.Context, key string) (Object, error)
	Delete(ctx context.Context, key string) error
}

type Object interface {
	io.ReadSeekCloser
	ModTime() time.Time
}

// FS implements Store on local disk. os.Root confines every operation to the
// directory, including through ".." and symlinks.
type FS struct{ root *os.Root }

func NewFS(dir string) (*FS, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return &FS{root}, nil
}

func (f *FS) Put(ctx context.Context, key string, r io.Reader) (err error) {
	name := filepath.FromSlash(key)
	if err := f.root.MkdirAll(filepath.FromSlash(path.Dir(key)), 0o755); err != nil {
		return err
	}
	w, err := f.root.Create(name)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := w.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			f.root.Remove(name)
		}
	}()
	_, err = io.Copy(w, ctxReader{ctx, r})
	return err
}

func (f *FS) Open(_ context.Context, key string) (Object, error) {
	file, err := f.root.Open(filepath.FromSlash(key))
	if err != nil {
		return nil, err
	}
	st, err := file.Stat()
	if err != nil || st.IsDir() {
		file.Close()
		return nil, os.ErrNotExist
	}
	return object{file, st.ModTime()}, nil
}

func (f *FS) Delete(_ context.Context, key string) error {
	return f.root.Remove(filepath.FromSlash(key))
}

type object struct {
	*os.File
	mod time.Time
}

func (o object) ModTime() time.Time { return o.mod }

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
