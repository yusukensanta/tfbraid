package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/trace"
	"github.com/yusukensanta/tfbraid/internal/trace/collector"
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

func stubNamed(t *testing.T, spans []collector.Span, name string) collector.Span {
	t.Helper()
	for _, s := range spans {
		if s.Name == name {
			return s
		}
	}
	var names []string
	for _, s := range spans {
		names = append(names, s.Name)
	}
	t.Fatalf("no span %q in %q", name, names)
	return collector.Span{}
}

// collect makes the commands of a test send to a collector on loopback.
func collect(t *testing.T) *collector.Collector {
	t.Helper()
	c, url := collector.Start(t)
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy"} {
		t.Setenv(name, "")
	}
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", url)
	return c
}

// One trace holds the apply and the landing of a transaction, with the spans
// of the steps, and the plan that was approved is linked to it. No span holds
// a value or the ID of a resource.
func TestOneTraceForATransaction(t *testing.T) {
	s := newTraceScene(t, twoResources)
	backend := collect(t)
	ctx := context.Background()

	planned := s.tfbraid(ctx, exitOK, "plan", "-base", "main", "-head", "pr", "-pr", "o/r#1")
	ofPlan := backend.Take()
	applied := s.tfbraid(ctx, exitOK, "apply", "-base", "main", "-head", planned.HeadSHA, "-digest", planned.Transaction.PlanDigest, "-pr", "o/r#1")
	ofApply := backend.Take()
	// A reservation that fails has a span that says so.
	s.sh(`git checkout -q -b more && echo 'resource "terraform_data" "m" {}' > m.tf && git add -A && git commit -q -m more && git checkout -q pr`)
	s.tfbraid(ctx, exitError, "apply", "-base", "main", "-head", "more", "-auto-approve", "-tx", "01NONE")
	if sp := stubNamed(t, backend.Take(), "reserve"); sp.Status.Code != 2 {
		t.Errorf("%+v", sp)
	}
	s.sh("git checkout -q main && git merge -q pr")
	s.tfbraid(ctx, exitOK, "land", applied.Transaction.ID)
	ofLand := backend.Take()

	id := trace.TraceID(applied.Transaction.ID)
	all := append(slices.Clone(ofApply), ofLand...)
	for _, sp := range all {
		if got := sp.TraceID; got != id {
			t.Errorf("%s: trace %s, want %s", sp.Name, got, id)
		}
		if a := sp.Attrs(); a["tfbraid.transaction.id"] != applied.Transaction.ID {
			t.Errorf("%s: %v", sp.Name, a)
		}
	}
	// The two commands are children of one span, which nobody sends.
	root, landing := stubNamed(t, ofApply, "tfbraid apply"), stubNamed(t, ofLand, "tfbraid land")
	if root.ParentSpanID == "" || root.ParentSpanID != landing.ParentSpanID {
		t.Errorf("parents: %q and %q", root.ParentSpanID, landing.ParentSpanID)
	}
	for _, name := range []string{"plan", "reserve", "apply", "commit"} {
		sp := stubNamed(t, ofApply, name)
		if sp.ParentSpanID != root.SpanID || sp.Start < root.Start || sp.End < sp.Start || sp.End > root.End {
			t.Errorf("%s: parent %s, from %d to %d", name, sp.ParentSpanID, sp.Start, sp.End)
		}
	}
	var resources []string
	applying := stubNamed(t, ofApply, "apply")
	for _, sp := range ofApply {
		if sp.Name != "resource" {
			continue
		}
		a := sp.Attrs()
		resources = append(resources, a["tfbraid.resource.address"]+" "+a["tfbraid.resource.type"]+" "+a["tfbraid.resource.action"])
		if sp.ParentSpanID != applying.SpanID || sp.Status.Code != 0 {
			t.Errorf("resource: %s %v", sp.ParentSpanID, sp.Status)
		}
	}
	slices.Sort(resources)
	if want := []string{"terraform_data.a terraform_data update", "terraform_data.n terraform_data create"}; !slices.Equal(resources, want) {
		t.Errorf("resources %q, want %q", resources, want)
	}
	a := root.Attrs()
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
	if len(root.Links) != 1 || root.Links[0].TraceID != planRoot.TraceID || root.Links[0].SpanID != planRoot.ParentSpanID {
		t.Errorf("links %v, plan %+v", root.Links, planRoot)
	}

	// A rollback is a transaction of its own, with a trace that links to the
	// trace of what it undoes.
	undone := s.tfbraid(ctx, exitOK, "rollback", applied.Transaction.ID, "-auto-approve")
	ofRollback := backend.Take()
	back := stubNamed(t, ofRollback, "tfbraid rollback")
	if got := back.TraceID; got != trace.TraceID(undone.Transaction.ID) || got == id {
		t.Errorf("rollback: trace %s", got)
	}
	if len(back.Links) != 1 || back.Links[0].TraceID != id || back.Attrs()["tfbraid.rollback.reverts"] != applied.Transaction.ID {
		t.Errorf("rollback: links %v, %v", back.Links, back.Attrs())
	}
	for _, name := range []string{"plan", "reserve", "apply", "resource", "commit"} {
		stubNamed(t, ofRollback, name)
	}
	all = append(all, ofRollback...)

	// Values and IDs of resources are in the state, and nowhere in a trace.
	text := fmt.Sprint(append(all, ofPlan...)) + attributeText(append(all, ofPlan...))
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
	backend := collect(t)
	s.tfbraid(context.Background(), 4, "apply", "-base", "main", "-head", "pr", "-auto-approve")
	sent := backend.Text()
	got := backend.Take()
	for _, name := range []string{"tfbraid apply", "apply", "resource"} {
		if sp := stubNamed(t, got, name); sp.Status.Code != 2 {
			t.Errorf("%s: %v", name, sp.Status)
		}
	}
	if a := stubNamed(t, got, "tfbraid apply").Attrs(); a["tfbraid.result"] != "needs_attention" || a["tfbraid.exit_code"] != "4" || a["tfbraid.findings.blocking"] != "1" {
		t.Errorf("%v", a)
	}
	if !strings.Contains(s.stderr.String(), "PRINTED-BY-A-PROVISIONER") {
		t.Fatalf("the provisioner did not run:\n%s", s.stderr.String())
	}
	if strings.Contains(sent, "PRINTED") || strings.Contains(sent, secretValue) {
		t.Errorf("%s", sent)
	}
}

// Without an endpoint, and with the SDK switched off, nothing is sent.
func TestNothingIsSentWhereTracingIsOff(t *testing.T) {
	s := newTraceScene(t, twoResources)
	backend := collect(t)
	url := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")
	ctx := context.Background()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	s.tfbraid(ctx, exitOK, "plan", "-base", "main", "-head", "pr")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", url)
	t.Setenv("OTEL_SDK_DISABLED", "true")
	s.tfbraid(ctx, exitOK, "plan", "-base", "main", "-head", "pr")
	s.tfbraid(ctx, exitOK, "apply", "-base", "main", "-head", "pr", "-auto-approve")
	if n := len(backend.Requests()); n != 0 {
		t.Errorf("%d requests", n)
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
			if n := strings.Count(s.stderr.String(), "the trace was not sent whole: 0 of 1 batches"); n != 1 {
				t.Errorf("%d lines:\n%s", n, s.stderr.String())
			}
		})
	}
}

func attributeText(spans []collector.Span) string {
	var out strings.Builder
	for _, s := range spans {
		for k, v := range s.Attrs() {
			out.WriteString(k + "=" + v + "\n")
		}
	}
	return out.String()
}

// The commands that need no engine here: a landing, a recover that releases,
// and a rollback of a transaction of which nothing was recorded. Each sends
// the span of the command, and so does a reconcile that fails. The export
// begins when the report is written and the coordinator is closed.
func TestTheTraceOfCommandsWithoutAnEngine(t *testing.T) {
	plainEnvironment(t)
	dir := gitRepository(t, `echo 'resource "terraform_data" "a" {}' > main.tf; git add -A; git commit -q -m base`)
	fakeEngines(t)
	path := filepath.Join(t.TempDir(), "log.db")
	ctx := context.Background()
	store, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = coord.Update(ctx, store, func(reg registry.Registry) (registry.Registry, error) {
		now, opt := time.Now(), registry.DefaultOptions()
		for id, last := range map[string]registry.Status{"LAND": registry.Committed, "LOST": registry.Quarantined, "UNDO": registry.Committed} {
			var err error
			reg, _, err = registry.Reserve(reg, registry.Tx{
				ID: id, Kind: "change", Actor: registry.Actor{Kind: "agent", Name: "test"},
				Claims: []footprint.Claim{{Key: footprint.Addr("terraform_data." + id), Mode: footprint.Write}},
			}, false, now, opt)
			steps := []registry.Status{registry.Applying, registry.Applied, last}
			if last == registry.Quarantined {
				steps = []registry.Status{registry.Applying} // until its lease runs out, below
			}
			for _, to := range steps {
				if err == nil {
					reg, err = registry.Advance(reg, id, 1, to, now, opt)
				}
			}
			if err != nil {
				return reg, err
			}
		}
		return registry.Expire(reg, now.Add(24*time.Hour)), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	store.Close()

	var stdout lockedBuffer
	var stderr lockedBuffer
	// What there was when a request arrived.
	var reported, open bool
	backend := &collector.Collector{Answer: func(w http.ResponseWriter, _ int) {
		reported = strings.Contains(stdout.String(), `"result"`)
		open = isOpen(path)
		io.WriteString(w, "{}")
	}}
	server := httptest.NewServer(backend)
	defer server.Close()
	collect(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", server.URL)

	for _, test := range []struct {
		args   []string
		code   int
		id     string // of the trace, or empty where the report names none
		failed bool
	}{
		{[]string{"land", "LAND", "-skip-outputs"}, exitOK, "LAND", false},
		{[]string{"recover", "LOST", "-release"}, exitOK, "LOST", false},
		{[]string{"rollback", "UNDO"}, 5, "", false},
		{[]string{"reconcile"}, exitError, "", true},
	} {
		stdout.Reset()
		stderr.Reset()
		args := append(test.args, "-dir", dir, "-coordinator", "sqlite:"+path, "-json")
		if code := run(ctx, args, &stdout, &stderr); code != test.code {
			t.Fatalf("%v: exit code %d\n%s%s", args, code, stdout.String(), stderr.String())
		}
		spans := backend.Take()
		if len(spans) != 1 || spans[0].Name != "tfbraid "+test.args[0] {
			t.Fatalf("%v: %+v\n%s", test.args, spans, stderr.String())
		}
		s := spans[0]
		if test.id != "" && s.TraceID != trace.TraceID(test.id) || test.id == "" && s.ParentSpanID != "" || (s.Status.Code == 2) != test.failed {
			t.Errorf("%v: %+v %v", test.args, s, s.Attrs())
		}
		if test.args[0] == "rollback" && (len(s.Links) != 1 || s.Links[0].TraceID != trace.TraceID("UNDO")) {
			t.Errorf("rollback: links %v, %v", s.Links, s.Attrs())
		}
		if !reported || open {
			t.Errorf("%v: when the trace was sent, the report was written: %t, the log was open: %t", test.args, reported, open)
		}
	}
}

// isOpen reports whether this process has the file open, where that can be
// told (Linux).
func isOpen(path string) bool {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return false
	}
	for _, e := range entries {
		if target, err := os.Readlink(filepath.Join("/proc/self/fd", e.Name())); err == nil && target == path {
			return true
		}
	}
	return false
}

type panicsOnWrite struct{}

func (panicsOnWrite) Write([]byte) (int, error) { panic("the command fails") }

// A command that panics sends nothing, and the panic is what it was.
func TestACommandThatPanicsSendsNothing(t *testing.T) {
	plainEnvironment(t)
	backend := collect(t)
	var stderr lockedBuffer
	defer func() {
		if got := recover(); got != "the command fails" {
			t.Errorf("recovered %v", got)
		}
		if n := len(backend.Requests()); n != 0 {
			t.Errorf("%d requests", n)
		}
	}()
	run(context.Background(), []string{"apply", "-base", "main", "-digest", "d", "-auto-approve", "-json"}, panicsOnWrite{}, &stderr)
}

// The trace has the result that the command ends with, also where the report
// of the command cannot be written and another takes its place.
func TestTheTraceHasTheReportThatWasShown(t *testing.T) {
	plainEnvironment(t)
	backend := collect(t)
	traced := trace.New("apply", "v", t.Logf)
	var stdout, stderr bytes.Buffer
	c := newCommand("apply", "apply", &stdout, &stderr)
	c.flags.String("dir", t.TempDir(), "")
	code := c.run(trace.With(context.Background(), traced), []string{"-json"}, 0, func([]string) (report.Report, error) { return unwritable(), nil })
	traced.Finish(code)
	spans := backend.Take()
	if len(spans) != 1 || spans[0].Attrs()["tfbraid.result"] != "error" || spans[0].Attrs()["tfbraid.findings"] != "0" || spans[0].Status.Code != 2 {
		t.Errorf("%+v", spans)
	}
}

// A plan that cannot be made has a span that says so.
func TestAPlanThatFails(t *testing.T) {
	plainEnvironment(t)
	dir := gitRepository(t, `echo 'resource "terraform_data" "a" {}' > main.tf; git add -A; git commit -q -m base`)
	fakeEngines(t)
	backend := collect(t)
	var stdout, stderr lockedBuffer
	if code := run(context.Background(), []string{"plan", "-dir", dir, "-base", "main"}, &stdout, &stderr); code != exitError {
		t.Fatalf("exit code %d\n%s", code, stderr.String())
	}
	if s := stubNamed(t, backend.Take(), "plan"); s.Status.Code != 2 {
		t.Errorf("%+v", s)
	}
}

// A command reads the files of TLS, and one that may not be used is a line of
// its log, no trace, and the same exit code.
func TestAFileOfTLSThatACommandCannotUse(t *testing.T) {
	plainEnvironment(t)
	dir := gitRepository(t, `echo a > a; git add -A; git commit -q -m base`)
	backend := collect(t)
	t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", filepath.Join(t.TempDir(), "none.pem"))
	var stdout, stderr lockedBuffer
	args := []string{"land", "01NONE", "-dir", dir, "-coordinator", "sqlite:" + filepath.Join(t.TempDir(), "log.db")}
	if code := run(context.Background(), args, &stdout, &stderr); code != exitError {
		t.Fatalf("exit code %d\n%s", code, stderr.String())
	}
	if n := strings.Count(stderr.String(), "tfbraid land: warning: no trace is sent: the file of OTEL_EXPORTER_OTLP_CERTIFICATE cannot be read\n"); n != 1 || len(backend.Requests()) != 0 {
		t.Errorf("%d lines, %d requests\n%s", n, len(backend.Requests()), stderr.String())
	}
}

// A repair of reconcile -apply is an apply, with the spans of one.
func TestTheTraceOfARepair(t *testing.T) {
	s := newTraceScene(t, twoResources)
	// The base branch wants a resource that nothing has made.
	s.sh(`git checkout -q main && echo 'resource "terraform_data" "m" {}' > m.tf && git add -A && git commit -q -m unapplied`)
	backend := collect(t)
	s.tfbraid(context.Background(), exitOK, "reconcile", "-apply", "-auto-approve")
	spans := backend.Take()
	root := stubNamed(t, spans, "tfbraid reconcile")
	for _, name := range []string{"plan", "reserve", "apply", "commit"} {
		if sp := stubNamed(t, spans, name); sp.ParentSpanID != root.SpanID || sp.TraceID != root.TraceID {
			t.Errorf("%s: %+v", name, sp)
		}
	}
	if a := stubNamed(t, spans, "resource").Attrs(); a["tfbraid.resource.address"] != "terraform_data.m" || a["tfbraid.resource.action"] != "create" {
		t.Errorf("%v", a)
	}
}

// An apply without an approval is a question: its trace is that of the plan
// that it asks an approval for, with no span of a reservation or of an apply,
// and the apply that is then given the digest links to it.
func TestTheTraceOfAnApplyThatAsksForItsApproval(t *testing.T) {
	s := newTraceScene(t, twoResources)
	backend := collect(t)
	ctx := context.Background()
	asked := s.tfbraid(ctx, 3, "apply", "-base", "main", "-head", "pr")
	spans := backend.Take()
	var names []string
	for _, sp := range spans {
		names = append(names, sp.Name)
	}
	if want := []string{"tfbraid apply", "plan"}; !slices.Equal(names, want) {
		t.Fatalf("spans %q, want %q", names, want)
	}
	root := spans[0]
	if root.TraceID == trace.TraceID(asked.Transaction.ID) || len(root.Links) != 0 || root.Status.Code != 0 ||
		root.Attrs()["tfbraid.result"] != "blocked" || root.Attrs()["tfbraid.exit_code"] != "3" {
		t.Errorf("%+v %v", root, root.Attrs())
	}

	s.tfbraid(ctx, exitOK, "plan", "-base", "main", "-head", "pr")
	if planned := stubNamed(t, backend.Take(), "tfbraid plan"); planned.TraceID != root.TraceID {
		t.Errorf("the plan is in trace %s, the apply that asked in %s", planned.TraceID, root.TraceID)
	}
	s.tfbraid(ctx, exitOK, "apply", "-base", "main", "-head", asked.HeadSHA, "-digest", asked.Transaction.PlanDigest)
	applied := stubNamed(t, backend.Take(), "tfbraid apply")
	if len(applied.Links) != 1 || applied.Links[0].TraceID != root.TraceID || applied.TraceID == root.TraceID {
		t.Errorf("links %v, trace %s", applied.Links, applied.TraceID)
	}
}
