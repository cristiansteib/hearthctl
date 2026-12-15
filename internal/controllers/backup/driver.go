package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// Driver stores snapshots in a destination. Names are flat (no slashes);
// the driver places them (a prefix, a folder).
type Driver interface {
	// Put stores r under name. The size is not known in advance: drivers
	// stream it in bounded chunks. A failed Put leaves no object behind.
	Put(ctx context.Context, name string, r io.Reader) (int64, error)
	// List returns the objects whose name starts with prefix.
	List(ctx context.Context, prefix string) ([]Object, error)
	// Delete removes an object (Google Drive: moves it to the trash).
	Delete(ctx context.Context, name string) error
	// Describe says where objects go, for status ("s3://bucket/prefix").
	Describe() string
}

// Object is one stored object.
type Object struct {
	Name string
	Size int64
}

// localDriver writes to a directory: <path>/<backup>/<snapshot>.
type localDriver struct{ dir string }

func (d localDriver) Describe() string { return d.dir }

func (d localDriver) Put(ctx context.Context, name string, r io.Reader) (int64, error) {
	if err := os.MkdirAll(d.dir, 0o750); err != nil {
		return 0, err
	}
	tmp := filepath.Join(d.dir, "."+name+".partial")
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|unix.O_NOFOLLOW, 0o640)
	if err != nil {
		return 0, err
	}
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(tmp)
		}
	}()
	n, err := io.Copy(f, ctxReader{ctx, r})
	if err != nil {
		return n, err
	}
	if err := f.Sync(); err != nil {
		return n, err
	}
	if err := f.Close(); err != nil {
		return n, err
	}
	if err := os.Rename(tmp, filepath.Join(d.dir, name)); err != nil {
		return n, err
	}
	ok = true
	if dir, err := os.Open(d.dir); err == nil {
		_ = dir.Sync()
		dir.Close()
	}
	return n, nil
}

func (d localDriver) List(_ context.Context, prefix string) ([]Object, error) {
	ents, err := os.ReadDir(d.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Object
	for _, e := range ents {
		if !e.Type().IsRegular() || !strings.HasPrefix(e.Name(), prefix) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, Object{Name: e.Name(), Size: info.Size()})
	}
	return out, nil
}

func (d localDriver) Delete(_ context.Context, name string) error {
	if strings.ContainsAny(name, "/\x00") {
		return fmt.Errorf("bad object name %q", name)
	}
	return os.Remove(filepath.Join(d.dir, name))
}

// ctxReader stops a copy when ctx ends.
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

// readChunk fills buf from r; it returns the bytes read and io.EOF when r
// ended (possibly with a partly filled buf).
func readChunk(r io.Reader, buf []byte) (int, error) {
	n, err := io.ReadFull(r, buf)
	if errors.Is(err, io.ErrUnexpectedEOF) {
		err = io.EOF
	}
	return n, err
}
