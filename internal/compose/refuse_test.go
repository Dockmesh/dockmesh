package compose

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	composetypes "github.com/compose-spec/compose-go/v2/types"
)

func TestRefusedKeys(t *testing.T) {
	tests := []struct{ name, service, refused string }{
		{"build", "build: .", "build"},
		{"build with image", "image: x\n    build: .", "build"},
		{"provider", "provider: {type: awesomecloud}", "provider"},
		{"models", "image: x\n    models: [llm]", "models"},
		{"api socket", "image: x\n    use_api_socket: true", "use_api_socket"},
		{"seccomp file", "image: x\n    security_opt: [\"seccomp=/etc/shadow\"]", "seccomp"},
		{"seccomp file with colon", "image: x\n    security_opt: [\"seccomp:/etc/shadow\"]", "seccomp"},
		{"seccomp without a value", "image: x\n    security_opt: [\"seccomp=\"]", "seccomp"},
		{"hook: api socket", "image: x\n    pre_start: [{command: a, use_api_socket: true}]", "use_api_socket"},
		{"hook: seccomp file", "image: x\n    pre_start: [{command: a, security_opt: [\"seccomp=p.json\"]}]", "seccomp"},
		{"hook label", "image: x\n    labels: {com.docker.compose.hook: pre_start}", "labels: com.docker.compose.hook"},
		{"hook: replace label", "image: x\n    pre_start: [{command: a, labels: {com.docker.compose.replace: x}}]", "labels: com.docker.compose.replace"},
		{"seccomp off", "image: x\n    security_opt: [\"seccomp=unconfined\", \"no-new-privileges:true\"]", ""},
		{"seccomp default", "image: x\n    security_opt: [\"seccomp:builtin\"]", ""},
		{"host access without Dockmesh", "image: x\n    pid: host\n    privileged: true\n    devices: [/dev/null]", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			yaml := "services:\n  web:\n    " + tt.service + "\nmodels: {llm: {model: ai/x}}\n"
			if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			proj, err := LoadProject(WithEngine(t.Context(), EngineCompose), dir, "s", "")
			if err != nil {
				t.Fatal(err)
			}
			_, err = checkProject(proj, EngineCompose)
			if tt.refused == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrNotDeployable) || !strings.Contains(err.Error(), tt.refused) || !strings.Contains(err.Error(), "is not supported. ") {
				t.Fatalf("got %v, want a refusal of %s", err, tt.refused)
			}
		})
	}
}

// The library starts a host plugin for a top-level models:, even when no
// service uses it.
func TestUnusedModelsAndJobsAreDropped(t *testing.T) {
	proj := project(t, "services: {web: {image: x}}\nmodels: {llm: {model: ai/x}}\njobs: {nightly: {image: x, triggers: {manual: true}}}\n")
	if len(proj.Models) == 0 || len(proj.Jobs) == 0 {
		t.Fatal("the project has no models or jobs to drop")
	}
	p, err := libraryProject(proj, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Models) != 0 || len(p.Jobs) != 0 {
		t.Errorf("the library still gets models %v and jobs %v", p.Models, p.Jobs)
	}
}

// reviewedHostAccess are the functions of the compose library that run a
// program, or open a file or a connection of the machine Dockmesh runs on,
// with what keeps a compose file from reaching them. When a new version of
// the library changes the list, look at the code before updating it: it may
// need an entry in RefusedKeys.
var reviewedHostAccess = map[string]string{
	"github.com/docker/cli/cli/config Dir: os.Getenv":                                      "only to look up credentials for a pull, whose request stackView then refuses; Dockmesh passes an empty config",
	"github.com/docker/cli/cli/config getHomeDir: os.UserHomeDir":                          "only to look up credentials for a pull, whose request stackView then refuses; Dockmesh passes an empty config",
	"github.com/docker/cli/cli/config load: os.Open":                                       "only to look up credentials for a pull, whose request stackView then refuses; Dockmesh passes an empty config",
	"github.com/docker/cli/cli/config/configfile GetCredentialsStore: os.Getenv":           "only to look up credentials for a pull, whose request stackView then refuses; Dockmesh passes an empty config",
	"github.com/docker/cli/cli/config/configfile Save: filepath.EvalSymlinks":              "only to look up credentials for a pull, whose request stackView then refuses; Dockmesh passes an empty config",
	"github.com/docker/cli/cli/config/configfile Save: os.CreateTemp":                      "only to look up credentials for a pull, whose request stackView then refuses; Dockmesh passes an empty config",
	"github.com/docker/cli/cli/config/configfile Save: os.MkdirAll":                        "only to look up credentials for a pull, whose request stackView then refuses; Dockmesh passes an empty config",
	"github.com/docker/cli/cli/config/configfile Save: os.Remove":                          "only to look up credentials for a pull, whose request stackView then refuses; Dockmesh passes an empty config",
	"github.com/docker/cli/cli/config/configfile Save: os.Rename":                          "only to look up credentials for a pull, whose request stackView then refuses; Dockmesh passes an empty config",
	"github.com/docker/cli/cli/config/configfile copyFilePermissions: os.Chmod":            "only to look up credentials for a pull, whose request stackView then refuses; Dockmesh passes an empty config",
	"github.com/docker/cli/cli/config/configfile copyFilePermissions: os.Chown":            "only to look up credentials for a pull, whose request stackView then refuses; Dockmesh passes an empty config",
	"github.com/docker/cli/cli/config/configfile copyFilePermissions: os.Stat":             "only to look up credentials for a pull, whose request stackView then refuses; Dockmesh passes an empty config",
	"github.com/docker/cli/cli/config/credentials DetectDefaultStore: exec.LookPath":       "only to look up credentials for a pull, whose request stackView then refuses; Dockmesh passes an empty config",
	"github.com/docker/cli/cli/config/credentials defaultCredentialsStore: exec.LookPath":  "only to look up credentials for a pull, whose request stackView then refuses; Dockmesh passes an empty config",
	"github.com/docker/secrets-engine/client New: http.Client":                             "only to look up credentials for a pull, whose request stackView then refuses",
	"github.com/docker/secrets-engine/client New: http.Transport":                          "only to look up credentials for a pull, whose request stackView then refuses",
	"github.com/docker/secrets-engine/client dialFromPath: net.Dialer":                     "only to look up credentials for a pull, whose request stackView then refuses",
	"github.com/docker/secrets-engine/client/config DesktopSocketPath: os.UserCacheDir":    "only to look up credentials for a pull, whose request stackView then refuses",
	"github.com/docker/secrets-engine/client/config StandaloneSocketPath: os.UserCacheDir": "only to look up credentials for a pull, whose request stackView then refuses",
	"github.com/docker/secrets-engine/client/rpc Call: http.NewRequestWithContext":         "only to look up credentials for a pull, whose request stackView then refuses",
	"internal/desktop NewClient: http.Client":                                              "only with Docker Desktop, at the address its daemon reports",
	"internal/desktop NewClient: http.Transport":                                           "only with Docker Desktop, at the address its daemon reports",
	"internal/desktop ProxyTransport: http.Transport":                                      "only with Docker Desktop, at the address its daemon reports",
	"internal/desktop ProxyTransport: net.Dialer":                                          "only with Docker Desktop, at the address its daemon reports",
	"internal/desktop var: http.Client":                                                    "only with Docker Desktop, at the address its daemon reports",
	"internal/memnet Dial: net.Dialer":                                                     "only with Docker Desktop or tracing from the command line",
	"internal/oci NewResolver: http.Client":                                                "Dockmesh loads the project itself, without remote loaders",
	"internal/projectloader buildProjectOptions: os.Getwd":                                 "Dockmesh loads the project itself",
	"internal/tracing traceClientFromDockerContext: os.Setenv":                             "only the command line sets it up",
	"pkg/remote osDependentCacheDir: os.UserHomeDir":                                       "Dockmesh loads the project itself, without remote loaders",
	"pkg/watch Chdir: os.Chdir":                                                            "only compose watch",
	"pkg/watch Chdir: os.Getwd":                                                            "only compose watch",
	"pkg/watch tearDown: os.Chdir":                                                         "only compose watch",
	"internal/build bakeMetadataPath: os.Stat":                                             "build is refused",
	"internal/build buildWithBake: manager.GetPlugin":                                      "build is refused",
	"internal/build collectBakeResults: os.ReadFile":                                       "build is refused",
	"internal/build doBuildBake: exec.CommandContext":                                      "build is refused",
	"internal/build doBuildBake: os.Environ":                                               "build is refused",
	"internal/build doBuildBake: os.LookupEnv":                                             "build is refused",
	"internal/build doBuildBake: os.Remove":                                                "build is refused",
	"internal/build dockerFilePath: filepath.EvalSymlinks":                                 "build is refused",
	"internal/build getBuildxPlugin: manager.GetPlugin":                                    "build is refused",
	"internal/build prepareClassicBuildContext: os.Open":                                   "build is refused",
	"internal/build prepareClassicBuildContext: os.RemoveAll":                              "build is refused",
	"internal/containerops Exec: exec.Command":                                             "a field of the same name; it runs inside a container",
	"internal/desktop httpProxySocketEndpoint: os.Stat":                                    "only with Docker Desktop, at the address its daemon reports",
	"internal/desktop newRequest: http.NewRequestWithContext":                              "only with Docker Desktop, at the address its daemon reports",
	"internal/devwatch exec: exec.Command":                                                 "only compose watch",
	"internal/devwatch getSyncImplementation: os.LookupEnv":                                "only compose watch",
	"internal/devwatch initialSyncDirectory: filepath.WalkDir":                             "only compose watch",
	"internal/devwatch initialSyncFiles: os.Stat":                                          "only compose watch",
	"internal/paths IsChild: os.Stat":                                                      "only compose watch",
	"internal/projectloader buildProjectOptions: os.LookupEnv":                             "Dockmesh loads the project itself",
	"internal/provider getPluginBinaryPath: exec.LookPath":                                 "provider is refused",
	"internal/provider getPluginBinaryPath: manager.GetPlugin":                             "provider is refused",
	"internal/provider getPluginMetadata: exec.Command":                                    "provider is refused",
	"internal/provider getPluginMetadata: os.MkdirAll":                                     "provider is refused",
	"internal/provider getPluginMetadata: os.WriteFile":                                    "provider is refused",
	"internal/provider setupPluginCommand: exec.CommandContext":                            "provider is refused",
	"internal/publish envFileLayers: os.ReadFile":                                          "only compose publish",
	"internal/publish localExtendsParent: os.Stat":                                         "only compose publish",
	"internal/publish processFile: os.ReadFile":                                            "only compose publish",
	"internal/publish processFile: os.Stat":                                                "only compose publish",
	"internal/publish scanEnvFiles: os.Stat":                                               "only compose publish",
	"internal/relay relayImage: os.Getenv":                                                 "provider is refused",
	"internal/sync Sync: os.Stat":                                                          "only compose watch",
	"internal/sync entriesForPath: filepath.Walk":                                          "only compose watch",
	"internal/sync entriesForPath: os.Readlink":                                            "only compose watch",
	"internal/sync entriesForPath: os.Stat":                                                "only compose watch",
	"internal/sync writeEntry: os.Open":                                                    "only compose watch",
	"internal/tracing traceClientFromEnv: os.Environ":                                      "only the command line sets it up",
	"pkg/compose ConfigureModel: exec.CommandContext":                                      "models is refused, and libraryProject drops the top-level one",
	"pkg/compose ListModels: exec.CommandContext":                                          "models is refused, and libraryProject drops the top-level one",
	"pkg/compose PullModel: exec.CommandContext":                                           "models is refused, and libraryProject drops the top-level one",
	"pkg/compose SetModelVariables: exec.CommandContext":                                   "models is refused, and libraryProject drops the top-level one",
	"pkg/compose buildContainerSecretMounts: os.Stat":                                      "only whether the file exists, for a warning",
	"pkg/compose newModelAPI: manager.GetPlugin":                                           "models is refused, and libraryProject drops the top-level one",
	"pkg/compose parseSecurityOpts: os.ReadFile":                                           "a seccomp file is refused, for services and hooks",
	"pkg/compose propagateDockerEndpoint: os.MkdirTemp":                                    "only for build and models, both refused",
	"pkg/compose propagateDockerEndpoint: os.RemoveAll":                                    "only for build and models, both refused",
	"pkg/compose propagateDockerEndpoint: os.WriteFile":                                    "only for build and models, both refused",
	"pkg/remote Load: os.Stat":                                                             "Dockmesh loads the project itself, without remote loaders",
	"pkg/remote cacheDir: os.LookupEnv":                                                    "Dockmesh loads the project itself, without remote loaders",
	"pkg/remote cacheDir: os.MkdirAll":                                                     "Dockmesh loads the project itself, without remote loaders",
	"pkg/remote cacheEntryMatches: os.ReadFile":                                            "Dockmesh loads the project itself, without remote loaders",
	"pkg/remote checkout: exec.CommandContext":                                             "Dockmesh loads the project itself, without remote loaders",
	"pkg/remote checkout: os.MkdirAll":                                                     "Dockmesh loads the project itself, without remote loaders",
	"pkg/remote checkout: os.MkdirTemp":                                                    "Dockmesh loads the project itself, without remote loaders",
	"pkg/remote checkout: os.RemoveAll":                                                    "Dockmesh loads the project itself, without remote loaders",
	"pkg/remote checkout: os.Rename":                                                       "Dockmesh loads the project itself, without remote loaders",
	"pkg/remote checkout: os.Stat":                                                         "Dockmesh loads the project itself, without remote loaders",
	"pkg/remote findFile: os.Stat":                                                         "Dockmesh loads the project itself, without remote loaders",
	"pkg/remote gitCommandEnv: os.Environ":                                                 "Dockmesh loads the project itself, without remote loaders",
	"pkg/remote gitRemoteLoaderEnabled: os.Getenv":                                         "Dockmesh loads the project itself, without remote loaders",
	"pkg/remote moveCacheEntry: os.MkdirTemp":                                              "Dockmesh loads the project itself, without remote loaders",
	"pkg/remote moveCacheEntry: os.RemoveAll":                                              "Dockmesh loads the project itself, without remote loaders",
	"pkg/remote moveCacheEntry: os.Rename":                                                 "Dockmesh loads the project itself, without remote loaders",
	"pkg/remote ociRemoteLoaderEnabled: os.Getenv":                                         "Dockmesh loads the project itself, without remote loaders",
	"pkg/remote pullComposeArtifact: os.MkdirAll":                                          "Dockmesh loads the project itself, without remote loaders",
	"pkg/remote pullComposeArtifact: os.MkdirTemp":                                         "Dockmesh loads the project itself, without remote loaders",
	"pkg/remote pullComposeArtifact: os.RemoveAll":                                         "Dockmesh loads the project itself, without remote loaders",
	"pkg/remote pullComposeArtifact: os.Stat":                                              "Dockmesh loads the project itself, without remote loaders",
	"pkg/remote pullComposeFiles: os.MkdirAll":                                             "Dockmesh loads the project itself, without remote loaders",
	"pkg/remote resolveGitRef: exec.CommandContext":                                        "Dockmesh loads the project itself, without remote loaders",
	"pkg/remote writeCacheEntryManifest: os.Mkdir":                                         "Dockmesh loads the project itself, without remote loaders",
	"pkg/remote writeCacheEntryManifest: os.WriteFile":                                     "Dockmesh loads the project itself, without remote loaders",
	"pkg/remote writeComposeFile: os.OpenFile":                                             "Dockmesh loads the project itself, without remote loaders",
	"pkg/remote writeEnvFile: os.Create":                                                   "Dockmesh loads the project itself, without remote loaders",
	"pkg/watch CopyFile: os.ReadFile":                                                      "only compose watch",
	"pkg/watch DesiredWindowsBufferSize: os.Getenv":                                        "only compose watch",
	"pkg/watch LoadDockerIgnore: os.Open":                                                  "only compose watch",
	"pkg/watch MkdirAll: os.MkdirAll":                                                      "only compose watch",
	"pkg/watch NewDeterministicDir: os.Mkdir":                                              "only compose watch",
	"pkg/watch NewDir: os.MkdirTemp":                                                       "only compose watch",
	"pkg/watch NewDirAtRoot: filepath.EvalSymlinks":                                        "only compose watch",
	"pkg/watch NewDirAtRoot: os.MkdirTemp":                                                 "only compose watch",
	"pkg/watch NewDirAtSlashTmp: filepath.EvalSymlinks":                                    "only compose watch",
	"pkg/watch NewFile: os.CreateTemp":                                                     "only compose watch",
	"pkg/watch ReadFile: os.ReadFile":                                                      "only compose watch",
	"pkg/watch Rm: os.RemoveAll":                                                           "only compose watch",
	"pkg/watch Start: os.Stat":                                                             "only compose watch",
	"pkg/watch TearDown: os.RemoveAll":                                                     "only compose watch",
	"pkg/watch TempDir: os.MkdirTemp":                                                      "only compose watch",
	"pkg/watch WriteFile: os.MkdirAll":                                                     "only compose watch",
	"pkg/watch WriteFile: os.WriteFile":                                                    "only compose watch",
	"pkg/watch WriteSymlink: os.MkdirAll":                                                  "only compose watch",
	"pkg/watch WriteSymlink: os.Symlink":                                                   "only compose watch",
	"pkg/watch greatestExistingAncestor: os.Stat":                                          "only compose watch",
	"pkg/watch loop: filepath.WalkDir":                                                     "only compose watch",
	"pkg/watch shouldNotify: os.Lstat":                                                     "only compose watch",
	"pkg/watch watchRecursively: filepath.WalkDir":                                         "only compose watch",
}

// hostAccess are the calls that reach the host.
var hostAccess = map[string][]string{
	"os": {"Open", "OpenFile", "ReadFile", "ReadDir", "Create", "CreateTemp", "Mkdir", "MkdirAll", "MkdirTemp",
		"WriteFile", "Stat", "Lstat", "Remove", "RemoveAll", "Rename", "Getenv", "LookupEnv", "Environ", "StartProcess", "DirFS", "OpenRoot", "Readlink", "Symlink", "Link", "Chmod", "Chown", "UserHomeDir", "UserCacheDir", "Setenv", "Chdir", "Getwd"},
	"exec":     {"Command", "CommandContext", "LookPath"},
	"net":      {"Dial", "DialTimeout", "Dialer", "Listen"},
	"http":     {"Get", "Post", "Head", "PostForm", "NewRequest", "NewRequestWithContext", "Client", "Transport", "DefaultClient"},
	"plugin":   {"Open"},
	"syscall":  {"Exec", "ForkExec"},
	"manager":  {"GetPlugin", "ListPlugins", "PluginRunCommand"},
	"filepath": {"Walk", "WalkDir", "Glob", "EvalSymlinks"},
}

func TestHostAccessIsReviewed(t *testing.T) {
	const module = "github.com/docker/compose/v5/"
	// Every package of the library that Dockmesh links, and those it gets
	// registry credentials from.
	out, err := exec.CommandContext(t.Context(), "go", "list", "-deps", "-f", "{{.ImportPath}} {{.Dir}}", module+"pkg/compose").Output()
	if err != nil {
		t.Fatalf("find the library: %v", err)
	}
	var files []string
	pkgOf := map[string]string{}
	for line := range strings.Lines(string(out)) {
		path, dir, _ := strings.Cut(strings.TrimSpace(line), " ")
		if !strings.HasPrefix(path, module) && !strings.HasPrefix(path, "github.com/docker/cli/cli/config") && !strings.HasPrefix(path, "github.com/docker/secrets-engine") {
			continue
		}
		fs, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range fs {
			pkgOf[f] = strings.TrimPrefix(path, module)
		}
		files = append(files, fs...)
	}
	if len(files) < 60 {
		t.Fatalf("only %d files found", len(files))
	}
	found := map[string]bool{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") || strings.HasSuffix(f, "_windows.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			name := pkgOf[f] + " var"
			if fn, ok := decl.(*ast.FuncDecl); ok {
				name = pkgOf[f] + " " + fn.Name.Name
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if pkg, ok := sel.X.(*ast.Ident); ok && slices.Contains(hostAccess[pkg.Name], sel.Sel.Name) {
					found[name+": "+pkg.Name+"."+sel.Sel.Name] = true
				}
				return true
			})
		}
	}
	for f := range found {
		if reviewedHostAccess[f] == "" {
			t.Errorf("new host access in the compose library, not reviewed: %s", f)
		}
	}
	for f := range reviewedHostAccess {
		if !found[f] {
			t.Errorf("reviewed, but gone from the compose library: %s", f)
		}
	}
}

// Keys the library passes to the Docker API or only reads for itself are
// listed as reviewed, so an update of compose-go can't add one unseen.
func TestComposeKeysAreReviewed(t *testing.T) {
	raw, err := os.ReadFile("testdata/reviewed-compose-keys.txt")
	if err != nil {
		t.Fatal(err)
	}
	reviewed := strings.Fields(string(raw))
	var have []string
	var add func(prefix string, typ reflect.Type)
	add = func(prefix string, typ reflect.Type) {
		for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice || typ.Kind() == reflect.Map {
			typ = typ.Elem()
		}
		if typ.Kind() != reflect.Struct {
			return
		}
		for i := range typ.NumField() {
			f := typ.Field(i)
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			switch {
			case name == "-" || !f.IsExported():
			case f.Anonymous:
				add(prefix, f.Type)
			case name != "":
				have = append(have, prefix+name)
				if name != "services" && name != "jobs" {
					add(prefix+name+".", f.Type)
				}
			}
		}
	}
	add("", reflect.TypeFor[composetypes.Project]())
	add("services.", reflect.TypeFor[composetypes.ServiceConfig]())
	slices.Sort(have)
	have = slices.Compact(have)
	if os.Getenv("UPDATE_REVIEWED_KEYS") != "" {
		if err := os.WriteFile("testdata/reviewed-compose-keys.txt", []byte(strings.Join(have, "\n")+"\n"), 0o644); err != nil { //nolint:gosec // committed file
			t.Fatal(err)
		}
		return
	}
	for _, k := range have {
		if !slices.Contains(reviewed, k) {
			t.Errorf("%s is new in compose-go: check whether the compose library reads files, runs programs or hands out credentials for it (see RefusedKeys), then add it to testdata/reviewed-compose-keys.txt", k)
		}
	}
	for _, k := range reviewed {
		if !slices.Contains(have, k) {
			t.Errorf("%s is gone from compose-go", k)
		}
	}
}
