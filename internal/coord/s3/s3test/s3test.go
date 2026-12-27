// Package s3test is a stand-in for S3 on the loopback interface that knows who
// asks: tests of who may read what use it with credentials that they make up.
// It looks at the access key of a request and checks no signature.
package s3test

import (
	"bytes"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
)

// Keys are credentials that were made up, of the role Who.
type Keys struct{ Who, ID, Secret, Token string }

// IDs finds the access keys that NewKeys makes.
var IDs = regexp.MustCompile(`TFBTEST[A-Z2-7]{26}`)

// Request is one that the store got.
type Request struct {
	Who, Op, Object string // Object is bucket/key, or bucket/prefix of a listing
	Status          int
}

// Store has objects by bucket/key.
type Store struct {
	URL string
	// May says what a role may do: Op is GET, PUT, or LIST.
	May func(who, op, object string) bool
	// Answer, if not nil, can answer a request with a status and a code.
	Answer func(who, op, object string) (status int, code string)

	mu       sync.Mutex
	objects  map[string][]byte
	roles    map[string]string
	requests []Request
}

// New starts a store and makes it the one that this process, and what it
// starts, takes for AWS, without any credentials or settings of the machine.
func New(t *testing.T) *Store {
	t.Helper()
	s := &Store{objects: map[string][]byte{}, roles: map[string]string{}, May: func(string, string, string) bool { return false }}
	server := httptest.NewServer(s)
	t.Cleanup(server.Close)
	s.URL = server.URL
	none := filepath.Join(t.TempDir(), "none")
	for name, value := range map[string]string{
		"AWS_ENDPOINT_URL": s.URL, "AWS_ENDPOINT_URL_S3": s.URL, "AWS_ENDPOINT_URL_STS": s.URL, "AWS_REGION": "us-east-1", "AWS_EC2_METADATA_DISABLED": "true",
		"AWS_CONFIG_FILE": none, "AWS_SHARED_CREDENTIALS_FILE": none, "AWS_PROFILE": "", "AWS_WEB_IDENTITY_TOKEN_FILE": "", "AWS_ROLE_ARN": "",
		"AWS_ACCESS_KEY_ID": "", "AWS_SECRET_ACCESS_KEY": "", "AWS_SESSION_TOKEN": "", "AWS_CA_BUNDLE": "",
		"NO_PROXY": "127.0.0.1", "no_proxy": "127.0.0.1",
	} {
		t.Setenv(name, value)
	}
	return s
}

// NewKeys makes credentials of a role.
func (s *Store) NewKeys(who string) Keys {
	k := Keys{who, "TFBTEST" + rand.Text(), rand.Text() + rand.Text(), rand.Text() + rand.Text()}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.roles[k.ID] = who
	return k
}

// Set puts the keys into the environment, under names with a prefix.
func (k Keys) Set(t *testing.T, prefix string) {
	t.Helper()
	t.Setenv(prefix+"AWS_ACCESS_KEY_ID", k.ID)
	t.Setenv(prefix+"AWS_SECRET_ACCESS_KEY", k.Secret)
	t.Setenv(prefix+"AWS_SESSION_TOKEN", k.Token)
}

// Put stores an object.
func (s *Store) Put(object string, body []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[object] = body
}

// Delete removes an object, if there is one.
func (s *Store) Delete(object string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objects, object)
}

// Has reports whether there is an object.
func (s *Store) Has(object string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.objects[object]
	return ok
}

// Take returns the requests since it was called last.
func (s *Store) Take() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.requests
	s.requests = nil
	return out
}

var credential = regexp.MustCompile(`Credential=([^/]+)/`)

func (s *Store) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	who := ""
	if m := credential.FindStringSubmatch(r.Header.Get("Authorization")); m != nil {
		who = s.roles[m[1]]
	}
	object, op := strings.TrimPrefix(r.URL.Path, "/"), r.Method
	answer := func(status int, body string) {
		s.requests = append(s.requests, Request{who, op, object, status})
		w.WriteHeader(status)
		io.WriteString(w, body)
	}
	refuse := func(status int, code string) {
		answer(status, "<Error><Code>"+code+"</Code><Message>made up</Message></Error>")
	}
	if op == http.MethodPost && object == "" { // the engines ask STS who they are
		answer(200, `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetCallerIdentityResult>`+
			`<Arn>arn:aws:sts::123456789012:assumed-role/`+who+`/s</Arn><UserId>U:s</UserId><Account>123456789012</Account>`+
			`</GetCallerIdentityResult></GetCallerIdentityResponse>`)
		return
	}
	asks := op // what a policy calls it
	if op == http.MethodHead {
		asks = http.MethodGet
	}
	if q := r.URL.Query(); op == http.MethodGet && (q.Has("list-type") || q.Has("prefix")) {
		asks, op = "LIST", "LIST"
		object = strings.TrimSuffix(object, "/") + "/" + q.Get("prefix")
	}
	if s.Answer != nil {
		if status, code := s.Answer(who, op, object); status != 0 {
			refuse(status, code)
			return
		}
	}
	old, there := s.objects[object]
	bucket, _, _ := strings.Cut(object, "/")
	switch {
	case who == "":
		refuse(403, "InvalidAccessKeyId")
	case !s.May(who, asks, object):
		refuse(403, "AccessDenied")
	case asks == http.MethodGet && !there && !s.May(who, "LIST", bucket+"/"):
		refuse(403, "AccessDenied") // S3 says what is missing only to who may list
	case asks == http.MethodGet && !there:
		refuse(404, "NoSuchKey")
	case asks == http.MethodGet:
		w.Header().Set("ETag", etag(old))
		w.Header().Set("Content-Length", fmt.Sprint(len(old)))
		answer(200, string(old))
	case op == "LIST":
		s.requests = append(s.requests, Request{who, op, object, 200})
		type content struct{ Key string }
		var result struct {
			XMLName     xml.Name `xml:"ListBucketResult"`
			IsTruncated bool
			Contents    []content
		}
		for name := range s.objects {
			if strings.HasPrefix(name, object) {
				result.Contents = append(result.Contents, content{strings.TrimPrefix(name, bucket+"/")})
			}
		}
		slices.SortFunc(result.Contents, func(a, b content) int { return strings.Compare(a.Key, b.Key) })
		xml.NewEncoder(w).Encode(result)
	case op == http.MethodPut:
		match := r.Header.Get("If-Match")
		if r.Header.Get("If-None-Match") == "*" && there || match != "" && match != etag(old) {
			refuse(412, "PreconditionFailed")
			return
		}
		if strings.Contains(r.Header.Get("Content-Encoding"), "aws-chunked") {
			body = unchunked(body)
		}
		s.objects[object] = body
		w.Header().Set("ETag", etag(body))
		answer(200, "")
	default:
		refuse(501, "NotImplemented")
	}
}

func etag(body []byte) string {
	sum := md5.Sum(body)
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

// unchunked takes the lengths out of a body that the SDK sends in chunks.
func unchunked(body []byte) (out []byte) {
	for {
		line, rest, _ := bytes.Cut(body, []byte("\r\n"))
		var n int
		if fmt.Sscanf(string(line), "%x", &n); n == 0 || len(rest) < n+2 {
			return out
		}
		out, body = append(out, rest[:n]...), rest[n+2:]
	}
}
