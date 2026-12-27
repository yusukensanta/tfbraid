package isolate

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/yusukensanta/tfbraid/internal/errtext"
)

// Keys are credentials of AWS that the engine gets in place of those of the
// job (DESIGN.md 13.10, "Other credentials for the engine"). They are the keys
// of one session: nothing with which other keys could be asked for.
type Keys struct{ ID, Secret, Token string }

// String keeps them out of whatever prints the settings.
func (Keys) String() string   { return "(credentials)" }
func (Keys) GoString() string { return "(credentials)" }

// MarshalJSON does the same.
func (Keys) MarshalJSON() ([]byte, error) { return []byte(`"(credentials)"`), nil }

// The variables that a job gives them in. The plain AWS_* stay the
// credentials of tfbraid, because the init of the job, which comes before,
// needs those.
const (
	keysPrefix = "TFBRAID_ISOLATED_"
	idName     = "AWS_ACCESS_KEY_ID"
	secretName = "AWS_SECRET_ACCESS_KEY"
	tokenName  = "AWS_SESSION_TOKEN"
)

// KeysGiven returns the names of the variables of Keys that are set, if only
// to nothing.
func KeysGiven(lookup func(string) (string, bool)) (names []string) {
	for _, name := range []string{idName, secretName, tokenName} {
		if _, set := lookup(keysPrefix + name); set {
			names = append(names, keysPrefix+name)
		}
	}
	return names
}

// KeysFrom reads the credentials of the engine from the environment. One that
// is missing or empty, as the output of a step that failed is, is an error:
// going on without it would be going on with the credentials of the job. So is
// a set without a session token, since keys that do not end are not to be
// given to code of a change.
func KeysFrom(lookup func(string) (string, bool)) (*Keys, error) {
	var k Keys
	var missing []string
	for _, v := range []struct {
		name string
		to   *string
	}{{idName, &k.ID}, {secretName, &k.Secret}, {tokenName, &k.Token}} {
		if *v.to, _ = lookup(keysPrefix + v.name); *v.to == "" {
			missing = append(missing, keysPrefix+v.name)
		}
	}
	if len(missing) > 0 {
		return nil, errtext.Errorf("-isolate-credentials: not set, or empty: %s. The engine gets the keys of a session of its own, "+
			"with the session token, and never those of the job in their place", strings.Join(missing, ", "))
	}
	if own, _ := lookup(idName); own == k.ID {
		return nil, errors.New("-isolate-credentials: " + keysPrefix + idName + " and " + idName + " are the same: " +
			"the engine would have the credentials of tfbraid. Give it those of another role")
	}
	return &k, nil
}

// allowedOfAWS are the variables of AWS that an engine with Keys gets from the
// job beside them. It is a list of what is allowed, and has nothing that is a
// credential, leads to one, or chooses among them: a variable that AWS
// invents tomorrow is withheld until someone has looked at it.
var allowedOfAWS = []string{
	"AWS_REGION", "AWS_DEFAULT_REGION", "AWS_CA_BUNDLE", "AWS_EC2_METADATA_DISABLED",
	"AWS_ENDPOINT_URL", "AWS_ENDPOINT_URL_*", "AWS_IGNORE_CONFIGURED_ENDPOINT_URLS",
	"AWS_USE_FIPS_ENDPOINT", "AWS_USE_DUALSTACK_ENDPOINT", "AWS_MAX_ATTEMPTS", "AWS_RETRY_MODE",
}

// Withheld reports whether an engine with Keys must not have a variable of the
// job, whoever names it: what is of AWS and not allowed, the Keys under the
// names that the job has them by, and what a job of GitHub Actions asks for
// a token of its identity with, which any role that trusts the job takes.
func (s *Settings) Withheld(name string) bool {
	return s.Keys != nil && (strings.HasPrefix(name, "AWS_") && !matches(allowedOfAWS, name) ||
		strings.HasPrefix(name, keysPrefix) || strings.HasPrefix(name, "ACTIONS_ID_TOKEN_REQUEST_"))
}

// CheckKeys refuses, for an engine with Keys, what would give it the
// credentials of the job all the same: by a variable that the user named, by
// the value of another one, or by a file. env is the environment of the job,
// and shown are further files that the engine will see, with what an error
// calls each.
func (s *Settings) CheckKeys(env []string, shown ...Shown) error {
	if s.Keys == nil {
		return nil
	}
	for _, name := range s.Env {
		if s.Withheld(name) {
			return errtext.Errorf("-isolate-env %s: with -isolate-credentials the engine does not get this variable, because it can lead to the credentials of tfbraid", errtext.Name(name))
		}
	}
	var secrets []string
	places := []string{}
	if home, err := os.UserHomeDir(); err == nil {
		places = append(places, filepath.Join(home, ".aws"))
	}
	for _, v := range env {
		name, value, _ := strings.Cut(v, "=")
		if !s.Withheld(name) || strings.HasPrefix(name, keysPrefix) {
			continue
		}
		// By the name alone: a secret can begin with a slash, and what looks
		// like a path can be a program or data. A name that nobody knows is
		// withheld, and the log of the plan says so.
		if strings.HasSuffix(name, "_FILE") || name == "AWS_LOGIN_CACHE_DIRECTORY" {
			if value != "" {
				places = append(places, value)
			}
		} else if (strings.Contains(name, "SECRET") || strings.Contains(name, "TOKEN")) && len(value) >= 8 {
			secrets = append(secrets, value)
		}
	}
	give, _ := s.Variables(env, Init) // the phase that gets the most
	for _, v := range give {
		name, value, _ := strings.Cut(v, "=")
		if slices.ContainsFunc(secrets, func(secret string) bool { return strings.Contains(value, secret) }) {
			return errtext.Errorf("-isolate-credentials: the variable %s, which the engine is given, holds a secret of the credentials of tfbraid", errtext.Name(name))
		}
		if (name == cacheVariable || name == configVariable) && filepath.IsAbs(value) { // no other is shown to an engine
			shown = append(shown, Shown{"the variable " + name, value})
		}
	}
	for _, f := range s.Files {
		shown = append(shown, Shown{"-isolate-file", f})
	}
	for _, f := range systemPlaces {
		shown = append(shown, Shown{"the system, of which every engine sees", f})
	}
	for _, place := range places {
		real, err := resolved(place)
		if absent(err) {
			continue
		} else if err != nil {
			return errtext.Errorf("-isolate-credentials: find the credentials of tfbraid: %w", err)
		}
		for _, f := range shown {
			seen, err := resolved(f.Path)
			if absent(err) {
				continue // whoever shows it says so
			} else if err != nil {
				return errtext.Errorf("-isolate-credentials: %s %s: %w", f.By, errtext.Name(f.Path), err)
			}
			if within(seen, real) || within(real, seen) {
				return errtext.Errorf("-isolate-credentials: %s %s: the credentials or the settings of AWS that tfbraid itself uses are there (%s), and the engine would see them",
					f.By, errtext.Name(f.Path), errtext.Name(place))
			}
		}
	}
	return nil
}

// Shown is a file or directory that an engine will see, and what shows it.
type Shown struct{ By, Path string }

// absent reports whether an error says that there can be no such file: it is
// not there, its name is longer than one may be, or what is above it is a file.
func absent(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENAMETOOLONG) || errors.Is(err, syscall.ENOTDIR)
}

// resolved is the path without any link.
func resolved(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(path)
}
