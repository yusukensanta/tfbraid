package gcs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/gcs/gcstest"
	"github.com/yusukensanta/tfbraid/internal/coord/object"
)

// identity stands for the servers that credentials are exchanged with: that of
// the identity of a job, the token service, and the one for a service account.
type identity struct {
	*httptest.Server
	mu    sync.Mutex
	cut   map[string]int // how many requests of a path end in a cut connection
	asked map[string]int
	hang  chan struct{} // if not nil, /sts answers when it is closed
}

func newIdentity(t *testing.T) *identity {
	t.Helper()
	i := &identity{cut: map[string]int{}, asked: map[string]int{}}
	i.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i.mu.Lock()
		i.asked[r.URL.Path]++
		cut := i.cut[r.URL.Path] > 0
		if cut {
			i.cut[r.URL.Path]--
		}
		i.mu.Unlock()
		switch {
		case cut:
			panic(http.ErrAbortHandler)
		case r.URL.Path == "/oidc":
			io.WriteString(w, "of the job")
		case r.URL.Path == "/sts":
			if i.hang != nil {
				<-i.hang
			}
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"access_token":"first","issued_token_type":"urn:ietf:params:oauth:token-type:access_token","token_type":"Bearer","expires_in":3600}`)
		case r.URL.Path == "/impersonate":
			fmt.Fprintf(w, `{"accessToken":"second","expireTime":%q}`, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
		}
	}))
	t.Cleanup(i.Close)
	doc, _ := json.Marshal(map[string]any{
		"type": "external_account", "audience": "//iam.googleapis.com/projects/1/locations/global/workloadIdentityPools/p/providers/p",
		"subject_token_type": "urn:ietf:params:oauth:token-type:jwt", "token_url": i.URL + "/sts",
		"service_account_impersonation_url": i.URL + "/impersonate", "credential_source": map[string]string{"url": i.URL + "/oidc"},
	})
	file := filepath.Join(t.TempDir(), "credentials.json")
	if err := os.WriteFile(file, doc, 0o600); err != nil {
		t.Fatal(err)
	}
	gcstest.NoCredentials(t)
	t.Setenv(CredentialsVariable, file)
	return i
}

// clientFor returns the client of the environment for a store.
func clientFor(t *testing.T, s *gcstest.Store) *Client {
	t.Helper()
	client, err := FromEnvironment(ctx, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	client.base, client.sleep = s.URL, clientOf(s).sleep
	return client
}

// An event of an apply is not lost because a connection was cut while a token
// was fetched, at whichever of the servers.
func TestTokenServerThatCutsTheConnection(t *testing.T) {
	for _, path := range []string{"/oidc", "/sts", "/impersonate"} {
		i, s := newIdentity(t), gcstest.New(t)
		client := clientFor(t, s)
		c, err := Open(ctx, client, gcstest.Bucket, prefix)
		if err != nil {
			t.Fatal(err)
		}
		reserve(t, c, "A")
		client.tokens.mu.Lock()
		client.tokens.current = nil // as if it had ended
		client.tokens.mu.Unlock()
		i.mu.Lock()
		// The transport itself sends a GET again on a connection that it had.
		i.cut[path] = 3
		before := i.asked[path]
		i.mu.Unlock()
		if err := c.AppendEvent(ctx, "A", coord.Event{At: t0, Type: "x"}); err != nil {
			t.Errorf("%s: %v", path, err)
		}
		if events, err := c.Events(ctx, "A"); err != nil || len(events) != 1 {
			t.Errorf("%s: %v, %v", path, events, err)
		}
		if i.asked[path]-before != 4 {
			t.Errorf("%s: asked %d times: the test proves nothing", path, i.asked[path]-before)
		}
		if last := s.Authorization[len(s.Authorization)-1]; last != "Bearer second" {
			t.Errorf("%s: %s", path, last)
		}
	}
}

// The server for the metadata of a machine fails for a while, for longer than
// its own library tries.
func TestMetadataServerThatFails(t *testing.T) {
	gcstest.NoCredentials(t)
	var asked, fails atomic.Int32
	fails.Store(6)
	machine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/token") {
			io.WriteString(w, "x")
			return
		}
		if asked.Add(1); fails.Add(-1) >= 0 {
			http.Error(w, "busy", 503)
			return
		}
		io.WriteString(w, `{"access_token":"of-the-machine","token_type":"Bearer","expires_in":3600}`)
	}))
	defer machine.Close()
	t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(machine.URL, "http://"))
	s := gcstest.New(t)
	client := clientFor(t, s)
	if _, err := OpenReadOnly(ctx, client, gcstest.Bucket, prefix); !errors.Is(err, coord.ErrNoLog) {
		t.Fatal(err)
	}
	if asked.Load() < 7 || s.Authorization[0] != "Bearer of-the-machine" {
		t.Errorf("asked %d times, %v", asked.Load(), s.Authorization)
	}
}

// Where a server refuses, or the token of the job is not there, no other try
// is made.
func TestTokensThatAreRefusedForGood(t *testing.T) {
	file, asked := tokenServer(t, 403, `{"error":"status code 503: IGNORE"}`)
	gcstest.NoCredentials(t)
	t.Setenv(CredentialsVariable, file)
	for _, gone := range []bool{false, true} {
		if gone {
			if err := os.Remove(filepath.Join(filepath.Dir(file), "subject")); err != nil {
				t.Fatal(err)
			}
		}
		s := gcstest.New(t)
		client := clientFor(t, s)
		client.sleep = func(context.Context, time.Duration) error { t.Error("another try"); return nil }
		if _, err := OpenReadOnly(ctx, client, gcstest.Bucket, prefix); err == nil || errors.Is(err, coord.ErrNoLog) {
			t.Error(err)
		}
	}
	if len(*asked) != 1 {
		t.Errorf("asked %d times", len(*asked))
	}
}

// A request gives up when its context ends, also while it waits for a token,
// and also if others wait for the same one.
func TestWaitingForATokenEndsWithTheContext(t *testing.T) {
	i, s := newIdentity(t), gcstest.New(t)
	i.hang = make(chan struct{})
	client := clientFor(t, s)
	p, _ := at(client, gcstest.Bucket, prefix)
	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	began := time.Now()
	var all sync.WaitGroup
	for range 5 {
		all.Go(func() {
			if _, _, err := p.Get(short, "registry.json"); !errors.Is(err, context.DeadlineExceeded) {
				t.Error(err)
			}
		})
	}
	all.Wait()
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("it took %s", took)
	}
	// The fetch went on, and its token is there for the next one.
	close(i.hang)
	if token, err := client.tokens.get(ctx); err != nil || token.AccessToken != "second" || i.asked["/sts"] != 1 {
		t.Errorf("%v, %v, %d", token, err, i.asked["/sts"])
	}
}

func TestTokensAreRenewedEarly(t *testing.T) {
	ending := func(name string, in time.Duration) *oauth2.Token {
		return &oauth2.Token{AccessToken: name, Expiry: time.Now().Add(in)}
	}
	answers := make(chan any)
	var fetches atomic.Int32
	tk := &tokens{stuck: time.Hour, current: ending("old", early-time.Second), fetch: func() (*oauth2.Token, error) {
		fetches.Add(1)
		switch a := (<-answers).(type) {
		case error:
			return nil, a
		case *oauth2.Token:
			return a, nil
		}
		return nil, nil
	}}
	is := func(want string) {
		t.Helper()
		if got, err := tk.get(ctx); err != nil || got.AccessToken != want {
			t.Errorf("%v, %v; want %s", got, err, want)
		}
	}
	finish := func(a any) {
		tk.mu.Lock()
		run := tk.running
		tk.mu.Unlock()
		answers <- a
		<-run.done
	}
	is("old") // while the next one is fetched
	is("old")
	finish(errors.New("a server that does not answer"))
	is("old") // and nobody hears of the failure
	if n := fetches.Load(); n != 1 {
		t.Errorf("%d fetches", n)
	}
	tk.running.began = tk.running.began.Add(-2 * between)
	is("old")
	finish(ending("new", time.Hour))
	is("new")
	if n := fetches.Load(); n != 2 {
		t.Errorf("%d fetches", n)
	}
	// One that is about to end is not used: the request waits.
	tk.current = ending("new", late-time.Second)
	go func() { answers <- ending("newer", time.Hour) }()
	is("newer")
	// One that is given with no time left is an error, and not used.
	tk.current = nil
	go func() { answers <- ending("ended", -time.Second) }()
	if _, err := tk.get(ctx); err == nil || !strings.Contains(err.Error(), "clock") {
		t.Error(err)
	}
	// A fetch that hangs is given up for another.
	tk.stuck, tk.current = time.Nanosecond, nil
	short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if _, err := tk.get(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Error(err)
	}
	before := fetches.Load()
	short, cancel = context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	tk.get(short)
	if fetches.Load() == before {
		t.Error("no other fetch was begun")
	}
	answers <- ending("a", time.Hour)
	answers <- ending("b", time.Hour)
}

// relay passes connections on until it goes silent. Then the ones that it has
// stay open and nothing goes through them, as when a machine on the way forgets
// them. New ones work.
type relay struct {
	net.Listener
	mu          sync.Mutex
	silent      []*atomic.Bool
	connections int
}

func newRelay(t *testing.T, to string) *relay {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &relay{Listener: l}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", to)
			if err != nil {
				in.Close()
				return
			}
			t.Cleanup(func() { in.Close(); out.Close() })
			quiet := new(atomic.Bool)
			r.mu.Lock()
			r.silent = append(r.silent, quiet)
			r.connections++
			r.mu.Unlock()
			pass := func(to, from net.Conn) {
				buffer := make([]byte, 32<<10)
				for {
					n, err := from.Read(buffer)
					if err != nil {
						to.Close()
						return
					}
					if !quiet.Load() {
						to.Write(buffer[:n])
					}
				}
			}
			go pass(out, in)
			go pass(in, out)
		}
	}()
	return r
}

func (r *relay) goSilent() (had int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, q := range r.silent {
		q.Store(true)
	}
	return r.connections
}

// Connections that went silent cost one try, however many there are, and not
// all of them. The server offers HTTP/2, as GCS does.
func TestConnectionsThatGoSilent(t *testing.T) {
	s := gcstest.New(t)
	versions := map[int]bool{}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.Do(func() { versions[r.ProtoMajor] = true })
		s.ServeHTTP(w, r)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	through := newRelay(t, server.Listener.Addr().String())
	client := clientOf(s)
	client.base, client.perTry = "https://"+through.Addr().String(), time.Second
	transport := client.http.Transport.(*http.Transport)
	transport.TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	transport.TLSClientConfig.NextProtos = nil
	s.Put(prefix+"/a.json", []byte("{}"))
	p, _ := at(client, gcstest.Bucket, prefix)
	var all sync.WaitGroup
	for range 8 { // so that there are some
		all.Go(func() {
			if _, _, err := p.Get(ctx, "a.json"); err != nil {
				t.Error(err)
			}
		})
	}
	all.Wait()
	had := through.goSilent()
	s.Take()
	began := time.Now()
	if err := p.Put(ctx, "a.json", []byte("[]"), object.Condition{Always: true}); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took < client.perTry || took > 3*client.perTry {
		t.Errorf("it took %s, with %d connections that were silent", took, had)
	}
	if versions[2] || !versions[1] {
		t.Errorf("versions of HTTP: %v", versions)
	}
}

// The tokens go the same way.
func TestTransportOfTokens(t *testing.T) {
	for name, transport := range map[string]*http.Transport{"new": newTransport(), "of the client": newClient("", nil).http.Transport.(*http.Transport)} {
		if p := transport.Protocols; p == nil || p.HTTP2() || !p.HTTP1() || transport.ResponseHeaderTimeout == 0 {
			t.Errorf("%s: %v", name, p)
		}
	}
}

func TestCredentialsFile(t *testing.T) {
	gcstest.NoCredentials(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("APPDATA", filepath.Join(home, ".config"))
	want := filepath.Join(home, ".config", "gcloud", "application_default_credentials.json")
	if got := CredentialsFile(); got != want {
		t.Errorf("%s", got)
	}
	// It is the one that the library reads.
	if err := errors.Join(os.MkdirAll(filepath.Dir(want), 0o700), os.WriteFile(want, []byte(`{"type":"made up"}`), 0o600)); err != nil {
		t.Fatal(err)
	}
	if _, err := FromEnvironment(ctx, t.Logf); err == nil || !strings.Contains(err.Error(), `"made up"`) {
		t.Errorf("%v", err)
	}
	t.Setenv(CredentialsVariable, "x/../y")
	if got := CredentialsFile(); got != "x/../y" {
		t.Errorf("%s", got)
	}
}
