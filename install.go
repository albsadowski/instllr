package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type installOptions struct {
	service      *Service
	env          []string
	name         string
	host         string
	serverNames  []string
	upstreamHost string
	upstreamPort int
	assetName    string
	ws           bool
	tmpDir       string
}

func workerName(w *Worker, name string) string {
	return fmt.Sprintf("%s-%s", w.Name, name)
}

func (s *System) installedVersion(name string) (string, error) {
	bs, err := os.ReadFile(s.Paths.marker(name))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return string(bs), err
}

// lockImperative serialises with sync. Cron entries for several apps commonly
// fire together, so these commands wait for each other.
func (s *System) lockImperative(ctx context.Context) (func(), error) {
	patient := *s
	patient.LockWait = max(s.LockWait, 15*time.Minute)
	unlock, err := patient.lock(ctx)
	if err != nil {
		return nil, err
	}
	if exists(s.pendingDir()) {
		unlock()
		return nil, errors.New("an interrupted sync is pending; run instllr sync first")
	}
	return unlock, nil
}

// refuseManaged rejects a command that would touch anything of a managed app.
func (s *System) refuseManaged(service string, units []string, host string) error {
	records, err := s.loadRecords()
	if err != nil {
		return err
	}
	owned, err := s.ownership(records)
	if err != nil {
		return err
	}
	keys, err := s.resources(service, units, host)
	if err != nil {
		return err
	}
	if err := owned.conflict("", keys); err != nil {
		return fmt.Errorf("%w; change the infra repository instead", err)
	}
	return nil
}

// install is the imperative command. It prepares the new release completely
// before the running service is touched.
func (s *System) install(ctx context.Context, o installOptions) error {
	s.printf("Installing %s\n", o.service)
	if err := validateServiceName(o.name); err != nil {
		return err
	}
	if o.host != "" {
		if err := validateServiceName(o.host); err != nil {
			return fmt.Errorf("invalid host %q", o.host)
		}
		if err := validateUpstreamHost(o.upstreamHost); err != nil {
			return err
		}
	}
	if err := validateEnv(o.env); err != nil {
		return err
	}
	units := []string{o.name}
	if err := s.refuseManaged(o.name, units, o.host); err != nil {
		return err
	}
	cfg, err := s.loadInstllrConfig()
	if err != nil {
		return err
	}
	release, err := s.getRelease(ctx, cfg, o.service)
	if err != nil {
		return err
	}
	asset, err := release.selectAsset(o.assetName, false)
	if err != nil {
		return err
	}
	checkInstalled := func() error {
		installed, err := s.installedVersion(o.name)
		if err == nil && installed == release.Tag {
			err = fmt.Errorf("Version %s already installed", installed)
		}
		if err == nil {
			err = checkUpgrade(installed, release.Tag)
		}
		return err
	}
	if err := checkInstalled(); err != nil {
		return err
	}
	unlock, err := s.lockImperative(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if err := checkInstalled(); err != nil { // another run may have finished
		return err
	}

	tmp, err := os.MkdirTemp(o.tmpDir, "instllr-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	file, _, err := s.fetchAsset(ctx, cfg, o.service, asset, tmp)
	if err != nil {
		return err
	}
	raw, err := readArchiveManifest(file)
	if err != nil {
		return err
	}
	conf, err := parseConf(raw)
	if err != nil {
		return err
	}
	if ids := conf.secretIDs(); len(ids) > 0 {
		return fmt.Errorf("release %s needs encrypted credentials (%s), which install cannot supply; move the app to an infra repository and run instllr sync --adopt, see docs/migration.md",
			release.Tag, strings.Join(ids, ", "))
	}
	if err := conf.checkEnv(o.env); err != nil {
		return err
	}
	// The lock is held and the workers are known: nothing was changed so far.
	for _, w := range conf.Workers {
		units = append(units, workerName(&w, o.name))
	}
	if err := s.refuseManaged(o.name, units, o.host); err != nil {
		return err
	}
	path := searchPath(s.Getenv("NODE_PATH"))
	deps, err := resolveDeps(conf.Require, path)
	if err != nil {
		return err
	}
	if _, ok := deps[conf.Run[0]]; !ok {
		s.printf("warn: command path not resolved %s\n", conf.Run[0])
	}

	acc, claim, err := s.checkAccount(ctx, o.name, exists(s.Paths.unit(o.name)), s.legacyIdentity(o.name))
	if err != nil {
		return err
	}
	if acc == nil {
		if acc, err = s.createAccount(ctx, o.name); err != nil {
			return err
		}
	}
	act := &activation{App: o.name, Reload: true}
	dir, previous, err := s.stageLegacy(ctx, stageRequest{
		Asset: file, Parent: acc.Home, Name: fmt.Sprintf("%s-%s-%s", o.service.Owner, o.service.Repo, release.Tag),
		Conf: conf, Deps: deps, Account: acc, Path: path,
	}, o.name)
	if err != nil {
		return err
	}
	act.ReleaseDir = dir
	if err := s.buildLegacy(act, o, conf, deps, acc, release.Tag); err != nil {
		return errors.Join(err, os.RemoveAll(dir))
	}
	if claim {
		op, err := s.claimOp(acc)
		if err != nil {
			return errors.Join(err, os.RemoveAll(dir))
		}
		act.State = append(act.State, op)
	}
	if err := s.activate(ctx, act, false); err != nil {
		return err
	}
	s.pruneLegacy(o, release.Tag, acc.Home, dir, previous)
	s.printf("\n%s has been installed successfully!\n", o.name)
	return nil
}

// legacyIdentity is the evidence for services installed by the imperative CLI
// before identities were recorded.
func (s *System) legacyIdentity(name string) func(*Account) error {
	return func(acc *Account) error {
		_, _, err := s.legacyRelease(name, nil, acc)
		return err
	}
}

// keepIdentity records the service account before uninstall removes the files
// that prove it is ours, so that the service can be installed again later.
func (s *System) keepIdentity(ctx context.Context, name string, record *Record) {
	evidence := s.legacyIdentity(name)
	if record != nil {
		evidence = s.recordedIdentity(record)
	}
	acc, claim, err := s.checkAccount(ctx, name, false, evidence)
	if err == nil && claim {
		err = s.claimAccount(acc)
	}
	if err != nil {
		s.printf("warning: installing %s again will need attention: %v\n", name, err)
	}
}

// stageLegacy unpacks into the historical directory name unless the running
// unit still uses it.
func (s *System) stageLegacy(ctx context.Context, r stageRequest, name string) (dir string, previous string, err error) {
	unit, err := readRegular(s.Paths.unit(name))
	if err != nil {
		return "", "", err
	}
	previous = unitDirective(unit, "WorkingDirectory")
	plain := filepath.Join(r.Parent, r.Name)
	if r.Exact = previous != plain; r.Exact {
		if err := os.RemoveAll(plain); err != nil {
			return "", "", err
		}
	}
	dir, err = s.stageRelease(ctx, r)
	return dir, previous, err
}

func (s *System) buildLegacy(act *activation, o installOptions, conf *Conf, deps map[string]string, acc *Account, tag string) error {
	add := func(name string, run []string) error {
		data, err := renderUnit(UnitSpec{Name: name, Run: run, Deps: deps, Env: o.env, WorkingDir: act.ReleaseDir, Account: *acc})
		if err != nil {
			return fmt.Errorf("unit %s: %w", name, err)
		}
		act.Files = append(act.Files, fileOp{Path: s.Paths.unit(name), Data: data, Mode: 0644})
		act.Enable = append(act.Enable, name)
		act.Restart = append(act.Restart, name)
		return nil
	}
	if err := add(o.name, conf.Run); err != nil {
		return err
	}
	for _, w := range conf.Workers {
		if err := add(workerName(&w, o.name), w.Run); err != nil {
			return err
		}
	}
	if o.host != "" {
		config, err := renderProxyTemplate(o.host, o.serverNames, o.upstreamHost, o.upstreamPort, o.ws)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(s.Paths.logs(o.host), 0755); err != nil {
			return err
		}
		if !exists(s.Paths.certs(o.host)) {
			s.printf("warning: certs directory '%s' does not exist\n", s.Paths.certs(o.host))
		}
		path, err := s.nginxTarget(o.host)
		if err != nil {
			return err
		}
		act.Files = append(act.Files, fileOp{Path: path, Data: config, Mode: 0644})
		act.Nginx = true
	}
	marker := s.Paths.marker(o.name)
	if err := os.MkdirAll(filepath.Dir(marker), 0755); err != nil {
		return err
	}
	act.State = []fileOp{{Path: marker, Data: []byte(tag), Mode: 0644}}
	return nil
}

// pruneLegacy removes older releases after the new one has been verified.
func (s *System) pruneLegacy(o installOptions, tag, home, current, previous string) {
	prefix := fmt.Sprintf("%s-%s-", o.service.Owner, o.service.Repo)
	entries, err := os.ReadDir(home)
	if err != nil {
		s.printf("warning: could not list old releases: %v\n", err)
		return
	}
	for _, e := range entries {
		dir := filepath.Join(home, e.Name())
		old, ok := strings.CutPrefix(e.Name(), prefix)
		if !ok || !e.IsDir() || dir == current {
			continue
		}
		if c, err := cmpVersion(tag, old); dir != previous && (err != nil || c <= 0) {
			continue
		}
		s.printf("Removing directory: %s\n", dir)
		if err := os.RemoveAll(dir); err != nil {
			s.printf("warning: %v\n", err)
		}
	}
}

// uninstallTarget returns the record of a managed app, or nil for a service that
// has nothing to do with one. Only the main service name selects an app.
func (s *System) uninstallTarget(name, host string) (*Record, error) {
	records, err := s.loadRecords()
	if err != nil {
		return nil, err
	}
	owned, err := s.ownership(records)
	if err != nil {
		return nil, err
	}
	if c, ok := owned["user "+name]; ok {
		r := records[c.App]
		if host != "" && host != r.Host {
			return nil, fmt.Errorf("service %s belongs to app %s, whose host is %q, not %q; use only --name %s", name, c.App, r.Host, host, name)
		}
		return r, nil
	}
	// Uninstalling removes the entry in sites-enabled, never a link's target.
	keys := []string{unitKey(name)}
	if host != "" {
		keys = append(keys, "nginx file "+canonicalDir(s.Paths.nginx(host)))
	}
	for _, key := range keys {
		if c, ok := owned[key]; ok {
			return nil, fmt.Errorf("%s is %s; it cannot be removed on its own, but instllr --name %s uninstall removes the whole app", key, c, c.Service)
		}
	}
	return nil, nil
}

// uninstall removes a service installed by either workflow. Release files, the
// user and its data stay in place.
func (s *System) uninstall(ctx context.Context, name string, host string) error {
	for _, n := range []string{name, host} {
		if n != "" {
			if err := validateServiceName(n); err != nil {
				return err
			}
		}
	}
	unlock, err := s.lockImperative(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	record, err := s.uninstallTarget(name, host)
	if err != nil {
		return err
	}
	s.printf("Uninstalling %s\n", name)
	s.keepIdentity(ctx, name, record)

	units := []string{name}
	files := []string{s.Paths.marker(name)}
	if record != nil {
		units = nil
		for _, u := range record.Units {
			units = append(units, u.Name)
			for _, id := range u.Credentials {
				files = append(files, s.Paths.credential(u.Name, id))
			}
		}
		files = append(files, s.recordPath(record.App))
		host = record.Host
	}
	var errs []error
	for _, u := range units {
		s.printf("Stopping and disabling %s\n", u)
		if _, err := s.do(ctx, "systemctl", "disable", "--now", u+".service"); err != nil {
			if exists(s.Paths.unit(u)) {
				return err // do not delete the definition of a running service
			}
			s.printf("warning: %v\n", err)
		}
		files = append([]string{s.Paths.unit(u)}, files...)
	}
	if host != "" {
		files = append(files, s.Paths.nginx(host))
	}
	s.printf("Removing config files: %s\n", name)
	for _, f := range files {
		if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	if _, err := s.do(ctx, "systemctl", "daemon-reload"); err != nil {
		errs = append(errs, err)
	}
	if host != "" {
		s.printf("Reloading nginx\n")
		if _, err := s.do(ctx, "systemctl", "reload-or-restart", "nginx.service"); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
