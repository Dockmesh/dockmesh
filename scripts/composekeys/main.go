// Command composekeys writes the tables of ignored and refused compose keys
// in the user documentation from compose.IgnoredKeys and RefusedKeys.
//
//	go run ./scripts/composekeys          rewrite the table
//	go run ./scripts/composekeys -check   fail if the table is out of date
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/dockmesh/dockmesh/internal/compose"
)

const (
	page           = "docs/site/concepts/stacks.md"
	ignoredHeading = "### Compose fields that are ignored\n"
	refusedHeading = "### Compose fields the compose engine refuses\n"
	header         = "| Field | What happens |\n|---|---|\n"
)

func main() {
	check := flag.Bool("check", false, "compare instead of writing")
	flag.Parse()
	if err := run(page, *check); err != nil {
		fmt.Fprintln(os.Stderr, "composekeys:", err)
		os.Exit(1)
	}
}

func run(file string, check bool) error {
	raw, err := os.ReadFile(file) //nolint:gosec // fixed path, or a test's
	if err != nil {
		return err
	}
	want, err := replaceTable(string(raw), ignoredHeading, table(compose.IgnoredKeys))
	if err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	refused := make([]compose.IgnoredKey, len(compose.RefusedKeys))
	for i, k := range compose.RefusedKeys {
		refused[i] = compose.IgnoredKey(k)
	}
	if want, err = replaceTable(want, refusedHeading, table(refused)); err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	if want == string(raw) {
		return nil
	}
	if check {
		return fmt.Errorf("%s is out of date; run go run ./scripts/composekeys and commit the result", file)
	}
	return os.WriteFile(file, []byte(want), 0o644) //nolint:gosec // committed source file
}

// table has one row per message; neighbours with the same one share it.
func table(keys []compose.IgnoredKey) string {
	var b strings.Builder
	b.WriteString(header)
	for i := 0; i < len(keys); {
		msg := keys[i].Message
		var names []string
		for ; i < len(keys) && keys[i].Message == msg; i++ {
			names = append(names, "`"+keys[i].Key+"`")
		}
		fmt.Fprintf(&b, "| %s | %s |\n", strings.Join(names, ", "), msg)
	}
	return b.String()
}

// replaceTable swaps the first table below the heading.
func replaceTable(doc, heading, tbl string) (string, error) {
	_, section, ok := strings.Cut(doc, heading)
	if !ok {
		return "", fmt.Errorf("heading %q not found", strings.TrimSpace(heading))
	}
	start := strings.Index(section, header)
	if next := strings.Index(section, "\n#"); start < 0 || next >= 0 && next < start {
		return "", fmt.Errorf("no table below %q", strings.TrimSpace(heading))
	}
	start += len(doc) - len(section)
	end := start
	for strings.HasPrefix(doc[end:], "|") {
		nl := strings.IndexByte(doc[end:], '\n')
		if nl < 0 {
			return "", errors.New("the table must not end the file")
		}
		end += nl + 1
	}
	return doc[:start] + tbl + doc[end:], nil
}
