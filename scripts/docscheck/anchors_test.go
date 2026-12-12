package main

import (
	"os"
	"reflect"
	"testing"
	"testing/fstest"
)

func TestAppLinks(t *testing.T) {
	problems, err := checkAppLinks(os.DirFS("../.."), os.DirFS("../../docs/site"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		t.Error(p)
	}
}

func TestCheckAppLinks(t *testing.T) {
	docs := fstest.MapFS{"a/x.md": {Data: []byte("---\ntitle: X\n---\n\n## TLS\n\n```sh\n# Not a heading\n```\n")}}
	tests := []struct {
		name, file, body string
		want             []string
	}{
		{name: "valid", file: "web/src/a.svelte", body: "<a href={docsUrl('a/x#tls')}>\n" + `docsUrl("a/x")`},
		{name: "valid URLs", file: "scripts/a.sh", body: "https://dockmesh.dev/docs https://dockmesh.dev/docs/a/x/#tls. https://dockmesh.dev/docs/a/x/"},
		{name: "missing anchor", file: "web/src/a.ts", body: "\ndocsUrl('a/x#not-a-heading')", want: []string{"web/src/a.ts:2: docs link a/x#not-a-heading: no heading #not-a-heading"}},
		{name: "missing page", file: "internal/a.go", body: "https://dockmesh.dev/docs/a/y#tls", want: []string{"internal/a.go:1: docs link a/y#tls: page does not exist"}},
		{name: "not a literal", file: "web/src/a.ts", body: "docsUrl(step)", want: []string{"web/src/a.ts:1: docsUrl(step): the argument must be a string literal"}},
		{name: "helper", file: docsURLHelper, body: "export function docsUrl(path: string)"},
		{name: "generated files are skipped", file: "web/src/lib/paraglide/a.ts", body: "docsUrl('gone')"},
		{name: "tests are skipped", file: "web/src/a.test.ts", body: "docsUrl('gone')"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := checkAppLinks(fstest.MapFS{tt.file: {Data: []byte(tt.body)}}, docs)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestAnchors(t *testing.T) {
	got := anchors([]byte("## Set up `dockmesh`\n## 3. Verify\n## A [link](x.md), twice\n## 3. Verify\n"))
	want := map[string]bool{"set-up-dockmesh": true, "3-verify": true, "a-link-twice": true, "3-verify-1": true}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
