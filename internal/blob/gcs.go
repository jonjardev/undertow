package blob

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"time"

	"cloud.google.com/go/storage"
)

// GCS implements Store on a Google Cloud Storage bucket.
type GCS struct{ bucket *storage.BucketHandle }

func NewGCS(c *storage.Client, bucket string) *GCS { return &GCS{c.Bucket(bucket)} }

func (g *GCS) Put(ctx context.Context, key string, r io.Reader) error {
	// Cancelling before Close is what discards a partial object.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	w := g.bucket.Object(key).NewWriter(ctx)
	if _, err := io.Copy(w, r); err != nil {
		cancel()
		w.Close()
		return err
	}
	return w.Close()
}

func (g *GCS) Open(ctx context.Context, key string) (Object, error) {
	h := g.bucket.Object(key)
	attrs, err := h.Attrs(ctx)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return nil, fs.ErrNotExist
	}
	if err != nil {
		return nil, err
	}
	return &gcsObject{ctx: ctx, h: h.Generation(attrs.Generation), size: attrs.Size, mod: attrs.Updated}, nil
}

func (g *GCS) Delete(ctx context.Context, key string) error {
	return g.bucket.Object(key).Delete(ctx)
}

// gcsObject seeks by remembering an offset, and only opens a download at the
// first Read after it. Serving a byte range therefore costs a single request.
type gcsObject struct {
	ctx       context.Context
	h         *storage.ObjectHandle
	size, off int64
	mod       time.Time
	body      *storage.Reader
}

func (o *gcsObject) ModTime() time.Time { return o.mod }

func (o *gcsObject) Read(p []byte) (int, error) {
	if o.off >= o.size {
		return 0, io.EOF
	}
	if o.body == nil {
		r, err := o.h.NewRangeReader(o.ctx, o.off, -1)
		if err != nil {
			return 0, err
		}
		o.body = r
	}
	n, err := o.body.Read(p)
	o.off += int64(n)
	return n, err
}

func (o *gcsObject) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		offset += o.off
	case io.SeekEnd:
		offset += o.size
	}
	if offset < 0 {
		return 0, errors.New("seek before start of object")
	}
	if offset != o.off {
		o.Close()
		o.off = offset
	}
	return offset, nil
}

func (o *gcsObject) Close() error {
	if o.body == nil {
		return nil
	}
	err := o.body.Close()
	o.body = nil
	return err
}
