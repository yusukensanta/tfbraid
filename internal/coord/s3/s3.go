// Package s3 is a coordinator in an S3 bucket: the requests for the objects of
// package object. It needs a store with conditional writes and strongly
// consistent reads, and the permissions s3:GetObject, s3:PutObject, and
// s3:ListBucket.
package s3

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/object"
	"github.com/yusukensanta/tfbraid/internal/errtext"
)

// store is the coordinator at a place.
type store struct {
	*object.Store
	place
}

// place is where the objects of a coordinator are. It is their object.Backend.
type place struct {
	client         *s3.Client
	bucket, prefix string
}

var (
	_ coord.Coordinator = (*store)(nil)
	_ object.Backend    = place{}
)

// Option is a setting of a coordinator.
type Option = object.Option

// Log makes the coordinator say what costs time and does not change an answer.
func Log(logf func(format string, args ...any)) Option { return object.Log(logf) }

// Open opens the coordinator whose objects start with prefix, and creates it if
// needed. It fails if the store does not honor conditional writes.
func Open(ctx context.Context, client *s3.Client, bucket, prefix string, options ...Option) (coord.Coordinator, error) {
	return at(ctx, client, bucket, prefix, object.Open, options)
}

// OpenReadOnly opens the coordinator for a command that only reads. It is
// object.OpenReadOnly, with what that says of coord.ErrNoLog.
func OpenReadOnly(ctx context.Context, client *s3.Client, bucket, prefix string, options ...Option) (coord.Coordinator, error) {
	return at(ctx, client, bucket, prefix, object.OpenReadOnly, options)
}

// OpenForPlan is OpenReadOnly with the one write that a plan is allowed: see
// object.OpenForPlan.
func OpenForPlan(ctx context.Context, client *s3.Client, bucket, prefix string, options ...Option) (coord.Coordinator, error) {
	return at(ctx, client, bucket, prefix, object.OpenForPlan, options)
}

type opener func(context.Context, object.Backend, ...Option) (*object.Store, error)

func at(ctx context.Context, client *s3.Client, bucket, prefix string, open opener, options []Option) (coord.Coordinator, error) {
	p := place{client: client, bucket: bucket, prefix: strings.Trim(prefix, "/") + "/"}
	if p.prefix == "/" {
		return nil, errors.New("open S3 coordinator: empty prefix")
	}
	s, err := open(ctx, p, options...)
	if s == nil {
		return nil, err
	}
	return &store{s, p}, err
}

func (p place) About() object.About {
	return object.About{
		Place:  "s3://" + p.bucket + "/" + p.prefix,
		Never:  `"00000000000000000000000000000000"`,
		Absent: "If-None-Match", Version: "If-Match",
	}
}

// Get returns the ETag as the version. It is made from the content, which is
// why every write of the registry has an ID in it.
func (p place) Get(ctx context.Context, key string) ([]byte, string, error) {
	out, err := p.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &p.bucket, Key: aws.String(p.prefix + key)})
	if status(err) == 404 && !isNoSuchBucket(err) {
		return nil, "", object.As(object.ErrMissing, err)
	}
	if err != nil {
		return nil, "", kind(err)
	}
	defer out.Body.Close()
	body, err := io.ReadAll(out.Body)
	if err != nil {
		return nil, "", errtext.Errorf("read %s: %w", object.KeyText(key), err)
	}
	if aws.ToString(out.ETag) == "" {
		return nil, "", errtext.Errorf("%s has no ETag", object.KeyText(key))
	}
	return body, *out.ETag, nil
}

// Put leaves it to the SDK to repeat a request whose response was lost.
func (p place) Put(ctx context.Context, key string, body []byte, when object.Condition) error {
	if err := when.Check(); err != nil {
		return err
	}
	in := &s3.PutObjectInput{
		Bucket: &p.bucket, Key: aws.String(p.prefix + key), Body: bytes.NewReader(body),
		ContentType: aws.String("application/json"),
	}
	if when.Absent {
		in.IfNoneMatch = aws.String("*")
	} else if when.Version != "" {
		in.IfMatch = &when.Version
	}
	_, err := p.client.PutObject(ctx, in)
	switch status(err) {
	case 412:
		return object.As(object.ErrCondition, err)
	case 409:
		// Another write of this object got in the way. Nothing was stored and
		// the condition may still be true. The SDK does not repeat these.
		return object.As(object.ErrBusy, err)
	}
	return kind(err)
}

func (p place) List(ctx context.Context, prefix, after string, visit func(object.Listed)) error {
	in := &s3.ListObjectsV2Input{Bucket: &p.bucket, Prefix: aws.String(p.prefix + prefix)}
	if after != "" {
		in.StartAfter = aws.String(p.prefix + after)
	}
	pages := s3.NewListObjectsV2Paginator(p.client, in)
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return kind(err)
		}
		for _, o := range page.Contents {
			visit(object.Listed{Key: strings.TrimPrefix(aws.ToString(o.Key), p.prefix), Modified: o.LastModified})
		}
	}
	return nil
}

func (p place) Any(ctx context.Context, prefix string) (bool, error) {
	out, err := p.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: &p.bucket, Prefix: aws.String(p.prefix + prefix), MaxKeys: aws.Int32(1)})
	if err != nil {
		return false, kind(err)
	}
	return len(out.Contents) > 0, nil
}

// kind marks an error by which the store said that something is not allowed.
func kind(err error) error {
	if status(err) == 403 {
		return object.As(object.ErrDenied, err)
	}
	return err
}

// status returns the HTTP status of a failed request, or 0.
func status(err error) int {
	var response interface{ HTTPStatusCode() int }
	if errors.As(err, &response) {
		return response.HTTPStatusCode()
	}
	return 0
}

func isNoSuchBucket(err error) bool {
	var api interface{ ErrorCode() string }
	return errors.As(err, &api) && api.ErrorCode() == "NoSuchBucket"
}

// Guarded are the objects of a coordinator that code of a change must not
// read with credentials that are meant to keep it away: the registry, and
// the key of the digests, for which a policy can have a line of its own.
func Guarded(prefix string) []string {
	prefix = strings.Trim(prefix, "/") + "/"
	return []string{prefix + "registry.json", prefix + object.DigestKeyName}
}

// Refused asks for an object with a client that must not get it, and returns
// nil only if the store said that this is not allowed. It reads nothing of an
// object that it does get. Every other answer is an error, since it does not
// show that the client is kept out:
//
//   - The object is there, or the store says that it is not, which S3 tells
//     only those who may list the bucket. This one may read, or no answer
//     says that it may not.
//   - The store does not take the credentials themselves. It says that with
//     the status 403, too, and it is no word about what they may do.
//   - Anything else, such as a network that fails.
//
// The errors have the status and the code of the answer and none of its text,
// which can name the role and the account.
func Refused(ctx context.Context, client *s3.Client, bucket, key string) error {
	name := errtext.Name("s3://" + bucket + "/" + key)
	out, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: &bucket, Key: &key})
	if err == nil {
		out.Body.Close()
		return errtext.Errorf("the credentials of the engine can read %s, so the code of the change could. "+
			"Give the engine a role without rights there", name)
	}
	var api interface{ ErrorCode() string }
	code := ""
	if errors.As(err, &api) {
		code = api.ErrorCode()
	}
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case status(err) == 403 && code == "AccessDenied":
		return nil
	case status(err) == 404 && !isNoSuchBucket(err):
		return errtext.Errorf("the store told the credentials of the engine that %s does not exist, and it tells that only to who may list the bucket. "+
			"So nothing shows that they could not read it once it is there. "+
			"Take s3:ListBucket from the role of the engine, or limit it by s3:prefix to what the engine needs", name)
	case slices.Contains(badCredentials, code):
		return errtext.Errorf("the credentials of the engine do not work, so nothing shows what they may read. "+
			"The store did not take them when they asked for %s: %s", name, code)
	}
	return errtext.Errorf("nothing shows that the credentials of the engine cannot read %s: %s", name, errtext.Public(err))
}

// badCredentials are the codes by which S3 says that it does not take the
// credentials, or the signature that was made with them.
var badCredentials = []string{
	"InvalidAccessKeyId", "SignatureDoesNotMatch", "ExpiredToken", "InvalidToken", "TokenRefreshRequired", "RequestTimeTooSkewed",
}
