// Package gcs is a coordinator in a bucket of Google Cloud Storage: the
// requests for the objects of package object, over the JSON API. The version of
// an object is its generation. It needs the permissions storage.objects.get,
// list, and create, and, since that is what replacing an object takes,
// storage.objects.delete. It deletes nothing itself.
package gcs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/object"
	"github.com/yusukensanta/tfbraid/internal/errtext"
)

// place is where the objects of a coordinator are. It is their object.Backend.
type place struct {
	*Client
	bucket, prefix string
	// there says that the bucket has answered a listing, see Get.
	there *atomic.Bool
}

var _ object.Backend = place{}

// Option is a setting of a coordinator.
type Option = object.Option

// Log makes the coordinator say what costs time and does not change an answer.
func Log(logf func(format string, args ...any)) Option { return object.Log(logf) }

// Open opens the coordinator whose objects start with prefix, and creates it if
// needed. It fails if the store does not honor conditional writes, and if it
// would not let the registry be replaced.
func Open(ctx context.Context, client *Client, bucket, prefix string, options ...Option) (coord.Coordinator, error) {
	p, err := at(client, bucket, prefix)
	if err != nil {
		return nil, err
	}
	s, err := object.Open(ctx, p, options...)
	if err != nil {
		return nil, err
	}
	if err := p.replaceable(ctx, "registry.json"); err != nil {
		return nil, errtext.Errorf("open %s: %w", errtext.Name(p.About().Place), err)
	}
	return s, nil
}

// OpenReadOnly opens the coordinator for a command that only reads. It is
// object.OpenReadOnly, with what that says of coord.ErrNoLog.
func OpenReadOnly(ctx context.Context, client *Client, bucket, prefix string, options ...Option) (coord.Coordinator, error) {
	return toRead(ctx, client, bucket, prefix, object.OpenReadOnly, options)
}

// OpenForPlan is OpenReadOnly with the one write that a plan is allowed: see
// object.OpenForPlan.
func OpenForPlan(ctx context.Context, client *Client, bucket, prefix string, options ...Option) (coord.Coordinator, error) {
	return toRead(ctx, client, bucket, prefix, object.OpenForPlan, options)
}

type opener func(context.Context, object.Backend, ...Option) (*object.Store, error)

func toRead(ctx context.Context, client *Client, bucket, prefix string, open opener, options []Option) (coord.Coordinator, error) {
	p, err := at(client, bucket, prefix)
	if err != nil {
		return nil, err
	}
	s, err := open(ctx, p, options...)
	if s == nil {
		return nil, err
	}
	return s, err
}

// bucketName is what a name of a bucket can be. The API takes it as a part of
// a path.
var bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,220}[a-z0-9]$`)

func at(client *Client, bucket, prefix string) (place, error) {
	p := place{client, bucket, strings.Trim(prefix, "/") + "/", new(atomic.Bool)}
	if !bucketName.MatchString(bucket) {
		return p, errtext.Errorf("open GCS coordinator: %s is no name of a bucket", errtext.Name(bucket))
	}
	if p.prefix == "/" {
		return p, errors.New("open GCS coordinator: empty prefix")
	}
	// Else the JSON of a write would name another object than a read asks for.
	if !utf8.ValidString(prefix) || strings.ContainsFunc(prefix, unicode.IsControl) {
		return p, errtext.Errorf("open GCS coordinator: the prefix %s has characters that no name of an object can have", errtext.Name(prefix))
	}
	return p, nil
}

func (p place) About() object.About {
	return object.About{
		Place: "gcs://" + p.bucket + "/" + p.prefix,
		// Generations are made from the time, in microseconds.
		Never:  "1",
		Absent: "ifGenerationMatch=0", Version: "ifGenerationMatch",
	}
}

func (p place) objects() string { return "/storage/v1/b/" + url.PathEscape(p.bucket) + "/o" }

func (p place) object(key string) string { return p.objects() + "/" + url.PathEscape(p.prefix+key) }

// generation is a version that an object can have. 0 is none: as a condition
// it asks for no object at all.
var generation = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)

// Get takes the generation from the answer that has the content, so that the
// two belong together.
func (p place) Get(ctx context.Context, key string) ([]byte, string, error) {
	a, err := p.do(ctx, "objects.get", http.MethodGet, p.object(key), url.Values{"alt": {"media"}}, "", nil)
	if status(err) == 404 {
		// The answer is the same where there is no such bucket. Taken for a
		// missing object, it would make a mistyped name a place where nothing
		// was ever recorded, and a plan would go on. A listing tells them apart.
		if !p.there.Load() {
			if _, err := p.Any(ctx, key); err != nil {
				return nil, "", err
			}
			p.there.Store(true)
		}
		return nil, "", object.As(object.ErrMissing, err)
	}
	if err != nil {
		return nil, "", err
	}
	version := a.header.Get("X-Goog-Generation")
	if !generation.MatchString(version) {
		return nil, "", errtext.Errorf("%s has no generation", object.KeyText(key))
	}
	return a.body, version, nil
}

// condition returns what ifGenerationMatch has to be, and whether it is asked
// for at all. Only a condition that says so asks for nothing.
func condition(when object.Condition) (match string, asked bool, err error) {
	if err := when.Check(); err != nil {
		return "", false, err
	}
	switch {
	case when.Always:
		return "", false, nil
	case when.Absent:
		return "0", true, nil
	case !generation.MatchString(when.Version):
		return "", false, errors.New("a write was asked for with a version that is no generation")
	}
	return when.Version, true, nil
}

// Put sends the content with its metadata in one request.
func (p place) Put(ctx context.Context, key string, body []byte, when object.Condition) error {
	query := url.Values{"uploadType": {"multipart"}, "fields": {"generation"}}
	match, asked, err := condition(when)
	if err != nil {
		return err
	}
	if asked {
		query.Set("ifGenerationMatch", match)
	}
	about, err := json.Marshal(map[string]string{
		"name": p.prefix + key, "contentType": "application/json",
		// An object that everybody may read can be answered from a cache
		// otherwise, and be an old one.
		"cacheControl": "no-store",
	})
	if err != nil {
		return err
	}
	var whole bytes.Buffer
	parts := multipart.NewWriter(&whole)
	for _, part := range [][]byte{about, body} {
		w, err := parts.CreatePart(textproto.MIMEHeader{"Content-Type": {"application/json"}})
		if err != nil {
			return err
		}
		w.Write(part)
	}
	parts.Close()
	_, err = p.do(ctx, "objects.insert", http.MethodPost, "/upload"+p.objects(), query,
		"multipart/related; boundary="+parts.Boundary(), whole.Bytes())
	if asked && status(err) == 412 {
		return object.As(object.ErrCondition, err)
	}
	return err
}

// page is an answer to a listing.
type page struct {
	NextPageToken string `json:"nextPageToken"`
	Items         []struct {
		Name string `json:"name"`
		// TimeCreated is when this generation was stored. The time "updated"
		// changes with the metadata, too, as when a rule of the bucket moves
		// the object to another class.
		TimeCreated *time.Time `json:"timeCreated"`
	} `json:"items"`
}

func (p place) page(ctx context.Context, query url.Values) (page, error) {
	var out page
	query.Set("fields", "nextPageToken,items(name,timeCreated)")
	a, err := p.do(ctx, "objects.list", http.MethodGet, p.objects(), query, "", nil)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(a.body, &out); err != nil {
		return out, errtext.Hide("a listing of GCS cannot be read", err)
	}
	return out, nil
}

func (p place) List(ctx context.Context, prefix, after string, visit func(object.Listed)) error {
	query := url.Values{"prefix": {p.prefix + prefix}}
	if after != "" {
		query.Set("startOffset", p.prefix+after) // with that key itself, which object passes over
	}
	return p.pages(ctx, query, func(got page) error {
		for _, o := range got.Items {
			visit(object.Listed{Key: strings.TrimPrefix(o.Name, p.prefix), Modified: o.TimeCreated})
		}
		return nil
	})
}

// pages calls visit with each page of a listing, until that returns an error.
func (p place) pages(ctx context.Context, query url.Values, visit func(page) error) error {
	for {
		got, err := p.page(ctx, query)
		if err == nil {
			err = visit(got)
		}
		if err != nil {
			return err
		}
		switch got.NextPageToken {
		case "":
			return nil
		case query.Get("pageToken"):
			return errors.New("a listing of GCS does not go on")
		}
		query.Set("pageToken", got.NextPageToken)
	}
}

func (p place) Any(ctx context.Context, prefix string) (bool, error) {
	// A page can be empty and not be the last.
	found := errors.New("found")
	err := p.pages(ctx, url.Values{"prefix": {p.prefix + prefix}, "maxResults": {"1"}}, func(got page) error {
		if len(got.Items) > 0 {
			return found
		}
		return nil
	})
	if err == found {
		return true, nil
	}
	return false, err
}

// replaceable fails if the bucket or the object keeps an object from being
// replaced for a time. A registry like that could take the reservation of an
// apply, and refuse what the apply has to record afterwards.
func (p place) replaceable(ctx context.Context, key string) error {
	a, err := p.do(ctx, "objects.get", http.MethodGet, p.object(key),
		url.Values{"fields": {"name,generation,retentionExpirationTime,temporaryHold,eventBasedHold"}}, "", nil)
	if err != nil {
		return err
	}
	var about struct {
		Name                    string `json:"name"`
		Generation              string `json:"generation"`
		RetentionExpirationTime string `json:"retentionExpirationTime"`
		TemporaryHold           bool   `json:"temporaryHold"`
		EventBasedHold          bool   `json:"eventBasedHold"`
	}
	if err := json.Unmarshal(a.body, &about); err != nil {
		return errtext.Hide("the metadata of an object in GCS cannot be read", err)
	}
	why := ""
	switch {
	case about.Name != p.prefix+key || !generation.MatchString(about.Generation):
		// Fields that are left out say "none" only in the metadata of the object.
		return errtext.Errorf("GCS answered with something else than the metadata of %s", object.KeyText(key))
	case about.RetentionExpirationTime != "":
		why = "a retention policy"
	case about.TemporaryHold, about.EventBasedHold:
		why = "a hold"
	default:
		return nil
	}
	return errtext.Errorf("%s is under %s, so it cannot be replaced for a time, and an apply could not record what it did. "+
		"Use a bucket without retention and without a default hold for the coordinator", object.KeyText(key), why)
}

// failure is a request that failed. Its methods are those by which errtext
// makes the text for a report, which has nothing that the server said but the
// status and the reason.
type failure struct {
	operation string
	status    int    // 0 if there was no answer
	reason    string // such as conditionNotMet
	said      string
	err       error // what kept the request from its answer
}

func (f *failure) Service() string     { return "GCS" }
func (f *failure) Operation() string   { return f.operation }
func (f *failure) HTTPStatusCode() int { return f.status }
func (f *failure) ErrorCode() string   { return f.reason }
func (f *failure) Unwrap() error       { return f.err }

func (f *failure) Is(target error) bool { return f.status == 403 && target == object.ErrDenied }

func (f *failure) Error() string {
	text := "GCS " + f.operation + " failed"
	if f.status != 0 {
		text += " with the HTTP status " + strconv.Itoa(f.status)
	}
	for _, more := range []string{f.reason, f.said} {
		if more != "" {
			text += ": " + more
		}
	}
	if f.err != nil {
		text += ": " + f.err.Error()
	}
	return text
}

// status returns the HTTP status of a failed request, or 0.
func status(err error) int {
	var f *failure
	if errors.As(err, &f) {
		return f.status
	}
	return 0
}

// refused makes the error of an answer that is no success.
func refused(operation string, code int, body io.Reader) *failure {
	f := &failure{operation: operation, status: code}
	text, _ := io.ReadAll(io.LimitReader(body, 16<<10))
	var answer struct {
		Error struct {
			Message string
			Errors  []struct{ Reason string }
		}
	}
	if json.Unmarshal(text, &answer) == nil && answer.Error.Message != "" {
		f.said = answer.Error.Message
		if len(answer.Error.Errors) > 0 {
			f.reason = answer.Error.Errors[0].Reason
		}
	} else {
		f.said = strings.TrimSpace(string(text)) // as for alt=media
	}
	return f
}
