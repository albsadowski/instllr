package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
)

type syncOptions struct {
	config string
	adopt  []string
	dryRun bool
}

type preparedApp struct {
	target   *target
	observed *observed
	plan     *appPlan
	act      *activation
	dir      string
	staged   bool
}

func (s *System) requireOwner() error {
	if os.Geteuid() != s.Owner {
		return errors.New("this command must run as root")
	}
	return nil
}

// sync fetches the desired state, compares it with the host and, unless dryRun
// is set, applies the difference. Plan and sync share everything up to apply.
func (s *System) sync(ctx context.Context, opt syncOptions) error {
	if err := s.requireOwner(); err != nil {
		return err
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()

	if opt.dryRun {
		j, err := s.pendingJournal()
		if err != nil {
			return err
		}
		if j != nil {
			s.printf("An interrupted activation of %s is pending. The next sync restores the previous version first; nothing else can be planned until then.\n", j.App)
			return nil
		}
	} else if err := s.recover(ctx); err != nil {
		return err
	}

	b, err := s.loadBootstrap(opt.config)
	if err != nil {
		return err
	}
	if err := s.checkKeys(b); err != nil {
		return err
	}
	cfg, err := s.loadInstllrConfig()
	if err != nil {
		return err
	}
	records, err := s.loadRecords()
	if err != nil {
		return err
	}
	snap, err := s.fetchSnapshot(ctx, b)
	if err != nil {
		return err
	}
	for _, id := range opt.adopt {
		if !slices.ContainsFunc(snap.Apps, func(a AppSpec) bool { return a.ID == id }) {
			return fmt.Errorf("cannot adopt %s: it is not assigned to host %s", id, b.HostID)
		}
	}
	s.printf("commit %s\nhost   %s\n\n", snap.Commit, b.HostID)

	apps, err := s.planHost(ctx, b, cfg, snap, records, opt.adopt)
	s.printPlan(apps, snap, records)
	if err != nil {
		return err
	}
	if opt.dryRun {
		return nil
	}
	return s.applyHost(ctx, b, cfg, snap.Commit, apps)
}

// planHost resolves and compares all apps before anything is changed. It
// reports the problems of all apps together.
func (s *System) planHost(ctx context.Context, b *Bootstrap, cfg *InstllrConf, snap *Snapshot, records map[string]*Record, adopt []string) ([]*preparedApp, error) {
	var apps []*preparedApp
	var errs []error
	releases := map[string]*Release{}
	owned, err := s.ownership(records)
	if err != nil {
		return nil, err
	}
	claimed := map[string]string{}
	for i := range snap.Apps {
		spec := &snap.Apps[i]
		p, err := s.planOne(ctx, b, cfg, spec, records[spec.ID], releases, owned, slices.Contains(adopt, spec.ID))
		if err != nil {
			errs = append(errs, fmt.Errorf("app %s: %w", spec.ID, err))
			continue
		}
		for _, u := range p.target.units {
			if other, ok := claimed[u.name]; ok {
				errs = append(errs, fmt.Errorf("apps %s and %s both generate unit %s", other, spec.ID, u.name))
			}
			claimed[u.name] = spec.ID
		}
		apps = append(apps, p)
	}
	return apps, errors.Join(errs...)
}

func (s *System) planOne(ctx context.Context, b *Bootstrap, cfg *InstllrConf, spec *AppSpec, rec *Record, releases map[string]*Release, owned ownership, adopt bool) (*preparedApp, error) {
	t := &target{spec: *spec}
	rel := releases[spec.Source.String()]
	if rel == nil {
		var err error
		if rel, err = s.getRelease(ctx, cfg, &spec.Source); err != nil {
			return nil, err
		}
		releases[spec.Source.String()] = rel
	}
	t.tag = rel.Tag
	var err error
	if t.asset, err = rel.selectAsset(spec.AssetName, true); err != nil {
		return nil, err
	}
	if rec != nil && rec.Source == t.source() && rec.Tag == t.tag && rec.Asset.ID == t.asset.Id && rec.Manifest != nil {
		t.conf, t.info = rec.Manifest, rec.Asset
		err = t.conf.validate()
	} else {
		t.conf, t.info, err = s.loadManifest(ctx, cfg, &spec.Source, t.tag, t.asset)
	}
	if err != nil {
		return nil, err
	}
	if err := t.conf.checkEnv(spec.Env); err != nil {
		return nil, err
	}
	if t.deps, err = resolveDeps(t.conf.Require, searchPath(b.NodePath)); err != nil {
		return nil, err
	}
	if err := s.loadUnits(ctx, b, t); err != nil {
		return nil, err
	}
	if spec.Host != "" {
		if t.nginx, err = renderProxyTemplate(spec.Host, spec.ServerNames, spec.UpstreamHost, spec.Port, spec.WS); err != nil {
			return nil, err
		}
		for _, f := range []string{"fullchain.pem", "privkey.pem"} {
			if _, err := os.Stat(filepath.Join(s.Paths.certs(spec.Host), f)); err != nil {
				return nil, fmt.Errorf("certificate for %s is not provisioned: %w", spec.Host, err)
			}
		}
	}
	// Before looking at the host: a record keeps its claim on missing files.
	var units []string
	for _, u := range t.units {
		units = append(units, u.name)
	}
	keys, err := s.resources(spec.Name, units, spec.Host)
	if err != nil {
		return nil, err
	}
	if err := owned.conflict(spec.ID, keys); err != nil {
		return nil, err
	}
	o, err := s.observe(ctx, t, rec, adopt)
	if err != nil {
		return nil, err
	}
	p, err := planApp(t, o)
	if err != nil {
		return nil, err
	}
	return &preparedApp{target: t, observed: o, plan: p}, nil
}

// loadUnits derives the generated units and decrypts only what they declare.
func (s *System) loadUnits(ctx context.Context, b *Bootstrap, t *target) error {
	var values map[string]string
	if ids := t.conf.secretIDs(); len(ids) > 0 {
		if t.spec.Secrets == nil {
			return fmt.Errorf("release %s requires secrets but secrets.enc.yaml is missing: %s", t.tag, strings.Join(ids, ", "))
		}
		if err := s.checkHostKey(); err != nil {
			return err
		}
		if _, err := s.systemdVersion(ctx); err != nil {
			return err
		}
		var err error
		if values, err = s.decryptSops(ctx, t.spec.Secrets, b.AgeKeyFile); err != nil {
			return fmt.Errorf("secrets.enc.yaml: %w", err)
		}
	}
	add := func(name string, run []string, ids []string) error {
		if err := validateServiceName(name); err != nil {
			return err
		}
		secrets, err := unitSecrets(values, ids)
		if err != nil {
			return fmt.Errorf("unit %s: %w", name, err)
		}
		t.units = append(t.units, targetUnit{name: name, run: run, secrets: secrets})
		return nil
	}
	if err := add(t.spec.Name, t.conf.Run, t.conf.Secrets.Require); err != nil {
		return err
	}
	workers := slices.Clone(t.conf.Workers)
	slices.SortFunc(workers, func(a, b Worker) int { return strings.Compare(a.Name, b.Name) })
	for _, w := range workers {
		if err := add(workerName(&w, t.spec.Name), w.Run, w.Secrets.Require); err != nil {
			return err
		}
	}
	// A render against placeholders finds unsupported input before staging.
	for i := range t.units {
		if _, err := s.renderTarget(t, &t.units[i], "/", &Account{}); err != nil {
			return fmt.Errorf("unit %s: %w", t.units[i].name, err)
		}
	}
	return nil
}

// observe collects the current state without changing anything.
func (s *System) observe(ctx context.Context, t *target, rec *Record, adopt bool) (*observed, error) {
	o := &observed{prev: rec, units: map[string]unitState{}, files: map[string][]byte{}, rendered: map[string][]byte{}, creds: map[string]map[string]credStatus{}}
	var err error
	adopt = adopt && rec == nil
	installed := adopt || rec != nil && rec.Service == t.spec.Name
	var evidence func(*Account) error
	switch {
	case adopt:
		evidence = func(acc *Account) error {
			_, err := s.inspectLegacy(&t.spec, acc)
			return err
		}
	case installed:
		evidence = s.recordedIdentity(rec)
	}
	if o.account, o.claim, err = s.checkAccount(ctx, t.spec.Name, installed, evidence); err != nil {
		if !installed && exists(s.Paths.unit(t.spec.Name)) {
			err = fmt.Errorf("%w; if instllr installed this service, run sync --adopt %s", err, t.spec.ID)
		}
		return nil, err
	}
	if o.account != nil && o.account.Home != s.Paths.home(t.spec.Name) {
		return nil, fmt.Errorf("user %s does not have the home directory %s", t.spec.Name, s.Paths.home(t.spec.Name))
	}
	if adopt {
		if o.prev, err = s.inspectLegacy(&t.spec, o.account); err != nil {
			return nil, err
		}
		o.adopt = true
	}
	if o.prev != nil {
		info, err := os.Lstat(o.prev.ReleaseDir)
		o.releaseOK = err == nil && info.IsDir() && o.account != nil && o.prev.Service == t.spec.Name
		// An earlier version kept the app-owned directory of an adopted app but
		// recorded the digest of an asset it had not unpacked.
		o.unverified = filepath.Dir(o.prev.ReleaseDir) != s.Paths.releases(o.prev.Service)
	}

	names := []string{}
	for _, u := range t.units {
		names = append(names, u.name)
	}
	if o.prev != nil {
		for _, u := range o.prev.Units {
			names = append(names, u.Name)
		}
	}
	slices.Sort(names)
	for _, name := range slices.Compact(names) {
		if o.units[name], err = s.unitState(ctx, name); err != nil {
			return nil, err
		}
		data, err := readRegular(s.Paths.unit(name))
		if err != nil {
			return nil, err
		}
		if data != nil {
			o.files[name] = data
		}
	}
	for i := range t.units {
		u := &t.units[i]
		if o.releaseOK {
			if o.rendered[u.name], err = s.renderTarget(t, u, o.prev.ReleaseDir, o.account); err != nil {
				return nil, err
			}
		}
		o.creds[u.name] = map[string]credStatus{}
		if o.prev == nil || o.prev.unit(u.name) == nil {
			continue // never read or reuse blobs that no record claims
		}
		for id, want := range u.secrets {
			path := s.Paths.credential(u.name, id)
			if !exists(path) {
				continue
			}
			blob, err := s.readTrusted(path, true, 4*maxCredentialBytes)
			if err != nil {
				return nil, err
			}
			have, err := s.openCredential(ctx, id, blob)
			if err != nil {
				return nil, fmt.Errorf("installed credential %s is unreadable, the running version was left alone; if the host key changed, remove %s and sync again: %w", id, path, err)
			}
			o.creds[u.name][id] = credDiffers
			if bytes.Equal(have, want) {
				o.creds[u.name][id] = credMatches
			}
		}
	}
	if t.nginx != nil {
		if o.nginx, err = readRegular(s.Paths.nginx(t.spec.Host)); err != nil {
			return nil, err
		}
		o.nginxFile = o.nginx != nil
	}
	return o, nil
}

func (s *System) printPlan(apps []*preparedApp, snap *Snapshot, records map[string]*Record) {
	w := tabwriter.NewWriter(s.Out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "APP\tRELEASE\tACTION\tREASON")
	var notes []string
	for _, a := range apps {
		p := a.plan
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", p.app, p.tag, p.action, strings.Join(p.reasons, "; "))
		if len(p.restart) > 0 {
			notes = append(notes, fmt.Sprintf("%s: restarts %s", p.app, strings.Join(p.restart, ", ")))
		}
		if len(p.retire) > 0 {
			notes = append(notes, fmt.Sprintf("%s: stops and removes %s", p.app, strings.Join(p.retire, ", ")))
		}
		if p.nginx {
			notes = append(notes, fmt.Sprintf("%s: validates and reloads nginx", p.app))
		}
		if a.observed.claim {
			notes = append(notes, fmt.Sprintf("%s: records service account %s (uid %d, gid %d)", p.app, p.service, a.observed.account.UID, a.observed.account.GID))
		}
		if p.deferred {
			notes = append(notes, fmt.Sprintf("%s: dependency versions, install step and unit validation are checked during sync", p.app))
		}
		for _, f := range p.orphans {
			notes = append(notes, fmt.Sprintf("%s: orphaned %s is no longer managed; remove it by hand", p.app, f))
		}
	}
	for _, id := range sortedKeys(records) {
		if !slices.ContainsFunc(snap.Apps, func(a AppSpec) bool { return a.ID == id }) {
			fmt.Fprintf(w, "%s\t%s\tunmanaged\tnot assigned to this host; left running, uninstall explicitly\n", id, records[id].Tag)
		}
	}
	w.Flush()
	if len(notes) > 0 {
		s.printf("\n%s\n", strings.Join(notes, "\n"))
	}
	s.printf("\n")
}

// applyHost stages every changed app first and only then touches services, one
// app at a time.
func (s *System) applyHost(ctx context.Context, b *Bootstrap, cfg *InstllrConf, commit string, apps []*preparedApp) error {
	var pending []*preparedApp
	for _, a := range apps {
		if a.plan.changed() || a.observed.adopt {
			pending = append(pending, a)
		} else if a.observed.claim {
			if err := s.claimAccount(a.observed.account); err != nil {
				return fmt.Errorf("app %s: %w", a.plan.app, err)
			}
		}
	}
	defer func() {
		for _, a := range pending {
			if a.staged {
				os.RemoveAll(a.dir)
			}
		}
	}()
	for _, a := range pending {
		if err := s.prepare(ctx, b, cfg, commit, a); err != nil {
			return fmt.Errorf("app %s: %w (no services were changed)", a.plan.app, err)
		}
	}
	for _, a := range pending {
		s.printf("Activating %s %s\n", a.plan.app, a.plan.tag)
		// From here on the transaction owns the staged directory.
		a.staged = false
		if err := s.activate(ctx, a.act, true); err != nil {
			return fmt.Errorf("app %s: %w", a.plan.app, err)
		}
		if !a.observed.adopt { // what was adopted stays for a manual rollback
			s.pruneReleases(a.plan.service, a.dir)
		}
		s.printf("%s %s is active (process status only, not application readiness)\n", a.plan.app, a.plan.tag)
	}
	if len(pending) == 0 {
		s.printf("No changes.\n")
	}
	os.RemoveAll(s.assetDir())
	return nil
}

// prepare does everything that can fail before services are touched: staging,
// encryption, rendering and unit validation.
func (s *System) prepare(ctx context.Context, b *Bootstrap, cfg *InstllrConf, commit string, a *preparedApp) error {
	t, o, p := a.target, a.observed, a.plan
	acc := o.account
	if acc != nil {
		if err := s.confirmAccount(ctx, acc); err != nil {
			return err
		}
	}
	if p.newRelease {
		file, err := s.assetFile(ctx, cfg, &t.spec.Source, t.asset, t.info)
		if err != nil {
			return err
		}
		if acc == nil {
			if acc, err = s.createAccount(ctx, t.spec.Name); err != nil {
				return err
			}
		}
		parent := s.Paths.releases(t.spec.Name)
		if err := os.MkdirAll(parent, 0755); err != nil {
			return err
		}
		a.dir, err = s.stageRelease(ctx, stageRequest{
			Asset: file, Parent: parent, Name: fmt.Sprintf("%s-%s-%s-%d", t.spec.Source.Owner, t.spec.Source.Repo, t.tag, t.asset.Id),
			Conf: t.conf, Deps: t.deps, Account: acc, Path: searchPath(b.NodePath),
		})
		if err != nil {
			return err
		}
		a.staged = true
	} else {
		a.dir = o.prev.ReleaseDir
	}

	act := &activation{App: p.app, Enable: p.enable, Restart: p.restart, Retire: p.retire, Nginx: p.nginx,
		Reload: len(p.writeUnits)+len(p.retire) > 0}
	if a.staged {
		act.ReleaseDir = a.dir
	}
	var names []string
	for _, u := range t.units {
		names = append(names, u.name)
	}
	if err := s.ensureDirs(names); err != nil {
		return err
	}
	for _, unit := range sortedKeys(p.writeCreds) {
		for _, id := range p.writeCreds[unit] {
			blob, err := s.sealCredential(ctx, id, t.unit(unit).secrets[id])
			if err != nil {
				return err
			}
			act.Files = append(act.Files, fileOp{Path: s.Paths.credential(unit, id), Data: blob, Mode: 0600})
		}
	}
	units := map[string][]byte{}
	for _, name := range p.writeUnits {
		data, err := s.renderTarget(t, t.unit(name), a.dir, acc)
		if err != nil {
			return err
		}
		units[name] = data
		// A legacy unit may contain plaintext secrets, so its backup is sealed.
		act.Files = append(act.Files, fileOp{Path: s.Paths.unit(name), Data: data, Mode: 0644, Seal: o.adopt})
	}
	if err := s.verifyUnits(ctx, units); err != nil {
		return err
	}
	if p.nginx {
		if err := os.MkdirAll(s.Paths.logs(t.spec.Host), 0755); err != nil {
			return err
		}
		act.Files = append(act.Files, fileOp{Path: s.Paths.nginx(t.spec.Host), Data: t.nginx, Mode: 0644})
	}
	for _, name := range p.retire {
		act.Files = append(act.Files, fileOp{Path: s.Paths.unit(name), Remove: true, Seal: o.adopt})
	}
	for _, unit := range sortedKeys(p.dropCreds) {
		for _, id := range p.dropCreds[unit] {
			act.Files = append(act.Files, fileOp{Path: s.Paths.credential(unit, id), Remove: true})
		}
	}

	rec := Record{Version: recordVersion, App: p.app, Service: t.spec.Name, Host: t.spec.Host, Source: t.source(), Tag: t.tag,
		Asset: t.info, Manifest: t.conf, Commit: commit, ReleaseDir: a.dir, Orphans: p.orphans}
	for _, u := range t.units {
		rec.Units = append(rec.Units, RecordUnit{Name: u.name, Credentials: sortedKeys(u.secrets)})
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	act.State = []fileOp{
		{Path: s.recordPath(p.app), Data: append(data, '\n'), Mode: 0600},
		{Path: s.Paths.marker(t.spec.Name), Data: []byte(t.tag), Mode: 0644},
	}
	if o.claim {
		op, err := s.claimOp(acc)
		if err != nil {
			return err
		}
		act.State = append(act.State, op)
	}
	a.act = act
	return nil
}

// verifyUnits lets systemd parse the candidate units outside its search path.
func (s *System) verifyUnits(ctx context.Context, units map[string][]byte) error {
	if len(units) == 0 {
		return nil
	}
	dir, err := os.MkdirTemp(s.Paths.state(), ".verify-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	args := []string{"verify", "--man=no", "--recursive-errors=no"}
	for _, name := range sortedKeys(units) {
		path := filepath.Join(dir, name+".service")
		if err := os.WriteFile(path, units[name], 0600); err != nil {
			return err
		}
		args = append(args, path)
	}
	if _, err := s.do(ctx, "systemd-analyze", args...); err != nil {
		return fmt.Errorf("generated units were rejected: %w", err)
	}
	return nil
}

// pruneReleases removes superseded managed releases once the current one has
// been verified. Directories under /home are never deleted here.
func (s *System) pruneReleases(service, current string) {
	parent := s.Paths.releases(service)
	entries, err := os.ReadDir(parent)
	if err != nil {
		return
	}
	for _, e := range entries {
		dir := filepath.Join(parent, e.Name())
		if dir == current {
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			s.printf("warning: could not remove old release %s: %v\n", dir, err)
		}
	}
}
