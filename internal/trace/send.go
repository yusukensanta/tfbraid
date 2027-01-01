package trace

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"time"
)

// The JSON of OTLP (ExportTraceServiceRequest), as far as tfbraid writes it.
// IDs are hexadecimal, and 64 bit numbers are strings.
type (
	otlpRequest struct {
		ResourceSpans []otlpResourceSpans `json:"resourceSpans"`
	}
	otlpResourceSpans struct {
		Resource   otlpResource     `json:"resource"`
		ScopeSpans []otlpScopeSpans `json:"scopeSpans"`
	}
	otlpResource struct {
		Attributes []attr `json:"attributes"`
	}
	otlpScopeSpans struct {
		Scope otlpScope  `json:"scope"`
		Spans []otlpSpan `json:"spans"`
	}
	otlpScope struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	otlpSpan struct {
		TraceID      string     `json:"traceId"`
		SpanID       string     `json:"spanId"`
		ParentSpanID string     `json:"parentSpanId,omitempty"`
		Name         string     `json:"name"`
		Kind         int        `json:"kind"` // 1: internal
		Start        string     `json:"startTimeUnixNano"`
		End          string     `json:"endTimeUnixNano"`
		Attributes   []attr     `json:"attributes,omitempty"`
		Links        []otlpLink `json:"links,omitempty"`
		Status       otlpStatus `json:"status"`
	}
	otlpLink struct {
		TraceID string `json:"traceId"`
		SpanID  string `json:"spanId"`
	}
	otlpStatus struct {
		Code int `json:"code,omitempty"` // 2: error
	}
	attr struct {
		Key   string    `json:"key"`
		Value attrValue `json:"value"`
	}
	attrValue struct {
		String *string `json:"stringValue,omitempty"`
		Int    *string `json:"intValue,omitempty"`
	}
)

func text(key, value string) attr { return attr{key, attrValue{String: &value}} }

func number(key string, value int) attr {
	s := strconv.Itoa(value)
	return attr{key, attrValue{Int: &s}}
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
func parentOf(kind, id string) otlpLink {
	sum := sha256.Sum256([]byte("tfbraid trace v1\n" + kind + "\n" + id))
	return otlpLink{TraceID: hex.EncodeToString(sum[:16]), SpanID: hex.EncodeToString(sum[16:24])}
}

// TraceID returns the ID of the trace of a transaction, as a backend shows it.
func TraceID(transaction string) string { return parentOf(ofTransaction, transaction).TraceID }

func random(n int) string {
	b := make([]byte, n)
	rand.Read(b) // it does not fail
	return hex.EncodeToString(b)
}

// export sends the spans, the command and its steps first, and stops at the
// first request that is not taken. taken and batches count the requests, and
// rejected the spans that the endpoint said it did not keep. why says why a
// request was not taken, in words of tfbraid: nothing of what a server or the
// network said is in it, which can have the address and the headers that were
// sent. It is a line of the log and no error.
func (r *Recorder) export(ctx context.Context, exitCode int) (taken, batches, rejected int, why string) {
	resource, spans := r.build(exitCode)
	batches = (len(spans) + batch - 1) / batch
	client := r.client()
	for part := range slices.Chunk(spans, batch) {
		body, err := json.Marshal(otlpRequest{[]otlpResourceSpans{{resource, []otlpScopeSpans{{otlpScope{"github.com/yusukensanta/tfbraid", r.version}, part}}}}})
		if err != nil {
			return taken, batches, rejected, "the trace could not be written"
		}
		n, why := r.post(ctx, client, body)
		if why != "" {
			return taken, batches, rejected, why
		}
		taken, rejected = taken+1, rejected+n
	}
	return taken, batches, rejected, ""
}

// client is an HTTP client for the one endpoint. It follows no redirect: one
// would take the headers and the spans to a server that the job did not name.
func (r *Recorder) client() *http.Client {
	var transport http.RoundTripper = &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		TLSClientConfig:     r.tls,
		ForceAttemptHTTP2:   true,
		TLSHandshakeTimeout: Timeout,
		// Go writes to the log, by itself, what a server sends on a
		// connection that is idle.
		DisableKeepAlives: true,
	}
	if r.transport != nil {
		transport = r.transport
	}
	return &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// post sends one request, once.
func (r *Recorder) post(ctx context.Context, client *http.Client, body []byte) (rejected int, why string) {
	compressed := false
	if r.settings.compress {
		var b bytes.Buffer
		z := gzip.NewWriter(&b)
		z.Write(body)
		if err := z.Close(); err != nil {
			return 0, "the trace could not be compressed"
		}
		body, compressed = b.Bytes(), true
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, r.settings.endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return 0, "no request could be made of the endpoint"
	}
	request.Header = r.settings.headers.Clone()
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", "tfbraid/"+r.version)
	if compressed {
		request.Header.Set("Content-Encoding", "gzip")
	}
	response, err := client.Do(request)
	if err != nil {
		var verification *tls.CertificateVerificationError
		switch {
		case ctx.Err() != nil:
			return 0, ended(ctx)
		case errors.As(err, &verification):
			return 0, "the certificate of the endpoint is not trusted"
		}
		return 0, "the endpoint could not be reached"
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return 0, fmt.Sprintf("the endpoint answered HTTP %d, and no redirect is followed", response.StatusCode)
	}
	// Only the number of the spans that were rejected is taken from the
	// answer. One that cannot be read says nothing.
	var answer struct {
		PartialSuccess struct {
			RejectedSpans json.Number `json:"rejectedSpans"` // a number, or one in quotes
		} `json:"partialSuccess"`
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	if err != nil && ctx.Err() != nil {
		return 0, ended(ctx)
	}
	if json.Unmarshal(data, &answer) == nil {
		if n, err := strconv.Atoi(answer.PartialSuccess.RejectedSpans.String()); err == nil && n > 0 {
			rejected = min(n, batch)
		}
	}
	return rejected, ""
}

// ended says why the context of the export is over.
func ended(ctx context.Context) string {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Sprintf("the endpoint did not answer within %s", Timeout)
	}
	return "it was interrupted"
}

// nanos is a time of a span: the wall clock of the start of the command, and
// from there the monotonic clock, which no step of the wall clock moves.
func nanos(origin, t time.Time) string {
	return strconv.FormatInt(origin.UnixNano()+int64(t.Sub(origin)), 10)
}
