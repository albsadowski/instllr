package main

import (
	"bytes"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"text/template"
	"unicode"
	"unicode/utf8"
)

var (
	serviceNameRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
	envNameRe     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	secretIDRe    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	plainWordRe   = regexp.MustCompile(`^[A-Za-z0-9_@+=:,./-]+$`)
)

// validateServiceName accepts names that are safe as a user, a unit name and a
// single path component.
func validateServiceName(name string) error {
	if !serviceNameRe.MatchString(name) || len(name) > 128 || strings.Contains(name, "..") ||
		strings.HasSuffix(name, ".") || strings.HasSuffix(name, ".service") ||
		strings.Trim(name, "0123456789") == "" {
		return fmt.Errorf("invalid service name %q", name)
	}
	return nil
}

func validateText(what string, s string) error {
	if !utf8.ValidString(s) {
		return fmt.Errorf("%s is not valid UTF-8", what)
	}
	if strings.ContainsFunc(s, unicode.IsControl) {
		return fmt.Errorf("%s contains a control character", what)
	}
	return nil
}

// validateEnv checks KEY=VALUE assignments and never echoes a value.
func validateEnv(env []string) error {
	seen := map[string]bool{}
	for i, e := range env {
		key, value, ok := strings.Cut(e, "=")
		if !ok || !envNameRe.MatchString(key) {
			return fmt.Errorf("env entry %d is not a valid KEY=VALUE assignment", i+1)
		}
		if key == "CREDENTIALS_DIRECTORY" {
			return fmt.Errorf("env %s is reserved by systemd", key)
		}
		if seen[key] {
			return fmt.Errorf("env %s is assigned twice", key)
		}
		seen[key] = true
		if err := validateText("env "+key, value); err != nil {
			return err
		}
	}
	return nil
}

var unitEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`)

// unitWord renders s as exactly one systemd word.
func unitWord(s string) string {
	if plainWordRe.MatchString(s) {
		return s
	}
	return `"` + unitEscaper.Replace(s) + `"`
}

func execLine(argv []string) (string, error) {
	if len(argv) == 0 || argv[0] == "" {
		return "", fmt.Errorf("empty run command")
	}
	// systemd gives these characters a meaning in the executable position that
	// quoting does not remove.
	if strings.ContainsAny(argv[0][:1], "@-:+!|") || strings.ContainsAny(argv[0], `$"'\`) {
		return "", fmt.Errorf("unsupported executable %q", argv[0])
	}
	if strings.Contains(argv[0], "/") && !filepath.IsAbs(argv[0]) {
		return "", fmt.Errorf("executable %q must be a name or an absolute path; use {WD} for files in the release", argv[0])
	}
	words := make([]string, len(argv))
	for i, a := range argv {
		if err := validateText(fmt.Sprintf("run argument %d", i), a); err != nil {
			return "", err
		}
		words[i] = strings.ReplaceAll(unitWord(a), "$", "$$")
	}
	return strings.Join(words, " "), nil
}

// UnitSpec is everything that determines the contents of one unit file.
type UnitSpec struct {
	Name       string
	Run        []string
	Deps       map[string]string // manifest dependency -> resolved path
	Env        []string
	WorkingDir string
	Account    Account
	Secrets    map[string]string // credential ID -> encrypted file
}

func renderUnit(u UnitSpec) ([]byte, error) {
	if err := validateServiceName(u.Name); err != nil {
		return nil, err
	}
	if err := validateEnv(u.Env); err != nil {
		return nil, err
	}
	if len(u.Run) == 0 {
		return nil, fmt.Errorf("empty run command")
	}
	run := slices.Clone(u.Run)
	if path, ok := u.Deps[run[0]]; ok {
		run[0] = path
	}
	for i := range run {
		run[i] = strings.ReplaceAll(run[i], "{WD}", u.WorkingDir)
	}
	exec, err := execLine(run)
	if err != nil {
		return nil, err
	}
	if err := validateText("working directory", u.WorkingDir); err != nil {
		return nil, err
	}

	env := make([]string, len(u.Env))
	for i, e := range u.Env {
		env[i] = unitWord(e)
	}
	var creds []string
	for id, path := range u.Secrets {
		if !secretIDRe.MatchString(id) || !plainWordRe.MatchString(path) {
			return nil, fmt.Errorf("invalid credential %q", id)
		}
		creds = append(creds, id+":"+path)
	}
	slices.Sort(creds)

	t, err := template.ParseFS(templates, "templates/service.template")
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	err = t.Execute(&buf, struct {
		AppName     string
		ExecStart   string
		Env         []string
		Credentials []string
		WorkingDir  string
		Uid         int
		Gid         int
	}{u.Name, exec, env, creds, strings.ReplaceAll(u.WorkingDir, "%", "%%"), u.Account.UID, u.Account.GID})
	return buf.Bytes(), err
}
