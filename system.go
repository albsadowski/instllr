package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// githubAPI is a variable only so that VM tests can link against a fixture
// server with -ldflags; there is deliberately no runtime override.
var githubAPI = "https://api.github.com"

// Paths maps the fixed host layout below an optional root used by tests.
type Paths struct{ Root string }

func (p Paths) at(elem ...string) string {
	return filepath.Join(append([]string{"/", p.Root}, elem...)...)
}

func (p Paths) unitDir() string             { return p.at("etc/systemd/system") }
func (p Paths) unit(name string) string     { return p.at("etc/systemd/system", name+".service") }
func (p Paths) nginx(host string) string    { return p.at("etc/nginx/sites-enabled", host+".conf") }
func (p Paths) certs(host string) string    { return p.at("etc/letsencrypt/live", host) }
func (p Paths) logs(host string) string     { return p.at("var/log", host) }
func (p Paths) home(name string) string     { return p.at("home", name) }
func (p Paths) marker(name string) string   { return p.at("var/local/instllr", name) }
func (p Paths) releases(name string) string { return p.at("opt/instllr/releases", name) }
func (p Paths) state(elem ...string) string {
	return p.at(append([]string{"var/lib/instllr"}, elem...)...)
}
func (p Paths) credential(unit, id string) string { return p.state("credentials", unit, id) }
func (p Paths) hostKey() string                   { return p.at("var/lib/systemd/credential.secret") }

// System carries every side effect so that commands can be tested with fakes.
type System struct {
	Paths  Paths
	Run    Runner
	HTTP   *http.Client
	API    string
	Out    io.Writer
	Getenv func(string) string
	Owner  int // uid that must own trusted files

	VerifyWindow   time.Duration // how long a unit must stay up
	VerifyInterval time.Duration
	LockWait       time.Duration

	allowLocalRepo bool                    // tests: accept a filesystem Git origin
	hook           func(step string) error // tests: failure injection
}

func defaultSystem() *System {
	return &System{
		Run: execRunner{},
		HTTP: &http.Client{Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 15 * time.Second}).DialContext,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
		}},
		API:            githubAPI,
		Out:            os.Stdout,
		Getenv:         os.Getenv,
		VerifyWindow:   5 * time.Second,
		VerifyInterval: 500 * time.Millisecond,
		LockWait:       time.Minute,
	}
}

func (s *System) printf(format string, args ...any) { fmt.Fprintf(s.Out, format, args...) }

func (s *System) step(name string) error {
	if s.hook != nil {
		return s.hook(name)
	}
	return nil
}

func (s *System) do(ctx context.Context, name string, args ...string) ([]byte, error) {
	return s.Run.Run(ctx, Cmd{Name: name, Args: args})
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// lock serialises every instllr command that reads or writes managed state. The
// kernel releases it if the process dies.
func (s *System) lock(ctx context.Context) (func(), error) {
	if err := s.ensurePrivateDir(s.Paths.state()); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(s.Paths.state("lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(s.LockWait)
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			// Unlock explicitly: a child between fork and exec may briefly hold a
			// copy of the descriptor, which would keep the lock after a close.
			return func() {
				syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				f.Close()
			}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			f.Close()
			return nil, fmt.Errorf("locking state: %w", err)
		}
		if time.Now().After(deadline) {
			f.Close()
			return nil, errors.New("another instllr run is in progress")
		}
		if err := sleep(ctx, 100*time.Millisecond); err != nil {
			f.Close()
			return nil, err
		}
	}
}

func (s *System) ensurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || s.fileOwner(info) != s.Owner {
		return fmt.Errorf("%s must be a directory owned by uid %d", dir, s.Owner)
	}
	if info.Mode().Perm() != 0700 {
		return os.Chmod(dir, 0700)
	}
	return nil
}

func (s *System) fileOwner(info fs.FileInfo) int {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return int(st.Uid)
	}
	return -1
}

// readTrusted reads a regular, root-owned file that nobody else can modify.
func (s *System) readTrusted(path string, private bool, limit int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	switch {
	case !info.Mode().IsRegular():
		return nil, fmt.Errorf("%s is not a regular file", path)
	case s.fileOwner(info) != s.Owner:
		return nil, fmt.Errorf("%s must be owned by uid %d", path, s.Owner)
	case info.Mode().Perm()&0022 != 0:
		return nil, fmt.Errorf("%s must not be writable by group or others", path)
	case private && info.Mode().Perm()&0077 != 0:
		return nil, fmt.Errorf("%s must not be accessible by group or others (chmod 600)", path)
	case info.Size() > limit:
		return nil, fmt.Errorf("%s is larger than %d bytes", path, limit)
	}
	return io.ReadAll(io.LimitReader(f, limit))
}

// readRegular returns nil when the file does not exist.
func readRegular(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return os.ReadFile(path)
}

// writeAtomic replaces path through a synced temporary file in the same
// directory. The dot prefix keeps it out of nginx and systemd directory scans.
func writeAtomic(path string, data []byte, mode fs.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".instllr-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		return err
	}
	return syncDir(dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// Account is the Unix identity an app, its workers and its install step share.
type Account struct {
	Name string
	UID  int
	GID  int
	Home string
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
	return &Account{Name: name, UID: uid, GID: gid, Home: f[5]}, nil
}

func (s *System) ensureAccount(ctx context.Context, name string) (*Account, error) {
	acc, err := s.lookupAccount(ctx, name)
	if err != nil {
		return nil, err
	}
	if acc != nil {
		s.printf("User '%s' already exists\n", name)
		return acc, nil
	}
	if _, err := s.do(ctx, "useradd", "-mrU", name); err != nil {
		return nil, fmt.Errorf("creating user %s: %w", name, err)
	}
	acc, err = s.lookupAccount(ctx, name)
	if err == nil && acc == nil {
		err = fmt.Errorf("user %s was not created", name)
	}
	return acc, err
}

func fileGroup(info fs.FileInfo) int {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return int(st.Gid)
	}
	return -1
}
