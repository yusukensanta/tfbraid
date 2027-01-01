// Package config holds the settings of a repository: the file
// .tfbraid/config.yaml, what wins when an option, the environment, and the file
// disagree, and which coordinator follows from the backend. See DESIGN.md
// 13.11.
//
// Everything here is pure but git.go and Workspace, which reads what the
// engine keeps in the root module. The file is read from a commit, never from
// the work tree, so that a pull request cannot weaken its own checks (13.10).
package config

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/yusukensanta/tfbraid/internal/errtext"
)

// Path is where the file is, from the top of the repository.
const Path = ".tfbraid/config.yaml"

// Auto is the value of engine and coordinator that leaves the choice to
// tfbraid.
const Auto = "auto"

// File is the content of .tfbraid/config.yaml, with the default for every
// field that it does not set.
type File struct {
	Engine              string // "terraform", "tofu", or Auto
	Coordinator         string // as -coordinator takes it, or Auto
	ApplyOn             string // "pr"
	Mode                string // "aggressive" or "strict"
	Proxy               string // "off", "observe", "observe-writes", or "enforce"
	AllowUntestedEngine bool
	// Inputs are files and directories that git does not track and every plan
	// needs, as -input takes them: relative to the root module.
	Inputs []string
	// KeepState is the directory in which an apply keeps its state when the
	// backend refuses it, as -keep-state takes it, or "": nothing is kept. A
	// relative path is relative to the root module.
	KeepState string
	// LeaveLFS are files and directories, relative to the top of the
	// repository, of which nothing is read by the configuration or by a
	// provider: files of Git LFS there are not fetched and stay pointers.
	LeaveLFS []string
}

// Defaults is the file that sets nothing.
func Defaults() File {
	return File{Engine: Auto, Coordinator: Auto, ApplyOn: "pr", Mode: "aggressive", Proxy: "off"}
}

// Parse reads the file. No content at all is a valid file. A field that
// tfbraid does not know is an error, because the person who wrote it expects
// something of it; so is a value whose feature is not built.
func Parse(data []byte) (File, error) {
	f := Defaults()
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
		return f, nil
	} else if err != nil {
		return f, errtext.Errorf("not YAML: %s", errtext.Reason(err)) // it can quote the file
	}
	if err := dec.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return f, errors.New("want one YAML document")
	}
	root := doc.Content[0]
	if root.Kind == yaml.ScalarNode && root.Tag == "!!null" {
		return f, nil
	}
	if root.Kind != yaml.MappingNode {
		return f, fmt.Errorf("line %d: want fields, such as \"engine: tofu\"", root.Line)
	}
	seen := map[string]bool{}
	for i := 0; i+1 < len(root.Content); i += 2 {
		key, value := root.Content[i], root.Content[i+1]
		if err := f.set(key.Value, value, seen); err != nil {
			return f, fmt.Errorf("line %d: %w", key.Line, err)
		}
	}
	return f, nil
}

func (f *File) set(name string, value *yaml.Node, seen map[string]bool) error {
	if seen[name] {
		return errtext.Errorf("field %q is set twice", errtext.Name(name))
	}
	seen[name] = true
	if name == "inputs" {
		return f.setInputs(value)
	}
	if name == "lfs" {
		return f.setLFS(value)
	}
	// A field without a value is more likely a mistake than a wish for the
	// default.
	if value.Kind != yaml.ScalarNode || value.Tag == "!!null" {
		if !slices.Contains(fields, name) {
			return unknown(name)
		}
		return fmt.Errorf("%s: want one value", name)
	}
	v := value.Value
	switch name {
	case "version":
		if v != "1" {
			return errtext.Errorf("version: %q is not supported: this tfbraid reads version 1", errtext.Name(v))
		}
	case "engine":
		if err := oneOf(name, v, "terraform", "tofu", Auto); err != nil {
			return err
		}
		f.Engine = v
	case "coordinator":
		if v != Auto {
			if err := CheckCoordinator(v); err != nil {
				return fmt.Errorf("coordinator: %w, or auto", err)
			}
		}
		f.Coordinator = v
	case "apply_on":
		return built(name, v, "pr", "merge")
	case "mode":
		if err := oneOf(name, v, "aggressive", "strict"); err != nil {
			return err
		}
		f.Mode = v
	case "proxy":
		if err := oneOf(name, v, "off", "observe", "observe-writes", "enforce"); err != nil {
			return err
		}
		f.Proxy = v
	case "allow_untested_engine":
		// Only the two words: YAML libraries disagree about "yes" and "on".
		if value.Tag != "!!bool" || (v != "true" && v != "false") {
			return errtext.Errorf("allow_untested_engine: %q is not true or false", errtext.Name(v))
		}
		f.AllowUntestedEngine = v == "true"
	case "keep_state":
		// No value for "nothing is kept": that is leaving the field out.
		if value.Tag != "!!str" || v == "" {
			return errtext.Errorf("keep_state: %q is not the path of a directory", errtext.Name(v))
		}
		if strings.HasPrefix(v, "~") {
			return errtext.Errorf("keep_state: %q: no home directory is put in for ~. Write the path out, or one relative to the root module", errtext.Name(v))
		}
		f.KeepState = v
	default:
		return unknown(name)
	}
	return nil
}

// setInputs reads the list of inputs. Only a list: one path written as a plain
// value would work, and the second one that someone adds beside it would not.
func (f *File) setInputs(value *yaml.Node) error {
	if value.Kind != yaml.SequenceNode {
		return errors.New("inputs: want a list of paths, such as [terraform.tfvars]")
	}
	for _, item := range value.Content {
		if item.Kind != yaml.ScalarNode || item.Tag == "!!null" {
			return fmt.Errorf("inputs: line %d: want a path", item.Line)
		}
		if err := CheckInput(item.Value); err != nil {
			return fmt.Errorf("inputs: %w", err)
		}
		f.Inputs = append(f.Inputs, item.Value)
	}
	return nil
}

// setLFS reads what is said about Git LFS, which is one list.
func (f *File) setLFS(value *yaml.Node) error {
	const want = "want fields, such as {leave: [docs/media]}"
	if value.Kind != yaml.MappingNode || len(value.Content) == 0 {
		return errors.New("lfs: " + want)
	}
	if name := value.Content[0].Value; name != "leave" {
		return errtext.Errorf("lfs: unknown field %q: the field is leave", errtext.Name(name))
	}
	if len(value.Content) > 2 {
		return fmt.Errorf("lfs: line %d: only the field leave, once", value.Content[2].Line)
	}
	list := value.Content[1]
	if list.Kind != yaml.SequenceNode {
		return errors.New("lfs: leave: want a list of files and directories, such as [docs/media]")
	}
	for _, item := range list.Content {
		if item.Kind != yaml.ScalarNode || item.Tag == "!!null" {
			return fmt.Errorf("lfs: leave: line %d: want a file or directory", item.Line)
		}
		if err := checkLeave(item.Value); err != nil {
			return fmt.Errorf("lfs: leave: %w", err)
		}
		f.LeaveLFS = append(f.LeaveLFS, path.Clean(item.Value))
	}
	return nil
}

// checkLeave says why a path cannot name a file or a directory of the
// repository. What looks like a pattern is refused, because it would match
// nothing; brackets are characters of a name.
func checkLeave(given string) error {
	switch {
	case given == "" || path.IsAbs(given) || filepath.IsAbs(given) || path.Clean(given) == "." ||
		slices.Contains(strings.Split(given, "/"), ".."):
		return errtext.Errorf("%q: want a file or directory below the top of the repository, relative to it and without \"..\"", errtext.Name(given))
	case strings.ContainsAny(given, `*?\`):
		return errtext.Errorf("%q: want the name of a file or directory, with / between its parts; patterns are not known", errtext.Name(given))
	}
	return nil
}

var fields = []string{"version", "engine", "coordinator", "apply_on", "mode", "proxy", "allow_untested_engine", "inputs", "keep_state", "lfs"}

func unknown(name string) error {
	return errtext.Errorf("unknown field %q: the fields are %s", errtext.Name(name), strings.Join(fields, ", "))
}

func oneOf(name, v string, values ...string) error {
	if !slices.Contains(values, v) {
		return errtext.Errorf("%s: %q is not one of %s", name, errtext.Name(v), strings.Join(values, ", "))
	}
	return nil
}

// built checks a field of which only the first value, the default, is built.
// Taking another value silently would leave its author believing in a check
// that does not happen.
func built(name, v string, values ...string) error {
	if err := oneOf(name, v, values...); err != nil {
		return err
	}
	if v != values[0] {
		return errtext.Errorf("%s: %q is not built yet: this tfbraid has only %q", name, errtext.Name(v), values[0])
	}
	return nil
}

// Coordinators are the forms that -coordinator takes.
const Coordinators = "s3://bucket/prefix, gcs://bucket/prefix, azblob://account/container/prefix, postgres://host:port/database/schema, or sqlite:path"

// inPostgres is the form of what follows postgres:// in an address. Package
// postgres reads it, and is stricter with each part.
var inPostgres = regexp.MustCompile(`^[a-z0-9.:\[\]-]+/[A-Za-z0-9_.-]+/[a-z0-9_]+$`)

// CoordinatorBy names the setting that the coordinator of Resolve comes from,
// for an error that does not repeat its value.
func CoordinatorBy(opt Options, getenv func(string) string) string {
	switch {
	case opt.Coordinator != "":
		return "-coordinator"
	case getenv("TFBRAID_COORDINATOR") != "":
		return "TFBRAID_COORDINATOR"
	}
	return `"coordinator" in ` + Path
}

// CheckCoordinator reports whether where has a form that -coordinator takes.
// Its errors do not repeat it: what is none of them can be a connection string
// or an address with a signature, and a log is read by more people than those
// who may have that.
func CheckCoordinator(where string) error {
	scheme, rest, _ := strings.Cut(where, ":")
	bucket, inBucket, _ := strings.Cut(strings.TrimPrefix(rest, "//"), "/")
	// No bucket has one of these in its name, and an address with a user or a
	// signature does.
	remote := strings.HasPrefix(rest, "//") && bucket != "" && !strings.ContainsAny(bucket, "?#@&=;% ")
	switch strings.ToLower(scheme) {
	case "azurerm", "az", "azure", "abfs", "abfss", "wasb", "wasbs", "http", "https":
		return errors.New("a coordinator in Azure Blob Storage is written azblob://account/container/prefix, with the name of the storage account and no host. " +
			"Other addresses are " + Coordinators)
	case "postgres", "postgresql", "pg", "pgx":
		// Before anything else looks at it: a connection string has a password.
		if scheme == "postgres" && strings.HasPrefix(rest, "//") && inPostgres.MatchString(rest[2:]) {
			return nil
		}
		return errors.New("a coordinator in Postgres is written postgres://host:port/database/schema, with or without the port, and with nothing else: " +
			"no user, no password, and no option. The role comes from PGUSER, and its password from PGPASSFILE, ~/.pgpass, a service file, or PGPASSWORD. " +
			"Other addresses are " + Coordinators)
	case "gs":
		// As gcloud and gsutil write it. Not taken for the same: one place would
		// have two names, in reports and in the settings of the jobs.
		return errors.New("a coordinator in Google Cloud Storage is written gcs://bucket/prefix, as Terraform calls its backend, and not gs://")
	}
	if scheme == "sqlite" && rest != "" || (scheme == "s3" || scheme == "gcs") && remote || scheme == "azblob" && remote && strings.Trim(inBucket, "/") != "" {
		return nil
	}
	return errors.New("want " + Coordinators)
}

// ReservedName reports whether a private workspace makes an entry of this
// name itself in its root module (DESIGN.md 13.7): the directory of the
// engine, the state with its backup, its lock, and the directory of the
// workspaces, a state that the engine could not store, and the override file
// of tfbraid in every form that an engine reads (.tf, .tofu, and the two of
// JSON). Neither a commit nor an input may put anything there: it would bring
// the real backend or another state with it, and a link there would send what
// is written to where it points.
//
// Letters count whatever their case: on a file system that does not tell the
// cases apart, Terraform.tfstate is the state file.
func ReservedName(name string) bool {
	name = strings.ToLower(name)
	return slices.Contains(reservedNames, name) || strings.HasPrefix(name, "tfbraid_override.")
}

var reservedNames = []string{
	".terraform", "terraform.tfstate", "terraform.tfstate.backup", "terraform.tfstate.d", ".terraform.tfstate.lock.info", "errored.tfstate",
}

// CheckInput says why a path cannot name an input, as far as its form tells:
// it must be relative to the root module, stay inside it, and not be a name
// of the private workspace. What is at the path is for the command to check.
func CheckInput(given string) error {
	first, _, _ := strings.Cut(filepath.ToSlash(filepath.Clean(given)), "/")
	switch {
	case !filepath.IsLocal(given) || first == ".":
		return errtext.Errorf("input %q: want the path of a file or directory inside the root module, relative to it", errtext.Name(given))
	case ReservedName(first):
		return errtext.Errorf("input %q: tfbraid makes %s itself in a private workspace", errtext.Name(given), errtext.Name(first))
	}
	return nil
}

// Options are the options of the command line. An empty string or nil says
// that the option was not given.
type Options struct {
	Engine              string
	Coordinator         string
	AllowUntestedEngine *bool
	Inputs              []string
	// KeepState is the option -keep-state: a directory, relative to where the
	// command runs.
	KeepState string
}

// Settings are what applies to one run.
type Settings struct {
	// Engine is the binary, or "" for whichever is installed.
	Engine string
	// Coordinator is as -coordinator takes it, or "" when it follows from the
	// backend of the root module: see Derive.
	Coordinator         string
	AllowUntestedEngine bool
	// Strict is "mode: strict" of the file. There is no option and no variable
	// for it: a job must not choose how careful it is.
	Strict bool
	// Observe, ObserveWrites, and Enforce are "proxy" of the file, each value
	// of which includes the one before it: "observe" is of the plans,
	// "observe-writes" of the apply as well, and "enforce" refuses. Like the
	// mode, they have no option and no variable.
	Observe, ObserveWrites, Enforce bool
	// Inputs are those of the file, then those of the option.
	Inputs []string
	// KeepState is the directory for the state that a backend refused, or ""
	// when nothing is kept. That of the option is as it was given; a relative
	// one of the file is inside root, the root module.
	KeepState string
	// LeaveLFS are the directories of the file, which no option names: they
	// are a statement about the repository.
	LeaveLFS []string
}

// Resolve decides what applies: an option, then the environment variable, then
// the file, then the default. "auto" is a value at every level, so an option
// can say it against a file that names something. Inputs are the exception:
// the option adds to the file, because what every plan of a repository needs
// is still needed by a plan that needs one file more.
//
// root is the root module: a relative keep_state of the file is a place in
// it, wherever the command runs. There is no variable for it, and no default:
// a state on disk is not encrypted, so it is kept only where someone said so
// (13.10).
func Resolve(f File, opt Options, root string, getenv func(string) string) Settings {
	s := Settings{
		Engine:              cmp.Or(opt.Engine, getenv("TFBRAID_ENGINE"), f.Engine),
		Coordinator:         cmp.Or(opt.Coordinator, getenv("TFBRAID_COORDINATOR"), f.Coordinator),
		AllowUntestedEngine: f.AllowUntestedEngine,
		Strict:              f.Mode == "strict",
		Observe:             f.Proxy == "observe" || f.Proxy == "observe-writes" || f.Proxy == "enforce",
		ObserveWrites:       f.Proxy == "observe-writes" || f.Proxy == "enforce",
		Enforce:             f.Proxy == "enforce",
		Inputs:              slices.Concat(f.Inputs, opt.Inputs),
		LeaveLFS:            f.LeaveLFS,
	}
	if s.Engine == Auto {
		s.Engine = ""
	}
	if s.Coordinator == Auto {
		s.Coordinator = ""
	}
	if opt.AllowUntestedEngine != nil {
		s.AllowUntestedEngine = *opt.AllowUntestedEngine
	}
	switch {
	case opt.KeepState != "":
		s.KeepState = opt.KeepState
	case f.KeepState != "" && !filepath.IsAbs(f.KeepState):
		s.KeepState = filepath.Join(root, f.KeepState)
	default:
		s.KeepState = f.KeepState
	}
	return s
}

// CheckRunner returns an error for a SQLite coordinator on a runner that
// GitHub hosts. Such a runner is a new machine for every job, so the file
// would be empty in every job and no change would ever see another: all the
// checks would pass and mean nothing. tfbraid cannot see how a workflow is
// laid out, so a workflow that does everything in one job says so with
// TFBRAID_ALLOW_LOCAL_COORDINATOR=1.
func CheckRunner(where string, getenv func(string) string) error {
	if !strings.HasPrefix(where, "sqlite:") || getenv("GITHUB_ACTIONS") != "true" ||
		getenv("RUNNER_ENVIRONMENT") != "github-hosted" || getenv("TFBRAID_ALLOW_LOCAL_COORDINATOR") == "1" {
		return nil
	}
	return errors.New("a SQLite coordinator is a file on this runner, and a GitHub-hosted runner is a new machine " +
		"for every job: other jobs would not see what this one reserves. Use object storage, such as " +
		"s3://bucket/prefix, gcs://bucket/prefix, or azblob://account/container/prefix, or a database, postgres://host:port/database/schema, or set TFBRAID_ALLOW_LOCAL_COORDINATOR=1 if one job runs every tfbraid command")
}
