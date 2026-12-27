package azblob

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord/tokens"
	"github.com/yusukensanta/tfbraid/internal/errtext"
)

// The variables of the job that say which credentials to use. Those of the
// provider and the backend of Terraform (ARM_*) are not read.
const (
	tenantVariable = "AZURE_TENANT_ID"
	clientVariable = "AZURE_CLIENT_ID"
	secretVariable = "AZURE_CLIENT_SECRET"
	fileVariable   = "AZURE_FEDERATED_TOKEN_FILE"
	cloudVariable  = "AZURE_AUTHORITY_HOST"
	// GitHub sets these two in a job that has the permission id-token: write.
	githubURLVariable   = "ACTIONS_ID_TOKEN_REQUEST_URL"
	githubTokenVariable = "ACTIONS_ID_TOKEN_REQUEST_TOKEN"

	forGitHub = "In GitHub Actions the job needs the permission id-token: write and the variables " + tenantVariable + " and " + clientVariable
)

// Where tokens come from, and variables for the tests.
var (
	login   = "https://login.microsoftonline.com"
	machine = "http://169.254.169.254"
)

// way is one of the ways to get a token. There is always exactly one, and never
// another where it fails: the other would be somebody else.
type way string

const (
	bySecret  way = "a client secret (" + secretVariable + ")"
	byFile    way = "a federated token in a file (" + fileVariable + ")"
	byGitHub  way = "the token of the job from GitHub (" + githubURLVariable + ")"
	byMachine way = "the managed identity of this machine"
	byCLI     way = "the login of az (" + cliVariable + ")"
)

// chosen returns the way that the environment asks for. What is named goes
// before what is only there: GitHub sets its variables in every job that has
// the permission, whatever that is for.
func chosen() (way, error) {
	set := func(name string) bool { return os.Getenv(name) != "" }
	if host := os.Getenv(cloudVariable); host != "" && strings.TrimSuffix(host, "/") != "https://login.microsoftonline.com" {
		return "", errtext.Errorf("%s is %s, and tfbraid knows the public cloud of Azure only", cloudVariable, errtext.Name(host))
	}
	if set(cliVariable) {
		return byCLI, checkCLI()
	}
	named := way("")
	switch {
	case set(secretVariable) && set(fileVariable):
		return "", fmt.Errorf("both %s and %s are set, and they can be of different identities: unset one", secretVariable, fileVariable)
	case set(secretVariable):
		named = bySecret
	case set(fileVariable):
		named = byFile
	case set("AZURE_CLIENT_CERTIFICATE_PATH"):
		return "", errors.New("AZURE_CLIENT_CERTIFICATE_PATH is set, and tfbraid cannot use a certificate: use a federated token, a managed identity, or a client secret")
	case set(tenantVariable) && set(githubURLVariable) && set(githubTokenVariable):
		named = byGitHub
	case set(tenantVariable):
		return "", fmt.Errorf("%s is set, and nothing that proves who the job is. %s. Elsewhere set %s or %s, or unset %s to use the managed identity of the machine",
			tenantVariable, forGitHub, secretVariable, fileVariable, tenantVariable)
	case set("IDENTITY_ENDPOINT"), set("MSI_ENDPOINT"), set("IMDS_ENDPOINT"):
		return "", errors.New("this machine gives its managed identity in the way of App Service, Azure Arc, or the like (IDENTITY_ENDPOINT, MSI_ENDPOINT, or IMDS_ENDPOINT is set), " +
			"and tfbraid knows only that of a virtual machine: use a federated token or a client secret")
	default:
		return byMachine, nil
	}
	if !set(tenantVariable) || !set(clientVariable) {
		return "", fmt.Errorf("the credentials for Azure are %s, and that needs both %s and %s", named, tenantVariable, clientVariable)
	}
	if !tenantName.MatchString(os.Getenv(tenantVariable)) {
		return "", fmt.Errorf("%s is no ID or name of a tenant", tenantVariable)
	}
	return named, nil
}

// tenantName is what a tenant can be called: it becomes a part of an address.
var tenantName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]*$`)

// Sources are the file and the directory, or "", whose content decides who the
// job is, or that are started for that. The file may not be one of the
// repository, and the directory may have none of it.
func Sources() (file, dir string, err error) {
	if os.Getenv(EmulatorVariable) != "" {
		return "", "", nil
	}
	switch by, err := chosen(); {
	case err != nil:
		return "", "", err
	case by == byFile:
		return os.Getenv(fileVariable), "", nil
	case by == byCLI:
		return findCLI()
	}
	return "", "", nil
}

// tokens returns the token of a way, which is fetched when it is needed. It is
// fetched as long as the client is used, also after an interrupt: an apply
// still records what it did.
func (w way) tokens(audience string) *tokens.Cache {
	transport := newTransport()
	if w == byMachine {
		transport.Proxy = nil // it is on the machine, or nowhere
		transport.DialContext = (&net.Dialer{Timeout: 2 * time.Second}).DialContext
	}
	f := &fetcher{way: w, audience: audience, http: newHTTP(transport), limit: perTry}
	return &tokens.Cache{Stuck: f.limit, Fetch: f.token}
}

type fetcher struct {
	way      way
	audience string
	http     *http.Client
	limit    time.Duration // for one token
	reached  atomic.Bool   // the server of the machine has answered before
}

func (f *fetcher) token() (tokens.Token, error) {
	ctx, cancel := context.WithTimeout(context.Background(), f.limit)
	defer cancel()
	token, err := f.fetch(ctx)
	if err != nil {
		f.http.CloseIdleConnections()
	}
	return token, err
}

func (f *fetcher) fetch(ctx context.Context) (tokens.Token, error) {
	form := url.Values{"client_id": {os.Getenv(clientVariable)}}
	switch f.way {
	case byCLI:
		return tokenOfCLI(ctx, f.audience)
	case byMachine:
		return f.ofMachine(ctx)
	case bySecret:
		form.Set("client_secret", os.Getenv(secretVariable))
		return f.exchange(ctx, form)
	case byFile:
		// It is replaced before it ends, so it is read each time.
		text, err := os.ReadFile(os.Getenv(fileVariable))
		if err != nil {
			return tokens.Token{}, forGood(fmt.Errorf("the file that %s names: %w", fileVariable, err))
		}
		return f.assert(ctx, form, string(text))
	}
	// A token of GitHub lasts for minutes, so each exchange takes a new one.
	var given struct{ Value string }
	err := f.ask(ctx, "GitHub", http.MethodGet, os.Getenv(githubURLVariable)+"&audience="+url.QueryEscape("api://AzureADTokenExchange"),
		map[string]string{"Authorization": "Bearer " + os.Getenv(githubTokenVariable)}, "", &given)
	if err == nil && given.Value == "" {
		err = forGood(errors.New("GitHub gave no token for the job"))
	}
	if err != nil {
		return tokens.Token{}, err
	}
	return f.assert(ctx, form, given.Value)
}

// assert exchanges a token of another issuer.
func (f *fetcher) assert(ctx context.Context, form url.Values, token string) (tokens.Token, error) {
	form.Set("client_assertion_type", "urn:ietf:params:oauth:client-assertion-type:jwt-bearer")
	form.Set("client_assertion", strings.TrimSpace(token))
	return f.exchange(ctx, form)
}

// exchange asks Microsoft Entra ID for a token.
func (f *fetcher) exchange(ctx context.Context, form url.Values) (tokens.Token, error) {
	form.Set("grant_type", "client_credentials")
	form.Set("scope", f.audience+"/.default")
	var given given
	began := time.Now()
	err := f.ask(ctx, "Microsoft Entra ID", http.MethodPost, login+"/"+os.Getenv(tenantVariable)+"/oauth2/v2.0/token",
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, form.Encode(), &given)
	if err != nil {
		return tokens.Token{}, err
	}
	return given.token("Microsoft Entra ID", began)
}

// ofMachine asks the metadata service of a virtual machine.
func (f *fetcher) ofMachine(ctx context.Context) (tokens.Token, error) {
	query := url.Values{"api-version": {"2018-02-01"}, "resource": {f.audience}}
	if id := os.Getenv(clientVariable); id != "" {
		query.Set("client_id", id)
	}
	var given given
	began := time.Now()
	err := f.ask(ctx, "the metadata service of this machine", http.MethodGet, machine+"/metadata/identity/oauth2/token?"+query.Encode(),
		map[string]string{"Metadata": "true"}, "", &given)
	var r *refusal
	if errors.As(err, &r) {
		// Nobody is there, on a machine that is none of Azure.
		var dial *net.OpError
		nobody := r.status == 0 && !f.reached.Load() && errors.As(err, &dial) && dial.Op == "dial"
		// These two pass, by its documentation: it is being updated.
		updated := r.status == 404 || r.status == 410
		// The hosted runners of GitHub are machines in Azure, so something can
		// answer there, and it knows no identity of the job.
		return tokens.Token{}, &refusal{status: r.status, stays: nobody || r.stays && !updated,
			error: fmt.Errorf("%w. Without %s, tfbraid uses the managed identity of the machine. %s. For the login of az, set %s=%s",
				err, tenantVariable, forGitHub, cliVariable, cliValue)}
	}
	f.reached.Store(true)
	return given.token("the metadata service of this machine", began)
}

// given is the token in an answer. How long it lasts is a number in one of the
// two services and a text in the other.
type given struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   any    `json:"expires_in"`
}

// token counts from when it was asked for, so that a clock that is off does
// not matter.
func (g given) token(who string, began time.Time) (tokens.Token, error) {
	lasts, err := strconv.ParseFloat(fmt.Sprint(g.ExpiresIn), 64)
	if g.AccessToken == "" || err != nil || !(lasts > 0 && lasts < 1e7) {
		return tokens.Token{}, forGood(fmt.Errorf("%s gave no token, or did not say how long it lasts", who))
	}
	return tokens.Token{Header: "Bearer " + g.AccessToken, End: began.Add(time.Duration(lasts) * time.Second)}, nil
}

// ask sends one request to a server of tokens and reads its answer into out.
func (f *fetcher) ask(ctx context.Context, who, method, where string, header map[string]string, body string, out any) error {
	r, err := http.NewRequestWithContext(ctx, method, where, strings.NewReader(body))
	if err != nil {
		return forGood(fmt.Errorf("the address of %s cannot be used: %w", who, err))
	}
	for name, value := range header {
		r.Header.Set(name, value)
	}
	response, err := f.http.Do(r)
	if err != nil {
		return &refusal{error: fmt.Errorf("%s did not answer: %w", who, err)}
	}
	defer response.Body.Close()
	text, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	switch code := response.StatusCode; {
	case code != http.StatusOK:
		return &refusal{status: code, stays: !passes(code),
			error: errtext.Errorf("%s gave no token, with the HTTP status %d: %s", who, code, errtext.Printed(strings.TrimSpace(string(text))))}
	case err != nil:
		return &refusal{error: fmt.Errorf("%s did not answer to the end: %w", who, err)}
	case json.Unmarshal(text, out) != nil: // its error could have a piece of a token
		return forGood(fmt.Errorf("%s answered with something else than a token", who))
	}
	return nil
}

// refusal is why there is no token.
type refusal struct {
	error
	status int  // 0 if there was no answer
	stays  bool // another try cannot help
}

func (r *refusal) Unwrap() error { return r.error }

// forGood is a refusal that stays.
func forGood(err error) error { return &refusal{error: err, stays: true} }

// refusedForGood reports whether a failure to get a token will stay. What is
// not known here can pass.
func refusedForGood(err error) bool {
	var r *refusal
	return errors.As(err, &r) && r.stays
}
