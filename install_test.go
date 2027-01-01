package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const legacyManifest = `{"env":{"require":["NODE_ENV"]},"run":["{WD}/main"],"workers":[{"name":"mail","run":["{WD}/mail"]}]}`

func (f *fixture) install(extra ...string) error {
	args := append([]string{"--host", "api.example.com", "--port", "8080", "--app-env", "NODE_ENV=production"}, extra...)
	return f.run(append(args, "install", "acme/api")...)
}

func legacy(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	f.release("acme/api", "v1.0.0", legacyManifest)
	f.write(f.sys.Paths.at("env"), "# comment\nOLD_SECRET="+canary+"\n\nQUOTED=\"a b\"\n", 0600)
	f.must(f.install("--app-env-file", f.sys.Paths.at("env")))
	return f
}

func TestImperativeInstall(t *testing.T) {
	t.Parallel()
	f := legacy(t)
	dir := f.sys.Paths.home("api.example.com") + "/acme-api-v1.0.0"
	unit, _ := os.ReadFile(f.sys.Paths.unit("api.example.com"))
	for _, want := range []string{"WorkingDirectory=" + dir + "\n", "ExecStart=" + dir + "/main\n", "Environment=NODE_ENV=production\n", "Environment=\"QUOTED=a b\"\n"} {
		if !strings.Contains(string(unit), want) {
			t.Errorf("missing %q in:\n%s", want, unit)
		}
	}
	if f.host.unit("mail-api.example.com").active != "active" || !exists(f.sys.Paths.nginx("api.example.com")) {
		t.Error("worker or nginx configuration is missing")
	}
	if err := f.install(); err == nil || !strings.Contains(err.Error(), "already installed") {
		t.Errorf("second install: %v", err)
	}
	f.release("acme/api", "v1.1.0", legacyManifest)
	f.must(f.install())
	if exists(dir) {
		t.Error("old release was not removed")
	}
	f.release("acme/api", "v1.0.5", legacyManifest)
	if err := f.install(); err == nil || !strings.Contains(err.Error(), "downgrade") {
		t.Errorf("downgrade: %v", err)
	}
	f.must(f.run("--host", "api.example.com", "uninstall"))
	if exists(f.sys.Paths.unit("api.example.com")) || exists(f.sys.Paths.marker("api.example.com")) || exists(f.sys.Paths.nginx("api.example.com")) {
		t.Error("uninstall left configuration behind")
	}
}

func TestImperativeFailuresKeepTheOldVersion(t *testing.T) {
	cases := []struct{ name, manifest, want string }{
		{"install step", `{"install":["false"],"run":["/a"]}`, "install step"},
		{"missing env", `{"env":{"require":["NOPE"]},"run":["/a"]}`, "'NOPE' not found"},
		{"missing dependency", `{"require":[{"app":"no-such-tool"}],"run":["/a"]}`, "no-such-tool not found"},
		{"bad manifest", `{"run":`, "invalid instllr.json"},
		{"bad unit", `{"run":["/a","x\ny"]}`, "control character"},
		{"needs secrets", `{"run":["/a"],"workers":[{"name":"w","run":["/b"],"secrets":{"require":["TOKEN"]}}]}`, "sync --adopt"},
		{"service crashes", `{"run":["/crash"]}`, "previous version restored"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := legacy(t)
			before, pid := f.snapshot(), f.pid("api.example.com")
			f.release("acme/api", "v1.1.0", c.manifest)
			if err := f.install(); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error = %v, want %q", err, c.want)
			}
			after := f.snapshot()
			if len(after) != len(before) {
				t.Errorf("%d files before, %d after", len(before), len(after))
			}
			for p := range before {
				if strip(before[p]) != strip(after[p]) {
					t.Errorf("%s changed", p)
				}
			}
			if f.host.unit("api.example.com").active != "active" || c.name != "service crashes" && f.pid("api.example.com") != pid {
				t.Error("the running service was disturbed")
			}
		})
	}
}

// Reinstalling after a lost marker must not delete the code that is running.
func TestInstallDoesNotDeleteLiveCode(t *testing.T) {
	t.Parallel()
	f := legacy(t)
	live := f.sys.Paths.home("api.example.com") + "/acme-api-v1.0.0"
	f.must(os.Remove(f.sys.Paths.marker("api.example.com")))
	r := f.release("acme/api", "v1.0.0", `{"install":["false"],"run":["/a"]}`)
	if err := f.install(); err == nil || !exists(live+"/instllr.json") {
		t.Fatalf("live code is gone (err %v)", err)
	}
	f.mu.Lock()
	f.assets[r.Assets[0].Id] = archive(t, tarEntry{name: "instllr.json", body: legacyManifest})
	r.Assets[0].Size = 0
	f.mu.Unlock()
	f.must(f.install())
	if exists(live) {
		t.Error("superseded directory was kept")
	}
}

func (f *fixture) infraFor(version string) {
	f.commit(map[string]string{"hosts/vps-01.yaml": "apps: [api]\n",
		"apps/api/deployment.yaml":  strings.Replace(apiDeployment, "latest", version, 1),
		"apps/api/secrets.enc.yaml": secrets("host", "t1", apiSecrets())})
}

func TestAdoption(t *testing.T) {
	t.Parallel()
	f := legacy(t)
	f.release("acme/api", "v1.1.0", apiManifest)
	f.infraFor("v1.1.0")
	before := f.snapshot()
	f.failSync("sync --adopt api")
	f.must(f.plan("api"))
	f.unchanged(before)
	if !strings.Contains(f.out.String(), "adopt") {
		t.Errorf("plan:\n%s", f.out)
	}

	// An interrupted cutover restores the legacy unit from a sealed backup.
	f.sys.hook = func(step string) error {
		if step == "commit" {
			return errInterrupted
		}
		return nil
	}
	f.failSync("interrupted", "api")
	f.sys.hook = nil
	f.must(filepath.Walk(f.sys.Paths.state(), func(p string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() {
			data, _ := os.ReadFile(p)
			if strings.Contains(string(data), canary) {
				t.Errorf("%s holds a plaintext legacy secret", p)
			}
		}
		return err
	}))
	f.must(f.sys.recover(t.Context()))
	if after := f.snapshot(); strip(after[f.sys.Paths.unit("api.example.com")]) != strip(before[f.sys.Paths.unit("api.example.com")]) {
		t.Error("legacy unit was not restored")
	}

	f.mustSync("api")
	unit, _ := os.ReadFile(f.sys.Paths.unit("api.example.com"))
	if strings.Contains(string(unit), canary) || f.host.unit("api.example.com").creds["DATABASE_PASSWORD"] != dbPassword {
		t.Error("unit still carries legacy env or lacks credentials")
	}
	if !exists(f.sys.Paths.home("api.example.com") + "/acme-api-v1.0.0") {
		t.Error("legacy release directory must be left to the operator")
	}
	f.mustSync()
	if len(f.host.calls) > 0 {
		t.Errorf("not converged: %q", f.host.calls)
	}
	if err := f.install(); err == nil || !strings.Contains(err.Error(), "managed by instllr sync") {
		t.Errorf("imperative install on a managed service: %v", err)
	}
}

// The old tree was writable by the app, so its contents prove nothing. Adoption
// must run what the release asset contains, even at the same tag.
func TestSameTagAdoptionRestagesCode(t *testing.T) {
	t.Parallel()
	const mail = "mail-" + service
	f := newFixture(t)
	r := f.release("acme/api", "v1.0.0", legacyManifest, tarEntry{name: "main", body: "released"}, tarEntry{name: "mail", body: "released"})
	f.write(f.sys.Paths.at("env"), "OLD_SECRET="+canary+"\n", 0600)
	f.must(f.install("--app-env-file", f.sys.Paths.at("env")))
	old := f.sys.Paths.home(service) + "/acme-api-v1.0.0"
	f.write(old+"/main", "modified on the host", 0755)
	f.infraFor("v1.0.0")

	before := f.snapshot()
	f.must(f.plan("api"))
	f.unchanged(before)
	for _, want := range []string{"reinstalls v1.0.0 from its release asset", "restarts " + service + ", " + mail} {
		if !strings.Contains(f.out.String(), want) {
			t.Errorf("plan does not show %q:\n%s", want, f.out)
		}
	}

	f.sys.Run = &failOnce{Runner: f.host, prefix: "systemctl restart " + mail}
	f.failSync("previous version restored", "api")
	f.sys.Run = f.host
	after := f.snapshot()
	for p := range before {
		if strip(before[p]) != strip(after[p]) {
			t.Errorf("%s was not restored", p)
		}
	}
	if len(after) != len(before) {
		t.Errorf("%d files before, %d after the rollback", len(before), len(after))
	}
	for _, u := range []string{service, mail} {
		if s := f.host.unit(u); s.active != "active" || !s.enabled || !strings.Contains(strings.Join(s.env, " "), canary) {
			t.Errorf("legacy service %s was not restored: %s", u, s.active)
		}
	}

	f.mustSync("api")
	rec := readRecord(f, "api")
	if filepath.Dir(rec.ReleaseDir) != f.sys.Paths.releases(service) || len(rec.Units) != 2 {
		t.Errorf("record = %+v", rec)
	}
	if want := fmt.Sprintf("%x", sha256.Sum256(f.assets[r.Assets[0].Id])); rec.Asset.SHA256 != want {
		t.Errorf("recorded digest %s, want %s", rec.Asset.SHA256, want)
	}
	for unit, file := range map[string]string{service: "main", mail: "mail"} {
		data, _ := os.ReadFile(f.sys.Paths.unit(unit))
		if unitDirective(data, "WorkingDirectory") != rec.ReleaseDir || unitDirective(data, "ExecStart") != rec.ReleaseDir+"/"+file {
			t.Errorf("unit %s does not run the new directory:\n%s", unit, data)
		}
		if code, _ := os.ReadFile(rec.ReleaseDir + "/" + file); string(code) != "released" {
			t.Errorf("%s runs %q", unit, code)
		}
	}
	if code, _ := os.ReadFile(old + "/main"); string(code) != "modified on the host" {
		t.Error("the old tree was not preserved")
	}
	before = f.snapshot()
	main, worker := f.pid(service), f.pid(mail)
	f.mustSync()
	f.mustSync("api") // the flag means nothing once the app is managed
	f.unchanged(before)
	if f.pid(service) != main || f.pid(mail) != worker || len(f.host.calls) > 0 {
		t.Errorf("repeated sync ran %q", f.host.calls)
	}
}

// The previous version recorded app-owned directories as if they had been
// unpacked from the asset. They are replaced once.
func TestRecordedLegacyDirectoryIsRestaged(t *testing.T) {
	t.Parallel()
	f := deployed(t)
	rec := readRecord(f, "api")
	old := f.sys.Paths.home(service) + "/acme-api-v1.0.0"
	f.must(os.Rename(rec.ReleaseDir, old))
	for _, path := range []string{f.sys.recordPath("api"), f.sys.Paths.unit(service), f.sys.Paths.unit("mail-" + service)} {
		data, _ := os.ReadFile(path)
		info, _ := os.Stat(path)
		f.write(path, strings.ReplaceAll(string(data), rec.ReleaseDir, old), info.Mode())
	}
	f.forget()
	f.must(f.plan())
	if !strings.Contains(f.out.String(), "running code predates its adoption") {
		t.Errorf("plan:\n%s", f.out)
	}
	f.mustSync()
	if dir := readRecord(f, "api").ReleaseDir; filepath.Dir(dir) != f.sys.Paths.releases(service) || !exists(old) {
		t.Errorf("release directory %s", dir)
	}
	f.mustSync()
	if len(f.host.calls) > 0 {
		t.Errorf("not converged: %q", f.host.calls)
	}
}

// An app whose record was lost runs from a managed directory. It is restaged
// too, and the directory it ran from stays until the next upgrade.
func TestAdoptionAfterLostRecord(t *testing.T) {
	t.Parallel()
	f := deployed(t)
	old := readRecord(f, "api").ReleaseDir
	f.must(os.Remove(f.sys.recordPath("api")))
	f.mustSync("api")
	if dir := readRecord(f, "api").ReleaseDir; dir == old || !exists(old) {
		t.Errorf("runs %s, previous directory exists: %v", dir, exists(old))
	}
	f.release("acme/api", "v1.1.0", apiManifest)
	f.mustSync()
	if exists(old) {
		t.Error("old release was never pruned")
	}
}

func TestAdoptionRefusesUncertainInstallations(t *testing.T) {
	cases := []struct {
		name, want string
		change     func(f *fixture)
	}{
		{"no marker", "version marker", func(f *fixture) { f.must(os.Remove(f.sys.Paths.marker("api.example.com"))) }},
		{"another marker", "does not run acme/api release v0.9.0", func(f *fixture) { f.write(f.sys.Paths.marker("api.example.com"), "v0.9.0", 0644) }},
		{"another source", "does not run acme/web", func(f *fixture) {
			f.release("acme/web", "v1.1.0", apiManifest)
			f.commit(map[string]string{"apps/api/deployment.yaml": strings.Replace(apiDeployment, "acme/api", "acme/web", 1)})
		}},
		{"foreign nginx file", "was not generated by instllr", func(f *fixture) { f.write(f.sys.Paths.nginx("api.example.com"), "server {}", 0644) }},
		{"writable unit", "must not be writable", func(f *fixture) { f.must(os.Chmod(f.sys.Paths.unit("api.example.com"), 0666)) }},
		{"missing code", "missing or not owned", func(f *fixture) { f.must(os.RemoveAll(f.sys.Paths.home("api.example.com"))) }},
		{"not assigned", "not assigned to host", func(f *fixture) { f.commit(map[string]string{"hosts/vps-01.yaml": "apps: []\n"}) }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := legacy(t)
			f.release("acme/api", "v1.1.0", apiManifest)
			f.infraFor("v1.1.0")
			c.change(f)
			before := f.snapshot()
			f.failSync(c.want, "api")
			f.unchanged(before)
			if len(f.host.calls) > 0 {
				t.Errorf("calls %q", f.host.calls)
			}
		})
	}
}
