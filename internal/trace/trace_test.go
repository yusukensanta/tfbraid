package trace

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/trace/collector"
)

// clearEnvironment takes away what tracing and a proxy are read from, so that
// a test is the same on every machine and reaches nothing but loopback.
func clearEnvironment(t *testing.T) {
	t.Helper()
	for _, v := range os.Environ() {
		if name, _, _ := strings.Cut(v, "="); strings.HasPrefix(name, "OTEL_") {
			t.Setenv(name, "")
		}
	}
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy", "GITHUB_WORKSPACE"} {
		t.Setenv(name, "")
	}
}

type lines struct{ got []string }

func (l *lines) logf(format string, args ...any) { l.got = append(l.got, fmt.Sprintf(format, args...)) }

func (l *lines) all() string { return strings.Join(l.got, "\n") }

// start returns the recorder of a command that sends to url.
func start(t *testing.T, command, url string, log *lines) *Recorder {
	t.Helper()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", url)
	r := New(command, "v1", log.logf)
	if r == nil {
		t.Fatalf("tracing is off: %s", log.all())
	}
	r.Load(context.Background(), t.TempDir())
	return r
}

func finish(r *Recorder, transaction, status, digest string, code int) {
	rep := report.New(r.command, time.Now())
	if transaction != "" {
		rep.Transaction = &report.Transaction{ID: transaction, Status: status, PlanDigest: digest}
	}
	r.Report(rep)
	r.Finish(code)
}

func TestWhatSwitchesTracingOn(t *testing.T) {
	const endpoint, forTraces = "OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"
	const protocol, forProtocol = "OTEL_EXPORTER_OTLP_PROTOCOL", "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL"
	on := map[string]string{endpoint: "http://c:4318"}
	with := func(more ...string) map[string]string {
		m := map[string]string{endpoint: "http://c:4318"}
		for i := 0; i < len(more); i += 2 {
			m[more[i]] = more[i+1]
		}
		return m
	}
	for _, test := range []struct {
		name string
		env  map[string]string
		// url is where spans go, or empty where tracing is off; line is a word
		// of the one line that says why.
		url, line string
	}{
		{"nothing", nil, "", ""},
		{"headers alone", map[string]string{"OTEL_EXPORTER_OTLP_HEADERS": "a=b"}, "", ""},
		{"the endpoint", on, "http://c:4318/v1/traces", ""},
		{"an endpoint with a path", map[string]string{endpoint: "https://c/otlp/"}, "https://c/otlp/v1/traces", ""},
		{"the endpoint of traces, as it is", map[string]string{forTraces: "https://c/x"}, "https://c/x", ""},
		{"which goes over the other", with(forTraces, "http://d"), "http://d", ""},
		{"the SDK disabled", with("OTEL_SDK_DISABLED", "TRUE"), "", ""},
		{"no exporter", with("OTEL_TRACES_EXPORTER", "none"), "", ""},
		{"otlp among exporters", with("OTEL_TRACES_EXPORTER", "console, otlp"), "http://c:4318/v1/traces", ""},
		{"JSON asked for", with(protocol, "http/json"), "http://c:4318/v1/traces", ""},
		{"protobuf", with(protocol, "http/protobuf"), "", "as JSON over HTTP only"},
		{"gRPC", with(protocol, "grpc"), "", "as JSON over HTTP only"},
		{"the protocol of traces goes over", with(protocol, "grpc", forProtocol, "http/json"), "http://c:4318/v1/traces", ""},
		{"no scheme", map[string]string{endpoint: "c:4318"}, "", "no http or https URL"},
		{"another scheme", map[string]string{endpoint: "grpc://c:4317"}, "", "no http or https URL"},
		{"no URL", map[string]string{endpoint: "http://u:HIDDEN@[::1"}, "", "no http or https URL"},
		{"a password", map[string]string{endpoint: "http://u:HIDDEN@c"}, "", "a user or a password"},
		{"a user", map[string]string{forTraces: "http://HIDDEN@c"}, "", "a user or a password"},
		{"a header without a value", with("OTEL_EXPORTER_OTLP_HEADERS", "HIDDEN"), "", "no list of headers"},
		{"a header that cannot be decoded", with("OTEL_EXPORTER_OTLP_TRACES_HEADERS", "k=%zzHIDDEN"), "", "no list of headers"},
		{"a header that is two lines", with("OTEL_EXPORTER_OTLP_HEADERS", "k=HIDDEN%0d%0aother"), "", "no list of headers"},
		{"a header whose name is none", with("OTEL_EXPORTER_OTLP_HEADERS", "HIDDEN x=1"), "", "no list of headers"},
		{"a certificate without a key", with("OTEL_EXPORTER_OTLP_CLIENT_CERTIFICATE", "HIDDEN"), "", "together"},
	} {
		var log lines
		s := fromEnvironment(func(name string) string { return test.env[name] }, log.logf)
		url := ""
		if s != nil {
			url = s.endpoint.String()
		}
		if url != test.url || (test.line == "") != (len(log.got) == 0) || len(log.got) > 1 || !strings.Contains(log.all(), test.line) {
			t.Errorf("%s: %q, %q", test.name, url, log.got)
		}
		if strings.Contains(log.all(), "HIDDEN") {
			t.Errorf("%s: the log repeats a value: %q", test.name, log.got)
		}
	}
}

// What is sent is the JSON of OTLP, with the headers and the resource that the
// environment names, and compressed if it says so. No other variable of
// OpenTelemetry changes anything.
func TestWhatIsSent(t *testing.T) {
	clearEnvironment(t)
	for name, value := range map[string]string{
		"OTEL_EXPORTER_OTLP_HEADERS":      "x-general=1",
		"OTEL_EXPORTER_OTLP_COMPRESSION":  "gzip",
		"OTEL_SERVICE_NAME":               "named",
		"OTEL_RESOURCE_ATTRIBUTES":        "service.name=other,team=a%20b,broken",
		"OTEL_EXPORTER_OTLP_TIMEOUT":      "1",
		"OTEL_TRACES_SAMPLER":             "always_off",
		"OTEL_EXPORTER_OTLP_INSECURE":     "false",
		"OTEL_SPAN_ATTRIBUTE_COUNT_LIMIT": "0",
	} {
		t.Setenv(name, value)
	}
	c, url := collector.Start(t)
	var log lines
	r := start(t, "land", url, &log)
	finish(r, "01TX", "LANDED", "", 0)
	got := c.Requests()
	if len(got) != 1 || len(log.got) != 0 {
		t.Fatalf("%d requests, %q", len(got), log.got)
	}
	q := got[0]
	if q.Path != "/v1/traces" || q.Header.Get("Content-Type") != "application/json" || q.Header.Get("Content-Encoding") != "gzip" ||
		q.Header.Get("X-General") != "1" || q.Header.Get("User-Agent") != "tfbraid/v1" {
		t.Errorf("%s %v", q.Path, q.Header)
	}
	if want := map[string]string{"service.name": "named", "service.version": "v1", "team": "a b"}; fmt.Sprint(q.Resource) != fmt.Sprint(want) {
		t.Errorf("resource %v, want %v", q.Resource, want)
	}
	s := q.Spans[0]
	if len(q.Spans) != 1 || s.Name != "tfbraid land" || s.Kind != 1 || len(s.TraceID) != 32 || len(s.SpanID) != 16 || s.End < s.Start ||
		s.TraceID != TraceID("01TX") || s.Attrs()["tfbraid.transaction.id"] != "01TX" || s.Attrs()["tfbraid.exit_code"] != "0" {
		t.Errorf("%+v %v", s, s.Attrs())
	}

	// The headers of traces go in place of the others.
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS", "x-traces=2")
	c2, url := collector.Start(t)
	finish(start(t, "land", url, &log), "01TX", "LANDED", "", 0)
	if h := c2.Requests()[0].Header; h.Get("X-Traces") != "2" || h.Get("X-General") != "" {
		t.Errorf("%v", h)
	}
}

func TestWhatATraceIsOf(t *testing.T) {
	clearEnvironment(t)
	c, url := collector.Start(t)
	var log lines
	one := func(command, transaction, status, digest, approved string, reverts ...string) collector.Span {
		r := start(t, command, url, &log)
		r.Approved(approved)
		rep := report.New(command, time.Now())
		if transaction != "" {
			rep.Transaction = &report.Transaction{ID: transaction, Status: status, PlanDigest: digest}
		}
		for _, x := range reverts {
			rep.Rollback = &report.Rollback{Reverts: x}
		}
		r.Report(rep)
		r.Finish(0)
		spans := c.Take()
		if len(spans) != 1 {
			t.Fatalf("%d spans, %q", len(spans), log.got)
		}
		return spans[0]
	}
	applied := one("apply", "01TX", "COMMITTED", "d1", "d1")
	landed := one("land", "01TX", "LANDED", "d1", "")
	recovered := one("recover", "01TX", "COMMITTED", "d1", "")
	reconciled := one("reconcile", "01REPAIR", "COMMITTED", "d9", "")
	planned := one("plan", "01PLAN", "PLANNED", "d1", "")
	again := one("plan", "01AGAIN", "PLANNED", "d1", "")
	without := one("reconcile", "", "", "", "")
	rolledBack := one("rollback", "01BACK", "COMMITTED", "d2", "", "01TX")

	if landed.TraceID != applied.TraceID || recovered.TraceID != applied.TraceID || applied.TraceID != TraceID("01TX") ||
		reconciled.TraceID != TraceID("01REPAIR") || landed.ParentSpanID != applied.ParentSpanID || applied.ParentSpanID == "" {
		t.Errorf("transactions: %+v %+v %+v %+v", applied, landed, recovered, reconciled)
	}
	// A plan is never registered: its own ID is of no use to anybody.
	if planned.TraceID != again.TraceID || planned.TraceID == TraceID("01PLAN") || planned.TraceID == applied.TraceID {
		t.Errorf("plans: %s %s", planned.TraceID, again.TraceID)
	}
	if len(applied.Links) != 1 || applied.Links[0].TraceID != planned.TraceID || applied.Links[0].SpanID != planned.ParentSpanID || len(landed.Links) != 0 {
		t.Errorf("links: %v and %v", applied.Links, landed.Links)
	}
	if without.ParentSpanID != "" || len(without.TraceID) != 32 {
		t.Errorf("without a transaction: %+v", without)
	}
	if rolledBack.TraceID != TraceID("01BACK") || len(rolledBack.Links) != 1 || rolledBack.Links[0].TraceID != TraceID("01TX") ||
		rolledBack.Attrs()["tfbraid.rollback.reverts"] != "01TX" {
		t.Errorf("rollback: %+v", rolledBack)
	}
}

func TestSpansOfResources(t *testing.T) {
	clearEnvironment(t)
	c, url := collector.Start(t)
	var log lines
	r := start(t, "apply", url, &log)
	ctx := With(context.Background(), r)
	digest := func(key string) string { return fmt.Sprintf("D%d", len(key)) }
	rs := Start(ctx, "apply").Resources(digest)
	rs.Event("apply_start", "x.a", "x", "create")
	rs.Event("apply_start", "x.b", "x", "delete")
	rs.Event("apply_start", "x.c", "x", "text of an engine")
	rs.Event("apply_complete", "x.a", "x", "create")
	rs.Event("apply_errored", "x.b", "x", "delete")
	rs.Event("apply_complete", "x.d", "x", "update") // whose start was not seen
	rs.Event("apply_start", `module.m["alice@example.com"].aws_iam_user.u["bob.b[1]"]`, "aws_iam_user", "create")
	rs.Event("apply_start", `aws_x.y[12]`, "aws_x", "create")
	rs.Event("apply_start", `aws_x.y["12"]`, "aws_x", "update")
	rs.Event("apply_start", `no address [`, "x", "forget")
	rs.Event("apply_start", "x.e\u202e\n", "x", "read")
	rs.End() // what has no end has failed
	Start(ctx, "commit").End()
	finish(r, "01TX", "COMMITTED", "d", 0)
	got := map[string]string{}
	var order []string
	for _, s := range c.Take() {
		order = append(order, s.Name)
		if a := s.Attrs(); s.Name == "resource" {
			got[a["tfbraid.resource.address"]] = fmt.Sprint(a["tfbraid.resource.action"], " ", s.Status.Code == 2)
		}
	}
	want := map[string]string{
		"x.a": "create false", "x.b": "delete true", "x.c": "other true", "x.d": "update false",
		`module.m[D21].aws_iam_user.u[D12]`: "create true", "aws_x.y[12]": "create true", "aws_x.y[D6]": "update true",
		"(withheld)": "forget true", `x.e\u202e\n`: "read true",
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("%v\nwant %v", got, want)
	}
	// The command and its steps are sent before the resources.
	if !slices.Equal(order[:3], []string{"tfbraid apply", "apply", "commit"}) {
		t.Errorf("order %q", order)
	}
}

// However many resources an apply has and however long their addresses are,
// the trace stays within its bounds.
func TestBounds(t *testing.T) {
	clearEnvironment(t)
	c, url := collector.Start(t)
	var log lines
	r := start(t, "apply", url, &log)
	rs := Start(With(context.Background(), r), "apply").Resources(func(string) string { return "D" })
	long := "module." + strings.Repeat("é", 1<<19) + ".x.y"
	for i := range 50000 {
		address := fmt.Sprintf("x.a[%d]", i)
		switch i {
		case 0:
			address = `x.a["` + strings.Repeat("k", 1<<20) + `"]`
		case 1:
			address = long
		}
		rs.Event("apply_start", address, "x", "create")
		rs.Event("apply_complete", address, "x", "create")
	}
	rs.End()
	before := time.Now()
	finish(r, "01TX", "COMMITTED", "d", 0)
	if took := time.Since(before); took > Timeout+3*time.Second || len(log.got) != 0 {
		t.Errorf("%s, %q", took, log.got)
	}
	requests := c.Requests()
	spans := c.Take()
	resources := 0
	for _, s := range spans {
		if s.Name != "resource" {
			continue
		}
		resources++
		if a := s.Attrs()["tfbraid.resource.address"]; len(a) > maxText || !utf8.ValidString(a) || strings.Contains(a, "kkk") {
			t.Fatalf("an address of %d bytes", len(a))
		}
	}
	if resources != maxResources || spans[0].Attrs()["tfbraid.resources.omitted"] != "40000" || len(requests) != (maxResources+2+batch-1)/batch {
		t.Errorf("%d resources, %v omitted, %d requests", resources, spans[0].Attrs()["tfbraid.resources.omitted"], len(requests))
	}
}

// A failed export says how much of it arrived, and a rejection says how much
// was not kept. Nothing that the server said is repeated, and nothing is sent
// twice.
func TestAnExportThatFailsInPart(t *testing.T) {
	clearEnvironment(t)
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "x-key=HEADER-SECRET")
	for _, test := range []struct {
		name     string
		answer   func(w http.ResponseWriter, n int)
		requests int
		want     []string
	}{
		{"refused from the second", func(w http.ResponseWriter, n int) {
			if n > 1 {
				w.WriteHeader(503)
				io.WriteString(w, "ANSWER HEADER-SECRET")
			}
		}, 2, []string{"1 of 3 batches were sent within 5s", "HTTP 503"}},
		{"rejected", func(w http.ResponseWriter, n int) {
			switch n {
			case 1:
				io.WriteString(w, `{"partialSuccess":{"rejectedSpans":"3","errorMessage":"ANSWER HEADER-SECRET"}}`)
			case 2:
				io.WriteString(w, `{"partialSuccess":{"rejectedSpans":4}}`)
			default:
				io.WriteString(w, "ANSWER that is no JSON")
			}
		}, 3, []string{"rejected 7 spans"}},
		{"no answer", func(w http.ResponseWriter, n int) {
			if n > 2 {
				time.Sleep(Timeout + time.Second)
			}
		}, 3, []string{"2 of 3 batches were sent within 5s", "did not answer within 5s"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			c, url := collector.Start(t)
			c.Answer = test.answer
			var log lines
			r := start(t, "apply", url, &log)
			for range 2 * batch {
				Start(With(context.Background(), r), "plan").End()
			}
			before := time.Now()
			finish(r, "01TX", "COMMITTED", "d", 0)
			if took := time.Since(before); took > Timeout+3*time.Second {
				t.Errorf("took %s", took)
			}
			if n := len(c.Requests()); n != test.requests || len(log.got) != 1 {
				t.Errorf("%d requests, %q", n, log.got)
			}
			for _, want := range test.want {
				if !strings.Contains(log.all(), want) {
					t.Errorf("no %q in %q", want, log.got)
				}
			}
			if strings.Contains(log.all(), "ANSWER") || strings.Contains(log.all(), "SECRET") || strings.Contains(log.all(), "127.0.0.1") {
				t.Errorf("the log repeats: %q", log.got)
			}
		})
	}
}

// pemFile writes a block to a new file outside of any repository.
func pemFile(t *testing.T, kind string, der []byte) string {
	t.Helper()
	name := filepath.Join(t.TempDir(), "file.pem")
	if err := os.WriteFile(name, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return name
}

// A redirect is not followed, whatever its kind and wherever it leads: the
// spans and the headers stay with the endpoint that the job named.
func TestNoRedirectIsFollowed(t *testing.T) {
	clearEnvironment(t)
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "x-key=HEADER-SECRET")
	other, elsewhere := collector.Start(t)
	for _, status := range []int{301, 302, 307, 308} {
		for _, secure := range []bool{false, true} {
			first := &collector.Collector{Answer: func(w http.ResponseWriter, _ int) {
				w.Header().Set("Location", elsewhere+"/v1/traces")
				w.WriteHeader(status)
			}}
			server := httptest.NewUnstartedServer(first)
			if secure {
				server.StartTLS()
				t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", pemFile(t, "CERTIFICATE", server.Certificate().Raw))
			} else {
				server.Start()
				t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", "")
			}
			var log lines
			finish(start(t, "land", server.URL, &log), "01TX", "LANDED", "", 0)
			if len(first.Requests()) != 1 || len(other.Requests()) != 0 || len(log.got) != 1 || !strings.Contains(log.all(), fmt.Sprintf("HTTP %d", status)) {
				t.Errorf("%d, TLS %t: %d and %d requests, %q", status, secure, len(first.Requests()), len(other.Requests()), log.got)
			}
			server.Close()
		}
	}
}

// The files of TLS are those of the job. One that is of a repository, in a
// checkout, or cannot be read switches tracing off with one line that names
// the variable, and the roots of the system do not stand in for a CA.
func TestFilesOfTLS(t *testing.T) {
	clearEnvironment(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "job"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certificate, keyFile := pemFile(t, "CERTIFICATE", der), pemFile(t, "PRIVATE KEY", keyDER)
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	clients := x509.NewCertPool()
	clients.AddCert(leaf)
	c := &collector.Collector{}
	server := httptest.NewUnstartedServer(c)
	server.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: clients}
	server.StartTLS()
	defer server.Close()
	ca := pemFile(t, "CERTIFICATE", server.Certificate().Raw)

	// send sends one trace from a directory and returns the log.
	send := func(t *testing.T, dir string, env map[string]string) string {
		t.Helper()
		for name, value := range env {
			t.Setenv(name, value)
		}
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", server.URL)
		var log lines
		r := New("land", "v1", log.logf)
		r.Load(context.Background(), dir)
		finish(r, "01TX", "LANDED", "", 0)
		return log.all()
	}
	dir := t.TempDir()
	all := map[string]string{"OTEL_EXPORTER_OTLP_CERTIFICATE": ca, "OTEL_EXPORTER_OTLP_CLIENT_CERTIFICATE": certificate, "OTEL_EXPORTER_OTLP_CLIENT_KEY": keyFile}
	if log := send(t, dir, all); log != "" || len(c.Take()) != 1 {
		t.Errorf("with its files: %s", log)
	}
	if log := send(t, dir, map[string]string{"OTEL_EXPORTER_OTLP_CERTIFICATE": ""}); !strings.Contains(log, "not trusted") {
		t.Errorf("without the CA: %s", log)
	}

	repository := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repository}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	}
	git("init", "-q")
	data, err := os.ReadFile(ca)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"tracked.pem", "untracked.pem"} {
		if err := os.WriteFile(filepath.Join(repository, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git("add", "tracked.pem")
	linked := filepath.Join(t.TempDir(), "link.pem")
	if runtime.GOOS != "windows" {
		if err := os.Symlink(filepath.Join(repository, "untracked.pem"), linked); err != nil {
			t.Fatal(err)
		}
	}
	type bad struct{ dir, name, why string }
	cases := map[string]bad{
		"tracked, from elsewhere":   {dir, filepath.Join(repository, "tracked.pem"), "of a repository"},
		"untracked in the checkout": {repository, filepath.Join(repository, "untracked.pem"), "in the checkout"},
		"not there":                 {dir, filepath.Join(dir, "none.pem"), "cannot be read"},
		"a directory":               {dir, dir, "cannot be read"},
	}
	if runtime.GOOS != "windows" {
		cases["a link into the checkout"] = bad{repository, linked, "in the checkout"}
	}
	for _, variable := range []string{
		"OTEL_EXPORTER_OTLP_CERTIFICATE", "OTEL_EXPORTER_OTLP_CLIENT_CERTIFICATE", "OTEL_EXPORTER_OTLP_CLIENT_KEY",
		"OTEL_EXPORTER_OTLP_TRACES_CERTIFICATE", "OTEL_EXPORTER_OTLP_TRACES_CLIENT_CERTIFICATE", "OTEL_EXPORTER_OTLP_TRACES_CLIENT_KEY",
	} {
		for name, test := range cases {
			t.Run(variable+" "+name, func(t *testing.T) {
				env := map[string]string{variable: test.name}
				for k, v := range all {
					env[k] = v
				}
				env[variable] = test.name
				log := send(t, test.dir, env)
				if !strings.Contains(log, variable) || !strings.Contains(log, test.why) || strings.Contains(log, "\n") ||
					strings.Contains(log, ".pem") || len(c.Take()) != 0 {
					t.Errorf("%q", log)
				}
			})
		}
	}
	// A CA that is none.
	if log := send(t, dir, map[string]string{"OTEL_EXPORTER_OTLP_CERTIFICATE": keyFile}); !strings.Contains(log, "no certificate") || len(c.Take()) != 0 {
		t.Errorf("%s", log)
	}
}

type panics struct{}

func (panics) RoundTrip(*http.Request) (*http.Response, error) { panic("PANIC-VALUE") }

// A failure of tfbraid's own while it sends does not become one of the command.
func TestAPanicWhileSendingIsALine(t *testing.T) {
	clearEnvironment(t)
	var log lines
	r := start(t, "land", "http://127.0.0.1:1", &log)
	r.transport = panics{}
	finish(r, "01TX", "LANDED", "", 0)
	if len(log.got) != 1 || !strings.Contains(log.all(), "the trace was not sent") || strings.Contains(log.all(), "PANIC") {
		t.Errorf("%q", log.got)
	}
}

// TestHelperSends is not a test: it is the process of the tests that need one
// of their own, for its environment, its signals, and all that it prints.
func TestHelperSends(t *testing.T) {
	url := os.Getenv("TRACE_TEST_HELPER")
	if url == "" {
		t.Skip("only for the tests that start it")
	}
	os.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", url)
	r := New("apply", "v1", func(format string, args ...any) { fmt.Printf("LOG "+format+"\n", args...) })
	r.Load(context.Background(), os.TempDir())
	r.Report(report.New("apply", time.Now()))
	r.Finish(0)
	fmt.Println("ENDED")
}

// helper is a command that sends to url, with env on top of an environment
// without any proxy.
func helper(url string, env ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperSends$")
	cmd.Env = append(os.Environ(), append([]string{"TRACE_TEST_HELPER=" + url}, env...)...)
	return cmd
}

// The proxy of the environment is the one that Go knows, and the spans and
// headers go through it. The proxy here is on loopback, and the endpoint is a
// name that nobody resolves.
func TestTheProxyOfTheEnvironment(t *testing.T) {
	clearEnvironment(t)
	proxy, url := collector.Start(t)
	out, err := helper("http://collector.invalid:4318", "HTTP_PROXY="+url, "OTEL_EXPORTER_OTLP_HEADERS=x-key=1").CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := proxy.Requests(); len(got) != 1 || got[0].Header.Get("X-Key") != "1" {
		t.Errorf("%d requests\n%s", len(got), out)
	}
}

// An interrupt or a signal to terminate ends the export at once.
func TestASignalEndsTheExport(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no signals to another process")
	}
	clearEnvironment(t)
	for name, signal := range map[string]os.Signal{"interrupt": os.Interrupt, "terminate": syscall.SIGTERM} {
		t.Run(name, func(t *testing.T) {
			arrived, release := make(chan struct{}, 1), make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				arrived <- struct{}{}
				<-release
			}))
			defer server.Close()
			defer close(release)
			cmd := helper(server.URL)
			var out strings.Builder
			cmd.Stdout, cmd.Stderr = &out, &out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			select {
			case <-arrived:
			case <-time.After(time.Minute):
				cmd.Process.Kill()
				t.Fatalf("nothing arrived:\n%s", out.String())
			}
			before := time.Now()
			if err := cmd.Process.Signal(signal); err != nil {
				t.Fatal(err)
			}
			err := cmd.Wait()
			if took := time.Since(before); err != nil || took > 3*time.Second || !strings.Contains(out.String(), "it was interrupted") || !strings.Contains(out.String(), "ENDED") {
				t.Errorf("%v after %s:\n%s", err, took, out.String())
			}
		})
	}
}
