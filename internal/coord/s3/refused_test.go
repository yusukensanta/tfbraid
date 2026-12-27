package s3

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/yusukensanta/tfbraid/internal/coord/s3/s3test"
	"github.com/yusukensanta/tfbraid/internal/errtext"
)

// Only an answer that says "not allowed" shows that somebody is kept out.
func TestRefused(t *testing.T) {
	store := s3test.New(t)
	keys := store.NewKeys("engine")
	keys.Set(t, "")
	store.Put("bucket/p/registry.json", []byte("{}"))
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })
	for name, tt := range map[string]struct {
		key    string
		may    string // the operations that the role may do
		status int
		code   string
		want   string // "" if the check passes
		asks   int
	}{
		"refused":                       {key: "p/registry.json", asks: 1},
		"may list, and not read":        {key: "p/registry.json", may: "LIST", asks: 1},
		"may read":                      {key: "p/registry.json", may: "GET", want: "can read", asks: 1},
		"missing, and may not list":     {key: "p/gone", may: "GET", asks: 1},
		"missing, and may list":         {key: "p/gone", may: "GET LIST", want: "s3:ListBucket", asks: 1},
		"unknown access key":            {status: 403, code: "InvalidAccessKeyId", want: "do not work", asks: 1},
		"wrong secret":                  {status: 403, code: "SignatureDoesNotMatch", want: "do not work", asks: 1},
		"expired":                       {status: 400, code: "ExpiredToken", want: "do not work", asks: 3},
		"a clock that is wrong":         {status: 403, code: "RequestTimeTooSkewed", want: "do not work", asks: 1},
		"403 for a reason of its own":   {status: 403, code: "AllAccessDisabled", want: "nothing shows", asks: 1},
		"403 without a code":            {status: 403, want: "nothing shows", asks: 1},
		"another region":                {status: 301, code: "PermanentRedirect", want: "nothing shows", asks: 1},
		"no such bucket":                {status: 404, code: "NoSuchBucket", want: "nothing shows", asks: 1},
		"a store that fails, each time": {status: 503, code: "SlowDown", want: "nothing shows", asks: 3},
		"the word with another status":  {status: 500, code: "AccessDenied", want: "nothing shows", asks: 3},
	} {
		t.Run(name, func(t *testing.T) {
			store.May = func(_, op, _ string) bool { return strings.Contains(tt.may, op) }
			store.Answer = func(string, string, string) (int, string) { return tt.status, tt.code }
			store.Take()
			if tt.key == "" {
				tt.key = "p/registry.json"
			}
			err := Refused(ctx, client, "bucket", tt.key)
			if (err == nil) != (tt.want == "") || err != nil && !strings.Contains(err.Error(), tt.want) {
				t.Errorf("%v; want %q", err, tt.want)
			}
			asked := store.Take()
			for _, r := range asked {
				if r.Op != "GET" {
					t.Errorf("it does more than read: %+v", r)
				}
			}
			if len(asked) != tt.asks {
				t.Errorf("%d requests; want %d", len(asked), tt.asks)
			}
			if err != nil {
				for _, text := range []string{err.Error(), errtext.Public(err)} {
					if strings.Contains(text, keys.ID) || strings.Contains(text, "made up") {
						t.Errorf("a key, or what the store said: %s", text)
					}
				}
				if strings.Contains(errtext.Public(err), "bucket/") {
					t.Errorf("the report names the place: %s", errtext.Public(err))
				}
			}
		})
	}
	store.Answer = nil
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := Refused(canceled, client, "bucket", "p/registry.json"); err != context.Canceled {
		t.Errorf("canceled: %v", err)
	}
}

// The objects are those that a coordinator has.
func TestGuarded(t *testing.T) {
	f, client := newFake(t)
	if _, err := open(t, client).DigestKey(ctx); err != nil {
		t.Fatal(err)
	}
	keys := Guarded(prefix)
	if len(keys) != 2 {
		t.Fatal(keys)
	}
	for _, key := range keys {
		if _, ok := f.objects[key]; !ok {
			t.Errorf("no coordinator has %s", key)
		}
	}
}

// TestRefusedRealStore asks a real store, with credentials that may read and
// with some that may not: those of the profiles that the variables name. The
// object must exist.
func TestRefusedRealStore(t *testing.T) {
	object, may, mayNot := os.Getenv("TFBRAID_S3_TEST_OBJECT"), os.Getenv("TFBRAID_S3_TEST_MAY"), os.Getenv("TFBRAID_S3_TEST_MAY_NOT")
	if object == "" || may == "" || mayNot == "" {
		t.Skip("TFBRAID_S3_TEST_OBJECT, TFBRAID_S3_TEST_MAY, and TFBRAID_S3_TEST_MAY_NOT are not set")
	}
	bucket, key, _ := strings.Cut(object, "/")
	for profile, refused := range map[string]bool{may: false, mayNot: true} {
		cfg, err := config.LoadDefaultConfig(ctx, config.WithSharedConfigProfile(profile))
		if err != nil {
			t.Fatal(err)
		}
		client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = os.Getenv("AWS_ENDPOINT_URL") != "" })
		if err := Refused(ctx, client, bucket, key); (err == nil) != refused {
			t.Errorf("profile %s: %v", profile, err)
		}
	}
}
