package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

type ReleaseAsset struct {
	Id     int    `json:"id"`
	Name   string `json:"name"`
	Url    string `json:"url"`
	Size   int64  `json:"size"`
	Digest string `json:"digest"`
}

type Release struct {
	Id     int            `json:"id"`
	Tag    string         `json:"tag_name"`
	Name   string         `json:"name"`
	Assets []ReleaseAsset `json:"assets"`
}

var (
	ownerRepoRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	tagRe       = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.+-]*$`)
)

// parseSource splits owner/repo and rejects anything else.
func parseSource(source string) (*Service, error) {
	owner, repo, ok := strings.Cut(source, "/")
	for _, p := range []string{owner, repo} {
		if !ok || !ownerRepoRe.MatchString(p) || strings.Trim(p, ".") == "" {
			return nil, fmt.Errorf("invalid source %q: expected owner/repo", source)
		}
	}
	return &Service{Owner: owner, Repo: repo}, nil
}

func validateTag(tag string) error {
	if !tagRe.MatchString(tag) || len(tag) > 128 {
		return fmt.Errorf("unsupported release tag %q", tag)
	}
	return nil
}

func (r *Release) GetAsset(assetName string) *ReleaseAsset {
	for i := range r.Assets {
		if strings.HasPrefix(r.Assets[i].Name, assetName) {
			return &r.Assets[i]
		}
	}
	return nil
}

// selectAsset applies the existing selection rules. The imperative CLI takes
// the first name with the given prefix; strict mode refuses to guess.
func (r *Release) selectAsset(assetName string, strict bool) (*ReleaseAsset, error) {
	if assetName == "" && len(r.Assets) != 1 {
		return nil, fmt.Errorf("release %s: expected exactly one release asset, found %d; set the asset name", r.Tag, len(r.Assets))
	}
	if strict && assetName != "" {
		var matches []*ReleaseAsset
		for i := range r.Assets {
			a := &r.Assets[i]
			if a.Name == assetName {
				return a, nil
			}
			if strings.HasPrefix(a.Name, assetName) {
				matches = append(matches, a)
			}
		}
		if len(matches) > 1 {
			return nil, fmt.Errorf("release %s: asset name %q matches %d assets", r.Tag, assetName, len(matches))
		}
	}
	if a := r.GetAsset(assetName); a != nil {
		return a, nil
	}
	return nil, fmt.Errorf("release %s: asset %q not found", r.Tag, assetName)
}

func (s *System) ghGet(ctx context.Context, cfg *InstllrConf, url string, accept string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if cfg.GhToken != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.GhToken)
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	res, err := s.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GitHub request failed: %w", err)
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		return nil, fmt.Errorf("unexpected response from GitHub API (%s): %d", url, res.StatusCode)
	}
	return res, nil
}

func (s *System) getRelease(ctx context.Context, cfg *InstllrConf, svc *Service) (*Release, error) {
	fragment := "latest"
	if svc.Tag != "" && svc.Tag != "latest" {
		fragment = "tags/" + url.PathEscape(svc.Tag)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	res, err := s.ghGet(ctx, cfg, fmt.Sprintf("%s/repos/%s/%s/releases/%s", s.API, svc.Owner, svc.Repo, fragment), "application/vnd.github+json")
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("reading GitHub release: %w", err)
	}
	var release Release
	if err := json.Unmarshal(body, &release); err != nil {
		return nil, fmt.Errorf("decoding GitHub release: %w", err)
	}
	if err := validateTag(release.Tag); err != nil {
		return nil, err
	}
	if fragment != "latest" && release.Tag != svc.Tag {
		return nil, fmt.Errorf("GitHub returned release %q for tag %q", release.Tag, svc.Tag)
	}
	return &release, nil
}

// fetchAsset downloads an asset into dir and returns its path and SHA-256. The
// file appears under its final name only when it is complete and verified.
func (s *System) fetchAsset(ctx context.Context, cfg *InstllrConf, svc *Service, asset *ReleaseAsset, dir string) (string, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	res, err := s.ghGet(ctx, cfg, fmt.Sprintf("%s/repos/%s/%s/releases/assets/%d", s.API, svc.Owner, svc.Repo, asset.Id), "application/octet-stream")
	if err != nil {
		return "", "", err
	}
	defer res.Body.Close()

	out, err := os.CreateTemp(dir, ".download-*")
	if err != nil {
		return "", "", err
	}
	defer os.Remove(out.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), io.LimitReader(res.Body, maxAssetBytes+1))
	if err = errors.Join(err, out.Close()); err != nil {
		return "", "", fmt.Errorf("downloading %s: %w", asset.Name, err)
	}
	sum := hex.EncodeToString(h.Sum(nil))
	switch {
	case n > maxAssetBytes:
		return "", "", fmt.Errorf("asset %s is larger than %d bytes", asset.Name, int64(maxAssetBytes))
	case asset.Size > 0 && n != asset.Size:
		return "", "", fmt.Errorf("asset %s: got %d bytes, expected %d", asset.Name, n, asset.Size)
	case strings.HasPrefix(asset.Digest, "sha256:") && asset.Digest != "sha256:"+sum:
		return "", "", fmt.Errorf("asset %s does not match its published digest", asset.Name)
	}
	path := filepath.Join(dir, fmt.Sprintf("asset-%d", asset.Id))
	return path, sum, os.Rename(out.Name(), path)
}
