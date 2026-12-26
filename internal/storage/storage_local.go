package storage

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"donetick.com/core/config"
)

type LocalStorage struct {
	BasePath string
}

func NewLocalStorage(config *config.Config) *LocalStorage {
	return &LocalStorage{BasePath: config.Storage.BasePath}
}

func sanitizePath(p string) (string, error) {
	clean := filepath.Clean(p)
	if filepath.IsAbs(clean) || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) || clean == ".." {
		return "", errors.New("invalid asset path")
	}
	if strings.Contains(clean, ".."+string(os.PathSeparator)) {
		return "", errors.New("invalid asset path")
	}
	return clean, nil
}

func (l *LocalStorage) Save(ctx context.Context, path string, file io.Reader) error {
	cleanPath, err := sanitizePath(path)
	if err != nil {
		return err
	}
	fullPath := filepath.Join(l.BasePath, cleanPath)
	if err := os.MkdirAll(filepath.Dir(fullPath), os.ModePerm); err != nil {
		return err
	}
	outFile, err := os.Create(fullPath)
	if err != nil {
		return err
	}
	defer outFile.Close()
	_, err = io.Copy(outFile, file)
	return err
}

func (l *LocalStorage) Get(ctx context.Context, path string) (io.ReadCloser, error) {
	cleanPath, err := sanitizePath(path)
	if err != nil {
		return nil, err
	}
	fullPath := filepath.Join(l.BasePath, cleanPath)
	file, err := os.Open(fullPath)
	if err != nil {
		return nil, err
	}
	return file, nil
}
func (l *LocalStorage) Delete(ctx context.Context, paths []string) error {
	var errs []string
	for _, path := range paths {
		cleanPath, err := sanitizePath(path)
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		if err := os.Remove(filepath.Join(l.BasePath, cleanPath)); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

func (l *LocalStorage) GetURL(ctx context.Context, path string) (string, error) {
	cleanPath, err := sanitizePath(path)
	if err != nil {
		return "", err
	}
	return filepath.Join(l.BasePath, cleanPath), nil
}

// SavePublic delegates to Save — local storage has no separate public bucket.
// Files are still served via the signed asset endpoint.
func (l *LocalStorage) SavePublic(ctx context.Context, path string, file io.Reader) error {
	return l.Save(ctx, path, file)
}

func (l *LocalStorage) PublicSize(ctx context.Context, path string) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	cleanPath, err := sanitizePath(path)
	if err != nil {
		return 0, err
	}
	root, err := os.OpenRoot(l.BasePath)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	info, err := root.Stat(cleanPath)
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, os.ErrNotExist
	}
	return info.Size(), nil
}

// DeletePublic delegates to Delete — local storage has no separate public
// bucket, so public objects live alongside private ones under BasePath.
func (l *LocalStorage) DeletePublic(ctx context.Context, paths []string) error {
	return l.Delete(ctx, paths)
}

// GetPublicURL returns the storage key relative to BasePath — local storage
// has no CDN host, so the caller serves it via the /assets endpoint, which
// resolves keys relative to BasePath. Never include BasePath here: the stored
// value ends up in URLs and DB rows that must stay valid if BasePath changes.
func (l *LocalStorage) GetPublicURL(ctx context.Context, path string) (string, error) {
	return sanitizePath(path)
}

// DeletePublicByURL is a no-op for local storage — local public URLs are
// file paths (not https://), so the caller handles them via Delete directly.
func (l *LocalStorage) DeletePublicByURL(ctx context.Context, rawURL string) error {
	return nil
}
