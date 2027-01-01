package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const simpleManifest = `{"run":["{WD}/main"]}`

// other installs a service that has nothing to do with the managed app.
func (f *fixture) other(name string, args ...string) error {
	return f.run(append(append([]string{"--name", name, "--port", "9000"}, args...), "install", "acme/other")...)
}

func TestInstallOverManagedResources(t *testing.T) {
	link := func(f *fixture, host, target string) {
		f.must(os.Symlink(target, f.sys.Paths.nginx(host)))
	}
	cases := []struct {
		name, want string
		prepare    func(f *fixture)
		service    string
		args       []string
	}{
		{name: "main unit", service: service, want: "main unit of app api"},
		{name: "worker", service: "mail-" + service, want: "worker of app api (service api.example.com)"},
		{name: "nginx file", service: "other", args: []string{"--host", service}, want: "nginx configuration of app api"},
		{name: "link to the nginx file", service: "other", args: []string{"--host", "alias.example.com"}, want: "nginx configuration of app api",
			prepare: func(f *fixture) { link(f, "alias.example.com", service+".conf") }},
		{name: "missing nginx file", service: "other", args: []string{"--host", service}, want: "nginx configuration of app api",
			prepare: func(f *fixture) { f.must(os.Remove(f.sys.Paths.nginx(service))) }},
		{name: "missing worker file", service: "mail-" + service, want: "worker of app api",
			prepare: func(f *fixture) { f.must(os.Remove(f.sys.Paths.unit("mail-" + service))) }},
		{name: "unassigned app", service: "mail-" + service, want: "worker of app api",
			prepare: func(f *fixture) { f.commit(map[string]string{"hosts/vps-01.yaml": "apps: []\n"}); f.mustSync() }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := deployed(t)
			f.release("acme/other", "v1.0.0", simpleManifest)
			if c.prepare != nil {
				c.prepare(f)
			}
			f.refused(c.want, func() error { return f.other(c.service, c.args...) })
		})
	}
}

// Worker names and service names may contain dashes, so a new release can
// generate a unit name that another app already uses.
func TestGeneratedWorkerCollides(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.release("acme/job", "v1.0.0", `{"run":["/a"],"workers":[{"name":"send-mail","run":["/b"]}]}`)
	f.commit(map[string]string{"hosts/vps-01.yaml": "apps: [job]\n", "apps/job/deployment.yaml": "source: acme/job\nversion: latest\nname: big-job\n"})
	f.mustSync()
	f.release("acme/other", "v1.0.0", `{"run":["/a"],"workers":[{"name":"x","run":["/b"]},{"name":"big","run":["/b"]}]}`)
	f.refused("unit big-job is the main unit of app job", func() error { return f.other("job") })
	f.release("acme/other", "v1.0.0", `{"run":["/a"],"workers":[{"name":"send","run":["/b"]}]}`)
	f.refused("unit send-mail-big-job is the worker of app job", func() error { return f.other("mail-big-job") })
}

func TestUninstallSelectsWholeAppsOnly(t *testing.T) {
	t.Parallel()
	f := deployed(t)
	hint := "instllr --name api.example.com uninstall"
	f.refused(hint, func() error { return f.run("--name", "mail-"+service, "uninstall") })
	f.refused(hint, func() error { return f.run("--name", "other", "--host", service, "uninstall") })
	f.refused("use only --name", func() error { return f.run("--name", service, "--host", "other.example.com", "uninstall") })
	f.must(os.Remove(f.sys.Paths.unit("mail-" + service)))
	f.refused(hint, func() error { return f.run("--name", "mail-"+service, "uninstall") })

	f.must(f.run("--host", service, "uninstall"))
	if exists(f.sys.recordPath("api")) || f.host.unit("mail-"+service).active != "inactive" {
		t.Error("the app was not removed")
	}
}

func TestUnrelatedLegacyServicesStillWork(t *testing.T) {
	t.Parallel()
	f := deployed(t)
	before, pid := readRecord(f, "api"), f.pid("mail-"+service)
	f.release("acme/other", "v1.0.0", `{"run":["{WD}/main"],"workers":[{"name":"mail","run":["{WD}/mail"]}]}`)
	available := f.sys.Paths.at("etc/nginx/sites-available/other.example.com.conf")
	f.write(available, "old", 0644)
	link := f.sys.Paths.nginx("other.example.com")
	f.must(os.Symlink("../sites-available/other.example.com.conf", link))
	f.must(f.other("other", "--host", "other.example.com"))
	if data, _ := os.ReadFile(available); !strings.Contains(string(data), "other.example.com") {
		t.Error("the link's target was not written")
	}
	f.release("acme/other", "v1.1.0", simpleManifest)
	f.must(f.other("other", "--host", "other.example.com"))
	f.must(f.run("--name", "other", "--host", "other.example.com", "uninstall"))
	if exists(link) || !exists(available) || exists(f.sys.Paths.unit("other")) {
		t.Error("uninstall removed the wrong files")
	}
	if after := readRecord(f, "api"); after.ReleaseDir != before.ReleaseDir || f.pid("mail-"+service) != pid {
		t.Error("the managed app was disturbed")
	}
}

// An unassigned app keeps what its record names, even if the file is gone.
func TestSyncRespectsUnassignedApps(t *testing.T) {
	t.Parallel()
	f := deployed(t)
	f.release("acme/other", "v1.0.0", simpleManifest)
	deployment := func(text string) {
		f.commit(map[string]string{"hosts/vps-01.yaml": "apps: [other]\n", "apps/other/deployment.yaml": "source: acme/other\nversion: latest\n" + text})
	}
	refused := func(want string) {
		f.Helper()
		f.refused(want, func() error { return f.plan() })
		f.refused(want, func() error { return f.sync() })
	}
	f.must(os.Remove(f.sys.Paths.unit("mail-" + service)))
	f.must(os.Remove(f.sys.Paths.nginx(service)))
	deployment("name: mail-api.example.com\n")
	refused("unit mail-api.example.com is the worker of app api")
	deployment("name: other\nhost: api.example.com\nport: 9000\n")
	refused("nginx configuration of app api")
	deployment("name: api.example.com\n")
	refused("unit api.example.com is the main unit of app api")
}

func TestContradictoryRecordsAreRefused(t *testing.T) {
	t.Parallel()
	f := deployed(t)
	r := *readRecord(f, "api")
	r.App, r.Service, r.Host = "copy", "copy", ""
	data, err := json.Marshal(r)
	f.must(err)
	f.write(f.sys.recordPath("copy"), string(data), 0600)
	f.release("acme/other", "v1.0.0", simpleManifest)
	const want = "state records contradict each other"
	f.refused(want, func() error { return f.plan() })
	f.refused(want, func() error { return f.sync() })
	f.refused(want, func() error { return f.other("other") })
	f.refused(want, func() error { return f.run("--name", service, "uninstall") })
	if err := f.run("doctor", "--config", f.config); err == nil || !strings.Contains(f.out.String(), want) {
		t.Errorf("doctor: %v\n%s", err, f.out)
	}
}

func TestNginxTarget(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	dir := filepath.Dir(f.sys.Paths.nginx("x"))
	f.must(os.Symlink("../sites-available/gone.conf", f.sys.Paths.nginx("a")))
	f.must(os.Symlink(f.sys.Paths.nginx("a"), f.sys.Paths.nginx("b")))
	f.must(os.Symlink("loop.conf", f.sys.Paths.nginx("loop")))
	for host, want := range map[string]string{"plain": dir + "/plain.conf", "b": filepath.Dir(dir) + "/sites-available/gone.conf"} {
		if got, err := f.sys.nginxTarget(host); err != nil || got != want {
			t.Errorf("%s: %q, %v", host, got, err)
		}
	}
	if _, err := f.sys.nginxTarget("loop"); err == nil {
		t.Error("a loop was accepted")
	}
}
