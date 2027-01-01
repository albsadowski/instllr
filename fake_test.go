package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeHost implements the privileged tools in memory. Git and commands from
// releases are executed for real.
type fakeHost struct {
	t        *testing.T
	paths    Paths
	units    map[string]*fakeUnit
	users    map[string]*fakeUser
	nextPID  int
	nonce    int
	calls    []string          // mutating calls only
	all      []Cmd             // everything, for leak checks
	fail     map[string]string // command prefix -> error detail
	hostKey  string
	version  string
	realSops string
}

type fakeUser struct {
	uid, gid             int
	comment, home, shell string
}

// addUser creates an account that has nothing to do with instllr.
func (h *fakeHost) addUser(name string) *fakeUser {
	h.users[name] = &fakeUser{os.Getuid(), os.Getgid(), "A Person", h.paths.home(name), "/bin/bash"}
	if err := os.MkdirAll(h.paths.home(name), 0755); err != nil {
		h.t.Fatal(err)
	}
	return h.users[name]
}

type fakeUnit struct {
	active, sub string
	enabled     bool
	pid         int
	invocation  string
	env         []string
	creds       map[string]string // as delivered at the last start
}

func (h *fakeHost) unit(name string) *fakeUnit {
	name = strings.TrimSuffix(name, ".service")
	if h.units[name] == nil {
		h.units[name] = &fakeUnit{active: "inactive", sub: "dead"}
	}
	return h.units[name]
}

func (h *fakeHost) start(name string) error {
	name = strings.TrimSuffix(name, ".service")
	u := h.unit(name)
	h.nextPID++
	u.pid, u.active, u.sub, u.creds, u.env = h.nextPID, "active", "running", map[string]string{}, nil
	u.invocation = fmt.Sprintf("%032x", h.nextPID)
	if name == "nginx" {
		return nil
	}
	data, err := os.ReadFile(h.paths.unit(name))
	if err != nil {
		return &ExitError{Tool: "systemctl", Code: 5, Detail: "unit not found"}
	}
	for _, line := range strings.Split(string(data), "\n") {
		if v, ok := strings.CutPrefix(line, "LoadCredentialEncrypted="); ok {
			id, path, _ := strings.Cut(v, ":")
			blob, err := os.ReadFile(path)
			if err != nil {
				u.active, u.sub = "failed", "failed"
				return nil
			}
			value, err := h.open(id, blob)
			if err != nil {
				u.active, u.sub = "failed", "failed"
				return nil
			}
			u.creds[id] = string(value)
		}
		if v, ok := strings.CutPrefix(line, "Environment="); ok {
			u.env = append(u.env, v)
		}
		if strings.HasPrefix(line, "ExecStart=") && strings.HasSuffix(line, "/crash") {
			u.active, u.sub = "activating", "auto-restart"
		}
	}
	return nil
}

func (h *fakeHost) seal(id string, value []byte) []byte {
	h.nonce++
	return []byte(base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "%s|%d|%s|%x", h.hostKey, h.nonce, id, value)))
}

func (h *fakeHost) open(id string, blob []byte) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(string(blob))
	f := strings.Split(string(raw), "|")
	if err != nil || len(f) != 4 || f[0] != h.hostKey || f[2] != id {
		return nil, &ExitError{Tool: "systemd-creds", Code: 1}
	}
	var value []byte
	fmt.Sscanf(f[3], "%x", &value)
	return value, nil
}

var encRe = regexp.MustCompile(`(?m)^([A-Za-z_][A-Za-z0-9_]*): ENC\[AES256_GCM,data:([^,]+),`)

func (h *fakeHost) Run(ctx context.Context, c Cmd) ([]byte, error) {
	h.all = append(h.all, c)
	line := strings.Join(append([]string{filepath.Base(c.Name)}, c.Args...), " ")
	for prefix, detail := range h.fail {
		if strings.HasPrefix(line, prefix) {
			e := &ExitError{Tool: c.Name, Code: 1}
			if !c.Sensitive {
				e.Detail = detail
			}
			return nil, e
		}
	}
	if c.Name == "git" || filepath.IsAbs(c.Name) {
		return execRunner{}.Run(ctx, c)
	}
	mutating := true
	defer func() {
		if mutating {
			h.calls = append(h.calls, line)
		}
	}()
	switch c.Name {
	case "getent":
		mutating = false
		u := h.users[c.Args[1]]
		if u == nil {
			return nil, &ExitError{Tool: "getent", Code: 2}
		}
		return fmt.Appendf(nil, "%s:x:%d:%d:%s:%s:%s\n", c.Args[1], u.uid, u.gid, u.comment, u.home, u.shell), nil
	case "useradd":
		u := h.addUser(c.Args[len(c.Args)-1])
		for i, a := range c.Args {
			switch a {
			case "--comment":
				u.comment = c.Args[i+1]
			case "--home-dir":
				u.home = c.Args[i+1]
			case "--shell":
				u.shell = c.Args[i+1]
			}
		}
		return nil, nil
	case "systemd-analyze":
		mutating = false
		return nil, nil
	case "nginx":
		mutating = false
		files, _ := filepath.Glob(h.paths.nginx("*"))
		for _, f := range files {
			if data, _ := os.ReadFile(f); bytes.Contains(data, []byte("rejected.example.com")) {
				return nil, &ExitError{Tool: "nginx", Code: 1, Detail: "test failed"}
			}
		}
		return nil, nil
	case "systemd-creds":
		mutating = false
		id := ""
		for _, a := range c.Args {
			if v, ok := strings.CutPrefix(a, "--name="); ok {
				id = v
			}
		}
		if c.Args[0] == "encrypt" {
			return h.seal(id, c.Stdin), nil
		}
		return h.open(id, c.Stdin)
	case "sops":
		mutating = false
		if h.realSops != "" {
			c.Name = h.realSops
			return execRunner{}.Run(ctx, c)
		}
		if bytes.Contains(c.Stdin, []byte("recipient: wrong")) {
			return nil, &ExitError{Tool: "sops", Code: 128}
		}
		if bytes.Contains(c.Stdin, []byte("lastmodified: tampered")) {
			return nil, &ExitError{Tool: "sops", Code: 51}
		}
		out := map[string]string{}
		for _, m := range encRe.FindAllStringSubmatch(string(c.Stdin), -1) {
			v, _ := base64.StdEncoding.DecodeString(m[2])
			out[m[1]] = string(v)
		}
		return json.Marshal(out)
	case "systemctl":
	default:
		return nil, fmt.Errorf("unexpected command: %s", line)
	}

	name := strings.TrimSuffix(c.Args[len(c.Args)-1], ".service")
	switch c.Args[0] {
	case "show":
		mutating = false
		if c.Args[len(c.Args)-1] == "--value" {
			return []byte(h.version + "\n"), nil
		}
		u, load, file := h.unit(name), "not-found", ""
		if name == "nginx" || exists(h.paths.unit(name)) {
			load, file = "loaded", "disabled"
			if u.enabled {
				file = "enabled"
			}
		}
		return fmt.Appendf(nil, "LoadState=%s\nActiveState=%s\nSubState=%s\nUnitFileState=%s\nMainPID=%d\nNRestarts=0\nInvocationID=%s\n", load, u.active, u.sub, file, u.pid, u.invocation), nil
	case "daemon-reload", "reset-failed":
	case "enable":
		h.unit(name).enabled = true
	case "disable":
		h.unit(name).enabled = false
		if c.Args[1] == "--now" {
			h.unit(name).active, h.unit(name).sub = "inactive", "dead"
		}
	case "stop":
		h.unit(name).active, h.unit(name).sub = "inactive", "dead"
	case "restart":
		return nil, h.start(name)
	case "reload-or-restart":
		if h.unit(name).active != "active" {
			return nil, h.start(name)
		}
	default:
		return nil, fmt.Errorf("unexpected command: %s", line)
	}
	return nil, nil
}

// fixture is a complete synthetic host, infra repository and GitHub.
type fixture struct {
	*testing.T
	sys      *System
	host     *fakeHost
	out      *bytes.Buffer
	infra    string
	config   string
	mu       sync.Mutex
	releases map[string]*Release // "owner/repo" -> latest, "owner/repo:tag" -> exact
	assets   map[int][]byte
	fetched  []int
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	f := &fixture{T: t, out: &bytes.Buffer{}, infra: filepath.Join(root, "infra-origin"), releases: map[string]*Release{}, assets: map[int][]byte{}}
	paths := Paths{Root: filepath.Join(root, "host")}
	f.host = &fakeHost{t: t, paths: paths, units: map[string]*fakeUnit{}, users: map[string]*fakeUser{}, fail: map[string]string{}, nextPID: 100, hostKey: "k1", version: "257"}
	f.host.units["nginx"] = &fakeUnit{active: "active", sub: "running", pid: 1, invocation: "nginx-1"}

	srv := httptest.NewServer(http.HandlerFunc(f.github))
	t.Cleanup(srv.Close)
	f.sys = &System{Paths: paths, Run: f.host, HTTP: srv.Client(), API: srv.URL, Out: f.out, Owner: os.Getuid(),
		Getenv:       func(k string) string { return map[string]string{"HOME": filepath.Join(root, "nohome")}[k] },
		VerifyWindow: 2 * time.Millisecond, VerifyInterval: time.Millisecond, LockWait: 50 * time.Millisecond, allowLocalRepo: true}
	for _, d := range []string{paths.unitDir(), filepath.Dir(paths.nginx("x")), filepath.Dir(paths.hostKey()), filepath.Dir(paths.marker("x")), paths.at("etc/instllr")} {
		f.must(os.MkdirAll(d, 0755))
	}
	f.write(paths.hostKey(), "key", 0600)
	etc := paths.at("etc/instllr")
	f.write(etc+"/ssh", "private", 0600)
	f.write(etc+"/known_hosts", "host key", 0644)
	f.write(etc+"/age", "AGE-SECRET-KEY-1TEST", 0600)
	f.config = etc + "/config.yaml"
	f.write(f.config, fmt.Sprintf("host_id: vps-01\nrepo: %s\nbranch: main\nssh_key_file: %s/ssh\nknown_hosts_file: %s/known_hosts\nage_key_file: %s/age\n", f.infra, etc, etc, etc), 0600)

	f.must(os.MkdirAll(f.infra, 0755))
	f.git("init", "-q", "-b", "main")
	f.certs("api.example.com")
	return f
}

func (f *fixture) must(err error) {
	f.Helper()
	if err != nil {
		f.Fatal(err)
	}
}

func (f *fixture) write(path, data string, mode os.FileMode) {
	f.Helper()
	f.must(os.MkdirAll(filepath.Dir(path), 0755))
	f.must(os.WriteFile(path, []byte(data), mode))
	f.must(os.Chmod(path, mode))
}

func (f *fixture) certs(host string) {
	f.write(f.sys.Paths.certs(host)+"/fullchain.pem", "", 0644)
	f.write(f.sys.Paths.certs(host)+"/privkey.pem", "", 0600)
}

func (f *fixture) git(args ...string) string {
	f.Helper()
	cmd := exec.Command("git", append([]string{"-C", f.infra, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// commit replaces files in the infra repository; an empty string deletes one.
func (f *fixture) commit(files map[string]string) string {
	f.Helper()
	for name, data := range files {
		if data == "" {
			f.must(os.Remove(filepath.Join(f.infra, name)))
			continue
		}
		f.write(filepath.Join(f.infra, name), data, 0644)
	}
	f.git("add", "-A")
	f.git("commit", "-q", "--allow-empty", "-m", "change")
	return f.git("rev-parse", "HEAD")
}

// secrets builds a file the fake sops understands.
func secrets(recipient, modified string, values map[string]string) string {
	var b strings.Builder
	for _, k := range sortedKeys(values) {
		fmt.Fprintf(&b, "%s: ENC[AES256_GCM,data:%s,iv:AA==,tag:AA==,type:str]\n", k, base64.StdEncoding.EncodeToString([]byte(values[k])))
	}
	fmt.Fprintf(&b, "sops:\n    age:\n        - recipient: %s\n          enc: x\n    lastmodified: %s\n    mac: ENC[AES256_GCM,data:AA==,iv:AA==,tag:AA==,type:str]\n    version: 3.13.3\n", recipient, modified)
	return b.String()
}

// release publishes a tag and makes it the latest.
func (f *fixture) release(source, tag, manifest string, extra ...tarEntry) *Release {
	f.Helper()
	data := archive(f.T, append([]tarEntry{{name: "./instllr.json", body: manifest}}, extra...)...)
	f.mu.Lock()
	defer f.mu.Unlock()
	id := len(f.assets) + 1
	f.assets[id] = data
	r := &Release{Id: id, Tag: tag, Assets: []ReleaseAsset{{Id: id, Name: "app.tar.xz", Size: int64(len(data))}}}
	f.releases[source], f.releases[source+":"+tag] = r, r
	return r
}

func (f *fixture) github(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if r.URL.Path == "/rate_limit" {
		return
	}
	if len(p) < 5 || p[0] != "repos" {
		w.WriteHeader(404)
		return
	}
	key := p[1] + "/" + p[2]
	switch p[4] {
	case "assets":
		var id int
		fmt.Sscan(p[5], &id)
		f.fetched = append(f.fetched, id)
		w.Write(f.assets[id])
		return
	case "tags":
		key += ":" + p[5]
	}
	rel, ok := f.releases[key]
	if !ok {
		w.WriteHeader(404)
		return
	}
	json.NewEncoder(w).Encode(rel)
}

// The CLI library writes to a package-level help flag while parsing.
var cliMutex sync.Mutex

func (f *fixture) run(args ...string) error {
	cliMutex.Lock()
	defer cliMutex.Unlock()
	f.out.Reset()
	f.host.calls = nil
	return newAppWith(f.sys).Run(append([]string{"instllr"}, args...))
}

// sync and plan skip the CLI so that tests can run in parallel.
func (f *fixture) sync(adopt ...string) error { return f.direct(false, adopt) }
func (f *fixture) plan(adopt ...string) error { return f.direct(true, adopt) }

func (f *fixture) direct(dryRun bool, adopt []string) error {
	f.out.Reset()
	f.host.calls = nil
	return f.sys.sync(f.Context(), syncOptions{config: f.config, adopt: adopt, dryRun: dryRun})
}

func (f *fixture) mustSync(extra ...string) {
	f.Helper()
	if err := f.sync(extra...); err != nil {
		f.Fatalf("sync: %v\n%s", err, f.out)
	}
}

// failSync expects an error mentioning want.
func (f *fixture) failSync(want string, extra ...string) {
	f.Helper()
	err := f.sync(extra...)
	if err == nil || !strings.Contains(err.Error(), want) {
		f.Fatalf("sync error = %v, want %q\n%s", err, want, f.out)
	}
}

func (f *fixture) pid(unit string) int { return f.host.unit(unit).pid }

// snapshot captures every managed file outside private caches, with mtimes.
func (f *fixture) snapshot() map[string]string {
	f.Helper()
	out := map[string]string{}
	root := f.sys.Paths.at()
	f.must(filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(f.sys.Paths.state(), p)
		if first, _, _ := strings.Cut(rel, "/"); slices.Contains([]string{"git", "assets", "manifests", "empty", "lock"}, first) || info.IsDir() {
			return nil
		}
		data, err := os.ReadFile(p)
		out[p] = fmt.Sprintf("%s %s %x", info.Mode(), info.ModTime().Format(time.RFC3339Nano), data)
		return err
	}))
	return out
}

func (f *fixture) unchanged(before map[string]string) {
	f.Helper()
	after := f.snapshot()
	for p := range before {
		if before[p] != after[p] {
			f.Errorf("%s changed", p)
		}
	}
	for p := range after {
		if _, ok := before[p]; !ok {
			f.Errorf("%s appeared", p)
		}
	}
}

const (
	apiManifest = `{"env":{"require":["NODE_ENV"]},"secrets":{"require":["DATABASE_PASSWORD"]},"run":["{WD}/main","serve"],
 "workers":[{"name":"mail","run":["{WD}/mail"],"secrets":{"require":["MAIL_TOKEN"]}}]}`
	apiDeployment = `source: acme/api
version: latest
host: api.example.com
port: 8080
server_names: [api.example.com, public.example.com]
ws: true
env:
  NODE_ENV: production
  GREETING: 'say "hi" 100% = $HOME żółć'
`
	dbPassword = " pa\"ss=100%$x\\żółć\n"
	canary     = "CANARY-7f3a"
)

func apiSecrets() map[string]string {
	return map[string]string{"DATABASE_PASSWORD": dbPassword, "MAIL_TOKEN": canary, "UNUSED": "u1"}
}

// deployed returns a fixture with the example app running.
func deployed(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	f.release("acme/api", "v1.0.0", apiManifest)
	f.commit(map[string]string{
		"hosts/vps-01.yaml":         "apps: [api]\n",
		"apps/api/deployment.yaml":  apiDeployment,
		"apps/api/secrets.enc.yaml": secrets("host", "t1", apiSecrets()),
	})
	f.mustSync()
	return f
}
