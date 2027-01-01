package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := "testdata/" + name
	if os.Getenv("UPDATE_GOLDEN") != "" {
		if err := os.WriteFile(path, got, 0644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Errorf("%s differs, got:\n%s", path, got)
	}
}

func TestUnitGolden(t *testing.T) {
	t.Parallel()
	acc := Account{UID: 998, GID: 997}
	plain, err := renderUnit(UnitSpec{Name: "api.example.com", Run: []string{"node", "main.js", "--dir={WD}/data"}, Deps: map[string]string{"node": "/opt/node/bin/node"},
		Env: []string{"NODE_ENV=production", "URL=http://localhost:80/?a=b"}, WorkingDir: "/home/api.example.com/o-r-v1", Account: acc})
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "plain.service", plain)
	full, err := renderUnit(UnitSpec{Name: "api.example.com", Run: []string{"{WD}/my app", "$HOME", "50%", `a "b" \c`, ";", "", "it's", "żółć"},
		Env:        []string{`A=say "hi"`, "B=100%h", `C=back\slash $HOME`, "D=", "E='single'"},
		WorkingDir: "/opt/x", Account: acc, Secrets: map[string]string{"Z_TOKEN": "/c/Z_TOKEN", "A_KEY": "/c/A_KEY"}})
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "escaped.service", full)
}

func TestProxyGolden(t *testing.T) {
	t.Parallel()
	conf, err := renderProxyTemplate("api.example.com", []string{"example.com", "*.example.com"}, "127.0.0.1", 8080, true)
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "nginx.conf", conf)
}

func TestUnitRejectsUnsupportedInput(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		u    UnitSpec
	}{
		{"newline in argument", UnitSpec{Run: []string{"/a", "b\nExecStartPre=/evil"}}},
		{"newline in env", UnitSpec{Run: []string{"/a"}, Env: []string{"A=b\nUser=0"}}},
		{"invalid UTF-8", UnitSpec{Run: []string{"/a"}, Env: []string{"A=\xff"}}},
		{"env name", UnitSpec{Run: []string{"/a"}, Env: []string{"A B=c"}}},
		{"duplicate env", UnitSpec{Run: []string{"/a"}, Env: []string{"A=1", "A=2"}}},
		{"reserved env", UnitSpec{Run: []string{"/a"}, Env: []string{"CREDENTIALS_DIRECTORY=/x"}}},
		{"privileged prefix", UnitSpec{Run: []string{"+/a"}}},
		{"variable executable", UnitSpec{Run: []string{"$SHELL"}}},
		{"relative executable", UnitSpec{Run: []string{"bin/app"}}},
		{"credential ID", UnitSpec{Run: []string{"/a"}, Secrets: map[string]string{"A:B": "/c"}}},
		{"credential path", UnitSpec{Run: []string{"/a"}, Secrets: map[string]string{"A": "/c d"}}},
	}
	for _, c := range cases {
		c.u.Name, c.u.WorkingDir = "app", "/opt/x"
		if out, err := renderUnit(c.u); err == nil {
			t.Errorf("%s: accepted:\n%s", c.name, out)
		}
	}
	for _, name := range []string{"", "../x", "a/b", "a b", "a..b", "-a", "a.", "123", "a@b", "x.service"} {
		if validateServiceName(name) == nil {
			t.Errorf("service name %q accepted", name)
		}
	}
}

// The real parser is the reference for escaping, where it is available.
func TestUnitsParseWithSystemd(t *testing.T) {
	t.Parallel()
	analyze, err := exec.LookPath("systemd-analyze")
	if err != nil {
		t.Skip("systemd-analyze is not installed")
	}
	unit, err := renderUnit(UnitSpec{Name: "probe", Run: []string{"/bin/echo", "$HOME", "50%", `a "b" \c`, ";", ""},
		Env: []string{`A=say "hi" 100% $x`}, WorkingDir: "/", Account: Account{UID: os.Getuid(), GID: os.Getgid()}})
	if err != nil {
		t.Fatal(err)
	}
	path := t.TempDir() + "/probe.service"
	if err := os.WriteFile(path, unit, 0600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(analyze, "verify", "--man=no", "--recursive-errors=no", path).CombinedOutput()
	if strings.Contains(string(out), "probe.service:") && !strings.Contains(string(out), "syslog") || err != nil {
		t.Errorf("%v\n%s\n%s", err, out, unit)
	}
}
