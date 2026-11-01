package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"text/tabwriter"

	"github.com/telos-org/telos/internal/cloud"
	"github.com/telos-org/telos/internal/config"
)

func cmdConfig(args []string) {
	fs := newCommandFlagSet("config", `telos config [flags]

Show the current configuration:
  telos config

Save a default context for future commands:
  telos config --context @acme`)
	contextValue := fs.String("context", "", "Save the Cloud context: @HANDLE, an organization ID, or personal")
	jsonOut := fs.Bool("json", false, "JSON output")
	parseFlags(fs, args)
	requireArgCount(fs, 0, "no positional arguments")
	if flagNameSet(fs, "context") {
		if strings.TrimSpace(*contextValue) == "" {
			fmt.Fprintln(os.Stderr, "error: --context takes @HANDLE, an organization ID, or personal.")
			os.Exit(2)
		}
		stored, err := config.LoadStoredConfig()
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		for _, name := range []string{config.APIEndpointEnv, config.AuthTokenEnv} {
			if os.Getenv(name) != "" {
				fmt.Fprintf(os.Stderr, "warning: %s is ignored when saving the context.\n", name)
			}
		}
		contextName, err := setContext(stored, *contextValue)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		if *jsonOut {
			printJSON(map[string]string{"context": contextName})
		} else {
			fmt.Printf("Context set to %s.\n", contextName)
		}
		return
	}
	cfg, err := config.LoadConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	path, err := config.ConfigPath()
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	report := loadConfigReport(cfg, path)
	if *jsonOut {
		printJSON(report)
	} else {
		printConfigReport(report)
	}
}

func setContext(stored *config.Config, value string) (string, error) {
	client, err := configClient(stored)
	if err != nil {
		return "", err
	}
	account, err := client.AccountBootstrap()
	if err != nil {
		return "", err
	}
	organization, err := account.ResolveContext(value)
	if err != nil {
		return "", err
	}
	contextName := account.CanonicalContextName(organization)
	stored.Context = contextName
	if organization.ID == account.PersonalOrgID {
		stored.Context = ""
	}
	if err := config.SaveConfig(stored); err != nil {
		return "", err
	}
	if os.Getenv(config.ContextEnv) != "" {
		fmt.Fprintf(os.Stderr, "warning: %s is set, so it still overrides the saved context.\n", config.ContextEnv)
	}
	return contextName, nil
}

type configReport struct {
	ConfigFile       string                      `json:"config_file"`
	Endpoint         string                      `json:"endpoint"`
	Authentication   string                      `json:"authentication"`
	Context          string                      `json:"context"`
	Contexts         []string                    `json:"contexts"`
	PersonalContext  string                      `json:"personal_context,omitempty"`
	WorkspaceDefault *cloud.InferenceSelection   `json:"workspace_default,omitempty"`
	Credits          *creditsReport              `json:"credits,omitempty"`
	Connections      []cloud.InferenceConnection `json:"connections"`
	Credentials      []cloud.Credential          `json:"credentials"`
	ModelOverride    string                      `json:"model_override,omitempty"`
	ThinkingOverride string                      `json:"thinking_override,omitempty"`
	Error            string                      `json:"error,omitempty"`
}

func loadConfigReport(cfg *config.Config, path string) configReport {
	report := configReport{
		ConfigFile: path, Endpoint: cfg.APIEndpoint, Context: strings.TrimSpace(cfg.Context),
		Authentication: "not configured", Connections: []cloud.InferenceConnection{},
		ModelOverride: strings.TrimSpace(os.Getenv("TELOS_MODEL")), ThinkingOverride: strings.TrimSpace(os.Getenv("TELOS_THINKING")),
	}
	if report.Endpoint == "" {
		report.Endpoint = cloud.DefaultAPIEndpoint
	}
	if report.Context == "" {
		report.Context = "personal"
	}
	if cfg.AuthToken == "" {
		return report
	}
	report.Authentication = "unavailable"
	client := cloud.NewClient(report.Endpoint, cfg.AuthToken)
	account, err := client.AccountBootstrap()
	if err != nil {
		if cloud.IsStatus(err, http.StatusUnauthorized) || cloud.IsStatus(err, http.StatusForbidden) {
			report.Authentication = "invalid"
		}
		report.Error = "authentication: " + err.Error()
		return report
	}
	report.Authentication = "valid"
	report.Contexts = make([]string, 0, len(account.Organizations))
	for _, organization := range account.Organizations {
		report.Contexts = append(report.Contexts, organization.ContextName())
		if organization.ID == account.PersonalOrgID {
			report.PersonalContext = organization.ContextName()
		}
	}
	slices.Sort(report.Contexts)
	organization, err := account.ResolveContext(cfg.Context)
	if err != nil {
		report.Error = "context: " + err.Error()
		return report
	}
	report.Context = organization.ContextName()
	client.OrgID = organization.ID
	var connectionsErr, preferenceErr, credentialsErr, creditsErr error
	var creditsMicroUSD int64
	var wg sync.WaitGroup
	wg.Go(func() { report.Connections, connectionsErr = client.ListInferenceConnections() })
	wg.Go(func() {
		var preference *cloud.InferencePreference
		preference, preferenceErr = client.InferencePreference()
		if preferenceErr == nil {
			report.WorkspaceDefault = &preference.Selection
		}
	})
	wg.Go(func() { report.Credentials, credentialsErr = client.ListCredentials() })
	wg.Go(func() { creditsMicroUSD, creditsErr = client.CreditsMicroUSD() })
	wg.Wait()
	if preferenceErr != nil {
		preferenceErr = fmt.Errorf("workspace default: %w", preferenceErr)
	}
	if credentialsErr != nil {
		credentialsErr = fmt.Errorf("credentials: %w", credentialsErr)
	}
	if creditsErr != nil {
		creditsErr = fmt.Errorf("credits: %w", creditsErr)
	} else {
		report.Credits = &creditsReport{USD: dollars(creditsMicroUSD), microUSD: creditsMicroUSD}
	}
	if err := errors.Join(connectionsErr, preferenceErr, credentialsErr, creditsErr); err != nil {
		report.Error = err.Error()
	}
	return report
}

func printConfigReport(report configReport) {
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	authentication := report.Authentication
	if authentication == "not configured" || authentication == "invalid" {
		authentication += " (run `telos login`)"
	}
	fmt.Fprintf(w, "Config file\t%s\nEndpoint\t%s\nAuthentication\t%s\n", report.ConfigFile, report.Endpoint, authentication)
	if len(report.Contexts) == 0 {
		fmt.Fprintf(w, "Context\t%s\n", report.Context)
	}
	if report.WorkspaceDefault != nil {
		fmt.Fprintf(w, "Workspace model\t%s\n", inferenceSelectionName(*report.WorkspaceDefault, report.Connections))
	}
	if report.Credits != nil {
		fmt.Fprintf(w, "Credits\t%s\n", report.Credits)
	}
	if report.ModelOverride != "" {
		fmt.Fprintf(w, "Model override\t%s (TELOS_MODEL)\n", report.ModelOverride)
	}
	if report.ThinkingOverride != "" {
		fmt.Fprintf(w, "Thinking override\t%s (TELOS_THINKING)\n", report.ThinkingOverride)
	}
	if len(report.Contexts) > 0 {
		fmt.Fprintln(w, "Contexts")
		for _, name := range report.Contexts {
			marker := " "
			if name == report.Context {
				marker = "*"
			}
			if name == report.PersonalContext {
				name += " (personal)"
			}
			fmt.Fprintf(w, "  %s %s\n", marker, name)
		}
	}
	if report.Authentication == "valid" {
		// Managed inference is always available, so the list is never empty and
		// names what --model accepts for it.
		fmt.Fprintln(w, "Inference")
		fmt.Fprintf(w, "  telos\t%s\ttelos/default, telos/max\n", inferenceSourceLabel("managed"))
		for _, connection := range report.Connections {
			fmt.Fprintf(w, "  %s\t%s\t%s\n", connection.Name, inferenceSourceLabel(connection.Source), connection.Status)
		}
		// A Goal's network rules name credentials by name. A failed lookup
		// leaves the list nil, and the error is reported below.
		if report.Credentials != nil {
			fmt.Fprintln(w, "Credentials")
			if len(report.Credentials) == 0 {
				fmt.Fprintln(w, "  none")
			}
			for _, credential := range report.Credentials {
				fmt.Fprintf(w, "  %s\n", credential.Name)
			}
		}
	}
	if report.Error != "" {
		for _, line := range strings.Split(report.Error, "\n") {
			fmt.Fprintf(w, "Error\t%s\n", line)
		}
	}
	_ = w.Flush()
}

// creditsReport is what is left of the context's usage credit.
type creditsReport struct {
	USD      *float64 `json:"usd"`
	microUSD int64
}

func (r creditsReport) String() string {
	return formatMicroUSD(r.microUSD)
}

func inferenceSelectionName(selection cloud.InferenceSelection, connections []cloud.InferenceConnection) string {
	if selection.Source == "managed" {
		return "telos/" + selection.Tier
	}
	for _, connection := range connections {
		if connection.Source == selection.Source && connection.ID == selection.ConnectionID {
			return connection.Name + "/" + selection.Model
		}
	}
	return selection.Model + " (API key or subscription not found)"
}

func configClient(cfg *config.Config) (*cloud.Client, error) {
	if cfg.AuthToken == "" {
		return nil, fmt.Errorf("You're not logged in. Run `telos login` first.")
	}
	endpoint := cfg.APIEndpoint
	if endpoint == "" {
		endpoint = cloud.DefaultAPIEndpoint
	}
	return cloud.NewClient(endpoint, cfg.AuthToken), nil
}
