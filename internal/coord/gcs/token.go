package gcs

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"

	"cloud.google.com/go/compute/metadata"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	"github.com/yusukensanta/tfbraid/internal/coord/tokens"
)

// CredentialsVariable names the file with the credentials of the job.
const CredentialsVariable = "GOOGLE_APPLICATION_CREDENTIALS"

// CredentialsFile is the file that the credentials of the environment are read
// from if it is there: the one that CredentialsVariable names, else the one that
// `gcloud auth application-default login` writes. Both are found as package
// google finds them, which reads neither CLOUDSDK_CONFIG nor any other place.
func CredentialsFile() string {
	if name := os.Getenv(CredentialsVariable); name != "" {
		return name
	}
	const name = "application_default_credentials.json"
	if runtime.GOOS == "windows" {
		return filepath.Join(os.Getenv("APPDATA"), "gcloud", name)
	}
	home := os.Getenv("HOME")
	if home == "" {
		if u, err := user.Current(); err == nil {
			home = u.HomeDir
		}
	}
	return filepath.Join(home, ".config", "gcloud", name)
}

// environmentTokens finds the credentials of the environment.
func environmentTokens(ctx context.Context) (*tokens.Cache, error) {
	client := &http.Client{Transport: newTransport(), Timeout: perTry}
	// Tokens are fetched as long as the client is used, also after ctx is
	// canceled: an apply that was interrupted still records what it did.
	ctx = context.WithValue(context.WithoutCancel(ctx), oauth2.HTTPClient, client)
	found, err := google.FindDefaultCredentials(ctx, scope)
	if err != nil {
		return nil, noCredentials(err)
	}
	if found.JSON != nil { // else they are of the machine, and asking costs a request
		if universe, err := found.GetUniverseDomain(); err != nil || universe != "googleapis.com" {
			return nil, errors.New("the credentials for Google Cloud are for another universe than googleapis.com, which tfbraid does not know")
		}
	}
	return &tokens.Cache{Stuck: perTry, Fetch: func() (tokens.Token, error) {
		// A source keeps its token until seconds before the end. So each
		// token comes from a new source, made of what was read at first.
		source := google.ComputeTokenSource("", scope)
		if found.JSON != nil {
			again, err := google.CredentialsFromJSON(ctx, found.JSON, scope)
			if err != nil {
				return tokens.Token{}, err
			}
			source = again.TokenSource
		}
		token, err := source.Token()
		if err != nil {
			client.CloseIdleConnections()
			return tokens.Token{}, err
		}
		return tokens.Token{Header: token.Type() + " " + token.AccessToken, End: token.Expiry}, nil
	}}, nil
}

var (
	// answered finds the status in an error of package google, which has no
	// type for it where credentials are exchanged. What the server said is
	// behind it.
	answered = regexp.MustCompile(`oauth2/google(?:/externalaccount)?: status code ([0-9]{3}): `)
	unread   = regexp.MustCompile(`oauth2/google/externalaccount: failed to (?:open|read) credential file`)
)

// refusedForGood reports whether a failure to get a token will stay: a server
// refused, or a file is not there. Everything else can pass, also what is not
// known here: package google makes plain text of a connection that was cut.
func refusedForGood(err error) bool {
	code := 0
	var said *oauth2.RetrieveError
	var machine *metadata.Error
	var none metadata.NotDefinedError
	switch found := answered.FindStringSubmatch(err.Error()); {
	case errors.As(err, &said) && said.Response != nil:
		code = said.Response.StatusCode
	case errors.As(err, &machine):
		code = machine.Code
	case errors.As(err, &none), unread.MatchString(err.Error()):
		return true
	case found != nil:
		code, _ = strconv.Atoi(found[1])
	}
	return code >= 400 && code < 500 && code != 408 && code != 429
}
