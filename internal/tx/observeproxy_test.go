package tx

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/proxy"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

func withProxyOptions(t *testing.T, options proxy.Options) {
	t.Helper()
	old := proxyOptions
	t.Cleanup(func() { proxyOptions = old })
	proxyOptions = func() proxy.Options { return options }
}

type deadListener struct{ net.Listener }

// Accept closes the listener, so that whatever connects is refused and does not
// wait on one that nobody accepts from.
func (d deadListener) Accept() (net.Conn, error) {
	d.Close()
	return nil, errors.New("the listener broke")
}

// A proxy that cannot start, or that stops while the plan is made, refuses the
// plan: it is not made without observation.
func TestPlanWithAProxyThatFails(t *testing.T) {
	ctx := boundedTest(t)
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

// The engine of the observed plan has the environment of the job, with the
// proxy for HTTPS and its bundle and nothing else changed: what the job reaches
// directly, such as where its credentials come from, it still does.
func TestEngineKeepsTheEnvironmentOfTheJob(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the engine is wrapped in a shell script")
	}
	ctx := boundedTest(t)
	f := newFixture(t, ".", "", data("a", `input = "1"`))
	f.branch("change", data("a", `input = "2"`))
	dir := t.TempDir()
	wrapper := filepath.Join(dir, "engine")
	script := `#!/bin/sh
case "$*" in
"plan "*-refresh=true*) env > '` + dir + `/observed' ;;
"plan "*) env > '` + dir + `/other' ;;
esac
exec '` + f.bin + `' "$@"
`
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	const exempt = "169.254.169.254,169.254.170.2,vault.internal"
	for name, value := range map[string]string{
		"HTTP_PROXY": "http://127.0.0.1:1", "http_proxy": "", "ALL_PROXY": "http://127.0.0.1:2", "NO_PROXY": exempt, "no_proxy": "",
		"HTTPS_PROXY": "http://127.0.0.1:3", "AWS_CA_BUNDLE": "",
	} {
		t.Setenv(name, value)
	}
	var log bytes.Buffer
	rep, err := Plan(ctx, PlanOptions{Dir: f.root, Base: "main", Head: "change", Engine: wrapper, Observe: true, Log: &log})
	if err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	if slices.ContainsFunc(rep.Footprint, func(k report.Key) bool { return k.Key == "*" }) {
		t.Errorf("addresses in NO_PROXY hold the whole state: %+v", rep.Footprint)
	}
	environment := func(file string) map[string]string {
		raw, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for line := range strings.Lines(string(raw)) {
			name, value, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "=")
			switch name {
			case "HTTPS_PROXY", "https_proxy", "AWS_CA_BUNDLE", "PWD", "OLDPWD", "SHLVL", "_":
			default:
				out[name] = value
			}
		}
		return out
	}
	observed, other := environment("observed"), environment("other")
	if !maps.Equal(observed, other) || observed["NO_PROXY"] != exempt || observed["HTTP_PROXY"] != "http://127.0.0.1:1" {
		for name := range observed {
			if observed[name] != other[name] {
				t.Errorf("%s differs", name)
			}
		}
		t.Errorf("NO_PROXY=%q HTTP_PROXY=%q", observed["NO_PROXY"], observed["HTTP_PROXY"])
	}
	// What the engine, a program of Go, makes of it for the places where a job
	// gets its credentials: none of them goes through a proxy. Asked in a
	// process of its own, which reads the environment anew.
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestDirectPlaces$", "-test.timeout=1m")
	child.Env = append(os.Environ(), "TFBRAID_TEST_DIRECT=1")
	for name, value := range observed {
		child.Env = append(child.Env, name+"="+value)
	}
	if out, err := child.CombinedOutput(); err != nil {
		t.Errorf("%v\n%s", err, out)
	}
}

func TestDirectPlaces(t *testing.T) {
	if os.Getenv("TFBRAID_TEST_DIRECT") == "" {
		t.Skip("run by TestEngineKeepsTheEnvironmentOfTheJob")
	}
	for _, address := range []string{"http://169.254.169.254/latest/api/token", "http://169.254.170.2/v2/credentials", "http://vault.internal/v1/secret"} {
		r, err := http.NewRequest("GET", address, nil)
		if err != nil {
			t.Fatal(err)
		}
		if via, err := http.ProxyFromEnvironment(r); err != nil || via != nil {
			t.Errorf("%s goes through %v, %v", address, via, err)
		}
	}
}

func TestNoProxyThatHides(t *testing.T) {
	for value, hides := range map[string]bool{
		"": false, "169.254.169.254,.corp.internal": false, "localhost,127.0.0.1,::1,169.254.0.0/16": false,
		"example.com": false, "compute.amazonaws.com,.elb.amazonaws.com": false, "notamazonaws.com": false, "amazonaws.com:80": false,
		"*": true, "corp, *": true, ".amazonaws.com": true, "amazonaws.com": true, "*.amazonaws.com": true, ".AmazonAWS.com ": true,
		"s3.us-east-1.amazonaws.com": true, "us-east-1.amazonaws.com": true, "logs.s3.amazonaws.com": true, "iam.amazonaws.com:443": true,
		".amazonaws.com.cn": true, "ec2.cn-north-1.amazonaws.com.cn": true, ".api.aws": true, "com": true,
	} {
		if got := noProxyHides(value, proxy.Decoded); got != hides {
			t.Errorf("%q: %t", value, got)
		}
	}
}

// Where NO_PROXY keeps calls to AWS from the proxy, what is read is not known.
func TestNoProxyHoldsTheWholeState(t *testing.T) {
	for _, c := range []struct {
		upper, lower string
		held         bool
	}{
		{".amazonaws.com", "", true}, {"amazonaws.com", "", true}, {"*", "", true}, {"s3.us-east-1.amazonaws.com", "", true},
		{"", "amazonaws.com", true}, {"169.254.169.254,.corp.internal", "", false}, {".corp.internal", "*", false},
	} {
		o, _, _, logf := observing(t, fine)
		t.Setenv("NO_PROXY", c.upper)
		t.Setenv("no_proxy", c.lower)
		again, err := (PlanOptions{Dir: t.TempDir()}).observe(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		again.proxy.Close()
		o.hidden = again.hidden
		found := someClaim()
		o.add(&found, discover.Input{}, builtinPolicy(t), logf)
		at := slices.IndexFunc(found.Claims, func(c footprint.Claim) bool { return c.Key == footprint.All })
		if (at >= 0) != c.held {
			t.Errorf("NO_PROXY=%q no_proxy=%q: %+v", c.upper, c.lower, found.Claims)
		}
		if at >= 0 && (!strings.Contains(found.Claims[at].Reason, "NO_PROXY") || strings.Contains(found.Claims[at].Reason, "amazonaws")) {
			t.Errorf("the reason: %s", found.Claims[at].Reason)
		}
	}
}

// The password of the proxy is given to the engine of the plan with refresh and
// to no other command, and neither it nor a key is written anywhere.
func TestProxyPasswordStaysWithItsPlan(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the engine is wrapped in a shell script")
	}
	ctx := boundedTest(t)
	f := newFixture(t, ".", "", data("a", `input = "1"`))
	f.branch("change", data("a", `input = "2"`))
	record := filepath.Join(t.TempDir(), "record")
	wrapper := filepath.Join(t.TempDir(), "engine")
	// After the observed plan, the files of the private workspaces are
	// searched, but for what init fetched.
	script := `#!/bin/sh
echo "$* | HTTPS_PROXY=$HTTPS_PROXY https_proxy=$https_proxy" >> '` + record + `'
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
	noDNS(t)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	withProxyOptions(t, proxy.Options{
		Transport: transport, Resolve: outside,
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
	boundedTest(t)
	through := &http.Transport{Proxy: http.ProxyURL(at), TLSClientConfig: &tls.Config{RootCAs: roots}}
	t.Cleanup(through.CloseIdleConnections)
	return o, &http.Client{Transport: through, Timeout: time.Minute}, log, opt.logf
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
// and the whole state is held, as layer 1 does it. The reason says where the
// value is marked, and not what it is.
func TestSensitiveReadHoldsTheWholeState(t *testing.T) {
	marked := func(attribute, value string) *tfjson.Plan {
		return &tfjson.Plan{PriorState: &tfjson.State{Values: &tfjson.StateValues{RootModule: &tfjson.StateModule{
			Resources: []*tfjson.StateResource{{
				Address: "aws_x.y", AttributeValues: map[string]any{attribute: value, "region": "us-east-1"},
				SensitiveValues: json.RawMessage(`{"` + attribute + `": true}`),
			}},
		}}}}
	}
	const role = "https://iam.amazonaws.com/?Action=GetRole&RoleName="
	const policy = "https://iam.amazonaws.com/?Action=GetPolicy&PolicyArn="
	for name, c := range map[string]struct {
		address string
		plan    *tfjson.Plan
		held    bool
	}{
		"a bucket":                       {"https://Hidden-Bucket.s3.amazonaws.com/", marked("bucket", "hidden-bucket"), true},
		"a short name, as a whole":       {role + "prod", marked("name", "prod"), true},
		"an ID that is in other letters": {role + "HiddenRole", marked("name", "hiddenrole"), true},
		"an object key":                  {"https://logs.s3.amazonaws.com/a/hidden.txt", marked("key", "a/hidden.txt"), true},
		"a part of an object key":        {"https://logs.s3.amazonaws.com/a/hidden.txt", marked("key", "hidden.txt"), true},
		"a part of an ARN":               {policy + "arn:aws:iam::123456789012:policy/hidden-policy", marked("name", "hidden-policy"), true},
		"the last part of a marked ARN":  {role + "hidden-role", marked("arn", "arn:aws:iam::123456789012:role/hidden-role"), true},
		"the last part of a marked path": {role + "hidden-role", marked("name", "x/hidden-role"), true},
		"a variable": {role + "hidden", &tfjson.Plan{
			Variables: map[string]*tfjson.PlanVariable{"r": {Value: "hidden"}},
			Config:    &tfjson.Config{RootModule: &tfjson.ConfigModule{Variables: map[string]*tfjson.ConfigVariable{"r": {Sensitive: true}}}},
		}, true},
		"a short part":                   {policy + "arn:aws:iam::123456789012:policy/prod", marked("name", "prod"), false},
		"a short end of a marked ARN":    {role + "prod", marked("arn", "arn:aws:iam::123456789012:role/prod"), false},
		"the account of an ARN":          {policy + "arn:aws:iam::123456789012:policy/app", marked("owner", "123456789012"), false},
		"the type of resource of an ARN": {policy + "arn:aws:iam::123456789012:oidc-provider/app", marked("kind", "oidc-provider"), false},
		"a part of a name alone":         {role + "hidden-role", marked("name", "hidden"), false},
		"another value":                  {role + "app", marked("name", "hidden-role"), false},
	} {
		o, client, log, logf := observing(t, fine)
		get(t, client, c.address)
		found := someClaim()
		o.add(&found, discover.Input{Final: c.plan}, builtinPolicy(t), logf)
		at := slices.IndexFunc(found.Claims, func(c footprint.Claim) bool { return c.Key == footprint.All })
		if (at >= 0) != c.held {
			t.Errorf("%s: %+v", name, found.Claims)
		}
		if at < 0 {
			continue
		}
		reason := found.Claims[at].Reason
		where := "sensitive in aws_x.y at "
		if c.plan.Variables != nil {
			where = "sensitive in var.r,"
		}
		if !strings.Contains(reason, where) || len(found.Claims) != 2 {
			t.Errorf("%s: %s", name, reason)
		}
		if strings.Contains(strings.ToLower(log.String()+reason), "hidden") {
			t.Errorf("%s: the value is in the reason or in the log: %s\n%s", name, reason, log.String())
		}
	}
}

// A key of a map that cannot be the name of an attribute is not written out.
func TestPathOfAMarkedValue(t *testing.T) {
	s := sensitiveIn(&tfjson.Plan{ResourceChanges: []*tfjson.ResourceChange{{Address: "a.b", Change: &tfjson.Change{
		After:          map[string]any{"env": []any{map[string]any{"a key: with a value": "the-value"}}},
		AfterSensitive: map[string]any{"env": []any{map[string]any{"a key: with a value": true}}},
	}}}})
	if where, ok := s.names("the-value"); !ok || where != "a.b at env.0.*" {
		t.Errorf("%q %t", where, ok)
	}
}

// A plan with resources of a service of which no call to it came through is
// said, service by service.
func TestWarningOfAWSWithoutACall(t *testing.T) {
	resource := func(provider, typ string) *tfjson.StateResource {
		return &tfjson.StateResource{ProviderName: provider, Type: typ}
	}
	const aws = "registry.opentofu.org/hashicorp/aws"
	plan := &tfjson.Plan{PriorState: &tfjson.State{Values: &tfjson.StateValues{RootModule: &tfjson.StateModule{
		ChildModules: []*tfjson.StateModule{{Resources: []*tfjson.StateResource{
			resource(aws, "aws_s3_object"), resource(aws, "aws_iam_role"), resource(aws, "aws_iam_policy_document"),
			resource("terraform.io/builtin/terraform", "terraform_data"),
		}}},
	}}}, ResourceChanges: []*tfjson.ResourceChange{{ProviderName: aws, Type: "aws_route"}, {ProviderName: aws, Type: "aws_route53_zone"}}}
	if got := servicesOf(plan); !slices.Equal(got, []string{"EC2", "IAM", "S3"}) {
		t.Errorf("services %v", got)
	}
	o, client, log, logf := observing(t, fine)
	get(t, client, "https://iam.amazonaws.com/?Action=GetRole&RoleName=app")
	found := someClaim()
	o.add(&found, discover.Input{Final: plan}, builtinPolicy(t), logf)
	for service, warned := range map[string]bool{"EC2": true, "S3": true, "IAM": false} {
		if got := strings.Contains(log.String(), "no call to "+service+" came through the proxy"); got != warned {
			t.Errorf("%s: warned %t\n%s", service, got, log.String())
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
