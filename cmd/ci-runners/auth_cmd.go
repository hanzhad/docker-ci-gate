package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/hanzhad/self-hosted-ci-runners/internal/forge"
)

type authMethodView struct {
	forge.AuthMethodSpec
	Interactive bool `json:"interactive"`
}

type authProviderView struct {
	Name             string           `json:"name"`
	Description      string           `json:"description"`
	InteractiveSetup bool             `json:"interactive_setup"`
	AuthMethods      []authMethodView `json:"auth_methods"`
}

const authUsageText = "Usage: ci-runners auth <providers|setup> [flags]\n  providers [--json]                       List registered forge auth providers and methods\n  setup [--provider NAME] [--method NAME]  Run interactive or guided auth setup\n"

func runAuthCmd(args []string, stdin io.Reader, stdout, stderr io.Writer, deps cliDeps) error {
	if len(args) == 0 {
		_, _ = io.WriteString(stderr, authUsageText)
		return errors.New("missing auth subcommand (expected providers or setup)")
	}
	switch args[0] {
	case "providers":
		return runAuthProvidersCmd(args[1:], stdout, stderr, deps)
	case "setup":
		return runAuthSetupCmd(args[1:], stdin, stdout, stderr, deps)
	case "--help", "-h", "help":
		_, _ = io.WriteString(stdout, authUsageText)
		return nil
	default:
		_, _ = io.WriteString(stderr, authUsageText)
		return fmt.Errorf("unknown auth subcommand %q (expected providers or setup)", args[0])
	}
}

func parseAuthFlagsAndRegistry(fs *flag.FlagSet, args []string, deps cliDeps) (*forge.Registry, error) {
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 {
		return nil, fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}
	if deps.forgeRegistry != nil {
		return deps.forgeRegistry, nil
	}
	return newForgeRegistry()
}

func runAuthProvidersCmd(args []string, stdout, stderr io.Writer, deps cliDeps) error {
	fs := flag.NewFlagSet("auth providers", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "Print providers and auth methods as JSON")
	reg, err := parseAuthFlagsAndRegistry(fs, args, deps)
	if err != nil {
		return err
	}
	views := make([]authProviderView, 0)
	for _, p := range reg.List() {
		_, hasInteractive := p.(forge.InteractiveSetup)
		methods := p.AuthMethods()
		mViews := make([]authMethodView, 0, len(methods))
		for _, m := range methods {
			mViews = append(mViews, authMethodView{AuthMethodSpec: m, Interactive: methodSupportsInteractive(p, methods, m)})
		}
		views = append(views, authProviderView{Name: p.Name(), Description: p.Description(), InteractiveSetup: hasInteractive, AuthMethods: mViews})
	}
	if *asJSON {
		raw, err := json.MarshalIndent(views, "", "  ")
		if err != nil {
			return fmt.Errorf("encode auth providers json: %w", err)
		}
		_, _ = fmt.Fprintln(stdout, string(raw))
		return nil
	}
	if len(views) == 0 {
		_, _ = fmt.Fprintln(stdout, "No forge providers registered.")
		return nil
	}
	for i, pv := range views {
		if i > 0 {
			_, _ = fmt.Fprintln(stdout)
		}
		_, _ = fmt.Fprintf(stdout, "%s — %s (interactive_setup=%t)\n", pv.Name, pv.Description, pv.InteractiveSetup)
		for _, mv := range pv.AuthMethods {
			var tags []string
			if mv.Recommended {
				tags = append(tags, "recommended")
			}
			if mv.Interactive {
				tags = append(tags, "interactive")
			}
			if len(tags) > 0 {
				_, _ = fmt.Fprintf(stdout, "  - %s [%s]: %s\n", mv.Name, strings.Join(tags, ", "), mv.Description)
			} else {
				_, _ = fmt.Fprintf(stdout, "  - %s: %s\n", mv.Name, mv.Description)
			}
			printKVLines(stdout, "      %s: %s\n", [][2]string{{"env", mv.EnvVar}, {"hint", mv.SetupHint}, {"unlock", mv.UnlockCommand}})
		}
	}
	return nil
}

func runAuthSetupCmd(args []string, stdin io.Reader, stdout, stderr io.Writer, deps cliDeps) error {
	fs := flag.NewFlagSet("auth setup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	providerName := fs.String("provider", "", "Forge provider name (defaults to registry default)")
	methodName := fs.String("method", "", "Auth method name (defaults to provider's recommended method)")
	reg, err := parseAuthFlagsAndRegistry(fs, args, deps)
	if err != nil {
		return err
	}
	var provider forge.Provider
	if name := strings.TrimSpace(*providerName); name == "" {
		provider, err = reg.Default()
	} else if provider, err = reg.Get(name); err != nil {
		err = fmt.Errorf("unknown provider %q (available: %s): %w", name, strings.Join(reg.Names(), ", "), err)
	}
	if err != nil {
		return err
	}
	methods := provider.AuthMethods()
	selected, hasMethod, err := selectAuthMethod(provider.Name(), methods, *methodName)
	if err != nil {
		return err
	}
	if interactive, ok := provider.(forge.InteractiveSetup); ok && (!hasMethod || methodSupportsInteractive(provider, methods, selected)) {
		return interactive.SetupPrompt(context.Background(), stdin, stdout)
	}
	if !hasMethod {
		return fmt.Errorf("provider %q defines no auth methods", provider.Name())
	}
	unlockCmd := strings.TrimSpace(selected.UnlockCommand)
	if unlockCmd == "" {
		unlockCmd = "ci-runners unlock --owner <OWNER> --stdin"
	}
	_, _ = fmt.Fprintf(stdout, "Provider: %s (%s)\nMethod:   %s — %s\n", provider.Name(), provider.Description(), selected.Name, selected.Description)
	printKVLines(stdout, "%-9s %s\n", [][2]string{{"Env var:", selected.EnvVar}, {"Hint:", selected.SetupHint}, {"Unlock:", unlockCmd}})
	return nil
}

func printKVLines(w io.Writer, format string, pairs [][2]string) {
	for _, kv := range pairs {
		if kv[1] != "" {
			_, _ = fmt.Fprintf(w, format, kv[0], kv[1])
		}
	}
}

func selectAuthMethod(providerName string, methods []forge.AuthMethodSpec, requested string) (forge.AuthMethodSpec, bool, error) {
	trimmed := strings.TrimSpace(requested)
	if len(methods) == 0 {
		if trimmed != "" {
			return forge.AuthMethodSpec{}, false, fmt.Errorf("provider %q has no auth method %q", providerName, trimmed)
		}
		return forge.AuthMethodSpec{}, false, nil
	}
	if trimmed != "" {
		names := make([]string, len(methods))
		for i, m := range methods {
			names[i] = m.Name
			if strings.EqualFold(strings.TrimSpace(m.Name), trimmed) {
				return m, true, nil
			}
		}
		return forge.AuthMethodSpec{}, false, fmt.Errorf("unknown auth method %q for provider %q (available: %s)", trimmed, providerName, strings.Join(names, ", "))
	}
	for _, m := range methods {
		if m.Recommended {
			return m, true, nil
		}
	}
	return methods[0], true, nil
}

func methodSupportsInteractive(p forge.Provider, methods []forge.AuthMethodSpec, selected forge.AuthMethodSpec) bool {
	if _, ok := p.(forge.InteractiveSetup); !ok {
		return false
	}
	for _, m := range methods {
		if m.Interactive {
			return selected.Interactive
		}
	}
	return true
}
