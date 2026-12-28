package main

import (
	"flag"
	"fmt"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/telos-org/telos/internal/cli"
	"github.com/telos-org/telos/internal/sessionapi"
)

type boolFlag interface {
	IsBoolFlag() bool
}

func newCommandFlagSet(name, synopsis string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: %s\n", synopsis)
		w := tabwriter.NewWriter(fs.Output(), 0, 4, 2, ' ', 0)
		hasFlags := false
		fs.VisitAll(func(option *flag.Flag) {
			if !hasFlags {
				fmt.Fprintln(fs.Output(), "\nFlags:")
				hasFlags = true
			}
			name := "--" + option.Name
			if len(option.Name) == 1 {
				name = "-" + option.Name
			}
			if kind := flagValueKind(option); kind != "" {
				name += " " + kind
			}
			description := option.Usage
			if visibleFlagDefault(option) {
				description += " (default " + option.DefValue + ")"
			}
			fmt.Fprintf(w, "  %s\t%s\n", name, description)
		})
		if hasFlags {
			_ = w.Flush()
		}
	}
	return fs
}

func flagValueKind(option *flag.Flag) string {
	if value, ok := option.Value.(boolFlag); ok && value.IsBoolFlag() {
		return ""
	}
	if placeholder, ok := flagPlaceholders[option.Name]; ok {
		return placeholder
	}
	return strings.ToUpper(strings.ReplaceAll(option.Name, "-", "_"))
}

// flagPlaceholders names the value each flag takes in help, matching the
// placeholders in command synopses.
var flagPlaceholders = map[string]string{
	"context":      "CONTEXT",
	"d":            "TEXT",
	"description":  "TEXT",
	"endpoint":     "URL",
	"field":        "NAME",
	"file":         "PATH",
	"filter":       "KEY=VALUE,...",
	"limit":        "N",
	"line":         "N",
	"m":            "MESSAGE",
	"max-cost-usd": "USD",
	"message":      "MESSAGE",
	"model":        "MODEL",
	"onto":         "PROPOSAL",
	"output":       "DIR",
	"stdin":        "FILE",
	"t":            "TITLE",
	"tail":         "N",
	"thinking":     "LEVEL",
	"timeout":      "DURATION",
	"title":        "TITLE",
	"until":        "N|DURATION",
	"version":      "VERSION",
	"workspace":    "DIR",
}

func visibleFlagDefault(option *flag.Flag) bool {
	return option.DefValue != "" && option.DefValue != "0" && option.DefValue != "false"
}

func parseFlags(fs *flag.FlagSet, args []string) {
	ordered := reorderInterspersedFlags(fs, args)
	if err := fs.Parse(ordered); err != nil {
		os.Exit(2)
	}
}

func requireArgCount(fs *flag.FlagSet, count int, expected string) {
	if fs.NArg() == count {
		return
	}
	fmt.Fprintf(fs.Output(), "error: telos %s takes %s.\n\n", fs.Name(), expected)
	fs.Usage()
	os.Exit(2)
}

// exitUsage reports a misused command and exits with the usage status.
func exitUsage(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "error: "+format+"\n", args...)
	os.Exit(2)
}

func reorderInterspersedFlags(fs *flag.FlagSet, args []string) []string {
	flags := make([]string, 0, len(args))
	positionals := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			flags = append(flags, "--")
			positionals = append(positionals, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positionals = append(positionals, arg)
			continue
		}

		flags = append(flags, arg)
		if strings.Contains(arg, "=") || flagIsBool(fs, arg) {
			continue
		}
		if i+1 == len(args) {
			// Let flag.Parse report the missing value without consuming an earlier positional argument.
			return flags
		}
		i++
		flags = append(flags, args[i])
	}

	return append(flags, positionals...)
}

func flagIsBool(fs *flag.FlagSet, arg string) bool {
	if isHelpArg(arg) {
		return true
	}
	name := strings.TrimLeft(arg, "-")
	if idx := strings.Index(name, "="); idx >= 0 {
		name = name[:idx]
	}
	f := fs.Lookup(name)
	if f == nil {
		return false
	}
	bf, ok := f.Value.(boolFlag)
	return ok && bf.IsBoolFlag()
}

func flagNamesSet(fs *flag.FlagSet, names ...string) bool {
	for _, name := range names {
		if flagNameSet(fs, name) {
			return true
		}
	}
	return false
}

func flagNameSet(fs *flag.FlagSet, name string) bool {
	seen := map[string]bool{}
	fs.Visit(func(f *flag.Flag) {
		seen[f.Name] = true
	})
	return seen[name]
}

func resolveLocalRunConfigFromFlags(
	fs *flag.FlagSet,
	workspace string,
	model string,
	thinking string,
	maxCostUSD float64,
) (cli.LocalRunConfig, error) {
	cost, err := positiveFloatOption(fs, "max-cost-usd", maxCostUSD, "TELOS_MAX_COST_USD", 20.0)
	if err != nil {
		return cli.LocalRunConfig{}, err
	}
	level, err := thinkingOption(fs, thinking)
	if err != nil {
		return cli.LocalRunConfig{}, err
	}
	if level == "" {
		level = cli.DefaultLocalThinking
	}
	model = modelOption(fs, model)
	if err := cli.ValidatePiModel(model); err != nil {
		return cli.LocalRunConfig{}, err
	}
	return cli.LocalRunConfig{
		Workspace:  stringOption(fs, "workspace", workspace, "TELOS_WORKSPACE"),
		Model:      model,
		Thinking:   level,
		MaxCostUSD: &cost,
	}, nil
}

type sessionRuntimeConfig struct {
	Model      string
	Thinking   string
	MaxCostUSD *float64
}

type untilConfig struct {
	ReviewCycles int
	Seconds      int
}

func resolveSessionRuntimeConfigFromFlags(
	fs *flag.FlagSet,
	model string,
	thinking string,
	maxCostUSD float64,
) (sessionRuntimeConfig, error) {
	level, err := thinkingOption(fs, thinking)
	if err != nil {
		return sessionRuntimeConfig{}, err
	}
	cfg := sessionRuntimeConfig{
		Model:    modelOption(fs, model),
		Thinking: level,
	}
	// Only bounded commands define a cost budget; a persistent apply has none.
	if fs.Lookup("max-cost-usd") == nil {
		return cfg, nil
	}
	if flagNameSet(fs, "max-cost-usd") || strings.TrimSpace(os.Getenv("TELOS_MAX_COST_USD")) != "" {
		cost, err := positiveFloatOption(fs, "max-cost-usd", maxCostUSD, "TELOS_MAX_COST_USD", 20.0)
		if err != nil {
			return sessionRuntimeConfig{}, err
		}
		cfg.MaxCostUSD = &cost
	}
	return cfg, nil
}

func applySessionRuntimeConfig(req *sessionapi.SessionCreateRequest, cfg sessionRuntimeConfig) {
	if cfg.Model != "" {
		req.Model = cfg.Model
	}
	if cfg.Thinking != "" {
		req.Thinking = cfg.Thinking
	}
	if cfg.MaxCostUSD != nil {
		req.MaxCostUSD = cfg.MaxCostUSD
	}
}

func untilFlagValue(fs *flag.FlagSet, value string) (untilConfig, error) {
	if !flagNameSet(fs, "until") {
		return untilConfig{}, nil
	}
	raw := strings.TrimSpace(value)
	if raw == "" {
		return untilConfig{}, fmt.Errorf("--until must be greater than 0.")
	}
	if n, err := strconv.Atoi(raw); err == nil {
		if n <= 0 {
			return untilConfig{}, fmt.Errorf("--until must be greater than 0.")
		}
		return untilConfig{ReviewCycles: n}, nil
	}
	duration, err := time.ParseDuration(raw)
	if err != nil || duration <= 0 {
		return untilConfig{}, fmt.Errorf("--until takes a number of review cycles or a duration, such as 30m.")
	}
	if duration < time.Second {
		return untilConfig{}, fmt.Errorf("--until must be at least 1s.")
	}
	return untilConfig{Seconds: int(duration.Seconds())}, nil
}

func stringOption(fs *flag.FlagSet, name, value, envName string) string {
	if flagNameSet(fs, name) {
		return strings.TrimSpace(value)
	}
	return strings.TrimSpace(os.Getenv(envName))
}

// thinkingLevels are the thinking efforts Telos accepts. The level reaches the
// agent unchanged, so the CLI rejects any other value before work launches.
var thinkingLevels = []string{"low", "medium", "high", "xhigh"}

// thinkingOption returns the requested thinking level, or "" when none is set.
func thinkingOption(fs *flag.FlagSet, value string) (string, error) {
	level := stringOption(fs, "thinking", value, "TELOS_THINKING")
	if level != "" && !slices.Contains(thinkingLevels, level) {
		return "", fmt.Errorf("Thinking level %q isn't valid. Set --thinking or TELOS_THINKING to one of: %s.", level, strings.Join(thinkingLevels, ", "))
	}
	return level, nil
}

func modelOption(fs *flag.FlagSet, value string) string {
	return stringOption(fs, "model", value, "TELOS_MODEL")
}

func positiveFloatOption(fs *flag.FlagSet, name string, value float64, envName string, defaultValue float64) (float64, error) {
	if flagNameSet(fs, name) {
		if value <= 0 || math.IsNaN(value) || math.IsInf(value, 0) {
			return 0, fmt.Errorf("--%s (or %s) must be a positive number.", name, envName)
		}
		return value, nil
	}
	raw := strings.TrimSpace(os.Getenv(envName))
	if raw == "" {
		return defaultValue, nil
	}
	parsed, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, fmt.Errorf("--%s (or %s) must be a number.", name, envName)
	}
	if parsed <= 0 || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
		return 0, fmt.Errorf("--%s (or %s) must be a positive number.", name, envName)
	}
	return parsed, nil
}
