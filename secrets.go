package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

const (
	maxSecretsFile     = 4 << 20
	maxCredentialBytes = 1 << 20 // systemd's limit, per credential and per unit
)

var sopsValueRe = regexp.MustCompile(`^ENC\[AES256_GCM,data:[A-Za-z0-9+/=]+,iv:[A-Za-z0-9+/=]+,tag:[A-Za-z0-9+/=]+,type:str\]$`)

// SOPS metadata that may be present with a value. Anything else that is not
// empty, such as another key service, makes the file unsupported.
var sopsMetadata = []string{"age", "lastmodified", "mac", "version", "unencrypted_suffix", "mac_only_encrypted"}

// checkSopsFile verifies without any key that a file is a flat map whose every
// value is encrypted by SOPS for age recipients. Errors never quote contents.
func checkSopsFile(blob []byte) error {
	if len(blob) > maxSecretsFile {
		return fmt.Errorf("larger than %d bytes", maxSecretsFile)
	}
	var doc yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(blob))
	if err := dec.Decode(&doc); err != nil || len(doc.Content) != 1 {
		return errors.New("not a valid YAML document")
	}
	if err := dec.Decode(&yaml.Node{}); err != io.EOF {
		return errors.New("must contain exactly one YAML document")
	}
	top := doc.Content[0]
	if top.Kind != yaml.MappingNode {
		return errors.New("must be a flat map encrypted with SOPS")
	}
	var meta *yaml.Node
	seen := map[string]bool{}
	for i := 0; i+1 < len(top.Content); i += 2 {
		k, v := top.Content[i], top.Content[i+1]
		if k.Kind != yaml.ScalarNode || seen[k.Value] {
			return errors.New("contains an invalid or duplicate key")
		}
		seen[k.Value] = true
		if k.Value == "sops" {
			meta = v
			continue
		}
		if !secretIDRe.MatchString(k.Value) {
			return errors.New("contains a key that is not a simple identifier")
		}
		if v.Kind != yaml.ScalarNode || !sopsValueRe.MatchString(v.Value) {
			return fmt.Errorf("%s is not an encrypted, non-empty string", k.Value)
		}
	}
	if meta == nil || meta.Kind != yaml.MappingNode {
		return errors.New("has no SOPS metadata; encrypt it with sops before committing")
	}
	age, mac := false, false
	for i := 0; i+1 < len(meta.Content); i += 2 {
		k, v := meta.Content[i].Value, meta.Content[i+1]
		empty := v.Tag == "!!null" || v.Kind == yaml.SequenceNode && len(v.Content) == 0 || v.Kind == yaml.ScalarNode && v.Value == ""
		if !slices.Contains(sopsMetadata, k) && !empty {
			return fmt.Errorf("uses unsupported SOPS metadata %q; only age recipients are supported", k)
		}
		age = age || k == "age" && v.Kind == yaml.SequenceNode && !empty
		mac = mac || k == "mac" && sopsValueRe.MatchString(v.Value)
	}
	if !age || !mac {
		return errors.New("has no age recipient or no integrity code")
	}
	return nil
}

// decryptSops returns the decrypted values, held in memory only.
func (s *System) decryptSops(ctx context.Context, blob []byte, ageKeyFile string) (map[string]string, error) {
	if err := checkSopsFile(blob); err != nil {
		return nil, err
	}
	home := s.Paths.state("empty")
	if err := s.ensurePrivateDir(home); err != nil {
		return nil, err
	}
	out, err := s.Run.Run(ctx, Cmd{
		Name:  "sops",
		Args:  []string{"--decrypt", "--input-type", "yaml", "--output-type", "json", "/dev/stdin"},
		Stdin: blob,
		Dir:   home,
		// HOME is empty so that no other identity can be picked up.
		Env:       []string{"PATH=" + trustedPath, "HOME=" + home, "XDG_CONFIG_HOME=" + home, "SOPS_AGE_KEY_FILE=" + ageKeyFile},
		MaxOutput: maxSecretsFile,
		Sensitive: true,
	})
	switch exitCode(err) {
	case 51, 52:
		return nil, errors.New("SOPS integrity verification failed")
	case 128:
		return nil, errors.New("this host's age identity cannot decrypt the file; add its recipient and run sops updatekeys")
	}
	if err != nil {
		return nil, fmt.Errorf("SOPS could not decrypt the file: %w", err)
	}
	return parseSecretValues(out)
}

func parseSecretValues(data []byte) (map[string]string, error) {
	bad := errors.New("decrypted data is not a flat map of strings")
	dec := json.NewDecoder(bytes.NewReader(data))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, bad
	}
	values := map[string]string{}
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			return nil, bad
		}
		v, err := dec.Token()
		if err != nil {
			return nil, bad
		}
		key, ok1 := k.(string)
		value, ok2 := v.(string)
		if _, dup := values[key]; !ok1 || !ok2 || dup {
			return nil, bad
		}
		values[key] = value
	}
	if _, err := dec.Token(); err != nil {
		return nil, bad
	}
	return values, nil
}

// unitSecrets picks the values one unit declares.
func unitSecrets(values map[string]string, ids []string) (map[string][]byte, error) {
	out := map[string][]byte{}
	var missing []string
	total := 0
	for _, id := range ids {
		v, ok := values[id]
		if !ok || v == "" {
			missing = append(missing, id)
			continue
		}
		out[id] = []byte(v)
		total += len(id) + len(v)
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("missing required secrets: %s", strings.Join(missing, ", "))
	}
	if total > maxCredentialBytes {
		return nil, fmt.Errorf("secrets of one unit exceed %d bytes", maxCredentialBytes)
	}
	return out, nil
}

// checkHostKey refuses to let systemd-creds generate a key implicitly.
func (s *System) checkHostKey() error {
	if !exists(s.Paths.hostKey()) {
		return fmt.Errorf("host encryption key %s does not exist; run `systemd-creds setup` once", s.Paths.hostKey())
	}
	return nil
}

// sealCredential encrypts exact bytes for this host and proves the round trip.
func (s *System) sealCredential(ctx context.Context, id string, value []byte) ([]byte, error) {
	if err := s.checkHostKey(); err != nil {
		return nil, err
	}
	blob, err := s.Run.Run(ctx, Cmd{
		Name: "systemd-creds", Args: []string{"encrypt", "--with-key=host", "--name=" + id, "-", "-"},
		Stdin: value, Sensitive: true,
	})
	if err != nil {
		return nil, err
	}
	back, err := s.openCredential(ctx, id, blob)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(back, value) {
		return nil, fmt.Errorf("credential %s did not survive encryption", id)
	}
	return blob, nil
}

// openCredential decrypts in memory. It fails if the blob was made for another
// credential name or another host.
func (s *System) openCredential(ctx context.Context, id string, blob []byte) ([]byte, error) {
	out, err := s.Run.Run(ctx, Cmd{
		Name: "systemd-creds", Args: []string{"decrypt", "--newline=no", "--name=" + id, "-", "-"},
		Stdin: blob, Sensitive: true,
	})
	if err != nil {
		return nil, fmt.Errorf("decrypting credential %s: %w", id, err)
	}
	return out, nil
}
