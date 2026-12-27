package azblob

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord/tokens"
	"github.com/yusukensanta/tfbraid/internal/errtext"
)

const (
	// suffix is that of the hosts of the public cloud.
	suffix = ".blob.core.windows.net"
	// apiVersion is the first one that lists from a name on (startFrom).
	apiVersion = "2026-02-06"

	// EmulatorVariable names a server on this machine that stands in for Azure
	// Blob Storage, such as Azurite.
	EmulatorVariable = "TFBRAID_AZBLOB_EMULATOR"
	// perTry is how long one try of a request may take, with the wait for a
	// token, and patience for how long after the first one another is begun.
	// So a request ends after 106 seconds at the latest, or before that with
	// its context. A call of the coordinator can make several: the renewal of
	// a lease has a deadline of its own (package tx).
	perTry   = 30 * time.Second
	patience = time.Minute
)

// waits are what a request waits for before it is sent again, at most.
var waits = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 16 * time.Second}

// Client sends requests for the blobs of one address.
type Client struct {
	Address
	http   *http.Client
	base   string // with the account, without a slash at the end
	tokens *tokens.Cache
	perTry time.Duration
	sleep  func(context.Context, time.Duration) error
}

// FromEnvironment returns a client with the credentials that the environment
// of the job gives. Nothing that a change can write has a part in it: whoever
// calls this has made sure that Sources are none of the repository.
func FromEnvironment(at Address, logf func(format string, args ...any)) (*Client, error) {
	if host := os.Getenv(EmulatorVariable); host != "" {
		base, err := emulator(host)
		if err != nil {
			return nil, err
		}
		logf("%s is set: the coordinator is in an emulator of Azure Blob Storage on this machine, which protects nothing, and not in Azure", EmulatorVariable)
		c := newClient(base+"/"+at.Account, at, &tokens.Cache{Stuck: perTry, Fetch: func() (tokens.Token, error) { return unsigned(at.audience()), nil }})
		c.http.Transport.(*http.Transport).Proxy = nil
		return c, nil
	}
	way, err := chosen()
	if err != nil {
		return nil, err
	}
	logf("the credentials for Azure: %s", way)
	return newClient("https://"+at.Account+suffix, at, way.tokens(at.audience())), nil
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
	t.DisableCompression = true
	return t
}

// newHTTP returns a client that follows no redirect: no answer of these
// servers is one, and a token or a secret goes nowhere else.
func newHTTP(t *http.Transport) *http.Client {
	return &http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func newClient(base string, at Address, tokens *tokens.Cache) *Client {
	return &Client{Address: at, http: newHTTP(newTransport()), base: base, tokens: tokens, sleep: sleep, perTry: perTry}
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
// another job in another. A name is refused, too, because what it stands for
// is for others to say.
func emulator(host string) (string, error) {
	u, err := url.Parse(host)
	if err == nil && u.Scheme == "https" && u.User == nil && strings.Trim(u.Path, "/") == "" && u.RawQuery == "" && u.Fragment == "" {
		if ip := net.ParseIP(u.Hostname()); ip != nil && ip.IsLoopback() {
			return "https://" + u.Host, nil
		}
	}
	return "", errtext.Errorf("%s is %s, and tfbraid takes an emulator of Azure Blob Storage only by https and an address of this machine, "+
		"such as https://127.0.0.1:10000. Unset it to use Azure", EmulatorVariable, errtext.Name(host))
}

// unsigned returns a token that nobody signed. An emulator wants to see one,
// and no server that checks tokens takes it.
func unsigned(audience string) tokens.Token {
	now := time.Now()
	end := now.Add(time.Hour)
	part := func(v map[string]any) string {
		text, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(text)
	}
	began := now.Add(-time.Minute).Unix()
	return tokens.Token{End: end, Header: "Bearer " + part(map[string]any{"alg": "none", "typ": "JWT"}) + "." +
		part(map[string]any{"aud": audience, "iss": "https://sts.windows.net/emulator/", "iat": began, "nbf": began, "exp": end.Unix()}) + "."}
}

// noCredentials is an error about the credentials. What a server of tokens
// answered can be in it, which is for the log.
func noCredentials(err error) error {
	return errtext.Errorf("the job has no credentials for Azure, or they do not work: %w", err)
}

// request is one for a blob or the container.
type request struct {
	operation string // as the reference of the API calls it
	method    string
	key       string // of a blob with the prefix, or "" for the container
	query     url.Values
	header    map[string]string
	body      []byte
}

// address is where a request goes. The parts of a name keep their slashes.
func (c *Client) address(r request) string {
	whole := c.base + "/" + c.Container
	if r.key != "" {
		parts := strings.Split(r.key, "/")
		for i, p := range parts {
			parts[i] = url.PathEscape(p)
		}
		whole += "/" + strings.Join(parts, "/")
	}
	if len(r.query) > 0 {
		// A plus is a space in a form, and need not be one in an address.
		whole += "?" + strings.ReplaceAll(r.query.Encode(), "+", "%20")
	}
	return whole
}

// answer is one with a status of success, read as a whole.
type answer struct {
	header http.Header
	body   []byte
}

// do sends a request, and again where that can help: after a failure of the
// network, and after the statuses by which Azure says so. A write is sent with
// the same condition each time. So after an answer that was lost, the
// repetition of a write that was stored is refused, and package object finds
// out that it was its own. Whether a write that got a 5xx was stored is not
// promised either, and is found out the same way.
func (c *Client) do(ctx context.Context, r request) (answer, error) {
	began := time.Now()
	for try := 0; ; try++ {
		got, again, err := c.once(ctx, r)
		if err == nil || !again || try == len(waits) || ctx.Err() != nil || time.Since(began) > patience {
			return got, err
		}
		// Other connections can be as dead as the one that failed.
		c.http.CloseIdleConnections()
		// At random, so that processes that got in each other's way do not again.
		if stopped := c.sleep(ctx, waits[try]/2+rand.N(waits[try]/2)); stopped != nil {
			return got, errtext.Errorf("%w; and no time is left for another try: %w", err, stopped)
		}
	}
}

// leased is the code for a write of a blob that somebody has a lease on. A
// lease can be of some seconds, nothing was stored, and the condition goes
// along, so the write is sent again; but it says nothing of the condition.
const leased = "LeaseIdMissing"

// passes reports whether a status is one of a failure that can pass.
func passes(code int) bool { return code == 408 || code == 429 || code >= 500 }

// once sends a request once and says whether another try can help.
func (c *Client) once(ctx context.Context, r request) (got answer, again bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, c.perTry)
	defer cancel()
	q, err := http.NewRequestWithContext(ctx, r.method, c.address(r), bytes.NewReader(r.body))
	if err != nil {
		return got, false, &failure{operation: r.operation, err: err}
	}
	for name, value := range r.header {
		q.Header.Set(name, value)
	}
	q.Header.Set("x-ms-version", apiVersion)
	header, err := c.tokens.Get(ctx)
	if err != nil {
		return got, !refusedForGood(err), noCredentials(err)
	}
	q.Header.Set("Authorization", header)
	response, err := c.http.Do(q)
	if err != nil {
		return got, true, &failure{operation: r.operation, err: err}
	}
	defer response.Body.Close()
	want := http.StatusOK
	if r.method == http.MethodPut {
		want = http.StatusCreated
	}
	if response.StatusCode != want {
		f := refused(r.operation, response)
		return got, passes(f.status) || is(f, 412, leased), f
	}
	got.header = response.Header
	if got.body, err = io.ReadAll(response.Body); err != nil {
		return got, true, &failure{operation: r.operation, err: err}
	}
	return got, false, nil
}
