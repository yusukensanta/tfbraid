// Package trace sends one OpenTelemetry trace per transaction (DESIGN.md 9,
// "Tracing").
//
// Nothing is set up and nothing is sent unless the environment of the job
// names an endpoint. No file of the repository can.
//
// A command records its spans in memory and hands them to the SDK when it has
// ended, because only then is the transaction known: an apply can go on under
// the ID of another one than it began with. So one export, with one bound, is
// made after the report, and a process that is killed sends nothing.
//
// What a span holds is named here, attribute by attribute. No value of a
// resource, no ID of an object, no name of a credential, and no text that an
// engine, git, or a server printed is among them.
package trace

import (
	"context"
	"crypto/sha256"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	oteltrace "go.opentelemetry.io/otel/trace"

	"github.com/yusukensanta/tfbraid/internal/report"
)

// Timeout bounds the export at the end of a command: all of it, however many
// requests it takes. Nothing is tried again.
const Timeout = 5 * time.Second

// batch is how many spans go into one request, so that a large apply does not
// exceed what a collector takes.
const batch = 512

// Recorder collects the spans of one command. A nil Recorder records nothing,
// which is what there is where tracing is off: every method may be called on
// it, and on the nil Span that it gives.
type Recorder struct {
	command, version string
	logf             func(format string, args ...any)
	exporter         sdktrace.SpanExporter // nil but in tests

	mu       sync.Mutex
	root     *Span
	spans    []*Span
	approved string
	rep      *report.Report
}

// Span is one step of a command.
type Span struct {
	r          *Recorder
	name       string
	parent     *Span
	start, end time.Time
	attrs      []attribute.KeyValue
	failed     bool
}

type (
	recorderKey struct{}
	exporterKey struct{}
)

// WithExporter makes New send to e in place of the endpoint of the
// environment, which still has to name one: for tests.
func WithExporter(ctx context.Context, e sdktrace.SpanExporter) context.Context {
	return context.WithValue(ctx, exporterKey{}, e)
}

// New returns the recorder of a command, or nil where tracing is off. logf
// writes a line of the log of the command: one, if the environment asks for
// tracing in a way that cannot be done.
func New(ctx context.Context, command, version string, logf func(format string, args ...any)) *Recorder {
	if !enabled(os.Getenv, logf) {
		return nil
	}
	r := &Recorder{command: command, version: version, logf: logf}
	r.exporter, _ = ctx.Value(exporterKey{}).(sdktrace.SpanExporter)
	r.root = &Span{r: r, name: "tfbraid " + command, start: time.Now()}
	r.spans = []*Span{r.root}
	return r
}

// enabled reports whether the standard variables of OpenTelemetry ask for
// traces, in a way that this program can send them. The value of an endpoint
// can have a password and is never repeated.
func enabled(getenv func(string) string, logf func(string, ...any)) bool {
	get := func(name string) string { return strings.TrimSpace(getenv(name)) }
	if strings.EqualFold(get("OTEL_SDK_DISABLED"), "true") {
		return false
	}
	name := "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"
	if get(name) == "" {
		name = "OTEL_EXPORTER_OTLP_ENDPOINT"
	}
	endpoint := get(name)
	if endpoint == "" {
		return false
	}
	if list := get("OTEL_TRACES_EXPORTER"); list != "" && !slices.Contains(strings.Split(strings.ReplaceAll(list, " ", ""), ","), "otlp") {
		return false
	}
	protocol := get("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL")
	if protocol == "" {
		protocol = get("OTEL_EXPORTER_OTLP_PROTOCOL")
	}
	if protocol != "" && protocol != "http/protobuf" && protocol != "http/json" {
		logf("warning: no trace is sent: tfbraid sends OTLP over HTTP only, and OTEL_EXPORTER_OTLP_PROTOCOL asks for another protocol")
		return false
	}
	// The SDK would fall back to localhost for a value that it cannot read,
	// and send the headers there.
	if u, err := url.Parse(endpoint); err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		logf("warning: no trace is sent: %s is no http or https URL", name)
		return false
	}
	return true
}

// With returns ctx with the recorder r.
func With(ctx context.Context, r *Recorder) context.Context {
	return context.WithValue(ctx, recorderKey{}, r)
}

// From returns the recorder of ctx, or nil.
func From(ctx context.Context) *Recorder {
	r, _ := ctx.Value(recorderKey{}).(*Recorder)
	return r
}

// Start begins a step of the command of ctx.
func Start(ctx context.Context, name string) *Span {
	r := From(ctx)
	if r == nil {
		return nil
	}
	return r.child(r.root, name)
}

func (r *Recorder) child(parent *Span, name string, attrs ...attribute.KeyValue) *Span {
	s := &Span{r: r, name: name, parent: parent, start: time.Now(), attrs: attrs}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.spans = append(r.spans, s)
	return s
}

// End ends the step. Only the first call counts.
func (s *Span) End() {
	if s == nil {
		return
	}
	s.r.mu.Lock()
	defer s.r.mu.Unlock()
	if s.end.IsZero() {
		s.end = time.Now()
	}
}

// Fail marks the step as failed. Why is in the log of the command and not in
// the trace.
func (s *Span) Fail() {
	if s == nil {
		return
	}
	s.r.mu.Lock()
	defer s.r.mu.Unlock()
	s.failed = true
}

// actions are the words of the engines for what they do to a resource. No
// other text of theirs goes into a span.
var actions = []string{"create", "read", "update", "delete", "noop", "no-op", "import", "move", "forget"}

// Resources makes a span for each resource of an apply, below the span of the
// apply, out of the events of the engine.
type Resources struct {
	parent *Span
	open   map[[2]string][]*Span
}

// Resources returns the spans of the resources of the apply s.
func (s *Span) Resources() *Resources {
	return &Resources{parent: s, open: map[[2]string][]*Span{}}
}

// Event takes an event of the engine: apply_start, apply_complete, or
// apply_errored, of the resource at address. It is called by one goroutine.
func (rs *Resources) Event(event, address, resourceType, action string) {
	if rs.parent == nil {
		return
	}
	if !slices.Contains(actions, action) {
		action = "other"
	}
	key := [2]string{address, action}
	open := rs.open[key]
	if event == "apply_start" || len(open) == 0 {
		s := rs.parent.r.child(rs.parent, "resource",
			attribute.String("tfbraid.resource.address", address),
			attribute.String("tfbraid.resource.type", resourceType),
			attribute.String("tfbraid.resource.action", action))
		open = append(open, s)
		rs.open[key] = open
		if event == "apply_start" {
			return
		}
	}
	s := open[0]
	rs.open[key] = open[1:]
	if event == "apply_errored" {
		s.Fail()
	}
	s.End()
}

// Fail marks the apply as failed.
func (rs *Resources) Fail() { rs.parent.Fail() }

// End ends the apply. A resource of which the engine reported no end has
// failed, as far as anybody knows.
func (rs *Resources) End() {
	for _, open := range rs.open {
		for _, s := range open {
			s.Fail()
			s.End()
		}
	}
	rs.parent.End()
}

// Approved says which plan the command was given the approval of: its trace
// is linked to the trace of that plan.
func (r *Recorder) Approved(planDigest string) {
	if r != nil {
		r.approved = planDigest
	}
}

// Report gives the recorder the report of the command, which says which
// transaction it was about and how it ended. A command without a report, such
// as one that only printed its help, sends nothing.
func (r *Recorder) Report(rep report.Report) {
	if r != nil {
		r.rep = &rep
	}
}

// The name of what a trace is derived from. A plan that was not registered
// has an ID that no other command will ever know, so its trace goes by the
// digest of the plan, which an apply of it is given.
const (
	ofTransaction = "transaction"
	ofPlan        = "plan"
)

// parentOf is the span context that every command of one transaction makes its
// spans a child of. Nothing is stored: the trace and the span ID are a hash of
// what the commands have anyway. No span of that ID is ever sent.
func parentOf(kind, id string) oteltrace.SpanContext {
	sum := sha256.Sum256([]byte("tfbraid trace v1\n" + kind + "\n" + id))
	return oteltrace.NewSpanContext(oteltrace.SpanContextConfig{
		TraceID:    oteltrace.TraceID(sum[:16]),
		SpanID:     oteltrace.SpanID(sum[16:24]),
		TraceFlags: oteltrace.FlagsSampled,
		Remote:     true,
	})
}

// TraceID returns the ID of the trace of a transaction, as a backend shows it.
func TraceID(transaction string) string {
	return parentOf(ofTransaction, transaction).TraceID().String()
}

// Finish ends the command with its exit code and sends the trace. It takes no
// longer than Timeout and changes nothing about the command: a failure is one
// line of the log. It does not stop for an interrupt, which would only lose
// the trace of the command that was interrupted.
func (r *Recorder) Finish(exitCode int) {
	if r == nil || r.rep == nil {
		return
	}
	r.root.End()
	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	defer cancel()
	// The SDK writes to standard error by itself, with whatever a server
	// answered and with the address it sent to.
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(error) {}))
	otel.SetLogger(logr.Discard())
	if err := r.send(ctx, exitCode); err != nil {
		// The error is not repeated: it can have the address, with a
		// password, and the body of an answer, which can have the headers.
		if ctx.Err() != nil {
			r.logf("warning: the trace was not sent: the endpoint did not take it within %s", Timeout)
		} else {
			r.logf("warning: the trace was not sent: the endpoint could not be reached or did not take it")
		}
	}
}

func (r *Recorder) send(ctx context.Context, exitCode int) error {
	exporter := r.exporter
	if exporter == nil {
		var err error
		exporter, err = otlptracehttp.New(ctx,
			otlptracehttp.WithTimeout(Timeout),
			otlptracehttp.WithRetry(otlptracehttp.RetryConfig{Enabled: false}))
		if err != nil {
			return err
		}
		defer exporter.Shutdown(ctx)
	}
	spans := r.build(ctx, exitCode)
	for part := range slices.Chunk(spans, batch) {
		if err := exporter.ExportSpans(ctx, part); err != nil {
			return err
		}
	}
	return nil
}

// ended collects the spans of the SDK as they end.
type ended struct{ spans []sdktrace.ReadOnlySpan }

func (e *ended) OnStart(context.Context, sdktrace.ReadWriteSpan) {}
func (e *ended) OnEnd(s sdktrace.ReadOnlySpan)                   { e.spans = append(e.spans, s) }
func (e *ended) Shutdown(context.Context) error                  { return nil }
func (e *ended) ForceFlush(context.Context) error                { return nil }

// build makes the spans of the SDK from what was recorded.
func (r *Recorder) build(ctx context.Context, exitCode int) []sdktrace.ReadOnlySpan {
	r.mu.Lock()
	defer r.mu.Unlock()
	rep := r.rep
	// OTEL_SERVICE_NAME and OTEL_RESOURCE_ATTRIBUTES go over the name here.
	// An error leaves out what could not be read, and nothing else.
	res, _ := resource.New(ctx,
		resource.WithAttributes(attribute.String("service.name", "tfbraid"), attribute.String("service.version", r.version)),
		resource.WithTelemetrySDK(), resource.WithFromEnv())
	collected := &ended{}
	options := []sdktrace.TracerProviderOption{sdktrace.WithSpanProcessor(collected)}
	if res != nil {
		options = append(options, sdktrace.WithResource(res))
	}
	tracer := sdktrace.NewTracerProvider(options...).Tracer("github.com/yusukensanta/tfbraid")

	common := []attribute.KeyValue{attribute.String("tfbraid.command", r.command)}
	var links []oteltrace.Link
	parent := context.Background()
	if t := rep.Transaction; t != nil {
		common = append(common, attribute.String("tfbraid.transaction.id", t.ID))
		switch {
		case t.Status != "PLANNED" && t.ID != "":
			parent = oteltrace.ContextWithSpanContext(parent, parentOf(ofTransaction, t.ID))
		case t.PlanDigest != "":
			parent = oteltrace.ContextWithSpanContext(parent, parentOf(ofPlan, t.PlanDigest))
		}
	}
	if r.approved != "" {
		links = append(links, oteltrace.Link{SpanContext: parentOf(ofPlan, r.approved)})
	}

	blocking := 0
	for _, f := range rep.Findings {
		if f.Blocking {
			blocking++
		}
	}
	rootAttrs := []attribute.KeyValue{
		attribute.String("tfbraid.result", rep.Result),
		attribute.Int("tfbraid.exit_code", exitCode),
		attribute.Int("tfbraid.writes", len(rep.Writes)),
		attribute.Int("tfbraid.findings", len(rep.Findings)),
		attribute.Int("tfbraid.findings.blocking", blocking),
	}
	if name, version, ok := strings.Cut(rep.Engine, " "); ok {
		rootAttrs = append(rootAttrs, attribute.String("tfbraid.engine.name", name), attribute.String("tfbraid.engine.version", version))
	}
	if back := rep.Rollback; back != nil && back.Reverts != "" {
		rootAttrs = append(rootAttrs, attribute.String("tfbraid.rollback.reverts", back.Reverts))
		links = append(links, oteltrace.Link{SpanContext: parentOf(ofTransaction, back.Reverts)})
	}
	if rep.Result == report.Error || rep.Result == report.NeedsAttention {
		r.root.failed = true
	}

	// The spans are in the order in which they began, so a parent is before
	// its children.
	contexts := map[*Span]context.Context{}
	var made []oteltrace.Span
	for _, s := range r.spans {
		from, opts := parent, []oteltrace.SpanStartOption{oteltrace.WithTimestamp(s.start), oteltrace.WithAttributes(common...), oteltrace.WithAttributes(s.attrs...)}
		if s.parent != nil {
			from = contexts[s.parent]
		} else {
			opts = append(opts, oteltrace.WithAttributes(rootAttrs...), oteltrace.WithLinks(links...))
		}
		next, span := tracer.Start(from, s.name, opts...)
		contexts[s] = next
		if s.failed {
			span.SetStatus(codes.Error, "")
		}
		made = append(made, span)
	}
	for i, span := range made {
		end := r.spans[i].end
		if end.IsZero() {
			end = r.root.end
		}
		span.End(oteltrace.WithTimestamp(end))
	}
	return collected.spans
}
