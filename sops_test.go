package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// realTool finds sops and age in PATH or in INSTLLR_TEST_TOOLS.
func realTool(t *testing.T, name string) string {
	t.Helper()
	if dir := os.Getenv("INSTLLR_TEST_TOOLS"); dir != "" {
		return filepath.Join(dir, name)
	}
	p, err := exec.LookPath(name)
	if err != nil {
		t.Skipf("%s is not installed", name)
	}
	return p
}

// TestRealSops runs the whole flow against real SOPS files and ephemeral keys.
func TestRealSops(t *testing.T) {
	t.Parallel()
	sops, keygen := realTool(t, "sops"), realTool(t, "age-keygen")
	f := newFixture(t)
	f.host.realSops = sops
	keys := t.TempDir()
	identity := func(name string) (string, string) {
		path := filepath.Join(keys, name)
		if out, err := exec.Command(keygen, "-o", path).CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		pub, err := exec.Command(keygen, "-y", path).Output()
		f.must(err)
		return path, strings.TrimSpace(string(pub))
	}
	hostKey, hostPub := identity("host")
	operatorKey, operatorPub := identity("operator")
	data, err := os.ReadFile(hostKey)
	f.must(err)
	f.write(f.sys.Paths.at("etc/instllr/age"), string(data), 0600)

	encrypt := func(recipients, plain string, extra ...string) string {
		file := filepath.Join(keys, "plain.yaml")
		f.write(file, plain, 0600)
		out, err := exec.Command(sops, append([]string{"--encrypt", "--age", recipients}, append(extra, file)...)...).Output()
		f.must(err)
		return string(out)
	}
	plain := "DATABASE_PASSWORD: \" pa\\\"ss=100%$x\\\\żółć\\n\"\nMAIL_TOKEN: |\n  line one  \n  line: two\n\n"
	file := encrypt(hostPub+","+operatorPub, plain)
	f.release("acme/api", "v1.0.0", apiManifest)
	f.commit(map[string]string{"hosts/vps-01.yaml": "apps: [api]\n", "apps/api/deployment.yaml": apiDeployment, "apps/api/secrets.enc.yaml": file})
	f.mustSync()
	if got := f.host.unit("api.example.com").creds["DATABASE_PASSWORD"]; got != dbPassword {
		t.Errorf("credential = %q, want %q", got, dbPassword)
	}
	if got := f.host.unit("mail-api.example.com").creds["MAIL_TOKEN"]; got != "line one  \nline: two\n" {
		t.Errorf("credential = %q", got)
	}

	// Recipient-only change: new ciphertext, same values.
	before := f.snapshot()
	f.commit(map[string]string{"apps/api/secrets.enc.yaml": encrypt(hostPub, plain)})
	f.mustSync()
	f.unchanged(before)

	line := func(s, key string) string {
		for _, l := range strings.Split(s, "\n") {
			if strings.HasPrefix(strings.TrimSpace(l), key+":") {
				return l
			}
		}
		t.Fatalf("no %s", key)
		return ""
	}
	other := encrypt(hostPub, "DATABASE_PASSWORD: a\nMAIL_TOKEN: b\n")
	for name, c := range map[string]struct{ file, want string }{
		"wrong identity": {encrypt(operatorPub, plain), "age identity cannot decrypt"},
		"bad MAC":        {strings.Replace(file, line(file, "mac"), line(other, "mac"), 1), "SOPS"},
		"removed value":  {strings.Replace(file, line(file, "DATABASE_PASSWORD")+"\n", "", 1), "integrity verification failed"},
		"swapped value":  {strings.Replace(file, line(file, "MAIL_TOKEN"), strings.Replace(line(file, "DATABASE_PASSWORD"), "DATABASE_PASSWORD", "MAIL_TOKEN", 1), 1), "SOPS"},
		"partly clear":   {encrypt(hostPub, plain, "--encrypted-regex", "^DATABASE"), "is not an encrypted"},
		"numeric value":  {encrypt(hostPub, plain+"PIN: 1234\n"), "PIN is not an encrypted"},
	} {
		f.commit(map[string]string{"apps/api/secrets.enc.yaml": c.file})
		if err := f.sync(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error = %v, want %q", name, err, c.want)
		}
		f.unchanged(before)
	}
	_ = operatorKey
}
