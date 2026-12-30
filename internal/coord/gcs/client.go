package gcs

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord/resend"
	"github.com/yusukensanta/tfbraid/internal/coord/tokens"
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
	// perTry is how long one try of a request may take, and patience for how
	// long after the first one another is begun: those of every client that
	// sends a request again (package resend).
	perTry   = resend.PerTry
	patience = resend.Patience
)

// waits are what a request waits for before it is sent again, at most. GCS
// takes about one write a second for one object, and says 429 to more.
var waits = resend.Waits

// Client sends requests to GCS.
type Client struct {
	http   *http.Client
	base   string
	tokens *tokens.Cache // nil for an emulator, which gets no credentials
	perTry time.Duration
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
	tokens, err := environmentTokens(ctx)
	if err != nil {
		return nil, err
	}
	return newClient(endpoint, tokens), nil
}

// newTransport returns one for HTTP/1.1 alone. HTTP/2 puts all requests on one
// connection, and keeps it after a request on it has timed out: one that went
// silent would take every repetition as well, for a quarter of an hour. With
// HTTP/1.1 a request that times out closes its connection.
func newTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Protocols = new(http.Protocols)
	t.Protocols.SetHTTP1(true)
	t.ForceAttemptHTTP2 = false
	t.MaxIdleConnsPerHost = 16 // as many as package object asks at once
	t.ResponseHeaderTimeout = perTry
	return t
}

func newClient(base string, tokens *tokens.Cache) *Client {
	transport := newTransport()
	transport.DisableCompression = true
	return &Client{
		http: &http.Client{
			Transport: transport,
			// No answer of the API is one, and a token goes nowhere else.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		base: base, tokens: tokens, sleep: sleep, perTry: perTry,
	}
}

// sleep is the wait between two tries, which a test replaces.
var sleep = resend.Sleep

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
	return resend.Do(ctx, c.http.CloseIdleConnections, c.sleep, func() (answer, bool, error) {
		return c.once(ctx, operation, method, path, query, contentType, body)
	})
}

// once sends a request once and says whether another try can help.
func (c *Client) once(ctx context.Context, operation, method, path string, query url.Values, contentType string, body []byte) (got answer, again bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, c.perTry)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, method, c.base+path+"?"+strings.ReplaceAll(query.Encode(), "+", "%20"), bytes.NewReader(body))
	if err != nil {
		return got, false, &failure{operation: operation, err: err}
	}
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	if c.tokens != nil {
		header, err := c.tokens.Get(ctx)
		if err != nil {
			return got, !refusedForGood(err), noCredentials(err)
		}
		r.Header.Set("Authorization", header)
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
