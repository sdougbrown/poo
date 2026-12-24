package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	clicontract "github.com/sdougbrown/cli-contract"

	podocs "github.com/sdougbrown/poo/docs"
)

// docsLong is the help body of `poo docs`.
const docsLong = `The command reads the documentation embedded in the binary. It needs no
settings file, no network, and no model.

  poo docs                 List the topics grouped by section
  poo docs <topic>         Print one page's markdown body
  poo docs --search <term> Search titles, descriptions, headings and body lines

A topic may be an exact path, a page slug, or a unique short name such as
profiles, permissions, settings, mcp, or auth. --json prints the index,
matches, or page as JSON.`

// docsCommand declares `poo docs`.
func docsCommand(stdout io.Writer) *clicontract.Command {
	return &clicontract.Command{
		Name:        "docs",
		Short:       "Read the embedded documentation offline",
		Long:        docsLong,
		Positionals: []clicontract.Positional{{Name: "topic"}},
		Flags: []clicontract.Flag{
			{Name: "search", Kind: clicontract.String, Usage: "Search the embedded documentation"},
			{Name: "json", Kind: clicontract.Bool, Usage: "Print the index, matches, or page as JSON"},
		},
		Handle: func(_ context.Context, inv clicontract.Invocation, cmdStderr io.Writer) (any, error) {
			return handleDocs(inv, stdout, cmdStderr), nil
		},
	}
}

// docsIndexEntry is the metadata shape `poo docs --json` prints for a topic
// index, without the page body.
type docsIndexEntry struct {
	Path        string `json:"path"`
	Section     string `json:"section"`
	Slug        string `json:"slug"`
	Title       string `json:"title"`
	Description string `json:"description"`
}

// handleDocs executes `poo docs`.
func handleDocs(inv clicontract.Invocation, stdout, stderr io.Writer) exit {
	asJSON := inv.Bools["json"]
	search := inv.Flags["search"]
	searchSupplied := inv.Supplied["search"]

	if len(inv.Args) > 1 {
		fmt.Fprintln(stderr, "poo docs: takes at most one topic")
		return exit{usageExitCode}
	}
	if searchSupplied && len(inv.Args) > 0 {
		fmt.Fprintln(stderr, "poo docs: --search and a topic are mutually exclusive")
		return exit{usageExitCode}
	}
	if searchSupplied && strings.TrimSpace(search) == "" {
		fmt.Fprintln(stderr, "poo docs: --search needs a non-empty query")
		return exit{usageExitCode}
	}

	if searchSupplied {
		return docsSearch(search, asJSON, stdout, stderr)
	}
	if len(inv.Args) == 1 {
		page, err := podocs.Lookup(inv.Args[0])
		if err != nil {
			fmt.Fprintf(stderr, "poo docs: %v\n", err)
			return exit{usageExitCode}
		}
		if asJSON {
			if err := writeJSON(stdout, page); err != nil {
				fmt.Fprintf(stderr, "poo docs: %v\n", err)
				return exit{operationalExitCode}
			}
			return exit{}
		}
		fmt.Fprintln(stdout, page.Body)
		return exit{}
	}

	pages := podocs.List()
	if asJSON {
		entries := make([]docsIndexEntry, 0, len(pages))
		for _, page := range pages {
			entries = append(entries, docsIndexEntry{
				Path:        page.Path,
				Section:     page.Section,
				Slug:        page.Slug,
				Title:       page.Title,
				Description: page.Description,
			})
		}
		if err := writeJSON(stdout, entries); err != nil {
			fmt.Fprintf(stderr, "poo docs: %v\n", err)
			return exit{operationalExitCode}
		}
		return exit{}
	}
	printDocsIndex(pages, stdout)
	return exit{}
}

// docsSearch executes `poo docs --search <query>`.
func docsSearch(query string, asJSON bool, stdout, stderr io.Writer) exit {
	matches := podocs.Search(query)
	if len(matches) == 0 {
		if asJSON {
			if err := writeJSON(stdout, []podocs.Match{}); err != nil {
				fmt.Fprintf(stderr, "poo docs: %v\n", err)
				return exit{operationalExitCode}
			}
		}
		fmt.Fprintf(stderr, "poo docs: no matches for %q; run `poo docs` to list topics\n", query)
		return exit{operationalExitCode}
	}
	if asJSON {
		if err := writeJSON(stdout, matches); err != nil {
			fmt.Fprintf(stderr, "poo docs: %v\n", err)
			return exit{operationalExitCode}
		}
		return exit{}
	}
	printDocsSearch(matches, stdout)
	return exit{}
}

// printDocsIndex renders the topic index grouped by section.
func printDocsIndex(pages []podocs.Page, stdout io.Writer) {
	w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	section := ""
	for i, page := range pages {
		if page.Section != section {
			section = page.Section
			if i > 0 {
				fmt.Fprintln(w)
			}
			fmt.Fprintln(w, podocs.SectionTitle(section))
		}
		fmt.Fprintf(w, "  %s\t%s — %s\n", page.Path, page.Title, page.Description)
	}
	_ = w.Flush()
	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, "Run `poo docs <topic>` for a page, or `poo docs --search <query>` to search.")
}

// printDocsSearch prints the matching pages and their snippet lines, grouped
// by page in the order each page first matched.
func printDocsSearch(matches []podocs.Match, stdout io.Writer) {
	var order []string
	byPath := make(map[string][]podocs.Match)
	for _, match := range matches {
		if _, seen := byPath[match.Path]; !seen {
			order = append(order, match.Path)
		}
		byPath[match.Path] = append(byPath[match.Path], match)
	}
	for i, path := range order {
		group := byPath[path]
		if i > 0 {
			fmt.Fprintln(stdout)
		}
		fmt.Fprintf(stdout, "%s — %s\n", path, group[0].Title)
		for _, match := range group {
			switch {
			case match.Line == 0:
				fmt.Fprintf(stdout, "  %s\n", match.Snippet)
			case match.Heading != "":
				fmt.Fprintf(stdout, "  line %d (%s): %s\n", match.Line, match.Heading, match.Snippet)
			default:
				fmt.Fprintf(stdout, "  line %d: %s\n", match.Line, match.Snippet)
			}
		}
	}
}

// writeJSON prints value as indented JSON with a trailing newline.
func writeJSON(out io.Writer, value any) error {
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, string(encoded))
	return err
}
