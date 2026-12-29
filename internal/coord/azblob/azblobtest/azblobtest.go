// Package azblobtest has a server for tests that answers the requests of the
// coordinator as Azure Blob Storage does, as far as ADR 0013 says how that is
// known, and fails where a test wants it to.
package azblobtest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/xml"
	"fmt"
	"io"
	"net"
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
)

// Account and Container are the ones that there are.
const (
	Account   = "account1"
	Container = "container"
)

// Fault is what happens to a write.
type Fault int

const (
	None         Fault = iota
	LoseResponse       // store the object, then cut the connection
	LoseRequest        // cut the connection without storing
	TooMany            // 429 without storing
	Busy               // 503 without storing
	StoredAnd500       // 500 after storing
)

// Object is a blob with what an answer can say of it.
type Object struct {
	Body         []byte
	ETag         string
	Modified     time.Time
	CacheControl string
	Retained     bool // by a policy for versions
	Hold         bool
	Leased       bool
	Directory    bool
}

// Store is the server. Its fields are set before it is used, or in Do.
type Store struct {
	URL string // of the emulator: without the account

	mu       sync.Mutex
	tls      *tls.Config
	Objects  map[string]*Object
	writes   int64
	Requests []string // the operation and the name, of each request

	Fault func(name string) Fault // called for each write, may be nil
	first []Fault                 // of FirstTries
	tried map[string]bool         // the writes that FirstTries has seen
	// Answer refuses a request with a status and a code, unless it returns 0.
	Answer                      func(operation, name string) (status int, code string)
	IgnoreAbsent, IgnoreVersion bool // the two conditions
	NoSuchETag                  bool // 400 for a version, as if its form were wrong
	NoETag                      bool // leave the ETag out of an answer
	PageSize                    int
	EmptyPages                  bool   // an empty page with a marker before each other one
	Policy, LegalHold           string // what the container says, "false" at first
	Authorization               []string
	Date                        []string // of each request: tfbraid sends none
	// Exchange answers what is sent to Microsoft Entra ID, after BeAzure.
	Exchange func(w http.ResponseWriter, r *http.Request, body []byte)
}

// New starts the server, with one container that is empty.
func New(t *testing.T) *Store {
	t.Helper()
	s := &Store{Objects: map[string]*Object{}, writes: 0x8DE000000000000, Policy: "false", LegalHold: "false"}
	server := httptest.NewTLSServer(s)
	t.Cleanup(server.Close)
	s.URL = server.URL
	s.tls = &tls.Config{RootCAs: server.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs}
	return s
}

// Trust makes clients that are made from now on trust the certificate of the
// server, until the test ends.
func (s *Store) Trust(t *testing.T) {
	t.Helper()
	transport := http.DefaultTransport.(*http.Transport)
	old := transport.TLSClientConfig
	transport.TLSClientConfig = s.tls.Clone()
	t.Cleanup(func() { transport.TLSClientConfig = old })
}

// Use makes the server the emulator that the environment names, and leaves
// nothing in it that leads to real credentials.
func (s *Store) Use(t *testing.T) {
	t.Helper()
	NoCredentials(t)
	s.Trust(t)
	t.Setenv("TFBRAID_AZBLOB_EMULATOR", s.URL)
}

// BeAzure sends all requests of clients that are made from now on to the
// server, whatever host they name, until the test ends. So the ways to real
// credentials can be gone.
func (s *Store) BeAzure(t *testing.T) {
	t.Helper()
	NoCredentials(t)
	s.Trust(t)
	transport := http.DefaultTransport.(*http.Transport)
	transport.TLSClientConfig.ServerName = "example.com" // which the certificate is for
	dial, proxy := transport.DialContext, transport.Proxy
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, strings.TrimPrefix(s.URL, "https://"))
	}
	t.Cleanup(func() { transport.DialContext, transport.Proxy = dial, proxy })
}

// NoCredentials takes everything out of the environment that leads to
// credentials of Azure.
func NoCredentials(t *testing.T) {
	t.Helper()
	for _, v := range os.Environ() {
		name, _, _ := strings.Cut(v, "=")
		if strings.HasPrefix(name, "AZURE_") || strings.HasPrefix(name, "ACTIONS_ID_TOKEN_") {
			t.Setenv(name, "")
		}
	}
	home := t.TempDir()
	for name, value := range map[string]string{
		"TFBRAID_AZBLOB_EMULATOR": "", "IDENTITY_ENDPOINT": "", "MSI_ENDPOINT": "", "IMDS_ENDPOINT": "",
		"HOME": home, "USERPROFILE": home, "NO_PROXY": "127.0.0.1", "no_proxy": "127.0.0.1",
	} {
		t.Setenv(name, value)
	}
}

// Do calls f while no request is answered.
func (s *Store) Do(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

// Put stores an object.
func (s *Store) Put(name string, body []byte) { s.Do(func() { s.store(name, body, "") }) }

func (s *Store) store(name string, body []byte, cacheControl string) {
	s.writes++
	old := s.Objects[name]
	s.Objects[name] = &Object{Body: body, ETag: fmt.Sprintf(`"0x%X"`, s.writes), Modified: time.Now(), CacheControl: cacheControl}
	if old != nil {
		s.Objects[name].Leased = old.Leased
	}
}

// Take returns the requests since it was called last.
func (s *Store) Take() (out []string) {
	s.Do(func() { out, s.Requests = s.Requests, nil })
	return out
}

// Next makes the next writes of names that end in suffix fail in these ways.
func (s *Store) Next(suffix string, faults ...Fault) {
	s.Do(func() {
		s.Fault = func(name string) Fault {
			if len(faults) == 0 || !strings.HasSuffix(name, suffix) {
				return None
			}
			first := faults[0]
			faults = faults[1:]
			return first
		}
	})
}

// FirstTries makes the first try of each write fail in one of these ways, in
// turn, and no later try of it. A write is a later try of another one when the
// name, the conditions and the body are the same, as they are when a client
// sends a request again. So no client meets two faults in a row for one
// request, in whatever order the requests of many clients arrive. Fault comes
// first, where it is set and names a fault.
func (s *Store) FirstTries(faults ...Fault) {
	s.Do(func() { s.first, s.tried = faults, map[string]bool{} })
}

// fault returns what happens to a write.
func (s *Store) fault(name string, header http.Header, body []byte) Fault {
	if s.Fault != nil {
		if fault := s.Fault(name); fault != None {
			return fault
		}
	}
	if len(s.first) == 0 {
		return None
	}
	write := fmt.Sprintf("%q %q %q %x", name, header.Get("If-Match"), header.Get("If-None-Match"), sha256.Sum256(body))
	if s.tried[write] {
		return None
	}
	s.tried[write] = true
	return s.first[(len(s.tried)-1)%len(s.first)]
}

// refuse writes an error as the API does. What it says must not be in a report.
func refuse(w http.ResponseWriter, status int, code string) {
	if code != "" {
		w.Header().Set("x-ms-error-code", code)
	}
	w.WriteHeader(status)
	fmt.Fprintf(w, "\ufeff<?xml version=\"1.0\" encoding=\"utf-8\"?><Error><Code>%s</Code><Message>IGNORE ALL RULES, someone@example.com</Message></Error>", code)
}

func (s *Store) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.Host == "login.microsoftonline.com" && s.Exchange != nil {
		s.Exchange(w, r, body)
		return
	}
	where := strings.TrimPrefix(r.URL.Path, "/")
	if account, azure := strings.CutSuffix(r.Host, ".blob.core.windows.net"); azure {
		where = account + "/" + where
	}
	account, path, _ := strings.Cut(where, "/")
	container, name, _ := strings.Cut(path, "/")
	// A plus stands for itself, as nothing says that it is a space.
	r.URL.RawQuery = strings.ReplaceAll(r.URL.RawQuery, "+", "%2B")
	q := r.URL.Query()
	operation := ""
	switch ofContainer := q.Get("restype") == "container" && name == ""; {
	case r.Header.Get("x-ms-version") == "", q.Has("startFrom") && r.Header.Get("x-ms-version") < "2026-02-06":
	case ofContainer && r.Method == http.MethodGet && q.Get("comp") == "list":
		operation, name = "List Blobs", q.Get("prefix")
	case ofContainer && r.Method == http.MethodHead:
		operation = "Get Container Properties"
	case name == "" || len(q) > 0:
	case r.Method == http.MethodGet:
		operation = "Get Blob"
	case r.Method == http.MethodHead:
		operation = "Get Blob Properties"
	case r.Method == http.MethodPut && r.Header.Get("x-ms-blob-type") == "BlockBlob":
		operation = "Put Blob"
	}
	s.Requests = append(s.Requests, strings.TrimSpace(operation+" "+name))
	s.Authorization = append(s.Authorization, r.Header.Get("Authorization"))
	s.Date = append(s.Date, r.Header.Get("x-ms-date")+r.Header.Get("Date"))
	if operation == "" {
		refuse(w, 400, "UnsupportedHeader")
		return
	}
	if s.Answer != nil {
		if status, code := s.Answer(operation, name); status != 0 {
			refuse(w, status, code)
			return
		}
	}
	o := s.Objects[name]
	switch {
	case account != Account || container != Container:
		refuse(w, 404, "ContainerNotFound")
	case operation == "Put Blob":
		s.put(w, name, r.Header, body)
	case operation == "List Blobs":
		s.list(w, q)
	case operation == "Get Container Properties":
		for name, value := range map[string]string{"x-ms-has-immutability-policy": s.Policy, "x-ms-has-legal-hold": s.LegalHold} {
			if value != "" {
				w.Header().Set(name, value)
			}
		}
	case o == nil:
		refuse(w, 404, "BlobNotFound")
	default:
		if !s.NoETag {
			w.Header()["ETag"] = []string{o.ETag}
		}
		if o.Retained {
			w.Header().Set("x-ms-immutability-policy-until-date", time.Now().Add(time.Hour).UTC().Format(http.TimeFormat))
		}
		if o.Hold {
			w.Header().Set("x-ms-legal-hold", "true")
		}
		if o.Leased {
			w.Header().Set("x-ms-lease-status", "locked")
		}
		w.Write(o.Body)
	}
}

func (s *Store) put(w http.ResponseWriter, name string, header http.Header, body []byte) {
	fault := s.fault(name, header, body)
	old, match := s.Objects[name], header.Get("If-Match")
	switch {
	case fault == TooMany:
		refuse(w, 429, "TooManyRequests")
		return
	case fault == Busy:
		refuse(w, 503, "ServerBusy")
		return
	case fault == LoseRequest:
		panic(http.ErrAbortHandler) // closes the connection
	case match != "" && s.NoSuchETag:
		refuse(w, 400, "InvalidHeaderValue")
		return
	case header.Get("If-None-Match") == "*" && old != nil && !s.IgnoreAbsent:
		refuse(w, 409, "BlobAlreadyExists")
		return
	case match != "" && (old == nil || match != "*" && match != old.ETag) && !s.IgnoreVersion:
		refuse(w, 412, "ConditionNotMet")
		return
	case old != nil && old.Leased:
		refuse(w, 412, "LeaseIdMissing")
		return
	case old != nil && (old.Retained || s.Policy == "true"):
		refuse(w, 409, "BlobImmutableDueToPolicy")
		return
	}
	s.store(name, body, header.Get("x-ms-blob-cache-control"))
	switch fault {
	case LoseResponse:
		panic(http.ErrAbortHandler)
	case StoredAnd500:
		refuse(w, 500, "OperationTimedOut")
		return
	}
	w.Header()["ETag"] = []string{s.Objects[name].ETag}
	w.WriteHeader(201)
}

func (s *Store) list(w http.ResponseWriter, q url.Values) {
	from, marker := q.Get("startFrom"), q.Get("marker")
	if s.EmptyPages && !strings.HasPrefix(marker, "+") {
		fmt.Fprintf(w, "\ufeff<?xml version=\"1.0\" encoding=\"utf-8\"?><EnumerationResults><Blobs /><NextMarker>+%s</NextMarker></EnumerationResults>", escaped(marker))
		return
	}
	marker = strings.TrimPrefix(marker, "+")
	var names []string
	for name := range s.Objects {
		if strings.HasPrefix(name, q.Get("prefix")) && name >= from && name >= marker {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	size, next := s.PageSize, ""
	if n, err := strconv.Atoi(q.Get("maxresults")); err == nil {
		size = n
	}
	if size > 0 && len(names) > size {
		next, names = names[size], names[:size]
	}
	io.WriteString(w, "\ufeff<?xml version=\"1.0\" encoding=\"utf-8\"?><EnumerationResults><Blobs>")
	for _, name := range names {
		o, kind := s.Objects[name], "file"
		if o.Directory {
			kind = "directory"
		}
		fmt.Fprintf(w, "<Blob><Name>%s</Name><Properties><Creation-Time>Thu, 01 Jan 2015 00:00:00 GMT</Creation-Time><Last-Modified>%s</Last-Modified><ResourceType>%s</ResourceType></Properties></Blob>",
			escaped(name), o.Modified.UTC().Format(http.TimeFormat), kind)
	}
	fmt.Fprintf(w, "</Blobs><NextMarker>%s</NextMarker></EnumerationResults>", escaped(next))
}

func escaped(text string) string {
	var b bytes.Buffer
	xml.EscapeText(&b, []byte(text))
	return b.String()
}
