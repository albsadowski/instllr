package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestFirstDeployment(t *testing.T) {
	t.Parallel()
	f := deployed(t)
	api, mail := f.host.unit("api.example.com"), f.host.unit("mail-api.example.com")
	if got := api.creds; len(got) != 1 || got["DATABASE_PASSWORD"] != dbPassword {
		t.Errorf("main credentials = %q", got)
	}
	if got := mail.creds; len(got) != 1 || got["MAIL_TOKEN"] != canary {
		t.Errorf("worker credentials = %q", got)
	}
	if !api.enabled || !mail.enabled {
		t.Error("units are not enabled")
	}
	if !slices.Contains(api.env, `"GREETING=say \"hi\" 100%% = $HOME żółć"`) {
		t.Errorf("env = %q", api.env)
	}
	if tag, _ := os.ReadFile(f.sys.Paths.marker("api.example.com")); string(tag) != "v1.0.0" {
		t.Errorf("legacy marker = %q", tag)
	}
	for _, p := range []string{f.sys.Paths.credential("api.example.com", "DATABASE_PASSWORD"), f.sys.recordPath("api")} {
		if info, err := os.Stat(p); err != nil || info.Mode().Perm() != 0600 {
			t.Errorf("%s: %v %v", p, info, err)
		}
	}
	if info, _ := os.Stat(f.sys.Paths.state("credentials")); info.Mode().Perm() != 0700 {
		t.Error("credentials directory is not private")
	}
	if !strings.Contains(f.out.String(), "deploy") || !strings.Contains(f.out.String(), f.git("rev-parse", "HEAD")) {
		t.Errorf("output:\n%s", f.out)
	}
}

func TestPlanAndSyncAreIdempotent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.release("acme/api", "v1.0.0", apiManifest)
	f.commit(map[string]string{
		"hosts/vps-01.yaml": "apps: [api]\n", "apps/api/deployment.yaml": apiDeployment,
		"apps/api/secrets.enc.yaml": secrets("host", "t1", apiSecrets()),
	})
	before := f.snapshot()
	for range 2 {
		f.must(f.plan())
		f.unchanged(before)
		if len(f.host.calls) > 0 {
			t.Fatalf("plan ran %q", f.host.calls)
		}
	}
	f.mustSync()
	before = f.snapshot()
	pid := f.pid("api.example.com")
	for range 2 {
		f.mustSync()
		f.must(f.plan())
	}
	f.unchanged(before)
	if len(f.host.calls) > 0 || f.pid("api.example.com") != pid || !strings.Contains(f.out.String(), "up to date") {
		t.Errorf("calls %q, output:\n%s", f.host.calls, f.out)
	}
	if len(f.fetched) != 1 {
		t.Errorf("asset downloaded %d times", len(f.fetched))
	}
}

func TestSecretRotation(t *testing.T) {
	t.Parallel()
	f := deployed(t)
	main, mail := f.pid("api.example.com"), f.pid("mail-api.example.com")
	values := apiSecrets()
	values["MAIL_TOKEN"] = "rotated"
	f.commit(map[string]string{"apps/api/secrets.enc.yaml": secrets("host", "t2", values)})
	f.mustSync()
	if f.pid("api.example.com") != main || f.pid("mail-api.example.com") == mail {
		t.Error("the wrong processes restarted")
	}
	if f.host.unit("mail-api.example.com").creds["MAIL_TOKEN"] != "rotated" {
		t.Error("new value was not delivered")
	}
	if slices.Contains(f.host.calls, "systemctl daemon-reload") || slices.Contains(f.host.calls, "systemctl reload-or-restart nginx.service") {
		t.Errorf("unnecessary work: %q", f.host.calls)
	}

	// New recipients, new ciphertext and unused values are not changes.
	values["UNUSED"] = "u2"
	before := f.snapshot()
	f.commit(map[string]string{"apps/api/secrets.enc.yaml": secrets("host, another", "t3", values), "README.md": "x"})
	f.mustSync()
	f.unchanged(before)
	if len(f.host.calls) > 0 {
		t.Errorf("calls %q", f.host.calls)
	}
}

func TestMinimalActions(t *testing.T) {
	const main, mail = "api.example.com", "mail-api.example.com"
	cases := []struct {
		name    string
		change  func(f *fixture)
		restart []string
		nginx   bool
		action  string
	}{
		{"public env", func(f *fixture) {
			f.commit(map[string]string{"apps/api/deployment.yaml": strings.Replace(apiDeployment, "production", "staging", 1)})
		}, []string{main, mail}, false, "update"},
		{"nginx only", func(f *fixture) {
			f.commit(map[string]string{"apps/api/deployment.yaml": strings.Replace(apiDeployment, "ws: true", "ws: false", 1)})
		}, nil, true, "reload-nginx"},
		{"inactive service", func(f *fixture) {
			f.host.unit(mail).active = "inactive"
		}, []string{mail}, false, "start"},
		{"missing blob", func(f *fixture) {
			f.must(os.Remove(f.sys.Paths.credential(main, "DATABASE_PASSWORD")))
		}, []string{main}, false, "update"},
		{"edited unit", func(f *fixture) {
			f.write(f.sys.Paths.unit(mail), "[Service]\n", 0644)
		}, []string{mail}, false, "update"},
		{"new release", func(f *fixture) {
			f.release("acme/api", "v1.1.0", apiManifest)
		}, []string{main, mail}, false, "upgrade"},
		{"several changes at once", func(f *fixture) {
			f.release("acme/api", "v1.1.0", apiManifest)
			v := apiSecrets()
			v["DATABASE_PASSWORD"], v["MAIL_TOKEN"] = "x", "y"
			f.commit(map[string]string{"apps/api/deployment.yaml": strings.Replace(apiDeployment, "8080", "8081", 1),
				"apps/api/secrets.enc.yaml": secrets("host", "t2", v)})
		}, []string{main, mail}, true, "upgrade"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := deployed(t)
			c.change(f)
			f.must(f.plan())
			if !strings.Contains(f.out.String(), c.action) {
				t.Errorf("plan does not show %q:\n%s", c.action, f.out)
			}
			f.mustSync()
			var restarted []string
			nginx := false
			for _, call := range f.host.calls {
				if u, ok := strings.CutPrefix(call, "systemctl restart "); ok {
					restarted = append(restarted, strings.TrimSuffix(u, ".service"))
				}
				nginx = nginx || strings.Contains(call, "nginx")
			}
			if !slices.Equal(restarted, c.restart) || nginx != c.nginx {
				t.Errorf("restarted %q (want %q), nginx %v (want %v)", restarted, c.restart, nginx, c.nginx)
			}
			f.mustSync()
			if len(f.host.calls) > 0 {
				t.Errorf("did not converge: %q", f.host.calls)
			}
		})
	}
}

func TestLatestAdvancesAndPinStays(t *testing.T) {
	t.Parallel()
	f := deployed(t)
	f.release("acme/job", "v1.0.0", `{"run":["{WD}/job"]}`)
	f.commit(map[string]string{"hosts/vps-01.yaml": "apps: [job, api]\n",
		"apps/job/deployment.yaml": "source: acme/job\nversion: v1.0.0\nname: nightly-job\n"})
	f.mustSync()
	job := f.pid("nightly-job")
	old := readRecord(f, "api").ReleaseDir
	f.release("acme/job", "v2.0.0", `{"run":["{WD}/job"]}`)
	f.release("acme/api", "v1.10.0", apiManifest)
	f.mustSync()
	rec := readRecord(f, "api")
	if f.pid("nightly-job") != job || rec.Tag != "v1.10.0" || readRecord(f, "job").Tag != "v1.0.0" {
		t.Errorf("unexpected versions after sync:\n%s", f.out)
	}
	if exists(old) || !exists(rec.ReleaseDir) {
		t.Error("old release was not pruned")
	}

	f.release("acme/api", "v1.9.0", apiManifest)
	before := f.snapshot()
	f.failSync("refusing to downgrade")
	f.unchanged(before)
}

func readRecord(f *fixture, app string) *Record {
	f.Helper()
	records, err := f.sys.loadRecords()
	f.must(err)
	if records[app] == nil {
		f.Fatalf("no record for %s", app)
	}
	return records[app]
}

func TestReplacedAssetIsRefused(t *testing.T) {
	t.Parallel()
	f := deployed(t)
	f.release("acme/api", "v1.0.0", apiManifest)
	f.failSync("was replaced on GitHub")
}

// Preflight failures must leave files, processes and success state alone.
func TestPreflightFailuresChangeNothing(t *testing.T) {
	without := func(k string) map[string]string { v := apiSecrets(); delete(v, k); return v }
	dep := func(old, new string) map[string]string {
		return map[string]string{"apps/api/deployment.yaml": strings.Replace(apiDeployment, old, new, 1)}
	}
	cases := []struct {
		name, want string
		change     func(f *fixture)
	}{
		{"missing secret", "missing required secrets: MAIL_TOKEN", func(f *fixture) {
			f.commit(map[string]string{"apps/api/secrets.enc.yaml": secrets("host", "t2", without("MAIL_TOKEN"))})
		}},
		{"missing secrets file", "secrets.enc.yaml is missing", func(f *fixture) {
			f.commit(map[string]string{"apps/api/secrets.enc.yaml": ""})
		}},
		{"wrong identity", "age identity cannot decrypt", func(f *fixture) {
			f.commit(map[string]string{"apps/api/secrets.enc.yaml": secrets("wrong", "t2", apiSecrets())})
		}},
		{"bad MAC", "integrity verification failed", func(f *fixture) {
			f.commit(map[string]string{"apps/api/secrets.enc.yaml": secrets("host", "tampered", apiSecrets())})
		}},
		{"plaintext secrets", "has no SOPS metadata", func(f *fixture) {
			f.commit(map[string]string{"apps/api/secrets.enc.yaml": "{}\n"})
		}},
		{"changed host key", "is unreadable", func(f *fixture) { f.host.hostKey = "k2" }},
		{"missing host key", "systemd-creds setup", func(f *fixture) { f.must(os.Remove(f.sys.Paths.hostKey())) }},
		{"old systemd", "too old", func(f *fixture) { f.host.version = "249.11" }},
		{"unknown field", "field prot not found", func(f *fixture) { f.commit(dep("port:", "prot:")) }},
		{"origin gone", "fetching", func(f *fixture) { f.must(os.Rename(f.infra, f.infra+".away")) }},
		{"release gone", "404", func(f *fixture) { f.commit(dep("latest", "v9")) }},
		{"missing certificate", "certificate for", func(f *fixture) { f.must(os.RemoveAll(f.sys.Paths.certs("api.example.com"))) }},
		{"missing public env", "'NODE_ENV' not found", func(f *fixture) { f.commit(dep("NODE_ENV", "NODE_ENB")) }},
		{"secret as public env", "must not be set as public env", func(f *fixture) { f.commit(dep("NODE_ENV: production", "NODE_ENV: p\n  MAIL_TOKEN: x")) }},
		{"ambiguous asset", "found 2", func(f *fixture) {
			r := f.release("acme/api", "v1.1.0", apiManifest)
			r.Assets = append(r.Assets, ReleaseAsset{Id: 99, Name: "other"})
		}},
		{"install step fails", "install step", func(f *fixture) {
			f.release("acme/api", "v1.1.0", strings.Replace(apiManifest, `"run"`, `"install":["false"],"run"`, 1))
		}},
		{"dependency too old", "min version required", func(f *fixture) {
			f.release("acme/api", "v1.1.0", strings.Replace(apiManifest, `"run"`, `"require":[{"app":"echo","version":["echo","1.0"],"minVersion":"2.0"}],"run"`, 1))
		}},
		{"unsafe archive", "unsafe path", func(f *fixture) {
			f.release("acme/api", "v1.1.0", apiManifest, tarEntry{name: "../evil", body: "x"})
		}},
		{"encryption fails", "systemd-creds failed", func(f *fixture) {
			v := apiSecrets()
			v["MAIL_TOKEN"] = canary + "2"
			f.commit(map[string]string{"apps/api/secrets.enc.yaml": secrets("host", "t2", v)})
			f.host.fail["systemd-creds encrypt"] = canary
		}},
		{"damaged record", "is damaged", func(f *fixture) { f.write(f.sys.recordPath("api"), "{", 0600) }},
		{"broken second app", "no-such", func(f *fixture) {
			f.release("acme/api", "v1.1.0", apiManifest)
			f.commit(map[string]string{"hosts/vps-01.yaml": "apps: [api, no-such]\n"})
		}},
		{"foreign unit", "does not belong to this app", func(f *fixture) {
			f.release("acme/api", "v1.1.0", strings.Replace(apiManifest, `"mail"`, `"post"`, 1))
			f.write(f.sys.Paths.unit("post-api.example.com"), "[Service]\n", 0644)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := deployed(t)
			c.change(f)
			before := f.snapshot()
			main, mail := f.pid("api.example.com"), f.pid("mail-api.example.com")
			f.failSync(c.want)
			f.unchanged(before)
			if f.pid("api.example.com") != main || f.pid("mail-api.example.com") != mail || len(f.host.calls) > 0 {
				t.Errorf("services were touched: %q", f.host.calls)
			}
		})
	}
}

// Every failure during activation must restore the previous generation, exit
// with an error and converge once the cause is gone.
func TestActivationFailuresRollBack(t *testing.T) {
	const main, mail = "api.example.com", "mail-api.example.com"
	cases := []struct {
		name    string
		command string // failing command prefix
		step    string // failing internal step
		crash   bool   // the unit does not stay up
	}{
		{name: "credential file", step: "file:" + "credentials"},
		{name: "unit file", step: "file:" + mail + ".service"},
		{name: "nginx validation", command: "nginx -t"},
		{name: "daemon-reload", command: "systemctl daemon-reload"},
		{name: "enable", command: "systemctl enable " + mail},
		{name: "worker restart", command: "systemctl restart " + mail},
		{name: "worker crashes", crash: true},
		{name: "nginx reload", command: "systemctl reload-or-restart"},
		{name: "state record", step: "file:apps/api.json"},
		{name: "version marker", step: "file:var/local"},
		{name: "commit", step: "commit"},
	}
	for _, interrupted := range []bool{false, true} {
		for _, c := range cases {
			if interrupted && c.step == "" {
				continue
			}
			t.Run(fmt.Sprintf("%s/interrupted-%v", c.name, interrupted), func(t *testing.T) {
				t.Parallel()
				f := deployed(t)
				before := f.snapshot()
				creds := f.host.unit(mail).creds["MAIL_TOKEN"]

				manifest := apiManifest
				if c.crash {
					manifest = strings.Replace(manifest, "{WD}/mail", "{WD}/crash", 1)
				}
				f.release("acme/api", "v1.1.0", manifest)
				v := apiSecrets()
				v["MAIL_TOKEN"] = "rotated"
				f.commit(map[string]string{"apps/api/deployment.yaml": strings.Replace(apiDeployment, "8080", "8081", 1),
					"apps/api/secrets.enc.yaml": secrets("host", "t2", v)})
				cause := errors.New("injected failure")
				if interrupted {
					cause = errInterrupted
				}
				f.sys.hook = func(step string) error {
					want := c.step
					if want != "" && strings.HasPrefix(step, strings.SplitAfter(want, ":")[0]) && strings.Contains(step, strings.TrimPrefix(want, "file:")) {
						return cause
					}
					return nil
				}
				if c.command != "" {
					// Fail once: the same command must work during rollback.
					f.sys.Run = &failOnce{Runner: f.host, prefix: c.command}
				}
				if err := f.sync(); err == nil {
					t.Fatal("sync reported success")
				} else if !interrupted && !strings.Contains(err.Error(), "previous version restored") {
					t.Fatalf("error = %v", err)
				}
				f.sys.hook, f.sys.Run = nil, f.host
				if interrupted {
					f.must(f.plan())
					if !strings.Contains(f.out.String(), "interrupted activation of api is pending") {
						t.Errorf("plan output:\n%s", f.out)
					}
					f.must(f.sys.recover(t.Context()))
				}
				after := f.snapshot()
				for p, want := range before {
					// Restored files have new mtimes but the same mode and bytes.
					if strip(after[p]) != strip(want) {
						t.Errorf("%s was not restored", p)
					}
				}
				for p := range after {
					if _, ok := before[p]; !ok {
						t.Errorf("%s was left behind", p)
					}
				}
				for _, u := range []string{main, mail} {
					if s := f.host.unit(u); s.active != "active" || !s.enabled {
						t.Errorf("%s is %s", u, s.active)
					}
				}
				if got := f.host.unit(mail).creds["MAIL_TOKEN"]; got != creds {
					t.Errorf("worker runs with %q", got)
				}

				if c.crash {
					f.release("acme/api", "v1.1.1", apiManifest)
				}
				f.mustSync()
				if f.host.unit(mail).creds["MAIL_TOKEN"] != "rotated" {
					t.Error("retry did not converge")
				}
				f.mustSync()
				if len(f.host.calls) > 0 {
					t.Errorf("still changing: %q", f.host.calls)
				}
			})
		}
	}
}

func strip(s string) string {
	f := strings.SplitN(s, " ", 3)
	if len(f) != 3 {
		return s
	}
	return f[0] + f[2]
}

func TestFirstDeploymentRollback(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.release("acme/job", "v1.0.0", `{"run":["{WD}/crash"]}`)
	f.commit(map[string]string{"hosts/vps-01.yaml": "apps: [job]\n", "apps/job/deployment.yaml": "source: acme/job\nversion: latest\nname: job\n"})
	before := f.snapshot()
	f.failSync("is not staying up")
	// The user was created before the release was staged and stays for the retry.
	before[f.sys.receiptPath("job")] = f.snapshot()[f.sys.receiptPath("job")]
	f.unchanged(before)
	if f.host.unit("job").active != "inactive" {
		t.Error("failed service is still running")
	}
}

func TestRollbackFailureIsReported(t *testing.T) {
	t.Parallel()
	f := deployed(t)
	v := apiSecrets()
	v["MAIL_TOKEN"] = "rotated"
	f.commit(map[string]string{"apps/api/secrets.enc.yaml": secrets("host", "t2", v)})
	f.host.fail["systemctl restart"] = "broken"
	f.at("restart:mail-"+service, func() error { // half a restart: stopped, not started
		f.host.unit("mail-" + service).active = "inactive"
		return nil
	})
	f.failSync("ROLLBACK INCOMPLETE")
	f.host.fail = map[string]string{}
	f.mustSync() // recovers first, then applies
	if !strings.Contains(f.out.String(), "Recovering interrupted activation") || f.host.unit("mail-api.example.com").creds["MAIL_TOKEN"] != "rotated" {
		t.Errorf("output:\n%s", f.out)
	}
}

func TestEarlierAppsStayCommitted(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.release("acme/a", "v1", `{"run":["{WD}/a"]}`)
	f.release("acme/b", "v1", `{"run":["{WD}/crash"]}`)
	f.release("acme/c", "v1", `{"run":["{WD}/c"]}`)
	files := map[string]string{"hosts/vps-01.yaml": "apps: [c, b, a]\n"}
	for _, n := range []string{"a", "b", "c"} {
		files["apps/"+n+"/deployment.yaml"] = fmt.Sprintf("source: acme/%s\nversion: latest\nname: svc-%s\n", n, n)
	}
	f.commit(files)
	f.failSync("app b")
	if f.host.unit("svc-a").active != "active" || f.host.unit("svc-c").active != "inactive" || exists(f.sys.recordPath("b")) {
		t.Error("apps were not applied sequentially")
	}
	if left, _ := filepath.Glob(f.sys.Paths.releases("svc-c") + "/*"); len(left) > 0 {
		t.Errorf("staged releases left behind: %q", left)
	}
}

func TestWorkerRetirement(t *testing.T) {
	t.Parallel()
	f := deployed(t)
	noWorker := `{"secrets":{"require":["DATABASE_PASSWORD"]},"run":["{WD}/main"]}`
	f.release("acme/api", "v1.1.0", noWorker)
	f.sys.hook = func(step string) error {
		if step == "commit" {
			return errors.New("injected")
		}
		return nil
	}
	f.failSync("previous version restored")
	if u := f.host.unit("mail-api.example.com"); u.active != "active" || !u.enabled || u.creds["MAIL_TOKEN"] != canary {
		t.Errorf("retired worker was not restored: %+v", u)
	}
	f.sys.hook = nil
	f.mustSync()
	if f.host.unit("mail-api.example.com").active != "inactive" || exists(f.sys.Paths.unit("mail-api.example.com")) ||
		exists(f.sys.Paths.credential("mail-api.example.com", "MAIL_TOKEN")) {
		t.Error("worker was not retired")
	}
}

func TestUnassignedAppIsOnlyReported(t *testing.T) {
	t.Parallel()
	f := deployed(t)
	f.commit(map[string]string{"hosts/vps-01.yaml": "apps: []\n"})
	before := f.snapshot()
	f.mustSync()
	f.unchanged(before)
	if len(f.host.calls) > 0 || !strings.Contains(f.out.String(), "unmanaged") {
		t.Errorf("calls %q, output:\n%s", f.host.calls, f.out)
	}
	// Explicit decommissioning removes configuration and credentials.
	f.must(f.run("--name", "api.example.com", "uninstall"))
	for _, p := range []string{f.sys.recordPath("api"), f.sys.Paths.unit("api.example.com"), f.sys.Paths.unit("mail-api.example.com"),
		f.sys.Paths.nginx("api.example.com"), f.sys.Paths.credential("api.example.com", "DATABASE_PASSWORD")} {
		if exists(p) {
			t.Errorf("%s still exists", p)
		}
	}
}

func TestRename(t *testing.T) {
	t.Parallel()
	f := deployed(t)
	f.commit(map[string]string{"apps/api/deployment.yaml": apiDeployment + "name: renamed\n"})
	f.failSync("systemctl disable --now api.example.com mail-api.example.com")
	f.host.unit("api.example.com").active = "inactive"
	f.host.unit("mail-api.example.com").active = "inactive"
	f.mustSync()
	f.mustSync()
	if !strings.Contains(f.out.String(), "orphaned unit mail-api.example.com") || f.host.unit("renamed").active != "active" {
		t.Errorf("output:\n%s", f.out)
	}
}

func TestOnlyOneWriter(t *testing.T) {
	t.Parallel()
	f := deployed(t)
	unlock, err := f.sys.lock(t.Context())
	f.must(err)
	defer unlock()
	f.failSync("another instllr run is in progress")
	if err := f.plan(); err == nil {
		t.Error("plan read state while it was locked")
	}
}

// The canary must not reach anything but the credential itself.
func TestNoSecretLeaks(t *testing.T) {
	t.Parallel()
	f := deployed(t)
	outputs := f.out.String()
	f.host.fail["systemd-creds decrypt"] = canary
	f.failSync("unreadable")
	err := f.sync()
	outputs += f.out.String() + err.Error()
	if strings.Contains(outputs, canary) {
		t.Errorf("output contains the secret:\n%s", outputs)
	}
	for _, c := range f.host.all {
		if strings.Contains(strings.Join(slices.Concat(c.Args, c.Env), "\n"), canary) {
			t.Errorf("%s received the secret in argv or env", c.Name)
		}
	}
	f.must(filepath.Walk(f.sys.Paths.at(), func(p string, info os.FileInfo, err error) error {
		if err != nil || !info.Mode().IsRegular() {
			return err
		}
		data, err := os.ReadFile(p)
		if strings.Contains(string(data), canary) {
			t.Errorf("%s contains the secret", p)
		}
		return err
	}))
}

// failOnce fails the first matching command and then behaves normally.
type failOnce struct {
	Runner
	prefix string
	done   bool
}

func (r *failOnce) Run(ctx context.Context, c Cmd) ([]byte, error) {
	if !r.done && strings.HasPrefix(strings.Join(append([]string{c.Name}, c.Args...), " "), r.prefix) {
		r.done = true
		return nil, &ExitError{Tool: c.Name, Code: 1, Detail: "injected"}
	}
	return r.Runner.Run(ctx, c)
}

// SIGTERM cancels the context; restoring the old version must still work.
func TestCancellationRollsBack(t *testing.T) {
	t.Parallel()
	f := deployed(t)
	f.release("acme/api", "v1.1.0", apiManifest)
	ctx, cancel := context.WithCancel(t.Context())
	f.sys.hook = func(step string) error {
		if step == "restart:mail-api.example.com" {
			cancel()
		}
		return nil
	}
	err := f.sys.sync(ctx, syncOptions{config: f.config})
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "previous version restored") || readRecord(f, "api").Tag != "v1.0.0" {
		t.Errorf("error = %v", err)
	}
	if exists(f.sys.pendingDir()) {
		t.Error("journal was left behind")
	}
}

func TestLeftoversOfKilledRunsAreRemoved(t *testing.T) {
	t.Parallel()
	f := deployed(t)
	left := f.sys.Paths.state(".pending-123")
	f.must(os.Mkdir(left, 0700))
	f.mustSync()
	if exists(left) {
		t.Error("temporary directory was kept")
	}
}

// After a reboot in mid-activation every unit runs from half-written files.
func TestRecoveryAfterReboot(t *testing.T) {
	t.Parallel()
	for _, rebooted := range []bool{false, true} {
		f := deployed(t)
		v := apiSecrets()
		v["DATABASE_PASSWORD"], v["MAIL_TOKEN"] = "new", "new"
		f.commit(map[string]string{"apps/api/secrets.enc.yaml": secrets("host", "t2", v)})
		f.sys.hook = func(step string) error {
			if step == "restart:api.example.com" {
				return errInterrupted
			}
			return nil
		}
		f.failSync("interrupted")
		f.sys.hook = nil
		if rebooted {
			f.write(f.sys.Paths.at("proc/sys/kernel/random/boot_id"), "another", 0644)
			for _, u := range []string{"api.example.com", "mail-api.example.com"} {
				f.must(f.host.start(u))
			}
		}
		pid := f.pid("mail-api.example.com")
		f.must(f.sys.recover(t.Context()))
		if got := f.host.unit("mail-api.example.com").creds["MAIL_TOKEN"]; got != canary {
			t.Errorf("rebooted=%v: worker runs with %q after recovery", rebooted, got)
		}
		if restarted := f.pid("mail-api.example.com") != pid; restarted != rebooted {
			t.Errorf("rebooted=%v: untouched worker restarted=%v", rebooted, restarted)
		}
	}
}
