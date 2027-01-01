package trace

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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
		{"OTLP in capitals", with("OTEL_TRACES_EXPORTER", "OTLP"), "http://c:4318/v1/traces", ""},
		{"JSON in capitals", with(protocol, "HTTP/JSON"), "http://c:4318/v1/traces", ""},
		{"GZIP in capitals", with("OTEL_EXPORTER_OTLP_COMPRESSION", "GZIP"), "http://c:4318/v1/traces", ""},
		{"another exporter", with("OTEL_TRACES_EXPORTER", "Zipkin,console"), "", ""},
		{"a word that is no exporter", with("OTEL_TRACES_EXPORTER", "otpl"), "", "does not know"},
		{"an unknown one beside otlp", with("OTEL_TRACES_EXPORTER", "otlp,otpl"), "http://c:4318/v1/traces", "does not know"},
		{"another compression", with("OTEL_EXPORTER_OTLP_COMPRESSION", "zstd"), "http://c:4318/v1/traces", "not compressed"},
		{"an escaped path", map[string]string{endpoint: "http://c/a%2Fb/"}, "http://c/a%2Fb/v1/traces", ""},
		{"an attribute that is none", with("OTEL_RESOURCE_ATTRIBUTES", "a=1,HIDDEN"), "http://c:4318/v1/traces", "no attribute"},
		{"headers that are tfbraid's", with("OTEL_EXPORTER_OTLP_HEADERS", "content-type=x,user-agent=y,host=z"), "http://c:4318/v1/traces", ""},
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

// A header that says how a request is sent is none for the environment to set.
func TestHeadersThatAreRefused(t *testing.T) {
	for _, name := range []string{"Connection", "Content-Encoding", "accept-encoding", "Expect", "Proxy-Authorization", "Proxy-Connection", "KEEP-ALIVE", "te", "Trailer", "Upgrade"} {
		env := map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://c", "OTEL_EXPORTER_OTLP_TRACES_HEADERS": "x=1," + name + "=HIDDEN"}
		var log lines
		if s := fromEnvironment(func(n string) string { return env[n] }, log.logf); s != nil || len(log.got) != 1 ||
			!strings.Contains(log.all(), "OTEL_EXPORTER_OTLP_TRACES_HEADERS") || strings.Contains(log.all(), "HIDDEN") {
			t.Errorf("%s: %q", name, log.got)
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
		"OTEL_RESOURCE_ATTRIBUTES":        "service.name=other,team=a%20b,odd=x%0ay",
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
	if want := map[string]string{"service.name": "named", "service.version": "v1", "team": "a b", "odd": `x\ny`}; fmt.Sprint(q.Resource) != fmt.Sprint(want) {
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

	// Of a list of attributes with an entry that cannot be read, none is sent.
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "team=a,broken")
	c3, url := collector.Start(t)
	finish(start(t, "land", url, &log), "01TX", "LANDED", "", 0)
	if got := c3.Requests()[0].Resource; got["team"] != "" {
		t.Errorf("%v", got)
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
	rs.Event("apply_start", "x.a", "create")
	rs.Event("apply_start", "x.b", "delete")
	rs.Event("apply_start", "x.c", "text of an engine")
	rs.Event("apply_complete", "x.a", "create")
	rs.Event("apply_errored", "x.b", "delete")
	rs.Event("apply_complete", "x.d", "update") // whose start was not seen
	rs.Event("apply_start", `module.m["alice@example.com"].aws_iam_user.u["bob.b[1]"]`, "create")
	rs.Event("apply_start", `aws_x.y[12]`, "create")
	rs.Event("apply_start", `aws_x.y["12"]`, "update")
	rs.Event("apply_start", `no address [`, "forget")
	rs.Event("apply_start", "x.e\u202e\n", "read")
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
		rs.Event("apply_start", address, "create")
		rs.Event("apply_complete", address, "create")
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

// A failure of tfbraid's own while it sends does not become one of the command.
func TestAPanicWhileSendingIsALine(t *testing.T) {
	clearEnvironment(t)
	var log lines
	r := start(t, "land", "http://127.0.0.1:1", &log)
	r.sending = func() { panic("PANIC-VALUE") }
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

// What a server sends never reaches the log of the process, which the packages
// of Go write to by themselves: not what it sends before it was asked, not
// what it sends after its answer on a connection that is kept, and with TLS as
// without.
func TestNothingOfTheEndpointIsLogged(t *testing.T) {
	clearEnvironment(t)
	var global lockedBuilder
	output, flags := log.Writer(), log.Flags()
	log.SetOutput(&global)
	defer func() { log.SetOutput(output); log.SetFlags(flags) }()

	pair, ca := certificateFor127(t)
	const early = "SERVER-TEXT-BEFORE-THE-REQUEST\r\n"
	const late = "SERVER-TEXT-AFTER-THE-ANSWER\r\n"
	for name, test := range map[string]struct {
		tls           bool
		first, second string
	}{
		"on accept":                {false, early, ""},
		"on accept, over TLS":      {true, early, ""},
		"after the answer":         {false, "", "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n{}" + late},
		"after the answer, by TLS": {true, "", "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n{}" + late},
	} {
		t.Run(name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			url := "http://" + listener.Addr().String()
			if test.tls {
				listener = tls.NewListener(listener, &tls.Config{Certificates: []tls.Certificate{pair}})
				url = "https://" + listener.Addr().String()
				t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", ca)
			}
			var served sync.WaitGroup
			defer served.Wait()
			defer listener.Close()
			served.Go(func() {
				for {
					conn, err := listener.Accept()
					if err != nil {
						return
					}
					served.Go(func() {
						defer conn.Close()
						conn.SetDeadline(time.Now().Add(10 * time.Second))
						io.WriteString(conn, test.first)
						buf := make([]byte, 64<<10)
						if _, err := conn.Read(buf); err == nil {
							io.WriteString(conn, test.second)
						}
						for {
							if _, err := conn.Read(buf); err != nil {
								return
							}
						}
					})
				}
			})
			global.Reset()
			var own lines
			for range 300 {
				r := start(t, "land", url, &own)
				finish(r, "01TX", "LANDED", "", 0)
			}
			if got := global.String(); got != "" {
				t.Errorf("the log of the process, %d bytes:\n%.600s", len(got), got)
			}
			if strings.Contains(own.all(), "SERVER-TEXT") {
				t.Errorf("%.600s", own.all())
			}
		})
	}
}

func (l *lockedBuilder) Reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.b.Reset()
}

type lockedBuilder struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuilder) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuilder) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// certificateFor127 makes a certificate of a server at 127.0.0.1, and a file
// with it as the CA.
func certificateFor127(t *testing.T) (tls.Certificate, string) {
	t.Helper()
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	return server.TLS.Certificates[0], pemFile(t, "CERTIFICATE", server.Certificate().Raw)
}

// The type of a resource is a plain word or withheld, and a key of an instance
// is in neither it nor the address, whatever the address looks like.
func TestAnAddressAndItsType(t *testing.T) {
	for address, want := range map[string][2]string{
		`aws_x.y`:                        {"aws_x.y", "aws_x"},
		`data.aws_x-2.y["SECRET"]`:       {"data.aws_x-2.y[D]", "aws_x-2"},
		`module.m["SECRET"].aws_x.y[0]`:  {"module.m[D].aws_x.y[0]", "aws_x"},
		`module.m["SECRET"].x`:           {"module.m[D].x", withheld},
		`module.m["SECRET"].x["SECRET"]`: {"module.m[D].x[D]", withheld},
		`module.m.a b.y`:                 {"module.m.a b.y", withheld},
		`x`:                              {"x", withheld},
		`["SECRET"]`:                     {withheld, withheld},
		`a.b["SECRET`:                    {withheld, withheld},
	} {
		got, typ := shown(address, func(string) string { return "D" })
		if got != want[0] || typ != want[1] {
			t.Errorf("%s: %q of type %q, want %q of type %q", address, got, typ, want[0], want[1])
		}
	}
}

// The IDs of the records are bounded and escaped like any other text, and the
// trace is still that of the transaction.
func TestAnIDFromARecordIsBounded(t *testing.T) {
	clearEnvironment(t)
	c, url := collector.Start(t)
	var log lines
	r := start(t, "rollback", url, &log)
	long := "01\n" + strings.Repeat("x", 4<<10)
	rep := report.New("rollback", time.Now())
	rep.Transaction = &report.Transaction{ID: long, Status: "COMMITTED"}
	rep.Rollback = &report.Rollback{Reverts: long}
	r.Report(rep)
	r.Finish(0)
	spans := c.Take()
	if len(spans) != 1 {
		t.Fatalf("%q", log.got)
	}
	for _, key := range []string{"tfbraid.transaction.id", "tfbraid.rollback.reverts"} {
		if got := spans[0].Attrs()[key]; len(got) != maxText || !strings.HasPrefix(got, `01\nxxx`) {
			t.Errorf("%s: %d bytes, %.20q", key, len(got), got)
		}
	}
	if spans[0].TraceID != TraceID(long) {
		t.Errorf("trace %s", spans[0].TraceID)
	}
}

// A file that is larger than a certificate can be is not read whole.
func TestAFileThatIsTooLarge(t *testing.T) {
	clearEnvironment(t)
	name := filepath.Join(t.TempDir(), "large.pem")
	f, err := os.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(f.Truncate(2<<30), f.Close()); err != nil {
		t.Skip("no sparse file here:", err)
	}
	t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", name)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	var log lines
	r := New("land", "v", log.logf)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	r.Load(context.Background(), t.TempDir())
	runtime.ReadMemStats(&after)
	if read := after.TotalAlloc - before.TotalAlloc; r.tls != nil || len(log.got) != 1 || !strings.Contains(log.all(), "larger than 1 MiB") || read > 64<<20 {
		t.Errorf("%d bytes allocated, %q", read, log.got)
	}
}

// A file in the workspace of a job is the job's checkout, also where no
// repository is there, and however the name leads to it.
func TestFilesInTheWorkspace(t *testing.T) {
	clearEnvironment(t)
	workspace, outside := t.TempDir(), t.TempDir()
	t.Setenv("GITHUB_WORKSPACE", workspace)
	data, err := os.ReadFile(pemFile(t, "X", []byte("x")))
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.Mkdir(filepath.Join(workspace, "sub"), 0o755), os.WriteFile(filepath.Join(workspace, "ca.pem"), data, 0o600),
		os.WriteFile(filepath.Join(outside, "ca.pem"), data, 0o600)); err != nil {
		t.Fatal(err)
	}
	separator := string(filepath.Separator)
	names := map[string]string{
		"in it":          filepath.Join(workspace, "ca.pem"),
		"through ..":     workspace + separator + "sub" + separator + ".." + separator + "ca.pem",
		"from elsewhere": outside + separator + ".." + separator + filepath.Base(workspace) + separator + "ca.pem",
	}
	if runtime.GOOS != "windows" {
		link, directory := filepath.Join(outside, "link.pem"), filepath.Join(outside, "directory")
		if err := errors.Join(os.Symlink(filepath.Join(workspace, "ca.pem"), link), os.Symlink(workspace, directory)); err != nil {
			t.Fatal(err)
		}
		names["a link into it"], names["a link of a directory"] = link, filepath.Join(directory, "ca.pem")
		out := filepath.Join(workspace, "out.pem")
		if err := os.Symlink(filepath.Join(outside, "ca.pem"), out); err != nil {
			t.Fatal(err)
		}
		names["a link out of it, which the checkout chose"] = out
	}
	for how, name := range names {
		var log lines
		s := &settings{ca: file{"THE_VARIABLE", name}}
		if _, problem := s.tlsConfig(context.Background(), t.TempDir()); !strings.Contains(problem, "in the checkout") {
			log.logf("%s", problem)
			t.Errorf("%s: %q", how, log.all())
		}
	}
	// Beside the workspace it is a file like any other.
	s := &settings{ca: file{"THE_VARIABLE", filepath.Join(outside, "ca.pem")}}
	if _, problem := s.tlsConfig(context.Background(), t.TempDir()); !strings.Contains(problem, "no certificate") {
		t.Errorf("outside: %q", problem)
	}
}

// served starts a server that counts its connections.
func served(t *testing.T, secure bool, handler http.Handler) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var connections atomic.Int32
	server := httptest.NewUnstartedServer(handler)
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	if secure {
		server.EnableHTTP2 = true
		server.StartTLS()
		t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", pemFile(t, "CERTIFICATE", server.Certificate().Raw))
	} else {
		t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", "")
		server.Start()
	}
	t.Cleanup(server.Close)
	return server, &connections
}

// manyBatches sends three requests' worth of spans and returns the log.
func manyBatches(t *testing.T, url string) string {
	t.Helper()
	var log lines
	r := start(t, "apply", url, &log)
	for range 2 * batch {
		Start(With(context.Background(), r), "plan").End()
	}
	finish(r, "01TX", "COMMITTED", "d", 0)
	return log.all()
}

// The batches go over one connection of HTTP/1.1, also to a server that
// offers HTTP/2, and over a new one where the server ends the connection.
func TestTheConnectionsOfAnExport(t *testing.T) {
	clearEnvironment(t)
	for _, secure := range []bool{false, true} {
		for _, closing := range []bool{false, true} {
			c := &collector.Collector{Answer: func(w http.ResponseWriter, _ int) {
				if closing {
					w.Header().Set("Connection", "close")
				}
				io.WriteString(w, "{}")
			}}
			server, connections := served(t, secure, c)
			said := manyBatches(t, server.URL)
			want := int32(1)
			if closing {
				want = 3
			}
			if got := c.Requests(); said != "" || len(got) != 3 || connections.Load() != want || got[0].Proto != "HTTP/1.1" {
				t.Errorf("TLS %t, closing %t: %d requests over %d connections %q", secure, closing, len(got), connections.Load(), said)
			}
		}
	}
}

// What a server answers is read to a bound, and answers of the 1xx kind do not
// end the wait for the real one.
func TestAnswersThatAreOdd(t *testing.T) {
	clearEnvironment(t)
	for name, test := range map[string]struct{ answer, says string }{
		"an early hint":      {"HTTP/1.1 103 Early Hints\r\n\r\nHTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n{}", ""},
		"endless headers":    {"HTTP/1.1 200 OK\r\n" + strings.Repeat("X: "+strings.Repeat("y", 1000)+"\r\n", 2000) + "Content-Length: 0\r\n\r\n", "no answer that can be read"},
		"no HTTP":            {"SERVER-TEXT\r\n\r\n", "no answer that can be read"},
		"a switch":           {"HTTP/1.1 101 Switching Protocols\r\n\r\n", "no answer that can be read"},
		"no end of the body": {"HTTP/1.1 500 X\r\n\r\n" + strings.Repeat("SERVER-TEXT", 10000), "HTTP 500"},
	} {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			request, err := http.ReadRequest(bufio.NewReader(conn))
			if err != nil {
				return
			}
			io.Copy(io.Discard, request.Body)
			io.WriteString(conn, test.answer)
		}()
		var log lines
		finish(start(t, "land", "http://"+listener.Addr().String(), &log), "01TX", "LANDED", "", 0)
		listener.Close()
		<-done
		if (test.says == "") != (len(log.got) == 0) || !strings.Contains(log.all(), test.says) || strings.Contains(log.all(), "SERVER-TEXT") {
			t.Errorf("%s: %q", name, log.got)
		}
	}
}

// An https endpoint behind a proxy is reached through a tunnel, and TLS is to
// the endpoint; an https proxy is spoken to with TLS. With a CA file, that
// file alone is trusted, for the proxy too.
func TestATunnelThroughAProxy(t *testing.T) {
	clearEnvironment(t)
	c := &collector.Collector{}
	endpoint, _ := served(t, true, c)
	ca := os.Getenv("OTEL_EXPORTER_OTLP_CERTIFICATE")
	for _, secure := range []bool{false, true} {
		var asked atomic.Value
		proxy, _ := served(t, secure, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			asked.Store(r.Method + " " + r.Host + " " + r.Header.Get("Proxy-Authorization") + " key=" + r.Header.Get("X-Key"))
			there, err := net.Dial("tcp", endpoint.Listener.Addr().String())
			if err != nil {
				w.WriteHeader(502)
				return
			}
			defer there.Close()
			here, buffered, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			defer here.Close()
			io.WriteString(here, "HTTP/1.1 200 Connection established\r\n\r\n")
			go io.Copy(there, buffered)
			io.Copy(here, there)
		}))
		url := strings.Replace(proxy.URL, "://", "://user:pass@", 1)
		// The certificate of a test server is for example.com too, which
		// nothing here resolves.
		out, err := helper("https://example.com:4318", "HTTPS_PROXY="+url, "OTEL_EXPORTER_OTLP_CERTIFICATE="+ca, "OTEL_EXPORTER_OTLP_HEADERS=x-key=1").CombinedOutput()
		if err != nil || strings.Contains(string(out), "LOG ") {
			t.Fatalf("%v\n%s", err, out)
		}
		if got := c.Take(); len(got) != 1 || asked.Load() != "CONNECT example.com:4318 Basic dXNlcjpwYXNz key=" {
			t.Errorf("TLS to the proxy %t: %d spans, the proxy was asked %v", secure, len(got), asked.Load())
		}
	}
}
