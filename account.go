package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Account is the Unix identity an app, its workers and its install step share.
type Account struct {
	Name    string
	UID     int
	GID     int
	Home    string
	Comment string
}

// accountReceipt is root-owned proof that an account belongs to instllr. It
// outlives the app, like the account itself.
type accountReceipt struct {
	Version int    `json:"version"`
	Name    string `json:"name"`
	UID     int    `json:"uid,omitempty"`
	GID     int    `json:"gid,omitempty"`
	Home    string `json:"home,omitempty"`
	// Creating holds the comment given to useradd until the identity is known.
	// It tells an interrupted creation from an account somebody else made.
	Creating string `json:"creating,omitempty"`
}

const receiptVersion = 1

// nologin is the shell of new service users. Existing shells are left alone.
const nologin = "/usr/sbin/nologin"

const accountHelp = "see 'Service accounts' in docs/sync.md"

func (s *System) receiptPath(name string) string { return s.Paths.state("accounts", name+".json") }

// loadReceipt returns nil without error when there is none.
func (s *System) loadReceipt(name string) (*accountReceipt, error) {
	path := s.receiptPath(name)
	data, err := s.readTrusted(path, true, 1<<16)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("account record: %w", err)
	}
	var r accountReceipt
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil || r.Version != receiptVersion || r.Name != name ||
		r.Creating == "" && (r.UID <= 0 || r.GID <= 0 || r.Home == "") {
		return nil, fmt.Errorf("account record %s is damaged or from another version; %s", path, accountHelp)
	}
	return &r, nil
}

func (s *System) receiptOp(r accountReceipt) (fileOp, error) {
	r.Version = receiptVersion
	data, err := json.MarshalIndent(r, "", "  ")
	return fileOp{Path: s.receiptPath(r.Name), Data: append(data, '\n'), Mode: 0600}, err
}

func (s *System) claimOp(acc *Account) (fileOp, error) {
	if err := s.ensurePrivateDir(s.Paths.state("accounts")); err != nil {
		return fileOp{}, err
	}
	return s.receiptOp(accountReceipt{Name: acc.Name, UID: acc.UID, GID: acc.GID, Home: acc.Home})
}

func (s *System) claimAccount(acc *Account) error {
	op, err := s.claimOp(acc)
	if err != nil {
		return err
	}
	return writeAtomic(op.Path, op.Data, op.Mode)
}

// lookupAccount returns nil without error when the account does not exist.
func (s *System) lookupAccount(ctx context.Context, name string) (*Account, error) {
	out, err := s.do(ctx, "getent", "passwd", name)
	if exitCode(err) == 2 {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	f := strings.Split(strings.TrimSpace(string(out)), ":")
	if len(f) != 7 || f[0] != name {
		return nil, fmt.Errorf("unexpected passwd entry for %s", name)
	}
	uid, err1 := strconv.Atoi(f[2])
	gid, err2 := strconv.Atoi(f[3])
	if err := errors.Join(err1, err2); err != nil {
		return nil, fmt.Errorf("unexpected passwd entry for %s", name)
	}
	if uid == 0 || gid == 0 {
		return nil, fmt.Errorf("refusing to run service %s as root", name)
	}
	return &Account{Name: name, UID: uid, GID: gid, Comment: f[4], Home: f[5]}, nil
}

// checkAccount decides whether a service may use the account of its name, and
// changes nothing. It returns nil if the account has to be created. claim means
// that the account is ours but its identity has not been recorded yet.
//
// installed says that the service is already on this host. evidence, if given,
// must prove from root-owned files that the service was installed for acc; it is
// only consulted when no identity was recorded.
func (s *System) checkAccount(ctx context.Context, name string, installed bool, evidence func(acc *Account) error) (acc *Account, claim bool, err error) {
	receipt, err := s.loadReceipt(name)
	if err != nil {
		return nil, false, err
	}
	if acc, err = s.lookupAccount(ctx, name); err != nil {
		return nil, false, err
	}
	switch {
	case acc == nil && installed:
		return nil, false, fmt.Errorf("user %s is missing although the service is installed; %s", name, accountHelp)
	case acc == nil:
		return nil, false, nil
	case receipt != nil && receipt.Creating != "":
		if err := s.checkCreated(acc, receipt); err != nil {
			return nil, false, err
		}
		return acc, true, nil
	case receipt != nil:
		if acc.UID != receipt.UID || acc.GID != receipt.GID || acc.Home != receipt.Home {
			return nil, false, fmt.Errorf("user %s is now uid %d, gid %d, home %s but was recorded as uid %d, gid %d, home %s; %s",
				name, acc.UID, acc.GID, acc.Home, receipt.UID, receipt.GID, receipt.Home, accountHelp)
		}
		return acc, false, nil
	case evidence == nil:
		return nil, false, fmt.Errorf("user %s already exists and nothing shows that instllr created it; %s", name, accountHelp)
	}
	if err := evidence(acc); err != nil {
		return nil, false, fmt.Errorf("cannot confirm that user %s belongs to this service: %w; %s", name, err, accountHelp)
	}
	return acc, true, nil
}

// checkCreated recognises the account of an interrupted creation.
func (s *System) checkCreated(acc *Account, r *accountReceipt) error {
	info, err := os.Lstat(acc.Home)
	if acc.Comment != r.Creating || acc.Home != s.Paths.home(acc.Name) ||
		err != nil || !info.IsDir() || s.fileOwner(info) != acc.UID {
		return fmt.Errorf("creation of user %s was interrupted and the account is incomplete or not ours; %s", acc.Name, accountHelp)
	}
	return nil
}

// confirmAccount repeats the lookup right before an account is used.
func (s *System) confirmAccount(ctx context.Context, want *Account) error {
	acc, err := s.lookupAccount(ctx, want.Name)
	if err != nil {
		return err
	}
	if acc == nil || acc.UID != want.UID || acc.GID != want.GID || acc.Home != want.Home {
		return fmt.Errorf("user %s changed during this run", want.Name)
	}
	return nil
}

// createAccount adds a service user. The receipt is written first, so that a
// retry after a crash at any point can tell whether the account is ours.
func (s *System) createAccount(ctx context.Context, name string) (*Account, error) {
	acc, err := s.lookupAccount(ctx, name)
	if err == nil && acc != nil {
		err = fmt.Errorf("user %s appeared during this run", name)
	}
	if err != nil {
		return nil, err
	}
	if err := s.ensurePrivateDir(s.Paths.state("accounts")); err != nil {
		return nil, err
	}
	receipt := accountReceipt{Name: name, Creating: "instllr " + rand.Text()}
	op, err := s.receiptOp(receipt)
	if err != nil {
		return nil, err
	}
	if err := writeAtomic(op.Path, op.Data, op.Mode); err != nil {
		return nil, err
	}
	_, err = s.do(ctx, "useradd", "--system", "--user-group", "--create-home", "--home-dir", s.Paths.home(name),
		"--shell", nologin, "--comment", receipt.Creating, name)
	if err != nil {
		err = fmt.Errorf("creating user %s: %w", name, err)
		if acc, lerr := s.lookupAccount(ctx, name); acc == nil && lerr == nil {
			err = errors.Join(err, os.Remove(op.Path))
		}
		return nil, err
	}
	if err := s.step("account:" + name); err != nil {
		return nil, err
	}
	if acc, err = s.lookupAccount(ctx, name); err != nil {
		return nil, err
	}
	if acc == nil {
		return nil, fmt.Errorf("user %s was not created", name)
	}
	if err := s.checkCreated(acc, &receipt); err != nil {
		return nil, err
	}
	return acc, s.claimAccount(acc)
}

// runsAs reports whether a unit file was generated for acc.
func runsAs(unit []byte, acc *Account) bool {
	return unitDirective(unit, "User") == strconv.Itoa(acc.UID) && unitDirective(unit, "Group") == strconv.Itoa(acc.GID)
}

func (s *System) ownedDir(dir string, acc *Account) bool {
	info, err := os.Lstat(dir)
	return err == nil && info.IsDir() && s.fileOwner(info) == acc.UID && fileGroup(info) == acc.GID
}

// recordedIdentity is the evidence for apps whose state was written before
// identities were recorded: their root-owned unit files carry the numeric IDs
// the app was installed with.
func (s *System) recordedIdentity(r *Record) func(*Account) error {
	return func(acc *Account) error {
		found := 0
		for _, u := range r.Units {
			unit, err := s.readTrusted(s.Paths.unit(u.Name), false, 4<<20)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			if !runsAs(unit, acc) {
				return fmt.Errorf("unit %s runs as another user or group", u.Name)
			}
			found++
		}
		if found == 0 {
			return errors.New("no unit file is left")
		}
		if exists(r.ReleaseDir) && !s.ownedDir(r.ReleaseDir, acc) {
			return fmt.Errorf("release directory %s has another owner", r.ReleaseDir)
		}
		return nil
	}
}

// legacyRelease checks the traces of the imperative CLI: a version marker and a
// unit that runs that release as acc. Without a source any repository matches.
func (s *System) legacyRelease(name string, source *Service, acc *Account) (tag, dir string, err error) {
	marker, err := s.readTrusted(s.Paths.marker(name), false, 1024)
	if err != nil {
		return "", "", fmt.Errorf("version marker: %w", err)
	}
	tag = strings.TrimSpace(string(marker))
	if err := validateTag(tag); err != nil {
		return "", "", fmt.Errorf("version marker: %w", err)
	}
	unit, err := s.readTrusted(s.Paths.unit(name), false, 4<<20)
	if err != nil {
		return "", "", fmt.Errorf("unit file: %w", err)
	}
	dir = unitDirective(unit, "WorkingDirectory")
	release := "release " + tag
	match := strings.Contains(filepath.Base(dir), "-"+tag)
	if source != nil {
		release = fmt.Sprintf("%s/%s release %s", source.Owner, source.Repo, tag)
		prefix := fmt.Sprintf("%s-%s-%s", source.Owner, source.Repo, tag)
		match = filepath.Base(dir) == prefix || strings.HasPrefix(filepath.Base(dir), prefix+"-")
	}
	parent := filepath.Dir(dir)
	if !match || filepath.Clean(dir) != dir || parent != acc.Home && parent != s.Paths.releases(name) {
		return "", "", fmt.Errorf("the unit does not run %s", release)
	}
	if !runsAs(unit, acc) {
		return "", "", fmt.Errorf("the unit does not run as user %s", name)
	}
	if !s.ownedDir(dir, acc) {
		return "", "", fmt.Errorf("release directory %s is missing or not owned by %s", dir, name)
	}
	return tag, dir, nil
}
