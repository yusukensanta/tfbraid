package gcs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	"github.com/yusukensanta/tfbraid/internal/errtext"
)

const (
	endpoint = "https://storage.googleapis.com"
	// scope lets the credentials read and write objects. What they may do is
	// for the roles to say.
	scope = "https://www.googleapis.com/auth/devstorage.read_write"

	// EmulatorVariable names a server on this machine that stands in for GCS,
	// as it does for the libraries of Google.
	EmulatorVariable = "STORAGE_EMULATOR_HOST"
	// CredentialsVariable names the file with the credentials of the job.
	CredentialsVariable = "GOOGLE_APPLICATION_CREDENTIALS"

	// perTry is how long one request may take, and patience for how long
	// after the first one another is begun. Together with the waits that is
	// well below the five minutes of a lease.
	perTry   = 30 * time.Second
	patience = time.Minute
)

// waits are what a request waits for before it is sent again, at most. GCS
// takes about one write a second for one object, and says 429 to more.
var waits = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 16 * time.Second}

// Client sends requests to GCS.
type Client struct {
	http   *http.Client
	base   string
	tokens oauth2.TokenSource // nil for an emulator, which gets no credentials
	sleep  func(context.Context, time.Duration) error
}

// FromEnvironment returns a client with the credentials that the environment
// of the job gives (Application Default Credentials). Nothing that a change
// can write has a part in it: whoever calls this has made sure that the file
// of CredentialsVariable is none of the repository.
func FromEnvironment(ctx context.Context, logf func(format string, args ...any)) (*Client, error) {
	if host := os.Getenv(EmulatorVariable); host != "" {
		base, err := emulator(host)
		if err != nil {
			return nil, err
		}
		logf("%s is set: the coordinator is in the emulator of GCS on this machine, and not in GCS", EmulatorVariable)
		c := newClient(base, nil)
		c.http.Transport.(*http.Transport).Proxy = nil
		return c, nil
	}
	// Tokens are fetched as long as the client is used, also after ctx is
	// canceled: an apply that was interrupted still records what it did.
	ctx = context.WithValue(context.WithoutCancel(ctx), oauth2.HTTPClient, &http.Client{Timeout: perTry})
	found, err := google.FindDefaultCredentials(ctx, scope)
	if err != nil {
		return nil, noCredentials(err)
	}
	if found.JSON != nil { // else they are of the machine, and asking costs a request
		if universe, err := found.GetUniverseDomain(); err != nil || universe != "googleapis.com" {
			return nil, errors.New("the credentials for Google Cloud are for another universe than googleapis.com, which tfbraid does not know")
		}
	}
	return newClient(endpoint, found.TokenSource), nil
}

func newClient(base string, tokens oauth2.TokenSource) *Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	return &Client{
		http: &http.Client{
			Transport: transport,
			// No answer of the API is one, and a token goes nowhere else.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		base: base, tokens: tokens, sleep: sleep,
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// emulator returns the address of the emulator. Anywhere but on this machine it
// is refused, and never ignored: a job would find its log in one place and
// another job in another.
func emulator(host string) (string, error) {
	whole := host
	if !strings.Contains(whole, "://") {
		whole = "http://" + whole
	}
	u, err := url.Parse(whole)
	if err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.User == nil && strings.Trim(u.Path, "/") == "" && u.RawQuery == "" && u.Fragment == "" {
		if ip := net.ParseIP(u.Hostname()); u.Hostname() == "localhost" || ip != nil && ip.IsLoopback() {
			return u.Scheme + "://" + u.Host, nil
		}
	}
	return "", errtext.Errorf("%s is %s, and tfbraid takes an emulator of GCS on this machine only, such as 127.0.0.1:4443. Unset it to use GCS",
		EmulatorVariable, errtext.Name(host))
}

// noCredentials is an error about the credentials. What a server of tokens
// answered can be in it, which is for the log.
func noCredentials(err error) error {
	const what = "the job has no credentials for Google Cloud, or they do not work. " +
		"Set them up before this step, as with google-github-actions/auth"
	return errtext.Hide(what, fmt.Errorf(what+": %w", err))
}

// failedForNow finds the statuses that another try can help with in an error of
// the library that has no type for them, as for workload identity.
var failedForNow = regexp.MustCompile(`status code (408|429|5[0-9][0-9])\b`)

// mayPass reports whether asking for a token again can help: not where the
// server of tokens refused.
func mayPass(err error) bool {
	var said *oauth2.RetrieveError
	if errors.As(err, &said) && said.Response != nil {
		return said.Response.StatusCode == 429 || said.Response.StatusCode >= 500
	}
	var network net.Error
	return errors.As(err, &network) || failedForNow.MatchString(err.Error())
}

// answer is one with a status of success, read as a whole.
type answer struct {
	header http.Header
	body   []byte
}

// do sends a request, and again where that can help: after a failure of the
// network, and after the statuses by which GCS says so. A write is sent with
// the same condition each time. So after an answer that was lost, the
// repetition of a write that was stored gets 412, and package object finds out
// that it was its own. Whether a write that got 429 or 503 was stored is not
// promised either, and is found out the same way.
func (c *Client) do(ctx context.Context, operation, method, path string, query url.Values, contentType string, body []byte) (answer, error) {
	began := time.Now()
	for try := 0; ; try++ {
		got, again, err := c.once(ctx, operation, method, path, query, contentType, body)
		if err == nil || !again || try == len(waits) || ctx.Err() != nil || time.Since(began) > patience {
			return got, err
		}
		// At random, so that processes that got in each other's way do not again.
		if stopped := c.sleep(ctx, waits[try]/2+rand.N(waits[try]/2)); stopped != nil {
			return got, stopped
		}
	}
}

// once sends a request once and says whether another try can help.
func (c *Client) once(ctx context.Context, operation, method, path string, query url.Values, contentType string, body []byte) (got answer, again bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, perTry)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, method, c.base+path+"?"+query.Encode(), bytes.NewReader(body))
	if err != nil {
		return got, false, &failure{operation: operation, err: err}
	}
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	if c.tokens != nil {
		token, err := c.tokens.Token()
		if err != nil {
			return got, mayPass(err), noCredentials(err)
		}
		token.SetAuthHeader(r)
	}
	response, err := c.http.Do(r)
	if err != nil {
		return got, true, &failure{operation: operation, err: err}
	}
	defer response.Body.Close()
	if code := response.StatusCode; code != 200 {
		return got, code == 408 || code == 409 || code == 429 || code >= 500, refused(operation, code, response.Body)
	}
	got.header = response.Header
	if got.body, err = io.ReadAll(response.Body); err != nil {
		return got, true, &failure{operation: operation, err: err}
	}
	return got, false, nil
}
