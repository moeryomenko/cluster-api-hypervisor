package artifact

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type Runner interface {
	Run(context.Context, string, ...string) ([]byte, error)
}

type Builder struct {
	Root, QemuImg, Mkdosfs, Mcopy string
	Run                           Runner
}

type CIDATA struct {
	Path   string
	SHA256 string
}

func (b Builder) Verify(paths, checksums []string) error {
	if len(paths) != len(checksums) || len(paths) == 0 {
		return fmt.Errorf("artifact paths and checksums must have equal non-zero lengths")
	}

	for index, path := range paths {
		if err := VerifyOwnedFile(b.Root, path, checksums[index]); err != nil {
			return err
		}
	}

	return nil
}

// VerifyOwnedFile verifies a regular file under root against an externally supplied SHA-256.
func VerifyOwnedFile(root, path, checksum string) error {
	if len(checksum) != sha256.Size*2 {
		return fmt.Errorf("invalid artifact path or checksum: %q", path)
	}

	if _, err := hex.DecodeString(checksum); err != nil {
		return fmt.Errorf("invalid artifact path or checksum: %q", path)
	}

	resolved, err := resolveOwnedPath(root, path)
	if err != nil {
		return err
	}

	actual, err := fileSHA256(resolved)
	if err != nil {
		return err
	}

	if actual != strings.ToLower(checksum) {
		return fmt.Errorf("artifact checksum mismatch: %q", path)
	}

	return nil
}

// VerifyOwnedPath verifies that path is a regular, non-symlink file beneath root.
func VerifyOwnedPath(root, path string) error {
	_, err := resolveOwnedPath(root, path)
	return err
}

func resolveOwnedPath(root, path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("invalid artifact path: %q", path)
	}

	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("resolve artifact root: %w", err)
	}

	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("artifact path is not an owned regular file: %q", path)
	}

	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || !within(resolvedRoot, resolved) {
		return "", fmt.Errorf("artifact path is not an owned regular file: %q", path)
	}

	return resolved, nil
}

func fileSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("read artifact %q: %w", path, err)
	}
	defer func() { _ = file.Close() }()

	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", fmt.Errorf("read artifact %q: %w", path, err)
	}

	return hex.EncodeToString(hash.Sum(nil)), nil
}

func (b Builder) PrepareRootDisk(ctx context.Context, name, source string) (string, error) {
	if err := b.validName(name); err != nil {
		return "", err
	}

	if !filepath.IsAbs(source) || !regularFile(source) {
		return "", fmt.Errorf("invalid source image %q", source)
	}

	if err := os.MkdirAll(b.Root, 0o750); err != nil {
		return "", fmt.Errorf("create artifact root: %w", err)
	}

	destination := filepath.Join(b.Root, name+"-root.qcow2")
	if !within(b.Root, destination) {
		return "", fmt.Errorf("root disk path escaped artifact root")
	}

	if regularFile(destination) {
		return destination, nil
	}

	dir, err := os.MkdirTemp(b.Root, ".root-disk-")
	if err != nil {
		return "", fmt.Errorf("create root disk staging directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	staged := filepath.Join(dir, filepath.Base(destination))
	if _, err := b.Run.Run(ctx, b.QemuImg, "convert", "-O", "qcow2", source, staged); err != nil {
		return "", fmt.Errorf("create root disk: %w", err)
	}

	// Publish only after conversion succeeds. A retry or competing request
	// may already have published a complete disk, which must be preserved.
	if err := os.Link(staged, destination); err != nil && !(errors.Is(err, os.ErrExist) && regularFile(destination)) {
		return "", fmt.Errorf("publish root disk: %w", err)
	}

	return destination, nil
}

func (b Builder) PrepareCIDATA(ctx context.Context, name string, parts map[string][]byte) (CIDATA, error) {
	if err := b.validName(name); err != nil {
		return CIDATA{}, err
	}

	for _, required := range []string{"user-data", "meta-data", "network-config"} {
		if _, ok := parts[required]; !ok {
			return CIDATA{}, fmt.Errorf("CIDATA part %q is required", required)
		}
	}

	if err := os.MkdirAll(b.Root, 0o750); err != nil {
		return CIDATA{}, fmt.Errorf("create artifact root: %w", err)
	}

	staging := filepath.Join(b.Root, name+"-cidata-parts")
	if !within(b.Root, staging) {
		return CIDATA{}, fmt.Errorf("CIDATA staging escaped artifact root")
	}

	if err := os.MkdirAll(staging, 0o750); err != nil {
		return CIDATA{}, fmt.Errorf("create CIDATA staging: %w", err)
	}

	keys := make([]string, 0, len(parts))
	for key := range parts {
		keys = append(keys, key)
	}

	sort.Strings(keys)

	for _, key := range keys {
		if strings.Contains(key, "/") || key == "." || key == ".." {
			return CIDATA{}, fmt.Errorf("invalid CIDATA part %q", key)
		}

		if err := os.WriteFile(filepath.Join(staging, key), parts[key], 0o600); err != nil {
			return CIDATA{}, fmt.Errorf("write CIDATA part: %w", err)
		}
	}

	path := filepath.Join(b.Root, name+"-cidata.img")
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return CIDATA{}, err
	}

	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return CIDATA{}, err
	}

	if err := file.Truncate(4 << 20); err != nil {
		_ = file.Close()
		return CIDATA{}, err
	}

	if err := file.Close(); err != nil {
		return CIDATA{}, err
	}

	if _, err := b.Run.Run(ctx, b.Mkdosfs, "-F", "16", "-s", "1", "-n", "CIDATA", path); err != nil {
		return CIDATA{}, fmt.Errorf("format CIDATA: %w", err)
	}

	for _, key := range []string{"user-data", "meta-data", "network-config"} {
		if _, err := b.Run.Run(ctx, b.Mcopy, "-i", path, filepath.Join(staging, key), "::"+key); err != nil {
			return CIDATA{}, fmt.Errorf("copy CIDATA part %s: %w", key, err)
		}
	}

	contents, err := os.ReadFile(path)
	if err != nil {
		return CIDATA{}, err
	}

	digest := sha256.Sum256(contents)

	return CIDATA{Path: path, SHA256: fmt.Sprintf("%x", digest)}, nil
}

func (b Builder) validName(name string) error {
	if b.Run == nil || b.Root == "" || !filepath.IsAbs(b.Root) || name == "" || strings.ContainsAny(name, "/\\\r\n") {
		return fmt.Errorf("invalid artifact builder or name")
	}

	return nil
}

func within(root, path string) bool {
	relative, err := filepath.Rel(root, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func regularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}
