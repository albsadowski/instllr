package main

import (
	"strings"
	"testing"
)

func TestCmpVersion(t *testing.T) {
	cases := []struct {
		v1, v2   string
		expected int
	}{
		{"1.0.0", "1.0.0", 0},
		{"1.0.0", "1.0.1", -1},
		{"1.0.1", "1.0.0", 1},
		{"1.10.0", "1.9.0", 1},
		{"1.9.0", "1.10.0", -1},
		{"10.0.0", "9.0.0", 1},
		{"9.0.0", "10.0.0", -1},
	}

	for _, c := range cases {
		actual, err := cmpVersion(c.v1, c.v2)
		if err != nil {
			t.Fatal(err)
		}
		if actual != c.expected {
			t.Errorf("cmpVersion(%s, %s) == %d, expected %d", c.v1, c.v2, actual, c.expected)
		}
	}
}

func TestCheckUpgrade(t *testing.T) {
	cases := []struct {
		installed, wanted string
		ok                bool
	}{
		{"", "anything", true},
		{"nightly-a", "nightly-a", true}, // identical tags are never parsed
		{"v1.0.0", "v1.0.1", true},
		{"v1.0.1", "v1.0.0", false},
		{"nightly-a", "nightly-b", false},
		{"v1.0", "v1.0.1", false},
	}
	for _, c := range cases {
		if err := checkUpgrade(c.installed, c.wanted); (err == nil) != c.ok {
			t.Errorf("checkUpgrade(%q, %q) = %v", c.installed, c.wanted, err)
		}
	}
}

func TestManifestValidation(t *testing.T) {
	cases := []struct{ name, json, want string }{
		{"valid", `{"run":["a"],"secrets":{"require":["A"]},"workers":[{"name":"w","run":["b"],"secrets":{"require":["A","B"]}}]}`, ""},
		{"no declarations", `{"run":["a"],"workers":[{"name":"w","run":["b"]}]}`, ""},
		{"no run", `{}`, "run is missing"},
		{"duplicate secret", `{"run":["a"],"secrets":{"require":["A","A"]}}`, "listed twice"},
		{"bad secret ID", `{"run":["a"],"secrets":{"require":["../x"]}}`, "invalid credential name"},
		{"worker secret ID", `{"run":["a"],"workers":[{"name":"w","run":["b"],"secrets":{"require":["A:B"]}}]}`, "invalid credential name"},
		{"overlaps env", `{"run":["a"],"env":{"require":["A"]},"workers":[{"name":"w","run":["b"],"secrets":{"require":["A"]}}]}`, "both as env and as a secret"},
		{"duplicate worker", `{"run":["a"],"workers":[{"name":"w","run":["b"]},{"name":"w","run":["c"]}]}`, "declared twice"},
		{"worker path", `{"run":["a"],"workers":[{"name":"../w","run":["b"]}]}`, "invalid service name"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := parseConf([]byte(c.json))
			if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Fatalf("error = %v, want %q", err, c.want)
			}
		})
	}
}

func TestCheckEnv(t *testing.T) {
	c := &Conf{Env: EnvConf{Require: []string{"A"}}, Secrets: SecretsConf{Require: []string{"S"}}}
	if err := c.checkEnv([]string{"A=1"}); err != nil {
		t.Error(err)
	}
	if err := c.checkEnv([]string{"AB=1"}); err == nil {
		t.Error("missing variable accepted")
	}
	if err := c.checkEnv([]string{"A=1", "S=hunter2"}); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("secret in public env: %v", err)
	}
}
