package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const minSystemd = 250 // first release with LoadCredentialEncrypted=

// doctor runs read-only checks and reports all of them.
func (s *System) doctor(ctx context.Context, config string) error {
	failed := 0
	check := func(what string, detail string, err error) bool {
		if err != nil {
			failed++
			s.printf("FAIL  %s: %v\n", what, err)
			return false
		}
		s.printf("ok    %s%s\n", what, detail)
		return true
	}

	check("running as root", "", s.requireOwner())
	for _, t := range []string{"git", "ssh", "sops", "systemctl", "systemd-creds", "systemd-analyze", "useradd", "getent"} {
		p, err := lookPath(t, trustedPath)
		check("tool "+t, " ("+p+")", err)
	}
	if p, err := lookPath("nginx", trustedPath); err != nil {
		s.printf("warn  tool nginx: not found; only hostless services can be deployed\n")
	} else {
		s.printf("ok    tool nginx (%s)\n", p)
	}
	v, err := s.systemdVersion(ctx)
	check("systemd manager supports encrypted credentials", fmt.Sprintf(" (version %d)", v), err)
	if err := s.checkHostKey(); check("host encryption key", "", err) {
		probe := []byte("instllr probe \x00\n")
		_, err := s.sealCredential(ctx, "instllr-probe", probe)
		check("host-key encryption round trip", "", err)
	}

	b, err := s.loadBootstrap(config)
	if check("bootstrap config "+config, "", err) {
		if check("private key files", "", s.checkKeys(b)) {
			_, err := s.git(ctx, b, "ls-remote", "--exit-code", "--heads", "--", b.Repo, "refs/heads/"+b.Branch)
			if exitCode(err) == 2 {
				err = fmt.Errorf("branch %s does not exist", b.Branch)
			}
			check("infra repository access", "", err)
		}
		if b.NodePath != "" {
			info, err := os.Stat(b.NodePath)
			if err == nil && !info.IsDir() {
				err = errors.New("not a directory")
			}
			check("node path "+b.NodePath, "", err)
		}
	}
	check("GitHub API access", "", s.checkGitHub(ctx))

	records, err := s.loadRecords()
	if err == nil {
		_, err = s.ownership(records)
	}
	check("state records", "", err)
	for _, id := range sortedKeys(records) {
		r := records[id]
		_, _, err := s.checkAccount(ctx, r.Service, true, s.recordedIdentity(r))
		check("service account of "+id, "", err)
	}
	if exists(s.pendingDir()) {
		s.printf("warn  an interrupted sync is pending and will be rolled back by the next sync\n")
	}
	if failed > 0 {
		return fmt.Errorf("%d checks failed", failed)
	}
	return nil
}

var versionRe = regexp.MustCompile(`^[0-9]+`)

// systemdVersion asks the running manager, which may be older than its tools.
func (s *System) systemdVersion(ctx context.Context) (int, error) {
	out, err := s.do(ctx, "systemctl", "show", "--property=Version", "--value")
	if err != nil {
		return 0, err
	}
	v, err := strconv.Atoi(versionRe.FindString(strings.TrimSpace(string(bytes.TrimSpace(out)))))
	if err != nil {
		return 0, errors.New("unknown systemd version")
	}
	if v < minSystemd {
		return v, fmt.Errorf("systemd %d is too old, %d or newer is required", v, minSystemd)
	}
	return v, nil
}

func (s *System) checkGitHub(ctx context.Context) error {
	cfg, err := s.loadInstllrConfig()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := s.ghGet(ctx, cfg, s.API+"/rate_limit", "application/vnd.github+json")
	if err != nil {
		return err
	}
	return res.Body.Close()
}
