// Command compose-corpus deploys every compose file of a set twice on the
// same Docker host, once with a pinned docker compose and once through the
// Dockmesh API, and reports where the results differ. See README.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

type options struct {
	root      string
	set       string
	only      string
	skipLarge bool
	compose   string
	out       string
	work      string
	parallel  int
	limit     time.Duration

	dockmeshBin string
	url         string
	caCert      string
	host        string
	stacksRoot  string
	stackDirs   string
	prefix      string
	dropImages  bool
	updateKnown bool
	engine      string
}

func main() {
	var o options
	flag.StringVar(&o.root, "root", "test/compose-corpus", "directory with the case sets, the rule files and compose.version")
	flag.StringVar(&o.set, "set", "fixtures", "case set: fixtures or realworld")
	flag.StringVar(&o.only, "only", "", "comma-separated case names (default: all of the set)")
	flag.BoolVar(&o.skipLarge, "skip-large", false, "leave out the cases that need about 4 GB of memory")
	flag.StringVar(&o.compose, "compose", "", "docker compose binary; its version must be the one in compose.version")
	flag.StringVar(&o.out, "out", "compose-corpus-report", "directory for report.md and report.json")
	flag.StringVar(&o.work, "work", "", "directory for the projects docker compose deploys (default: a temporary one)")
	flag.IntVar(&o.parallel, "parallel", 1, "cases to run at the same time")
	flag.DurationVar(&o.limit, "limit", 2*time.Hour, "stop starting new cases after this time; the rest is SKIPPED")
	flag.StringVar(&o.dockmeshBin, "dockmesh-bin", "", "start a throwaway Dockmesh from this binary")
	flag.StringVar(&o.url, "url", "", "use a running Dockmesh; the API token comes from DOCKMESH_TOKEN")
	flag.StringVar(&o.caCert, "ca-cert", "", "with -url: certificate (PEM) to trust for the API, for a server with its own one")
	flag.StringVar(&o.host, "host", "local", "with -url: ID of the Dockmesh host this command runs on")
	flag.StringVar(&o.stacksRoot, "stacks-root", "", "with -url: the server's stacks directory, when it is on this machine; cases with extra files need it")
	flag.StringVar(&o.stackDirs, "stack-dirs", "", "with -url: the directory on this host that holds the stack directories")
	flag.StringVar(&o.prefix, "prefix", "corpus-dm-", "start of the stack names in Dockmesh, corpus-<word>-; runs on several hosts of one server need different ones")
	flag.BoolVar(&o.dropImages, "drop-images", false, "remove the images a case pulled once no later case needs them (needs -parallel 1)")
	flag.BoolVar(&o.updateKnown, "update-known", false, "rewrite the entries of the compared cases in the engine's known-gaps file with the result of this run")
	flag.StringVar(&o.engine, "engine", "classic", "compose engine the Dockmesh host uses: classic or compose; with -url it has to be set already")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	ok, err := run(ctx, o)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "compose-corpus:", err)
		os.Exit(2)
	}
	if !ok {
		os.Exit(1)
	}
}

func run(ctx context.Context, o options) (bool, error) {
	if (o.dockmeshBin == "") == (o.url == "") {
		return false, errors.New("set either -dockmesh-bin or -url")
	}
	// Clean-up removes whatever has these names, volumes included.
	if !stackPrefix.MatchString(o.prefix) || o.prefix == composePrefix {
		return false, fmt.Errorf("-prefix must look like corpus-<word>- and not be %s", composePrefix)
	}
	for _, path := range []*string{&o.compose, &o.stacksRoot, &o.stackDirs} {
		if *path != "" {
			abs, err := filepath.Abs(*path)
			if err != nil {
				return false, err
			}
			*path = abs
		}
	}
	if o.dropImages && o.parallel > 1 {
		return false, errors.New("-drop-images needs -parallel 1")
	}
	cases, err := loadCases(filepath.Join(o.root, o.set), o.only, o.skipLarge)
	if err != nil {
		return false, err
	}
	known, ok := knownFiles[o.engine]
	if !ok {
		return false, fmt.Errorf("-engine must be classic or compose, not %q", o.engine)
	}
	rules, err := loadRules(o.root, known)
	if err != nil {
		return false, err
	}
	version, err := checkCompose(ctx, o)
	if err != nil {
		return false, err
	}
	if o.work == "" {
		if o.work, err = os.MkdirTemp("", "compose-corpus-"); err != nil {
			return false, err
		}
		defer removeTree(context.WithoutCancel(ctx), o.work)
	}
	if o.work, err = filepath.Abs(o.work); err != nil {
		return false, err
	}

	var dm *dockmesh
	if o.dockmeshBin != "" {
		if err := os.MkdirAll(o.work, 0o700); err != nil {
			return false, err
		}
		dir, err := os.MkdirTemp(o.work, "server-")
		if err != nil {
			return false, err
		}
		defer removeTree(context.WithoutCancel(ctx), dir)
		srv, err := startServer(ctx, o.dockmeshBin, dir)
		if err != nil {
			return false, err
		}
		defer srv.stop()
		dm = srv.client
		if err := dm.request(ctx, http.MethodPut, "/hosts/local/compose-engine", nil, map[string]string{"engine": o.engine}, nil); err != nil {
			return false, err
		}
	} else {
		dm = &dockmesh{url: strings.TrimRight(o.url, "/"), token: os.Getenv("DOCKMESH_TOKEN"), host: o.host,
			stacksRoot: o.stacksRoot, stackDirs: o.stackDirs}
		if dm.stackDirs == "" {
			dm.stackDirs = o.stacksRoot
		}
		if o.caCert != "" {
			if err := dm.trust(o.caCert); err != nil {
				return false, err
			}
		}
		if err := dm.request(ctx, http.MethodGet, "/stacks", nil, nil, nil); err != nil {
			return false, err
		}
	}
	dm.prefix = o.prefix
	dc := &dockerCompose{bin: o.compose, work: filepath.Join(o.work, "compose")}

	rep := &report{Set: o.set, Compose: version, Docker: dockerVersion(ctx), Dockmesh: dm.version(ctx), Host: dm.host,
		Started: time.Now().UTC().Truncate(time.Second), Cases: make([]*caseResult, len(cases))}
	deadline := time.Now().Add(o.limit)
	var images *imageCleaner
	if o.dropImages {
		images = newImageCleaner(ctx, cases)
	}
	slots := make(chan struct{}, max(o.parallel, 1))
	var wg sync.WaitGroup
	for i, c := range cases {
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-slots; wg.Done() }()
			var r *caseResult
			switch {
			case ctx.Err() != nil:
				r = skipped(c, interrupted)
			case time.Now().After(deadline):
				r = skipped(c, "the time limit of the run was reached")
			default:
				r = runCase(ctx, c, dc, dm)
			}
			images.done(context.WithoutCancel(ctx), i)
			r.judge(rules)
			rep.Cases[i] = r
			fmt.Printf("%-13s %-28s %4ds  %s\n", r.Status, c.Name, r.Seconds, r.summary())
			for _, d := range r.Diffs {
				if d.Class == gap && !d.Known {
					fmt.Printf("  new gap: %s / %s: docker compose %s, Dockmesh %s\n", d.Object, d.Field, d.Compose, d.Dockmesh)
				}
			}
			for _, s := range r.Stale {
				fmt.Printf("  no longer different: %s\n", s)
			}
		}()
	}
	wg.Wait()
	rep.finish()
	if err := rep.write(o.out); err != nil {
		return false, err
	}
	if o.updateKnown {
		if err := updateKnown(filepath.Join(o.root, known), rules, rep.Cases); err != nil {
			return false, err
		}
	}
	fmt.Println(rep.verdict())
	return rep.OK, nil
}
