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
	"sync"
	"time"

	"cloud.google.com/go/compute/metadata"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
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

const (
	// early is how long before its end a token is renewed, while requests go
	// on with it. So a failure to renew it has that long to pass.
	early = 5 * time.Minute
	// late is how long before its end a token is no longer used.
	late = 10 * time.Second
	// between is the time from one try to renew a token early to the next.
	between = 15 * time.Second
)

// tokens has the token of a client. The sources of package oauth2 fetch one
// under a lock and with the context that they were made with, so a request
// could neither give up nor be told to. Here one fetch runs at a time, beside
// the requests, and each waits for it as long as its own context lets it.
type tokens struct {
	// fetch gets a new token, and never one that it has kept.
	fetch func() (*oauth2.Token, error)
	// stuck is how long a fetch may take before another one is begun.
	stuck time.Duration

	mu      sync.Mutex
	current *oauth2.Token
	running *fetching
}

type fetching struct {
	began time.Time
	done  chan struct{}
	err   error // once done is closed
}

func (t *tokens) lasts(d time.Duration) bool {
	return t.current != nil && (t.current.Expiry.IsZero() || time.Until(t.current.Expiry) > d)
}

// get returns a token that can be used now.
func (t *tokens) get(ctx context.Context) (*oauth2.Token, error) {
	t.mu.Lock()
	run := t.running
	if !t.lasts(early) {
		usable := t.lasts(late)
		over := run != nil && isDone(run)
		if since := time.Since(began(run)); run == nil || over && (!usable || since > between) || !over && since > t.stuck {
			run = &fetching{began: time.Now(), done: make(chan struct{})}
			t.running = run
			go t.renew(run)
		}
	}
	if t.lasts(late) {
		defer t.mu.Unlock()
		return t.current, nil
	}
	t.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-run.done:
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.lasts(late) {
		return t.current, nil
	}
	if run.err != nil {
		return nil, run.err
	}
	return nil, errors.New("the token that was given has ended already: is the clock of this machine right?")
}

func isDone(f *fetching) bool {
	select {
	case <-f.done:
		return true
	default:
		return false
	}
}

func began(f *fetching) time.Time {
	if f == nil {
		return time.Time{}
	}
	return f.began
}

func (t *tokens) renew(run *fetching) {
	token, err := t.fetch()
	t.mu.Lock()
	defer t.mu.Unlock()
	// One that was given up can come after its successor, with less time left.
	if err == nil && (t.current == nil || token.Expiry.IsZero() || token.Expiry.After(t.current.Expiry)) {
		t.current = token
	}
	run.err = err
	close(run.done)
}

// environmentTokens finds the credentials of the environment.
func environmentTokens(ctx context.Context) (*tokens, error) {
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
	return &tokens{stuck: perTry, fetch: func() (*oauth2.Token, error) {
		// A source keeps its token until seconds before the end. So each
		// token comes from a new source, made of what was read at first.
		source := google.ComputeTokenSource("", scope)
		if found.JSON != nil {
			again, err := google.CredentialsFromJSON(ctx, found.JSON, scope)
			if err != nil {
				return nil, err
			}
			source = again.TokenSource
		}
		token, err := source.Token()
		if err != nil {
			client.CloseIdleConnections()
		}
		return token, err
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
