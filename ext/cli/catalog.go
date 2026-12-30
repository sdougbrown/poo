// Package cli holds the catalog of registered tools a session may
// offer.
//
// A registered tool is a small manifest describing a real command: its
// argv, its flags and the JSON schema of its arguments. The package loads
// the manifests the settings name, holds the library's compiled registry,
// and renders the catalog's section of the prompt.
//
// The tools over the catalog live in poo/tool/cliregistry. A binary that
// reads settings links this package to know what the operator
// registered; only a binary that offers the tools links those.
package cli

import (
	_ "embed"
	"fmt"
	"sort"
	"strings"

	cliregistry "github.com/sdougbrown/cli-registry"

	"github.com/sdougbrown/poo/core/prompt"
	"github.com/sdougbrown/poo/internal/schematext"
)

// The names the catalog and its tools answer to.
const (
	// CallToolName is the name of the tool that runs a catalog entry.
	CallToolName = "call_cli"
	// FindToolName is the name of the tool that searches the catalog.
	FindToolName = "find_tool"
	// SectionName is the name of the prompt section that lists the
	// catalog.
	SectionName = "catalog"
	// CommandArgument is the call tool's argument that names a registered
	// command.
	CommandArgument = "command"
	// CallMCPToolName is the name of the tool that calls a session's MCP
	// tools.
	CallMCPToolName = "call_mcp"
	// MCPNameArgument is that call's argument that names the tool to
	// run.
	MCPNameArgument = "name"
)

// FindThreshold is the number of entries above which a session searches the
// catalog instead of reading it (with a decision model when one is configured,
// lexically otherwise).
//
// A catalog of thirty entries or fewer is short enough to show whole, so an
// extra search round trip would not pay for itself.
const FindThreshold = 30

// Entry is one registered tool.
type Entry struct {
	// Name is the name the model calls the tool by.
	Name string
	// Description is what the tool does, as its manifest says.
	Description string
	// Schema is the JSON schema of the tool's arguments.
	Schema map[string]any
	// Args renders the schema's top-level arguments for the prompt, in
	// name order, required ones marked, an enum's values in brackets,
	// or an empty string when the schema declares no properties.
	Args string
	// Background is the mode the manifest declares for a call: "never",
	// "allowed" or "always". The catalog carries it so an entry offered on
	// its own is scheduled the way its manifest asks, instead of
	// inheriting one answer for the whole catalog.
	Background cliregistry.Background
}

// Offered is one entry the model reaches through a tool that calls it.
//
// A session offers two kinds of entry: the catalog's registered commands,
// which the call tool runs, and the MCP tools its servers listed, which the
// MCP call runs. A search narrows both, and a session's prompt lists both the
// same way, so both become this one shape and each entry names the tool that
// calls it: a name alone does not say which call reaches it.
//
// A session's snapshot is this shape. The catalog's own entries are its
// registered commands, and the binary's MCP client supplies the rest through
// the launcher's handles. What the model reads is one value, built once.
type Offered struct {
	// Name is the name the model passes to the dispatcher.
	Name string
	// Description is what the entry does.
	Description string
	// Schema is the JSON schema of the entry's arguments.
	Schema map[string]any
	// Args renders the schema's top-level arguments for a prompt line or a
	// hit, in name order, or an empty string when the entry declares no
	// arguments.
	Args string
	// Dispatcher is the tool that calls this entry. Empty means a native
	// session tool called directly by Name.
	Dispatcher string
	// Argument is the dispatcher's argument that names the entry.
	Argument string
	// Guidance is optional usage guidance returned beside the schema for
	// deferred native tools.
	Guidance string
	// ReadOnly and Destructive are the entry's own hints about itself, and
	// zero for an entry that gives none. They are hints, never a permission
	// class.
	ReadOnly    bool
	Destructive bool
}

// Hint renders the entry's own claim about itself, parenthesized and ready for
// a line, or empty when it makes none. It says what the entry claims, never
// what calling it is allowed to do.
func (o Offered) Hint() string {
	switch {
	case o.ReadOnly:
		return " (read-only)"
	case o.Destructive:
		return " (destructive)"
	}
	return ""
}

// Offerings reads the entries the model can reach through a tool that
// calls them, as they are now. One call is one snapshot, taken under
// the lock of whatever holds the entries, so a search over it never
// names a call the session cannot make: a session whose servers
// relaunch serves the generation it runs, and a session whose
// entries cannot change under it serves the one it was built with.
//
// The offering is the session's, built once at attach from the
// catalog and the servers it started; a build's offering holds no
// server's entry, because a build starts no server.
type Offerings func() []Offered

// FixedOfferings returns the offering that always reads the entries
// it was given: the offering of a session whose entries cannot change
// under it, and of a test.
func FixedOfferings(entries []Offered) Offerings {
	return func() []Offered { return entries }
}

// Catalog is the set of registered tools a session offers.
//
// The catalog is immutable after Load, so every tool over it may be
// called concurrently.
type Catalog struct {
	// registries maps each tool name to the compiled cli-registry registry
	// that owns it.
	registries map[string]*cliregistry.Registry
	// tools are the compiled tool descriptors, by name.
	tools map[string]cliregistry.Tool
	// entries are the tools, in name order.
	entries []Entry
	// availability holds the compiled per-manifest availability rules, shared
	// across filtered views.
	availability *catalogAvailability
}

// Load reads the registries reachable from paths and compiles the
// catalog.
//
// A path is a manifest file, a directory of manifests, or several of
// them. A tool name defined by two manifests fails the load, and the
// failure names both files: a name a model calls has to mean one command.
//
// The arguments of every tool are compiled by the library when the catalog
// loads, so a call that does not fit its schema is refused before any
// process is started.
func Load(paths ...string) (*Catalog, error) {
	sources := make([]cliregistry.Source, len(paths))
	for i, path := range paths {
		sources[i] = cliregistry.Source{Path: path}
	}
	return LoadSources(sources...)
}

// LoadSources reads the registries reachable from sources — on-disk paths
// or in-memory manifests — and compiles the catalog, applying the same
// duplicate-name and schema checks across every source.
//
// Each manifest owns its own availability block: multiple manifests may
// declare availability independently, entries from manifests without one stay
// ungated (withheld from read-only profiles by config), and rules targeting
// tools not loaded in the catalog are validated and skipped.
func LoadSources(sources ...cliregistry.Source) (*Catalog, error) {
	units, allLoaded, err := loadManifestUnits(sources...)
	if err != nil {
		return nil, err
	}
	c := &Catalog{
		registries: map[string]*cliregistry.Registry{},
		tools:      map[string]cliregistry.Tool{},
	}
	for _, unit := range units {
		src := unit.source
		if unit.doc.Availability != nil {
			src, err = toolOnlySource(unit)
			if err != nil {
				return nil, &cliregistry.LoadError{Err: err}
			}
		}
		registry, err := cliregistry.LoadSources(src)
		if err != nil {
			return nil, err
		}
		for _, tool := range registry.Tools() {
			c.registries[tool.Name] = registry
			c.tools[tool.Name] = tool
			c.entries = append(c.entries, Entry{
				Name:        tool.Name,
				Description: tool.Description,
				Schema:      tool.InputSchema,
				Args:        argsHint(tool.InputSchema),
				Background:  tool.Background,
			})
		}
	}
	sort.Slice(c.entries, func(i, j int) bool { return c.entries[i].Name < c.entries[j].Name })
	avail, err := compileCatalogAvailability(units, allLoaded)
	if err != nil {
		return nil, err
	}
	c.availability = avail
	return c, nil
}

// Len is the number of registered tools.
func (c *Catalog) Len() int {
	if c == nil {
		return 0
	}
	return len(c.entries)
}

// Entries returns the registered tools, in name order.
//
// The list is a copy, so a caller may reorder it. The argument schemas
// are the catalog's own and are not to be changed.
func (c *Catalog) Entries() []Entry {
	if c == nil {
		return nil
	}
	return append([]Entry(nil), c.entries...)
}

// Offered returns the registered tools as the entries the call tool runs.
//
// A catalog the profile's rules withdrew is nil, and its entries are no
// entries: a session that offers none of it reaches none of it.
func (c *Catalog) Offered() []Offered {
	entries := c.Entries()
	out := make([]Offered, 0, len(entries))
	for _, entry := range entries {
		out = append(out, Offered{
			Name:        entry.Name,
			Description: entry.Description,
			Schema:      entry.Schema,
			Args:        entry.Args,
			Dispatcher:  CallToolName,
			Argument:    CommandArgument,
		})
	}
	return out
}

// Lookup returns the entry for a name, and whether there is one.
func (c *Catalog) Lookup(name string) (Entry, bool) {
	if c == nil {
		return Entry{}, false
	}
	_, ok := c.tools[name]
	if !ok {
		return Entry{}, false
	}
	for _, entry := range c.entries {
		if entry.Name == name {
			return entry, true
		}
	}
	return Entry{}, false
}

// EnvBindings returns the env bindings the named tool's manifest
// declares, in name order, or false when no tool answers to the name. A
// host that validates references when the settings load asks the same
// question the call's resolution does through them.
func (c *Catalog) EnvBindings(name string) ([]cliregistry.EnvBinding, bool) {
	if c == nil {
		return nil, false
	}
	registry, ok := c.registries[name]
	if !ok {
		return nil, false
	}
	return registry.EnvBindings(name)
}

// Names returns the registered names, in order.
func (c *Catalog) Names() []string {
	if c == nil {
		return nil
	}
	names := make([]string, 0, len(c.entries))
	for _, entry := range c.entries {
		names = append(names, entry.Name)
	}
	return names
}

// AvailabilityInputs returns the conditions the manifests declare, by name and
// declared type.
//
// The consumer supplies one value per condition at load time, and a manifest
// that declares none returns an empty map: every entry is available.
func (c *Catalog) AvailabilityInputs() map[string]string {
	if c == nil || c.availability == nil {
		return map[string]string{}
	}
	out := make(map[string]string, len(c.availability.conditions))
	for name, typ := range c.availability.conditions {
		out[name] = typ
	}
	return out
}

// IsGated reports whether the named entry belongs to a manifest that declared
// an availability block or is targeted by an availability rule from another
// manifest.
func (c *Catalog) IsGated(name string) bool {
	if c == nil || c.availability == nil {
		return false
	}
	return c.availability.gated[name]
}

// Availability reports which entries the manifests' rules leave available for
// the supplied conditions, each with the reason the rules give when they do
// not.
//
// A missing condition is an error, never a default: offering a tool the
// operator's rules withhold is worse than refusing to build.
func (c *Catalog) Availability(inputs map[string]any) (map[string]cliregistry.ToolAvailability, error) {
	out := map[string]cliregistry.ToolAvailability{}
	if c == nil {
		return out, nil
	}
	for _, entry := range c.entries {
		out[entry.Name] = cliregistry.ToolAvailability{Available: true, Reasons: []string{}}
	}
	if c.availability == nil {
		return out, nil
	}
	for _, unit := range c.availability.units {
		if unit.engine == nil {
			if err := validateConditionInputs(unit.conditions, inputs); err != nil {
				return nil, err
			}
			continue
		}
		fieldStatus, err := unit.engine.Check(map[string]any{}, inputs, nil)
		if err != nil {
			return nil, err
		}
		for _, name := range unit.scope {
			cur, ok := out[name]
			if !ok {
				continue
			}
			status := fieldStatus[name]
			if status.Enabled {
				continue
			}
			cur.Available = false
			if cur.Reason == "" {
				cur.Reason = status.Reason
			}
			if len(status.Reasons) > 0 {
				cur.Reasons = append(cur.Reasons, status.Reasons...)
			} else if status.Reason != "" {
				cur.Reasons = append(cur.Reasons, status.Reason)
			}
			out[name] = cur
		}
	}
	return out, nil
}

// Filter returns the catalog with the unavailable entries removed, keeping
// entries from manifests that declare no availability block.
//
// The registries, and so the entry schemas, are shared with the catalog it
// came from: the filter decides what is offered, never what an entry means.
func (c *Catalog) Filter(inputs map[string]any) (*Catalog, error) {
	return c.FilterWith(inputs, true)
}

// FilterWith returns the catalog with unavailable entries removed. When
// includeUngated is false, entries from manifests that declare no availability
// block (and are targeted by no availability rule) are also removed.
func (c *Catalog) FilterWith(inputs map[string]any, includeUngated bool) (*Catalog, error) {
	if c == nil {
		return nil, nil
	}
	availability, err := c.Availability(inputs)
	if err != nil {
		return nil, err
	}
	out := &Catalog{
		registries:   c.registries,
		tools:        map[string]cliregistry.Tool{},
		availability: c.availability,
	}
	for _, entry := range c.entries {
		if !includeUngated && !c.IsGated(entry.Name) {
			continue
		}
		if !availability[entry.Name].Available {
			continue
		}
		out.entries = append(out.entries, entry)
		out.tools[entry.Name] = c.tools[entry.Name]
	}
	return out, nil
}

// NamesHint says how a model finds a name it does not know.
//
// A catalog small enough to be listed in the prompt is listed in the
// failure too, so a model that named nothing the catalog knows can
// correct the call at once. A longer one is not: the failure would carry
// what the prompt was careful not to. A session that offers no search is
// pointed at the prompt's list instead.
func (c *Catalog) NamesHint(search bool) string {
	if c.Len() == 0 {
		return "no tool is registered"
	}
	if c.Len() <= FindThreshold {
		return "the catalog holds " + strings.Join(c.Names(), ", ")
	}
	if search {
		return fmt.Sprintf("the catalog holds %d entries: search it, or call one the prompt lists", c.Len())
	}
	return fmt.Sprintf("the catalog holds %d entries: call one the prompt lists", c.Len())
}

// Plan validates an argument object and builds the command a call runs.
//
// The plan is the command and nothing else: no environment is read and no
// process is started until the caller runs it. A validation failure comes
// back as the library's *ValidationError, whose issues are the model's to
// correct.
func (c *Catalog) Plan(name string, args map[string]any) (*cliregistry.Plan, error) {
	tool, ok := c.tools[name]
	if !ok {
		return nil, fmt.Errorf("no tool named %q", name)
	}
	registry, ok := c.registries[name]
	if !ok {
		return nil, fmt.Errorf("no tool named %q", name)
	}
	return registry.Plan(tool, args)
}

// argsHint renders a schema's top-level arguments for a prompt line,
// with an enum's values in brackets, or an empty string when the
// schema declares no properties. Nested arguments stay out: the line
// is a hint, and a refused call names the schema's own path when the
// model reaches inside.
func argsHint(schema map[string]any) string {
	return schematext.ArgsHint(schema)
}

//go:embed catalog.md
var catalogText string

// catalogData is the data the catalog's section template renders with.
//
// Search says the catalog is behind a search rather than listed whole.
// Count is the number of registered tools, Call and Find are the tools
// that run one and that search the catalog, and Entries are the tools, in
// name order.
type catalogData struct {
	Search  bool
	Count   int
	Call    string
	Find    string
	Entries []Entry
}

// Template returns the catalog's section of the system prompt as a
// template.
//
// The full catalog is one line per entry: the name the model calls the
// tool by, its arguments with required ones marked and enum values in
// brackets, and what it does. A session that searches the catalog
// instead is told what the search is and how to use it, and the
// entries stay out of the prompt.
//
// The template renders with the catalog's data, so a prompt directory
// that replaces the section renders with it too.
func (c *Catalog) Template(search bool) *prompt.Template {
	return prompt.MustCompileTrimmed("catalog", catalogText, func(prompt.Env) any {
		return catalogData{
			Search:  search,
			Count:   c.Len(),
			Call:    CallToolName,
			Find:    FindToolName,
			Entries: c.Entries(),
		}
	})
}

// Section renders the catalog's section of the system prompt.
func (c *Catalog) Section(search bool) string {
	return c.Template(search).Render(prompt.Env{})
}
