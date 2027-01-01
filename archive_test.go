package main

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type tarEntry struct {
	name, body, link string
	kind             byte
	mode             int64
}

func archive(t *testing.T, entries ...tarEntry) []byte {
	t.Helper()
	var raw bytes.Buffer
	w := tar.NewWriter(&raw)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: e.kind, Linkname: e.link, Size: int64(len(e.body)), Mode: e.mode}
		if h.Typeflag == 0 {
			h.Typeflag = tar.TypeReg
		}
		if h.Mode == 0 {
			h.Mode = 0755
		}
		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		io.WriteString(w, e.body)
	}
	w.Close()
	cmd := exec.Command("xz", "-c", "-0")
	cmd.Stdin = &raw
	out, err := cmd.Output()
	if err != nil {
		t.Skip("xz is required to build release fixtures")
	}
	return out
}

func TestExtract(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := filepath.Join(dir, "a.tar.xz")
	data := archive(t, tarEntry{name: "./", kind: tar.TypeDir}, tarEntry{name: "./instllr.json", body: `{"run":["a"]}`, mode: 0644},
		tarEntry{name: "bin/app", body: "#!", mode: 04755}, tarEntry{name: "lib/app", kind: tar.TypeSymlink, link: "../bin/app"},
		tarEntry{name: "hard", kind: tar.TypeLink, link: "bin/app"})
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	root := tempRoot(t)
	if err := extract(file, root); err != nil {
		t.Fatal(err)
	}
	info, err := root.Stat("bin/app")
	if err != nil || info.Mode() != 0755 {
		t.Errorf("mode = %v, %v; setuid must be dropped", info.Mode(), err)
	}
	if got, err := root.ReadFile("lib/app"); err != nil || string(got) != "#!" {
		t.Errorf("symlink: %q %v", got, err)
	}
	if err := chownTree(root, &Account{UID: os.Getuid(), GID: os.Getgid()}); err != nil {
		t.Error(err)
	}
	if m, err := readArchiveManifest(file); err != nil || string(m) != `{"run":["a"]}` {
		t.Errorf("manifest %q %v", m, err)
	}

	if err := os.WriteFile(file, data[:len(data)-20], 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readArchiveManifest(file); err == nil {
		t.Error("truncated archive accepted")
	}
}

func tempRoot(t *testing.T) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return root
}

func TestExtractRejectsUnsafeArchives(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, want string
		entries    []tarEntry
	}{
		{"traversal", "unsafe path", []tarEntry{{name: "../x", body: "x"}}},
		{"nested traversal", "unsafe path", []tarEntry{{name: "a/../../x", body: "x"}}},
		{"absolute path", "unsafe path", []tarEntry{{name: "/etc/x", body: "x"}}},
		{"absolute link", "outside the release", []tarEntry{{name: "l", kind: tar.TypeSymlink, link: "/etc"}}},
		{"escaping link", "outside the release", []tarEntry{{name: "a/l", kind: tar.TypeSymlink, link: "../../x"}}},
		{"escaping hard link", "outside the release", []tarEntry{{name: "l", kind: tar.TypeLink, link: "../x"}}},
		{"chained links", "", []tarEntry{{name: "d/e", kind: tar.TypeDir}, {name: "a", kind: tar.TypeSymlink, link: "d/e"}, {name: "a/up", kind: tar.TypeSymlink, link: "../d/../../x"}}},
		{"device", "special file", []tarEntry{{name: "d", kind: tar.TypeChar}}},
		{"fifo", "special file", []tarEntry{{name: "f", kind: tar.TypeFifo}}},
		{"duplicate", "twice", []tarEntry{{name: "a", body: "1"}, {name: "./a", body: "2"}}},
		{"manifest link", "not a regular file", []tarEntry{{name: "x", body: "{}"}, {name: "instllr.json", kind: tar.TypeSymlink, link: "x"}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "a.tar.xz")
			if err := os.WriteFile(file, archive(t, c.entries...), 0600); err != nil {
				t.Fatal(err)
			}
			if err := extract(file, tempRoot(t)); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("error = %v, want %q", err, c.want)
			}
		})
	}
}
