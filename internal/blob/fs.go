package blob

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// FS stores objects under a local directory. Content metadata (content type,
// checksum) lives in a sidecar file named "<key>.meta", keeping the object
// bytes untouched for direct file serving/streaming.
type FS struct {
	root string
}

// NewFS creates a filesystem store rooted at dir.
func NewFS(dir string) (*FS, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("blob fsDir must not be empty")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, fmt.Errorf("create blob dir: %w", err)
	}
	return &FS{root: abs}, nil
}

func (f *FS) path(key string) (string, error) {
	k, err := cleanKey(key)
	if err != nil {
		return "", err
	}
	return filepath.Join(f.root, filepath.FromSlash(k)), nil
}

// Put writes an object atomically (temp file + rename) and records metadata.
func (f *FS) Put(ctx context.Context, key string, r io.Reader, contentType string) (int64, error) {
	path, err := f.path(key)
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return 0, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".blob-*")
	if err != nil {
		return 0, err
	}
	tmpName := tmp.Name()
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}()

	size, err := io.Copy(tmp, r)
	if err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := tmp.Sync(); err != nil {
		return 0, err
	}
	if err := tmp.Close(); err != nil {
		return 0, err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return 0, err
	}
	meta := ObjectInfo{Key: key, Size: size, ContentType: contentType, ModTime: time.Now().UTC()}
	if b, err := json.Marshal(meta); err == nil {
		_ = os.WriteFile(path+".meta", b, 0o644)
	}
	return size, nil
}

// Get opens an object for reading.
func (f *FS) Get(ctx context.Context, key string) (io.ReadCloser, ObjectInfo, error) {
	path, err := f.path(key)
	if err != nil {
		return nil, ObjectInfo{}, err
	}
	fh, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ObjectInfo{}, ErrNotFound
		}
		return nil, ObjectInfo{}, err
	}
	info, err := f.Stat(ctx, key)
	if err != nil {
		_ = fh.Close()
		return nil, ObjectInfo{}, err
	}
	return fh, info, nil
}

// Stat returns object metadata.
func (f *FS) Stat(ctx context.Context, key string) (ObjectInfo, error) {
	path, err := f.path(key)
	if err != nil {
		return ObjectInfo{}, err
	}
	st, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return ObjectInfo{}, ErrNotFound
		}
		return ObjectInfo{}, err
	}
	info := ObjectInfo{Key: key, Size: st.Size(), ModTime: st.ModTime().UTC()}
	if b, err := os.ReadFile(path + ".meta"); err == nil {
		var meta ObjectInfo
		if json.Unmarshal(b, &meta) == nil {
			info.ContentType = meta.ContentType
			info.Checksum = meta.Checksum
		}
	}
	return info, nil
}

// Delete removes an object and its metadata.
func (f *FS) Delete(ctx context.Context, key string) error {
	path, err := f.path(key)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	_ = os.Remove(path + ".meta")
	return nil
}

// List walks the tree under prefix.
func (f *FS) List(ctx context.Context, prefix string, limit int) ([]ObjectInfo, error) {
	root := f.root
	base, err := f.path(prefix)
	if err != nil {
		return nil, err
	}
	var out []ObjectInfo
	walkErr := filepath.WalkDir(base, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() || strings.HasSuffix(path, ".meta") || strings.HasPrefix(d.Name(), ".blob-") {
			return nil
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return nil
		}
		st, serr := d.Info()
		if serr != nil {
			return nil
		}
		out = append(out, ObjectInfo{Key: filepath.ToSlash(rel), Size: st.Size(), ModTime: st.ModTime().UTC()})
		if limit > 0 && len(out) >= limit {
			return filepath.SkipAll
		}
		return nil
	})
	if walkErr != nil {
		return nil, walkErr
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// Ping verifies the root directory is writable.
func (f *FS) Ping(ctx context.Context) error {
	fh, err := os.CreateTemp(f.root, ".ping-*")
	if err != nil {
		return err
	}
	name := fh.Name()
	_ = fh.Close()
	return os.Remove(name)
}

// Close is a no-op.
func (f *FS) Close() error { return nil }
