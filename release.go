package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// AssetInfo identifies the exact file a release was installed from.
type AssetInfo struct {
	ID     int    `json:"id"`
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
}

// cachedManifest is the validated instllr.json of one asset, in root-owned
// state. The copy inside the release directory is writable by the app and is
// never read back.
type cachedManifest struct {
	Source   string    `json:"source"`
	Tag      string    `json:"tag"`
	Asset    AssetInfo `json:"asset"`
	Manifest *Conf     `json:"manifest"`
}

func (s *System) manifestPath(source, tag string, assetID int) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\n%s\n%d", source, tag, assetID))
	return s.Paths.state("manifests", hex.EncodeToString(sum[:])+".json")
}

func (s *System) assetDir() string { return s.Paths.state("assets") }

// loadManifest returns the manifest of a release asset, downloading and
// scanning the archive only when it has not been seen before.
func (s *System) loadManifest(ctx context.Context, cfg *InstllrConf, svc *Service, tag string, asset *ReleaseAsset) (*Conf, AssetInfo, error) {
	source := svc.Owner + "/" + svc.Repo
	path := s.manifestPath(source, tag, asset.Id)
	if data, err := s.readTrusted(path, true, 2*maxManifestBytes); err == nil {
		var m cachedManifest
		if json.Unmarshal(data, &m) == nil && m.Source == source && m.Tag == tag && m.Asset.ID == asset.Id &&
			m.Manifest != nil && m.Manifest.validate() == nil && digestMatches(asset, m.Asset.SHA256) {
			return m.Manifest, m.Asset, nil
		}
	}
	for _, dir := range []string{s.assetDir(), filepath.Dir(path)} {
		if err := s.ensurePrivateDir(dir); err != nil {
			return nil, AssetInfo{}, err
		}
	}
	file, sum, err := s.fetchAsset(ctx, cfg, svc, asset, s.assetDir())
	if err != nil {
		return nil, AssetInfo{}, err
	}
	raw, err := readArchiveManifest(file)
	if err != nil {
		return nil, AssetInfo{}, err
	}
	conf, err := parseConf(raw)
	if err != nil {
		return nil, AssetInfo{}, err
	}
	m := cachedManifest{Source: source, Tag: tag, Asset: AssetInfo{ID: asset.Id, Name: asset.Name, SHA256: sum}, Manifest: conf}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, AssetInfo{}, err
	}
	return conf, m.Asset, writeAtomic(path, data, 0600)
}

func digestMatches(asset *ReleaseAsset, sum string) bool {
	return !strings.HasPrefix(asset.Digest, "sha256:") || asset.Digest == "sha256:"+sum
}

// assetFile returns the archive that produced the manifest, from cache if its
// checksum still matches.
func (s *System) assetFile(ctx context.Context, cfg *InstllrConf, svc *Service, asset *ReleaseAsset, want AssetInfo) (string, error) {
	path := filepath.Join(s.assetDir(), fmt.Sprintf("asset-%d", asset.Id))
	if sum, err := fileSum(path); err == nil && sum == want.SHA256 {
		return path, nil
	}
	if err := s.ensurePrivateDir(s.assetDir()); err != nil {
		return "", err
	}
	path, sum, err := s.fetchAsset(ctx, cfg, svc, asset, s.assetDir())
	if err != nil {
		return "", err
	}
	if sum != want.SHA256 {
		return "", fmt.Errorf("asset %s changed between planning and installation", asset.Name)
	}
	return path, nil
}

func fileSum(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	_, err = io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), err
}

// stageRequest describes a release to unpack next to, never over, live code.
type stageRequest struct {
	Asset   string // verified archive
	Parent  string
	Name    string // directory name; a unique suffix is added unless Exact
	Exact   bool
	Conf    *Conf
	Deps    map[string]string
	Account *Account
	Path    string // executable search path for release-provided commands
}

// stageRelease unpacks a release and runs its dependency checks and install
// step as the service account. Nothing it does affects running services.
func (s *System) stageRelease(ctx context.Context, r stageRequest) (dir string, err error) {
	parent, err := os.OpenRoot(r.Parent)
	if err != nil {
		return "", err
	}
	defer parent.Close()
	name := r.Name
	if !r.Exact {
		name += "-" + fmt.Sprintf("%x", time.Now().UnixNano())
	}
	if err := parent.Mkdir(name, 0700); err != nil {
		return "", err
	}
	dir = filepath.Join(r.Parent, name)
	defer func() {
		if err != nil {
			err = errors.Join(err, parent.RemoveAll(name))
			dir = ""
		}
	}()
	root, err := parent.OpenRoot(name)
	if err != nil {
		return dir, err
	}
	defer root.Close()
	s.printf("Staging %s\n", dir)
	if err := extract(r.Asset, root); err != nil {
		return dir, err
	}
	if err := root.Chmod(".", 0755); err != nil {
		return dir, err
	}
	if err := chownTree(root, r.Account); err != nil {
		return dir, err
	}
	if err := s.checkDeps(ctx, r.Conf.Require, r.Deps, r.Account, r.Path); err != nil {
		return dir, err
	}
	if len(r.Conf.InstallStep) == 0 {
		return dir, nil
	}
	tool, ok := r.Deps[r.Conf.InstallStep[0]]
	if !ok {
		tool = r.Conf.InstallStep[0]
		if strings.Contains(tool, "/") && filepath.IsLocal(tool) {
			tool = filepath.Join(dir, tool)
		} else if tool, err = lookPath(tool, r.Path); err != nil {
			return dir, fmt.Errorf("install step: %w", err)
		}
	}
	if _, err := s.Run.Run(ctx, Cmd{
		Name: tool, Args: r.Conf.InstallStep[1:], Env: releaseEnv(r.Account, r.Path), Dir: dir,
		User: r.Account, Live: s.Out, Timeout: 30 * time.Minute,
	}); err != nil {
		return dir, fmt.Errorf("install step: %w", err)
	}
	return dir, nil
}
