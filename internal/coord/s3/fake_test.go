package s3

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/ratelimit"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// fault is what the fake does to one PUT instead of answering it properly.
type fault int

const (
	none         fault = iota
	loseResponse       // store the object, then cut the connection
	loseRequest        // cut the connection without storing
	conflict           // 409 without storing
)

// fake is the part of S3 that the coordinator uses, with faults on demand.
type fake struct {
	mu      sync.Mutex
	objects map[string][]byte
	puts    []string // keys, including refused attempts

	fault                          func(key string, body []byte) fault // called for each PUT, may be nil
	beforePut                      func(key string)                    // called without the lock when a PUT arrives, may be nil
	afterPut                       func(key string)                    // called without the lock after each stored PUT, may be nil
	ignoreIfMatch, ignoreNoneMatch bool
	denyWrites                     bool                 // answer every PUT with 403
	denyPut, denyList              string               // answer a PUT or a listing below this prefix with 403, if set
	failGet                        func(key string) int // the status to answer a GET with, or 0; may be nil
	beforeGet                      func(key string)     // called without the lock when a GET arrives, may be nil
	pageSize                       int
	modified                       map[string]time.Time // LastModified of listed objects, for those that have one
	ignoreStart                    bool                 // list from the beginning whatever StartAfter says
	listed                         []string             // keys that were listed
	lists                          int                  // requests that listed
	gets                           []string             // keys that were read
}

func etagOf(body []byte) string {
	sum := md5.Sum(body)
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

func fail(w http.ResponseWriter, code int, name string) {
	w.WriteHeader(code)
	io.WriteString(w, "<Error><Code>"+name+"</Code><Message>fake</Message></Error>")
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	body, err := io.ReadAll(r.Body)
	switch {
	case err != nil:
		fail(w, 400, "IncompleteBody")
	case bucket != "bucket":
		fail(w, 404, "NoSuchBucket")
	case strings.Contains(key, "//") || strings.Contains("/"+key+"/", "/../"):
		fail(w, 400, "InvalidArgument") // as RustFS does
	case r.Method == http.MethodPut:
		f.put(w, r, key, body)
	case r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2" && f.denyList != "" && strings.HasPrefix(r.URL.Query().Get("prefix"), f.denyList):
		fail(w, 403, "AccessDenied")
	case r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
		f.list(w, r)
	case r.Method == http.MethodGet && f.failGet != nil && f.failGet(key) != 0:
		fail(w, f.failGet(key), "AccessDenied")
	case r.Method == http.MethodGet:
		if f.beforeGet != nil {
			f.beforeGet(key)
		}
		f.mu.Lock()
		object, ok := f.objects[key]
		f.gets = append(f.gets, key)
		f.mu.Unlock()
		if !ok {
			fail(w, 404, "NoSuchKey")
			return
		}
		w.Header().Set("ETag", etagOf(object))
		w.Write(object)
	default:
		fail(w, 501, "NotImplemented")
	}
}

func (f *fake) put(w http.ResponseWriter, r *http.Request, key string, body []byte) {
	f.mu.Lock()
	before := f.beforePut
	f.mu.Unlock()
	if before != nil {
		before(key)
	}
	f.mu.Lock()
	f.puts = append(f.puts, key)
	what := none
	if f.fault != nil {
		what = f.fault(key, body)
	}
	old, exists := f.objects[key]
	match := r.Header.Get("If-Match")
	code, name := 200, ""
	switch {
	case f.denyWrites || f.denyPut != "" && strings.HasPrefix(key, f.denyPut):
		code, name = 403, "AccessDenied"
	case what == conflict:
		code, name = 409, "ConditionalRequestConflict"
	case match != "" && !exists && !f.ignoreIfMatch:
		code, name = 404, "NoSuchKey"
	case match != "" && match != etagOf(old) && !f.ignoreIfMatch,
		r.Header.Get("If-None-Match") == "*" && exists && !f.ignoreNoneMatch:
		code, name = 412, "PreconditionFailed"
	case what != loseRequest:
		f.objects[key] = body
	}
	f.mu.Unlock()
	if code == 200 && what != loseRequest && f.afterPut != nil {
		f.afterPut(key)
	}
	switch {
	case what == loseRequest, what == loseResponse:
		panic(http.ErrAbortHandler) // closes the connection
	case code != 200:
		fail(w, code, name)
	default:
		w.Header().Set("ETag", etagOf(body))
	}
}

func (f *fake) list(w http.ResponseWriter, r *http.Request) {
	type content struct {
		Key          string
		LastModified string `xml:",omitempty"`
	}
	result := struct {
		XMLName               xml.Name `xml:"ListBucketResult"`
		IsTruncated           bool
		NextContinuationToken string `xml:",omitempty"`
		Contents              []content
	}{}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists++
	q := r.URL.Query()
	var keys []string
	for k := range f.objects {
		if strings.HasPrefix(k, q.Get("prefix")) && k > q.Get("continuation-token") && (f.ignoreStart || k > q.Get("start-after")) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	if f.pageSize > 0 && len(keys) > f.pageSize {
		keys = keys[:f.pageSize]
		result.IsTruncated, result.NextContinuationToken = true, keys[len(keys)-1]
	}
	for _, k := range keys {
		c := content{Key: k}
		if at, ok := f.modified[k]; ok {
			c.LastModified = at.UTC().Format(time.RFC3339)
		}
		result.Contents = append(result.Contents, c)
		f.listed = append(f.listed, k)
	}
	xml.NewEncoder(w).Encode(result)
}

// count returns how many PUTs of keys that end in suffix were attempted.
func (f *fake) count(suffix string) (n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, k := range f.puts {
		if strings.HasSuffix(k, suffix) {
			n++
		}
	}
	return n
}

// next makes the next PUTs of keys that end in suffix fail in the given ways.
func (f *fake) next(suffix string, faults ...fault) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fault = func(key string, _ []byte) fault {
		if len(faults) == 0 || !strings.HasSuffix(key, suffix) {
			return none
		}
		first := faults[0]
		faults = faults[1:]
		return first
	}
}

func newFake(t *testing.T) (*fake, *s3.Client) {
	t.Helper()
	return (&fake{objects: map[string][]byte{}}).client(t)
}

// client returns the fake with one more client for it.
func (f *fake) client(t *testing.T) (*fake, *s3.Client) {
	t.Helper()
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	return f, s3.New(s3.Options{
		BaseEndpoint: aws.String(server.URL),
		UsePathStyle: true,
		Region:       "us-east-1",
		Credentials:  credentials.NewStaticCredentialsProvider("id", "secret", ""),
		// The normal rules for what to repeat, without the waiting, and without
		// the budget for repetitions: a test in which every first attempt fails
		// spends it, the sooner the more objects a call writes.
		Retryer: retry.NewStandard(func(o *retry.StandardOptions) {
			o.Backoff = retry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
			o.RateLimiter = ratelimit.None
		}),
	})
}
