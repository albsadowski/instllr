package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// fileOp replaces or removes one managed file.
type fileOp struct {
	Path   string
	Data   []byte
	Mode   fs.FileMode
	Remove bool
	Seal   bool // the previous contents may hold plaintext secrets
}

// activation is a fully prepared change to one app. Nothing in it can fail for
// reasons that could have been detected earlier.
type activation struct {
	App        string
	Files      []fileOp // credentials, units and nginx, written first
	State      []fileOp // success records, written only after verification
	Reload     bool     // unit files changed
	Enable     []string
	Restart    []string // starts inactive units too
	Retire     []string // units to stop and disable before their files go
	Nginx      bool
	ReleaseDir string // newly staged code, deleted if activation fails
}

type savedFile struct {
	Path    string
	Existed bool
	Mode    fs.FileMode
	UID     int
	GID     int
	Backup  string `json:",omitempty"`
	Sealed  bool   `json:",omitempty"`
	data    []byte
}

type savedUnit struct {
	Name    string
	Existed bool
	Enabled bool
	Active  bool
	Touched bool // a restart or stop may have been requested
	// Invocation identifies the process systemd had started before any file was
	// replaced. Empty means unknown, also in journals of earlier versions.
	Invocation string `json:",omitempty"`
	Unstable   bool   `json:",omitempty"` // was already failing to stay up
}

// unchanged reports whether the unit demonstrably still runs the process that
// was started from the previous files.
func (u savedUnit) unchanged(now unitState) bool {
	return u.Invocation != "" && now.Invocation == u.Invocation && now.running()
}

// journal is what it takes to restore the previous generation of one app.
type journal struct {
	Version    int
	App        string
	Files      []savedFile
	Units      []savedUnit
	Reload     bool
	ReleaseDir string `json:",omitempty"`
	BootID     string

	// Without NginxManaged, NginxActive=false only means that nobody looked.
	NginxManaged bool `json:",omitempty"` // this activation replaces nginx configuration
	NginxActive  bool // nginx was running before
	Nginx        bool // reloading or starting it may have been requested

	dir      string // empty: memory only
	rebooted bool   // since the activation
}

const journalVersion = 1

// errInterrupted makes tests behave as if the process had died at that point.
var errInterrupted = errors.New("interrupted")

type unitState struct {
	Load, Active, Sub, File, Invocation string
	PID, Restarts                       int
}

func (u unitState) running() bool { return u.Active == "active" && u.Sub == "running" }
func (u unitState) enabled() bool { return u.File == "enabled" }
func (u unitState) stopped() bool { return u.Active == "inactive" || u.Active == "failed" }

func (s *System) unitState(ctx context.Context, name string) (unitState, error) {
	out, err := s.do(ctx, "systemctl", "show", "--property=LoadState,ActiveState,SubState,UnitFileState,MainPID,NRestarts,InvocationID", name+".service")
	if err != nil {
		return unitState{}, err
	}
	var u unitState
	for _, line := range strings.Split(string(out), "\n") {
		k, v, _ := strings.Cut(line, "=")
		switch k {
		case "LoadState":
			u.Load = v
		case "ActiveState":
			u.Active = v
		case "SubState":
			u.Sub = v
		case "UnitFileState":
			u.File = v
		case "MainPID":
			u.PID, _ = strconv.Atoi(v)
		case "NRestarts":
			u.Restarts, _ = strconv.Atoi(v)
		case "InvocationID":
			u.Invocation = v
		}
	}
	if u.Active == "" {
		return u, fmt.Errorf("systemctl reported no state for %s", name)
	}
	return u, nil
}

// verifyStable requires every unit to keep the same running process for the
// whole window. It says nothing about application-level readiness.
func (s *System) verifyStable(ctx context.Context, units []string) error {
	if len(units) == 0 {
		return nil
	}
	first := map[string]unitState{}
	startBy := time.Now().Add(time.Minute)
	var stableSince time.Time
	for {
		all := true
		for _, name := range units {
			u, err := s.unitState(ctx, name)
			if err != nil {
				return err
			}
			base, seen := first[name]
			switch {
			case u.Active == "failed", u.Active == "inactive", u.Sub == "auto-restart", seen && !u.running():
				return fmt.Errorf("service %s is not staying up (%s/%s); see journalctl -u %s", name, u.Active, u.Sub, name)
			case !u.running():
				all = false
			case !seen:
				first[name] = u
			case u.PID != base.PID || u.Restarts != base.Restarts:
				return fmt.Errorf("service %s restarted unexpectedly; see journalctl -u %s", name, name)
			}
		}
		now := time.Now()
		if all && stableSince.IsZero() {
			stableSince = now
		}
		if all && now.Sub(stableSince) >= s.VerifyWindow {
			return nil
		}
		if !all && now.After(startBy) {
			return errors.New("services did not start within a minute")
		}
		if err := sleep(ctx, s.VerifyInterval); err != nil {
			return err
		}
	}
}

// snapshot records the previous generation in memory.
func (s *System) snapshot(ctx context.Context, a *activation) (*journal, error) {
	j := &journal{Version: journalVersion, App: a.App, Reload: a.Reload, ReleaseDir: a.ReleaseDir, BootID: s.bootID()}
	for _, op := range slices.Concat(a.Files, a.State) {
		f := savedFile{Path: op.Path, Sealed: op.Seal}
		info, err := os.Lstat(op.Path)
		if err == nil {
			if !info.Mode().IsRegular() {
				return nil, fmt.Errorf("%s is not a regular file", op.Path)
			}
			f.Existed, f.Mode, f.UID, f.GID = true, info.Mode().Perm(), s.fileOwner(info), fileGroup(info)
			f.data, err = os.ReadFile(op.Path)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		j.Files = append(j.Files, f)
	}
	units := slices.Concat(a.Enable, a.Restart, a.Retire)
	slices.Sort(units)
	for _, name := range slices.Compact(units) {
		u, err := s.unitState(ctx, name)
		if err != nil {
			return nil, err
		}
		active := !u.stopped() && u.Active != "deactivating"
		j.Units = append(j.Units, savedUnit{
			Name:       name,
			Existed:    exists(s.Paths.unit(name)),
			Enabled:    u.enabled(),
			Active:     active,
			Invocation: u.Invocation,
			Unstable:   active && !u.running(),
		})
	}
	if a.Nginx {
		u, err := s.unitState(ctx, "nginx")
		if err != nil {
			return nil, err
		}
		j.NginxManaged, j.NginxActive = true, !u.stopped() && u.Active != "deactivating"
	}
	return j, nil
}

func (s *System) pendingDir() string { return s.Paths.state("pending") }

// persist publishes the journal with a single rename, before any live file is
// touched.
func (s *System) persist(ctx context.Context, j *journal) error {
	tmp, err := os.MkdirTemp(s.Paths.state(), ".pending-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	for i := range j.Files {
		f := &j.Files[i]
		if !f.Existed {
			continue
		}
		data := f.data
		if f.Sealed {
			if data, err = s.sealCredential(ctx, "instllr-backup", data); err != nil {
				return fmt.Errorf("sealing backup of %s: %w", f.Path, err)
			}
		}
		f.Backup = strconv.Itoa(i)
		if err := writeAtomic(filepath.Join(tmp, f.Backup), data, 0600); err != nil {
			return err
		}
	}
	j.dir = tmp
	if err := j.save(); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.pendingDir()); err != nil {
		return err
	}
	j.dir = s.pendingDir()
	return syncDir(s.Paths.state())
}

func (j *journal) save() error {
	if j.dir == "" {
		return nil
	}
	data, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(j.dir, "journal.json"), data, 0600)
}

// discard is the commit point: after the rename no recovery will happen.
func (s *System) discard(j *journal) error {
	if j.dir == "" {
		return nil
	}
	done := filepath.Join(s.Paths.state(), ".done-"+strconv.FormatInt(time.Now().UnixNano(), 36))
	if err := os.Rename(j.dir, done); err != nil {
		return err
	}
	j.dir = ""
	err := syncDir(s.Paths.state())
	os.RemoveAll(done)
	return err
}

func (s *System) writeOp(op fileOp) error {
	if err := s.step("file:" + op.Path); err != nil {
		return err
	}
	if op.Remove {
		if err := os.Remove(op.Path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	return writeAtomic(op.Path, op.Data, op.Mode)
}

func (s *System) touch(j *journal, name string) error {
	for i := range j.Units {
		if j.Units[i].Name == name && !j.Units[i].Touched {
			j.Units[i].Touched = true
			return j.save()
		}
	}
	return nil
}

// activate switches one app to a prepared generation. On any failure the
// previous files and services are restored before it returns an error.
func (s *System) activate(ctx context.Context, a *activation, durable bool) error {
	j, err := s.snapshot(ctx, a)
	if err == nil && durable {
		err = s.persist(ctx, j)
	}
	if err != nil {
		if a.ReleaseDir != "" {
			os.RemoveAll(a.ReleaseDir)
		}
		return err
	}
	err = s.apply(ctx, a, j)
	if err == nil {
		err = s.discard(j)
	}
	if err == nil || errors.Is(err, errInterrupted) {
		return err
	}
	// The caller's context may be what failed; recovery gets its own.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Minute)
	defer cancel()
	if rerr := s.rollback(rctx, j); rerr != nil {
		return fmt.Errorf("%w\nROLLBACK INCOMPLETE, manual attention needed: %w", err, rerr)
	}
	return fmt.Errorf("%w (previous version restored)", err)
}

func (s *System) apply(ctx context.Context, a *activation, j *journal) error {
	for _, op := range a.Files {
		if !op.Remove {
			if err := s.writeOp(op); err != nil {
				return err
			}
		}
	}
	if a.Nginx {
		if _, err := s.do(ctx, "nginx", "-t"); err != nil {
			return fmt.Errorf("nginx rejected the new configuration: %w", err)
		}
	}
	for _, name := range a.Retire {
		if err := s.touch(j, name); err != nil {
			return err
		}
		if _, err := s.do(ctx, "systemctl", "disable", "--now", name+".service"); err != nil {
			return err
		}
	}
	for _, op := range a.Files {
		if op.Remove {
			if err := s.writeOp(op); err != nil {
				return err
			}
		}
	}
	if a.Reload {
		if _, err := s.do(ctx, "systemctl", "daemon-reload"); err != nil {
			return err
		}
	}
	for _, name := range a.Enable {
		if _, err := s.do(ctx, "systemctl", "enable", name+".service"); err != nil {
			return err
		}
	}
	for _, name := range a.Restart {
		if err := s.touch(j, name); err != nil {
			return err
		}
		if err := s.step("restart:" + name); err != nil {
			return err
		}
		if _, err := s.do(ctx, "systemctl", "restart", name+".service"); err != nil {
			return err
		}
	}
	if err := s.verifyStable(ctx, a.Restart); err != nil {
		return err
	}
	if a.Nginx {
		j.Nginx = true
		if err := j.save(); err != nil {
			return err
		}
		if _, err := s.do(ctx, "systemctl", "reload-or-restart", "nginx.service"); err != nil {
			return err
		}
		if u, err := s.unitState(ctx, "nginx"); err != nil || u.Active != "active" {
			return errors.Join(errors.New("nginx is not active after reload"), err)
		}
	}
	for _, op := range a.State {
		if err := s.writeOp(op); err != nil {
			return err
		}
	}
	return s.step("commit")
}

// rollback restores the generation described by j. It keeps going after errors
// and leaves the journal in place unless everything succeeded.
func (s *System) rollback(ctx context.Context, j *journal) error {
	var errs []error
	try := func(what string, err error) {
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", what, err))
		}
	}
	run := func(args ...string) {
		_, err := s.do(ctx, "systemctl", args...)
		try("systemctl "+strings.Join(args, " "), err)
	}
	kept := map[string]bool{}
	for _, u := range j.Units {
		if !u.Existed && exists(s.Paths.unit(u.Name)) {
			if _, err := s.do(ctx, "systemctl", "disable", "--now", u.Name+".service"); err != nil {
				try("disabling "+u.Name, err)
				kept[s.Paths.unit(u.Name)] = true // a retry needs the definition
			}
		}
	}
	for i := range j.Files {
		f := &j.Files[i]
		if !kept[f.Path] {
			try("restoring "+f.Path, s.restoreFile(ctx, j, f))
		}
	}
	if j.Reload {
		run("daemon-reload")
	}
	// With the old definitions loaded, compare what runs now with what ran
	// before. Anything may have restarted a unit while new files were in place.
	var verify []string
	for _, u := range j.Units {
		cur, err := s.unitState(ctx, u.Name)
		if err != nil {
			try("state of "+u.Name, err)
			continue
		}
		if !u.Existed {
			if kept[s.Paths.unit(u.Name)] {
				continue
			}
			if !cur.stopped() {
				try("stopping "+u.Name, s.stopUnit(ctx, u.Name))
			}
			// Forget the failed state of a unit that no longer has a file.
			s.do(ctx, "systemctl", "reset-failed", u.Name+".service")
			continue
		}
		if u.Enabled && !cur.enabled() {
			run("enable", u.Name+".service")
		} else if !u.Enabled && cur.enabled() {
			run("disable", u.Name+".service")
		}
		switch {
		case !u.Active:
			if !cur.stopped() {
				try("stopping "+u.Name, s.stopUnit(ctx, u.Name))
			}
			continue
		case u.unchanged(cur):
			if u.Touched { // a requested restart could still be on its way
				verify = append(verify, u.Name)
			}
			continue
		case cur.Active == "failed":
			run("reset-failed", u.Name+".service")
		}
		run("restart", u.Name+".service")
		if !u.Unstable {
			verify = append(verify, u.Name)
		}
	}
	try("verifying restored services", s.verifyStable(ctx, verify))
	try("nginx", s.restoreNginx(ctx, j))
	if len(errs) == 0 && j.ReleaseDir != "" {
		try("removing "+j.ReleaseDir, os.RemoveAll(j.ReleaseDir))
	}
	if len(errs) == 0 {
		try("closing journal", s.discard(j))
	}
	return errors.Join(errs...)
}

func (s *System) stopUnit(ctx context.Context, name string) error {
	if _, err := s.do(ctx, "systemctl", "stop", name+".service"); err != nil {
		return err
	}
	u, err := s.unitState(ctx, name)
	if err == nil && !u.stopped() {
		err = fmt.Errorf("still %s", u.Active)
	}
	return err
}

// restoreNginx follows the restored files. It leaves nginx alone unless the
// journal proves that the activation involved it.
func (s *System) restoreNginx(ctx context.Context, j *journal) error {
	if !j.NginxManaged && !j.NginxActive && !j.Nginx {
		return nil
	}
	now, err := s.unitState(ctx, "nginx")
	if err != nil {
		return err
	}
	if !j.NginxActive && j.Nginx && !j.rebooted {
		// It was the activation that started nginx.
		if !now.stopped() {
			if err := s.stopUnit(ctx, "nginx"); err != nil {
				return fmt.Errorf("stopping nginx: %w", err)
			}
		}
		j.Nginx = false // whoever starts it before a retry wants it running
		return j.save()
	}
	// The new configuration was loaded for certain, or only if somebody else
	// reloaded or started nginx in the meantime.
	loaded := j.Nginx || j.rebooted
	if now.stopped() && !(loaded && j.NginxActive) {
		return nil
	}
	if _, err := s.do(ctx, "nginx", "-t"); err != nil {
		if loaded {
			return fmt.Errorf("nginx -t: %w", err)
		}
		s.printf("warning: nginx was not reloaded, its configuration has errors: %v\n", err)
		return nil
	}
	if _, err := s.do(ctx, "systemctl", "reload-or-restart", "nginx.service"); err != nil {
		return err
	}
	if now, err = s.unitState(ctx, "nginx"); err == nil && now.Active != "active" {
		err = fmt.Errorf("nginx is %s after reload", now.Active)
	}
	return err
}

func (s *System) restoreFile(ctx context.Context, j *journal, f *savedFile) error {
	if !f.Existed {
		err := os.Remove(f.Path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	data := f.data
	if data == nil && f.Backup != "" {
		var err error
		if data, err = s.readTrusted(filepath.Join(j.dir, filepath.Base(f.Backup)), true, 64<<20); err != nil {
			return err
		}
		if f.Sealed {
			if data, err = s.openCredential(ctx, "instllr-backup", data); err != nil {
				return err
			}
		}
	}
	if err := writeAtomic(f.Path, data, f.Mode); err != nil {
		return err
	}
	return os.Lchown(f.Path, f.UID, f.GID)
}

func (s *System) bootID() string {
	id, _ := os.ReadFile(s.Paths.at("proc/sys/kernel/random/boot_id"))
	return strings.TrimSpace(string(id))
}

// pendingJournal returns the record of an interrupted activation, if any.
func (s *System) pendingJournal() (*journal, error) {
	dir := s.pendingDir()
	if !exists(dir) {
		return nil, nil
	}
	data, err := s.readTrusted(filepath.Join(dir, "journal.json"), true, 64<<20)
	if err != nil {
		return nil, fmt.Errorf("interrupted run cannot be recovered automatically: %w", err)
	}
	var j journal
	if err := json.Unmarshal(data, &j); err != nil || j.Version != journalVersion {
		return nil, fmt.Errorf("interrupted run cannot be recovered automatically: unsupported journal in %s", dir)
	}
	j.dir = dir
	return &j, nil
}

// recover finishes an interrupted run by restoring the previous generation.
func (s *System) recover(ctx context.Context) error {
	j, err := s.pendingJournal()
	if err != nil {
		return err
	}
	// Journals that were never published, or already closed, mean nothing.
	for _, pattern := range []string{".pending-*", ".done-*", ".verify-*"} {
		left, _ := filepath.Glob(s.Paths.state(pattern))
		for _, dir := range left {
			os.RemoveAll(dir)
		}
	}
	if j == nil {
		return nil
	}
	s.printf("Recovering interrupted activation of %s\n", j.App)
	// After a restart of the host nginx runs the half-written generation, whether
	// or not sync got to it. Units show by themselves that they were restarted.
	j.rebooted = j.BootID != s.bootID()
	if err := s.rollback(ctx, j); err != nil {
		return fmt.Errorf("recovering %s from an interrupted run: %w", j.App, err)
	}
	return nil
}
