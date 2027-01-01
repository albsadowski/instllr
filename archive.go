package main

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/xi2/xz"
)

const (
	maxAssetBytes    = 2 << 30
	maxExtractBytes  = 8 << 30
	maxExtractFiles  = 1_000_000
	maxManifestBytes = 1 << 20
	manifestName     = "instllr.json"
)

// walkArchive validates every entry of a tar.xz release and hands the supported
// ones to visit. Entries that are links or special files only reach visit when
// they are links that stay inside the release.
func walkArchive(assetPath string, visit func(name string, h *tar.Header, r io.Reader) error) error {
	f, err := os.Open(assetPath)
	if err != nil {
		return err
	}
	defer f.Close()
	xr, err := xz.NewReader(f, 0)
	if err != nil {
		return fmt.Errorf("release archive: %w", err)
	}
	limited := &io.LimitedReader{R: xr, N: maxExtractBytes}
	tr := tar.NewReader(limited)
	seen := map[string]bool{}
	for count := 0; ; count++ {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			if limited.N <= 0 {
				return fmt.Errorf("release archive expands to more than %d bytes", int64(maxExtractBytes))
			}
			return fmt.Errorf("release archive: %w", err)
		}
		if count >= maxExtractFiles {
			return fmt.Errorf("release archive has more than %d entries", maxExtractFiles)
		}
		if h.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		name := path.Clean(h.Name)
		if !filepath.IsLocal(h.Name) || validateText("name", h.Name) != nil {
			return fmt.Errorf("release archive entry %q has an unsafe path", h.Name)
		}
		switch h.Typeflag {
		case tar.TypeDir:
		case tar.TypeReg:
		case tar.TypeSymlink:
			if path.IsAbs(h.Linkname) || !filepath.IsLocal(path.Join(path.Dir(name), h.Linkname)) {
				return fmt.Errorf("release archive link %q points outside the release", h.Name)
			}
		case tar.TypeLink:
			if !filepath.IsLocal(h.Linkname) {
				return fmt.Errorf("release archive link %q points outside the release", h.Name)
			}
		default:
			return fmt.Errorf("release archive entry %q is a special file", h.Name)
		}
		if h.Typeflag != tar.TypeDir {
			if seen[name] {
				return fmt.Errorf("release archive contains %q twice", h.Name)
			}
			seen[name] = true
		}
		if name == manifestName && h.Typeflag != tar.TypeReg {
			return fmt.Errorf("%s in the release archive is not a regular file", manifestName)
		}
		if err := visit(name, h, tr); err != nil {
			return err
		}
	}
	// Read to the end so that the xz checksums cover the whole file.
	if _, err := io.Copy(io.Discard, limited); err != nil {
		return fmt.Errorf("release archive: %w", err)
	}
	if limited.N <= 0 {
		return fmt.Errorf("release archive expands to more than %d bytes", int64(maxExtractBytes))
	}
	return nil
}

// readArchiveManifest returns instllr.json after validating the whole archive.
func readArchiveManifest(assetPath string) ([]byte, error) {
	var manifest []byte
	err := walkArchive(assetPath, func(name string, h *tar.Header, r io.Reader) error {
		if name != manifestName {
			return nil
		}
		if h.Size > maxManifestBytes {
			return fmt.Errorf("%s is larger than %d bytes", manifestName, maxManifestBytes)
		}
		var err error
		manifest, err = io.ReadAll(r)
		return err
	})
	if err == nil && manifest == nil {
		err = fmt.Errorf("%s not found in the release archive", manifestName)
	}
	return manifest, err
}

// extract unpacks a release into target, which must be empty. All writes go
// through os.Root, so no entry can escape it.
func extract(assetPath string, target *os.Root) error {
	var links []string
	err := walkArchive(assetPath, func(name string, h *tar.Header, r io.Reader) error {
		if h.Typeflag == tar.TypeDir {
			return target.MkdirAll(name, 0755)
		}
		if err := target.MkdirAll(path.Dir(name), 0755); err != nil {
			return err
		}
		switch h.Typeflag {
		case tar.TypeSymlink:
			links = append(links, name)
			return target.Symlink(h.Linkname, name)
		case tar.TypeLink:
			return target.Link(path.Clean(h.Linkname), name)
		}
		w, err := target.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, err = io.Copy(w, r)
		if err == nil {
			// Setuid, setgid and sticky bits are dropped.
			err = w.Chmod(h.FileInfo().Mode().Perm())
		}
		return errors.Join(err, w.Close())
	})
	if err != nil {
		return err
	}
	// Chained links can resolve differently from their lexical form.
	for _, l := range links {
		if _, err := target.Stat(l); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("release archive link %q cannot be resolved inside the release", l)
		}
	}
	return nil
}

// chownTree hands a freshly extracted release to its service account. It never
// follows links and cannot leave the tree.
func chownTree(root *os.Root, acc *Account) error {
	return fs.WalkDir(root.FS(), ".", func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return root.Lchown(p, acc.UID, acc.GID)
	})
}

// isInside reports whether p is strictly below dir.
func isInside(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != "." && filepath.IsLocal(rel) && !strings.HasPrefix(rel, "..")
}
