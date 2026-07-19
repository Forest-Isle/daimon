package world

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ResolveWritePath validates a relative identity file path and returns its
// absolute target plus the cleaned repository-relative path.
func (i Identity) ResolveWritePath(file string) (string, string, error) {
	clean, err := cleanIdentityRelativePath(file)
	if err != nil {
		return "", "", err
	}
	root, err := filepath.Abs(filepath.Clean(i.Dir))
	if err != nil {
		return "", "", fmt.Errorf("world_edit: resolve identity root: %w", err)
	}
	target := filepath.Join(root, clean)
	if !identityPathWithinRoot(root, target) {
		return "", "", fmt.Errorf("world_edit: path %q escapes identity root", file)
	}
	return target, clean, nil
}

// ValidateWritePath checks existing path components for symlink escapes without
// creating directories. It is used while staging an episode write, before any
// filesystem side effect is allowed.
func (i Identity) ValidateWritePath(target string) error {
	rootAbs, err := filepath.Abs(filepath.Clean(i.Dir))
	if err != nil {
		return fmt.Errorf("world_edit: resolve identity root: %w", err)
	}
	rootReal, err := filepath.EvalSymlinks(rootAbs)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("world_edit: resolve identity root symlinks: %w", err)
	}
	if err := rejectIdentitySymlinkEscape(rootAbs, rootReal, target); err != nil {
		return err
	}
	if _, err := os.Lstat(target); err == nil {
		targetReal, evalErr := filepath.EvalSymlinks(target)
		if evalErr != nil {
			return fmt.Errorf("world_edit: resolve target symlinks: %w", evalErr)
		}
		if !identityPathWithinRoot(rootReal, targetReal) {
			return fmt.Errorf("world_edit: symlink target %q escapes identity root", target)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("world_edit: inspect target: %w", err)
	}
	return nil
}

// PrepareWritePath creates the target parent while rejecting any existing
// symlink chain that escapes the identity root.
func (i Identity) PrepareWritePath(target string) error {
	rootAbs, err := filepath.Abs(filepath.Clean(i.Dir))
	if err != nil {
		return fmt.Errorf("world_edit: resolve identity root: %w", err)
	}
	if err := os.MkdirAll(rootAbs, 0o755); err != nil {
		return fmt.Errorf("world_edit: ensure identity root: %w", err)
	}
	if err := i.ValidateWritePath(target); err != nil {
		return err
	}
	rootReal, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		return fmt.Errorf("world_edit: resolve identity root symlinks: %w", err)
	}
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fmt.Errorf("world_edit: create parent dirs: %w", err)
	}
	parentReal, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return fmt.Errorf("world_edit: resolve parent symlinks: %w", err)
	}
	if !identityPathWithinRoot(rootReal, parentReal) {
		return fmt.Errorf("world_edit: symlink target %q escapes identity root", parent)
	}
	return nil
}

func cleanIdentityRelativePath(file string) (string, error) {
	file = strings.TrimSpace(file)
	if file == "" {
		return "", fmt.Errorf("world_edit: file is required")
	}
	if filepath.IsAbs(file) {
		return "", fmt.Errorf("world_edit: file must be a relative path inside the identity root")
	}
	clean := filepath.Clean(file)
	if clean == "." || clean == string(filepath.Separator) {
		return "", fmt.Errorf("world_edit: file must name a file inside the identity root")
	}
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("world_edit: path %q escapes identity root", file)
	}
	return clean, nil
}

func rejectIdentitySymlinkEscape(rootAbs, rootReal, target string) error {
	rel, err := filepath.Rel(rootAbs, target)
	if err != nil {
		return fmt.Errorf("world_edit: resolve relative target: %w", err)
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("world_edit: path %q escapes identity root", target)
	}

	current := rootAbs
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "" {
			continue
		}
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("world_edit: inspect path: %w", err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		realPath, err := filepath.EvalSymlinks(current)
		if err != nil {
			return fmt.Errorf("world_edit: resolve symlink: %w", err)
		}
		if !identityPathWithinRoot(rootReal, realPath) {
			return fmt.Errorf("world_edit: symlink target %q escapes identity root", current)
		}
	}
	return nil
}

func identityPathWithinRoot(root, path string) bool {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}
