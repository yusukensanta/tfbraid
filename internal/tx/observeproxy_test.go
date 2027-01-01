package tx

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/proxy"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

func withProxyOptions(t *testing.T, options proxy.Options) {
	t.Helper()
	old := proxyOptions
	t.Cleanup(func() { proxyOptions = old })
	proxyOptions = func() proxy.Options { return options }
}

type deadListener struct{ net.Listener }

func (deadListener) Accept() (net.Conn, error) { return nil, errors.New("the listener broke") }

// A proxy that cannot start, or that stops while the plan is made, refuses the
// plan: it is not made without observation.
func TestPlanWithAProxyThatFails(t *testing.T) {
	f := newFixture(t, ".", "", data("a", `input = "1"`))
	f.branch("change", data("a", `input = "2"`))
	for want, listen := range map[string]func() (net.Listener, error){
		"could not be started": func() (net.Listener, error) { return nil, errors.New("no port") },
		"stopped during the plan": func() (net.Listener, error) {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err == nil {
				t.Cleanup(func() { l.Close() })
			}
			return deadListener{l}, err
		},
	} {
		withProxyOptions(t, proxy.Options{Listen: listen})
		_, err := Plan(ctx, PlanOptions{Dir: f.root, Base: "main", Head: "change", Engine: f.bin, Observe: true})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q: %v", want, err)
		}
	}
}

// The password of the proxy is given to the engine of the plan with refresh and
// to no other command, and neither it nor a key is written anywhere.
func TestProxyPasswordStaysWithItsPlan(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the engine is wrapped in a shell script")
	}
	f := newFixture(t, ".", "", data("a", `input = "1"`))
	f.branch("change", data("a", `input = "2"`))
	record := filepath.Join(t.TempDir(), "record")
	wrapper := filepath.Join(t.TempDir(), "engine")
	// After the observed plan, the files of the private workspaces are
	// searched, but for what init fetched.
	script := `#!/bin/sh
echo "$* | HTTPS_PROXY=$HTTPS_PROXY https_proxy=$https_proxy NO_PROXY=$NO_PROXY no_proxy=$no_proxy" >> '` + record + `'
case "$HTTPS_PROXY" in http://tfbraid:*) ;; *) exec '` + f.bin + `' "$@" ;; esac
'` + f.bin + `' "$@"; status=$?
password=${HTTPS_PROXY#http://tfbraid:}; password=${password%%@*}
for a in "$@"; do case "$a" in -out=*) out=${a#-out=} ;; esac; done
tmp=$(dirname "$out")
grep -rl --exclude-dir=.terraform -e "$password" -e "PRIVATE KEY" "$tmp" | sed 's/^/FOUND /' >> '` + record + `'
echo "SEARCHED $(ls "$tmp/` + caFile + `")" >> '` + record + `'
exit $status
`
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NO_PROXY", ".amazonaws.com")
	logFile := filepath.Join(t.TempDir(), "log.db")
	c, err := sqlite.Open(ctx, logFile)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	var log bytes.Buffer
	rep, err := Plan(ctx, PlanOptions{Dir: f.root, Base: "main", Head: "change", Engine: wrapper, Coordinator: c, PRRef: "o/r#1", Observe: true, Log: &log})
	if err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	raw, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	var passwords []string
	observed, searched := 0, false
	for line := range strings.Lines(string(raw)) {
		refreshing := strings.HasPrefix(line, "plan ") && strings.Contains(line, "-refresh=true")
		m := regexp.MustCompile(`http://tfbraid:([0-9a-f]+)@`).FindStringSubmatch(line)
		switch {
		case strings.HasPrefix(line, "FOUND "):
			t.Errorf("the password or a key is in a file: %s", line)
		case strings.HasPrefix(line, "SEARCHED "):
			searched = strings.Contains(line, caFile)
		case refreshing != (m != nil):
			t.Errorf("the password is given to the wrong command: %s", line)
		case refreshing:
			observed, passwords = observed+1, append(passwords, m[1])
			if !strings.Contains(line, "NO_PROXY= no_proxy=\n") {
				t.Errorf("the engine of the plan can go around the proxy: %s", line)
			}
		}
	}
	if observed == 0 || !searched {
		t.Fatalf("no observed plan was seen:\n%s", raw)
	}
	doc, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	stored := [][]byte{doc, log.Bytes()}
	files, err := filepath.Glob(logFile + "*")
	if err != nil || len(files) == 0 {
		t.Fatal(files, err)
	}
	for _, file := range files {
		content, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		stored = append(stored, content)
	}
	for _, content := range stored {
		if slices.ContainsFunc(passwords, func(p string) bool { return bytes.Contains(content, []byte(p)) }) {
			t.Error("the password of the proxy was stored or reported")
		}
	}
	if os.Getenv("HTTPS_PROXY") != "" && strings.Contains(os.Getenv("HTTPS_PROXY"), "tfbraid:") {
		t.Error("the environment of tfbraid has the proxy")
	}
}

// observing is an observation without an engine, what a client of it sends
// with, and the log. No call leaves the test.
func observing(t *testing.T, transport http.RoundTripper) (*observation, *http.Client, *bytes.Buffer, func(string, ...any)) {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(server.Close)
	withProxyOptions(t, proxy.Options{
		Transport: transport,
		Dial: func(context.Context, string) (net.Conn, error) {
			return net.Dial("tcp", server.Listener.Addr().String())
		},
	})
	t.Setenv("AWS_CA_BUNDLE", "")
	log := &bytes.Buffer{}
	opt := PlanOptions{Dir: t.TempDir(), Log: log}
	o, err := opt.observe(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(o.proxy.Close)
	at, err := url.Parse(o.proxy.URL())
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(o.proxy.Certificate())
	roots.AddCert(server.Certificate())
	through := &http.Transport{Proxy: http.ProxyURL(at), TLSClientConfig: &tls.Config{RootCAs: roots}}
	t.Cleanup(through.CloseIdleConnections)
	return o, &http.Client{Transport: through}, log, opt.logf
}

type answering func(*http.Request) (*http.Response, error)

func (a answering) RoundTrip(r *http.Request) (*http.Response, error) { return a(r) }

var fine = answering(func(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
})

func get(t *testing.T, c *http.Client, address string) {
	t.Helper()
	answer, err := c.Get(address)
	if err != nil {
		t.Fatal(err)
	}
	answer.Body.Close()
}

func builtinPolicy(t *testing.T) *verify.Policy {
	t.Helper()
	policy, err := verify.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	return policy
}

// someClaim is the footprint of a change that writes one thing.
func someClaim() discover.Result {
	return discover.Result{Claims: []footprint.Claim{{Key: footprint.Addr("aws_iam_user.a"), Mode: footprint.Write}}}
}

// The log says how many calls could not be decoded and how many connections
// were passed on unread.
func TestObservationIsCounted(t *testing.T) {
	o, client, log, logf := observing(t, fine)
	// A call that names no object, and a host that is not decoded.
	get(t, client, "https://iam.amazonaws.com/?Action=ListRoles")
	get(t, client, "https://example.com/")
	found := discover.Result{}
	o.add(&found, discover.Input{}, builtinPolicy(t), logf)
	const want = "1 calls of the plan were seen, of which 1 could not be decoded, and 1 connections to other hosts were passed on unread"
	if !strings.Contains(log.String(), want) || len(found.Claims) != 0 {
		t.Errorf("%v\n%s", found.Claims, log.String())
	}
}

// More reads than are kept hold the whole state, and the report says why.
func TestTooManyReadsHoldTheWholeState(t *testing.T) {
	o, client, log, logf := observing(t, fine)
	for i := range 4 {
		form := url.Values{"Action": {"DescribeInstances"}}
		for j := range 1000 {
			form.Set("InstanceId."+strconv.Itoa(j+1), "i-"+strconv.Itoa(i*1000+j))
		}
		answer, err := client.PostForm("https://ec2.us-east-1.amazonaws.com/", form)
		if err != nil {
			t.Fatal(err)
		}
		answer.Body.Close()
	}
	found := someClaim()
	o.add(&found, discover.Input{}, builtinPolicy(t), logf)
	want := "read by the plan: more than " + strconv.Itoa(proxy.MaxReads) + " objects were read, of 4000 that its calls named, so the whole state is held"
	if len(found.Claims) != 2 || found.Claims[1].Key != footprint.All || found.Claims[1].Mode != footprint.Write || found.Claims[1].Reason != want {
		t.Errorf("%d claims, the last %+v", len(found.Claims), found.Claims[len(found.Claims)-1])
	}
	if !strings.Contains(log.String(), "so the whole state is held") {
		t.Error(log.String())
	}
}

// An object that is named by a value which is marked sensitive gets no key,
// and the whole state is held, as layer 1 does it.
func TestSensitiveReadHoldsTheWholeState(t *testing.T) {
	marked := func(attribute, value string) *tfjson.Plan {
		return &tfjson.Plan{PriorState: &tfjson.State{Values: &tfjson.StateValues{RootModule: &tfjson.StateModule{
			Resources: []*tfjson.StateResource{{
				AttributeValues: map[string]any{attribute: value, "region": "us-east-1"},
				SensitiveValues: json.RawMessage(`{"` + attribute + `": true}`),
			}},
		}}}}
	}
	for name, c := range map[string]struct {
		address string
		plan    *tfjson.Plan
		held    bool
	}{
		"a bucket":                {"https://Hidden-Bucket.s3.amazonaws.com/", marked("bucket", "hidden-bucket"), true},
		"an object key":           {"https://logs.s3.amazonaws.com/a/hidden.txt", marked("key", "a/hidden.txt"), true},
		"a part of an object key": {"https://logs.s3.amazonaws.com/a/hidden.txt", marked("key", "hidden.txt"), true},
		"a part of an ARN":        {"https://iam.amazonaws.com/?Action=GetPolicy&PolicyArn=arn:aws:iam::1:policy/hidden", marked("name", "hidden"), true},
		"a role":                  {"https://iam.amazonaws.com/?Action=GetRole&RoleName=hidden", marked("name", "hidden"), true},
		"a variable": {"https://iam.amazonaws.com/?Action=GetRole&RoleName=hidden", &tfjson.Plan{
			Variables: map[string]*tfjson.PlanVariable{"r": {Value: "hidden"}},
			Config:    &tfjson.Config{RootModule: &tfjson.ConfigModule{Variables: map[string]*tfjson.ConfigVariable{"r": {Sensitive: true}}}},
		}, true},
		"a part of a name alone": {"https://iam.amazonaws.com/?Action=GetRole&RoleName=hidden-role", marked("name", "hidden"), false},
		"another value":          {"https://iam.amazonaws.com/?Action=GetRole&RoleName=app", marked("name", "hidden"), false},
	} {
		o, client, log, logf := observing(t, fine)
		get(t, client, c.address)
		found := someClaim()
		o.add(&found, discover.Input{Final: c.plan}, builtinPolicy(t), logf)
		held := slices.ContainsFunc(found.Claims, func(c footprint.Claim) bool { return c.Key == footprint.All })
		if held != c.held {
			t.Errorf("%s: held %t: %+v", name, held, found.Claims)
		}
		if c.held && (len(found.Claims) != 2 || strings.Contains(strings.ToLower(log.String()+found.Claims[1].Reason), "hidden")) {
			t.Errorf("%s: the value is in a claim or in the log: %+v\n%s", name, found.Claims, log.String())
		}
	}
}

// A plan with resources of AWS of which no call came through is said.
func TestWarningOfAWSWithoutACall(t *testing.T) {
	plan := func(provider string) *tfjson.Plan {
		return &tfjson.Plan{PriorState: &tfjson.State{Values: &tfjson.StateValues{RootModule: &tfjson.StateModule{
			ChildModules: []*tfjson.StateModule{{Resources: []*tfjson.StateResource{{ProviderName: provider}}}},
		}}}}
	}
	for provider, warned := range map[string]bool{"registry.opentofu.org/hashicorp/aws": true, "terraform.io/builtin/terraform": false} {
		o, client, log, logf := observing(t, fine)
		get(t, client, "https://example.com/") // a tunnel is no call of AWS
		found := someClaim()
		o.add(&found, discover.Input{Final: plan(provider)}, builtinPolicy(t), logf)
		if got := strings.Contains(log.String(), "no call of it came through the proxy"); got != warned {
			t.Errorf("%s: warned %t\n%s", provider, got, log.String())
		}
	}
}

// A plan that failed where calls to AWS could not be sent on says so.
func TestPlanThatCouldNotReachAWS(t *testing.T) {
	o, client, log, logf := observing(t, answering(func(*http.Request) (*http.Response, error) {
		return nil, &net.OpError{Op: "dial", Err: errors.New("secret-host.example refused")}
	}))
	failed := errors.New("the engine failed")
	if err := o.reached(failed, logf); err != failed || log.Len() != 0 {
		t.Errorf("without a failure: %v %s", err, log.String())
	}
	get(t, client, "https://iam.amazonaws.com/secret-path")
	err := o.reached(failed, logf)
	if !errors.Is(err, failed) || !strings.Contains(err.Error(), "the proxy could not reach AWS (1 calls did not connect") {
		t.Errorf("%v", err)
	}
	if got := log.String() + err.Error(); strings.Count(log.String(), "\n") != 1 || strings.Contains(got, "secret") || strings.Contains(got, "amazonaws") {
		t.Errorf("the log: %s", got)
	}
	if err := o.reached(nil, logf); err != nil {
		t.Errorf("a plan that ended well: %v", err)
	}
}
