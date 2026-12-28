package telosd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/telos-org/telos/internal/sessionapi"
	"github.com/telos-org/telos/internal/spec"
	"gopkg.in/yaml.v3"
)

const ConfigKind = "telosd.config.v1"

// Config configures the telosd server inside a Telos Cloud environment. Local
// runs start telosd only as a session worker, which needs no config.
type Config struct {
	Kind      string           `yaml:"kind"`
	Root      string           `yaml:"root"`
	Token     string           `yaml:"token"`
	TokenFile string           `yaml:"token_file"`
	Server    ServerConfig     `yaml:"server"`
	Auth      AuthConfig       `yaml:"auth"`
	Bootstrap *BootstrapConfig `yaml:"bootstrap"`
}

type BootstrapConfig struct {
	Models          map[string]json.RawMessage   `json:"models,omitempty"`
	ID              string                       `json:"id"`
	Name            string                       `json:"name"`
	PackageDigest   string                       `json:"package_digest"`
	PackageRoot     string                       `json:"package_root"`
	BundleBaseURL   string                       `json:"bundle_base_url"`
	Skills          []string                     `json:"skills"`
	Inference       sessionapi.InferenceSettings `json:"inference"`
	AgentTimeoutSec *int                         `json:"agent_timeout_sec,omitempty"`
	Restore         *RestoreConfig               `json:"restore,omitempty"`
}

type RestoreConfig struct {
	ID          string `json:"id"`
	CreatedAt   string `json:"created_at"`
	SpecVersion int    `json:"spec_version"`
}

// Decode the same inference object used by the Sessions API, including raw
// provider metadata. The outer config still accepts older YAML server keys.
func (b *BootstrapConfig) UnmarshalYAML(node *yaml.Node) error {
	var value map[string]any
	if err := node.Decode(&value); err != nil {
		return err
	}
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode(b)
}

func (b *BootstrapConfig) validate() error {
	if !sessionapi.ValidControllerID(b.ID) || !regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`).MatchString(b.Name) {
		return fmt.Errorf("invalid bootstrap session identity")
	}
	if !regexp.MustCompile(`^sha256:[a-f0-9]{64}$`).MatchString(b.PackageDigest) || !filepath.IsAbs(b.PackageRoot) {
		return fmt.Errorf("invalid bootstrap package digest or directory")
	}
	u, err := url.Parse(b.BundleBaseURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("bootstrap.bundle_base_url must be an HTTPS URL")
	}
	if b.AgentTimeoutSec != nil && *b.AgentTimeoutSec < 0 {
		return fmt.Errorf("invalid bootstrap agent timeout")
	}
	if r := b.Restore; r != nil && (r.ID == "" || r.CreatedAt == "" || r.SpecVersion < 1) {
		return fmt.Errorf("incomplete bootstrap restore identity")
	}
	if _, err := spec.ParseAddedSkills(b.Skills); err != nil {
		return err
	}
	for name, definition := range b.Models {
		if len(definition) == 0 || string(definition) == "null" {
			return fmt.Errorf("missing model definition")
		}
		entry := sessionapi.InferenceSettings{Model: name, Thinking: b.Inference.Thinking, ModelDefinition: definition}
		if err := entry.ValidateInitial(); err != nil {
			return err
		}
	}
	return b.Inference.ValidateInitial()
}

type ServerConfig struct {
	Listen string `yaml:"listen"`
}

type AuthConfig struct {
	Token     string `yaml:"token"`
	TokenFile string `yaml:"token_file"`
}

func LoadConfig(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config: %w", err)
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("parse config: %w", err)
	}
	if cfg.Bootstrap != nil && (cfg.Token != "" || cfg.Auth.Token != "" || (cfg.TokenFile == "" && cfg.Auth.TokenFile == "")) {
		return Config{}, fmt.Errorf("bootstrap requires an operator token supplied in a separate file")
	}
	return NormalizeConfig(cfg)
}

func NormalizeConfig(cfg Config) (Config, error) {
	if cfg.Kind == "" {
		cfg.Kind = ConfigKind
	}
	if cfg.Kind != ConfigKind {
		return Config{}, fmt.Errorf("unsupported config kind %q", cfg.Kind)
	}
	if cfg.Bootstrap != nil {
		if err := cfg.Bootstrap.validate(); err != nil {
			return Config{}, err
		}
	}
	if cfg.Auth.Token == "" {
		cfg.Auth.Token = cfg.Token
	}
	if cfg.Auth.TokenFile == "" {
		cfg.Auth.TokenFile = cfg.TokenFile
	}
	if cfg.Root == "" {
		cfg.Root = "/telos-state"
	}
	if cfg.Server.Listen == "" {
		cfg.Server.Listen = "0.0.0.0:8000"
	}
	if cfg.Auth.Token == "" {
		token, err := authTokenFromFile(cfg.Auth.TokenFile)
		if err != nil {
			return Config{}, err
		}
		cfg.Auth.Token = token
	}
	if cfg.Auth.Token == "" && cfg.Bootstrap == nil {
		cfg.Auth.Token = os.Getenv("TELOS_API_TOKEN")
	}
	if cfg.Auth.Token == "" {
		return Config{}, fmt.Errorf("auth.token is required for bearer auth")
	}
	return cfg, nil
}

func SessionsRoot(root string) string {
	return filepath.Join(root, "sessions")
}

func authTokenFromFile(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read auth.token_file: %w", err)
	}
	return strings.TrimSpace(string(data)), nil
}
