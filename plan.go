package main

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
)

// target is the desired generation of one app, after resolving its release and
// decrypting the secrets it declares.
type target struct {
	spec  AppSpec
	tag   string
	asset *ReleaseAsset
	info  AssetInfo
	conf  *Conf
	deps  map[string]string
	units []targetUnit // main unit first, then workers by name
	nginx []byte       // nil without a host
}

type targetUnit struct {
	name    string
	run     []string
	secrets map[string][]byte
}

func (t *target) source() string { return t.spec.Source.Owner + "/" + t.spec.Source.Repo }

func (t *target) unit(name string) *targetUnit {
	for i := range t.units {
		if t.units[i].name == name {
			return &t.units[i]
		}
	}
	return nil
}

func (s *System) renderTarget(t *target, u *targetUnit, dir string, acc *Account) ([]byte, error) {
	creds := map[string]string{}
	for id := range u.secrets {
		creds[id] = s.Paths.credential(u.name, id)
	}
	return renderUnit(UnitSpec{Name: u.name, Run: u.run, Deps: t.deps, Env: t.spec.Env, WorkingDir: dir, Account: *acc, Secrets: creds})
}

type credStatus int

const (
	credMissing credStatus = iota
	credDiffers
	credMatches
)

// observed is what the host currently looks like for one app.
type observed struct {
	prev       *Record  // nil for a first deployment
	adopt      bool     // prev was reconstructed from a legacy installation
	account    *Account // nil if it has to be created
	claim      bool     // the account is ours but not recorded yet
	releaseOK  bool     // the recorded release directory can stay in use
	unverified bool     // the running code never came from a verified asset
	units      map[string]unitState
	files      map[string][]byte // unit name -> contents; absent when missing
	rendered   map[string][]byte // unit name -> desired contents on the installed release
	creds      map[string]map[string]credStatus
	nginx      []byte
	nginxFile  bool
}

// appPlan is the minimal set of changes for one app.
type appPlan struct {
	app, service, tag string
	action            string
	reasons           []string
	deferred          bool
	newRelease        bool
	writeUnits        []string
	writeCreds        map[string][]string // unit -> credential IDs
	dropCreds         map[string][]string
	enable            []string
	restart           []string
	retire            []string
	nginx             bool
	orphans           []string
}

func (p *appPlan) changed() bool {
	return p.newRelease || p.nginx || len(p.writeUnits)+len(p.writeCreds)+len(p.dropCreds)+len(p.enable)+len(p.restart)+len(p.retire) > 0
}

func (p *appPlan) because(format string, args ...any) {
	r := fmt.Sprintf(format, args...)
	if !slices.Contains(p.reasons, r) {
		p.reasons = append(p.reasons, r)
	}
}

// planApp compares desired and observed state. It is pure and deterministic.
func planApp(t *target, o *observed) (*appPlan, error) {
	p := &appPlan{app: t.spec.ID, service: t.spec.Name, tag: t.tag, writeCreds: map[string][]string{}, dropCreds: map[string][]string{}}
	prev := o.prev
	renamed := prev != nil && prev.Service != t.spec.Name

	// Ownership comes from the record, never from a file name.
	for _, u := range t.units {
		if prev != nil && !renamed && prev.unit(u.name) != nil {
			continue
		}
		_, file := o.files[u.name]
		if load := o.units[u.name].Load; file || load != "" && load != "not-found" {
			if prev == nil && u.name == t.spec.Name {
				return nil, fmt.Errorf("unit %s already exists and is not managed by sync; if instllr installed it, run sync --adopt %s", u.name, t.spec.ID)
			}
			return nil, fmt.Errorf("unit %s already exists and does not belong to this app", u.name)
		}
	}
	if t.nginx != nil && o.nginxFile && (prev == nil || prev.Host != t.spec.Host) {
		return nil, fmt.Errorf("nginx configuration for %s already exists and does not belong to this app", t.spec.Host)
	}

	if prev != nil {
		if !strings.EqualFold(prev.Source, t.source()) {
			return nil, fmt.Errorf("source changed from %s to %s; decommission the old app first", prev.Source, t.source())
		}
		if err := checkUpgrade(prev.Tag, t.tag); err != nil {
			return nil, err
		}
		if prev.Tag == t.tag && prev.Asset.ID != 0 && (prev.Asset.ID != t.asset.Id || !digestMatches(t.asset, prev.Asset.SHA256)) {
			return nil, fmt.Errorf("the asset of installed release %s was replaced on GitHub; review it and publish a new tag", t.tag)
		}
		p.orphans = slices.Clone(prev.Orphans)
	}
	if renamed {
		var active []string
		for _, u := range prev.Units {
			if a := o.units[u.Name].Active; a != "" && a != "inactive" && a != "failed" {
				active = append(active, u.Name)
			}
			p.orphans = append(p.orphans, "unit "+u.Name)
		}
		if len(active) > 0 {
			return nil, fmt.Errorf("service renamed from %s to %s but the old units still run; retire them with: systemctl disable --now %s",
				prev.Service, t.spec.Name, strings.Join(active, " "))
		}
		p.because("service renamed from %s", prev.Service)
	}
	if prev != nil && prev.Host != "" && prev.Host != t.spec.Host {
		p.orphans = append(p.orphans, "nginx configuration for "+prev.Host)
	}
	slices.Sort(p.orphans)
	p.orphans = slices.Compact(p.orphans)

	switch {
	case prev == nil:
		p.newRelease = true
		p.because("first deployment")
	case prev.Tag != t.tag:
		p.newRelease = true
		p.because("release %s -> %s", prev.Tag, t.tag)
	case renamed:
		p.newRelease = true
	case o.adopt:
		p.newRelease = true
		p.because("adopting legacy installation: reinstalls %s from its release asset", t.tag)
	case o.unverified:
		p.newRelease = true
		p.because("running code predates its adoption: reinstalls %s from its release asset", t.tag)
	case !o.releaseOK:
		p.newRelease = true
		p.because("installed release files are missing")
	}
	p.deferred = p.newRelease
	if o.adopt && prev.Tag != t.tag {
		p.because("adopting legacy installation")
	}

	for _, u := range t.units {
		write, restart := p.newRelease, p.newRelease
		if !p.newRelease {
			have, ok := o.files[u.name]
			switch {
			case !ok:
				p.because("unit %s is missing", u.name)
				write = true
			case !bytes.Equal(have, o.rendered[u.name]):
				p.because("public env or definition of %s changed", u.name)
				write = true
			}
			restart = write
		}
		for _, id := range sortedKeys(u.secrets) {
			switch o.creds[u.name][id] {
			case credMatches:
				continue
			case credMissing:
				if prev == nil {
					break // part of the first deployment
				}
				p.because("credential %s of %s is not installed", id, u.name)
			case credDiffers:
				p.because("credential %s of %s changed", id, u.name)
			}
			p.writeCreds[u.name] = append(p.writeCreds[u.name], id)
			restart = true
		}
		if prev != nil && !renamed {
			if old := prev.unit(u.name); old != nil {
				for _, id := range old.Credentials {
					if _, keep := u.secrets[id]; !keep {
						p.because("credential %s of %s is no longer declared", id, u.name)
						p.dropCreds[u.name] = append(p.dropCreds[u.name], id)
					}
				}
			}
		}
		st := o.units[u.name]
		if !restart && !st.running() {
			p.because("service %s is %s", u.name, st.Active)
			restart = true
		}
		if !restart && !st.enabled() {
			p.because("service %s is not enabled", u.name)
		}
		if write {
			p.writeUnits = append(p.writeUnits, u.name)
		}
		if restart {
			p.restart = append(p.restart, u.name)
		}
		if restart || !st.enabled() {
			p.enable = append(p.enable, u.name)
		}
	}
	if prev != nil && !renamed {
		for _, old := range prev.Units {
			if t.unit(old.Name) == nil {
				p.because("worker %s was removed from the release", old.Name)
				p.retire = append(p.retire, old.Name)
				if len(old.Credentials) > 0 {
					p.dropCreds[old.Name] = old.Credentials
				}
			}
		}
	}
	if t.nginx != nil && !bytes.Equal(t.nginx, o.nginx) {
		p.nginx = true
		if prev != nil {
			p.because("nginx configuration for %s changed", t.spec.Host)
		}
	}

	switch {
	case o.adopt:
		p.action = "adopt"
	case prev == nil:
		p.action = "deploy"
	case prev.Tag != t.tag:
		p.action = "upgrade"
	case !p.changed():
		p.action = "none"
		p.because("up to date")
	case p.newRelease || len(p.writeUnits)+len(p.writeCreds)+len(p.dropCreds)+len(p.retire) > 0:
		p.action = "update"
	case len(p.restart) > 0:
		p.action = "start"
	case p.nginx:
		p.action = "reload-nginx"
	default:
		p.action = "update"
	}
	return p, nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
