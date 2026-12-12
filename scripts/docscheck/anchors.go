package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"strings"
	"unicode"
)

var (
	headingRe    = regexp.MustCompile(`^#{1,6}\s+(.+?)\s*#*$`)
	headingLink  = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	siteLinkRe   = regexp.MustCompile(`https://dockmesh\.dev/docs\b/?([A-Za-z0-9/_-]*)(?:#([A-Za-z0-9_-]+))?`)
	docsURLRe    = regexp.MustCompile(`\bdocsUrl\(([^)]*)\)`)
	docsURLArgRe = regexp.MustCompile(`^\s*(?:'([^'#]*)(?:#([^'#]+))?'|"([^"#]*)(?:#([^"#]+))?")\s*$`)
)

// docsURLHelper defines docsUrl, so it has no link of its own.
const docsURLHelper = "web/src/lib/docs.ts"

// appSources are the places whose docs links users follow.
var appSources = []string{"README.md", "cmd", "internal", "scripts", "web/messages", "web/src"}

// anchors returns the heading slugs of a page, built like the site does
// (github-slugger).
func anchors(body []byte) map[string]bool {
	out := map[string]bool{}
	seen := map[string]int{}
	inFence := false
	for _, line := range strings.Split(strings.ReplaceAll(string(body), "\r\n", "\n"), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inFence = !inFence
			continue
		}
		m := headingRe.FindStringSubmatch(line)
		if inFence || m == nil {
			continue
		}
		s := slug(headingLink.ReplaceAllString(m[1], "$1"))
		id := s
		for out[id] {
			seen[s]++
			id = fmt.Sprintf("%s-%d", s, seen[s])
		}
		out[id] = true
	}
	return out
}

func slug(heading string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == ' ':
			return '-'
		case r == '-' || r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r):
			return unicode.ToLower(r)
		}
		return -1
	}, heading)
}

// checkAnchor reports a missing heading of the Markdown page p.
func checkAnchor(docs fs.FS, p, anchor string) string {
	if anchor == "" || !strings.HasSuffix(p, ".md") {
		return ""
	}
	body, err := fs.ReadFile(docs, p)
	if err != nil {
		return "target does not exist"
	}
	if !anchors(body)[anchor] {
		return "no heading #" + anchor
	}
	return ""
}

// checkAppLinks resolves every docs link in the app's sources against the
// docs tree: absolute URLs and calls of the web UI's docsUrl helper.
func checkAppLinks(repo, docs fs.FS) ([]string, error) {
	var problems []string
	for _, root := range appSources {
		err := fs.WalkDir(repo, root, func(p string, d fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) && p == root {
				return nil
			}
			if err != nil {
				return err
			}
			if d.IsDir() {
				// Generated or copied trees.
				switch d.Name() {
				case "node_modules", "paraglide", "web_dist", "testdata":
					return fs.SkipDir
				}
				return nil
			}
			if !appSource(p) {
				return nil
			}
			body, err := fs.ReadFile(repo, p)
			if err != nil {
				return err
			}
			problems = append(problems, checkAppFile(docs, p, body)...)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return problems, nil
}

func appSource(p string) bool {
	if strings.HasSuffix(p, "_test.go") || strings.HasSuffix(p, ".test.ts") {
		return false
	}
	switch path.Ext(p) {
	case ".go", ".json", ".md", ".sh", ".svelte", ".tmpl", ".ts", ".yaml":
		return true
	}
	return false
}

func checkAppFile(docs fs.FS, p string, body []byte) []string {
	var problems []string
	report := func(n int, page, anchor string) {
		if msg := checkSiteLink(docs, page, anchor); msg != "" {
			link := page
			if anchor != "" {
				link += "#" + anchor
			}
			problems = append(problems, fmt.Sprintf("%s:%d: docs link %s: %s", p, n, link, msg))
		}
	}
	sc := bufio.NewScanner(bytes.NewReader(body))
	sc.Buffer(nil, len(body)+1)
	for n := 1; sc.Scan(); n++ {
		line := sc.Text()
		for _, m := range siteLinkRe.FindAllStringSubmatch(line, -1) {
			report(n, m[1], m[2])
		}
		if p == docsURLHelper || !strings.HasPrefix(p, "web/src/") {
			continue
		}
		for _, m := range docsURLRe.FindAllStringSubmatch(line, -1) {
			a := docsURLArgRe.FindStringSubmatch(m[1])
			if a == nil {
				problems = append(problems, fmt.Sprintf("%s:%d: docsUrl(%s): the argument must be a string literal", p, n, m[1]))
				continue
			}
			report(n, a[1]+a[3], a[2]+a[4])
		}
	}
	if err := sc.Err(); err != nil {
		problems = append(problems, fmt.Sprintf("%s: %v", p, err))
	}
	return problems
}

// checkSiteLink resolves the path of a docs URL; the empty path is the
// start page of the docs.
func checkSiteLink(docs fs.FS, page, anchor string) string {
	page = strings.TrimSuffix(page, "/")
	if page == "" {
		return ""
	}
	file := page + ".md"
	if !fs.ValidPath(file) {
		return "invalid path"
	}
	if _, err := fs.Stat(docs, file); err != nil {
		return "page does not exist"
	}
	return checkAnchor(docs, file, anchor)
}
