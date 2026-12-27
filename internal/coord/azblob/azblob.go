// Package azblob is a coordinator in a container of Azure Blob Storage: the
// requests for the objects of package object. The version of an object is its
// ETag. ADR 0013 says what Azure answers, and how that is known.
//
// The role needs the data actions blobs/read, blobs/write, and
// blobs/add/action, and the action containers/read. It needs no right to
// delete.
package azblob

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/object"
	"github.com/yusukensanta/tfbraid/internal/errtext"
)

// Address is where the objects of a coordinator are.
type Address struct {
	Account, Container string
	Prefix             string // with a slash at its end
}

var (
	accountName   = regexp.MustCompile(`^[a-z0-9]{3,24}$`)
	containerName = regexp.MustCompile(`^[a-z0-9](-?[a-z0-9]){2,62}$`)
)

const (
	// A name has at most 1024 characters and, with a hierarchical namespace,
	// 63 parts, of which account and container are two. The names of package
	// object take what is left.
	maxPrefix = 800
	maxParts  = 50
)

// Parse reads "account/container/prefix", which is what follows azblob:// in
// the address of a coordinator. Its errors do not repeat it: somebody may have
// put a signature there.
func Parse(where string) (Address, error) {
	account, rest, _ := strings.Cut(where, "/")
	container, prefix, _ := strings.Cut(rest, "/")
	prefix = strings.Trim(prefix, "/")
	why := ""
	switch parts := strings.Split(prefix, "/"); {
	case !accountName.MatchString(account):
		why = "it begins with no name of a storage account, which has 3 to 24 lower case letters and digits, and no host"
	case len(container) > 63 || !containerName.MatchString(container):
		why = "behind the account is no name of a container"
	case prefix == "":
		why = "it has no prefix behind the container"
	case len(prefix) > maxPrefix || len(parts) > maxParts:
		why = "its prefix is too long"
	case !utf8.ValidString(prefix) || strings.ContainsFunc(prefix, notInAName):
		why = "its prefix has a character that tfbraid does not use in a name of a blob: a control character, ?, #, @, or a backslash"
	default:
		for _, p := range parts {
			if p == "" || strings.HasSuffix(p, ".") {
				why = "its prefix has a part that is empty or ends with a dot"
			}
		}
	}
	if why != "" {
		return Address{}, errtext.Errorf("the address of the coordinator in Azure Blob Storage has to be azblob://account/container/prefix: %s", why)
	}
	return Address{account, container, prefix + "/"}, nil
}

// notInAName finds what a listing in XML cannot have, and what only an address
// with a signature or a user has.
func notInAName(r rune) bool {
	return unicode.IsControl(r) || strings.ContainsRune("?#@\\\ufffe\uffff", r)
}

// audience is whom a token is for: this account alone.
func (a Address) audience() string { return "https://" + a.Account + suffix }

var _ object.Backend = (*Client)(nil)

// Option is a setting of a coordinator.
type Option = object.Option

// Log makes the coordinator say what costs time and does not change an answer.
func Log(logf func(format string, args ...any)) Option { return object.Log(logf) }

// Open opens the coordinator of a client, and creates it if needed. It fails if
// the store does not honor conditional writes, and if it would not let the
// registry be replaced.
func Open(ctx context.Context, c *Client, options ...Option) (coord.Coordinator, error) {
	opening := func(err error) (coord.Coordinator, error) {
		return nil, errtext.Errorf("open %s: %w", errtext.Name(c.About().Place), err)
	}
	// First, so that nothing is left where it could not be replaced.
	if err := c.containerKeepsNothing(ctx); err != nil {
		return opening(err)
	}
	s, err := object.Open(ctx, c, options...)
	if err != nil {
		return nil, err
	}
	if err := c.replaceable(ctx, "registry.json"); err != nil {
		return opening(err)
	}
	return s, nil
}

// OpenReadOnly opens the coordinator for a command that only reads. It is
// object.OpenReadOnly, with what that says of coord.ErrNoLog.
func OpenReadOnly(ctx context.Context, c *Client, options ...Option) (coord.Coordinator, error) {
	return orNil(object.OpenReadOnly(ctx, c, options...))
}

// OpenForPlan is OpenReadOnly with the one write that a plan is allowed: see
// object.OpenForPlan.
func OpenForPlan(ctx context.Context, c *Client, options ...Option) (coord.Coordinator, error) {
	return orNil(object.OpenForPlan(ctx, c, options...))
}

func orNil(s *object.Store, err error) (coord.Coordinator, error) {
	if s == nil {
		return nil, err
	}
	return s, err
}

func (c *Client) About() object.About {
	return object.About{
		Place: "azblob://" + c.Account + "/" + c.Container + "/" + c.Prefix,
		// ETags are made from the time, and this one is of April 2013: it has
		// the form of a real one, and no blob of tfbraid is that old.
		Never:  `"0x8D0000000000001"`,
		Absent: "If-None-Match", Version: "If-Match",
	}
}

// etag is a version that an object can have. An asterisk is none: as a
// condition it is true for whatever is there.
var etag = regexp.MustCompile(`^"0x[0-9A-Fa-f]{1,32}"$`)

// Get takes the ETag from the answer that has the content, so that the two
// belong together.
func (c *Client) Get(ctx context.Context, key string) ([]byte, string, error) {
	a, err := c.do(ctx, request{operation: "Get Blob", method: http.MethodGet, key: c.Prefix + key})
	if is(err, 404, "BlobNotFound") {
		return nil, "", object.As(object.ErrMissing, err)
	}
	// Any other 404 is of a container or an account that is not there, or of
	// something in between. Taken for a missing object, it would make a
	// mistyped name a place where nothing was ever recorded.
	if err != nil {
		return nil, "", err
	}
	version := a.header.Get("ETag")
	if !etag.MatchString(version) {
		return nil, "", errtext.Errorf("%s has no ETag", object.KeyText(key))
	}
	return a.body, version, nil
}

// condition returns the header of a condition, or none if none is asked for.
func condition(when object.Condition) (map[string]string, error) {
	if err := when.Check(); err != nil {
		return nil, err
	}
	switch {
	case when.Always:
		return nil, nil
	case when.Absent:
		return map[string]string{"If-None-Match": "*"}, nil
	case !etag.MatchString(when.Version):
		return nil, errors.New("a write was asked for with a version that is no ETag")
	}
	return map[string]string{"If-Match": when.Version}, nil
}

func (c *Client) Put(ctx context.Context, key string, body []byte, when object.Condition) error {
	match, err := condition(when)
	if err != nil {
		return err
	}
	header := map[string]string{
		"Content-Type": "application/json", "x-ms-blob-type": "BlockBlob",
		// What everybody may read can be answered from a cache otherwise.
		"x-ms-blob-cache-control": "no-store",
	}
	for name, value := range match {
		header[name] = value
	}
	_, err = c.do(ctx, request{operation: "Put Blob", method: http.MethodPut, key: c.Prefix + key, header: header, body: body})
	if isCondition(err, when) {
		return object.As(object.ErrCondition, err)
	}
	if is(err, 412, leased) {
		return errtext.Errorf("somebody holds a lease on %s, so it cannot be written. That can be a backup or another tool, and tfbraid takes none. "+
			"Find out who holds it, and end it: %w", object.KeyText(key), err)
	}
	return err
}

// isCondition reports whether a write was refused because its condition is
// false. The status alone does not say so: 412 is also what a write gets while
// somebody has a lease on the blob, and 409 what it gets under a policy that
// keeps it. Both would stay, and whoever takes them for a condition reads the
// object and tries again, for ever.
func isCondition(err error, when object.Condition) bool {
	switch {
	case when.Absent:
		// The last is for who may add a blob and not replace one.
		return is(err, 403, "UnauthorizedBlobOverwrite") || is(err, 409, "BlobAlreadyExists") || is(err, 412, "BlobAlreadyExists") || is(err, 412, "ConditionNotMet")
	case when.Version != "":
		return is(err, 412, "ConditionNotMet") || is(err, 404, "BlobNotFound")
	}
	return false
}

// page is an answer to a listing.
type page struct {
	XMLName    xml.Name `xml:"EnumerationResults"`
	NextMarker string
	Blobs      []struct {
		Name string
		// With a hierarchical namespace, a directory is listed as well.
		Type     string `xml:"Properties>ResourceType"`
		Modified string `xml:"Properties>Last-Modified"`
	} `xml:"Blobs>Blob"`
}

func (c *Client) List(ctx context.Context, prefix, after string, visit func(object.Listed)) error {
	query := url.Values{"prefix": {c.Prefix + prefix}}
	if after != "" {
		query.Set("startFrom", c.Prefix+after) // with that key itself, which object passes over
	}
	return c.pages(ctx, query, func(got page) error {
		for _, b := range got.Blobs {
			if b.Type == "directory" {
				continue
			}
			o := object.Listed{Key: strings.TrimPrefix(b.Name, c.Prefix)}
			if at, err := http.ParseTime(b.Modified); err == nil {
				o.Modified = &at
			}
			visit(o)
		}
		return nil
	})
}

// pages calls visit with each page of a listing, until that returns an error.
func (c *Client) pages(ctx context.Context, query url.Values, visit func(page) error) error {
	query.Set("restype", "container")
	query.Set("comp", "list")
	for {
		a, err := c.do(ctx, request{operation: "List Blobs", method: http.MethodGet, query: query})
		if err != nil {
			return err
		}
		var got page
		if err := xml.Unmarshal(bytes.TrimPrefix(a.body, []byte("\ufeff")), &got); err != nil {
			return errtext.Hide("a listing of Azure Blob Storage cannot be read", err)
		}
		if err := visit(got); err != nil {
			return err
		}
		switch got.NextMarker {
		case "":
			return nil
		case query.Get("marker"):
			return errors.New("a listing of Azure Blob Storage does not go on")
		}
		query.Set("marker", got.NextMarker)
	}
}

func (c *Client) Any(ctx context.Context, prefix string) (bool, error) {
	// A page can be empty and not be the last.
	found := errors.New("found")
	err := c.pages(ctx, url.Values{"prefix": {c.Prefix + prefix}, "maxresults": {"1"}}, func(got page) error {
		if len(got.Blobs) > 0 {
			return found
		}
		return nil
	})
	if err == found {
		return true, nil
	}
	return false, err
}

// cannotReplace is the error of a place that would take the reservation of an
// apply, and refuse what the apply has to record afterwards.
func cannotReplace(what errtext.Text, why string) error {
	return errtext.Errorf("%s is under %s, so an object there cannot be replaced, and an apply could not record what it did. "+
		"Use a container without it for the coordinator", what, why)
}

// containerKeepsNothing fails if a policy or a legal hold of the container
// keeps blobs from being replaced, and if the container does not say.
func (c *Client) containerKeepsNothing(ctx context.Context) error {
	a, err := c.do(ctx, request{operation: "Get Container Properties", method: http.MethodHead, query: url.Values{"restype": {"container"}}})
	if errors.Is(err, object.ErrDenied) {
		return fmt.Errorf("a command that writes looks first whether a policy of the container keeps blobs from being replaced, and may not. "+
			"If the role lacks it, give it the action Microsoft.Storage/storageAccounts/blobServices/containers/read: %w", err)
	}
	if err != nil {
		return err
	}
	for name, why := range map[string]string{"x-ms-has-immutability-policy": "a policy for immutable storage", "x-ms-has-legal-hold": "a legal hold"} {
		switch a.header.Get(name) {
		case "false":
		case "true":
			return cannotReplace(errtext.Own("the container"), why)
		default:
			return errors.New("Azure Blob Storage did not say whether a policy of the container keeps blobs from being replaced")
		}
	}
	return nil
}

// replaceable fails if the object itself is kept, by a policy for versions or
// by a lease.
func (c *Client) replaceable(ctx context.Context, key string) error {
	a, err := c.do(ctx, request{operation: "Get Blob Properties", method: http.MethodHead, key: c.Prefix + key})
	if err != nil {
		return err
	}
	name := object.KeyText(key)
	switch {
	case !etag.MatchString(a.header.Get("ETag")):
		// Headers that are left out say "none" only in the properties of the blob.
		return errtext.Errorf("Azure Blob Storage answered with something else than the properties of %s", name)
	case a.header.Get("x-ms-immutability-policy-until-date") != "":
		return cannotReplace(name, "a policy for immutable storage")
	case a.header.Get("x-ms-legal-hold") == "true":
		return cannotReplace(name, "a legal hold")
	case a.header.Get("x-ms-lease-status") == "locked":
		return errtext.Errorf("somebody holds a lease on %s, so it cannot be replaced. That can be a backup or another tool, and tfbraid takes none. "+
			"Find out who holds it, and end it", name)
	}
	return nil
}

// failure is a request that failed. Its methods are those by which errtext
// makes the text for a report, which has nothing that the server said but the
// status and the code.
type failure struct {
	operation string
	status    int    // 0 if there was no answer
	code      string // such as ConditionNotMet
	said      string
	err       error // what kept the request from its answer
}

func (f *failure) Service() string     { return "Azure Blob Storage" }
func (f *failure) Operation() string   { return f.operation }
func (f *failure) HTTPStatusCode() int { return f.status }
func (f *failure) ErrorCode() string   { return f.code }
func (f *failure) Unwrap() error       { return f.err }

func (f *failure) Is(target error) bool { return f.status == 403 && target == object.ErrDenied }

func (f *failure) Error() string {
	text := "Azure Blob Storage " + f.operation + " failed"
	if f.status != 0 {
		text += " with the HTTP status " + strconv.Itoa(f.status)
	}
	for _, more := range []string{f.code, f.said} {
		if more != "" {
			text += ": " + more
		}
	}
	if f.err != nil {
		text += ": " + f.err.Error()
	}
	return text
}

// is reports whether a request was refused with this status and this code.
func is(err error, status int, code string) bool {
	var f *failure
	return errors.As(err, &f) && f.status == status && f.code == code
}

// refused makes the error of an answer that is no success. The code is in a
// header, because an answer to HEAD has no body.
func refused(operation string, r *http.Response) *failure {
	f := &failure{operation: operation, status: r.StatusCode, code: r.Header.Get("x-ms-error-code")}
	text, _ := io.ReadAll(io.LimitReader(r.Body, 16<<10))
	var said struct{ Message string }
	if xml.Unmarshal(bytes.TrimPrefix(text, []byte("\ufeff")), &said) == nil && said.Message != "" {
		f.said = said.Message
	} else {
		f.said = strings.TrimSpace(string(text))
	}
	return f
}
