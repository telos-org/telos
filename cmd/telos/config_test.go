package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/telos-org/telos/internal/cloud"
	"github.com/telos-org/telos/internal/config"
)

func TestCmdConfigSetsContextAndPreservesLogin(t *testing.T) {
	server := accountBootstrapServer(t)
	defer server.Close()

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	t.Setenv(config.ConfigPathEnv, configPath)
	t.Setenv(config.APIEndpointEnv, "")
	t.Setenv(config.AuthTokenEnv, "")
	t.Setenv(config.ContextEnv, "")
	if err := config.SaveConfig(&config.Config{
		APIEndpoint: server.URL,
		AuthToken:   "test-token",
	}); err != nil {
		t.Fatal(err)
	}

	out := captureStdout(t, func() {
		cmdConfig([]string{"--context", "@telos"})
	})
	if !strings.Contains(out, "Context set to @telos") {
		t.Fatalf("output = %q", out)
	}
	stored, err := config.LoadStoredConfig()
	if err != nil {
		t.Fatal(err)
	}
	if stored.Context != "@telos" {
		t.Fatalf("context = %q", stored.Context)
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "@telos") ||
		strings.Contains(string(data), "org_telos") {
		t.Fatalf("stored config is not handle-based:\n%s", data)
	}
	if stored.APIEndpoint != server.URL || stored.AuthToken != "test-token" {
		t.Fatalf("login config changed: %#v", stored)
	}
}

func TestCmdConfigNormalizesOrganizationIDToHandle(t *testing.T) {
	server := accountBootstrapServer(t)
	defer server.Close()

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	t.Setenv(config.ConfigPathEnv, configPath)
	t.Setenv(config.APIEndpointEnv, "")
	t.Setenv(config.AuthTokenEnv, "")
	t.Setenv(config.ContextEnv, "")
	if err := config.SaveConfig(&config.Config{
		APIEndpoint: server.URL,
		AuthToken:   "test-token",
		Context:     "org_telos",
	}); err != nil {
		t.Fatal(err)
	}

	captureStdout(t, func() {
		cmdConfig([]string{"--context", "org_telos"})
	})

	stored, err := config.LoadStoredConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got := stored.Context; got != "@telos" {
		t.Fatalf("context = %q", got)
	}
}

func TestCmdConfigUsesStoredLoginForContextResolution(t *testing.T) {
	storedServer := accountBootstrapServer(t)
	defer storedServer.Close()

	environmentServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"personal_org_id": "org_environment_personal",
			"organizations": [
				{"id":"org_environment","handle":"telos","display_name":"Environment Telos","kind":"platform","role":"owner"}
			]
		}`))
	}))
	defer environmentServer.Close()

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	t.Setenv(config.ConfigPathEnv, configPath)
	if err := config.SaveConfig(&config.Config{
		APIEndpoint: storedServer.URL,
		AuthToken:   "test-token",
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.APIEndpointEnv, environmentServer.URL)
	t.Setenv(config.AuthTokenEnv, "environment-token")
	t.Setenv(config.ContextEnv, "")

	captureStdout(t, func() {
		cmdConfig([]string{"--context", "@telos"})
	})

	stored, err := config.LoadStoredConfig()
	if err != nil {
		t.Fatal(err)
	}
	if stored.Context != "@telos" {
		t.Fatalf("context = %q", stored.Context)
	}
	if stored.APIEndpoint != storedServer.URL || stored.AuthToken != "test-token" {
		t.Fatalf("login config changed: %#v", stored)
	}
}

func TestCmdConfigShowsResolvedContextWithoutExposingToken(t *testing.T) {
	server := accountBootstrapServer(t)
	defer server.Close()

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	t.Setenv(config.ConfigPathEnv, configPath)
	t.Setenv(config.APIEndpointEnv, "")
	t.Setenv(config.AuthTokenEnv, "")
	t.Setenv(config.ContextEnv, "")
	if err := config.SaveConfig(&config.Config{
		APIEndpoint: server.URL,
		AuthToken:   "test-token",
		Context:     "org_telos",
	}); err != nil {
		t.Fatal(err)
	}

	out := captureStdout(t, func() {
		cmdConfig(nil)
	})
	for _, want := range []string{server.URL, "Context", "@telos"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output %q does not contain %q", out, want)
		}
	}
	if got := configOutputValue(t, out, "Authentication"); got != "valid" {
		t.Fatalf("authentication = %q", got)
	}
	if !strings.Contains(out, "Contexts\n    @grohan (personal)\n  * @telos\n") || strings.Contains(out, "\nContext ") {
		t.Fatalf("contexts are missing, unmarked, or repeated: %q", out)
	}
	if got := configOutputValue(t, out, "Config file"); got != configPath {
		t.Fatalf("config path = %q, want %q", got, configPath)
	}
	if strings.Contains(out, "Default model") {
		t.Fatalf("output still advertises a machine-local model default: %q", out)
	}
	if strings.Contains(out, "test-token") {
		t.Fatalf("output leaked auth token: %q", out)
	}
	if strings.Contains(strings.ToLower(out), "source") {
		t.Fatalf("output contains implementation-source noise: %q", out)
	}
	for _, want := range []string{"openai-rohan", "Subscription", "connected", "Work Anthropic", "API key", "saved"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output %q does not contain connection value %q", out, want)
		}
	}
	for _, detail := range []string{"chatgpt-codex", "owner@example.com", "conn_1", "key_work"} {
		if strings.Contains(out, detail) {
			t.Fatalf("normal output contains connection detail %q: %q", detail, out)
		}
	}
}

func TestConfigReportListsManagedInferenceFirst(t *testing.T) {
	for _, connections := range [][]cloud.InferenceConnection{
		{},
		{{Source: "byok", ID: "key_work", Name: "Work Anthropic", Status: "saved"}},
	} {
		out := captureStdout(t, func() {
			printConfigReport(configReport{Authentication: "valid", Context: "personal", Connections: connections})
		})
		lines := strings.Split(out, "\n")
		for index, line := range lines {
			if strings.TrimSpace(line) != "Inference" {
				continue
			}
			if index+1 >= len(lines) || strings.Join(strings.Fields(lines[index+1]), " ") != "telos Managed telos/default, telos/max" {
				t.Fatalf("managed inference is not listed first:\n%s", out)
			}
			if len(connections) > 0 && !strings.Contains(lines[index+2], "Work Anthropic") {
				t.Fatalf("saved sources do not follow managed inference:\n%s", out)
			}
			break
		}
		if !strings.Contains(out, "telos/default, telos/max") {
			t.Fatalf("output has no managed inference row:\n%s", out)
		}
	}
}

func TestCmdConfigListsCredentialsForNetworkRules(t *testing.T) {
	server := accountBootstrapServer(t)
	defer server.Close()
	configureCloudTest(t, server.URL)
	t.Setenv(config.AuthTokenEnv, "test-token")

	out := captureStdout(t, func() { cmdConfig(nil) })
	if !strings.Contains(out, "Credentials\n  reading-list-api\n") {
		t.Fatalf("config doesn't list the credential by name:\n%s", out)
	}
	if strings.Contains(out, "sec_reading") || strings.Contains(out, "sec_bifrost_1") ||
		strings.Contains(out, "Telos inference") || strings.Contains(out, "READING_TOKEN") {
		t.Fatalf("config lists an ID, a managed credential or a key name:\n%s", out)
	}

	var report configReport
	if err := json.Unmarshal([]byte(captureStdout(t, func() { cmdConfig([]string{"--json"}) })), &report); err != nil {
		t.Fatal(err)
	}
	if want := []cloud.Credential{{ID: "sec_reading", Name: "reading-list-api"}}; !reflect.DeepEqual(report.Credentials, want) {
		t.Fatalf("credentials = %#v, want %#v", report.Credentials, want)
	}
}

func TestCmdConfigShowsCredits(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
		body   string
		line   string
		json   string
	}{
		{"credit", http.StatusOK, `{"lifetime_balance_micro_usd":37504999,"work_allowed":true}`, "$37.50", `{"usd":37.504999}`},
		{"none", http.StatusOK, `{"lifetime_balance_micro_usd":0,"work_allowed":false,"work_block_reason":"credits_exhausted"}`, "$0.00", `{"usd":0}`},
		{"failed", http.StatusServiceUnavailable, `{"detail":"ledger unavailable"}`, "", "null"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var usageOrg string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/account/bootstrap":
					_, _ = w.Write([]byte(`{"personal_org_id":"org_personal","organizations":[{"id":"org_personal","handle":"person","role":"owner"},{"id":"org_telos","handle":"telos","role":"owner"}]}`))
				case "/api/inference/connections":
					_, _ = w.Write([]byte(`{"errors":{},"connections":[]}`))
				case "/api/inference/preference":
					_, _ = w.Write([]byte(`{"selection":{"source":"managed","tier":"default"}}`))
				case "/api/secrets":
					_, _ = w.Write([]byte(`{"secrets":[]}`))
				case "/api/billing/usage":
					usageOrg = r.Header.Get("X-Telos-Org-Id")
					w.WriteHeader(tt.status)
					_, _ = w.Write([]byte(tt.body))
				default:
					t.Errorf("request = %s %s", r.Method, r.URL.Path)
				}
			}))
			defer server.Close()
			configureCloudTest(t, server.URL)
			t.Setenv(config.ContextEnv, "@telos")

			var report map[string]json.RawMessage
			if err := json.Unmarshal([]byte(captureStdout(t, func() { cmdConfig([]string{"--json"}) })), &report); err != nil {
				t.Fatal(err)
			}
			var got bytes.Buffer
			if raw := report["credits"]; raw != nil {
				if err := json.Compact(&got, raw); err != nil {
					t.Fatal(err)
				}
			} else {
				got.WriteString("null")
			}
			if got.String() != tt.json {
				t.Fatalf("credits = %s, want %s", got.String(), tt.json)
			}
			if usageOrg != "org_telos" {
				t.Fatalf("credits were read from org %q, want the context's org_telos", usageOrg)
			}

			out := captureStdout(t, func() { cmdConfig(nil) })
			if tt.line == "" {
				if strings.Contains(out, "\nCredits ") || !strings.Contains(out, "credits: ") {
					t.Fatalf("a failed lookup should report an error, not a Credits line:\n%s", out)
				}
				return
			}
			if got := configOutputValue(t, out, "Credits"); got != tt.line {
				t.Fatalf("Credits = %q, want %q\n%s", got, tt.line, out)
			}
		})
	}
}

func TestCmdConfigTellsNoCredentialsFromAFailedLookup(t *testing.T) {
	for _, tt := range []struct {
		name    string
		status  int
		body    string
		want    string
		section []string
	}{
		{"none", http.StatusOK, `{"secrets":[]}`, "[]", []string{"Credentials", "  none"}},
		{"failed", http.StatusServiceUnavailable, `{"detail":"secret store unavailable"}`, "null", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var secretsOrg string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/account/bootstrap":
					_, _ = w.Write([]byte(`{"personal_org_id":"org_personal","organizations":[{"id":"org_personal","handle":"person","role":"owner"},{"id":"org_telos","handle":"telos","role":"owner"}]}`))
				case "/api/inference/connections":
					_, _ = w.Write([]byte(`{"errors":{},"connections":[]}`))
				case "/api/inference/preference":
					_, _ = w.Write([]byte(`{"selection":{"source":"managed","tier":"default"}}`))
				case "/api/secrets":
					secretsOrg = r.Header.Get("X-Telos-Org-Id")
					w.WriteHeader(tt.status)
					_, _ = w.Write([]byte(tt.body))
				case "/api/billing/usage":
					_, _ = w.Write([]byte(`{"lifetime_balance_micro_usd":0,"work_allowed":true}`))
				default:
					t.Errorf("request = %s %s", r.Method, r.URL.Path)
				}
			}))
			defer server.Close()
			configureCloudTest(t, server.URL)
			t.Setenv(config.ContextEnv, "@telos")

			var report map[string]json.RawMessage
			if err := json.Unmarshal([]byte(captureStdout(t, func() { cmdConfig([]string{"--json"}) })), &report); err != nil {
				t.Fatal(err)
			}
			if got := string(report["credentials"]); got != tt.want {
				t.Fatalf("credentials = %s, want %s", got, tt.want)
			}
			if secretsOrg != "org_telos" {
				t.Fatalf("credentials were read from org %q, want the context's org_telos", secretsOrg)
			}

			out := captureStdout(t, func() { cmdConfig(nil) })
			lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
			// Credentials must not widen the Inference rows above them.
			if !slices.Contains(lines, "  telos  Managed  telos/default, telos/max") {
				t.Fatalf("Inference rows changed layout:\n%s", out)
			}
			at := slices.Index(lines, "Credentials")
			if tt.section == nil {
				if at >= 0 || !strings.Contains(out, "credentials: ") {
					t.Fatalf("a failed lookup should report an error, not a Credentials section:\n%s", out)
				}
				return
			}
			if at < 0 || !slices.Equal(lines[at:at+len(tt.section)], tt.section) {
				t.Fatalf("Credentials section = %q, want %q\n%s", lines[max(at, 0):], tt.section, out)
			}
		})
	}
}

func TestCmdConfigClearsResolvedPersonalContext(t *testing.T) {
	server := accountBootstrapServer(t)
	defer server.Close()

	for _, value := range []string{"personal", "@grohan", "org_personal"} {
		t.Run(value, func(t *testing.T) {
			configPath := filepath.Join(t.TempDir(), "config.yaml")
			t.Setenv(config.ConfigPathEnv, configPath)
			t.Setenv(config.APIEndpointEnv, "")
			t.Setenv(config.AuthTokenEnv, "")
			t.Setenv(config.ContextEnv, "")
			if err := config.SaveConfig(&config.Config{
				APIEndpoint: server.URL,
				AuthToken:   "test-token",
				Context:     "org_telos",
			}); err != nil {
				t.Fatal(err)
			}

			out := captureStdout(t, func() {
				cmdConfig([]string{"--context", value})
			})
			if !strings.Contains(out, "Context set to personal") {
				t.Fatalf("output = %q", out)
			}
			stored, err := config.LoadStoredConfig()
			if err != nil {
				t.Fatal(err)
			}
			if got := stored.Context; got != "" {
				t.Fatalf("context = %q, want personal default", got)
			}
			data, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(data), "context:") {
				t.Fatalf("personal config should omit context key:\n%s", data)
			}
		})
	}
}

func TestCmdConfigSurfacesAuthenticationFailure(t *testing.T) {
	for _, statusCode := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(statusCode), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, `{"detail":"token rejected"}`, statusCode)
			}))
			defer server.Close()

			configPath := filepath.Join(t.TempDir(), "config.yaml")
			t.Setenv(config.ConfigPathEnv, configPath)
			t.Setenv(config.APIEndpointEnv, "")
			t.Setenv(config.AuthTokenEnv, "")
			t.Setenv(config.ContextEnv, "")
			if err := config.SaveConfig(&config.Config{
				APIEndpoint: server.URL,
				AuthToken:   "rejected-token",
			}); err != nil {
				t.Fatal(err)
			}

			out := captureStdout(t, func() {
				cmdConfig(nil)
			})
			if got := configOutputValue(t, out, "Authentication"); got != "invalid (run `telos login`)" {
				t.Fatalf("authentication = %q", got)
			}
			for _, want := range []string{"token rejected", fmt.Sprintf("HTTP %d", statusCode)} {
				if !strings.Contains(out, want) {
					t.Fatalf("output %q does not contain %q", out, want)
				}
			}
		})
	}
}

func TestCmdConfigShowsUnauthenticatedLocalValues(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	t.Setenv(config.ConfigPathEnv, configPath)
	t.Setenv(config.APIEndpointEnv, "")
	t.Setenv(config.AuthTokenEnv, "")
	t.Setenv(config.ContextEnv, "")
	if err := config.SaveConfig(&config.Config{Context: "org_telos"}); err != nil {
		t.Fatal(err)
	}

	out := captureStdout(t, func() {
		cmdConfig(nil)
	})
	for _, want := range []string{"https://api.usetelos.ai", "not configured (run `telos login`)", "org_telos"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output %q does not contain %q", out, want)
		}
	}
	if strings.Contains(out, "\nContexts") {
		t.Fatalf("signed-out config claims available contexts: %q", out)
	}
}

func accountBootstrapServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Fatalf("Authorization = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/account/bootstrap":
			_, _ = w.Write([]byte(`{
			"personal_org_id": "org_personal",
			"organizations": [
				{"id":"org_personal","handle":"grohan","display_name":"Rohan","role":"owner","default_publish_scope":"grohan"},
				{"id":"org_telos","handle":"telos","display_name":"Telos","kind":"platform","role":"owner","default_publish_scope":"telos"}
			]
		}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/inference/connections":
			_, _ = w.Write([]byte(`{"errors":{},"connections":[{"source":"subscription","id":"conn_1","name":"openai-rohan","provider":"chatgpt-codex","status":"connected","account_label":"owner@example.com","plan":"pro"},{"source":"byok","status":"saved","id":"key_work","name":"Work Anthropic","provider":"anthropic"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/inference/preference":
			_, _ = w.Write([]byte(`{"selection":{"source":"byok","connection_id":"key_work","model":"claude-test"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/secrets":
			_, _ = w.Write([]byte(`{"secrets":[{"id":"sec_reading","name":"reading-list-api","credentials":[{"key":"READING_TOKEN"}],"managed_by":null},{"id":"sec_bifrost_1","name":"Telos inference","credentials":[],"managed_by":"bifrost"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/billing/usage":
			_, _ = w.Write([]byte(`{"lifetime_granted_micro_usd":50000000,"lifetime_balance_micro_usd":37504999,"work_allowed":true,"work_block_reason":null}`))
		default:
			t.Fatalf("request = %s %s", r.Method, r.URL.Path)
		}
	}))
}

func configOutputValue(t *testing.T, output, label string) string {
	t.Helper()
	labelFields := strings.Fields(label)
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) <= len(labelFields) {
			continue
		}
		matches := true
		for index, labelField := range labelFields {
			if fields[index] != labelField {
				matches = false
				break
			}
		}
		if matches {
			return strings.Join(fields[len(labelFields):], " ")
		}
	}
	t.Fatalf("output %q has no %s row", output, label)
	return ""
}

func TestConfigJSONShowsWorkspaceDefaultAndOverridesWithoutKeys(t *testing.T) {
	server := inferenceTestServer(t, nil)
	defer server.Close()
	configureCloudTest(t, server.URL)
	t.Setenv("TELOS_CONTEXT", "@telos")
	t.Setenv("TELOS_MODEL", "telos/max")
	t.Setenv("TELOS_THINKING", "high")
	path := os.Getenv("TELOS_CONFIG")
	before := []byte("context: personal\n")
	if err := os.WriteFile(path, before, 0o600); err != nil {
		t.Fatal(err)
	}
	out := captureStdout(t, func() { cmdConfig([]string{"--json"}) })
	var report configReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatal(err)
	}
	if report.Authentication != "valid" || report.Context != "@telos" || report.WorkspaceDefault == nil || report.WorkspaceDefault.Source != "byok" || report.ModelOverride != "telos/max" || report.ThinkingOverride != "high" {
		t.Fatalf("report = %#v", report)
	}
	if !slices.Equal(report.Contexts, []string{"@person", "@telos"}) || report.PersonalContext != "@person" {
		t.Fatalf("available contexts = %v", report.Contexts)
	}
	for _, connection := range report.Connections {
		if connection.Source == "byok" && connection.Status != "saved" {
			t.Fatalf("stored key claims a connection test: %#v", connection)
		}
	}
	for _, secret := range []string{"control-token", "never-print-this-key", "auth_token", "api_key"} {
		if strings.Contains(out, secret) {
			t.Fatalf("JSON exposed a credential field/value: %q", secret)
		}
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("config inspection changed saved settings: %s, %v", after, err)
	}
}

func TestConfigListsContextsWhenSelectedContextIsUnavailable(t *testing.T) {
	server := inferenceTestServer(t, nil)
	defer server.Close()
	configureCloudTest(t, server.URL)
	t.Setenv(config.ContextEnv, "@missing")
	var report configReport
	out := captureStdout(t, func() { cmdConfig([]string{"--json"}) })
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(report.Contexts, []string{"@person", "@telos"}) ||
		report.Context != "@missing" || !strings.Contains(report.Error, `Context "@missing" isn't available to this account.`) {
		t.Fatalf("unavailable context hid the available choices: %s", out)
	}
	out = captureStdout(t, func() { cmdConfig(nil) })
	if !strings.Contains(out, "Contexts\n    @person (personal)\n    @telos\n") || strings.Contains(out, "  * ") {
		t.Fatalf("unavailable context marked as active or choices hidden: %q", out)
	}
}

func TestConfigShowsPersonalContextByHandle(t *testing.T) {
	server := accountBootstrapServer(t)
	defer server.Close()
	for _, alias := range []string{"", "personal", "@grohan", "org_personal"} {
		report := loadConfigReport(&config.Config{
			APIEndpoint: server.URL, AuthToken: "test-token", Context: alias,
		}, "config.yaml")
		if report.Context != "@grohan" || report.PersonalContext != "@grohan" || !slices.Equal(report.Contexts, []string{"@grohan", "@telos"}) || report.Error != "" {
			t.Fatalf("context %q: report = %#v", alias, report)
		}
		out := captureStdout(t, func() { printConfigReport(report) })
		if !strings.Contains(out, "Contexts\n  * @grohan (personal)\n    @telos\n") {
			t.Fatalf("context %q: output = %q", alias, out)
		}
	}
}

func TestFollowUpContextNamesOnlyAContextOtherThanTheDefault(t *testing.T) {
	server := accountBootstrapServer(t)
	defer server.Close()
	t.Setenv(config.ConfigPathEnv, filepath.Join(t.TempDir(), "config.yaml"))
	t.Setenv(config.APIEndpointEnv, "")
	t.Setenv(config.AuthTokenEnv, "")
	if err := config.SaveConfig(&config.Config{APIEndpoint: server.URL, AuthToken: "test-token", Context: "org_telos"}); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		override, environment, want string
	}{
		{"", "", ""},
		{"@telos", "", ""},
		{"org_telos", "", ""},
		{"personal", "", "personal"},
		{"@grohan", "", "personal"},
		// A later command reads TELOS_CONTEXT too, so it needs a flag only
		// when this one selected something else.
		{"", "personal", ""},
		{"personal", "personal", ""},
		{"org_telos", "personal", "@telos"},
	} {
		t.Setenv(config.ContextEnv, test.environment)
		control, err := cloud.ControlClientForContext(test.override)
		if err != nil {
			t.Fatal(err)
		}
		if got := followUpContext(control, test.override); got != test.want {
			t.Fatalf("followUpContext(override %q, TELOS_CONTEXT %q) = %q, want %q", test.override, test.environment, got, test.want)
		}
	}
}
