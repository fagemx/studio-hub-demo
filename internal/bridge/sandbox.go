package bridge

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

const (
	defaultMaxListFiles = 100
	hardMaxListFiles    = 500
)

var (
	// ErrOutsideSandbox is returned whenever a requested read, write, or list path
	// falls outside the explicitly allowed sandbox roots (including via traversal or symlinks).
	ErrOutsideSandbox = errors.New("path is outside allowed sandbox directories")
	// ErrEmptySandbox is returned when constructing a Sandbox with no allowed root directories.
	ErrEmptySandbox = errors.New("at least one allowed directory is required")
)

// LocalFile describes a media file discovered inside the sandbox.
type LocalFile struct {
	Path         string `json:"path" jsonschema:"Absolute path inside the sandbox"`
	RelativePath string `json:"relative_path" jsonschema:"Path relative to the sandbox root or listed directory"`
	Root         string `json:"root" jsonschema:"Allowed sandbox root directory"`
	Name         string `json:"name" jsonschema:"File base name"`
	SizeBytes    int64  `json:"size_bytes" jsonschema:"File size in bytes"`
	Kind         string `json:"kind" jsonschema:"Inferred Studio Hub asset kind (product, video, audio, or reference)"`
	ModTime      string `json:"mod_time,omitempty" jsonschema:"Last modified timestamp in RFC3339 format"`
}

// Sandbox confines all local filesystem access to a fixed list of canonical root directories.
type Sandbox struct {
	roots   []string
	handles []*os.Root
}

// NewSandbox validates and canonicalizes explicit allow-listed root directories.
func NewSandbox(roots []string) (_ *Sandbox, retErr error) {
	if len(roots) == 0 {
		return nil, ErrEmptySandbox
	}
	seen := make(map[string]struct{}, len(roots))
	resolved := make([]string, 0, len(roots))
	sandbox := &Sandbox{}
	defer func() {
		if retErr != nil {
			_ = sandbox.Close()
		}
	}()

	for _, raw := range roots {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if _, _, err := sanitizeInputPath(trimmed); err != nil {
			return nil, fmt.Errorf("invalid allow-dir: %w", err)
		}
		abs, err := filepath.Abs(trimmed)
		if err != nil {
			return nil, fmt.Errorf("resolve allow-dir %q: %w", raw, err)
		}
		clean := filepath.Clean(abs)
		real, err := evalSymlinksStrict(clean)
		if err != nil {
			return nil, fmt.Errorf("eval symlinks for allow-dir %q: %w", raw, err)
		}
		real = filepath.Clean(real)
		info, err := os.Stat(real)
		if err != nil {
			return nil, fmt.Errorf("stat allow-dir %q: %w", raw, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("allow-dir %q is not a directory", raw)
		}
		key := normalizeForCompare(real)
		if _, dup := seen[key]; dup {
			continue
		}
		handle, err := os.OpenRoot(real)
		if err != nil {
			return nil, fmt.Errorf("open sandbox root: %w", err)
		}
		openedInfo, statErr := handle.Stat(".")
		if statErr != nil || !os.SameFile(info, openedInfo) {
			_ = handle.Close()
			return nil, fmt.Errorf("%w: sandbox root changed while opening", ErrOutsideSandbox)
		}
		sandbox.handles = append(sandbox.handles, handle)
		seen[key] = struct{}{}
		resolved = append(resolved, real)
	}

	if len(resolved) == 0 {
		return nil, ErrEmptySandbox
	}
	sandbox.roots = resolved
	return sandbox, nil
}

// Close releases the directory handles held for the lifetime of the sandbox.
func (s *Sandbox) Close() error {
	if s == nil {
		return nil
	}
	var errs []error
	for _, root := range s.handles {
		errs = append(errs, root.Close())
	}
	return errors.Join(errs...)
}

// Roots returns a copy of the canonicalized allowed root directories.
func (s *Sandbox) Roots() []string {
	if s == nil {
		return nil
	}
	out := make([]string, len(s.roots))
	copy(out, s.roots)
	return out
}

// ResolveRead resolves an existing path (absolute or relative to sandbox roots) and
// verifies that its real, symlink-evaluated path resides strictly within an allowed root.
func (s *Sandbox) ResolveRead(path string) (string, error) {
	if s == nil || len(s.roots) == 0 {
		return "", ErrEmptySandbox
	}
	cleanedInput, isPureRel, err := sanitizeInputPath(path)
	if err != nil {
		return "", err
	}

	if !isPureRel {
		abs, err := filepath.Abs(cleanedInput)
		if err != nil {
			return "", fmt.Errorf("resolve path: %w", err)
		}
		return s.resolveReadAbs(filepath.Clean(abs))
	}

	// Relative path: try each allowed root in order. If the lexical target escapes
	// a root (e.g. "../secret"), reject immediately as outside sandbox.
	var firstNotExistErr error
	for _, root := range s.roots {
		candidate := filepath.Clean(filepath.Join(root, cleanedInput))
		if !isWithinRoot(root, candidate) {
			return "", fmt.Errorf("%w: %s", ErrOutsideSandbox, path)
		}
		real, err := s.resolveReadAbs(candidate)
		if err == nil {
			return real, nil
		}
		if errors.Is(err, ErrOutsideSandbox) {
			return "", err
		}
		if errors.Is(err, os.ErrNotExist) {
			if firstNotExistErr == nil {
				firstNotExistErr = err
			}
			continue
		}
		return "", err
	}
	if firstNotExistErr != nil {
		return "", firstNotExistErr
	}
	return "", fmt.Errorf("%w: %s", os.ErrNotExist, path)
}

func (s *Sandbox) resolveReadAbs(absClean string) (string, error) {
	real, err := evalSymlinksStrict(absClean)
	if err != nil {
		// Even when target does not exist, resolve its deepest existing ancestor so we
		// return ErrOutsideSandbox rather than leaking existence of outside paths.
		if errors.Is(err, os.ErrNotExist) {
			projected, projErr := resolveViaExistingAncestor(absClean)
			if projErr != nil || !s.isWithinAnyRoot(projected) {
				return "", fmt.Errorf("%w: %s", ErrOutsideSandbox, absClean)
			}
		}
		return "", err
	}
	real = filepath.Clean(real)
	if !s.isWithinAnyRoot(real) {
		return "", fmt.Errorf("%w: %s", ErrOutsideSandbox, absClean)
	}
	return real, nil
}

// ResolveWrite resolves a destination file path (absolute or relative to the first
// sandbox root), verifies its deepest existing ancestor (and the target itself if it
// exists or is a symlink) via filepath.EvalSymlinks, and rejects any escape outside roots.
func (s *Sandbox) ResolveWrite(path string) (string, error) {
	if s == nil || len(s.roots) == 0 {
		return "", ErrEmptySandbox
	}
	cleanedInput, isPureRel, err := sanitizeInputPath(path)
	if err != nil {
		return "", err
	}

	var absClean string
	if isPureRel {
		candidate := filepath.Clean(filepath.Join(s.roots[0], cleanedInput))
		if !isWithinRoot(s.roots[0], candidate) {
			return "", fmt.Errorf("%w: %s", ErrOutsideSandbox, path)
		}
		absClean = candidate
	} else {
		abs, err := filepath.Abs(cleanedInput)
		if err != nil {
			return "", fmt.Errorf("resolve write path: %w", err)
		}
		absClean = filepath.Clean(abs)
	}

	// If target itself already exists (including as a symlink or Windows reparse point/junction),
	// verify it doesn't escape.
	if info, lerr := os.Lstat(absClean); lerr == nil {
		if isReparseOrSymlink(info.Mode()) {
			// Check both resolved target (if alive) and readlink target (if dangling).
			real, err := evalSymlinksStrict(absClean)
			if err == nil {
				real = filepath.Clean(real)
				if !s.isWithinAnyRoot(real) {
					return "", fmt.Errorf("%w: symlink destination escapes sandbox", ErrOutsideSandbox)
				}
				return real, nil
			}
			linkTarget, rerr := os.Readlink(absClean)
			if rerr != nil {
				return "", fmt.Errorf("%w: unreadable symlink", ErrOutsideSandbox)
			}
			if !filepath.IsAbs(linkTarget) {
				linkTarget = filepath.Join(filepath.Dir(absClean), linkTarget)
			}
			projected, projErr := resolveViaExistingAncestor(filepath.Clean(linkTarget))
			if projErr != nil || !s.isWithinAnyRoot(projected) {
				return "", fmt.Errorf("%w: dangling symlink destination escapes sandbox", ErrOutsideSandbox)
			}
			return projected, nil
		}
		real, err := evalSymlinksStrict(absClean)
		if err != nil {
			return "", fmt.Errorf("eval symlinks for write target: %w", err)
		}
		real = filepath.Clean(real)
		if !s.isWithinAnyRoot(real) {
			return "", fmt.Errorf("%w: %s", ErrOutsideSandbox, path)
		}
		return real, nil
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return "", lerr
	}

	projected, err := resolveViaExistingAncestor(absClean)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrOutsideSandbox, err)
	}
	if !s.isWithinAnyRoot(projected) {
		return "", fmt.Errorf("%w: %s", ErrOutsideSandbox, path)
	}
	return projected, nil
}

// ListFiles lists supported media files inside the sandbox (or a specific directory inside
// the sandbox) with relative path, size, and inferred asset kind.
func (s *Sandbox) ListFiles(dir string, maxFiles int) ([]LocalFile, error) {
	if s == nil || len(s.roots) == 0 {
		return nil, ErrEmptySandbox
	}
	if maxFiles <= 0 {
		maxFiles = defaultMaxListFiles
	}
	if maxFiles > hardMaxListFiles {
		maxFiles = hardMaxListFiles
	}

	var targets []struct {
		walkDir string
		root    string
		handle  *os.Root
	}

	if strings.TrimSpace(dir) == "" {
		for i, r := range s.roots {
			targets = append(targets, struct {
				walkDir string
				root    string
				handle  *os.Root
			}{walkDir: ".", root: r, handle: s.handles[i]})
		}
	} else {
		resolvedDir, err := s.ResolveRead(dir)
		if err != nil {
			return nil, err
		}
		handle, relativeDir, err := s.rootPath(resolvedDir)
		if err != nil {
			return nil, err
		}
		info, err := handle.Stat(relativeDir)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("list target %q is not a directory", dir)
		}
		targets = append(targets, struct {
			walkDir string
			root    string
			handle  *os.Root
		}{walkDir: filepath.ToSlash(relativeDir), root: s.matchingRoot(resolvedDir), handle: handle})
	}

	files := make([]LocalFile, 0)
	seenPaths := make(map[string]struct{})

	for _, t := range targets {
		if len(files) >= maxFiles {
			break
		}
		walkErr := fs.WalkDir(t.handle.FS(), t.walkDir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				// Ignore transient permission errors on nested entries while continuing walk.
				if p == t.walkDir {
					return err
				}
				return nil
			}
			if len(files) >= maxFiles {
				return fs.SkipAll
			}

			name := d.Name()
			if d.IsDir() {
				if p != t.walkDir && (strings.HasPrefix(name, ".") || name == "node_modules") {
					return fs.SkipDir
				}
				return nil
			}

			// Verify symlinks and Windows directory junctions/reparse points never escape the sandbox.
			realPath := filepath.Join(t.root, filepath.FromSlash(p))
			if isReparseOrSymlink(d.Type()) {
				resolved, rerr := s.ResolveRead(realPath)
				if rerr != nil {
					if d.IsDir() {
						return fs.SkipDir
					}
					return nil
				}
				realPath = resolved
			}

			kind, ok := InferAssetKind(realPath)
			if !ok {
				return nil
			}

			// Metadata reads are confined by the retained root just like file reads.
			info, statErr := t.handle.Stat(filepath.FromSlash(p))
			if statErr != nil || info.IsDir() || info.Size() <= 0 {
				return nil
			}

			canonKey := normalizeForCompare(realPath)
			if _, dup := seenPaths[canonKey]; dup {
				return nil
			}
			seenPaths[canonKey] = struct{}{}

			rel, relErr := filepath.Rel(t.walkDir, p)
			if relErr != nil {
				rel = filepath.Base(p)
			}

			files = append(files, LocalFile{
				Path:         realPath,
				RelativePath: filepath.ToSlash(rel),
				Root:         t.root,
				Name:         filepath.Base(realPath),
				SizeBytes:    info.Size(),
				Kind:         kind,
				ModTime:      info.ModTime().UTC().Format(time.RFC3339),
			})
			return nil
		})
		if walkErr != nil {
			return nil, walkErr
		}
	}

	sort.Slice(files, func(i, j int) bool {
		if files[i].Root != files[j].Root {
			return files[i].Root < files[j].Root
		}
		return files[i].RelativePath < files[j].RelativePath
	})
	return files, nil
}

// InferAssetKind maps media file extensions (and reference naming cues) to Studio Hub asset kinds:
// product, video, audio, or reference. Returns ("", false) for non-media files.
func InferAssetKind(path string) (string, bool) {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".mp4", ".mov", ".webm", ".mkv", ".avi":
		return "video", true
	case ".mp3", ".wav", ".flac", ".ogg", ".m4a", ".aac":
		return "audio", true
	case ".png", ".jpg", ".jpeg", ".webp", ".gif":
		lower := strings.ToLower(filepath.ToSlash(path))
		base := strings.ToLower(filepath.Base(path))
		if strings.Contains(base, "ref") ||
			strings.Contains(base, "style") ||
			strings.Contains(base, "mood") ||
			strings.Contains(base, "scene") ||
			strings.Contains(lower, "/ref/") ||
			strings.Contains(lower, "/refs/") ||
			strings.Contains(lower, "/reference/") ||
			strings.Contains(lower, "/references/") {
			return "reference", true
		}
		return "product", true
	default:
		return "", false
	}
}

func sanitizeInputPath(raw string) (cleaned string, isPureRel bool, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false, errors.New("path cannot be empty")
	}
	if strings.ContainsRune(trimmed, 0) {
		return "", false, fmt.Errorf("%w: path contains null byte", ErrOutsideSandbox)
	}
	// UNC, NT device and extended-length paths must never select a new root.
	if strings.HasPrefix(trimmed, `\\`) || strings.HasPrefix(trimmed, "//") {
		return "", false, fmt.Errorf("%w: UNC and device paths are not permitted", ErrOutsideSandbox)
	}
	if len(trimmed) >= 2 && trimmed[1] == ':' &&
		((trimmed[0] >= 'A' && trimmed[0] <= 'Z') || (trimmed[0] >= 'a' && trimmed[0] <= 'z')) &&
		(len(trimmed) == 2 || (trimmed[2] != '\\' && trimmed[2] != '/')) {
		return "", false, fmt.Errorf("%w: drive-relative paths are not permitted", ErrOutsideSandbox)
	}
	if runtime.GOOS == "windows" {
		// Reject NTFS alternate data streams (e.g. "file.txt:stream") while keeping drive letter "C:\".
		rest := trimmed
		if vol := filepath.VolumeName(trimmed); vol != "" {
			rest = trimmed[len(vol):]
		}
		if strings.Contains(rest, ":") {
			return "", false, fmt.Errorf("%w: colon not permitted outside drive prefix", ErrOutsideSandbox)
		}
	}

	// On Windows, "\foo" or "/foo" is rooted on current drive even though filepath.IsAbs is false.
	hasLeadingSep := strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "\\")
	isAbsLike := filepath.IsAbs(trimmed) || filepath.VolumeName(trimmed) != "" || hasLeadingSep
	if isAbsLike {
		return filepath.Clean(trimmed), false, nil
	}
	return filepath.Clean(trimmed), true, nil
}

// resolveViaExistingAncestor walks up from absClean until an existing directory/file is found,
// runs strict symlink+junction resolution on that ancestor, and re-appends the remaining tail.
func resolveViaExistingAncestor(absClean string) (string, error) {
	cur := filepath.Clean(absClean)
	var tail []string

	for {
		real, err := evalSymlinksStrict(cur)
		if err == nil {
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, filepath.Clean(real))
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Clean(filepath.Join(parts...)), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", err
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func isReparseOrSymlink(mode fs.FileMode) bool {
	if mode&fs.ModeSymlink != 0 {
		return true
	}
	// On Windows (Go 1.23+ winsymlink=1), NTFS directory junctions and mount points
	// report ModeIrregular rather than ModeSymlink and must also be resolved via Readlink.
	if runtime.GOOS == "windows" && mode&fs.ModeIrregular != 0 {
		return true
	}
	return false
}

// evalSymlinksStrict resolves symlinks using filepath.EvalSymlinks and additionally resolves
// Windows NTFS directory junctions (which report fs.ModeIrregular in Go 1.23+) so junctions
// can never bypass sandbox root containment.
func evalSymlinksStrict(absClean string) (string, error) {
	if runtime.GOOS != "windows" {
		return filepath.EvalSymlinks(absClean)
	}

	cur := filepath.Clean(absClean)
	const maxLinks = 64
	linksFollowed := 0

	for {
		vol := filepath.VolumeName(cur)
		rest := cur[len(vol):]
		rest = strings.TrimLeft(rest, `\/`)

		prefix := vol
		if prefix != "" {
			prefix += `\`
		} else {
			prefix = `\`
		}

		if rest == "" {
			return filepath.EvalSymlinks(cur)
		}

		parts := strings.Split(rest, string(os.PathSeparator))
		restarted := false
		built := prefix

		for i, part := range parts {
			if part == "" || part == "." {
				continue
			}
			built = filepath.Join(built, part)
			fi, err := os.Lstat(built)
			if err != nil {
				return "", err
			}
			if isReparseOrSymlink(fi.Mode()) {
				linksFollowed++
				if linksFollowed > maxLinks {
					return "", fmt.Errorf("%w: too many symlink or junction hops", ErrOutsideSandbox)
				}
				target, rerr := os.Readlink(built)
				if rerr != nil {
					return "", rerr
				}
				if !filepath.IsAbs(target) {
					target = filepath.Join(filepath.Dir(built), target)
				}
				remaining := parts[i+1:]
				cur = filepath.Clean(filepath.Join(append([]string{target}, remaining...)...))
				restarted = true
				break
			}
		}

		if !restarted {
			return filepath.EvalSymlinks(cur)
		}
	}
}

func (s *Sandbox) isWithinAnyRoot(realClean string) bool {
	for _, root := range s.roots {
		if isWithinRoot(root, realClean) {
			return true
		}
	}
	return false
}

func (s *Sandbox) matchingRoot(realClean string) string {
	for _, root := range s.roots {
		if isWithinRoot(root, realClean) {
			return root
		}
	}
	if len(s.roots) > 0 {
		return s.roots[0]
	}
	return ""
}

func isWithinRoot(root, candidate string) bool {
	r := normalizeForCompare(filepath.Clean(root))
	c := normalizeForCompare(filepath.Clean(candidate))
	if r == c {
		return true
	}
	sep := string(os.PathSeparator)
	if !strings.HasSuffix(r, sep) {
		r += sep
	}
	return strings.HasPrefix(c, r)
}

func normalizeForCompare(p string) string {
	cleaned := filepath.Clean(p)
	if runtime.GOOS == "windows" {
		return strings.ToLower(cleaned)
	}
	return cleaned
}
