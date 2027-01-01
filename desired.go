package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

const defaultConfigPath = "/etc/instllr/config.yaml"

// Bootstrap is the root-owned local file that unlocks the infra repository.
type Bootstrap struct {
	HostID     string `yaml:"host_id"`
	Repo       string `yaml:"repo"`
	Branch     string `yaml:"branch"`
	SSHKeyFile string `yaml:"ssh_key_file"`
	KnownHosts string `yaml:"known_hosts_file"`
	AgeKeyFile string `yaml:"age_key_file"`
	NodePath   string `yaml:"node_path"` // optional; NODE_PATH is the fallback
}

// AppSpec is one validated apps/<id>/deployment.yaml.
type AppSpec struct {
	ID           string
	Source       Service // Tag holds the requested version
	Name         string
	Host         string
	Port         int
	ServerNames  []string
	WS           bool
	UpstreamHost string
	AssetName    string
	Env          []string // sorted KEY=VALUE
	Secrets      []byte   // encrypted; nil when the app has no secrets file
}

// Snapshot is the desired state of this host at one commit.
type Snapshot struct {
	Commit string
	Apps   []AppSpec // sorted by ID
}

var (
	pathIDRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	branchRe   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_./-]*$`)
	safePathRe = regexp.MustCompile(`^/[A-Za-z0-9_./-]+$`)
	scpRepoRe  = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*@[A-Za-z0-9][A-Za-z0-9.-]*:[A-Za-z0-9_~/][A-Za-z0-9_~./-]*$`)
	sshRepoRe  = regexp.MustCompile(`^ssh://[A-Za-z0-9_][A-Za-z0-9_.-]*@[A-Za-z0-9][A-Za-z0-9.-]*(:[0-9]+)?/[A-Za-z0-9_~./-]+$`)
	commitRe   = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
)

func validatePathID(what, id string) error {
	if !pathIDRe.MatchString(id) || strings.Contains(id, "..") {
		return fmt.Errorf("invalid %s %q", what, id)
	}
	return nil
}

// decodeStrict rejects unknown fields, duplicate keys, aliases and additional
// documents.
func decodeStrict(data []byte, out any) error {
	var node yaml.Node
	if err := yaml.Unmarshal(data, &node); err != nil {
		return err
	}
	if len(node.Content) == 0 {
		return errors.New("empty document")
	}
	if hasAlias(&node) {
		return errors.New("YAML anchors and aliases are not supported")
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(out); err != nil {
		return err
	}
	if err := dec.Decode(&yaml.Node{}); err != io.EOF {
		return errors.New("expected exactly one YAML document")
	}
	return nil
}

func hasAlias(n *yaml.Node) bool {
	return n.Kind == yaml.AliasNode || n.Anchor != "" || slices.ContainsFunc(n.Content, hasAlias)
}

func (s *System) loadBootstrap(path string) (*Bootstrap, error) {
	data, err := s.readTrusted(path, false, 64<<10)
	if err != nil {
		return nil, fmt.Errorf("bootstrap config: %w", err)
	}
	var b Bootstrap
	if err := decodeStrict(data, &b); err != nil {
		return nil, fmt.Errorf("bootstrap config %s: %w", path, err)
	}
	fail := func(format string, args ...any) (*Bootstrap, error) {
		return nil, fmt.Errorf("bootstrap config %s: "+format, append([]any{path}, args...)...)
	}
	if err := validatePathID("host_id", b.HostID); err != nil {
		return fail("%w", err)
	}
	local := s.allowLocalRepo && filepath.IsAbs(b.Repo)
	if !local && !scpRepoRe.MatchString(b.Repo) && !sshRepoRe.MatchString(b.Repo) {
		return fail("repo must be an SSH address such as git@github.com:owner/infra.git")
	}
	if !branchRe.MatchString(b.Branch) || strings.Contains(b.Branch, "..") || strings.Contains(b.Branch, "//") ||
		strings.HasSuffix(b.Branch, "/") || strings.HasSuffix(b.Branch, ".lock") {
		return fail("invalid branch %q", b.Branch)
	}
	for _, f := range []struct{ key, path string }{
		{"ssh_key_file", b.SSHKeyFile}, {"known_hosts_file", b.KnownHosts}, {"age_key_file", b.AgeKeyFile},
	} {
		if !safePathRe.MatchString(f.path) || filepath.Clean(f.path) != f.path {
			return fail("%s must be an absolute path without special characters", f.key)
		}
	}
	if b.NodePath == "" {
		b.NodePath = s.Getenv("NODE_PATH")
	}
	if b.NodePath != "" && !safePathRe.MatchString(b.NodePath) {
		return fail("node_path must be one absolute directory")
	}
	return &b, nil
}

// checkKeys verifies ownership and permissions of the private bootstrap files.
func (s *System) checkKeys(b *Bootstrap) error {
	_, err1 := s.readTrusted(b.SSHKeyFile, true, 1<<20)
	known, err2 := s.readTrusted(b.KnownHosts, false, 16<<20)
	if err2 == nil && len(bytes.TrimSpace(known)) == 0 {
		err2 = fmt.Errorf("%s is empty", b.KnownHosts)
	}
	age, err3 := s.readTrusted(b.AgeKeyFile, true, 1<<20)
	if err3 == nil && !bytes.Contains(age, []byte("AGE-SECRET-KEY-")) {
		err3 = fmt.Errorf("%s contains no age identity", b.AgeKeyFile)
	}
	return errors.Join(err1, err2, err3)
}

// git runs one noninteractive Git command that ignores user and system
// configuration, hooks, credential helpers and every transport except SSH.
func (s *System) git(ctx context.Context, b *Bootstrap, args ...string) ([]byte, error) {
	protocols := "ssh"
	if s.allowLocalRepo {
		protocols = "ssh:file"
	}
	// Git passes this string to a shell; every path was restricted by safePathRe.
	ssh := strings.Join([]string{
		"ssh", "-F", "/dev/null", "-i", b.SSHKeyFile,
		"-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none",
		"-o", "BatchMode=yes", "-o", "PasswordAuthentication=no", "-o", "KbdInteractiveAuthentication=no",
		"-o", "StrictHostKeyChecking=yes", "-o", "UserKnownHostsFile=" + b.KnownHosts,
		"-o", "GlobalKnownHostsFile=/dev/null", "-o", "UpdateHostKeys=no",
		"-o", "ConnectTimeout=15", "-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=2",
	}, " ")
	base := []string{"-c", "core.hooksPath=/dev/null", "-c", "credential.helper=", "-c", "core.fsmonitor=false", "-c", "gc.autoDetach=false", "-c", "transfer.fsckObjects=true"}
	return s.Run.Run(ctx, Cmd{
		Name: "git",
		Args: append(base, args...),
		Env: []string{
			"PATH=" + trustedPath, "LC_ALL=C.UTF-8", "HOME=" + s.Paths.state("empty"),
			"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0",
			"GIT_ALLOW_PROTOCOL=" + protocols, "GIT_SSH_COMMAND=" + ssh, "GIT_SSH_VARIANT=ssh",
			"GIT_NO_REPLACE_OBJECTS=1",
		},
		Timeout:   2 * time.Minute,
		MaxOutput: 32 << 20,
	})
}

// fetchSnapshot fetches the configured branch and loads this host's apps from
// that one commit. It never falls back to previously fetched data.
func (s *System) fetchSnapshot(ctx context.Context, b *Bootstrap) (*Snapshot, error) {
	for _, dir := range []string{s.Paths.state("empty"), s.Paths.state("git")} {
		if err := s.ensurePrivateDir(dir); err != nil {
			return nil, err
		}
	}
	repo := s.Paths.state("git", "infra.git")
	if !exists(filepath.Join(repo, "HEAD")) {
		if _, err := s.git(ctx, b, "init", "--quiet", "--bare", "--template=", repo); err != nil {
			return nil, err
		}
	}
	const ref = "refs/instllr/desired"
	if _, err := s.git(ctx, b, "--git-dir="+repo, "fetch", "--quiet", "--force", "--depth=1", "--no-tags",
		"--no-recurse-submodules", "--no-write-fetch-head", "--", b.Repo, "+refs/heads/"+b.Branch+":"+ref); err != nil {
		return nil, fmt.Errorf("fetching %s: %w", b.Repo, err)
	}
	out, err := s.git(ctx, b, "--git-dir="+repo, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return nil, err
	}
	commit := strings.TrimSpace(string(out))
	if !commitRe.MatchString(commit) {
		return nil, errors.New("git returned an invalid commit ID")
	}
	tree, err := s.loadTree(ctx, b, repo, commit)
	if err != nil {
		return nil, err
	}
	apps, err := loadHost(tree, b.HostID)
	if err != nil {
		return nil, fmt.Errorf("infra commit %.12s: %w", commit, err)
	}
	return &Snapshot{Commit: commit, Apps: apps}, nil
}

// repoTree reads regular files of one commit.
type repoTree struct {
	files map[string]string // path -> object ID
	read  func(oid string) ([]byte, error)
}

func (t *repoTree) get(path string) ([]byte, error) {
	oid, ok := t.files[path]
	if !ok {
		return nil, fmt.Errorf("%s: %w", path, fs.ErrNotExist)
	}
	return t.read(oid)
}

func (s *System) loadTree(ctx context.Context, b *Bootstrap, repo, commit string) (*repoTree, error) {
	out, err := s.git(ctx, b, "--git-dir="+repo, "ls-tree", "-r", "-l", "-z", "--full-tree", commit)
	if err != nil {
		return nil, err
	}
	t := &repoTree{files: map[string]string{}, read: func(oid string) ([]byte, error) {
		return s.git(ctx, b, "--git-dir="+repo, "cat-file", "blob", oid)
	}}
	for _, entry := range strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		meta, path, _ := strings.Cut(entry, "\t")
		if first, _, _ := strings.Cut(path, "/"); first != "hosts" && first != "apps" {
			continue
		}
		f := strings.Fields(meta) // mode type oid size
		if len(f) != 4 || f[1] != "blob" || f[0] != "100644" && f[0] != "100755" {
			return nil, fmt.Errorf("infra repository: %q is a symlink or submodule, which is not supported", path)
		}
		if size, err := strconv.Atoi(f[3]); err != nil || size > maxSecretsFile {
			return nil, fmt.Errorf("infra repository: %q is too large", path)
		}
		t.files[path] = f[2]
	}
	return t, nil
}

func loadHost(tree *repoTree, hostID string) ([]AppSpec, error) {
	path := "hosts/" + hostID + ".yaml"
	data, err := tree.get(path)
	if err != nil {
		return nil, err
	}
	var host struct {
		Apps *[]string `yaml:"apps"`
	}
	if err := decodeStrict(data, &host); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if host.Apps == nil {
		return nil, fmt.Errorf("%s: apps is missing", path)
	}
	ids := slices.Clone(*host.Apps)
	slices.Sort(ids)
	var apps []AppSpec
	var errs []error
	for i, id := range ids {
		if i > 0 && ids[i-1] == id {
			return nil, fmt.Errorf("%s: app %q is assigned twice", path, id)
		}
		app, err := loadApp(tree, id)
		if err != nil {
			errs = append(errs, fmt.Errorf("app %s: %w", id, err))
			continue
		}
		apps = append(apps, *app)
	}
	errs = append(errs, checkConflicts(apps))
	return apps, errors.Join(errs...)
}

// envMap accepts plain scalars and keeps their literal spelling.
type envMap map[string]string

func (e *envMap) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return errors.New("env must be a map")
	}
	*e = envMap{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i].Value, n.Content[i+1]
		if _, dup := (*e)[k]; dup {
			return fmt.Errorf("env %q is defined twice", k)
		}
		if v.Kind != yaml.ScalarNode || v.Tag == "!!null" || v.Tag == "!!binary" {
			return fmt.Errorf("env %q must be a string", k)
		}
		(*e)[k] = v.Value
	}
	return nil
}

func loadApp(tree *repoTree, id string) (*AppSpec, error) {
	if err := validatePathID("app ID", id); err != nil {
		return nil, err
	}
	data, err := tree.get("apps/" + id + "/deployment.yaml")
	if err != nil {
		return nil, err
	}
	var d struct {
		Source       string   `yaml:"source"`
		Version      string   `yaml:"version"`
		Name         string   `yaml:"name"`
		Host         string   `yaml:"host"`
		Port         int      `yaml:"port"`
		ServerNames  []string `yaml:"server_names"`
		WS           bool     `yaml:"ws"`
		UpstreamHost string   `yaml:"upstream_host"`
		AssetName    string   `yaml:"asset_name"`
		Env          envMap   `yaml:"env"`
	}
	if err := decodeStrict(data, &d); err != nil {
		return nil, fmt.Errorf("deployment.yaml: %w", err)
	}
	svc, err := parseSource(d.Source)
	if err != nil {
		return nil, err
	}
	if d.Version == "" {
		return nil, errors.New("version is required: an exact tag or latest")
	}
	if err := validateTag(d.Version); err != nil {
		return nil, err
	}
	svc.Tag = d.Version
	a := &AppSpec{ID: id, Source: *svc, Name: d.Name, Host: d.Host, Port: d.Port, ServerNames: d.ServerNames,
		WS: d.WS, UpstreamHost: d.UpstreamHost, AssetName: d.AssetName}
	if a.Name == "" {
		a.Name = a.Host
	}
	if a.Name == "" {
		return nil, errors.New("either host or name is required")
	}
	if err := validateServiceName(a.Name); err != nil {
		return nil, err
	}
	if a.Host == "" {
		if len(a.ServerNames) > 0 || a.WS || a.UpstreamHost != "" {
			return nil, errors.New("server_names, ws and upstream_host require host")
		}
	} else {
		if err := validateServiceName(a.Host); err != nil {
			return nil, fmt.Errorf("invalid host %q", a.Host)
		}
		if a.Port == 0 {
			return nil, errors.New("port is required with host")
		}
		if a.UpstreamHost == "" {
			a.UpstreamHost = defaultUpstream
		}
		if err := validateUpstreamHost(a.UpstreamHost); err != nil {
			return nil, err
		}
		if err := validateServerNames(a.Host, a.ServerNames); err != nil {
			return nil, err
		}
	}
	if a.Port < 0 || a.Port > 65535 {
		return nil, fmt.Errorf("invalid port %d", a.Port)
	}
	if err := validateText("asset_name", a.AssetName); err != nil {
		return nil, err
	}
	for k, v := range d.Env {
		a.Env = append(a.Env, k+"="+v)
	}
	slices.Sort(a.Env)
	for k := range d.Env {
		if !envNameRe.MatchString(k) {
			return nil, fmt.Errorf("invalid env name %q", k)
		}
	}
	if err := validateEnv(a.Env); err != nil {
		return nil, err
	}
	a.Secrets, err = tree.get("apps/" + id + "/secrets.enc.yaml")
	if errors.Is(err, fs.ErrNotExist) {
		return a, nil
	}
	if err == nil {
		err = checkSopsFile(a.Secrets)
	}
	if err != nil {
		return nil, fmt.Errorf("secrets.enc.yaml: %w", err)
	}
	return a, nil
}

// checkConflicts rejects apps that would fight over a name or a port.
func checkConflicts(apps []AppSpec) error {
	taken := map[string]string{}
	var errs []error
	claim := func(id, what string) {
		if other, ok := taken[what]; ok && other != id {
			errs = append(errs, fmt.Errorf("apps %s and %s both use %s", other, id, what))
		}
		taken[what] = id
	}
	for _, a := range apps {
		claim(a.ID, "service name "+a.Name)
		if a.Port != 0 {
			upstream := a.UpstreamHost
			if upstream == "" || upstream == "localhost" {
				upstream = defaultUpstream
			}
			claim(a.ID, "upstream "+net.JoinHostPort(strings.ToLower(upstream), strconv.Itoa(a.Port)))
		}
		if a.Host == "" {
			continue
		}
		claim(a.ID, "nginx host "+strings.ToLower(a.Host))
		names := a.ServerNames
		if len(names) == 0 {
			names = []string{a.Host}
		}
		for _, n := range names {
			claim(a.ID, "server name "+strings.ToLower(n))
		}
	}
	return errors.Join(errs...)
}

// ensureDirs creates the directories activation writes into.
func (s *System) ensureDirs(units []string) error {
	dirs := []string{s.Paths.state(), s.Paths.state("apps"), s.Paths.state("credentials")}
	for _, u := range units {
		dirs = append(dirs, s.Paths.state("credentials", u))
	}
	for _, d := range dirs {
		if err := s.ensurePrivateDir(d); err != nil {
			return err
		}
	}
	return os.MkdirAll(filepath.Dir(s.Paths.marker("x")), 0755)
}
