package telosd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNormalizeConfigDefaults(t *testing.T) {
	cfg, err := NormalizeConfig(Config{
		Auth: AuthConfig{Token: "operator-token"},
	})
	if err != nil {
		t.Fatalf("NormalizeConfig: %v", err)
	}
	if cfg.Root != "/telos-state" {
		t.Fatalf("root: got %q", cfg.Root)
	}
	if cfg.Server.Listen != "0.0.0.0:8000" {
		t.Fatalf("listen: got %q", cfg.Server.Listen)
	}
}

func TestNormalizeConfigAcceptsCompactShape(t *testing.T) {
	cfg, err := NormalizeConfig(Config{Token: "operator-token"})
	if err != nil {
		t.Fatalf("NormalizeConfig: %v", err)
	}
	if cfg.Auth.Token != "operator-token" {
		t.Fatalf("auth.token: got %q", cfg.Auth.Token)
	}
}

func TestNormalizeConfigReadsTokenFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("operator-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := NormalizeConfig(Config{TokenFile: path})
	if err != nil {
		t.Fatalf("NormalizeConfig: %v", err)
	}
	if cfg.Auth.Token != "operator-token" {
		t.Fatalf("auth.token: got %q", cfg.Auth.Token)
	}
}

func TestNormalizeConfigRequiresBearerToken(t *testing.T) {
	t.Setenv("TELOS_API_TOKEN", "")
	_, err := NormalizeConfig(Config{})
	if err == nil {
		t.Fatal("expected missing bearer token error")
	}
	if err.Error() != "auth.token is required for bearer auth" {
		t.Fatalf("error: got %q", err)
	}
}

// The fixture keeps the retired mode, transport, and auth.type keys: configs
// written before telosd became Cloud-only must still load.
func TestLoadConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "telosd.yaml")
	if err := os.WriteFile(path, []byte(`kind: telosd.config.v1
mode: cloud
root: /state
server:
  transport: http
  listen: 127.0.0.1:9000
auth:
  type: bearer
  token: test-token
`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Root != "/state" || cfg.Server.Listen != "127.0.0.1:9000" {
		t.Fatalf("unexpected config: %+v", cfg)
	}
	if cfg.Auth.Token != "test-token" {
		t.Fatalf("auth token: got %q", cfg.Auth.Token)
	}
}

func TestLoadConfigIgnoresLegacyWorkerShape(t *testing.T) {
	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenPath, []byte("test-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "telosd.yaml")
	if err := os.WriteFile(path, []byte(`kind: telosd.config.v1
mode: cloud
token_file: `+tokenPath+`
worker:
  substrate: legacy
runtime:
  artifact_base_url: https://example.invalid/releases
  artifact_version: legacy
  mount_path: /legacy
legacy_worker:
  image: registry/telos-agent@sha256:abc123
  pull_secret: registry-pull
`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Auth.Token != "test-token" {
		t.Fatalf("auth token: got %q", cfg.Auth.Token)
	}
}

func TestBootstrapUsesTheInferenceContractAndASeparateToken(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "config")
	token := filepath.Join(directory, "token")
	if err := os.WriteFile(token, []byte("operator"), 0600); err != nil {
		t.Fatal(err)
	}
	raw := `kind: telosd.config.v1
auth:
  token_file: ` + token + `
bootstrap:
  id: g_example
  name: example
  package_root: /packages
  package_digest: sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
  bundle_base_url: https://packages.example/api/packages
  skills: ["review@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb*"]
  inference:
    model: example/test
    thinking: medium
    model_definition: {"id":"test","input":["text","image"]}
`
	load := func(s string) (Config, error) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
		return LoadConfig(path)
	}
	cfg, err := load(raw)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Auth.Token != "operator" || cfg.Bootstrap.Inference.Model != "example/test" || !strings.Contains(string(cfg.Bootstrap.Inference.ModelDefinition), `"image"`) {
		t.Fatal("incomplete bootstrap")
	}
	for before, after := range map[string]string{
		"g_example":                "../other",
		"https://packages.example": "https://user:secret@packages.example",
		"review@":                  "Bad name@",
		"example/test":             "badmodel",
		"token_file:":              "token:",
		"id: g_example":            "sid: g_example",
		`"id":"test"`:              `"id":"different"`,
	} {
		if _, err := load(strings.Replace(raw, before, after, 1)); err == nil {
			t.Errorf("accepted invalid %s", before)
		}
	}
	t.Setenv("TELOS_API_TOKEN", "unrelated")
	if err := os.WriteFile(token, []byte("  "), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := load(raw); err == nil {
		t.Fatal("used ambient credentials for an empty bootstrap token")
	}
}
