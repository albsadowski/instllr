package main

import (
	"errors"
	"testing"
)

// changeBoth prepares new values for the credentials of both units.
func changeBoth(f *fixture) {
	v := apiSecrets()
	v["DATABASE_PASSWORD"], v["MAIL_TOKEN"] = "new", "new"
	f.commit(map[string]string{"apps/api/secrets.enc.yaml": secrets("host", "t2", v)})
}

// at runs fn once when activation reaches a step and returns its error there.
func (f *fixture) at(step string, fn func() error) {
	f.sys.hook = func(s string) error {
		if s != step {
			return nil
		}
		f.sys.hook = nil
		return fn()
	}
}

// A worker that something else restarts between the replacement of its
// credential and our own restart runs with the new value.
func TestIndependentRestartIsRolledBack(t *testing.T) {
	const mail = "mail-" + service
	for _, c := range []struct {
		name        string
		interrupted bool
	}{{"immediate", false}, {"recovery", true}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := deployed(t)
			before := f.snapshot()
			changeBoth(f)
			f.at("restart:"+service, func() error {
				f.must(f.host.start(mail))
				if got := f.host.unit(mail).creds["MAIL_TOKEN"]; got != "new" {
					t.Errorf("worker loaded %q; the scenario is not reproduced", got)
				}
				if c.interrupted {
					return errInterrupted
				}
				return errors.New("injected")
			})
			if f.sync() == nil {
				t.Fatal("sync succeeded")
			}
			f.must(f.sys.recover(t.Context()))
			blob := f.sys.Paths.credential(mail, "MAIL_TOKEN")
			if strip(f.snapshot()[blob]) != strip(before[blob]) {
				t.Error("the file was not restored")
			}
			if u := f.host.unit(mail); u.active != "active" || u.creds["MAIL_TOKEN"] != canary {
				t.Errorf("the running worker is %s and uses %q", u.active, u.creds["MAIL_TOKEN"])
			}
			f.mustSync()
			if got := f.host.unit(mail).creds["MAIL_TOKEN"]; got != "new" {
				t.Errorf("after the retry the worker uses %q", got)
			}
		})
	}
}

// interruptedRotation dies before the main unit, which comes first, restarts.
func interruptedRotation(t *testing.T) *fixture {
	f := deployed(t)
	changeBoth(f)
	f.at("restart:"+service, func() error { return errInterrupted })
	f.failSync("interrupted")
	return f
}

func TestUnchangedProcessesSurviveRecovery(t *testing.T) {
	t.Parallel()
	const mail = "mail-" + service
	f := interruptedRotation(t)
	main, worker := f.pid(service), f.pid(mail)
	f.must(f.sys.recover(t.Context()))
	if f.pid(service) != main || f.pid(mail) != worker {
		t.Error("a process that never saw the new files was restarted")
	}
}

// PIDs can be reused, and older journals hold no identity at all. Without proof
// the service is restarted.
func TestRecoveryWithoutProofRestarts(t *testing.T) {
	const mail = "mail-" + service
	edit := func(f *fixture, change func(j *journal)) {
		j, err := f.sys.pendingJournal()
		f.must(err)
		change(j)
		f.must(j.save())
	}
	for _, c := range []struct {
		name   string
		change func(f *fixture)
	}{
		{"same pid", func(f *fixture) {
			pid := f.pid(mail)
			f.must(f.host.start(mail))
			f.host.unit(mail).pid = pid
		}},
		{"journal of the previous version", func(f *fixture) {
			f.must(f.host.start(mail))
			edit(f, func(j *journal) {
				for i := range j.Units {
					j.Units[i].Invocation = ""
				}
			})
		}},
		{"no current identity", func(f *fixture) {
			f.must(f.host.start(mail))
			f.host.unit(mail).invocation = ""
		}},
		{"stopped", func(f *fixture) {
			f.host.unit(mail).active, f.host.unit(mail).sub = "inactive", "dead"
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := interruptedRotation(t)
			before := f.host.nextPID
			c.change(f)
			f.must(f.sys.recover(t.Context()))
			if u := f.host.unit(mail); u.creds["MAIL_TOKEN"] != canary || u.active != "active" || f.host.nextPID == before {
				t.Errorf("worker is %s with %q", u.active, u.creds["MAIL_TOKEN"])
			}
		})
	}
}

// A unit that was stopped before must not stay up because something started it.
func TestInactiveUnitIsStoppedAgain(t *testing.T) {
	t.Parallel()
	const mail = "mail-" + service
	f := deployed(t)
	f.host.unit(mail).active, f.host.unit(mail).sub = "inactive", "dead"
	changeBoth(f)
	f.at("restart:"+service, func() error { f.must(f.host.start(mail)); return errInterrupted })
	f.failSync("interrupted")

	f.host.fail["systemctl stop "+mail] = "busy"
	if err := f.sys.recover(t.Context()); err == nil || !exists(f.sys.pendingDir()) {
		t.Fatalf("incomplete recovery: %v, journal kept: %v", err, exists(f.sys.pendingDir()))
	}
	f.host.fail = map[string]string{}
	f.must(f.sys.recover(t.Context()))
	if u := f.host.unit(mail); u.active != "inactive" || exists(f.sys.pendingDir()) {
		t.Errorf("worker is %s", u.active)
	}
}

// If a new service cannot be stopped, its definition and the journal stay
// until a retry succeeds.
func TestNewUnitThatCannotBeStopped(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.release("acme/job", "v1.0.0", simpleManifest)
	f.commit(map[string]string{"hosts/vps-01.yaml": "apps: [job]\n", "apps/job/deployment.yaml": "source: acme/job\nversion: latest\nname: job\n"})
	f.at("commit", func() error { return errors.New("injected") })
	f.host.fail["systemctl disable"] = "busy"
	f.failSync("ROLLBACK INCOMPLETE")
	if f.host.unit("job").active != "active" || !exists(f.sys.Paths.unit("job")) {
		t.Fatal("unexpected state after the failed rollback")
	}
	f.host.fail = map[string]string{}
	f.must(f.sys.recover(t.Context()))
	if f.host.unit("job").active != "inactive" || exists(f.sys.Paths.unit("job")) || exists(f.sys.pendingDir()) {
		t.Error("the retry did not clean up")
	}
}

// A worker that was crash-looping before the upgrade cannot be required to
// stay up after the rollback; otherwise no later sync could fix it.
func TestRollbackToAFailingWorker(t *testing.T) {
	t.Parallel()
	const mail = "mail-" + service
	f := deployed(t)
	f.write(f.sys.Paths.unit(mail), "[Service]\nExecStart=/crash\n", 0644)
	f.must(f.host.start(mail))
	f.release("acme/api", "v1.1.0", apiManifest)
	f.at("commit", func() error { return errors.New("injected") })
	f.failSync("previous version restored")
	f.mustSync()
	if f.host.unit(mail).active != "active" {
		t.Error("the fix was not deployed")
	}
}
