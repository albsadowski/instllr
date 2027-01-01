package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

type ConfRequire struct {
	App        string   `json:"app"`
	Version    []string `json:"version"`
	MinVersion string   `json:"minVersion"`
}

type EnvConf struct {
	Require []string `json:"require"`
}

// SecretsConf lists the credentials one unit reads from $CREDENTIALS_DIRECTORY.
type SecretsConf struct {
	Require []string `json:"require"`
}

type Worker struct {
	Name    string      `json:"name"`
	Run     []string    `json:"run"`
	Secrets SecretsConf `json:"secrets"`
}

type Conf struct {
	Require     []ConfRequire `json:"require"`
	InstallStep []string      `json:"install"`
	Run         []string      `json:"run"`
	Env         EnvConf       `json:"env"`
	Secrets     SecretsConf   `json:"secrets"`
	Workers     []Worker      `json:"workers"`
}

type InstllrConf struct {
	GhToken string `json:"ghToken"`
}

// loadInstllrConfig finds the GitHub token in ~/.instllr.json or GH_TOKEN.
func (s *System) loadInstllrConfig() (*InstllrConf, error) {
	home := s.Getenv("HOME")
	if home == "" { // systemd system services have no HOME
		if u, err := user.Current(); err == nil {
			home = u.HomeDir
		}
	}
	content, err := os.ReadFile(filepath.Join(home, ".instllr.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return &InstllrConf{GhToken: s.Getenv("GH_TOKEN")}, nil
	}
	if err != nil {
		return nil, err
	}
	var cfg InstllrConf
	if json.Unmarshal(content, &cfg) != nil {
		return nil, errors.New("~/.instllr.json is not valid JSON")
	}
	return &cfg, nil
}

func parseConf(content []byte) (*Conf, error) {
	var conf Conf
	if err := json.Unmarshal(content, &conf); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", manifestName, err)
	}
	if err := conf.validate(); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", manifestName, err)
	}
	return &conf, nil
}

func (c *Conf) validate() error {
	if len(c.Run) == 0 {
		return errors.New("run is missing")
	}
	for _, r := range c.Require {
		if r.App == "" {
			return errors.New("require entry without app")
		}
	}
	if err := validateSecretIDs("secrets", c.Secrets.Require); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, w := range c.Workers {
		if err := validateServiceName(w.Name); err != nil {
			return fmt.Errorf("worker: %w", err)
		}
		if seen[w.Name] {
			return fmt.Errorf("worker %q is declared twice", w.Name)
		}
		seen[w.Name] = true
		if len(w.Run) == 0 {
			return fmt.Errorf("worker %q has no run command", w.Name)
		}
		if err := validateSecretIDs("worker "+w.Name+" secrets", w.Secrets.Require); err != nil {
			return err
		}
	}
	for _, id := range c.secretIDs() {
		if slices.Contains(c.Env.Require, id) {
			return fmt.Errorf("%s is required both as env and as a secret", id)
		}
	}
	return nil
}

func validateSecretIDs(what string, ids []string) error {
	seen := map[string]bool{}
	for _, id := range ids {
		if !secretIDRe.MatchString(id) {
			return fmt.Errorf("%s: invalid credential name %q", what, id)
		}
		if seen[id] {
			return fmt.Errorf("%s: %s is listed twice", what, id)
		}
		seen[id] = true
	}
	return nil
}

// secretIDs is the sorted union of what all units of the release declare.
func (c *Conf) secretIDs() []string {
	ids := slices.Clone(c.Secrets.Require)
	for _, w := range c.Workers {
		ids = append(ids, w.Secrets.Require...)
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// checkEnv verifies the public environment against the manifest.
func (c *Conf) checkEnv(appEnv []string) error {
	have := map[string]bool{}
	for _, e := range appEnv {
		key, _, _ := strings.Cut(e, "=")
		have[key] = true
	}
	for _, r := range c.Env.Require {
		if !have[r] {
			return fmt.Errorf("required application env variable '%s' not found", r)
		}
	}
	for _, id := range c.secretIDs() {
		if have[id] {
			return fmt.Errorf("%s is a declared secret and must not be set as public env", id)
		}
	}
	return nil
}

var vreplacer = strings.NewReplacer(
	"v", "",
	"\n", "",
	"\r", "",
)

func cmpVersion(v1 string, v2 string) (int, error) {
	parse := func(v string) ([]int, error) {
		var out []int
		for _, p := range strings.Split(vreplacer.Replace(v), ".") {
			n, err := strconv.Atoi(p)
			if err != nil {
				return nil, fmt.Errorf("version %q is not numeric", strings.TrimSpace(v))
			}
			out = append(out, n)
		}
		return out, nil
	}
	a, err := parse(v1)
	if err != nil {
		return 0, err
	}
	b, err := parse(v2)
	if err != nil {
		return 0, err
	}
	if len(a) != len(b) {
		return 0, fmt.Errorf("incompatible version format: %s vs %s", v1, v2)
	}
	return slices.Compare(a, b), nil
}

// checkUpgrade allows identical tags without parsing them and blocks downgrades.
func checkUpgrade(installed, wanted string) error {
	if installed == "" || installed == wanted {
		return nil
	}
	c, err := cmpVersion(wanted, installed)
	if err != nil {
		return fmt.Errorf("cannot tell whether %s is newer than the installed %s: %w", wanted, installed, err)
	}
	if c < 0 {
		return fmt.Errorf("refusing to downgrade from %s to %s; publish a newer release instead", installed, wanted)
	}
	return nil
}

// releaseEnv is the whole environment visible to release-provided commands.
func releaseEnv(acc *Account, searchPath string) []string {
	return []string{
		"PATH=" + searchPath,
		"HOME=" + acc.Home,
		"USER=" + acc.Name,
		"LOGNAME=" + acc.Name,
		"LANG=C.UTF-8",
	}
}

func searchPath(nodePath string) string {
	if nodePath == "" {
		return trustedPath
	}
	return nodePath + ":" + trustedPath
}

// resolveDeps finds the declared dependencies without executing any of them.
func resolveDeps(require []ConfRequire, path string) (map[string]string, error) {
	deps := make(map[string]string)
	for _, r := range require {
		p, err := lookPath(r.App, path)
		if err != nil {
			return nil, fmt.Errorf("dependency check: %w", err)
		}
		deps[r.App] = p
	}
	return deps, nil
}

// checkDeps runs the release's version commands as the service account.
func (s *System) checkDeps(ctx context.Context, require []ConfRequire, deps map[string]string, acc *Account, path string) error {
	for _, r := range require {
		if len(r.Version) == 0 {
			return fmt.Errorf("dependency check: no version command specified for %s", r.App)
		}
		if r.Version[0] != r.App {
			return fmt.Errorf("dependency check: invalid version command for %s", r.App)
		}
		out, err := s.Run.Run(ctx, Cmd{
			Name: deps[r.App], Args: r.Version[1:], Env: releaseEnv(acc, path), Dir: "/",
			User: acc, Timeout: time.Minute, MaxOutput: 64 << 10,
		})
		if err != nil {
			return fmt.Errorf("dependency check: version of %s: %w", r.App, err)
		}
		version := strings.TrimSpace(string(out))
		c, err := cmpVersion(version, r.MinVersion)
		if err != nil {
			return fmt.Errorf("dependency check: %s: %w", r.App, err)
		}
		if c < 0 {
			return fmt.Errorf("dependency check: %s: min version required: %s, found: %s", r.App, r.MinVersion, version)
		}
		s.printf("Dependency check: %s %s OK (%s)\n", r.App, version, deps[r.App])
	}
	return nil
}
