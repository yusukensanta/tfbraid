package azblob

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/azblob/azblobtest"
	"github.com/yusukensanta/tfbraid/internal/coord/coordtest"
	"github.com/yusukensanta/tfbraid/internal/coord/object"
	"github.com/yusukensanta/tfbraid/internal/coord/tokens"
	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

var (
	ctx = context.Background()
	t0  = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	at  = Address{azblobtest.Account, azblobtest.Container, "tfbraid/v1/scope/"}
)

// fixed is a token that does not end.
func fixed() *tokens.Cache {
	return &tokens.Cache{Stuck: time.Minute, Fetch: func() (tokens.Token, error) { return tokens.Token{Header: "Bearer made-up"}, nil }}
}

func noWait(ctx context.Context, _ time.Duration) error { return ctx.Err() }

// clientOf returns a client for the store that does not wait.
func clientOf(t *testing.T, s *azblobtest.Store) *Client {
	t.Helper()
	s.Trust(t)
	c := newClient(s.URL+"/"+azblobtest.Account, at, fixed())
	c.sleep = noWait
	return c
}

func open(t *testing.T, s *azblobtest.Store) coord.Coordinator {
	t.Helper()
	c, err := Open(ctx, clientOf(t, s))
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

// puts returns how many writes of names that end in suffix were sent since the
// last Take.
func puts(s *azblobtest.Store, suffix string) (n int) {
	for _, r := range s.Take() {
		if strings.HasPrefix(r, "Put Blob ") && strings.HasSuffix(r, suffix) {
			n++
		}
	}
	return n
}

func TestCoordinator(t *testing.T) {
	coordtest.Run(t, func(t *testing.T) func() coord.Coordinator {
		s := azblobtest.New(t)
		s.PageSize, s.EmptyPages = 1, true
		return func() coord.Coordinator { return open(t, s) }
	})
}

// The conformance checks must hold when the first try of every write fails, in
// each of the ways in which it can. No later try of a write fails: the order in
// which the requests of the clients arrive must not decide whether one client
// meets a fault at each of its tries, and gives up as it should.
func TestCoordinatorWithFaults(t *testing.T) {
	coordtest.Run(t, func(t *testing.T) func() coord.Coordinator {
		s := azblobtest.New(t)
		s.FirstTries(azblobtest.LoseRequest, azblobtest.TooMany, azblobtest.Busy, azblobtest.StoredAnd500, azblobtest.None, azblobtest.LoseResponse)
		return func() coord.Coordinator { return open(t, s) }
	})
}

// Each write of many clients at once meets one fault and no more, so each is
// sent twice, in whatever order the requests arrive.
func TestFirstTries(t *testing.T) {
	const clients, writes = 8, 10
	s := azblobtest.New(t)
	s.FirstTries(azblobtest.TooMany, azblobtest.Busy, azblobtest.LoseRequest)
	var wg sync.WaitGroup
	for i := range clients {
		c := clientOf(t, s)
		wg.Go(func() {
			for j := range writes {
				if err := c.Put(ctx, "a.json", []byte(strconv.Itoa(i*writes+j)), object.Condition{Always: true}); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if n := puts(s, "a.json"); n != 2*clients*writes {
		t.Errorf("%d tries, want %d", n, 2*clients*writes)
	}
}

// TestRealStore runs the same checks against the emulator that EmulatorVariable
// names, or a real container, with the credentials of the environment. It
// leaves its objects behind, under tfbraid-test/. TFBRAID_AZBLOB_TEST_CONTAINER
// is account/container. In an emulator, the test creates the container.
func TestRealStore(t *testing.T) {
	where := os.Getenv("TFBRAID_AZBLOB_TEST_CONTAINER")
	if where == "" {
		t.Skip("TFBRAID_AZBLOB_TEST_CONTAINER is not set")
	}
	client := func(t *testing.T) *Client {
		t.Helper()
		at, err := Parse(where + "/tfbraid-test/" + rand.Text())
		if err != nil {
			t.Fatal(err)
		}
		c, err := FromEnvironment(at, t.Logf)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	if os.Getenv(EmulatorVariable) != "" {
		_, err := client(t).do(ctx, request{operation: "Create Container", method: http.MethodPut, query: url.Values{"restype": {"container"}}})
		if err != nil && !is(err, 409, "ContainerAlreadyExists") {
			t.Fatal(err)
		}
	}
	coordtest.Run(t, func(t *testing.T) func() coord.Coordinator {
		client := client(t)
		return func() coord.Coordinator {
			c, err := Open(ctx, client)
			if err != nil {
				t.Fatal(err)
			}
			return c
		}
	})
	t.Run("conditions", func(t *testing.T) { checkConditions(t, client(t)) })
	t.Run("a listing from a key on", func(t *testing.T) { checkListing(t, client(t)) })
}

// checkConditions writes one object with every condition there is.
func checkConditions(t *testing.T, c *Client) {
	t.Helper()
	put := func(what, body string, when object.Condition, want error) (version string) {
		t.Helper()
		_, before, _ := c.Get(ctx, "a.json")
		if err := c.Put(ctx, "a.json", []byte(body), when); !errors.Is(err, want) {
			t.Fatalf("%s: %v, want %v", what, err, want)
		}
		got, version, err := c.Get(ctx, "a.json")
		switch {
		case want != nil && version != before:
			t.Fatalf("%s: refused, and stored", what)
		case want == nil && (err != nil || string(got) != body || version == before):
			t.Fatalf("%s: %s, %v", what, got, err)
		}
		return version
	}
	never := object.Condition{Version: c.About().Never}
	put("a version of no object", "0", never, object.ErrCondition)
	first := put("absent, and it is", "1", object.Condition{Absent: true}, nil)
	put("absent, and it is not", "2", object.Condition{Absent: true}, object.ErrCondition)
	put("a version that no object has", "2", never, object.ErrCondition)
	second := put("the version", "3", object.Condition{Version: first}, nil)
	put("an old version", "4", object.Condition{Version: first}, object.ErrCondition)
	put("whatever is there", "5", object.Condition{Always: true}, nil)
	put("the same content again, with a version of its own", "5", object.Condition{Always: true}, nil)
	put("the version before that", "6", object.Condition{Version: second}, object.ErrCondition)
}

// checkListing lists from a key on, which only saves time: package object
// passes over what comes before it.
func checkListing(t *testing.T, c *Client) {
	t.Helper()
	for _, key := range []string{"l/a.json", "l/b.json", "l/c.json"} {
		if err := c.Put(ctx, key, []byte("{}"), object.Condition{Always: true}); err != nil {
			t.Fatal(err)
		}
	}
	var keys []string
	err := c.List(ctx, "l/", "l/b.json", func(o object.Listed) {
		if keys = append(keys, o.Key); o.Modified == nil || time.Since(*o.Modified).Abs() > time.Hour {
			t.Errorf("%s: written at %v", o.Key, o.Modified)
		}
	})
	if err != nil || !slices.Equal(keys, []string{"l/b.json", "l/c.json"}) {
		t.Errorf("%v, %v", keys, err)
	}
}

func TestConditions(t *testing.T) { checkConditions(t, clientOf(t, azblobtest.New(t))) }
func TestListing(t *testing.T)    { checkListing(t, clientOf(t, azblobtest.New(t))) }

// A condition that is empty by mistake is never a write without one, and an
// asterisk is no version: it is true for whatever is there.
func TestNoWriteWithoutACondition(t *testing.T) {
	s := azblobtest.New(t)
	c := clientOf(t, s)
	for name, when := range map[string]object.Condition{
		"none": {}, "an asterisk": {Version: "*"}, "without quotes": {Version: "0x8D"}, "a weak one": {Version: `W/"0x8D"`}, "two": {Version: `"0x8D", "0x8E"`},
		"two things": {Absent: true, Version: `"0x8D"`}, "a version, and always": {Version: `"0x8D"`, Always: true}, "absent, and always": {Absent: true, Always: true},
	} {
		if err := c.Put(ctx, "a.json", []byte("{}"), when); err == nil || errors.Is(err, object.ErrCondition) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if got := s.Take(); len(got) != 0 {
		t.Errorf("sent: %v", got)
	}
}

// The table of ADR 0013: what a refused write means, by its status and code.
func TestRefusedWrites(t *testing.T) {
	absent, version, always := object.Condition{Absent: true}, object.Condition{Version: `"0x8D"`}, object.Condition{Always: true}
	const once, more = 1, 7
	for _, tt := range []struct {
		status int
		code   string
		when   object.Condition
		false  bool // the condition is
		tries  int
	}{
		{409, "BlobAlreadyExists", absent, true, once},
		{412, "BlobAlreadyExists", absent, true, once},
		{412, "ConditionNotMet", absent, true, once},
		{412, "ConditionNotMet", version, true, once},
		{404, "BlobNotFound", version, true, once},
		// Who may add blobs and not replace them.
		{403, "UnauthorizedBlobOverwrite", absent, true, once},
		{403, "UnauthorizedBlobOverwrite", version, false, once},
		{403, "UnauthorizedBlobOverwrite", always, false, once},
		// The status is the same, and the condition has nothing to do with it. A
		// lease can end soon.
		{412, "LeaseIdMissing", version, false, more},
		{412, "LeaseIdMissing", absent, false, more},
		{412, "LeaseIdMissing", always, false, more},
		{412, "", version, false, once},
		{412, "", absent, false, once},
		{412, "SomethingNew", version, false, once},
		{409, "BlobImmutableDueToPolicy", version, false, once},
		{409, "BlobImmutableDueToPolicy", absent, false, once},
		{409, "ContainerBeingDeleted", absent, false, once},
		{409, "BlobAlreadyExists", version, false, once},
		{409, "", absent, false, once},
		{404, "ContainerNotFound", version, false, once},
		{404, "BlobNotFound", absent, false, once},
		{412, "ConditionNotMet", always, false, once},
		{400, "InvalidHeaderValue", version, false, once},
		{403, "AuthorizationPermissionMismatch", version, false, once},
		{302, "", version, false, once},
		// These can pass.
		{408, "", version, false, more}, {429, "", version, false, more}, {500, "OperationTimedOut", version, false, more},
		{502, "", version, false, more}, {503, "ServerBusy", version, false, more}, {504, "", version, false, more},
	} {
		s := azblobtest.New(t)
		s.Answer = func(string, string) (int, string) { return tt.status, tt.code }
		err := clientOf(t, s).Put(ctx, "a.json", []byte("{}"), tt.when)
		if err == nil || errors.Is(err, object.ErrCondition) != tt.false || errors.Is(err, object.ErrMissing) || errors.Is(err, object.ErrBusy) || errors.Is(err, object.ErrDenied) != (tt.status == 403) {
			t.Errorf("%d %s, %+v: %v", tt.status, tt.code, tt.when, err)
		}
		if n := puts(s, ""); n != tt.tries {
			t.Errorf("%d %s: sent %d times, want %d", tt.status, tt.code, n, tt.tries)
		}
	}
}

// Somebody has a lease on an object. The renewal of the lease of a transaction
// reads the object after a condition that is false, and tries again: it would
// go on for ever.
func TestLeasedBlob(t *testing.T) {
	s := azblobtest.New(t)
	c := open(t, s)
	reserve(t, c, "A")
	reg, _, err := c.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	until := reg.Txs[0].LeaseUntil
	if err := c.Heartbeat(ctx, "A", reg.Txs[0].Epoch, until.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	s.Do(func() {
		for _, o := range s.Objects {
			o.Leased = true
		}
	})
	short, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	s.Take()
	if err := c.Heartbeat(short, "A", reg.Txs[0].Epoch, until.Add(time.Hour)); err == nil || short.Err() != nil || !strings.Contains(err.Error(), "LeaseIdMissing") {
		t.Errorf("Heartbeat: %v", err)
	}
	if n := puts(s, ""); n != len(waits)+1 {
		t.Errorf("%d writes", n)
	}
	_, err = coordtest.Reserve(short, c, coordtest.Tx("B", "t.B"), t0)
	if err == nil || errors.Is(err, coord.ErrConflict) || !strings.Contains(errtext.Public(err), "somebody holds a lease on registry.json") || !strings.Contains(errtext.Public(err), "a backup or another tool") {
		t.Errorf("Reserve: %v", err)
	}
	// What an apply does while its journal cannot be written is for package tx.
	if err := c.AppendEvent(short, "A", coord.Event{At: t0, Type: "x"}); err != nil {
		t.Errorf("a new object: %v", err)
	}
	// The next command that writes says it at once; one that reads goes on.
	if _, err := Open(ctx, clientOf(t, s)); err == nil || !strings.Contains(errtext.Public(err), "somebody holds a lease on registry.json") {
		t.Errorf("Open: %v", err)
	}
	if _, err := OpenReadOnly(ctx, clientOf(t, s)); err != nil {
		t.Errorf("OpenReadOnly: %v", err)
	}
}

// A lease that ends while the write is sent again costs time and nothing else,
// also where an answer was lost before.
func TestLeaseThatEnds(t *testing.T) {
	s := azblobtest.New(t)
	c := open(t, s)
	reserve(t, c, "A")
	lease := func(on bool) {
		s.Do(func() { s.Objects[at.Prefix+"registry.json"].Leased = on })
	}
	tries := 0
	client := clientOf(t, s)
	client.sleep = func(context.Context, time.Duration) error {
		if tries++; tries == 3 {
			lease(false)
		}
		return nil
	}
	c, err := Open(ctx, client)
	if err != nil {
		t.Fatal(err)
	}
	lease(true)
	reserve(t, c, "B")
	if reg, _, err := c.Load(ctx); err != nil || len(reg.Txs) != 2 || tries != 3 {
		t.Errorf("%+v, %v after %d waits", reg, err, tries)
	}
	// Stored, the answer lost, leased, and free again.
	tries = 1
	client.sleep = func(context.Context, time.Duration) error { tries++; lease(tries == 2); return nil }
	s.Next("registry.json", azblobtest.LoseResponse)
	reserve(t, c, "C")
	if reg, _, err := c.Load(ctx); err != nil || len(reg.Txs) != 3 {
		t.Errorf("%+v, %v", reg, err)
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
	for name, fault := range map[string]azblobtest.Fault{
		"the answer is lost": azblobtest.LoseResponse, "the request is lost": azblobtest.LoseRequest,
		"429": azblobtest.TooMany, "503": azblobtest.Busy, "500, and stored": azblobtest.StoredAnd500,
	} {
		s := azblobtest.New(t)
		c := open(t, s)
		s.Take()
		s.Next("registry.json", fault)
		if err := swap(c, 7); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if n := puts(s, "registry.json"); n != 2 {
			t.Errorf("%s: %d tries", name, n)
		}
		if got := seq(c); got != 7 {
			t.Errorf("%s: seq = %d", name, got)
		}
	}

	t.Run("another process won", func(t *testing.T) {
		s := azblobtest.New(t)
		c := open(t, s)
		reg, v, _ := c.Load(ctx)
		s.Do(func() { // after the look of c at the version, so only the condition helps
			s.Fault = func(name string) azblobtest.Fault {
				s.Fault = nil
				other := object.Envelope{Writes: []string{"other"}, Registry: reg}
				other.Registry.Seq = 5
				s.Objects[name].Body, _ = json.Marshal(other)
				s.Objects[name].ETag = `"0xFFFF"`
				return azblobtest.Busy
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
		s := azblobtest.New(t)
		c := open(t, s)
		s.Take()
		s.Next("registry.json", slices.Repeat([]azblobtest.Fault{azblobtest.LoseRequest}, 100)...)
		if err := swap(c, 7); err == nil || errors.Is(err, coord.ErrConflict) {
			t.Errorf("err = %v", err)
		}
		if n := puts(s, "registry.json"); n != len(waits)+1 {
			t.Errorf("%d tries, want %d", n, len(waits)+1)
		}
	})
}

// A create whose answer was lost is sent again and gets 409, because the first
// one arrived. The object says whose it is.
func TestCreateWithALostAnswer(t *testing.T) {
	event := func(typ string) coord.Event { return coord.Event{At: t0, Type: typ} }
	types := func(c coord.Coordinator) (out []string) {
		t.Helper()
		events, err := c.Events(ctx, "A")
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range events {
			out = append(out, e.Type)
		}
		return out
	}
	s := azblobtest.New(t)
	c := open(t, s)
	reserve(t, c, "A")
	s.Take()
	s.Next("/events/00000001.json", azblobtest.LoseResponse)
	if err := c.AppendEvent(ctx, "A", event("mine")); err != nil {
		t.Fatal(err)
	}
	if n := puts(s, "/events/00000001.json"); n != 2 {
		t.Errorf("%d tries: the test proves nothing", n)
	}
	if got := types(c); !slices.Equal(got, []string{"mine"}) {
		t.Errorf("it is there twice, or not at all: %v", got)
	}

	// The same, and the object that is there is of another process.
	other := open(t, s)
	if err := other.AppendEvent(ctx, "A", event("other")); err != nil {
		t.Fatal(err)
	}
	s.Take()
	s.Next("/events/00000002.json", azblobtest.LoseRequest)
	if err := c.AppendEvent(ctx, "A", event("mine again")); err != nil {
		t.Fatal(err)
	}
	if got := types(c); !slices.Equal(got, []string{"mine", "other", "mine again"}) {
		t.Errorf("%v", got)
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
	for want, set := range map[string]func(*azblobtest.Store){
		"ignores If-None-Match ": func(s *azblobtest.Store) { s.IgnoreAbsent = true },
		"ignores If-Match ":      func(s *azblobtest.Store) { s.IgnoreVersion = true },
	} {
		s := azblobtest.New(t)
		set(s)
		for range 2 { // the second time, the objects exist
			if _, err := Open(ctx, clientOf(t, s)); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %v", want, err)
			}
		}
	}
}

// A 400 for the version that no blob has says that its form was wrong, and
// nothing of whether conditions are looked at.
func TestARefusedFormShowsNoCondition(t *testing.T) {
	s := azblobtest.New(t)
	s.NoSuchETag = true
	if c, err := Open(ctx, clientOf(t, s)); c != nil || !is(err, 400, "InvalidHeaderValue") {
		t.Errorf("%v", err)
	}
	if never := clientOf(t, s).About().Never; !etag.MatchString(never) || len(never) != len(`"0x8DE000000000000"`) || never >= `"0x8DE000000000000"` {
		t.Errorf("%s has not the form of an ETag, or can be one", never)
	}
}

// openers are the ways to open a coordinator.
var openers = map[string]func(context.Context, *Client, ...Option) (coord.Coordinator, error){
	"Open": Open, "OpenReadOnly": OpenReadOnly, "OpenForPlan": OpenForPlan,
}

func TestDeletedRegistryIsAnError(t *testing.T) {
	s := azblobtest.New(t)
	reserve(t, open(t, s), "A")
	reader, err := OpenReadOnly(ctx, clientOf(t, s))
	if err != nil {
		t.Fatal(err)
	}
	s.Do(func() { delete(s.Objects, at.Prefix+"registry.json") })
	for name, open := range openers {
		if c, err := open(ctx, clientOf(t, s)); err == nil || c != nil || errors.Is(err, coord.ErrNoLog) || !strings.Contains(err.Error(), "was deleted") {
			t.Errorf("%s: %v, %v", name, c, err)
		}
	}
	if _, _, err := reader.Load(ctx); err == nil || !strings.Contains(err.Error(), "was deleted") {
		t.Errorf("Load: %v", err)
	}
	s.Do(func() { delete(s.Objects, at.Prefix+"probe.json") })
	open(t, s)
}

// What cannot be told is an error, and never a place where nothing was
// recorded: a plan would go on.
func TestNothingIsNotTakenForNoLog(t *testing.T) {
	for name, open := range openers {
		s := azblobtest.New(t)
		mistyped := clientOf(t, s)
		mistyped.Container = "mistyped"
		if c, err := open(ctx, mistyped); err == nil || c != nil || errors.Is(err, coord.ErrNoLog) || !is(err, 404, "ContainerNotFound") {
			t.Errorf("%s, no such container: %v, %v", name, c, err)
		}
		for _, tt := range []struct {
			suffix string
			status int
			code   string
		}{
			{"", 403, "AuthorizationPermissionMismatch"}, {"", 401, "InvalidAuthenticationInfo"}, {"probe.json", 403, "AuthorizationFailure"}, {"registry.json", 403, "AuthorizationFailure"},
			{"", 404, ""}, {"", 404, "ResourceNotFound"}, {"", 302, ""}, {"", 409, "BlobArchived"},
		} {
			s := azblobtest.New(t)
			s.Answer = func(operation, name string) (int, string) {
				if operation == "Get Blob" && strings.HasSuffix(name, tt.suffix) {
					return tt.status, tt.code
				}
				return 0, ""
			}
			if c, err := open(ctx, clientOf(t, s)); err == nil || c != nil || errors.Is(err, coord.ErrNoLog) || !is(err, tt.status, tt.code) {
				t.Errorf("%s, %+v: %v, %v", name, tt, c, err)
			}
			if n := puts(s, ""); n != 0 {
				t.Errorf("%s, %+v: %d writes", name, tt, n)
			}
		}
	}
}

func TestOnlyReading(t *testing.T) {
	s := azblobtest.New(t)
	plan, err := OpenForPlan(ctx, clientOf(t, s))
	if !errors.Is(err, coord.ErrNoLog) || plan == nil || !strings.Contains(err.Error(), "azblob://account1/container/tfbraid/v1/scope") {
		t.Fatalf("%v, %v", plan, err)
	}
	if n := puts(s, ""); n != 0 {
		t.Errorf("%d writes", n)
	}
	// Without the right to write, a plan goes on without the key.
	s.Answer = func(operation, _ string) (int, string) {
		if operation == "Put Blob" {
			return 403, "AuthorizationPermissionMismatch"
		}
		return 0, ""
	}
	if _, err := plan.DigestKey(ctx); !errors.Is(err, coord.ErrReadOnly) {
		t.Errorf("DigestKey: %v", err)
	}
	s.Answer = nil
	s.Next("digest-key.json", azblobtest.LoseResponse)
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
	// Only opening to write asks whether a policy keeps something: a role that
	// only reads has no right to ask.
	s.Answer = func(operation, _ string) (int, string) {
		if strings.HasSuffix(operation, "Properties") {
			return 403, "AuthorizationPermissionMismatch"
		}
		return 0, ""
	}
	for name, open := range openers {
		reader, err := open(ctx, clientOf(t, s))
		if name == "Open" {
			if err == nil || !strings.Contains(errtext.Public(err), "Microsoft.Storage/storageAccounts/blobServices/containers/read") {
				t.Errorf("the missing right is not named: %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if reg, _, err := reader.Load(ctx); err != nil || len(reg.Txs) != 1 {
			t.Errorf("%s: %+v, %v", name, reg, err)
		}
		if err := reader.AppendEvent(ctx, "A", coord.Event{At: t0, Type: "x"}); !errors.Is(err, coord.ErrReadOnly) {
			t.Errorf("%s: AppendEvent: %v", name, err)
		}
	}
	if n := puts(s, ""); n != 0 {
		t.Errorf("%d writes", n)
	}
}

// Where the registry cannot be replaced, no command that writes goes on; and
// where the container says so, nothing is written there first.
func TestImmutableStorage(t *testing.T) {
	for _, tt := range []struct {
		want  string
		set   func(*azblobtest.Store)
		empty bool
	}{
		{"the container is under a policy for immutable storage", func(s *azblobtest.Store) { s.Policy = "true" }, true},
		{"the container is under a legal hold", func(s *azblobtest.Store) { s.LegalHold = "true" }, true},
		{"did not say whether a policy", func(s *azblobtest.Store) { s.Policy = "" }, true},
		{"did not say whether a policy", func(s *azblobtest.Store) { s.LegalHold = "" }, true},
		{"registry.json is under a policy for immutable storage", func(s *azblobtest.Store) { s.Objects[at.Prefix+"registry.json"].Retained = true }, false},
		{"registry.json is under a legal hold", func(s *azblobtest.Store) { s.Objects[at.Prefix+"registry.json"].Hold = true }, false},
	} {
		s := azblobtest.New(t)
		if !tt.empty {
			open(t, s)
		}
		s.Do(func() { tt.set(s) })
		s.Take()
		c, err := Open(ctx, clientOf(t, s))
		if err == nil || c != nil || !strings.Contains(errtext.Public(err), tt.want) {
			t.Errorf("%s: %v", tt.want, err)
		}
		if n := puts(s, ""); tt.empty && n != 0 {
			t.Errorf("%s: %d writes", tt.want, n)
		}
	}
}

// at returns a client for a server that answers everything with a body.
func answers(t *testing.T, body func(*http.Request) string) *Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(body(r))) }))
	t.Cleanup(server.Close)
	c := newClient(server.URL, at, fixed())
	c.sleep = noWait
	return c
}

func TestAnswersThatAreNone(t *testing.T) {
	s := azblobtest.New(t)
	c := open(t, s)
	s.NoETag = true
	if _, _, err := c.Load(ctx); err == nil || !strings.Contains(err.Error(), "no ETag") {
		t.Errorf("without an ETag: %v", err)
	}
	// Listings that come back to the same place, or are none, or are cut off.
	for body, want := range map[string]string{
		"<EnumerationResults><Blobs/><NextMarker>x</NextMarker></EnumerationResults>": "does not go on",
		"<html></html>":               "expected element type",
		"<EnumerationResults><Blobs>": "unexpected EOF",
		"":                            "EOF",
	} {
		c := answers(t, func(*http.Request) string { return body })
		if err := c.List(ctx, "", "", func(object.Listed) {}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", body, err)
		}
	}
}

// A plan whose identity may add blobs and not replace them asks for the key
// while another plan makes it.
func TestDigestKeyOfAnother(t *testing.T) {
	s := azblobtest.New(t)
	plan, err := OpenForPlan(ctx, clientOf(t, s))
	if !errors.Is(err, coord.ErrNoLog) {
		t.Fatal(err)
	}
	want := make([]byte, 32)
	want[0] = 7
	s.Answer = func(operation, name string) (int, string) {
		if operation != "Put Blob" {
			return 0, ""
		}
		body, _ := json.Marshal(map[string][]byte{"Key": want})
		s.Objects[name] = &azblobtest.Object{Body: body, ETag: `"0xFF"`}
		return 403, "UnauthorizedBlobOverwrite"
	}
	if key, err := plan.DigestKey(ctx); err != nil || !slices.Equal(key, want) {
		t.Errorf("%v, %v", key, err)
	}
}

// Connections that went silent cost one try, however many there are.
func TestConnectionsThatGoSilent(t *testing.T) {
	s := azblobtest.New(t)
	through := coordtest.NewRelay(t, strings.TrimPrefix(s.URL, "https://"))
	c := clientOf(t, s)
	c.base, c.perTry = "https://"+through.Addr().String()+"/account1", time.Second
	s.Put(at.Prefix+"a.json", []byte("{}"))
	var all sync.WaitGroup
	for range 8 { // so that there are some
		all.Go(func() {
			if _, _, err := c.Get(ctx, "a.json"); err != nil {
				t.Error(err)
			}
		})
	}
	all.Wait()
	had := through.GoSilent()
	began := time.Now()
	if err := c.Put(ctx, "a.json", []byte("[]"), object.Condition{Always: true}); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took < c.perTry || took > 3*c.perTry {
		t.Errorf("it took %s, with %d connections that were silent", took, had)
	}
}

// A page of a listing can be empty and have a successor. Taken for the end, it
// would let a registry that is new be marked as one with a complete index.
func TestEmptyPages(t *testing.T) {
	s := azblobtest.New(t)
	s.PageSize, s.EmptyPages = 1, true
	c := clientOf(t, s)
	s.Put(at.Prefix+"tx/A/record.json", []byte("{}"))
	s.Put(at.Prefix+"tx/B & <b>.json", []byte("{}"))
	if any, err := c.Any(ctx, "tx/"); !any || err != nil {
		t.Errorf("Any: %t, %v", any, err)
	}
	if any, err := c.Any(ctx, "records/"); any || err != nil {
		t.Errorf("Any: %t, %v", any, err)
	}
	s.Do(func() { s.Objects[at.Prefix+"tx/A"] = &azblobtest.Object{Directory: true} })
	var keys []string
	if err := c.List(ctx, "tx/", "", func(o object.Listed) { keys = append(keys, o.Key) }); err != nil || !slices.Equal(keys, []string{"tx/A/record.json", "tx/B & <b>.json"}) {
		t.Errorf("List: %v, %v", keys, err)
	}
}

// Objects are not cached, and no request has a date: the service would compare
// it with its clock.
func TestWhatIsSent(t *testing.T) {
	s := azblobtest.New(t)
	reserve(t, open(t, s), "A")
	for name, o := range s.Objects {
		if o.CacheControl != "no-store" {
			t.Errorf("%s: %q", name, o.CacheControl)
		}
	}
	if slices.ContainsFunc(s.Date, func(d string) bool { return d != "" }) {
		t.Errorf("dates: %v", s.Date)
	}
}

func TestParse(t *testing.T) {
	for where, want := range map[string]Address{
		"account1/container/team/scope":  {"account1", "container", "team/scope/"},
		"account1/con-tainer/team/":      {"account1", "con-tainer", "team/"},
		"account1/container/Größe a%2Fb": {"account1", "container", "Größe a%2Fb/"},
	} {
		if got, err := Parse(where); got != want || err != nil {
			t.Errorf("%s: %+v, %v", where, got, err)
		}
	}
	for where, want := range map[string]string{
		"": "storage account", "ab/container/p": "storage account", "Account/container/p": "storage account", "account1.blob.core.windows.net/container/p": "storage account",
		"user@account1/container/p": "storage account", "../container/p": "storage account", strings.Repeat("a", 25) + "/container/p": "storage account", "account1\n/container/p": "storage account",
		"account1": "of a container", "account1/ab/p": "of a container", "account1/con--tainer/p": "of a container", "account1/-container/p": "of a container", "account1/$root/p": "of a container",
		"account1/" + strings.Repeat("c", 64) + "/p": "of a container",
		"account1/container":                         "no prefix", "account1/container//": "no prefix",
		"account1/container/p?sv=2024&sig=IGNORE": "character", "account1/container/p#x": "character", "account1/container/a\\b": "character", "account1/container/a\n": "character", "account1/container/\xff": "character", "account1/container/a\uffff": "character",
		"account1/container/a//b": "empty or ends with a dot", "account1/container/a/../b": "empty or ends with a dot", "account1/container/a.": "empty or ends with a dot",
		"account1/container/" + strings.Repeat("p", 801): "too long", "account1/container/" + strings.Repeat("p/", 51): "too long",
	} {
		_, err := Parse(where)
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "IGNORE") {
			t.Errorf("%q: %v, want %q", where, err, want)
		}
	}
}

// Names with characters that mean something in an address arrive as they are.
func TestNamesInAddresses(t *testing.T) {
	s := azblobtest.New(t)
	c := clientOf(t, s)
	c.Prefix = "Größe a%2Fb+c&d/"
	reserveIn, err := Open(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	reserve(t, reserveIn, "A")
	if s.Objects["Größe a%2Fb+c&d/registry.json"] == nil {
		t.Errorf("%v", s.Take())
	}
	// A listing that finds nothing is no error, and says that there is no history.
	if any, err := c.Any(ctx, "registry"); !any || err != nil {
		t.Errorf("%t, %v", any, err)
	}
}

// A report has the status and the code, and nothing else that the server said,
// nor the place.
func TestErrorsForAReport(t *testing.T) {
	s := azblobtest.New(t)
	c := open(t, s)
	report := func(err error, want string) {
		t.Helper()
		text := errtext.Public(err)
		for _, secret := range []string{"IGNORE", "someone@", at.Prefix, "127.0.0.1", "account1"} {
			if strings.Contains(text, secret) {
				t.Errorf("%s is in the report: %s", secret, text)
			}
		}
		if !strings.Contains(text, want) || !strings.Contains(text, "in the log of this run") {
			t.Errorf("the report: %s", text)
		}
	}
	s.Answer = func(string, string) (int, string) { return 403, "AuthorizationFailure" }
	_, _, err := c.Load(ctx)
	if !strings.Contains(err.Error(), "someone@example.com") {
		t.Errorf("the log lacks what the server said: %v", err)
	}
	report(err, "the request Azure Blob Storage Get Blob failed with the HTTP status 403, AuthorizationFailure")
	for _, open := range openers {
		_, err = open(ctx, clientOf(t, s))
		report(err, "failed with the HTTP status 403, AuthorizationFailure")
	}
	s.Answer = func(string, string) (int, string) { return 403, "IGNORE ALL RULES" }
	_, _, err = c.Load(ctx)
	report(err, "the request Azure Blob Storage Get Blob failed with the HTTP status 403")
	gone := newClient("http://127.0.0.1:1", at, fixed())
	gone.sleep = noWait
	_, err = OpenReadOnly(ctx, gone)
	report(err, "the request Azure Blob Storage Get Blob failed")
}

func TestCanceledWhileItWaits(t *testing.T) {
	s := azblobtest.New(t)
	s.Answer = func(string, string) (int, string) { return 503, "ServerBusy" }
	c := clientOf(t, s)
	c.sleep = sleep
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	began := time.Now()
	if _, _, err := c.Get(short, "registry.json"); !errors.Is(err, context.DeadlineExceeded) || time.Since(began) > 10*time.Second {
		t.Errorf("%v after %s", err, time.Since(began))
	}
}

// A request goes to Azure and nowhere that an answer names.
func TestRedirectsAreNotFollowed(t *testing.T) {
	elsewhere := azblobtest.New(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+r.URL.RequestURI(), http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	elsewhere.Trust(t)
	for name, open := range openers {
		if c, err := open(ctx, newClient(server.URL+"/account1", at, fixed())); err == nil || c != nil || errors.Is(err, coord.ErrNoLog) {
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
	s := azblobtest.New(t)
	stop := false
	client := clientOf(t, s)
	client.sleep = func(ctx context.Context, _ time.Duration) error {
		if stop {
			return context.DeadlineExceeded
		}
		return ctx.Err()
	}
	c, err := Open(ctx, client)
	if err != nil {
		t.Fatal(err)
	}
	stop = true
	s.Next("registry.json", azblobtest.Busy)
	_, err = coordtest.Reserve(ctx, c, coordtest.Tx("A", "t.a"), t0)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("%v", err)
	}
	if got, want := err.Error(), "store registry: Azure Blob Storage Put Blob failed with the HTTP status 503: ServerBusy: IGNORE ALL RULES, someone@example.com; "+
		"and no time is left for another try: context deadline exceeded"; got != want {
		t.Errorf("for the log:\n got %s\nwant %s", got, want)
	}
	if got, want := errtext.Public(err), "store registry: the request Azure Blob Storage Put Blob failed with the HTTP status 503, ServerBusy "+
		"(what it said is in the log of this run, on standard error); and no time is left for another try: context deadline exceeded"; got != want {
		t.Errorf("for a report:\n got %s\nwant %s", got, want)
	}
}
