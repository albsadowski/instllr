package main

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

const service = "api.example.com"

// forget drops what this version records about accounts, as if the host had
// been set up by an earlier one.
func (f *fixture) forget() { f.must(os.RemoveAll(f.sys.Paths.state("accounts"))) }

// refused expects fn to fail with want and to change nothing at all.
func (f *fixture) refused(want string, fn func() error) {
	f.Helper()
	before, users, units := f.snapshot(), map[string]fakeUser{}, map[string]int{}
	for n, u := range f.host.users {
		users[n] = *u
	}
	for n, u := range f.host.units {
		units[n] = u.pid
	}
	if err := fn(); err == nil || !strings.Contains(err.Error(), want) {
		f.Errorf("error = %v, want %q", err, want)
	}
	f.unchanged(before)
	if len(f.host.calls) > 0 || len(users) != len(f.host.users) {
		f.Errorf("the host was changed: %q", f.host.calls)
	}
	for n, u := range users {
		if *f.host.users[n] != u {
			f.Errorf("user %s changed", n)
		}
	}
	for n, pid := range units {
		if f.pid(n) != pid {
			f.Errorf("unit %s changed", n)
		}
	}
}

func TestUnrelatedAccountIsNotUsed(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.release("acme/api", "v1.0.0", apiManifest)
	f.infraFor("v1.0.0")
	f.host.addUser(service)
	f.refused("nothing shows that instllr created it", func() error { return f.plan() })
	f.refused("nothing shows that instllr created it", func() error { return f.sync() })
	f.refused("version marker", func() error { return f.sync("api") })
	f.release("acme/api", "v1.0.0", legacyManifest)
	f.refused("cannot confirm that user", func() error { return f.install() })
}

func TestNewAccount(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.release("acme/api", "v1.0.0", apiManifest)
	f.infraFor("v1.0.0")
	f.must(f.plan())
	if len(f.host.users) > 0 || exists(f.sys.Paths.state("accounts")) {
		t.Error("plan created an account or a record")
	}
	f.mustSync()
	i := slices.IndexFunc(f.host.calls, func(c string) bool { return strings.HasPrefix(c, "useradd ") })
	if i < 0 || !strings.Contains(f.host.calls[i], " --shell /usr/sbin/nologin ") || !strings.Contains(f.host.calls[i], " --system ") {
		t.Errorf("calls %q", f.host.calls)
	}
	r, err := f.sys.loadReceipt(service)
	if err != nil || r == nil || r.UID != os.Getuid() || r.GID != os.Getgid() || r.Creating != "" {
		t.Errorf("receipt = %+v, %v", r, err)
	}
}

func TestAccountDriftBlocksManagedApp(t *testing.T) {
	cases := []struct {
		name, want string
		change     func(f *fixture)
	}{
		{"uid", "was recorded as uid", func(f *fixture) { f.host.users[service].uid++ }},
		{"gid", "was recorded as uid", func(f *fixture) { f.host.users[service].gid++ }},
		{"home", "was recorded as uid", func(f *fixture) { f.host.users[service].home = "/srv" }},
		{"missing", "is missing although", func(f *fixture) { delete(f.host.users, service) }},
		{"root", "as root", func(f *fixture) { f.host.users[service].uid = 0 }},
		{"root group", "as root", func(f *fixture) { f.host.users[service].gid = 0 }},
		{"damaged record", "is damaged", func(f *fixture) { f.write(f.sys.receiptPath(service), "{}", 0600) }},
		{"uid without record", "runs as another user or group", func(f *fixture) { f.forget(); f.host.users[service].uid++ }},
		{"gid without record", "runs as another user or group", func(f *fixture) { f.forget(); f.host.users[service].gid++ }},
		{"no evidence left", "no unit file is left", func(f *fixture) {
			f.forget()
			f.must(os.Remove(f.sys.Paths.unit(service)))
			f.must(os.Remove(f.sys.Paths.unit("mail-" + service)))
		}},
	}
	for _, c := range cases {
		for _, upgrade := range []bool{false, true} { // no-op syncs are checked too
			t.Run(fmt.Sprintf("%s/upgrade-%v", c.name, upgrade), func(t *testing.T) {
				t.Parallel()
				f := deployed(t)
				if upgrade {
					f.release("acme/api", "v1.1.0", apiManifest)
				}
				c.change(f)
				f.refused(c.want, func() error { return f.plan() })
				f.refused(c.want, func() error { return f.sync() })
			})
		}
	}
}

// State written by the previous version has no identities. They are taken from
// the installed units, without touching the services.
func TestIdentityMigration(t *testing.T) {
	t.Parallel()
	f := deployed(t)
	receipt := f.sys.receiptPath(service)
	want, _ := os.ReadFile(receipt)
	f.forget()
	before, pid := f.snapshot(), f.pid(service)
	f.must(f.plan())
	f.unchanged(before)
	if !strings.Contains(f.out.String(), "records service account "+service) {
		t.Errorf("plan:\n%s", f.out)
	}
	f.mustSync()
	got, _ := os.ReadFile(receipt)
	if string(got) != string(want) || len(f.host.calls) > 0 || f.pid(service) != pid {
		t.Errorf("receipt %s, calls %q", got, f.host.calls)
	}
	before = f.snapshot()
	f.mustSync()
	f.unchanged(before)

	// The same together with an upgrade that fails and is retried.
	f.forget()
	f.release("acme/api", "v1.1.0", strings.Replace(apiManifest, "{WD}/mail", "{WD}/crash", 1))
	f.failSync("previous version restored")
	f.release("acme/api", "v1.1.1", apiManifest)
	f.mustSync()
	if !exists(receipt) {
		t.Error("identity was not recorded")
	}
}

func TestLegacyUpgradeWithoutRecordedIdentity(t *testing.T) {
	t.Parallel()
	f := legacy(t)
	f.host.users[service].shell = "/bin/sh"
	f.forget()
	f.release("acme/api", "v1.1.0", legacyManifest)

	unit, _ := os.ReadFile(f.sys.Paths.unit(service))
	f.write(f.sys.Paths.unit(service), strings.Replace(string(unit), "User=", "User=9", 1), 0644)
	f.refused("does not run as user", func() error { return f.install() })
	f.write(f.sys.Paths.unit(service), string(unit), 0644)
	marker, _ := os.ReadFile(f.sys.Paths.marker(service))
	f.must(os.Remove(f.sys.Paths.marker(service)))
	f.refused("version marker", func() error { return f.install() })
	f.write(f.sys.Paths.marker(service), string(marker), 0644)

	f.must(f.install())
	if f.host.users[service].shell != "/bin/sh" || !exists(f.sys.receiptPath(service)) {
		t.Error("the shell changed or the identity was not recorded")
	}
	f.release("acme/api", "v1.2.0", legacyManifest)
	f.host.users[service].uid++
	f.refused("was recorded as uid", func() error { return f.install() })
}

func TestLegacyAdoptionChecksIdentity(t *testing.T) {
	t.Parallel()
	f := legacy(t)
	f.forget()
	f.release("acme/api", "v1.1.0", apiManifest)
	f.infraFor("v1.1.0")
	f.refused("run sync --adopt api", func() error { return f.sync() })
	f.host.users[service].gid++
	f.refused("does not run as user", func() error { return f.sync("api") })
	f.host.users[service].gid--
	worker := f.sys.Paths.unit("mail-" + service)
	unit, _ := os.ReadFile(worker)
	f.write(worker, strings.Replace(string(unit), "User=", "User=9", 1), 0644)
	f.refused("worker unit mail-api.example.com does not run as", func() error { return f.sync("api") })
	f.write(worker, string(unit), 0644)
	f.mustSync("api")
	if !exists(f.sys.receiptPath(service)) {
		t.Error("identity was not recorded")
	}
}

func TestRetryAfterAccountCreation(t *testing.T) {
	broken := strings.Replace(apiManifest, `"run"`, `"install":["false"],"run"`, 1)
	t.Run("failed stage", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.release("acme/api", "v1.0.0", broken)
		f.infraFor("latest")
		f.failSync("install step")
		if f.host.users[service] == nil || exists(f.sys.recordPath("api")) {
			t.Fatal("unexpected state after a failed stage")
		}
		f.release("acme/api", "v1.0.1", apiManifest)
		f.mustSync()
		if slices.ContainsFunc(f.host.calls, func(c string) bool { return strings.HasPrefix(c, "useradd") }) {
			t.Error("the account was created twice")
		}
	})
	interrupted := func(t *testing.T) *fixture {
		f := newFixture(t)
		f.release("acme/api", "v1.0.0", apiManifest)
		f.infraFor("latest")
		f.sys.hook = func(step string) error {
			if step == "account:"+service {
				return errInterrupted
			}
			return nil
		}
		f.failSync("interrupted")
		f.sys.hook = nil
		return f
	}
	t.Run("killed after useradd", func(t *testing.T) {
		t.Parallel()
		f := interrupted(t)
		before := f.snapshot()
		f.must(f.plan())
		f.unchanged(before)
		f.mustSync()
		if r, err := f.sys.loadReceipt(service); err != nil || r.Creating != "" {
			t.Errorf("receipt = %+v, %v", r, err)
		}
	})
	t.Run("name taken after interruption", func(t *testing.T) {
		t.Parallel()
		f := interrupted(t)
		f.host.addUser(service)
		f.refused("incomplete or not ours", func() error { return f.sync() })
		delete(f.host.users, service) // the documented way out
		f.mustSync()
	})
	t.Run("useradd fails", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.release("acme/api", "v1.0.0", apiManifest)
		f.infraFor("latest")
		f.host.fail["useradd"] = "disk full"
		f.failSync("creating user")
		if exists(f.sys.receiptPath(service)) {
			t.Error("a receipt for a missing account was kept")
		}
		f.host.fail = map[string]string{}
		f.mustSync()
	})
}

// The identity outlives the app, including one installed by an older version.
func TestReinstallAfterUninstall(t *testing.T) {
	t.Parallel()
	f := legacy(t)
	f.forget()
	f.must(f.run("--host", service, "uninstall"))
	f.must(f.install())

	g := deployed(t)
	g.forget()
	g.must(g.run("--name", service, "uninstall"))
	g.mustSync()
	g.must(g.run("--name", service, "uninstall"))
	delete(g.host.users, service) // removed together with the app
	g.mustSync()
}

// swap changes an account after the first time it was looked up.
type swap struct {
	*fakeHost
	lookups int
}

func (r *swap) Run(ctx context.Context, c Cmd) ([]byte, error) {
	out, err := r.fakeHost.Run(ctx, c)
	if c.Name == "getent" {
		if r.lookups++; r.lookups == 1 {
			r.users[service].uid++
		}
	}
	return out, err
}

func TestAccountIsConfirmedBeforeStaging(t *testing.T) {
	t.Parallel()
	f := deployed(t)
	f.release("acme/api", "v1.1.0", apiManifest)
	f.sys.Run = &swap{fakeHost: f.host}
	before := f.snapshot()
	f.failSync("changed during this run")
	f.unchanged(before)
	if strings.Contains(f.out.String(), "Staging") {
		t.Error("release code was unpacked")
	}
}
