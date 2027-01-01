package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Tools are looked up here only, never in the caller's PATH.
const trustedPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

const (
	defaultCmdTimeout = 5 * time.Minute
	defaultMaxOutput  = 8 << 20
)

// Cmd describes one subprocess. Arguments are always passed as an array and the
// environment is never inherited from the instllr process.
type Cmd struct {
	Name      string // tool looked up in trustedPath, or an absolute path
	Args      []string
	Env       []string // complete environment; nil means PATH and LC_ALL only
	Dir       string
	Stdin     []byte
	Live      io.Writer // when set, receives stdout and stderr as they arrive
	User      *Account  // when set, run without root privileges as this account
	Timeout   time.Duration
	MaxOutput int64
	Sensitive bool // never include the tool's own output in errors
}

type Runner interface {
	Run(ctx context.Context, c Cmd) ([]byte, error)
}

// ExitError reports a tool that ran and failed.
type ExitError struct {
	Tool   string
	Code   int
	Detail string
}

func (e *ExitError) Error() string {
	if e.Detail == "" {
		return fmt.Sprintf("%s failed (exit %d)", e.Tool, e.Code)
	}
	return fmt.Sprintf("%s failed (exit %d): %s", e.Tool, e.Code, e.Detail)
}

func exitCode(err error) int {
	var e *ExitError
	if errors.As(err, &e) {
		return e.Code
	}
	return -1
}

var errOutputLimit = errors.New("output limit exceeded")

type boundedBuffer struct {
	buf   bytes.Buffer
	limit int64
	drop  bool // silently truncate instead of failing
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - int64(b.buf.Len()); int64(len(p)) > room {
		if !b.drop {
			return 0, errOutputLimit
		}
		b.buf.Write(p[:max(room, 0)])
		return len(p), nil
	}
	return b.buf.Write(p)
}

// lookPath finds an executable without running anything.
func lookPath(name string, path string) (string, error) {
	if filepath.IsAbs(name) {
		path, name = filepath.Dir(name), filepath.Base(name)
	}
	if name == "" || strings.ContainsRune(name, '/') {
		return "", fmt.Errorf("invalid executable name %q", name)
	}
	for _, dir := range filepath.SplitList(path) {
		if !filepath.IsAbs(dir) {
			continue
		}
		p := filepath.Join(dir, name)
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s not found in %s", name, path)
}

type execRunner struct{}

func (execRunner) Run(ctx context.Context, c Cmd) ([]byte, error) {
	tool := filepath.Base(c.Name)
	path, err := lookPath(c.Name, trustedPath)
	if err != nil {
		return nil, err
	}
	timeout := c.Timeout
	if timeout == 0 {
		timeout = defaultCmdTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, path, c.Args...)
	cmd.Dir = c.Dir
	cmd.Env = c.Env
	if cmd.Env == nil {
		cmd.Env = []string{"PATH=" + trustedPath, "LC_ALL=C.UTF-8"}
	}
	if c.Stdin != nil {
		cmd.Stdin = bytes.NewReader(c.Stdin)
	}
	// A new session has no controlling terminal: nothing can prompt, and the
	// whole group can be killed on timeout.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if c.User != nil {
		if c.User.UID == 0 {
			return nil, fmt.Errorf("refusing to run %s as root", tool)
		}
		if os.Geteuid() == 0 {
			gid := uint32(c.User.GID)
			cmd.SysProcAttr.Credential = &syscall.Credential{Uid: uint32(c.User.UID), Gid: gid, Groups: []uint32{gid}}
		} else if c.User.UID != os.Geteuid() {
			return nil, fmt.Errorf("running %s as uid %d requires root", tool, c.User.UID)
		}
	}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second

	limit := c.MaxOutput
	if limit == 0 {
		limit = defaultMaxOutput
	}
	stdout := &boundedBuffer{limit: limit}
	stderr := &boundedBuffer{limit: 4096, drop: true}
	if c.Live != nil {
		cmd.Stdout, cmd.Stderr = c.Live, c.Live
	} else {
		cmd.Stdout, cmd.Stderr = stdout, stderr
	}

	err = cmd.Run()
	if err == nil {
		return stdout.buf.Bytes(), nil
	}
	if ctx.Err() != nil {
		return nil, fmt.Errorf("%s: %w", tool, context.Cause(ctx))
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		e := &ExitError{Tool: tool, Code: exit.ExitCode()}
		if !c.Sensitive {
			e.Detail = strings.TrimSpace(stderr.buf.String())
		}
		return nil, e
	}
	return nil, fmt.Errorf("%s: %w", tool, err)
}
