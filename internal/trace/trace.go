// Package trace sends one OpenTelemetry trace per transaction (DESIGN.md 9,
// "Tracing"): OTLP as JSON over HTTP, with the standard library. It does not
// use the SDK of OpenTelemetry, which would bring gRPC into a program that
// holds the credentials of a cloud, and would decide itself where to follow,
// which files to read, and what to log.
//
// Nothing is set up and nothing is sent unless the environment of the job
// names an endpoint. No file of the repository can.
//
// A command records its spans in memory and they are sent when it has ended,
// because only then is the transaction known: an apply can go on under the ID
// of another one than it began with. So one export, with one bound, is made
// after the report, and a process that is killed sends nothing.
//
// What a span holds is named here, attribute by attribute. No value of a
// resource, no ID of an object, no name of a credential, no key of an
// instance as it is written, and no text that an engine, git, or a server
// printed is among them.
package trace

import (
	"context"
	"crypto/tls"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/logline"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// Timeout bounds the export at the end of a command: all of it, however many
// requests it takes, and whatever the environment says. Nothing is tried
// again.
const Timeout = 5 * time.Second

const (
	// batch is how many spans go into one request, so that a large apply does
	// not exceed what a collector takes.
	batch = 512
	// maxResources bounds the spans of resources of one command. The others
	// are counted.
	maxResources = 10000
	// maxText bounds an address in a span, in bytes.
	maxText = 1024
)

// Recorder collects the spans of one command. A nil Recorder records nothing,
// which is what there is where tracing is off: every method may be called on
// it, and on the nil Span that it gives.
type Recorder struct {
	command, version string
	logf             func(format string, args ...any)
	settings         *settings
	tls              *tls.Config // nil until Load where files are named
	sending          func()      // nil but in tests

	mu                 sync.Mutex
	root               *Span
	spans              []*Span
	resources, omitted int
	approved           string
	rep                *report.Report
}

// Span is one step of a command.
type Span struct {
	r          *Recorder
	name       string
	parent     *Span
	start, end time.Time
	attrs      []attr
	failed     bool
}

type recorderKey struct{}

// New returns the recorder of a command, or nil where tracing is off. logf
// writes a line of the log of the command: one, if the environment asks for
// tracing in a way that cannot be done. Where the environment names files of
// TLS, Load has to follow before anything can be sent.
func New(command, version string, logf func(format string, args ...any)) *Recorder {
	s := fromEnvironment(os.Getenv, logf)
	if s == nil {
		return nil
	}
	r := &Recorder{command: command, version: version, logf: logf, settings: s}
	if s.ca.name == "" && s.certificate.name == "" {
		r.tls = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	r.root = &Span{r: r, name: "tfbraid " + command, start: time.Now()}
	r.spans = []*Span{r.root}
	return r
}

// Load reads the files of TLS that the environment names, before anything of
// a change runs, which could write another one. dir is the directory of the
// command. Where a file may not be used, nothing is sent, and the log says so
// in one line.
func (r *Recorder) Load(ctx context.Context, dir string) {
	if r == nil || r.tls != nil { // nothing to read, or read already
		return
	}
	var problem string
	if r.tls, problem = r.settings.tlsConfig(ctx, dir); problem != "" {
		r.logf("warning: no trace is sent: %s", problem)
	}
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
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.child(r.root, name)
}

// child adds a span. r.mu is held.
func (r *Recorder) child(parent *Span, name string, attrs ...attr) *Span {
	s := &Span{r: r, name: name, parent: parent, start: time.Now(), attrs: attrs}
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
	digest func(string) string
	open   map[[2]string][]*Span // a nil span is one over the bound
}

// Resources returns the spans of the resources of the apply s. digest gives
// what stands for the key of an instance, which is data of the change.
func (s *Span) Resources(digest func(string) string) *Resources {
	return &Resources{parent: s, digest: digest, open: map[[2]string][]*Span{}}
}

// Event takes an event of the engine: apply_start, apply_complete, or
// apply_errored, of the resource at address. It is called by one goroutine.
func (rs *Resources) Event(event, address, action string) {
	if rs.parent == nil {
		return
	}
	if !slices.Contains(actions, action) {
		action = "other"
	}
	key := [2]string{address, action}
	open := rs.open[key]
	if event == "apply_start" || len(open) == 0 {
		open = append(open, rs.start(address, action))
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

func (rs *Resources) start(address, action string) *Span {
	r := rs.parent.r
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.resources == maxResources {
		r.omitted++
		return nil
	}
	r.resources++
	address, resourceType := shown(address, rs.digest)
	return r.child(rs.parent, "resource",
		text("tfbraid.resource.address", address),
		text("tfbraid.resource.type", resourceType),
		text("tfbraid.resource.action", action))
}

// shown is an address as a span has it: the modules, the type, and the name,
// and for each key that is a string what stands for it. A key that is a
// number, as of count, is kept. The type is the word before the name, and is
// withheld if it is no plain one.
func shown(address string, digest func(string) string) (_, resourceType string) {
	tokens, err := footprint.SplitAddress(address)
	if err != nil {
		return withheld, withheld
	}
	resourceType = withheld
	named := tokens
	if n := len(named); n > 0 && strings.HasPrefix(named[n-1], "[") {
		named = named[:n-1]
	}
	if n := len(named); n > 1 && plain(named[n-2]) {
		resourceType = bounded(named[n-2])
	}
	var b strings.Builder
	for i, t := range tokens {
		index, isIndex := strings.CutPrefix(t, "[")
		switch {
		case !isIndex:
			if i > 0 {
				b.WriteByte('.')
			}
			b.WriteString(t)
		case strings.Trim(index, "0123456789") == "]":
			b.WriteString(t)
		default:
			b.WriteString("[" + digest(t) + "]")
		}
		if b.Len() > maxText {
			break
		}
	}
	return bounded(b.String()), resourceType
}

const withheld = "(withheld)"

func plain(s string) bool {
	return s != "" && !strings.ContainsFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-')
	})
}

// bounded writes a text of a change as the log does, without a control
// character or a byte that is no UTF-8, and cuts it.
func bounded(s string) string { return cut(logline.OneLine(cut(s))) }

// cut shortens s to maxText bytes, at the start of a character.
func cut(s string) string {
	if len(s) <= maxText {
		return s
	}
	n := maxText
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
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

// Finish ends the command with its exit code and sends the trace. It takes no
// longer than Timeout and changes nothing about the command: a failure is one
// line of the log, and a panic too. An interrupt or a signal to terminate that
// arrives now ends it at once.
func (r *Recorder) Finish(exitCode int) {
	if r == nil || r.rep == nil || r.tls == nil {
		return
	}
	defer func() {
		if recover() != nil {
			r.logf("warning: the trace was not sent: tfbraid failed while it sent it")
		}
	}()
	interrupted, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(interrupted, Timeout)
	defer cancel()
	r.root.End()
	taken, batches, rejected, why := r.export(ctx, exitCode)
	if why != "" {
		r.logf("warning: the trace was not sent whole: %d of %d batches were sent within %s: %s", taken, batches, Timeout, why)
	}
	if rejected > 0 {
		r.logf("warning: the endpoint rejected %d spans of the trace", rejected)
	}
}

// build makes the spans of the request from what was recorded: the command
// first, then its steps, then the resources, so that a trace that is not sent
// whole lacks resources.
func (r *Recorder) build(exitCode int) (otlpResource, []otlpSpan) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rep := r.rep

	var resource otlpResource
	attributes := map[string]string{"service.name": "tfbraid", "service.version": r.version}
	order := []string{"service.name", "service.version"}
	for _, a := range r.settings.attributes {
		key := bounded(a.key)
		if _, ok := attributes[key]; !ok {
			order = append(order, key)
		}
		attributes[key] = bounded(a.value)
	}
	if r.settings.service != "" {
		attributes["service.name"] = bounded(r.settings.service)
	}
	for _, key := range order {
		resource.Attributes = append(resource.Attributes, text(key, attributes[key]))
	}

	common := []attr{text("tfbraid.command", r.command)}
	traceID, parent := random(16), ""
	var links []otlpLink
	if t := rep.Transaction; t != nil {
		common = append(common, text("tfbraid.transaction.id", bounded(t.ID)))
		var from *otlpLink
		switch {
		case t.Status != "PLANNED" && t.ID != "":
			p := parentOf(ofTransaction, t.ID)
			from = &p
		case t.PlanDigest != "":
			p := parentOf(ofPlan, t.PlanDigest)
			from = &p
		}
		if from != nil {
			traceID, parent = from.TraceID, from.SpanID
		}
	}
	if r.approved != "" {
		links = append(links, parentOf(ofPlan, r.approved))
	}

	blocking := 0
	for _, f := range rep.Findings {
		if f.Blocking {
			blocking++
		}
	}
	rootAttrs := []attr{
		text("tfbraid.result", rep.Result),
		number("tfbraid.exit_code", exitCode),
		number("tfbraid.writes", len(rep.Writes)),
		number("tfbraid.findings", len(rep.Findings)),
		number("tfbraid.findings.blocking", blocking),
	}
	if name, version, ok := strings.Cut(rep.Engine, " "); ok {
		rootAttrs = append(rootAttrs, text("tfbraid.engine.name", name), text("tfbraid.engine.version", version))
	}
	if r.omitted > 0 {
		rootAttrs = append(rootAttrs, number("tfbraid.resources.omitted", r.omitted))
	}
	if back := rep.Rollback; back != nil && back.Reverts != "" {
		rootAttrs = append(rootAttrs, text("tfbraid.rollback.reverts", bounded(back.Reverts)))
		links = append(links, parentOf(ofTransaction, back.Reverts))
	}
	// Exit code 1 is an error, whatever the report says: it could not be
	// written, for one.
	failed := rep.Result == report.Error || rep.Result == report.NeedsAttention || exitCode == 1

	ids := map[*Span]string{}
	for _, s := range r.spans {
		ids[s] = random(8)
	}
	steps, resources := []otlpSpan{}, []otlpSpan{}
	for _, s := range r.spans {
		end := s.end
		if end.IsZero() {
			end = r.root.end
		}
		out := otlpSpan{
			TraceID: traceID, SpanID: ids[s], ParentSpanID: parent, Name: s.name, Kind: 1,
			Start: nanos(r.root.start, s.start), End: nanos(r.root.start, end),
			Attributes: slices.Concat(common, s.attrs),
		}
		if s.parent != nil {
			out.ParentSpanID = ids[s.parent]
		} else {
			out.Attributes = append(out.Attributes, rootAttrs...)
			out.Links = links
		}
		if s.failed || s == r.root && failed {
			out.Status.Code = 2
		}
		if s.name == "resource" {
			resources = append(resources, out)
		} else {
			steps = append(steps, out)
		}
	}
	return resource, append(steps, resources...)
}
