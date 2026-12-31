package trace

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/yusukensanta/tfbraid/internal/report"
)

// clear takes the variables of OpenTelemetry out of the environment, so that
// a test is the same on every machine.
func clear(t *testing.T) {
	t.Helper()
	for _, v := range os.Environ() {
		if name, _, _ := strings.Cut(v, "="); strings.HasPrefix(name, "OTEL_") {
			t.Setenv(name, "")
		}
	}
}

type lines struct{ got []string }

func (l *lines) logf(format string, args ...any) { l.got = append(l.got, fmt.Sprintf(format, args...)) }

func TestWhatSwitchesTracingOn(t *testing.T) {
	const endpoint, traces = "OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"
	for _, test := range []struct {
		name     string
		env      map[string]string
		on, told bool
	}{
		{"nothing", nil, false, false},
		{"headers alone", map[string]string{"OTEL_EXPORTER_OTLP_HEADERS": "a=b"}, false, false},
		{"service name alone", map[string]string{"OTEL_SERVICE_NAME": "x"}, false, false},
		{"the endpoint", map[string]string{endpoint: "http://c:4318"}, true, false},
		{"the endpoint of traces", map[string]string{traces: "https://c/v1/traces"}, true, false},
		{"the SDK disabled", map[string]string{endpoint: "http://c:4318", "OTEL_SDK_DISABLED": "TRUE"}, false, false},
		{"no exporter", map[string]string{endpoint: "http://c:4318", "OTEL_TRACES_EXPORTER": "none"}, false, false},
		{"otlp among exporters", map[string]string{endpoint: "http://c:4318", "OTEL_TRACES_EXPORTER": "console, otlp"}, true, false},
		{"gRPC", map[string]string{endpoint: "http://c:4317", "OTEL_EXPORTER_OTLP_PROTOCOL": "grpc"}, false, true},
		{"the protocol of traces goes over", map[string]string{endpoint: "http://c:4318", "OTEL_EXPORTER_OTLP_PROTOCOL": "grpc", "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL": "http/protobuf"}, true, false},
		{"no scheme", map[string]string{endpoint: "c:4318"}, false, true},
		{"a password in what is no URL", map[string]string{endpoint: "http://u:HIDDEN@[::1"}, false, true},
		{"the endpoint of traces is no URL", map[string]string{endpoint: "http://c:4318", traces: "HIDDEN"}, false, true},
	} {
		var log lines
		if on := enabled(func(name string) string { return test.env[name] }, log.logf); on != test.on || (len(log.got) == 1) != test.told || len(log.got) > 1 {
			t.Errorf("%s: %t, %q", test.name, on, log.got)
		}
		if strings.Contains(strings.Join(log.got, " "), "HIDDEN") {
			t.Errorf("%s: the log repeats the value: %q", test.name, log.got)
		}
	}
}

func TestNilRecordsNothing(t *testing.T) {
	clear(t)
	r := New(context.Background(), "apply", "v", t.Logf)
	if r != nil {
		t.Fatal("a recorder without an endpoint")
	}
	ctx := With(context.Background(), r)
	rs := Start(ctx, "apply").Resources()
	rs.Event("apply_start", "a.b", "a", "create")
	rs.Fail()
	rs.End()
	Start(ctx, "plan").End()
	r.Approved("x")
	r.Report(report.Report{})
	r.Finish(0)
}

// run records one command and returns what was exported.
func run(t *testing.T, command, transaction, status, digest, approved string, record func(context.Context)) tracetest.SpanStubs {
	t.Helper()
	clear(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	spans := tracetest.NewInMemoryExporter()
	r := New(WithExporter(context.Background(), spans), command, "v1", t.Logf)
	if record != nil {
		record(With(context.Background(), r))
	}
	r.Approved(approved)
	rep := report.New(command, time.Now())
	if transaction != "" {
		rep.Transaction = &report.Transaction{ID: transaction, Status: status, PlanDigest: digest}
	}
	r.Report(rep)
	r.Finish(0)
	return spans.GetSpans()
}

func TestWhatATraceIsOf(t *testing.T) {
	one := func(spans tracetest.SpanStubs) tracetest.SpanStub {
		if len(spans) != 1 {
			t.Fatalf("%d spans", len(spans))
		}
		return spans[0]
	}
	applied := one(run(t, "apply", "01TX", "COMMITTED", "d1", "d1", nil))
	landed := one(run(t, "land", "01TX", "LANDED", "d1", "", nil))
	other := one(run(t, "apply", "01OTHER", "COMMITTED", "d1", "", nil))
	planned := one(run(t, "plan", "01PLAN", "PLANNED", "d1", "", nil))
	again := one(run(t, "plan", "01AGAIN", "PLANNED", "d1", "", nil))
	without := one(run(t, "status", "", "", "", "", nil))

	id := func(s tracetest.SpanStub) string { return s.SpanContext.TraceID().String() }
	if id(applied) != id(landed) || id(applied) != TraceID("01TX") || id(applied) == id(other) {
		t.Errorf("transactions: %s %s %s", id(applied), id(landed), id(other))
	}
	// A plan is never registered: its own ID is of no use to anybody.
	if id(planned) != id(again) || id(planned) == TraceID("01PLAN") || id(planned) == id(applied) {
		t.Errorf("plans: %s %s", id(planned), id(again))
	}
	if len(applied.Links) != 1 || applied.Links[0].SpanContext.TraceID() != planned.SpanContext.TraceID() || len(landed.Links) != 0 {
		t.Errorf("links: %v and %v", applied.Links, landed.Links)
	}
	if without.Parent.IsValid() {
		t.Errorf("a parent without a transaction: %v", without.Parent)
	}
}

func TestSpansOfResources(t *testing.T) {
	spans := run(t, "apply", "01TX", "COMMITTED", "d", "", func(ctx context.Context) {
		rs := Start(ctx, "apply").Resources()
		rs.Event("apply_start", "x.a", "x", "create")
		rs.Event("apply_start", "x.b", "x", "delete")
		rs.Event("apply_start", "x.c", "x", "text of an engine")
		rs.Event("apply_complete", "x.a", "x", "create")
		rs.Event("apply_errored", "x.b", "x", "delete")
		rs.Event("apply_complete", "x.d", "x", "update") // whose start was not seen
		rs.End()                                         // x.c never ended
	})
	got := map[string]string{}
	for _, s := range spans {
		if s.Name != "resource" {
			continue
		}
		var address, action string
		for _, a := range s.Attributes {
			switch a.Key {
			case "tfbraid.resource.address":
				address = a.Value.AsString()
			case "tfbraid.resource.action":
				action = a.Value.AsString()
			}
		}
		got[address] = fmt.Sprint(action, " ", s.Status.Code == codes.Error)
	}
	want := map[string]string{"x.a": "create false", "x.b": "delete true", "x.c": "other true", "x.d": "update false"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("%v, want %v", got, want)
	}
}

// collector is an OTLP endpoint that records what it is sent.
type collector struct {
	mu      sync.Mutex
	paths   []string
	headers []string
	bytes   int
}

func (c *collector) server(status int, answer string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		defer c.mu.Unlock()
		c.paths, c.headers, c.bytes = append(c.paths, r.URL.Path), append(c.headers, r.Header.Get("X-Key")), c.bytes+len(body)
		w.WriteHeader(status)
		io.WriteString(w, answer)
	}))
}

// TestHelperSends is not a test: it is the process of TestExport, so that
// all that reaches standard error and standard output is seen, what the SDK
// writes by itself included.
func TestHelperSends(t *testing.T) {
	if os.Getenv("TRACE_TEST_HELPER") == "" {
		t.Skip("only for TestExport")
	}
	r := New(context.Background(), "apply", "v1", func(format string, args ...any) { fmt.Printf("LOG "+format+"\n", args...) })
	ctx := With(context.Background(), r)
	for range batch {
		Start(ctx, "plan").End()
	}
	r.Report(report.New("apply", time.Now()))
	r.Finish(0)
}

// What the endpoint gets has the headers of the environment, in more than one
// request where there are many spans, and each request is made once. Neither
// a header, nor a password of the address, nor what the server answered gets
// into the output, whatever goes wrong: not from tfbraid and not from the SDK.
func TestExport(t *testing.T) {
	const header, password, answered = "HEADER-SECRET", "PASSWORD-SECRET", "ANSWER-OF-THE-SERVER"
	for _, test := range []struct {
		name     string
		status   int
		env      []string
		requests int
		warning  bool
	}{
		{"taken", 200, nil, 2, false},
		{"refused", 401, nil, 1, true},
		{"would be retried", 503, nil, 1, true},
		{"a header that cannot be read", 200, []string{"OTEL_EXPORTER_OTLP_TRACES_HEADERS=X-Key=" + header + ",Y=%zz" + header + ",no equals " + header}, 2, false},
		{"a certificate that is not there", 200, []string{"OTEL_EXPORTER_OTLP_CERTIFICATE=/nowhere/" + password}, 2, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			clear(t)
			var c collector
			server := c.server(test.status, answered+" "+header)
			defer server.Close()
			address := strings.Replace(server.URL, "http://", "http://user:"+password+"@", 1)
			cmd := exec.Command(os.Args[0], "-test.run=^TestHelperSends$")
			cmd.Env = append(os.Environ(), "TRACE_TEST_HELPER=1", "OTEL_EXPORTER_OTLP_ENDPOINT="+address, "OTEL_EXPORTER_OTLP_HEADERS=X-Key="+header)
			cmd.Env = append(cmd.Env, test.env...)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			for _, secret := range []string{header, password, answered} {
				if strings.Contains(string(out), secret) {
					t.Errorf("the output has %s:\n%s", secret, out)
				}
			}
			if n := strings.Count(string(out), "LOG warning: the trace was not sent"); (n == 1) != test.warning || n > 1 {
				t.Errorf("%d warnings:\n%s", n, out)
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			if len(c.paths) != test.requests || c.bytes == 0 || c.paths[0] != "/v1/traces" || c.headers[0] != header {
				t.Errorf("requests %q with %q, %d bytes", c.paths, c.headers, c.bytes)
			}
		})
	}
}
