package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/yusukensanta/tfbraid/internal/trace"
)

// traceScene is a repository with a change on the branch "pr": one resource
// is updated and one is created, and both have values that no span may show.
type traceScene struct {
	t   *testing.T
	dir string
	log string
	// stderr of the last command.
	stderr lockedBuffer
}

const secretValue = "VALUE-OF-A-RESOURCE"

func newTraceScene(t *testing.T, change string) *traceScene {
	t.Helper()
	bin := os.Getenv("TFBRAID_TEST_ENGINE")
	if bin == "" {
		t.Skip("TFBRAID_TEST_ENGINE is not set")
	}
	s := &traceScene{t: t, dir: t.TempDir(), log: "sqlite:" + filepath.Join(t.TempDir(), "log.db")}
	s.sh(`git init -q -b main
printf '.terraform/\nterraform.tfstate*\n' > .gitignore
echo 'resource "terraform_data" "a" { input = "` + secretValue + `-0" }' > main.tf
git add -A && git commit -q -m base
"$TF" init >/dev/null && "$TF" apply -auto-approve >/dev/null
git checkout -q -b pr
cat > main.tf <<'END'
` + change + `
END
git add -A && git commit -q -m change`)
	plainEnvironment(t)
	t.Setenv("TFBRAID_ENGINE", bin)
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	return s
}

func (s *traceScene) sh(script string) string {
	s.t.Helper()
	cmd := exec.Command("sh", "-ec", script)
	cmd.Dir = s.dir
	cmd.Env = append(os.Environ(), "TF="+os.Getenv("TFBRAID_TEST_ENGINE"), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
	out, err := cmd.CombinedOutput()
	if err != nil {
		s.t.Fatalf("%v\n%s", err, out)
	}
	return string(out)
}

type traceReport struct {
	Result      string
	HeadSHA     string `json:"head_sha"`
	Transaction struct {
		ID, Status string
		PlanDigest string `json:"plan_digest"`
	}
}

func (s *traceScene) tfbraid(ctx context.Context, wantCode int, args ...string) (r traceReport) {
	s.t.Helper()
	var stdout bytes.Buffer
	s.stderr.Reset()
	args = append(args, "-dir", s.dir, "-coordinator", s.log, "-json")
	if code := run(ctx, args, &stdout, &s.stderr); code != wantCode {
		s.t.Fatalf("%v: exit code %d\n%s%s", args, code, stdout.String(), s.stderr.String())
	}
	if err := json.Unmarshal(stdout.Bytes(), &r); err != nil {
		s.t.Fatal(err)
	}
	return r
}

const twoResources = `resource "terraform_data" "a" { input = "` + secretValue + `-1" }
resource "terraform_data" "n" { input = "` + secretValue + `-2" }`

func stubNamed(t *testing.T, spans tracetest.SpanStubs, name string) tracetest.SpanStub {
	t.Helper()
	for _, s := range spans {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("no span %q in %v", name, names(spans))
	return tracetest.SpanStub{}
}

func names(spans tracetest.SpanStubs) (out []string) {
	for _, s := range spans {
		out = append(out, s.Name)
	}
	return out
}

func attrs(s tracetest.SpanStub) map[string]string {
	out := map[string]string{}
	for _, a := range s.Attributes {
		out[string(a.Key)] = a.Value.Emit()
	}
	return out
}

// everything is all the text that a backend gets of the spans.
func everything(spans tracetest.SpanStubs) string {
	var out strings.Builder
	for _, s := range spans {
		out.WriteString(s.Name + " " + s.Status.Description + "\n")
		kv := s.Attributes
		for _, e := range s.Events {
			out.WriteString(e.Name + "\n")
			kv = append(kv, e.Attributes...)
		}
		for _, l := range s.Links {
			kv = append(kv, l.Attributes...)
		}
		if s.Resource != nil {
			kv = append(kv, s.Resource.Attributes()...)
		}
		for _, a := range kv {
			out.WriteString(string(a.Key) + "=" + a.Value.Emit() + "\n")
		}
	}
	return out.String()
}

// One trace holds the apply and the landing of a transaction, with the spans
// of the steps, and the plan that was approved is linked to it. No span holds
// a value or the ID of a resource.
func TestOneTraceForATransaction(t *testing.T) {
	s := newTraceScene(t, twoResources)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	spans := tracetest.NewInMemoryExporter()
	ctx := trace.WithExporter(context.Background(), spans)

	planned := s.tfbraid(ctx, exitOK, "plan", "-base", "main", "-head", "pr", "-pr", "o/r#1")
	ofPlan := spans.GetSpans()
	spans.Reset()
	applied := s.tfbraid(ctx, exitOK, "apply", "-base", "main", "-head", planned.HeadSHA, "-digest", planned.Transaction.PlanDigest, "-pr", "o/r#1")
	ofApply := spans.GetSpans()
	spans.Reset()
	s.sh("git checkout -q main && git merge -q pr")
	s.tfbraid(ctx, exitOK, "land", applied.Transaction.ID)
	ofLand := spans.GetSpans()

	id := trace.TraceID(applied.Transaction.ID)
	all := append(slices.Clone(ofApply), ofLand...)
	for _, sp := range all {
		if got := sp.SpanContext.TraceID().String(); got != id {
			t.Errorf("%s: trace %s, want %s", sp.Name, got, id)
		}
		if a := attrs(sp); a["tfbraid.transaction.id"] != applied.Transaction.ID {
			t.Errorf("%s: %v", sp.Name, a)
		}
	}
	// The two commands are children of one span, which nobody sends.
	root, landing := stubNamed(t, ofApply, "tfbraid apply"), stubNamed(t, ofLand, "tfbraid land")
	if !root.Parent.IsRemote() || root.Parent.SpanID() != landing.Parent.SpanID() || !root.Parent.HasSpanID() {
		t.Errorf("parents: %v and %v", root.Parent, landing.Parent)
	}
	for _, name := range []string{"plan", "reserve", "apply", "commit"} {
		sp := stubNamed(t, ofApply, name)
		if sp.Parent.SpanID() != root.SpanContext.SpanID() || sp.EndTime.Before(sp.StartTime) || sp.EndTime.After(root.EndTime) {
			t.Errorf("%s: parent %v, from %s to %s", name, sp.Parent, sp.StartTime, sp.EndTime)
		}
	}
	var resources []string
	applying := stubNamed(t, ofApply, "apply")
	for _, sp := range ofApply {
		if sp.Name != "resource" {
			continue
		}
		a := attrs(sp)
		resources = append(resources, a["tfbraid.resource.address"]+" "+a["tfbraid.resource.type"]+" "+a["tfbraid.resource.action"])
		if sp.Parent.SpanID() != applying.SpanContext.SpanID() || sp.Status.Code == codes.Error {
			t.Errorf("resource: %v %v", sp.Parent, sp.Status)
		}
	}
	slices.Sort(resources)
	if want := []string{"terraform_data.a terraform_data update", "terraform_data.n terraform_data create"}; !slices.Equal(resources, want) {
		t.Errorf("resources %q, want %q", resources, want)
	}
	a := attrs(root)
	for key, want := range map[string]string{"tfbraid.command": "apply", "tfbraid.result": "ok", "tfbraid.exit_code": "0", "tfbraid.writes": "2", "tfbraid.findings": "0"} {
		if a[key] != want {
			t.Errorf("%s = %q, want %q", key, a[key], want)
		}
	}
	if a["tfbraid.engine.name"] == "" || a["tfbraid.engine.version"] == "" {
		t.Errorf("engine: %v", a)
	}

	// The plan is a trace of its own, which the apply links to.
	planRoot := stubNamed(t, ofPlan, "tfbraid plan")
	stubNamed(t, ofPlan, "plan")
	if len(root.Links) != 1 || root.Links[0].SpanContext.TraceID() != planRoot.SpanContext.TraceID() ||
		root.Links[0].SpanContext.SpanID() != planRoot.Parent.SpanID() {
		t.Errorf("links %v, plan %v under %v", root.Links, planRoot.SpanContext, planRoot.Parent)
	}

	// A rollback is a transaction of its own, with a trace that links to the
	// trace of what it undoes.
	spans.Reset()
	undone := s.tfbraid(ctx, exitOK, "rollback", applied.Transaction.ID, "-auto-approve")
	ofRollback := spans.GetSpans()
	back := stubNamed(t, ofRollback, "tfbraid rollback")
	if got := back.SpanContext.TraceID().String(); got != trace.TraceID(undone.Transaction.ID) || got == id {
		t.Errorf("rollback: trace %s", got)
	}
	if len(back.Links) != 1 || back.Links[0].SpanContext.TraceID().String() != id || attrs(back)["tfbraid.rollback.reverts"] != applied.Transaction.ID {
		t.Errorf("rollback: links %v, %v", back.Links, attrs(back))
	}
	for _, name := range []string{"plan", "reserve", "apply", "resource", "commit"} {
		stubNamed(t, ofRollback, name)
	}
	all = append(all, ofRollback...)

	// Values and IDs of resources are in the state, and nowhere in a trace.
	text := everything(append(all, ofPlan...))
	var state struct {
		Resources []struct {
			Instances []struct{ Attributes struct{ ID string } }
		}
	}
	data, err := os.ReadFile(filepath.Join(s.dir, "terraform.tfstate.backup"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	forbidden := []string{secretValue}
	for _, r := range state.Resources {
		forbidden = append(forbidden, r.Instances[0].Attributes.ID)
	}
	if len(forbidden) != 3 {
		t.Fatalf("the state: %q", forbidden)
	}
	for _, f := range forbidden {
		if strings.Contains(text, f) {
			t.Errorf("a span holds %q:\n%s", f, text)
		}
	}
}

// An apply in which a resource fails says so in its spans, and nothing that
// the engine or the provisioner printed is in them.
func TestATraceOfAFailedApplyHasNoTextOfTheEngine(t *testing.T) {
	s := newTraceScene(t, `resource "terraform_data" "a" { input = "`+secretValue+`-0" }
resource "terraform_data" "n" {
  provisioner "local-exec" { command = "echo PRINTED-BY-A-PROVISIONER; exit 1" }
}`)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	spans := tracetest.NewInMemoryExporter()
	ctx := trace.WithExporter(context.Background(), spans)
	s.tfbraid(ctx, 4, "apply", "-base", "main", "-head", "pr", "-auto-approve")
	got := spans.GetSpans()
	for _, name := range []string{"tfbraid apply", "apply", "resource"} {
		if sp := stubNamed(t, got, name); sp.Status.Code != codes.Error {
			t.Errorf("%s: %v", name, sp.Status)
		}
	}
	if a := attrs(stubNamed(t, got, "tfbraid apply")); a["tfbraid.result"] != "needs_attention" || a["tfbraid.exit_code"] != "4" || a["tfbraid.findings.blocking"] != "1" {
		t.Errorf("%v", a)
	}
	if !strings.Contains(s.stderr.String(), "PRINTED-BY-A-PROVISIONER") {
		t.Fatalf("the provisioner did not run:\n%s", s.stderr.String())
	}
	if text := everything(got); strings.Contains(text, "PRINTED") || strings.Contains(text, secretValue) {
		t.Errorf("%s", text)
	}
}

// Without an endpoint, and with the SDK switched off, nothing is sent.
func TestNothingIsSentWhereTracingIsOff(t *testing.T) {
	s := newTraceScene(t, twoResources)
	spans := tracetest.NewInMemoryExporter()
	ctx := trace.WithExporter(context.Background(), spans)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer server.Close()

	s.tfbraid(ctx, exitOK, "plan", "-base", "main", "-head", "pr")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", server.URL)
	t.Setenv("OTEL_SDK_DISABLED", "true")
	s.tfbraid(ctx, exitOK, "plan", "-base", "main", "-head", "pr")
	s.tfbraid(context.Background(), exitOK, "apply", "-base", "main", "-head", "pr", "-auto-approve")
	if n := len(spans.GetSpans()); n != 0 || requests.Load() != 0 {
		t.Errorf("%d spans and %d requests", n, requests.Load())
	}
}

// An endpoint that nobody listens at, and one that never answers, cost an
// apply one line of its log and at most the bound of the export.
func TestAnApplySucceedsWithoutItsEndpoint(t *testing.T) {
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := closed.Addr().String()
	closed.Close()
	silent := make(chan struct{})
	hanging := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-silent }))
	defer hanging.Close()
	defer close(silent)

	for name, endpoint := range map[string]string{"closed": "http://" + address, "hanging": hanging.URL} {
		t.Run(name, func(t *testing.T) {
			s := newTraceScene(t, twoResources)
			start := time.Now()
			s.tfbraid(context.Background(), exitOK, "apply", "-base", "main", "-head", "pr", "-auto-approve")
			without := time.Since(start)

			s = newTraceScene(t, twoResources)
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", endpoint)
			start = time.Now()
			r := s.tfbraid(context.Background(), exitOK, "apply", "-base", "main", "-head", "pr", "-auto-approve")
			with := time.Since(start)
			if r.Result != "ok" || r.Transaction.Status != "COMMITTED" {
				t.Errorf("%+v", r)
			}
			// The slack is for a slow machine: two applies never take quite alike.
			if with > without+trace.Timeout+4*time.Second {
				t.Errorf("%s with the endpoint, %s without", with, without)
			}
			if n := strings.Count(s.stderr.String(), "the trace was not sent"); n != 1 {
				t.Errorf("%d lines:\n%s", n, s.stderr.String())
			}
		})
	}
}
