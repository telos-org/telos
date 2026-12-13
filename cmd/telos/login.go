package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"time"

	"github.com/telos-org/telos/internal/cloud"
	"github.com/telos-org/telos/internal/config"
)

// -- login --------------------------------------------------------------------

func cmdLogin(args []string) {
	fs := newCommandFlagSet("login", "telos login [flags]")
	endpoint := fs.String("endpoint", "", "API endpoint (default $TELOS_API_ENDPOINT, then the saved config, then "+cloud.DefaultAPIEndpoint+")")
	parseFlags(fs, args)
	requireArgCount(fs, 0, "no positional arguments")

	cfg, err := config.LoadStoredConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	ep := cfg.APIEndpoint
	if ep == "" {
		ep = cloud.DefaultAPIEndpoint
	}
	if override := stringOption(fs, "endpoint", *endpoint, config.APIEndpointEnv); override != "" {
		ep = override
	}
	ep = cloud.NormalizeEndpoint(ep)
	who, loggedIn, err := configuredLogin(ep, cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: Couldn't verify your existing login: %v\n", err)
		os.Exit(1)
	}
	if loggedIn {
		fmt.Printf("Already logged in to %s as %s.\n", ep, who)
		return
	}
	tok, err := browserLogin(ep)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}

	cfg.APIEndpoint = ep
	cfg.AuthToken = tok
	if err := config.SaveConfig(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	if who, err := loginIdentity(ep, tok); err == nil {
		fmt.Printf("Logged in to %s as %s.\n", ep, who)
		return
	}
	fmt.Printf("Logged in to %s.\n", ep)
}

func configuredLogin(endpoint string, cfg *config.Config) (string, bool, error) {
	if cfg.AuthToken == "" {
		return "", false, nil
	}
	configuredEndpoint := cfg.APIEndpoint
	if configuredEndpoint == "" {
		configuredEndpoint = cloud.DefaultAPIEndpoint
	}
	if cloud.NormalizeEndpoint(configuredEndpoint) != endpoint {
		return "", false, nil
	}
	who, err := loginIdentity(endpoint, cfg.AuthToken)
	if err != nil {
		if cloud.IsStatus(err, http.StatusUnauthorized) || cloud.IsStatus(err, http.StatusForbidden) {
			return "", false, nil
		}
		return "", false, err
	}
	return who, true, nil
}

func loginIdentity(endpoint, token string) (string, error) {
	me, err := cloud.NewClient(endpoint, token).Me()
	if err != nil {
		return "", err
	}
	who := me.Subject
	if me.Email != nil && *me.Email != "" {
		who = *me.Email
	}
	return who, nil
}

// browserLogin runs the browser handshake: start a login request, send the
// user to the approval page, and poll until a token can be claimed.
func browserLogin(endpoint string) (string, error) {
	hostname, _ := os.Hostname()
	if hostname == "" {
		hostname = "unknown device"
	}
	start, err := cloud.StartCLIAuth(endpoint, hostname)
	if err != nil {
		return "", err
	}

	fmt.Println("Opening your browser to approve this login...")
	fmt.Printf("If it doesn't open, visit this link on any device: %s\n", start.VerificationURL)
	_ = openBrowser(start.VerificationURL)
	fmt.Print("Waiting for approval")

	interval := start.Interval
	if interval <= 0 {
		interval = 5
	}
	ttl := start.ExpiresIn
	if ttl <= 0 {
		ttl = 600
	}
	deadline := time.Now().Add(time.Duration(ttl) * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(time.Duration(interval) * time.Second)
		poll, err := cloud.PollCLIAuth(endpoint, start.RequestID, start.PollSecret)
		if err != nil {
			fmt.Println()
			return "", err
		}
		if poll.Interval > 0 {
			interval = poll.Interval
		}
		switch poll.Status {
		case "pending":
			fmt.Print(".")
		case "approved":
			fmt.Println()
			if poll.Token == "" {
				return "", errors.New("The login was approved, but no token was returned. Run `telos login` again.")
			}
			return poll.Token, nil
		case "denied":
			fmt.Println()
			return "", errors.New("The login was denied in the browser.")
		default: // expired, claimed
			fmt.Println()
			return "", fmt.Errorf("%s Run `telos login` again.", loginRequestEnded(poll.Status))
		}
	}
	fmt.Println()
	return "", errors.New("The login wasn't approved in time. Run `telos login` again.")
}

// loginRequestEnded says why a browser login request can no longer complete.
func loginRequestEnded(status string) string {
	if status == "claimed" {
		return "This login request was already used."
	}
	return "The login request expired."
}

func openBrowser(url string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", url).Start()
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
	default:
		return exec.Command("xdg-open", url).Start()
	}
}
