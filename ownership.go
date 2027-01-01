package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// claim names the app that owns a resource and what the resource is to it.
type claim struct {
	App, Service, Role string
}

func (c claim) String() string {
	return fmt.Sprintf("the %s of app %s (service %s), managed by instllr sync", c.Role, c.App, c.Service)
}

// ownership maps units, users and nginx files to the managed app they belong
// to. It is built from all state records, including those of apps that are no
// longer assigned to this host.
type ownership map[string]claim

func unitKey(name string) string { return "unit " + name }

func (s *System) ownership(records map[string]*Record) (ownership, error) {
	owned := ownership{}
	var errs []error
	for _, id := range sortedKeys(records) {
		r := records[id]
		add := func(key, role string) {
			c := claim{App: id, Service: r.Service, Role: role}
			if other, ok := owned[key]; ok && other.App != id {
				errs = append(errs, fmt.Errorf("state records contradict each other: %s is %s, and also %s", key, other, c))
			}
			owned[key] = c
		}
		add("user "+r.Service, "service account")
		for _, u := range r.Units {
			role := "worker"
			if u.Name == r.Service {
				role = "main unit"
			}
			add(unitKey(u.Name), role)
		}
		if r.Host != "" {
			keys, err := s.nginxKeys(r.Host)
			if err != nil {
				return nil, err
			}
			for _, key := range keys {
				add(key, "nginx configuration")
			}
		}
	}
	return owned, errors.Join(errs...)
}

// resources lists what a service occupies. units includes the main unit.
func (s *System) resources(service string, units []string, host string) ([]string, error) {
	var keys []string
	for _, u := range units {
		keys = append(keys, unitKey(u))
	}
	keys = append(keys, "user "+service)
	if host == "" {
		return keys, nil
	}
	nginx, err := s.nginxKeys(host)
	return append(keys, nginx...), err
}

// conflict reports the first resource that belongs to an app other than app.
func (o ownership) conflict(app string, keys []string) error {
	for _, key := range keys {
		if c, ok := o[key]; ok && c.App != app {
			return fmt.Errorf("%s is %s", key, c)
		}
	}
	return nil
}

// nginxKeys identifies both the file in sites-enabled and, if that is a link,
// the file that writing through it would change.
func (s *System) nginxKeys(host string) ([]string, error) {
	path := canonicalDir(s.Paths.nginx(host))
	target, err := s.nginxTarget(host)
	if err != nil {
		return nil, err
	}
	keys := []string{"nginx file " + path}
	if target != path {
		keys = append(keys, "nginx file "+target)
	}
	return keys, nil
}

// nginxTarget follows links, because sites-enabled may point to
// sites-available. Neither the links nor the file need to exist.
func (s *System) nginxTarget(host string) (string, error) {
	path := canonicalDir(s.Paths.nginx(host))
	for range 40 {
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) || err == nil && info.Mode()&fs.ModeSymlink == 0 {
			return path, nil
		}
		if err != nil {
			return "", err
		}
		target, err := os.Readlink(path)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(path), target)
		}
		path = canonicalDir(target)
	}
	return "", fmt.Errorf("too many links at %s", s.Paths.nginx(host))
}

func canonicalDir(path string) string {
	if dir, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
		return filepath.Join(dir, filepath.Base(path))
	}
	return path
}
