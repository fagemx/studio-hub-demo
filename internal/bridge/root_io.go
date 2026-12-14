package bridge

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// rootPath translates an already validated canonical path into a path relative
// to a retained directory handle. The handle, rather than the absolute string,
// is the authority for every subsequent filesystem operation.
func (s *Sandbox) rootPath(canonical string) (*os.Root, string, error) {
	for i, root := range s.roots {
		if isWithinRoot(root, canonical) {
			rel, err := filepath.Rel(root, canonical)
			if err != nil {
				return nil, "", err
			}
			return s.handles[i], rel, nil
		}
	}
	return nil, "", ErrOutsideSandbox
}

func (s *Sandbox) openRead(path string) (*os.File, string, error) {
	canonical, err := s.ResolveRead(path)
	if err != nil {
		return nil, "", err
	}
	root, relative, err := s.rootPath(canonical)
	if err != nil {
		return nil, "", err
	}
	f, err := root.Open(relative)
	return f, canonical, err
}

// prepareWrite returns paths relative to the original authorized root. Every
// later mkdir/open/rename re-enforces that root, including after network waits.
func (s *Sandbox) prepareWrite(path string) (*os.Root, string, string, error) {
	canonical, err := s.ResolveWrite(path)
	if err != nil {
		return nil, "", "", err
	}
	root, relative, err := s.rootPath(canonical)
	if err != nil {
		return nil, "", "", err
	}
	parent := filepath.Dir(relative)
	if err := root.MkdirAll(parent, 0o755); err != nil {
		return nil, "", "", fmt.Errorf("create destination directory: %w", err)
	}
	return root, relative, canonical, nil
}

func createRootTemp(root *os.Root, base string) (*os.File, string, error) {
	for range 10 {
		name := filepath.Join(filepath.Dir(base), "."+filepath.Base(base)+"."+rand.Text()+".tmp")
		f, err := root.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		return f, name, err
	}
	return nil, "", fmt.Errorf("create temporary output: %w", os.ErrExist)
}
