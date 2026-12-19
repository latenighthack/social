package content

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// FileStore is the filesystem BlobStore. Writes go to a temporary file that is fsynced and renamed
// into place, so readers only ever see complete objects. Finalize hard-links the exact staged inode
// to a read-only final path: link never replaces an existing path, and a later replacement of the
// staging key creates a new inode that cannot affect the final object. A version is the object's
// size, modification time and inode, so it identifies one concrete file.
type FileStore struct{ root string }

func NewFileStore(root string) (*FileStore, error) {
	if err := os.MkdirAll(root, 0o750); err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	return &FileStore{root: abs}, nil
}

func (f *FileStore) path(key string) (string, error) {
	if !ValidKey(key) {
		return "", ErrInvalidKey
	}
	return filepath.Join(f.root, filepath.FromSlash(key)), nil
}

func fsVersion(info fs.FileInfo) string {
	return fmt.Sprintf("%d-%d-%d", info.Size(), info.ModTime().UnixNano(), fileID(info))
}

func (f *FileStore) Put(_ context.Context, key string, body io.Reader, opts PutOptions) (ObjectInfo, error) {
	p, err := f.path(key)
	if err != nil {
		return ObjectInfo{}, err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		return ObjectInfo{}, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".tmp-")
	if err != nil {
		return ObjectInfo{}, err
	}
	defer os.Remove(tmp.Name()) // no-op after a successful rename
	limit := limitOf(opts)
	n, err := io.Copy(tmp, io.LimitReader(body, limit+1))
	if err == nil && n > limit {
		err = ErrTooLarge
	}
	if err == nil && opts.ExactSize > 0 && n != opts.ExactSize {
		err = ErrSizeMismatch
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return ObjectInfo{}, err
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		return ObjectInfo{}, err
	}
	return f.Stat(context.Background(), key, "")
}

func mapFsErr(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return ErrNotFound
	}
	return err
}

func (f *FileStore) Stat(_ context.Context, key, version string) (ObjectInfo, error) {
	p, err := f.path(key)
	if err != nil {
		return ObjectInfo{}, err
	}
	st, err := os.Stat(p)
	if err != nil {
		return ObjectInfo{}, mapFsErr(err)
	}
	info := ObjectInfo{Key: key, Version: fsVersion(st), Size: st.Size()}
	if version != "" && version != info.Version {
		return ObjectInfo{}, ErrVersionMismatch
	}
	return info, nil
}

func (f *FileStore) Read(_ context.Context, key, version string) (io.ReadCloser, ObjectInfo, error) {
	p, err := f.path(key)
	if err != nil {
		return nil, ObjectInfo{}, err
	}
	file, err := os.Open(p)
	if err != nil {
		return nil, ObjectInfo{}, mapFsErr(err)
	}
	st, err := file.Stat() // the opened inode, so version and bytes cannot diverge
	if err != nil {
		file.Close()
		return nil, ObjectInfo{}, err
	}
	info := ObjectInfo{Key: key, Version: fsVersion(st), Size: st.Size()}
	if version != "" && version != info.Version {
		file.Close()
		return nil, ObjectInfo{}, ErrVersionMismatch
	}
	return file, info, nil
}

func (f *FileStore) Finalize(ctx context.Context, req FinalizeRequest) (ObjectInfo, error) {
	if req.SrcVersion == "" {
		return ObjectInfo{}, ErrInvalidKey
	}
	src, err := f.path(req.Src)
	if err != nil {
		return ObjectInfo{}, err
	}
	dst, err := f.path(req.Dst)
	if err != nil {
		return ObjectInfo{}, err
	}
	if _, err := f.Stat(ctx, req.Src, req.SrcVersion); err != nil {
		return ObjectInfo{}, err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return ObjectInfo{}, err
	}
	if err := os.Link(src, dst); err != nil {
		if !errors.Is(err, fs.ErrExist) {
			return ObjectInfo{}, mapFsErr(err)
		}
		existing, serr := f.Stat(ctx, req.Dst, "")
		if serr != nil {
			return ObjectInfo{}, serr
		}
		if existing.Version == req.SrcVersion {
			return existing, nil
		}
		return ObjectInfo{}, ErrExists
	}
	info, err := f.Stat(ctx, req.Dst, req.SrcVersion)
	if err != nil { // Src was swapped between the check and the link
		os.Remove(dst)
		return ObjectInfo{}, err
	}
	if err := os.Chmod(dst, 0o444); err != nil {
		os.Remove(dst)
		return ObjectInfo{}, err
	}
	return info, nil
}

func (f *FileStore) Delete(_ context.Context, key string) error {
	p, err := f.path(key)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
