package config

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	with := func(change func(*File)) File {
		f := Defaults()
		change(&f)
		return f
	}
	tests := []struct {
		name, in string
		want     File
		err      string // part of the error; "" for none
	}{
		{"no content", "", Defaults(), ""},
		{"comments only", "# nothing yet\n", Defaults(), ""},
		{"an empty document", "---\n", Defaults(), ""},
		{"the defaults written out", "version: 1\nengine: auto\ncoordinator: auto\napply_on: pr\nmode: aggressive\nproxy: off\nallow_untested_engine: false\n", Defaults(), ""},
		{"quoted values", "version: \"1\"\nproxy: \"off\"\nengine: 'tofu'\n", with(func(f *File) { f.Engine = "tofu" }), ""},
		{"engine terraform", "engine: terraform", with(func(f *File) { f.Engine = "terraform" }), ""},
		{"engine tofu", "engine: tofu", with(func(f *File) { f.Engine = "tofu" }), ""},
		{"coordinator s3", "coordinator: s3://bucket/tfbraid/v1/prod", with(func(f *File) { f.Coordinator = "s3://bucket/tfbraid/v1/prod" }), ""},
		{"coordinator sqlite", "coordinator: sqlite:/var/lib/tfbraid/log.db", with(func(f *File) { f.Coordinator = "sqlite:/var/lib/tfbraid/log.db" }), ""},
		{"untested engines allowed", "allow_untested_engine: true", with(func(f *File) { f.AllowUntestedEngine = true }), ""},
		{"inputs", "inputs: [terraform.tfvars, build]", with(func(f *File) { f.Inputs = []string{"terraform.tfvars", "build"} }), ""},
		{"inputs as a block", "inputs:\n  - env/prod.tfvars\n  - \"dist/lambda.zip\"\n  - ./gen/\n",
			with(func(f *File) { f.Inputs = []string{"env/prod.tfvars", "dist/lambda.zip", "./gen/"} }), ""},
		{"no inputs", "inputs: []", Defaults(), ""},
		{"a place for a refused state", "keep_state: /mnt/encrypted/tfbraid", with(func(f *File) { f.KeepState = "/mnt/encrypted/tfbraid" }), ""},
		{"a place in the root module", "keep_state: .tfbraid-kept", with(func(f *File) { f.KeepState = ".tfbraid-kept" }), ""},

		{"files of Git LFS to leave", "lfs: {leave: [assets, docs/media/, ./a b/c, logo.png, '[x]/y']}", with(func(f *File) { f.LeaveLFS = []string{"assets", "docs/media", "a b/c", "logo.png", "[x]/y"} }), ""},
		{"none to leave", "lfs:\n  leave: []", Defaults(), ""},

		{"lfs without a value", "lfs:", File{}, "line 1: lfs: want fields"},
		{"lfs as a list", "lfs: [assets]", File{}, "lfs: want fields"},
		{"lfs without fields", "lfs: {}", File{}, "lfs: want fields"},
		{"lfs with another field", "lfs: {url: 'https://host'}", File{}, `lfs: unknown field "url": the field is leave`},
		{"lfs with one field more", "lfs:\n  leave: [a]\n  leave: [b]", File{}, "lfs: line 3: only the field leave"},
		{"leave as one value", "lfs: {leave: assets}", File{}, "lfs: leave: want a list of files and directories"},
		{"leave without a value", "lfs: {leave: }", File{}, "lfs: leave: want a list of files and directories"},
		{"leave with a list in it", "lfs:\n  leave:\n    - a\n    - [b]", File{}, "lfs: leave: line 4: want a file or directory"},
		{"leave nothing by name", "lfs: {leave: ['']}", File{}, `lfs: leave: "": want a file or directory`},
		{"leave everything", "lfs: {leave: [a/.., .]}", File{}, `lfs: leave: "a/..": want a file or directory`},
		{"leave the top", "lfs: {leave: [./]}", File{}, `lfs: leave: "./": want a file or directory`},
		{"leave something outside", "lfs: {leave: [../a]}", File{}, `lfs: leave: "../a": want a file or directory`},
		{"leave by a way back", "lfs: {leave: [a/../b]}", File{}, `lfs: leave: "a/../b": want a file or directory`},
		{"leave an absolute path", "lfs: {leave: [/a]}", File{}, `lfs: leave: "/a": want a file or directory`},
		{"leave a pattern", "lfs: {leave: ['docs/*']}", File{}, `lfs: leave: "docs/*": want the name of a file or directory`},
		{"leave with backslashes", "lfs: {leave: ['docs\\media']}", File{}, `want the name of a file or directory`},

		{"an unknown field", "engine: tofu\nengin: tofu\n", File{}, `line 2: unknown field "engin"`},
		{"an unknown field with a list", "policies: [a, b]", File{}, `unknown field "policies"`},
		{"a field twice", "engine: tofu\nengine: terraform\n", File{}, `line 2: field "engine" is set twice`},
		{"version 2", "version: 2", File{}, `version: "2" is not supported`},
		{"version as text", "version: one", File{}, `version: "one" is not supported`},
		{"an engine that is a path", "engine: /usr/bin/tofu", File{}, `engine: "/usr/bin/tofu" is not one of terraform, tofu, auto`},
		{"an engine without a value", "engine:", File{}, "engine: want one value"},
		{"an engine that is a list", "engine: [tofu]", File{}, "engine: want one value"},
		{"a coordinator by kind only", "coordinator: s3", File{}, `coordinator: want s3://bucket/prefix, gcs://bucket/prefix, azblob://account/container/prefix, postgres://host:port/database/schema, or sqlite:path, or auto`},
		{"a gcs coordinator", "coordinator: gcs://bucket/tfbraid/v1/prod", with(func(f *File) { f.Coordinator = "gcs://bucket/tfbraid/v1/prod" }), ""},
		{"a gcs coordinator without a bucket", "coordinator: gcs://", File{}, "want s3://bucket/prefix, gcs://bucket/prefix"},
		{"a gcs coordinator as gsutil writes it", "coordinator: gs://bucket/p", File{}, `coordinator: a coordinator in Google Cloud Storage is written gcs://bucket/prefix`},
		{"an azblob coordinator", "coordinator: azblob://account/container/v1/prod", with(func(f *File) { f.Coordinator = "azblob://account/container/v1/prod" }), ""},
		{"an azblob coordinator without a container", "coordinator: azblob://account", File{}, "want s3://bucket/prefix"},
		{"an azblob coordinator without an account", "coordinator: azblob:///container/p", File{}, "want s3://bucket/prefix"},
		{"an azblob coordinator as the backend is called", "coordinator: azurerm://account/container/p", File{}, "is written azblob://account/container/prefix"},
		{"a postgres coordinator", "coordinator: postgres://db.example.com:5432/tfbraid/prod", with(func(f *File) { f.Coordinator = "postgres://db.example.com:5432/tfbraid/prod" }), ""},
		{"a postgres coordinator without a port", "coordinator: postgres://db.example.com/tfbraid/prod", with(func(f *File) { f.Coordinator = "postgres://db.example.com/tfbraid/prod" }), ""},
		{"a postgres coordinator without a schema", "coordinator: postgres://db.example.com/tfbraid", File{}, "is written postgres://host:port/database/schema"},
		{"a postgres coordinator with a role", "coordinator: postgres://role@db.example.com/tfbraid/prod", File{}, "no user, no password, and no option"},
		{"a postgres coordinator as libpq also takes it", "coordinator: postgresql://db.example.com/tfbraid/prod", File{}, "is written postgres://host:port/database/schema"},
		{"a coordinator of an unknown kind", "coordinator: redis://host", File{}, "want s3://bucket/prefix"},
		{"an s3 coordinator without a bucket", "coordinator: s3://", File{}, "want s3://bucket/prefix"},
		{"a sqlite coordinator without a path", "coordinator: 'sqlite:'", File{}, "want s3://bucket/prefix"},
		{"apply_on merge", "apply_on: merge", File{}, `apply_on: "merge" is not built yet`},
		{"apply_on unknown", "apply_on: push", File{}, `apply_on: "push" is not one of pr, merge`},
		{"mode strict", "mode: strict", func() File { f := Defaults(); f.Mode = "strict"; return f }(), ""},
		{"mode aggressive", "mode: aggressive", Defaults(), ""},
		{"mode beside lfs", "lfs:\n  leave: [docs]\nmode: strict\n", func() File { f := Defaults(); f.Mode, f.LeaveLFS = "strict", []string{"docs"}; return f }(), ""},
		{"mode unknown", "mode: careful", File{}, `mode: "careful" is not one of aggressive, strict`},
		{"proxy observe", "proxy: observe", func() File { f := Defaults(); f.Proxy = "observe"; return f }(), ""},
		{"proxy observe-writes", "proxy: observe-writes", func() File { f := Defaults(); f.Proxy = "observe-writes"; return f }(), ""},
		{"proxy enforce", "proxy: enforce", func() File { f := Defaults(); f.Proxy = "enforce"; return f }(), ""},
		{"proxy as a boolean", "proxy: false", File{}, `proxy: "false" is not one of off, observe, observe-writes, enforce`},
		{"allow_untested_engine as a word", "allow_untested_engine: yes", File{}, `allow_untested_engine: "yes" is not true or false`},
		{"allow_untested_engine as text", "allow_untested_engine: \"true\"", File{}, "is not true or false"},
		{"keep_state without a value", "keep_state:", File{}, "keep_state: want one value"},
		{"keep_state as a list", "keep_state: [a, b]", File{}, "keep_state: want one value"},
		{"keep_state as a switch", "keep_state: true", File{}, `keep_state: "true" is not the path of a directory`},
		{"keep_state empty", "keep_state: ''", File{}, `keep_state: "" is not the path of a directory`},
		{"keep_state in a home directory", "keep_state: ~/kept", File{}, `keep_state: "~/kept": no home directory is put in for ~`},
		{"keep_state twice", "keep_state: a\nkeep_state: b", File{}, `line 2: field "keep_state" is set twice`},
		{"inputs as one value", "inputs: terraform.tfvars", File{}, "line 1: inputs: want a list of paths"},
		{"inputs without a value", "inputs:", File{}, "inputs: want a list of paths"},
		{"inputs as fields", "inputs: {path: terraform.tfvars}", File{}, "inputs: want a list of paths"},
		{"an input that is a list", "inputs:\n  - a.tfvars\n  - [b.tfvars]\n", File{}, "inputs: line 3: want a path"},
		{"an input without a value", "inputs:\n  - a.tfvars\n  -\n", File{}, "inputs: line 3: want a path"},
		{"an empty input", "inputs: ['']", File{}, `inputs: input "": want the path of a file or directory inside the root module`},
		{"an input outside the root module", "engine: tofu\ninputs: [ok.tfvars, ../shared.tfvars]", File{}, `line 2: inputs: input "../shared.tfvars": want the path of a file or directory inside the root module`},
		{"an input that leaves and comes back", "inputs: [build/../../x]", File{}, `input "build/../../x": want the path`},
		{"an input by an absolute path", "inputs: [/etc/terraform.tfvars]", File{}, `input "/etc/terraform.tfvars": want the path`},
		{"the root module as an input", "inputs: [.]", File{}, `input ".": want the path`},
		{"an input of the private workspace", "inputs: [.terraform/modules]", File{}, `input ".terraform/modules": tfbraid makes ".terraform" itself`},
		{"the state as an input", "inputs: [./terraform.tfstate]", File{}, `input "./terraform.tfstate": tfbraid makes "terraform.tfstate" itself`},
		{"inputs twice", "inputs: [a]\ninputs: [b]", File{}, `line 2: field "inputs" is set twice`},
		{"a list", "- engine: tofu", File{}, "want fields"},
		{"text", "tofu", File{}, "want fields"},
		{"two documents", "engine: tofu\n---\nengine: terraform\n", File{}, "want one YAML document"},
		{"not YAML", "engine: [", File{}, "yaml:"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Parse([]byte(tt.in))
			switch {
			case tt.err == "" && err != nil:
				t.Fatalf("Parse: %v", err)
			case tt.err == "":
				if !reflect.DeepEqual(got, tt.want) {
					t.Errorf("Parse = %+v, want %+v", got, tt.want)
				}
			case err == nil || !strings.Contains(err.Error(), tt.err):
				t.Errorf("Parse: error %v, want one with %q", err, tt.err)
			}
		})
	}
}

func TestStrictComesFromTheFileAlone(t *testing.T) {
	anything := func(string) string { return "strict" }
	if Resolve(Defaults(), Options{}, "", anything).Strict {
		t.Error("strict without the file")
	}
	f := Defaults()
	f.Mode = "strict"
	if !Resolve(f, Options{}, "", func(string) string { return "" }).Strict {
		t.Error("the file does not count")
	}
}

func TestResolve(t *testing.T) {
	yes, no := true, false
	file := func(engine, coordinator string, untested bool) File {
		f := Defaults()
		f.Engine, f.Coordinator, f.AllowUntestedEngine = engine, coordinator, untested
		return f
	}
	inputs := func(paths ...string) File {
		f := Defaults()
		f.Inputs = paths
		return f
	}
	keep := func(dir string) File {
		f := Defaults()
		f.KeepState = dir
		return f
	}
	absolute := filepath.Join(t.TempDir(), "kept")
	tests := []struct {
		name string
		file File
		opt  Options
		env  map[string]string
		want Settings
	}{
		{"nothing set: the defaults", Defaults(), Options{}, nil, Settings{}},
		{"a file made of nothing", File{}, Options{}, nil, Settings{}},
		{"the file wins over the default", file("tofu", "s3://file/p", true), Options{}, nil,
			Settings{Engine: "tofu", Coordinator: "s3://file/p", AllowUntestedEngine: true}},
		{"the environment wins over the file", file("tofu", "s3://file/p", false), Options{},
			map[string]string{"TFBRAID_ENGINE": "/env/terraform", "TFBRAID_COORDINATOR": "s3://env/p"},
			Settings{Engine: "/env/terraform", Coordinator: "s3://env/p"}},
		{"the environment wins over the default", Defaults(), Options{},
			map[string]string{"TFBRAID_ENGINE": "/env/terraform", "TFBRAID_COORDINATOR": "s3://env/p"},
			Settings{Engine: "/env/terraform", Coordinator: "s3://env/p"}},
		{"an option wins over the environment and the file", file("tofu", "s3://file/p", false),
			Options{Engine: "/opt/tofu", Coordinator: "sqlite:opt.db"},
			map[string]string{"TFBRAID_ENGINE": "/env/terraform", "TFBRAID_COORDINATOR": "s3://env/p"},
			Settings{Engine: "/opt/tofu", Coordinator: "sqlite:opt.db"}},
		{"an option wins over the file", file("tofu", "s3://file/p", false),
			Options{Engine: "/opt/tofu", Coordinator: "sqlite:opt.db"}, nil,
			Settings{Engine: "/opt/tofu", Coordinator: "sqlite:opt.db"}},
		{"each setting on its own: engine by option, coordinator by file", file("tofu", "s3://file/p", false),
			Options{Engine: "/opt/tofu"}, nil, Settings{Engine: "/opt/tofu", Coordinator: "s3://file/p"}},
		{"each setting on its own: engine by file, coordinator by environment", file("tofu", "s3://file/p", false),
			Options{}, map[string]string{"TFBRAID_COORDINATOR": "s3://env/p"}, Settings{Engine: "tofu", Coordinator: "s3://env/p"}},
		{"an option says the default against the file", file("tofu", "s3://file/p", true),
			Options{Engine: "auto", Coordinator: "auto", AllowUntestedEngine: &no}, nil, Settings{}},
		{"an option says the default against the environment", Defaults(), Options{Engine: "auto", Coordinator: "auto"},
			map[string]string{"TFBRAID_ENGINE": "/env/terraform", "TFBRAID_COORDINATOR": "s3://env/p"}, Settings{}},
		{"the environment says the default against the file", file("tofu", "s3://file/p", false), Options{},
			map[string]string{"TFBRAID_ENGINE": "auto", "TFBRAID_COORDINATOR": "auto"}, Settings{}},
		{"an option allows untested engines against the file", Defaults(), Options{AllowUntestedEngine: &yes}, nil,
			Settings{AllowUntestedEngine: true}},

		// Inputs: the option adds to the file, and nothing takes away.
		{"inputs of the file", inputs("a.tfvars", "build"), Options{}, nil, Settings{Inputs: []string{"a.tfvars", "build"}}},
		{"inputs of the option", Defaults(), Options{Inputs: []string{"b.tfvars"}}, nil, Settings{Inputs: []string{"b.tfvars"}}},
		{"the option adds to the file", inputs("a.tfvars", "build"), Options{Inputs: []string{"b.tfvars", "a.tfvars"}}, nil,
			Settings{Inputs: []string{"a.tfvars", "build", "b.tfvars", "a.tfvars"}}},
		{"the environment has no inputs", inputs("a.tfvars"), Options{},
			map[string]string{"TFBRAID_INPUTS": "c.tfvars", "TFBRAID_INPUT": "c.tfvars"}, Settings{Inputs: []string{"a.tfvars"}}},

		// Where a refused state is kept: nowhere, unless the file or the
		// option names a place. A relative place of the file is in the root
		// module, and one of the option is where the command runs.
		{"a place of the file, in the root module", keep("kept"), Options{}, nil, Settings{KeepState: filepath.Join("root", "kept")}},
		{"a place of the file, anywhere", keep(absolute), Options{}, nil, Settings{KeepState: absolute}},
		{"a place of the option", Defaults(), Options{KeepState: "here"}, nil, Settings{KeepState: "here"}},
		{"the option wins over the file", keep("kept"), Options{KeepState: "here"}, nil, Settings{KeepState: "here"}},
		{"the environment has no place", Defaults(), Options{},
			map[string]string{"TFBRAID_KEEP_STATE": "/tmp/kept"}, Settings{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Resolve(tt.file, tt.opt, "root", func(name string) string { return tt.env[name] })
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Resolve = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestCheckRunner(t *testing.T) {
	hosted := map[string]string{"GITHUB_ACTIONS": "true", "RUNNER_ENVIRONMENT": "github-hosted"}
	with := func(name, value string) map[string]string {
		env := map[string]string{name: value}
		for k, v := range hosted {
			if _, set := env[k]; !set {
				env[k] = v
			}
		}
		return env
	}
	tests := []struct {
		name    string
		where   string
		env     map[string]string
		refused bool
	}{
		{"SQLite on a hosted runner", "sqlite:/tmp/log.db", hosted, true},
		{"SQLite by a relative path on a hosted runner", "sqlite:.terraform/tfbraid.db", hosted, true},
		{"SQLite on a hosted runner, one job", "sqlite:/tmp/log.db", with("TFBRAID_ALLOW_LOCAL_COORDINATOR", "1"), false},
		{"SQLite on a hosted runner, the way out misspelt", "sqlite:/tmp/log.db", with("TFBRAID_ALLOW_LOCAL_COORDINATOR", "true"), true},
		{"S3 on a hosted runner", "s3://bucket/prefix", hosted, false},
		{"no coordinator on a hosted runner", "", hosted, false},
		{"SQLite on a self-hosted runner", "sqlite:/tmp/log.db", with("RUNNER_ENVIRONMENT", "self-hosted"), false},
		{"SQLite outside GitHub Actions", "sqlite:/tmp/log.db", nil, false},
		{"SQLite in another CI that sets the runner variable", "sqlite:/tmp/log.db", with("GITHUB_ACTIONS", ""), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := CheckRunner(tt.where, func(name string) string { return tt.env[name] })
			if (err != nil) != tt.refused {
				t.Fatalf("CheckRunner = %v, want refused %t", err, tt.refused)
			}
			// The error must name the way out and the alternative.
			if err != nil && (!strings.Contains(err.Error(), "TFBRAID_ALLOW_LOCAL_COORDINATOR=1") || !strings.Contains(err.Error(), "s3://")) {
				t.Errorf("CheckRunner = %v", err)
			}
		})
	}
}

func TestDerive(t *testing.T) {
	local := "sqlite:" + filepath.Join("envs", "prod", ".terraform", "tfbraid.db")
	// backend is a terraform block with a backend block of the given lines.
	backend := func(kind string, lines ...string) string {
		return "terraform {\n  backend \"" + kind + "\" {\n" + strings.Join(lines, "\n") + "\n  }\n}\n"
	}
	tf := func(src string) map[string][]byte { return map[string][]byte{"main.tf": []byte(src)} }
	tests := []struct {
		name  string
		files map[string][]byte
		want  string
		err   string
	}{
		{"s3 with a literal bucket and key",
			tf(`terraform {
  required_version = ">= 1.6"
  backend "s3" {
    bucket = "my-state"
    key    = "prod/network/terraform.tfstate"
    region = "eu-west-1"
  }
}
resource "terraform_data" "a" {}`), "s3://my-state/tfbraid/v1/prod/network/terraform", ""},
		{"s3 with a key that has no suffix", tf(backend("s3", `bucket = "b"`, `key = "state/prod"`)), "s3://b/tfbraid/v1/state/prod", ""},
		{"s3 in a second terraform block of another file", map[string][]byte{
			"main.tf":     []byte(`terraform { required_version = ">= 1.6" }`),
			"backend.tf":  []byte(backend("s3", `bucket = "b"`, `key = "k.tfstate"`)),
			"versions.tf": []byte("terraform {\n  required_providers {\n    aws = { source = \"hashicorp/aws\" }\n  }\n}\n"),
		}, "s3://b/tfbraid/v1/k", ""},
		{"s3 in JSON syntax", map[string][]byte{
			"backend.tf.json": []byte(`{"terraform": {"backend": {"s3": {"bucket": "b", "key": "k.tfstate"}}}}`),
		}, "s3://b/tfbraid/v1/k", ""},
		{"s3 in a .tofu file", map[string][]byte{
			"backend.tofu": []byte(backend("s3", `bucket = "b"`, `key = "k.tfstate"`)),
		}, "s3://b/tfbraid/v1/k", ""},
		{"local backend", tf(backend("local")), local, ""},
		{"no backend block", tf(`resource "terraform_data" "a" {}`), local, ""},
		{"no backend block, with a terraform block", tf(`terraform { required_version = ">= 1.6" }`), local, ""},

		// Partial configuration: the rest comes with -backend-config.
		{"s3 without a bucket", tf(backend("s3", `key = "k.tfstate"`)), "", `does not set "bucket"`},
		{"s3 without a key", tf(backend("s3", `bucket = "b"`)), "", `does not set "key"`},
		{"s3 with nothing", tf(backend("s3")), "", `does not set "bucket"`},
		{"s3 with a variable for the bucket", tf(backend("s3", `bucket = var.state_bucket`, `key = "k.tfstate"`)), "",
			`"bucket" of the s3 backend is not a literal string`},
		{"s3 with a template for the key", tf(backend("s3", `bucket = "b"`, `key = "${var.env}/terraform.tfstate"`)), "",
			`"key" of the s3 backend is not a literal string`},
		{"s3 with a function for the key", tf(backend("s3", `bucket = "b"`, `key = lower("K")`)), "",
			`"key" of the s3 backend is not a literal string`},
		{"s3 with a template in JSON syntax", map[string][]byte{
			"backend.tf.json": []byte(`{"terraform": {"backend": {"s3": {"bucket": "${var.b}", "key": "k"}}}}`),
		}, "", `"bucket" of the s3 backend is not a literal string`},
		{"s3 with a number for the key", tf(backend("s3", `bucket = "b"`, `key = 1`)), "", "not a literal string"},
		{"s3 with an empty bucket", tf(backend("s3", `bucket = ""`, `key = "k"`)), "", "not a literal string"},
		{"s3 with a key that is only the suffix", tf(backend("s3", `bucket = "b"`, `key = ".tfstate"`)), "", "no place for a coordinator"},
		{"another backend", tf(backend("gcs", `bucket = "b"`)), "", `cannot take the coordinator from the backend "gcs"`},
		{"a cloud block", tf("terraform {\n  cloud {\n    organization = \"o\"\n  }\n}\n"), "", "cloud block"},
		// Not a module without a backend: the state is with a provider.
		{"a state_store block", tf("terraform {\n  state_store \"aws_s3\" {\n    provider \"aws\" {}\n    bucket = \"b\"\n  }\n}\n"), "",
			"state_store block, which keeps the state with a provider, and tfbraid cannot take the coordinator from it: name one, with -coordinator"},
		{"a state_store block in JSON syntax", map[string][]byte{
			"backend.tf.json": []byte(`{"terraform": {"state_store": {"aws_s3": {"bucket": "b"}}}}`),
		}, "", "state_store block"},
		{"a state_store block beside a backend", map[string][]byte{
			"backend.tf": []byte(backend("s3", `bucket = "b"`, `key = "k.tfstate"`)),
			"store.tf":   []byte("terraform {\n  state_store \"aws_s3\" {}\n}\n"),
		}, "", "state_store block"},
		{"a state_store block without a type", tf("terraform {\n  state_store {\n  }\n}\n"), "", `"main.tf":`},
		{"local backend with a path", tf(backend("local", `path = "/srv/state/terraform.tfstate"`)), "", `sets "path"`},
		{"local backend with a workspace directory", tf(backend("local", `workspace_dir = "/srv/state"`)), "", `sets "workspace_dir"`},
		{"two backend blocks", map[string][]byte{
			"backend.tf":          []byte(backend("s3")),
			"backend_override.tf": []byte(backend("local")),
		}, "", `more than one backend block ("backend.tf" and "backend_override.tf")`},
		{"a file that does not parse", tf(`terraform { backend "s3" {`), "", `"main.tf" does not parse`},
		{"a backend without a type", tf("terraform {\n  backend {\n  }\n}\n"), "", `"main.tf":`},
		{"no configuration", nil, "", "no configuration at that commit"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Derive(tt.files, filepath.Join("envs", "prod"), DefaultWorkspace)
			switch {
			case tt.err == "" && err != nil:
				t.Fatalf("Derive: %v", err)
			case tt.err == "":
				if got != tt.want {
					t.Errorf("Derive = %q, want %q", got, tt.want)
				}
			case err == nil || !strings.Contains(err.Error(), tt.err) || got != "":
				t.Errorf("Derive = %q, %v, want an error with %q", got, err, tt.err)
			}
		})
	}
}

func TestIsConfiguration(t *testing.T) {
	for name, want := range map[string]bool{
		"main.tf": true, "main.tofu": true, "main.tf.json": true, "main.tofu.json": true, "backend_override.tf": true,
		".main.tf": false, "#main.tf#": false, "main.tf~": false, "main.tfvars": false, "README.md": false, "tf": false,
		"terraform.tfstate": false, "data.json": false,
	} {
		if got := IsConfiguration(name); got != want {
			t.Errorf("IsConfiguration(%q) = %t, want %t", name, got, want)
		}
	}
}

func TestCheckInput(t *testing.T) {
	for _, ok := range []string{"terraform.tfvars", "./terraform.tfvars", "build", "build/", "build/out/a.zip", "a/../b.tfvars",
		"terraform.tfstate.tfvars", ".terraformrc", "..x"} {
		if err := CheckInput(ok); err != nil {
			t.Errorf("CheckInput(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{"", ".", "./", "..", "../a", "a/../..", "/a", "a/../../b",
		".terraform", ".terraform/environment", "./.terraform", "terraform.tfstate", "terraform.tfstate.backup",
		"terraform.tfstate.d/prod", "tfbraid_override.tf", "x/../tfbraid_override.tf"} {
		if err := CheckInput(bad); err == nil || !strings.Contains(err.Error(), "input ") {
			t.Errorf("CheckInput(%q) = %v, want an error", bad, err)
		}
	}
}

func TestReservedName(t *testing.T) {
	for _, name := range []string{
		".terraform", "terraform.tfstate", "terraform.tfstate.backup", "terraform.tfstate.d",
		".terraform.tfstate.lock.info", "errored.tfstate", "tfbraid_override.tf", "tfbraid_override.tofu", "tfbraid_override.tf.json",
		"tfbraid_override.tofu.json", "TERRAFORM.TFSTATE", ".Terraform", "Tfbraid_Override.tf",
	} {
		if !ReservedName(name) {
			t.Errorf("%s is a name of the private workspace", name)
		}
	}
	for _, name := range []string{
		"main.tf", ".terraform.lock.hcl", ".terraform-version", "terraform.tfvars", "terraform.tfstate.tfvars", "override.tf", "tfbraid.tf",
		"tfbraid_override", "state.tf", ".tfbraid",
	} {
		if ReservedName(name) {
			t.Errorf("%s is refused", name)
		}
	}
}

// What is no address of a coordinator can be a connection string, or have a
// signature or a user in it. It is repeated nowhere, not even in the log.
func TestWrongCoordinatorIsNotRepeated(t *testing.T) {
	for _, where := range []string{
		"DefaultEndpointsProtocol=https;AccountName=a;AccountKey=HIDDEN", "BlobEndpoint=https://a.example/;SharedAccessSignature=HIDDEN",
		"HTTPS://a.blob.core.windows.net/c/p?sig=HIDDEN", "https://a.blob.core.windows.net/c/p?sig=HIDDEN", "a.blob.core.windows.net/c/p?sig=HIDDEN",
		"azblob:a/c/p?sig=HIDDEN", "azblob://a?sig=HIDDEN", "azblob://a?sig=HIDDEN/c/p", "azblob://user:HIDDEN@a/c/p", "azurerm://a/c/p?sig=HIDDEN",
		"postgres://role:HIDDEN@db.example.com/tfbraid/prod", "postgres://:HIDDEN@db.example.com/tfbraid/prod", "postgres://db.example.com/tfbraid/prod?password=HIDDEN",
		"postgresql://role:HIDDEN@db.example.com:5432/tfbraid?sslmode=disable", "postgres://db.example.com/tfbraid?options=HIDDEN", "POSTGRES://db.example.com/tfbraid/HIDDEN",
		"postgres://db.example.com/tfbraid/prod#HIDDEN", "postgres:host=db.example.com password=HIDDEN", "postgres://db.example.com/tfbraid/prod/HIDDEN",
		"pg://db.example.com/HIDDEN", "postgres://db.example.com/tfbraid?password=HIDDEN/prod", "postgres://HIDDEN%40db.example.com/tfbraid/prod",
		"s3://key:HIDDEN@bucket/p", "s3://bucket?X-Amz-Signature=HIDDEN", "gcs://bucket?x=HIDDEN/p", "gs://bucket/HIDDEN", "HIDDEN", "sqlite", "S3://bucket/HIDDEN",
	} {
		_, err := Parse([]byte("coordinator: '" + where + "'"))
		if direct := CheckCoordinator(where); direct == nil || err == nil || strings.Contains(direct.Error()+err.Error(), "HIDDEN") || !strings.Contains(err.Error(), "coordinator: ") || !strings.Contains(err.Error(), Coordinators[:20]) && !strings.Contains(err.Error(), "is written gcs://") && !strings.Contains(err.Error(), "is written postgres://") {
			t.Errorf("%s: %v, %v", where, direct, err)
		}
	}
	none := func(string) string { return "" }
	for want, by := range map[string]string{
		"-coordinator":        CoordinatorBy(Options{Coordinator: "x"}, func(string) string { return "y" }),
		"TFBRAID_COORDINATOR": CoordinatorBy(Options{}, func(string) string { return "y" }),
		Path:                  CoordinatorBy(Options{}, none),
	} {
		if !strings.Contains(by, want) {
			t.Errorf("%s, want %s", by, want)
		}
	}
}

// Each value of proxy includes the one before it.
func TestTheValuesOfProxy(t *testing.T) {
	for value, want := range map[string][3]bool{
		"off": {}, "observe": {true, false, false}, "observe-writes": {true, true, false}, "enforce": {true, true, true},
	} {
		f := Defaults()
		f.Proxy = value
		s := Resolve(f, Options{}, t.TempDir(), func(string) string { return "" })
		if got := [3]bool{s.Observe, s.ObserveWrites, s.Enforce}; got != want {
			t.Errorf("%s: observe, observe writes, enforce are %v, want %v", value, got, want)
		}
	}
}
