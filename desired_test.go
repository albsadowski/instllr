package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func memTree(files map[string]string) *repoTree {
	t := &repoTree{files: map[string]string{}}
	for p := range files {
		t.files[p] = p
	}
	t.read = func(oid string) ([]byte, error) {
		if v, ok := files[oid]; ok {
			return []byte(v), nil
		}
		return nil, fs.ErrNotExist
	}
	return t
}

func TestLoadHost(t *testing.T) {
	t.Parallel()
	const min = "source: o/r\nversion: latest\n"
	app := func(s string) map[string]string {
		return map[string]string{"hosts/h.yaml": "apps: [a]\n", "apps/a/deployment.yaml": s}
	}
	two := func(a, b string) map[string]string {
		return map[string]string{"hosts/h.yaml": "apps: [a, b]\n", "apps/a/deployment.yaml": min + a, "apps/b/deployment.yaml": min + b}
	}
	cases := []struct {
		name, want string
		files      map[string]string
	}{
		{"example", "", app(apiDeployment)},
		{"hostless", "", app(min + "name: job\n")},
		{"numeric env keeps its spelling", "", app(min + "name: job\nenv: {PORT: 0080, V: 1.10}\n")},
		{"no apps key", "apps is missing", map[string]string{"hosts/h.yaml": "apps:\n"}},
		{"unknown host field", "not found", map[string]string{"hosts/h.yaml": "apps: []\nx: 1\n"}},
		{"assigned twice", "assigned twice", map[string]string{"hosts/h.yaml": "apps: [a, a]\n"}},
		{"path in app ID", "invalid app ID", map[string]string{"hosts/h.yaml": "apps: [../a]\n"}},
		{"missing app", "deployment.yaml", map[string]string{"hosts/h.yaml": "apps: [a]\n"}},
		{"duplicate key", "already defined", app(min + "name: a\nname: b\n")},
		{"two documents", "exactly one", app(min + "name: a\n---\nname: b\n")},
		{"aliases", "aliases", app("source: &x o/r\nversion: latest\nname: a\nasset_name: *x\n")},
		{"no version", "version is required", app("source: o/r\nname: a\n")},
		{"bad source", "invalid source", app("source: o/r/x\nversion: latest\nname: a\n")},
		{"dot source", "invalid source", app("source: ../r\nversion: latest\nname: a\n")},
		{"no name", "either host or name", app(min)},
		{"bad name", "invalid service name", app(min + "name: a/b\n")},
		{"host without port", "port is required", app(min + "host: a.example\n")},
		{"port range", "invalid port", app(min + "host: a.example\nport: 70000\n")},
		{"server names without host", "require host", app(min + "name: a\nserver_names: [x]\n")},
		{"server name injection", "invalid server name", app(min + "host: a.example\nport: 1\nserver_names: ['x; return 200']\n")},
		{"upstream injection", "invalid upstream", app(min + "host: a.example\nport: 1\nupstream_host: 'x/;'\n")},
		{"env control character", "control character", app(min + "name: a\nenv: {A: \"x\\ny\"}\n")},
		{"env null", "must be a string", app(min + "name: a\nenv: {A: }\n")},
		{"env name", "invalid env name", app(min + "name: a\nenv: {'A B': x}\n")},
		{"env duplicate", "", app(min + "name: a\nenv: {A: x, B: y}\n")},
		{"same service", "both use service name", two("name: x\n", "name: x\n")},
		{"same port", "both use upstream", two("host: a.example\nport: 1\n", "host: b.example\nport: 1\nupstream_host: localhost\n")},
		{"same server name", "both use server name", two("host: a.example\nport: 1\n", "host: b.example\nport: 2\nserver_names: [A.example]\n")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := loadHost(memTree(c.files), "h")
			if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Fatalf("error = %v, want %q", err, c.want)
			}
		})
	}
	apps, err := loadHost(memTree(app(min+"name: job\nenv: {V: 1.10}\n")), "h")
	if err != nil || apps[0].Env[0] != "V=1.10" {
		t.Errorf("%v %v", apps, err)
	}
}

func TestRepositoryLinksAreRejected(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.must(os.MkdirAll(f.infra+"/apps", 0755))
	f.must(os.Symlink("/etc", f.infra+"/apps/api"))
	f.commit(map[string]string{"hosts/vps-01.yaml": "apps: [api]\n"})
	f.failSync("symlink or submodule")
}

func TestBootstrap(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	good, err := os.ReadFile(f.config)
	f.must(err)
	cases := []struct{ name, old, new, want string }{
		{"unknown key", "branch: main", "branch: main\nbranches: x", "not found"},
		{"branch option", "branch: main", "branch: --upload-pack=x", "invalid branch"},
		{"host path", "host_id: vps-01", "host_id: ../x", "invalid host_id"},
		{"key path", "/ssh\n", "/ssh -o ProxyCommand=x\n", "special characters"},
		{"helper URL", "repo: ", "repo: ext::sh -c ", "SSH address"},
		{"https URL", "repo: ", "repo: https://x", "SSH address"},
		{"option URL", "repo: ", "repo: -oProxyCommand=x@", "SSH address"},
	}
	for _, c := range cases {
		f.write(f.config, strings.Replace(string(good), c.old, c.new, 1), 0600)
		if _, err := f.sys.loadBootstrap(f.config); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error = %v, want %q", c.name, err, c.want)
		}
	}
	for _, url := range []string{"git@github.com:albsadowski/infra.git", "ssh://git@host:2222/srv/infra.git"} {
		f.write(f.config, strings.Replace(string(good), f.infra, url, 1), 0600)
		if _, err := f.sys.loadBootstrap(f.config); err != nil {
			t.Error(err)
		}
	}
	f.write(f.config, string(good), 0666)
	if _, err := f.sys.loadBootstrap(f.config); err == nil {
		t.Error("world-writable config accepted")
	}
	f.write(f.config, string(good), 0600)
	f.must(os.Chmod(f.sys.Paths.at("etc/instllr/age"), 0644))
	f.failSync("must not be accessible")
}

func TestDoctorIsReadOnly(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.commit(map[string]string{"hosts/vps-01.yaml": "apps: []\n"})
	before := f.snapshot()
	err := f.run("doctor", "--config", f.config)
	f.unchanged(before)
	out := f.out.String()
	for _, want := range []string{"ok    infra repository access", "ok    GitHub API access", "ok    host-key encryption round trip", "ok    bootstrap config"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in (err %v):\n%s", want, err, out)
		}
	}
	if len(f.host.calls) > 0 {
		t.Errorf("doctor ran %q", f.host.calls)
	}
	f.host.version = "249"
	if err := f.run("doctor", "--config", f.config); err == nil || !strings.Contains(f.out.String(), "FAIL  systemd manager") {
		t.Errorf("old systemd: %v\n%s", err, f.out)
	}
}

func TestSopsFileStructure(t *testing.T) {
	t.Parallel()
	good := secrets("age1x", "t", map[string]string{"A": "x"})
	if err := checkSopsFile([]byte(good)); err != nil {
		t.Fatal(err)
	}
	cases := []struct{ name, data string }{
		{"plaintext", "A: " + canary + "\n"},
		{"mixed cleartext", "B: " + canary + "\n" + good},
		{"cleartext number", "B: 5\n" + good},
		{"nested", "B: {C: " + canary + "}\n" + good},
		{"empty value", "B: \"\"\n" + good},
		{"encrypted number", "B: ENC[AES256_GCM,data:AA==,iv:AA==,tag:AA==,type:int]\n" + good},
		{"duplicate", "A: x\n" + good},
		{"key name", "a-b: x\n" + good},
		{"KMS", good + "    kms:\n        - arn: x\n"},
		{"PGP", good + "    pgp:\n        - fp: x\n"},
		{"key groups", good + "    key_groups:\n        - age: []\n"},
		{"no recipients", strings.Replace(good, "- recipient: age1x\n          enc: x", "[]", 1)},
		{"no MAC", strings.Replace(good, "mac: ENC", "mac: x", 1)},
		{"malformed", "A: [" + canary},
		{"second document", good + "---\nA: " + canary + "\n"},
		{"list", "- " + canary + "\n"},
	}
	for _, c := range cases {
		err := checkSopsFile([]byte(c.data))
		if err == nil {
			t.Errorf("%s: accepted", c.name)
		} else if strings.Contains(err.Error(), canary) {
			t.Errorf("%s: error echoes a value: %v", c.name, err)
		}
	}
}

func TestParseSecretValues(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{``, `[]`, `{"a":1}`, `{"a":{"b":"c"}}`, `{"a":"x","a":"y"}`, `{"a":"` + canary} {
		if _, err := parseSecretValues([]byte(bad)); err == nil || strings.Contains(err.Error(), canary) {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func TestManifestCacheIsValidated(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.release("acme/job", "v1", `{"run":["{WD}/job"]}`)
	f.commit(map[string]string{"hosts/vps-01.yaml": "apps: [job]\n", "apps/job/deployment.yaml": "source: acme/job\nversion: latest\nname: job\n"})
	f.must(f.plan())
	files, _ := filepath.Glob(f.sys.Paths.state("manifests") + "/*")
	if len(files) != 1 {
		t.Fatalf("cached manifests: %q", files)
	}
	f.write(files[0], `{"source":"acme/other","manifest":{"run":["/evil"]}}`, 0600)
	f.must(f.sync())
	if n := len(f.fetched); n != 2 {
		t.Errorf("asset fetched %d times, want a fresh download for a bad cache entry", n)
	}
	if got := readRecord(f, "job").Manifest.Run[0]; got != "{WD}/job" {
		t.Errorf("run = %s", got)
	}
}

func TestReleaseCommandsGetMinimalEnvironment(t *testing.T) {
	t.Setenv("GH_TOKEN", canary)
	t.Setenv("SSH_AUTH_SOCK", canary)
	f := newFixture(t)
	node := f.sys.Paths.at("opt/node/bin")
	f.write(node+"/node", "#!/bin/sh\necho v20.1.0\n", 0755)
	f.write(node+"/npm", "#!/bin/sh\nenv > env.txt\nid -u >> env.txt\nnode --version >> env.txt\n", 0755)
	good, err := os.ReadFile(f.config)
	f.must(err)
	f.write(f.config, string(good)+"node_path: "+node+"\n", 0600)
	f.release("acme/job", "v1", `{"require":[{"app":"node","version":["node","--version"],"minVersion":"18.0.0"}],"install":["npm","ci"],"run":["node","main.js"]}`)
	f.commit(map[string]string{"hosts/vps-01.yaml": "apps: [job]\n", "apps/job/deployment.yaml": "source: acme/job\nversion: latest\nname: job\n"})
	f.mustSync()
	env, err := os.ReadFile(readRecord(f, "job").ReleaseDir + "/env.txt")
	f.must(err)
	if strings.Contains(string(env), canary) || !strings.Contains(string(env), "v20.1.0") || !strings.Contains(string(env), fmt.Sprintf("HOME=%s\n", f.sys.Paths.home("job"))) {
		t.Errorf("install step environment:\n%s", env)
	}
	unit, _ := os.ReadFile(f.sys.Paths.unit("job"))
	if !strings.Contains(string(unit), "ExecStart="+node+"/node main.js\n") {
		t.Errorf("unit:\n%s", unit)
	}
}
