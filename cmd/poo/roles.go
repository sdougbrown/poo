package main

import (
	"fmt"
	"io"
	"sort"
	"text/tabwriter"

	clicontract "github.com/sdougbrown/cli-contract"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/provider/catalog"
)

// rolesOptions are the flags of `poo roles`.
type rolesOptions struct {
	sharedFlags
}

// bind reads the roles command's flags out of a parsed invocation.
func (o *rolesOptions) bind(inv clicontract.Invocation) {
	o.sharedFlags.bind(inv)
}

// handleRoles executes `poo roles`.
//
// The command reports what each role the launch resolves says: the model,
// the provider that serves it, where that provider's key comes from, and
// the setting or flag that assigned the role. It is the check an operator
// runs without starting a session: it resolves the same launch roles a
// session build does, prints no key, trades no credential, and exits
// non-zero when an assigned role does not resolve.
func handleRoles(inv clicontract.Invocation, stdout, stderr io.Writer) exit {
	var o rolesOptions
	o.bind(inv)
	settings, err := o.settings("")
	if err != nil {
		fmt.Fprintf(stderr, "poo roles: %v\n", err)
		return exit{usageExitCode}
	}
	overrides, err := o.overrides()
	if err != nil {
		fmt.Fprintf(stderr, "poo roles: %v\n", err)
		return exit{usageExitCode}
	}
	profile, err := config.ResolveProfileName(config.BuildOptions{
		Settings: settings, Overrides: overrides, DefaultProfile: defaultProfile, Profiles: linkedProfiles(),
	})
	if err != nil {
		fmt.Fprintf(stderr, "poo roles: %v\n", err)
		return exit{usageExitCode}
	}
	resolution, err := settings.ResolveLaunchRoles(overrides, profile)
	if err != nil {
		fmt.Fprintf(stderr, "poo roles: %v\n", err)
		return exit{usageExitCode}
	}
	effective := resolution.Apply(settings)
	options := effective.CatalogOptions()
	options.UserAgent = userAgent()
	cat := catalog.New(options)

	w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ROLE\tMODEL\tPROVIDER\tCREDENTIAL\tSOURCE")
	failed := false
	names := make([]string, 0, len(resolution.Roles)+4)
	for role := range resolution.Roles {
		names = append(names, string(role))
	}
	for _, role := range []catalog.Role{catalog.RoleChat, catalog.RoleDecider, catalog.RoleCompaction, catalog.RoleEmbed} {
		if _, ok := resolution.Roles[role]; !ok {
			names = append(names, string(role))
		}
	}
	sort.Strings(names)
	for _, name := range names {
		role := catalog.Role(name)
		chosen := resolution.Roles[role]
		source := resolution.Sources[role]
		if source == "" {
			source = "-"
		}
		if chosen == "" {
			// A role the launch does not assign is a role a session
			// does without: the run's flags may name the chat model
			// instead, and the decider, compaction and embed roles are
			// optional.
			fmt.Fprintf(w, "%s\t-\t-\t-\t%s\n", role, source)
			continue
		}
		resolved, err := cat.Role(role)
		if err != nil {
			fmt.Fprintf(w, "%s\t%s\t-\t-\t%s\n", role, chosen, source)
			fmt.Fprintf(stderr, "poo roles: %v\n", err)
			failed = true
			continue
		}
		endpoint := cat.Endpoints()[resolved.Provider]
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", role, resolved.Name, resolved.Provider, credential(endpoint.Credential), source)
	}
	if resolution.ReasoningSource != "" {
		level := resolution.Reasoning
		if level == "" {
			level = "default"
		}
		fmt.Fprintf(w, "reasoning\t%s\t-\t-\t%s\n", level, resolution.ReasoningSource)
	}
	_ = w.Flush()
	if err := config.CheckRoleReasoning(cat, resolution); err != nil {
		fmt.Fprintf(stderr, "poo roles: %v\n", err)
		failed = true
	}
	if failed {
		return exit{operationalExitCode}
	}
	return exit{}
}

// credential renders where an endpoint's key comes from, and never the key.
func credential(c catalog.Credential) string {
	switch c.Source {
	case catalog.CredentialEnv:
		return "env:" + c.Env
	case catalog.CredentialStatic:
		return "static"
	}
	return "none"
}
