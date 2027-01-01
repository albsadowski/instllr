package main

import (
	"strings"
	"testing"
)

func TestCommandDispatch(t *testing.T) {
	t.Parallel()
	cases := []struct {
		args []string
		want string
	}{
		{nil, "one or two arguments expected"},
		{[]string{"frobnicate"}, "invalid command: frobnicate"},
		{[]string{"install", "a/b", "c"}, "one or two arguments expected"},
		{[]string{"--host", "h.example", "install", "a/b"}, "invalid upstream port: 0"},
		{[]string{"--port", "1", "install", "a/b"}, "both host and name are empty"},
		{[]string{"--port", "1", "--name", "x", "install", "a"}, "invalid argument: a"},
		{[]string{"--port", "1", "--name", "x", "install", "a/b:c:d"}, "invalid argument: a/b:c:d"},
		{[]string{"--port", "1", "--name", "x", "install", "a/b"}, "404"},
		{[]string{"--port", "1", "--name", "x", "INSTALL", "a/b:v1"}, "404"},
		{[]string{"--host", "h.example", "sync"}, "--host does not apply to sync"},
		{[]string{"plan", "extra"}, `unexpected argument "extra"`},
		{[]string{"sync", "--config", "/nonexistent"}, "bootstrap config"},
		{[]string{"plan", "--config", "/nonexistent"}, "bootstrap config"},
		{[]string{"doctor", "--config", "/nonexistent"}, "checks failed"},
	}
	for _, c := range cases {
		f := newFixture(t)
		if err := f.run(c.args...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: error = %v, want %q", c.args, err, c.want)
		}
		if len(f.host.calls) > 0 {
			t.Errorf("%q ran %q", c.args, f.host.calls)
		}
	}
}

func TestUnquoteEnv(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		`A=b`: `A=b`, `A="b c"`: `A=b c`, `A='b "c"'`: `A=b "c"`, `"A=b c"`: `A=b c`, `A="a\"b\\c"`: `A=a"b\c`, `A="b`: `A="b`, `A=b"c"`: `A=b"c"`, `A=`: `A=`,
	} {
		if got := unquoteEnv(in); got != want {
			t.Errorf("unquoteEnv(%s) = %s, want %s", in, got, want)
		}
	}
}

func TestDeclarativeCommandsThroughCLI(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.release("acme/job", "v1", `{"run":["{WD}/job"]}`)
	f.commit(map[string]string{"hosts/vps-01.yaml": "apps: [job]\n", "apps/job/deployment.yaml": "source: acme/job\nversion: latest\nname: job\n"})
	f.must(f.run("plan", "--config", f.config))
	if exists(f.sys.Paths.unit("job")) {
		t.Fatal("plan deployed the app")
	}
	f.must(f.run("sync", "--config", f.config))
	if f.host.unit("job").active != "active" {
		t.Error("sync did not deploy the app")
	}
	if err := f.run("sync", "--config", f.config, "--adopt", "other"); err == nil || !strings.Contains(err.Error(), "cannot adopt other") {
		t.Errorf("error = %v", err)
	}
}
