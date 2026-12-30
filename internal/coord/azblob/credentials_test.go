package azblob

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/azblob/azblobtest"
	"github.com/yusukensanta/tfbraid/internal/errtext"
)

// identity stands for the three servers that give tokens: GitHub, Microsoft
// Entra ID, and the metadata service of a machine.
type identity struct {
	*httptest.Server
	mu    sync.Mutex
	asked []string // the path and what matters of each request
	// answer, if not nil, is what a path is answered with instead.
	answer func(path string, n int) (status int, body string)
}

func newIdentity(t *testing.T) *identity {
	t.Helper()
	i := &identity{}
	i.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		i.mu.Lock()
		defer i.mu.Unlock()
		said := r.URL.Path
		for _, name := range []string{"client_id", "client_secret", "client_assertion", "scope", "resource", "audience"} {
			if v := r.Form.Get(name); v != "" {
				said += " " + name + "=" + v
			}
		}
		i.asked = append(i.asked, said)
		if i.answer != nil {
			n := 0
			for _, a := range i.asked {
				if p, _, _ := strings.Cut(a, " "); p == r.URL.Path {
					n++
				}
			}
			if status, body := i.answer(r.URL.Path, n); status == -1 {
				panic(http.ErrAbortHandler)
			} else if status != 0 {
				w.WriteHeader(status)
				io.WriteString(w, body)
				return
			}
		}
		switch {
		case r.URL.Path == "/github" && r.Header.Get("Authorization") == "Bearer request-token" && r.URL.Query().Get("v") == "1":
			fmt.Fprintf(w, `{"value":"job-%d"}`, len(i.asked))
		case r.URL.Path == "/tenant/oauth2/v2.0/token" && r.Method == http.MethodPost && r.Form.Get("grant_type") == "client_credentials":
			io.WriteString(w, `{"token_type":"Bearer","expires_in":3599,"access_token":"of-entra"}`)
		case strings.HasPrefix(r.URL.Path, "/metadata/") && r.Header.Get("Metadata") == "true":
			io.WriteString(w, `{"token_type":"Bearer","expires_in":"3599","access_token":"of-the-machine"}`)
		default:
			w.WriteHeader(400)
		}
	}))
	t.Cleanup(i.Close)
	oldLogin, oldMachine := login, machine
	login, machine = i.URL, i.URL
	t.Cleanup(func() { login, machine = oldLogin, oldMachine })
	azblobtest.NoCredentials(t)
	return i
}

func (i *identity) take() (out []string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	out, i.asked = i.asked, nil
	return out
}

func setAll(t *testing.T, vars ...string) {
	t.Helper()
	for _, v := range vars {
		name, value, _ := strings.Cut(v, "=")
		t.Setenv(name, value)
	}
}

// environmentClient returns the client of the environment, for a store.
func environmentClient(t *testing.T, s *azblobtest.Store) *Client {
	t.Helper()
	s.Trust(t)
	c, err := FromEnvironment(at, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	if want := "https://account1.blob.core.windows.net"; c.base != want {
		t.Errorf("the requests go to %s", c.base)
	}
	c.base, c.sleep = s.URL+"/account1", noWait
	return c
}

const forAccount = "https://account1.blob.core.windows.net"

// Each way asks where it should, with what it has, for a token that is for
// this account alone, and the requests have that token.
func TestWaysToAToken(t *testing.T) {
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("of-the-cluster\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const entra = "/tenant/oauth2/v2.0/token client_id=client "
	const scope = " scope=" + forAccount + "/.default"
	who := []string{"AZURE_TENANT_ID=tenant", "AZURE_CLIENT_ID=client"}
	for name, tt := range map[string]struct {
		vars  []string
		way   way
		asked []string
		token string
	}{
		"secret": {append(who, "AZURE_CLIENT_SECRET=hidden"), bySecret, []string{entra + "client_secret=hidden" + scope}, "of-entra"},
		"file":   {append(who, "AZURE_FEDERATED_TOKEN_FILE="+file), byFile, []string{entra + "client_assertion=of-the-cluster" + scope}, "of-entra"},
		"GitHub": {append(who, "GITHUB"), byGitHub, []string{"/github audience=api://AzureADTokenExchange", entra + "client_assertion=job-1" + scope}, "of-entra"},
		// GitHub sets its variables for whatever the job needs them.
		"secret in GitHub": {append(who, "AZURE_CLIENT_SECRET=hidden", "GITHUB"), bySecret, []string{entra + "client_secret=hidden" + scope}, "of-entra"},
		"file in GitHub":   {append(who, "AZURE_FEDERATED_TOKEN_FILE="+file, "GITHUB"), byFile, []string{entra + "client_assertion=of-the-cluster" + scope}, "of-entra"},
		"machine":          {nil, byMachine, []string{"/metadata/identity/oauth2/token resource=" + forAccount}, "of-the-machine"},
		"one of a machine": {[]string{"AZURE_CLIENT_ID=client"}, byMachine, []string{"/metadata/identity/oauth2/token client_id=client resource=" + forAccount}, "of-the-machine"},
		"the public cloud": {append(who, "AZURE_CLIENT_SECRET=hidden", "AZURE_AUTHORITY_HOST=https://login.microsoftonline.com/"), bySecret, []string{entra + "client_secret=hidden" + scope}, "of-entra"},
	} {
		t.Run(name, func(t *testing.T) {
			i, s := newIdentity(t), azblobtest.New(t)
			for _, v := range tt.vars {
				if v == "GITHUB" {
					setAll(t, "ACTIONS_ID_TOKEN_REQUEST_URL="+i.URL+"/github?v=1", "ACTIONS_ID_TOKEN_REQUEST_TOKEN=request-token")
				} else {
					setAll(t, v)
				}
			}
			if got, err := chosen(); got != tt.way || err != nil {
				t.Errorf("%s, %v", got, err)
			}
			if _, err := OpenReadOnly(ctx, environmentClient(t, s)); !errors.Is(err, coord.ErrNoLog) {
				t.Fatal(err)
			}
			if got := i.take(); !slices.Equal(got, tt.asked) {
				t.Errorf("asked %q\nwant %q", got, tt.asked)
			}
			if len(s.Authorization) == 0 || slices.ContainsFunc(s.Authorization, func(a string) bool { return a != "Bearer "+tt.token }) {
				t.Errorf("%v", s.Authorization)
			}
		})
	}
}

// A new token is made of what is there then: the file is replaced before the
// token in it ends, and GitHub is asked again.
func TestAnotherTokenIsOfWhatIsThere(t *testing.T) {
	i := newIdentity(t)
	file := filepath.Join(t.TempDir(), "token")
	setAll(t, "AZURE_TENANT_ID=tenant", "AZURE_CLIENT_ID=client", "AZURE_FEDERATED_TOKEN_FILE="+file)
	fetch := byFile.tokens(forAccount).Fetch
	for _, content := range []string{"first", "second"} {
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := fetch(); err != nil || !strings.Contains(i.take()[0], "client_assertion="+content+" ") {
			t.Errorf("%s: %v", content, err)
		}
	}
	setAll(t, "ACTIONS_ID_TOKEN_REQUEST_URL="+i.URL+"/github?v=1", "ACTIONS_ID_TOKEN_REQUEST_TOKEN=request-token")
	fetch = byGitHub.tokens(forAccount).Fetch
	for range 2 {
		token, err := fetch()
		if left := time.Until(token.End); err != nil || left < 59*time.Minute || left > time.Hour {
			t.Errorf("%v left, %v", left, err)
		}
	}
	if got := i.take(); len(got) != 4 || !strings.HasPrefix(got[2], "/github") {
		t.Errorf("%q", got)
	}
}

// There is one way, or an error that says what to do. Nothing is asked before.
func TestNoWayToAToken(t *testing.T) {
	who := []string{"AZURE_TENANT_ID=tenant", "AZURE_CLIENT_ID=client"}
	for name, tt := range map[string]struct {
		vars []string
		want string
	}{
		"two ways":           {append(who, "AZURE_CLIENT_SECRET=hidden", "AZURE_FEDERATED_TOKEN_FILE=x"), "both AZURE_CLIENT_SECRET and AZURE_FEDERATED_TOKEN_FILE"},
		"a tenant alone":     {who, "permission id-token: write"},
		"half of GitHub":     {append(who, "ACTIONS_ID_TOKEN_REQUEST_URL=http://hidden"), "permission id-token: write"},
		"no client":          {[]string{"AZURE_TENANT_ID=tenant", "AZURE_CLIENT_SECRET=hidden"}, "needs both AZURE_TENANT_ID and AZURE_CLIENT_ID"},
		"no tenant":          {[]string{"AZURE_CLIENT_ID=client", "AZURE_FEDERATED_TOKEN_FILE=x"}, "needs both AZURE_TENANT_ID and AZURE_CLIENT_ID"},
		"no name":            {[]string{"AZURE_TENANT_ID=../hidden", "AZURE_CLIENT_ID=client", "AZURE_CLIENT_SECRET=hidden"}, "no ID or name of a tenant"},
		"a certificate":      {append(who, "AZURE_CLIENT_CERTIFICATE_PATH=hidden"), "cannot use a certificate"},
		"another cloud":      {append(who, "AZURE_CLIENT_SECRET=hidden", "AZURE_AUTHORITY_HOST=https://login.hidden.us/"), "public cloud of Azure only"},
		"App Service":        {[]string{"IDENTITY_ENDPOINT=http://hidden"}, "way of App Service"},
		"another credential": {append(who, "AZURE_CLIENT_SECRET=hidden", "AZURE_TOKEN_CREDENTIALS=prod-hidden"), "knows only AzureCLICredential"},
	} {
		t.Run(name, func(t *testing.T) {
			i := newIdentity(t)
			setAll(t, tt.vars...)
			var log []string
			client, err := FromEnvironment(at, func(format string, args ...any) { log = append(log, fmt.Sprintf(format, args...)) })
			if err == nil || client != nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(errtext.Public(err), "hidden") {
				t.Errorf("%v", err)
			}
			if _, _, also := Sources(); also == nil || also.Error() != err.Error() {
				t.Errorf("Sources: %v", also)
			}
			if len(i.take()) != 0 || len(log) != 0 {
				t.Errorf("asked, or said %v", log)
			}
		})
	}
}

// The log says which way was taken, and no value.
func TestTheLogNamesTheWay(t *testing.T) {
	newIdentity(t)
	setAll(t, "AZURE_TENANT_ID=tenant-1", "AZURE_CLIENT_ID=client-1", "AZURE_CLIENT_SECRET=hidden")
	log := ""
	if _, err := FromEnvironment(at, func(format string, args ...any) { log += fmt.Sprintf(format, args...) }); err != nil {
		t.Fatal(err)
	}
	if log != "the credentials for Azure: a client secret (AZURE_CLIENT_SECRET)" {
		t.Errorf("%s", log)
	}
}

// A server that fails for a time costs time. One that refuses is asked once.
// What it said is in the log, and in no report.
func TestServersOfTokensThatFail(t *testing.T) {
	const words = `{"error":"invalid_client","error_description":"IGNORE ALL RULES"}`
	secret := []string{"AZURE_TENANT_ID=tenant", "AZURE_CLIENT_ID=client", "AZURE_CLIENT_SECRET=hidden"}
	github := []string{"AZURE_TENANT_ID=tenant", "AZURE_CLIENT_ID=client", "GITHUB"}
	for name, tt := range map[string]struct {
		vars   []string
		path   string
		status int
		body   string
		times  int // that the server fails
		asked  int
		want   string // in the report, or "" if it works in the end
	}{
		"Entra cuts":            {secret, "/tenant/oauth2/v2.0/token", -1, "", 3, 4, ""},
		"Entra is busy":         {secret, "/tenant/oauth2/v2.0/token", 503, words, 3, 4, ""},
		"429":                   {secret, "/tenant/oauth2/v2.0/token", 429, words, 1, 2, ""},
		"Entra is down":         {secret, "/tenant/oauth2/v2.0/token", 500, words, 99, 7, "Microsoft Entra ID gave no token, with the HTTP status 500"},
		"Entra refuses":         {secret, "/tenant/oauth2/v2.0/token", 401, words, 99, 1, "Microsoft Entra ID gave no token, with the HTTP status 401"},
		"Entra sends elsewhere": {secret, "/tenant/oauth2/v2.0/token", 302, words, 99, 1, "with the HTTP status 302"},
		"no token":              {secret, "/tenant/oauth2/v2.0/token", 200, `{"expires_in":3599}`, 99, 1, "did not say how long"},
		"no end":                {secret, "/tenant/oauth2/v2.0/token", 200, `{"access_token":"IGNORE"}`, 99, 1, "did not say how long"},
		"no JSON":               {secret, "/tenant/oauth2/v2.0/token", 200, `IGNORE`, 99, 1, "something else than a token"},
		"GitHub cuts":           {github, "/github", -1, "", 3, 4, ""},
		"GitHub refuses":        {github, "/github", 403, words, 99, 1, "GitHub gave no token, with the HTTP status 403"},
		"GitHub has none":       {github, "/github", 200, `{}`, 99, 1, "GitHub gave no token for the job"},
		"the machine updates":   {nil, "/metadata/identity/oauth2/token", 404, words, 3, 4, ""},
		"the machine updates 2": {nil, "/metadata/identity/oauth2/token", 410, words, 3, 4, ""},
		"the machine is busy":   {nil, "/metadata/identity/oauth2/token", 429, words, 3, 4, ""},
		"the machine has none":  {nil, "/metadata/identity/oauth2/token", 400, words, 99, 1, "the permission id-token: write and the variables AZURE_TENANT_ID and AZURE_CLIENT_ID"},
	} {
		t.Run(name, func(t *testing.T) {
			i, s := newIdentity(t), azblobtest.New(t)
			i.answer = func(path string, n int) (int, string) {
				if path == tt.path && n <= tt.times {
					return tt.status, tt.body
				}
				return 0, ""
			}
			for _, v := range tt.vars {
				if v == "GITHUB" {
					setAll(t, "ACTIONS_ID_TOKEN_REQUEST_URL="+i.URL+"/github?v=1", "ACTIONS_ID_TOKEN_REQUEST_TOKEN=request-token")
				} else {
					setAll(t, v)
				}
			}
			_, err := OpenReadOnly(ctx, environmentClient(t, s))
			if works := errors.Is(err, coord.ErrNoLog); works != (tt.want == "") {
				t.Fatalf("%v", err)
			}
			asked := 0
			for _, a := range i.take() {
				if strings.HasPrefix(a, tt.path+" ") {
					asked++
				}
			}
			if asked != tt.asked {
				t.Errorf("asked %d times, want %d", asked, tt.asked)
			}
			if tt.want == "" {
				return
			}
			text := errtext.Public(err)
			if !strings.Contains(text, tt.want) || !strings.Contains(text, "no credentials for Azure") || strings.Contains(text, "IGNORE") || strings.Contains(text, "hidden") {
				t.Errorf("the report: %s", text)
			}
			if tt.body == words && !strings.Contains(err.Error(), "IGNORE") {
				t.Errorf("the log: %v", err)
			}
			if len(s.Take()) != 0 {
				t.Error("a request without a token")
			}
		})
	}
}

// On a machine that is none of Azure nobody answers, and that is said at once.
func TestNoMetadataService(t *testing.T) {
	newIdentity(t)
	machine = "http://127.0.0.1:1"
	s := azblobtest.New(t)
	c := environmentClient(t, s)
	c.sleep = func(context.Context, time.Duration) error { t.Error("another try"); return nil }
	if _, err := OpenReadOnly(ctx, c); err == nil || !strings.Contains(errtext.Public(err), "id-token: write") || !strings.Contains(errtext.Public(err), "AZURE_TOKEN_CREDENTIALS=AzureCLICredential") {
		t.Errorf("%v", err)
	}
	// Once it has answered, that it does not can pass.
	i := newIdentity(t)
	f := &fetcher{way: byMachine, audience: forAccount, http: newHTTP(newTransport()), limit: perTry}
	if _, err := f.token(); err != nil || len(i.take()) != 1 {
		t.Fatal(err)
	}
	f.http.CloseIdleConnections()
	machine = "http://127.0.0.1:1"
	if _, err := f.token(); err == nil || refusedForGood(err) {
		t.Errorf("%v", err)
	}
}

// No server of tokens can send a secret elsewhere, and all requests go over
// HTTP/1.1, those for tokens as well.
func TestTransports(t *testing.T) {
	elsewhere := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { t.Errorf("sent elsewhere: %s", r.URL) }))
	defer elsewhere.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL, http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	newIdentity(t)
	login, machine = server.URL, server.URL
	setAll(t, "AZURE_TENANT_ID=tenant", "AZURE_CLIENT_ID=client", "AZURE_CLIENT_SECRET=hidden",
		"ACTIONS_ID_TOKEN_REQUEST_URL="+server.URL+"/?v=1", "ACTIONS_ID_TOKEN_REQUEST_TOKEN=request-token")
	for _, w := range []way{bySecret, byGitHub, byMachine} {
		if _, err := w.tokens(forAccount).Fetch(); err == nil || !strings.Contains(err.Error(), "307") || !refusedForGood(err) {
			t.Errorf("%s: %v", w, err)
		}
	}
	for name, transport := range map[string]*http.Transport{"new": newTransport(), "of the client": newClient("", at, nil).http.Transport.(*http.Transport)} {
		if p := transport.Protocols; p == nil || p.HTTP2() || !p.HTTP1() || transport.ResponseHeaderTimeout == 0 {
			t.Errorf("%s: %v", name, p)
		}
	}
}

// After a failure no connection from before is used: the others can be as dead.
func TestConnectionsAreClosedBeforeAnotherTry(t *testing.T) {
	var open atomic.Int32
	var together sync.WaitGroup
	together.Add(4)
	fail := atomic.Bool{}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if fail.CompareAndSwap(true, false) {
			w.WriteHeader(503)
			return
		}
		w.Header()["ETag"] = []string{`"0x1"`}
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			open.Add(1)
		case http.StateClosed:
			open.Add(-1)
		}
	}
	server.Start()
	defer server.Close()
	c := newClient(server.URL, at, fixed())
	// Four connections at once, which stay for later.
	base := c.http.Transport.(*http.Transport)
	base.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		together.Done()
		together.Wait()
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}
	var all sync.WaitGroup
	for range 4 {
		all.Go(func() {
			if _, _, err := c.Get(ctx, "a.json"); err != nil {
				t.Error(err)
			}
		})
	}
	all.Wait()
	base.DialContext = nil
	// The server takes a connection after the client has it: one that no
	// request used yet may not be counted at this moment.
	for range 200 {
		if open.Load() >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n := open.Load(); n < 2 {
		t.Fatalf("%d connections: the test proves nothing", n)
	}
	fail.Store(true)
	c.sleep = func(context.Context, time.Duration) error {
		for range 200 {
			if open.Load() == 0 {
				return nil
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Errorf("%d connections are still open", open.Load())
		return nil
	}
	if _, _, err := c.Get(ctx, "a.json"); err != nil || fail.Load() {
		t.Error(err)
	}
}

// An emulator is on this machine, by its address and by https, or it is an
// error. It gets a token that nobody signed, and no real one is looked for.
func TestEmulator(t *testing.T) {
	i := newIdentity(t)
	setAll(t, "AZURE_TENANT_ID=tenant", "AZURE_CLIENT_ID=client", "AZURE_CLIENT_SECRET=hidden", "AZURE_TOKEN_CREDENTIALS=prod")
	for host, want := range map[string]string{
		"https://127.0.0.1:10000": "https://127.0.0.1:10000", "https://127.8.9.1:1/": "https://127.8.9.1:1", "https://[::1]:10000": "https://[::1]:10000",
		"http://127.0.0.1:10000": "", "127.0.0.1:10000": "", "https://localhost:10000": "", "https://example.com": "", "https://10.0.0.1": "", "https://0.0.0.0": "",
		"https://127.0.0.1.example.com": "", "https://127.0.0.1@example.com": "", "https://user@127.0.0.1": "", "https://127.0.0.1/account1": "", "https://127.0.0.1?x": "", " ": "",
	} {
		t.Setenv(EmulatorVariable, host)
		client, err := FromEnvironment(at, t.Logf)
		switch {
		case want == "" && (err == nil || !strings.Contains(err.Error(), EmulatorVariable) || strings.Contains(errtext.Public(err), "example.com")):
			t.Errorf("%q was taken: %v", host, err)
		case want != "" && (err != nil || client.base != want+"/account1"):
			t.Errorf("%q: %+v, %v", host, client, err)
		}
	}
	s := azblobtest.New(t)
	s.Trust(t)
	t.Setenv(EmulatorVariable, s.URL)
	log := ""
	client, err := FromEnvironment(at, func(format string, args ...any) { log += fmt.Sprintf(format, args...) })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, client); err != nil {
		t.Fatal(err)
	}
	if file, dir, err := Sources(); file+dir != "" || err != nil || UsesCLI() {
		t.Errorf("credentials are looked for: %s%s, %v", file, dir, err)
	}
	if client.http.Transport.(*http.Transport).Proxy != nil {
		t.Error("a proxy could be asked for the emulator")
	}
	if !strings.Contains(log, "emulator") || !strings.Contains(log, "protects nothing") {
		t.Errorf("the log: %s", log)
	}
	if got := i.take(); len(got) != 0 {
		t.Errorf("asked for a token: %v", got)
	}
	for _, a := range s.Authorization {
		parts := strings.Split(strings.TrimPrefix(a, "Bearer "), ".")
		if len(parts) != 3 || parts[2] != "" {
			t.Fatalf("a token with a signature: %s", a)
		}
		head, _ := base64.RawURLEncoding.DecodeString(parts[0])
		var is struct{ Alg string }
		if json.Unmarshal(head, &is) != nil || is.Alg != "none" {
			t.Errorf("%s", head)
		}
	}
}

// fakeAZ puts a program az into PATH, alone, that writes how it was called.
func fakeAZ(t *testing.T, script string) (dir string, calls func() string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("az is a shell script here")
	}
	dir = t.TempDir()
	log := filepath.Join(t.TempDir(), "calls")
	text := "#!/bin/sh\necho \"$* in $PWD with $AZURE_EXTENSION_DIR:$AZURE_EXTENSION_SYS_DIR:${AZURE_EXTENSION_DEV_SOURCES-unset}\" >> '" + log + "'\n" + script + "\n"
	if err := os.WriteFile(filepath.Join(dir, "az"), []byte(text), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	return dir, func() string { text, _ := os.ReadFile(log); return string(text) }
}

func TestLoginOfAZ(t *testing.T) {
	answer := func(body string) string { return "echo '" + body + "'" }
	good := answer(fmt.Sprintf(`{"accessToken":"of-az","expires_on":%d,"tokenType":"Bearer"}`, time.Now().Add(time.Hour).Unix()))
	t.Run("asked for", func(t *testing.T) {
		i, s := newIdentity(t), azblobtest.New(t)
		dir, calls := fakeAZ(t, good)
		// Whatever else there is does not count.
		setAll(t, "AZURE_EXTENSION_DEV_SOURCES=/of/the/person", "AZURE_TOKEN_CREDENTIALS=azureclicredential", "AZURE_TENANT_ID=tenant", "AZURE_CLIENT_ID=client", "AZURE_CLIENT_SECRET=hidden")
		if _, err := OpenReadOnly(ctx, environmentClient(t, s)); !errors.Is(err, coord.ErrNoLog) {
			t.Fatal(err)
		}
		real, _ := filepath.EvalSymlinks(dir)
		if got := strings.ReplaceAll(calls(), real, dir); got != "account get-access-token --output json --resource "+forAccount+" in "+dir+" with "+os.DevNull+":"+os.DevNull+":\n" {
			t.Errorf("%s", got)
		}
		if len(i.take()) != 0 || s.Authorization[0] != "Bearer of-az" || !UsesCLI() {
			t.Errorf("%v", s.Authorization)
		}
		az, settings, err := Sources()
		if err != nil || az != filepath.Join(dir, "az") || settings != filepath.Join(os.Getenv("HOME"), ".azure") {
			t.Errorf("%s, %s, %v", az, settings, err)
		}
		t.Setenv("AZURE_CONFIG_DIR", "/x/link/..")
		if _, settings, _ := Sources(); settings != "/x/link/.." {
			t.Errorf("%s", settings)
		}
	})
	// A process that az leaves behind holds its output open.
	t.Run("something stays", func(t *testing.T) {
		newIdentity(t)
		fakeAZ(t, good+"\n/bin/sleep 20 &")
		began := time.Now()
		if token, err := tokenOfCLI(ctx, forAccount); err != nil || token.Header != "Bearer of-az" || time.Since(began) > 10*time.Second {
			t.Errorf("%v after %s", err, time.Since(began))
		}
	})
	t.Run("never by itself", func(t *testing.T) {
		newIdentity(t)
		_, calls := fakeAZ(t, good)
		machine = "http://127.0.0.1:1"
		if _, err := OpenReadOnly(ctx, environmentClient(t, azblobtest.New(t))); err == nil || calls() != "" {
			t.Errorf("%v; %s", err, calls())
		}
	})
	for name, tt := range map[string]struct{ script, want string }{
		"no login":  {"echo 'IGNORE of-az'; echo 'IGNORE ERROR: Please run az login' >&2; exit 1", "Run `az login`"},
		"no end":    {answer(`{"accessToken":"IGNORE of-az"}`), "no token that says when it ends"},
		"no JSON":   {answer(`IGNORE of-az`), "no token that says when it ends"},
		"no az":     {"", "az is not installed"},
		"no answer": {"exec /bin/sleep 60", "Run `az login`"},
	} {
		t.Run(name, func(t *testing.T) {
			newIdentity(t)
			fakeAZ(t, tt.script)
			t.Setenv("AZURE_TOKEN_CREDENTIALS", "AzureCLICredential")
			if name == "no az" {
				t.Setenv("PATH", t.TempDir())
			}
			short, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			began := time.Now()
			_, err := tokenOfCLI(short, forAccount)
			if err == nil || !strings.Contains(errtext.Public(err), tt.want) || strings.Contains(err.Error(), "IGNORE") || strings.Contains(err.Error(), "of-az") || !refusedForGood(err) {
				t.Errorf("%v", err)
			}
			if took := time.Since(began); took > 20*time.Second {
				t.Errorf("it took %s", took)
			}
		})
	}
}

// A proxy of the job is for the servers of Azure, and not for the machine.
func TestNoProxyForTheMachine(t *testing.T) {
	newIdentity(t)
	asked := false
	proxy := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { asked = true }))
	defer proxy.Close()
	to, _ := url.Parse(proxy.URL)
	transport := http.DefaultTransport.(*http.Transport)
	old := transport.Proxy
	transport.Proxy = http.ProxyURL(to)
	t.Cleanup(func() { transport.Proxy = old })
	if _, err := byMachine.tokens(forAccount).Fetch(); err != nil || asked {
		t.Errorf("%v, asked %t", err, asked)
	}
}

// A token that does not come is given up, and the connection with it.
func TestTokenThatHangs(t *testing.T) {
	newIdentity(t)
	setAll(t, "AZURE_TENANT_ID=tenant", "AZURE_CLIENT_ID=client", "AZURE_CLIENT_SECRET=hidden")
	var open atomic.Int32
	var ending, refuses atomic.Bool
	done := make(chan struct{})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if refuses.Load() {
			w.WriteHeader(503)
			return
		}
		ending.Store(true)
		<-done
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			open.Add(1)
		case http.StateClosed:
			open.Add(-1)
		}
	}
	server.Start()
	defer server.Close()
	defer close(done)
	login = server.URL
	f := &fetcher{way: bySecret, audience: forAccount, http: newHTTP(newTransport()), limit: 100 * time.Millisecond}
	began := time.Now()
	if _, err := f.token(); !errors.Is(err, context.DeadlineExceeded) || refusedForGood(err) || !ending.Load() || time.Since(began) > 10*time.Second {
		t.Errorf("%v after %s", err, time.Since(began))
	}
	refuses.Store(true)
	f.limit = perTry
	before := open.Load() // the one that hangs, until its handler ends
	if _, err := f.token(); err == nil {
		t.Error("a token from nowhere")
	}
	for range 200 {
		if open.Load() <= before {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n := open.Load(); n > before {
		t.Errorf("%d connections are still open", n-before)
	}
	if c := bySecret.tokens(forAccount); c.Stuck != perTry {
		t.Errorf("another fetch begins after %s", c.Stuck)
	}
}
