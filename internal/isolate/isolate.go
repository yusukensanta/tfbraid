// Package isolate runs an engine apart from the job that tfbraid runs in
// (DESIGN.md 13.10, "Running the engine apart"), so that the code of a change
// which the engine starts cannot reach the processes and files of the job.
//
// The engine gets namespaces of its own (user, mount, PID, and IPC), a root
// directory with little in it, no capabilities, and only the variables that
// this package names or the user adds. It works on Linux alone, and it works
// or fails: nothing here runs an engine with less than all of that.
//
// It does not make true what the engine says, and it does not keep from the
// code of a change what the engine itself is given: the state, the
// credentials, the network.
package isolate

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/errtext"
)

// ErrSystem is the error on a system that has no such namespaces.
var ErrSystem = errors.New("-isolate works on Linux only, and nothing was run: leave it out, or run tfbraid on Linux")

// ErrNamespaces is the error where the system is Linux and does not let this
// user, or this container, make the namespaces.
var ErrNamespaces = errors.New("-isolate: this machine does not let tfbraid make the namespaces that the engine would run in, and no engine was run without them. " +
	"docs/usage/isolation.md, \"Running the engine apart\", says what they need")

// Settings say what the engines of one command see beside the system.
type Settings struct {
	// Files are absolute paths of files and directories that the user named.
	// The engine can read them, at the same place.
	Files []string
	// Env are the names of variables that the user added.
	Env []string
	// Mount is an empty directory, over which the new root is mounted. In the
	// namespaces only: outside it stays empty.
	Mount string
	// Keys are the credentials of AWS that the engine gets, and then it gets
	// none of the job. Without them it gets those of the job.
	Keys *Keys
}

// Phase is what an engine is run for.
type Phase int

const (
	// Run is every command that can start code of the change.
	Run Phase = iota
	// Init fetches providers and modules and starts nothing of the change. It
	// gets what fetching needs: the plugin cache to write to, the CLI
	// configuration, and the tokens of registries.
	Init
)

// Bind is something of the job that the engine sees, at the same place.
type Bind struct {
	Path  string
	Write bool
}

const (
	cacheVariable  = "TF_PLUGIN_CACHE_DIR"
	configVariable = "TF_CLI_CONFIG_FILE"
)

// given are the variables that an engine gets; a name that ends with an
// asterisk stands for all that begin so. What a job of GitHub Actions has for
// itself (ACTIONS_*, GITHUB_*, RUNNER_*, INPUT_*) is not here, nor is where
// the coordinator is: a provider that needs such a variable is named by the
// user.
var given = []string{
	"PATH", "HOME", "USER", "LOGNAME", "LANG", "LANGUAGE", "LC_*", "TZ",
	"SSL_CERT_FILE", "SSL_CERT_DIR",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "no_proxy", "all_proxy",
	"TF_*", "CHECKPOINT_DISABLE",
	"AWS_*", "GOOGLE_*", "GCLOUD_*", "CLOUDSDK_*", "ARM_*", "AZURE_*",
}

// Families returns the prefixes by which an engine is given all variables of
// a tool or a cloud, as TF_*: for the help of the command, so that it lists
// what this list has. The single names and those of the language are not
// among them.
func Families() []string {
	var out []string
	for _, name := range given {
		if strings.HasSuffix(name, "_*") && name != "LC_*" {
			out = append(out, name)
		}
	}
	return out
}

// forInit are those among them that only init gets: the tokens of registries,
// and the file that can hold them.
var forInit = []string{"TF_TOKEN_*", configVariable}

// homeConfig is where the engines look for their configuration in the home
// directory. Init has to see it: it can say which providers may be installed
// at all.
var homeConfig = []string{".terraformrc", ".tofurc", ".terraform.d", ".config/opentofu"}

func matches(list []string, name string) bool {
	return slices.ContainsFunc(list, func(p string) bool {
		if prefix, ok := strings.CutSuffix(p, "*"); ok {
			return strings.HasPrefix(name, prefix)
		}
		return name == p
	})
}

// Variables divides an environment into what an engine gets in a phase and
// the names of what it does not get, sorted.
func (s *Settings) Variables(env []string, phase Phase) (give, left []string) {
	for _, v := range env {
		name, value, _ := strings.Cut(v, "=")
		switch {
		case name == "TMPDIR", name == "_", name == "PWD", name == "OLDPWD", name == "SHLVL":
			// The engine has a /tmp of its own, and TMPDIR is that. The others
			// are notes of a shell to itself, and nobody misses them.
		case s.Keys != nil && strings.HasPrefix(name, keysPrefix):
			// The engine gets them below, under the names that it knows.
		case s.Withheld(name):
			left = append(left, name)
		case slices.Contains(s.Env, name),
			name == configVariable && s.sees(value),
			matches(given, name) && (phase == Init || !matches(forInit, name)):
			give = append(give, v)
		default:
			left = append(left, name)
		}
	}
	slices.Sort(left)
	if s.Keys != nil {
		give = append(give, idName+"="+s.Keys.ID, secretName+"="+s.Keys.Secret, tokenName+"="+s.Keys.Token)
	}
	return append(give, "TMPDIR=/tmp"), slices.Compact(left)
}

// sees reports whether a path is among the files that the user named.
func (s *Settings) sees(path string) bool {
	return slices.ContainsFunc(s.Files, func(f string) bool { return within(f, path) })
}

// Unseen returns the names of the variables that an engine gets and whose
// value is the path of something that is there and that the engine does not
// see, such as a file of credentials that was not named.
func (s *Settings) Unseen(env []string, exists func(string) bool) []string {
	var out []string
	give, _ := s.Variables(env, Run)
	for _, v := range give {
		name, value, _ := strings.Cut(v, "=")
		if name == "HOME" || name == "TMPDIR" || name == cacheVariable || !filepath.IsAbs(value) || !exists(value) {
			continue
		}
		if !s.sees(value) && !slices.ContainsFunc(systemPlaces, func(p string) bool { return within(p, value) }) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// systemPlaces is what every engine sees of the system, if it is there.
var systemPlaces = []string{
	"/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64",
	// Names of hosts and users, certificates, and the loader of libraries. Not
	// all of /etc, where services keep what they are configured with.
	"/etc/alternatives", "/etc/ca-certificates", "/etc/crypto-policies", "/etc/group", "/etc/hosts", "/etc/ld.so.cache", "/etc/ld.so.conf",
	"/etc/ld.so.conf.d", "/etc/localtime", "/etc/nsswitch.conf", "/etc/passwd", "/etc/pki/ca-trust", "/etc/pki/tls/cert.pem", "/etc/pki/tls/certs",
	"/etc/protocols", "/etc/resolv.conf", "/etc/services", "/etc/ssl/certs", "/etc/ssl/openssl.cnf",
}

// Ready says whether an engine can be run with these settings, before anything
// else is done: ErrSystem and ErrNamespaces say why not.
func (s *Settings) Ready() error {
	dir, err := os.MkdirTemp("", "tfbraid-isolate-")
	if err != nil {
		return err
	}
	defer os.Remove(dir)
	if err := s.CheckFiles(dir); err != nil {
		return err
	}
	if err := s.CheckKeys(os.Environ()); err != nil {
		return err
	}
	probe := *s
	probe.Mount = dir
	return Check(&probe)
}

// within reports whether path is dir or below it.
func within(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && filepath.IsLocal(rel)
}

// CheckFiles refuses what the user named if it would undo the isolation. tmp
// is where the private workspaces are: a directory around them would show an
// engine the state and the checkout of the other.
func (s *Settings) CheckFiles(tmp string) error {
	tmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		return err
	}
	for _, f := range s.Files {
		if !filepath.IsAbs(f) {
			return errtext.Errorf("-isolate-file %s: not an absolute path", errtext.Name(f))
		}
		real, err := filepath.EvalSymlinks(f)
		if err != nil {
			return errtext.Errorf("-isolate-file %s: %w", errtext.Name(f), err)
		}
		for _, no := range []string{"/proc", "/sys", "/dev"} {
			if within(no, f) || within(no, real) {
				return errtext.Errorf("-isolate-file %s: the engine gets a /proc and a /dev of its own and no /sys", errtext.Name(f))
			}
		}
		if within(real, tmp) {
			return errtext.Errorf("-isolate-file %s: the private workspaces of tfbraid are in that directory: name what the engine needs of it", errtext.Name(f))
		}
	}
	return nil
}
