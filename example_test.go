package main

import (
	"io/fs"
	"os"
	"strings"
	"testing"
)

// The documented examples must stay loadable.
func TestExampleInfraTree(t *testing.T) {
	t.Parallel()
	root := os.DirFS("examples/infra")
	tree := &repoTree{files: map[string]string{}, read: func(oid string) ([]byte, error) { return fs.ReadFile(root, oid) }}
	err := fs.WalkDir(root, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			tree.files[p] = p
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	apps, err := loadHost(tree, "vps-01")
	if err != nil {
		t.Fatal(err)
	}
	if len(apps) != 2 || apps[0].Name != "api.example.com" || apps[0].Secrets == nil || apps[1].Secrets != nil {
		t.Errorf("apps = %+v", apps)
	}
	rules, err := os.ReadFile("examples/infra/.sops.yaml")
	if err != nil || strings.Contains(string(rules), "AGE-SECRET-KEY") {
		t.Errorf("unexpected key material (%v)", err)
	}
}
