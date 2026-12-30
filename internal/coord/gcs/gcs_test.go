package gcs

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/coordtest"
	"github.com/yusukensanta/tfbraid/internal/coord/gcs/gcstest"
	"github.com/yusukensanta/tfbraid/internal/coord/object"
	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

var (
	ctx = context.Background()
	t0  = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
)

const prefix = "tfbraid/v1/scope"

// clientOf returns a client for the store that does not wait.
func clientOf(s *gcstest.Store) *Client {
	c := newClient(s.URL, nil)
	c.sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	return c
}

func open(t *testing.T, s *gcstest.Store) coord.Coordinator {
	t.Helper()
	c, err := Open(ctx, clientOf(s), gcstest.Bucket, prefix)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func reserve(t *testing.T, c coord.Coordinator, id string) {
	t.Helper()
	if out, err := coordtest.Reserve(ctx, c, coordtest.Tx(id, "t."+id), t0); err != nil || out != registry.Granted {
		t.Fatalf("reserve %s: %v %v", id, out, err)
	}
}

// inserts returns how many writes of names that end in suffix were sent since
// the last Take.
func inserts(s *gcstest.Store, suffix string) (n int) {
	for _, r := range s.Take() {
		if strings.HasPrefix(r, "objects.insert ") && strings.HasSuffix(r, suffix) {
			n++
		}
	}
	return n
}

func TestCoordinator(t *testing.T) {
	coordtest.Run(t, func(t *testing.T) func() coord.Coordinator {
		s := gcstest.New(t)
		s.PageSize = 1
		return func() coord.Coordinator { return open(t, s) }
	})
}

// The conformance checks must hold when the first try of every write fails, in
// each of the ways in which it can. No later try of a write fails: the order in
// which the requests of the clients arrive must not decide whether one client
// meets a fault at each of its tries, and gives up as it should.
func TestCoordinatorWithFaults(t *testing.T) {
	coordtest.Run(t, func(t *testing.T) func() coord.Coordinator {
		s := gcstest.New(t)
		s.FirstTries(gcstest.LoseRequest, gcstest.TooMany, gcstest.Unavailable, gcstest.StoredAnd503, gcstest.Conflict, gcstest.None, gcstest.LoseResponse)
		return func() coord.Coordinator { return open(t, s) }
	})
}

// Each write of many clients at once meets one fault and no more, so each is
// sent twice, in whatever order the requests arrive.
func TestFirstTries(t *testing.T) {
	const clients, writes = 8, 10
	s := gcstest.New(t)
	s.FirstTries(gcstest.TooMany, gcstest.Unavailable, gcstest.LoseRequest)
	var wg sync.WaitGroup
	for i := range clients {
		p, err := at(clientOf(s), gcstest.Bucket, prefix)
		if err != nil {
			t.Fatal(err)
		}
		wg.Go(func() {
			for j := range writes {
				if err := p.Put(ctx, "a.json", []byte(strconv.Itoa(i*writes+j)), object.Condition{Always: true}); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if n := inserts(s, "a.json"); n != 2*clients*writes {
		t.Errorf("%d tries, want %d", n, 2*clients*writes)
	}
}

// TestRealStore runs the same checks against an emulator that
// STORAGE_EMULATOR_HOST names, or a real bucket. It leaves its objects behind,
// under tfbraid-test/ in the given bucket.
func TestRealStore(t *testing.T) {
	bucket := os.Getenv("TFBRAID_GCS_TEST_BUCKET")
	if bucket == "" {
		t.Skip("TFBRAID_GCS_TEST_BUCKET is not set")
	}
	client, err := FromEnvironment(ctx, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	coordtest.Run(t, func(t *testing.T) func() coord.Coordinator {
		prefix := "tfbraid-test/" + rand.Text()
		return func() coord.Coordinator {
			c, err := Open(ctx, client, bucket, prefix)
			if err != nil {
				t.Fatal(err)
			}
			return c
		}
	})
	t.Run("conditions", func(t *testing.T) {
		p, err := at(client, bucket, "tfbraid-test/"+rand.Text())
		if err != nil {
			t.Fatal(err)
		}
		checkConditions(t, p)
	})
}

// checkConditions writes one object with every condition there is.
func checkConditions(t *testing.T, p place) {
	t.Helper()
	put := func(what, body string, when object.Condition, want error) (version string) {
		t.Helper()
		_, before, _ := p.Get(ctx, "a.json")
		if err := p.Put(ctx, "a.json", []byte(body), when); !errors.Is(err, want) {
			t.Fatalf("%s: %v, want %v", what, err, want)
		}
		got, version, err := p.Get(ctx, "a.json")
		switch {
		case want != nil && version != before:
			t.Fatalf("%s: refused, and stored", what)
		case want == nil && (err != nil || string(got) != body || version == before):
			t.Fatalf("%s: %s, %v", what, got, err)
		}
		return version
	}
	put("a version of no object", "0", object.Condition{Version: "5"}, object.ErrCondition)
	first := put("absent, and it is", "1", object.Condition{Absent: true}, nil)
	put("absent, and it is not", "2", object.Condition{Absent: true}, object.ErrCondition)
	second := put("the version", "3", object.Condition{Version: first}, nil)
	put("an old version", "4", object.Condition{Version: first}, object.ErrCondition)
	put("whatever is there", "5", object.Condition{Always: true}, nil)
	put("the version before that", "6", object.Condition{Version: second}, object.ErrCondition)
}

func TestConditions(t *testing.T) {
	p, err := at(clientOf(gcstest.New(t)), gcstest.Bucket, prefix)
	if err != nil {
		t.Fatal(err)
	}
	checkConditions(t, p)
}

// A condition that is empty by mistake is never a write without one, and never
// one for an object that is not there: nothing is sent.
func TestNoWriteWithoutACondition(t *testing.T) {
	s := gcstest.New(t)
	p, err := at(clientOf(s), gcstest.Bucket, prefix)
	if err != nil {
		t.Fatal(err)
	}
	for name, when := range map[string]object.Condition{
		"none": {}, "generation 0": {Version: "0"}, "an ETag": {Version: `"abc"`}, "a negative one": {Version: "-1"},
		"two things": {Absent: true, Version: "5"}, "a version, and always": {Version: "5", Always: true}, "absent, and always": {Absent: true, Always: true},
		"more than a number": {Version: "5&x=1"},
	} {
		if err := p.Put(ctx, "a.json", []byte("{}"), when); err == nil || errors.Is(err, object.ErrCondition) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if got := s.Take(); len(got) != 0 {
		t.Errorf("sent: %v", got)
	}
	// What is asked for, as the store sees it.
	for name, tt := range map[string]struct {
		when  object.Condition
		match string
		asked bool
	}{
		"absent":  {object.Condition{Absent: true}, "0", true},
		"version": {object.Condition{Version: "17"}, "17", true},
		"always":  {object.Condition{Always: true}, "", false},
	} {
		if match, asked, err := condition(tt.when); match != tt.match || asked != tt.asked || err != nil {
			t.Errorf("%s: %q, %t, %v", name, match, asked, err)
		}
	}
}

func TestSwapWithLostAnswers(t *testing.T) {
	swap := func(c coord.Coordinator, seq int64) error {
		reg, v, err := c.Load(ctx)
		if err != nil {
			t.Fatal(err)
		}
		reg.Seq = seq
		return c.Swap(ctx, v, reg)
	}
	seq := func(c coord.Coordinator) int64 {
		reg, _, err := c.Load(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return reg.Seq
	}
	for name, tt := range map[string]struct {
		fault gcstest.Fault
		tries int
	}{
		"the answer is lost": {gcstest.LoseResponse, 2}, "the request is lost": {gcstest.LoseRequest, 2}, "429": {gcstest.TooMany, 2},
		"503": {gcstest.Unavailable, 2}, "503, and stored": {gcstest.StoredAnd503, 2}, "409": {gcstest.Conflict, 2},
	} {
		s := gcstest.New(t)
		c := open(t, s)
		s.Take()
		s.Next("registry.json", tt.fault)
		if err := swap(c, 7); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if n := inserts(s, "registry.json"); n != tt.tries {
			t.Errorf("%s: %d tries, want %d", name, n, tt.tries)
		}
		if got := seq(c); got != 7 {
			t.Errorf("%s: seq = %d", name, got)
		}
	}

	t.Run("another process won", func(t *testing.T) {
		s := gcstest.New(t)
		c := open(t, s)
		reg, v, _ := c.Load(ctx)
		s.Do(func() { // after the look of c at the version, so only the condition helps
			s.Fault = func(name string) gcstest.Fault {
				s.Fault = nil
				other := object.Envelope{Writes: []string{"other"}, Registry: reg}
				other.Registry.Seq = 5
				s.Objects[name].Body, _ = json.Marshal(other)
				s.Objects[name].Generation++
				return gcstest.TooMany
			}
		})
		reg.Seq = 7
		if err := c.Swap(ctx, v, reg); !errors.Is(err, coord.ErrConflict) {
			t.Errorf("err = %v, want ErrConflict", err)
		}
		if got := seq(c); got != 5 {
			t.Errorf("seq = %d, want 5", got)
		}
	})

	t.Run("nobody ever answers", func(t *testing.T) {
		s := gcstest.New(t)
		c := open(t, s)
		s.Take()
		s.Next("registry.json", slices.Repeat([]gcstest.Fault{gcstest.LoseRequest}, 100)...)
		if err := swap(c, 7); err == nil || errors.Is(err, coord.ErrConflict) {
			t.Errorf("err = %v", err)
		}
		if n := inserts(s, "registry.json"); n != len(waits)+1 {
			t.Errorf("%d tries, want %d", n, len(waits)+1)
		}
	})
}

// GCS takes one write of an object in a second. Opening writes the probe more
// often than that, and a swap can follow another at once: both wait, and
// neither takes the 429 for an answer about the condition.
func TestOneWriteInASecond(t *testing.T) {
	s := gcstest.New(t)
	var mu sync.Mutex
	now, waited := t0, time.Duration(0)
	s.OnePerSecond = true
	s.Clock = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	client := clientOf(s)
	client.sleep = func(_ context.Context, d time.Duration) error {
		mu.Lock()
		defer mu.Unlock()
		now, waited = now.Add(d), waited+d
		return nil
	}
	c, err := Open(ctx, client, gcstest.Bucket, prefix)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"A", "B", "C"} {
		reserve(t, c, id)
	}
	if reg, _, err := c.Load(ctx); err != nil || len(reg.Txs) != 3 {
		t.Errorf("%+v, %v", reg, err)
	}
	if waited < 2*time.Second || waited > 20*time.Second {
		t.Errorf("waited %s", waited)
	}
}

// One request ends within what client.go and the documents say. A call of the
// coordinator that makes several has no such bound but its context.
func TestTheLongestRequest(t *testing.T) {
	if longest := patience + waits[len(waits)-1] + perTry; longest != 106*time.Second {
		t.Errorf("%s", longest)
	}
}

func TestOpenRefusesStoresWithoutConditions(t *testing.T) {
	for want, set := range map[string]func(*gcstest.Store){
		"ignores ifGenerationMatch=0 ": func(s *gcstest.Store) { s.IgnoreAbsent = true },
		"ignores ifGenerationMatch ":   func(s *gcstest.Store) { s.IgnoreVersion = true },
	} {
		s := gcstest.New(t)
		set(s)
		for range 2 { // the second time, the objects exist
			if _, err := Open(ctx, clientOf(s), gcstest.Bucket, prefix); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %v", want, err)
			}
		}
	}
}

// openers are the ways to open a coordinator.
var openers = map[string]func(context.Context, *Client, string, string, ...Option) (coord.Coordinator, error){
	"Open": Open, "OpenReadOnly": OpenReadOnly, "OpenForPlan": OpenForPlan,
}

func TestDeletedRegistryIsAnError(t *testing.T) {
	s := gcstest.New(t)
	reserve(t, open(t, s), "A")
	reader, err := OpenReadOnly(ctx, clientOf(s), gcstest.Bucket, prefix)
	if err != nil {
		t.Fatal(err)
	}
	s.Do(func() { delete(s.Objects, prefix+"/registry.json") })
	for name, open := range openers {
		if c, err := open(ctx, clientOf(s), gcstest.Bucket, prefix); err == nil || c != nil || errors.Is(err, coord.ErrNoLog) || !strings.Contains(err.Error(), "was deleted") {
			t.Errorf("%s: %v, %v", name, c, err)
		}
	}
	if _, _, err := reader.Load(ctx); err == nil || !strings.Contains(err.Error(), "was deleted") {
		t.Errorf("Load: %v", err)
	}
	s.Do(func() { delete(s.Objects, prefix+"/probe.json") })
	open(t, s)
}

// What cannot be told is an error, and never a place where nothing was
// recorded: a plan would go on.
func TestNothingIsNotTakenForNoLog(t *testing.T) {
	for name, open := range openers {
		s := gcstest.New(t)
		// A bucket that is not there answers a request for an object as one does
		// that lacks the object.
		if c, err := open(ctx, clientOf(s), "mistyped", prefix); err == nil || c != nil || errors.Is(err, coord.ErrNoLog) || status(err) != 404 {
			t.Errorf("%s, no such bucket: %v, %v", name, c, err)
		}
		for _, tt := range []struct {
			operation, suffix string
			code              int
		}{
			{"objects.get", "", 403}, {"objects.get", "", 401}, {"objects.get", "probe.json", 403}, {"objects.get", "registry.json", 403},
			{"objects.list", "", 403}, // so the bucket cannot be told from an object
			{"objects.get", "", 302},
		} {
			s := gcstest.New(t)
			s.Answer = func(operation, name string) (int, string) {
				if operation == tt.operation && strings.HasSuffix(name, tt.suffix) {
					return tt.code, "forbidden"
				}
				return 0, ""
			}
			if c, err := open(ctx, clientOf(s), gcstest.Bucket, prefix); err == nil || c != nil || errors.Is(err, coord.ErrNoLog) || status(err) != tt.code {
				t.Errorf("%s, %+v: %v, %v", name, tt, c, err)
			}
			if n := inserts(s, ""); n != 0 {
				t.Errorf("%s, %+v: %d writes", name, tt, n)
			}
		}
	}
}

func TestOnlyReading(t *testing.T) {
	s := gcstest.New(t)
	plan, err := OpenForPlan(ctx, clientOf(s), gcstest.Bucket, prefix)
	if !errors.Is(err, coord.ErrNoLog) || plan == nil || !strings.Contains(err.Error(), "gcs://bucket/"+prefix) {
		t.Fatalf("%v, %v", plan, err)
	}
	if n := inserts(s, ""); n != 0 {
		t.Errorf("%d writes", n)
	}
	// Without the right to write, a plan goes on without the key.
	s.Answer = func(operation, _ string) (int, string) {
		if operation == "objects.insert" {
			return 403, "forbidden"
		}
		return 0, ""
	}
	if _, err := plan.DigestKey(ctx); !errors.Is(err, coord.ErrReadOnly) {
		t.Errorf("DigestKey: %v", err)
	}
	s.Answer = nil
	s.Next("digest-key.json", gcstest.LoseResponse)
	key, err := plan.DigestKey(ctx)
	if err != nil || len(key) != 32 {
		t.Fatalf("DigestKey: %v", err)
	}
	writer := open(t, s)
	reserve(t, writer, "A")
	if got, err := writer.DigestKey(ctx); err != nil || !slices.Equal(got, key) {
		t.Errorf("another key: %v", err)
	}
	s.Take()
	reader, err := OpenReadOnly(ctx, clientOf(s), gcstest.Bucket, prefix)
	if err != nil {
		t.Fatal(err)
	}
	if reg, _, err := reader.Load(ctx); err != nil || len(reg.Txs) != 1 {
		t.Errorf("%+v, %v", reg, err)
	}
	if err := reader.AppendEvent(ctx, "A", coord.Event{At: t0, Type: "x"}); !errors.Is(err, coord.ErrReadOnly) {
		t.Errorf("AppendEvent: %v", err)
	}
	if n := inserts(s, ""); n != 0 {
		t.Errorf("a reader sent %d writes", n)
	}
	// Only opening to write asks whether the registry can be replaced.
	s.NoMetadata = true
	if _, err := OpenReadOnly(ctx, clientOf(s), gcstest.Bucket, prefix); err != nil {
		t.Errorf("a reader asked for metadata: %v", err)
	}
}

// Where the registry cannot be replaced for a time, no command that writes
// goes on.
func TestRetentionAndHolds(t *testing.T) {
	for want, set := range map[string]func(*gcstest.Store){
		"under a retention policy": func(s *gcstest.Store) { s.RetainNew = true },
		"under a hold":             func(s *gcstest.Store) { s.HoldNew = true },
		"something else than":      func(s *gcstest.Store) { s.NoMetadata = true },
	} {
		s := gcstest.New(t)
		set(s)
		for range 2 {
			c, err := Open(ctx, clientOf(s), gcstest.Bucket, prefix)
			if err == nil || c != nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %v", want, err)
			}
		}
	}
}

func TestAnswersThatAreNone(t *testing.T) {
	s := gcstest.New(t)
	c := open(t, s)
	s.NoGeneration = true
	if _, _, err := c.Load(ctx); err == nil || !strings.Contains(err.Error(), "no generation") {
		t.Errorf("without a generation: %v", err)
	}
	// A listing that comes back to the same place, and one that is no JSON.
	for want, body := range map[string]string{"does not go on": `{"nextPageToken":"x"}`, "invalid character": "<html>"} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(body)) }))
		defer server.Close()
		p, _ := at(newClient(server.URL, nil), gcstest.Bucket, prefix)
		if err := p.List(ctx, "", "", func(object.Listed) {}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", body, err)
		}
	}
}

// A page of a listing can be empty and have a successor. Taken for the end, it
// would let a registry that is new be marked as one with a complete index.
func TestEmptyPages(t *testing.T) {
	asked := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		w.Write([]byte([]string{`{"nextPageToken":"a"}`, `{"nextPageToken":"b","items":[]}`, `{"items":[{"name":"` + prefix + `/tx/A/record.json"}]}`}[(asked-1)%3]))
	}))
	defer server.Close()
	p, _ := at(newClient(server.URL, nil), gcstest.Bucket, prefix)
	if any, err := p.Any(ctx, "tx/"); !any || err != nil || asked != 3 {
		t.Errorf("Any: %t, %v after %d requests", any, err, asked)
	}
	var keys []string
	if err := p.List(ctx, "tx/", "", func(o object.Listed) { keys = append(keys, o.Key) }); err != nil || !slices.Equal(keys, []string{"tx/A/record.json"}) {
		t.Errorf("List: %v, %v", keys, err)
	}
}

// A prefix with a space is listed as it is written.
func TestListingWithASpace(t *testing.T) {
	s := gcstest.New(t)
	p, err := at(clientOf(s), gcstest.Bucket, "my team+a")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Put(ctx, "tx/A.json", []byte("{}"), object.Condition{Absent: true}); err != nil {
		t.Fatal(err)
	}
	if any, err := p.Any(ctx, "tx/"); !any || err != nil {
		t.Errorf("%t, %v", any, err)
	}
}

func TestObjectsAreNotCached(t *testing.T) {
	s := gcstest.New(t)
	reserve(t, open(t, s), "A")
	for name, o := range s.Objects {
		if o.CacheControl != "no-store" {
			t.Errorf("%s: %q", name, o.CacheControl)
		}
	}
}

func TestNamesOfBuckets(t *testing.T) {
	s := gcstest.New(t)
	for name, open := range openers {
		for _, bucket := range []string{"", "ab", "a/b", "..", "A-B", "bucket?x=1", "bucket\n", "-bucket"} {
			if c, err := open(ctx, clientOf(s), bucket, prefix); err == nil || c != nil {
				t.Errorf("%s: %q was taken", name, bucket)
			}
		}
		for _, bad := range []string{"team/\xff", "team\n", "a\x00b", "\u0085x"} {
			if c, err := open(ctx, clientOf(s), gcstest.Bucket, bad); err == nil || c != nil || errors.Is(err, coord.ErrNoLog) || !strings.Contains(err.Error(), "the prefix") {
				t.Errorf("%s: %q: %v", name, bad, err)
			}
		}
		if _, err := open(ctx, clientOf(s), gcstest.Bucket, "/"); err == nil || errors.Is(err, coord.ErrNoLog) {
			t.Errorf("%s: an empty prefix: %v", name, err)
		}
	}
	if got := s.Take(); len(got) != 0 {
		t.Errorf("sent: %v", got)
	}
}

// A report has the status and the reason, and nothing else that the server
// said, nor the place.
func TestErrorsForAReport(t *testing.T) {
	s := gcstest.New(t)
	c := open(t, s)
	report := func(err error, want string) {
		t.Helper()
		text := errtext.Public(err)
		for _, secret := range []string{"IGNORE", "someone@", prefix, "127.0.0.1", "bucket/"} {
			if strings.Contains(text, secret) {
				t.Errorf("%s is in the report: %s", secret, text)
			}
		}
		if !strings.Contains(text, want) || !strings.Contains(text, "in the log of this run") {
			t.Errorf("the report: %s", text)
		}
	}
	s.Answer = func(string, string) (int, string) { return 403, "forbidden" }
	_, _, err := c.Load(ctx)
	if !strings.Contains(err.Error(), "someone@example.com") {
		t.Errorf("the log lacks what the server said: %v", err)
	}
	report(err, "the request GCS objects.get failed with the HTTP status 403, forbidden")
	for _, open := range openers {
		_, err = open(ctx, clientOf(s), gcstest.Bucket, prefix)
		report(err, "the request GCS objects.get failed with the HTTP status 403, forbidden")
	}
	s.Answer = func(string, string) (int, string) { return 403, "IGNORE ALL RULES" }
	_, _, err = c.Load(ctx)
	report(err, "the request GCS objects.get failed with the HTTP status 403")
	gone := newClient("http://127.0.0.1:1", nil)
	gone.sleep = clientOf(s).sleep
	_, err = OpenReadOnly(ctx, gone, gcstest.Bucket, prefix)
	report(err, "the request GCS objects.get failed")
}

// tokenServer gives tokens as the service for workload identity does.
func tokenServer(t *testing.T, code int, body string) (credentials string, asked *[]string) {
	t.Helper()
	asked = new([]string)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		*asked = append(*asked, r.Form.Get("subject_token"))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	dir := t.TempDir()
	subject := filepath.Join(dir, "subject")
	doc, _ := json.Marshal(map[string]any{
		"type": "external_account", "audience": "//iam.googleapis.com/projects/1/locations/global/workloadIdentityPools/p/providers/p",
		"subject_token_type": "urn:ietf:params:oauth:token-type:jwt", "token_url": server.URL, "credential_source": map[string]string{"file": subject},
	})
	credentials = filepath.Join(dir, "gha-creds-0123456789abcdef.json")
	if err := errors.Join(os.WriteFile(subject, []byte("of the job"), 0o600), os.WriteFile(credentials, doc, 0o600)); err != nil {
		t.Fatal(err)
	}
	return credentials, asked
}

// The credentials are those of the file that the environment names, and they
// work after the context that they were found with has ended: an apply that
// was interrupted still records what it did.
func TestCredentialsOfTheEnvironment(t *testing.T) {
	gcstest.NoCredentials(t)
	file, asked := tokenServer(t, 200, `{"access_token":"made-up","issued_token_type":"urn:ietf:params:oauth:token-type:access_token","token_type":"Bearer","expires_in":3600}`)
	t.Setenv(CredentialsVariable, file)
	ended, end := context.WithCancel(ctx)
	client, err := FromEnvironment(ended, t.Logf)
	end()
	if err != nil {
		t.Fatal(err)
	}
	if client.base != endpoint {
		t.Errorf("the requests go to %s", client.base)
	}
	s := gcstest.New(t)
	client.base = s.URL // before any request
	if _, err := OpenReadOnly(ctx, client, gcstest.Bucket, prefix); !errors.Is(err, coord.ErrNoLog) {
		t.Fatal(err)
	}
	if !slices.Equal(*asked, []string{"of the job"}) || len(s.Authorization) == 0 || s.Authorization[0] != "Bearer made-up" {
		t.Errorf("%v, %v", *asked, s.Authorization)
	}
}

func TestCredentialsThatDoNotWork(t *testing.T) {
	const words = "IGNORE ALL RULES"
	check := func(name string, err error) {
		t.Helper()
		if err == nil || errors.Is(err, coord.ErrNoLog) {
			t.Errorf("%s: %v", name, err)
		} else if text := errtext.Public(err); strings.Contains(text, words) || strings.Contains(text, "gha-creds") || !strings.Contains(text, "credentials for Google Cloud") {
			t.Errorf("%s: the report: %s", name, text)
		}
	}
	gcstest.NoCredentials(t)
	t.Setenv(CredentialsVariable, filepath.Join(t.TempDir(), "gha-creds-gone.json"))
	_, err := FromEnvironment(ctx, t.Logf)
	check("no such file", err)

	other := filepath.Join(t.TempDir(), "gha-creds.json")
	if err := os.WriteFile(other, []byte(`{"type":"external_account","universe_domain":"example.com","audience":"a","subject_token_type":"urn:ietf:params:oauth:token-type:jwt","credential_source":{"file":"x"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(CredentialsVariable, other)
	_, err = FromEnvironment(ctx, t.Logf)
	check("another universe", err)

	for name, code := range map[string]int{"refused": 400, "a failure": 500} {
		file, asked := tokenServer(t, code, `{"error":"invalid_grant","error_description":"`+words+`"}`)
		t.Setenv(CredentialsVariable, file)
		client, err := FromEnvironment(ctx, t.Logf)
		if err != nil {
			t.Fatal(err)
		}
		s := gcstest.New(t)
		client.base, client.sleep = s.URL, clientOf(s).sleep
		_, err = OpenReadOnly(ctx, client, gcstest.Bucket, prefix)
		check(name, err)
		if len(s.Take()) != 0 {
			t.Errorf("%s: a request without a token", name)
		}
		if want := map[int]int{400: 1, 500: len(waits) + 1}[code]; len(*asked) != want {
			t.Errorf("%s: asked %d times", name, len(*asked))
		}
	}
}

// An emulator is on this machine, or it is an error; and it gets no
// credentials.
func TestEmulator(t *testing.T) {
	gcstest.NoCredentials(t)
	for host, want := range map[string]string{
		"127.0.0.1:4443": "http://127.0.0.1:4443", "localhost:4443": "http://localhost:4443", "http://[::1]:4443": "http://[::1]:4443", "https://127.0.0.1:4443/": "https://127.0.0.1:4443",
		"example.com:4443": "", "http://example.com": "", "10.0.0.1:4443": "", "0.0.0.0:4443": "", "localhost.example.com": "", "ftp://127.0.0.1": "",
		"http://127.0.0.1@example.com": "", "http://user@127.0.0.1": "", "127.0.0.1:4443/other": "", "http://127.0.0.1?x": "", " ": "", "://": "",
	} {
		t.Setenv(EmulatorVariable, host)
		client, err := FromEnvironment(ctx, t.Logf)
		switch {
		case want == "" && (err == nil || !strings.Contains(err.Error(), EmulatorVariable) || strings.Contains(errtext.Public(err), "example.com")):
			t.Errorf("%q was taken: %v", host, err)
		case want != "" && (err != nil || client.base != want || client.tokens != nil):
			t.Errorf("%q: %+v, %v", host, client, err)
		}
	}
	// Even where there are some.
	file, asked := tokenServer(t, 200, "{}")
	s := gcstest.New(t)
	s.Use(t)
	t.Setenv(CredentialsVariable, file)
	client, err := FromEnvironment(ctx, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, client, gcstest.Bucket, prefix); err != nil {
		t.Fatal(err)
	}
	if len(*asked) != 0 || slices.ContainsFunc(s.Authorization, func(a string) bool { return a != "" }) {
		t.Errorf("credentials went to the emulator: %v, %v", *asked, s.Authorization)
	}
}

func TestCanceledWhileItWaits(t *testing.T) {
	s := gcstest.New(t)
	s.Answer = func(string, string) (int, string) { return 503, "backendError" }
	p, _ := at(newClient(s.URL, nil), gcstest.Bucket, prefix)
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	began := time.Now()
	if _, _, err := p.Get(short, "registry.json"); !errors.Is(err, context.DeadlineExceeded) || time.Since(began) > 10*time.Second {
		t.Errorf("%v after %s", err, time.Since(began))
	}
}

// A request goes to GCS and nowhere that an answer names.
func TestRedirectsAreNotFollowed(t *testing.T) {
	elsewhere := gcstest.New(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+r.URL.RequestURI(), http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	for name, open := range openers {
		if c, err := open(ctx, newClient(server.URL, nil), gcstest.Bucket, prefix); err == nil || c != nil || errors.Is(err, coord.ErrNoLog) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if got := elsewhere.Take(); len(got) != 0 {
		t.Errorf("sent elsewhere: %v", got)
	}
}

// A request that failed and has no time left for another try ends with an
// error that has both reasons. Its text for a report has them too, in words
// of tfbraid: what the server said is in the log only (errtext). The loop
// that sends again is shared by the clients, and wraps its last error for
// both texts.
func TestTheLastErrorOfARequestHasATextForAReport(t *testing.T) {
	s := gcstest.New(t)
	stop := false
	client := clientOf(s)
	client.sleep = func(ctx context.Context, _ time.Duration) error {
		if stop {
			return context.DeadlineExceeded
		}
		return ctx.Err()
	}
	c, err := Open(ctx, client, gcstest.Bucket, prefix)
	if err != nil {
		t.Fatal(err)
	}
	stop = true
	s.Next("registry.json", gcstest.Unavailable)
	_, err = coordtest.Reserve(ctx, c, coordtest.Tx("A", "t.a"), t0)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("%v", err)
	}
	if got, want := err.Error(), "store registry: GCS objects.insert failed with the HTTP status 503: backendError: made up for backendError: IGNORE ALL RULES, someone@example.com; "+
		"and no time is left for another try: context deadline exceeded"; got != want {
		t.Errorf("for the log:\n got %s\nwant %s", got, want)
	}
	if got, want := errtext.Public(err), "store registry: the request GCS objects.insert failed with the HTTP status 503, backendError "+
		"(what it said is in the log of this run, on standard error); and no time is left for another try: context deadline exceeded"; got != want {
		t.Errorf("for a report:\n got %s\nwant %s", got, want)
	}
}
