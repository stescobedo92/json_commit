package broker

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// WriteSnapshot writes a tar archive of the topic's directory. The archive
// is taken while no append is in progress, so offsets, groups and idempotency
// keys in it belong together. A topic that lives in memory has nothing to copy.
func (t *Topic) WriteSnapshot(w io.Writer) error {
	if t.dir == "" {
		return fmt.Errorf("%w: the topic is not stored on disk", ErrInvalidName)
	}
	return t.log.Freeze(func() error {
		tw := tar.NewWriter(w)
		err := filepath.WalkDir(t.dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(t.dir, path)
			if err != nil {
				return err
			}
			if rel == "." {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			hdr, err := tar.FileInfoHeader(info, "")
			if err != nil {
				return err
			}
			hdr.Name = filepath.ToSlash(rel)
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			_, err = io.Copy(tw, f)
			f.Close()
			return err
		})
		if err != nil {
			return err
		}
		return tw.Close()
	})
}

// RestoreSnapshot replaces the topic's files with the tar written by
// WriteSnapshot and reopens the topic. The caller must not use the topic
// again; Topic looks it up afterwards.
func (b *Broker) RestoreSnapshot(name string, r io.Reader) error {
	if b.cfg.DataDir == "" {
		return fmt.Errorf("%w: the broker is not stored on disk", ErrInvalidName)
	}
	if name == "" {
		name = DefaultTopic
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return ErrClosed
	}
	t, ok := b.topics[name]
	if !ok {
		return ErrTopicNotFound
	}
	if t.dir == "" {
		return fmt.Errorf("%w: the topic is not stored on disk", ErrInvalidName)
	}
	staging, err := os.MkdirTemp(filepath.Dir(t.dir), "restore-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	if err := extractTar(r, staging); err != nil {
		return err
	}
	if err := t.close(); err != nil {
		return err
	}
	aside := t.dir + ".aside"
	os.RemoveAll(aside)
	if err := os.Rename(t.dir, aside); err != nil {
		return err
	}
	if err := os.Rename(staging, t.dir); err != nil {
		os.Rename(aside, t.dir)
		return err
	}
	os.RemoveAll(aside)
	delete(b.topics, name)
	if _, err := b.openTopic(name); err != nil {
		return err
	}
	return nil
}

func extractTar(r io.Reader, dir string) error {
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(filepath.FromSlash(hdr.Name))
		if name == ".." || strings.HasPrefix(name, ".."+string(filepath.Separator)) || filepath.IsAbs(name) {
			return fmt.Errorf("%w: snapshot entry %q", ErrInvalidName, hdr.Name)
		}
		target := filepath.Join(dir, name)
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
			if err != nil {
				return err
			}
			_, err = io.Copy(f, tr)
			cerr := f.Close()
			if err != nil {
				return err
			}
			if cerr != nil {
				return cerr
			}
		default:
			return fmt.Errorf("%w: snapshot entry %q", ErrInvalidName, hdr.Name)
		}
	}
}
