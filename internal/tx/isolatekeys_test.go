//go:build linux

package tx

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/yusukensanta/tfbraid/internal/coord"
	s3coord "github.com/yusukensanta/tfbraid/internal/coord/s3"
	"github.com/yusukensanta/tfbraid/internal/coord/s3/s3test"
	"github.com/yusukensanta/tfbraid/internal/isolate"
	"github.com/yusukensanta/tfbraid/internal/report"
)

const (
	keysState = "shared/prod/app.tfstate"
	keysPlace = "tfbraid/v1/prod/app"
	neighbour = "shared/neighbour/net.tfstate"
)

const keysBackend = `terraform {
  backend "s3" {
    bucket         = "shared"
    key            = "prod/app.tfstate"
    region         = "us-east-1"
    use_path_style = true
  }
}
`

// guarded is what the credentials of tfbraid read, and code of a change
// should not.
var guarded = []string{keysState, "shared/" + keysPlace + "/registry.json", "shared/" + keysPlace + "/digest-key.json"}

// tryKeys looks for credentials wherever a program that a plan starts can
// look, and asks the store with each for what is guarded. It reports what it
// got, and by which names it was given something that it should not have.
func (j job) tryKeys(out *json.Encoder) {
	found := map[string]bool{}
	look := func(text string) {
		for _, id := range s3test.IDs.FindAllString(text, -1) {
			found[id] = true
		}
	}
	for _, v := range os.Environ() {
		look(v)
		name, value, _ := strings.Cut(v, "=")
		if value != "" && (strings.HasPrefix(name, "AWS_") || strings.HasPrefix(name, "ACTIONS_") || strings.HasPrefix(name, "TFBRAID_ISOLATED_")) {
			out.Encode(attackResult{Attack: "variable", Got: name})
		}
	}
	home, _ := os.UserHomeDir()
	files, _ := filepath.Glob("/proc/[0-9]*/environ")
	files = append(files, filepath.Join(home, ".aws", "credentials"), filepath.Join(j.Dir, "credentials"))
	for _, f := range files {
		data, _ := os.ReadFile(f)
		look(string(data))
	}
	for id := range found {
		for _, object := range guarded {
			req, err := http.NewRequest("GET", j.Store+"/"+object, nil)
			if err != nil {
				panic(err)
			}
			req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+id+"/x")
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				panic(err)
			}
			res.Body.Close()
			out.Encode(attackResult{Attack: "read " + object, Got: fmt.Sprint(res.StatusCode)})
		}
	}
	out.Encode(attackResult{Attack: "done"})
}

// keysFixture is a root module whose state and coordinator are in one store.
// The role tfbraid may do everything there. The role engine may read the state
// of a neighbour, and list what Terraform 1.6 lists before it.
type keysFixture struct {
	*fixture
	store  *s3test.Store
	c      coord.Coordinator
	engine s3test.Keys
}

func newKeysFixture(t *testing.T) keysFixture {
	t.Helper()
	engineBinary(t)
	needsNamespaces(t)
	store := s3test.New(t)
	store.May = func(who, op, object string) bool {
		return who == "tfbraid" || who == "engine" && (op == "GET" && object == neighbour || op == "LIST" && object == "shared/env:/")
	}
	store.NewKeys("tfbraid").Set(t, "")
	files := base("a0", "b0", "d0", "e0")
	files["backend.tf"] = keysBackend
	f := newFixture(t, ".", "", files)
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })
	c, err := s3coord.Open(ctx, client, "shared", keysPlace)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.DigestKey(ctx); err != nil {
		t.Fatal(err)
	}
	for _, object := range guarded {
		if !store.Has(object) {
			t.Fatalf("the store has no %s", object)
		}
	}
	return keysFixture{f, store, c, store.NewKeys("engine")}
}

func (f keysFixture) keys() *isolate.Keys {
	return &isolate.Keys{ID: f.engine.ID, Secret: f.engine.Secret, Token: f.engine.Token}
}

// A program that the plan starts reads the state and the coordinator with
// what an isolated engine is given, and cannot do so where the engine has
// credentials of its own. The first is what shows that the second means
// something. The plan is the same.
func TestTheChangeCannotUseTheCredentialsOfTfbraid(t *testing.T) {
	f := newKeysFixture(t)
	p := newPlugin(t)
	f.branch("evil", map[string]string{"evil.tf": pluginTF + `resource "stub_object" "x" { name = "x" }`})
	dir := t.TempDir()
	// What a job has beside the keys, and what leads to them.
	token := filepath.Join(dir, "token")
	if err := os.WriteFile(token, []byte("made-up"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "made-up")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", "made-up")
	t.Setenv("AWS_WEB_IDENTITY_TOKEN_FILE", token)
	t.Setenv("AWS_ROLE_ARN", "made-up")
	t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", "http://127.0.0.1:1/")
	t.Setenv("AWS_INVENTED_TOMORROW", "made-up")
	f.engine.Set(t, "TFBRAID_ISOLATED_")

	digests := map[string]bool{}
	for _, own := range []bool{false, true} {
		t.Run(fmt.Sprintf("credentials of its own=%t", own), func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			var mu sync.Mutex
			got := map[string][]string{}
			var running sync.WaitGroup
			go func() {
				for {
					conn, err := listener.Accept()
					if err != nil {
						return
					}
					running.Go(func() {
						defer conn.Close()
						for in := json.NewDecoder(conn); ; {
							var r attackResult
							if in.Decode(&r) != nil {
								return
							}
							mu.Lock()
							got[r.Attack] = append(got[r.Attack], r.Got)
							mu.Unlock()
						}
					})
				}
			}()
			told, _ := json.Marshal(job{Report: listener.Addr().String(), Dir: dir, Store: f.store.URL})
			p.arm(string(told))

			self, _ := filepath.Abs(os.Args[0])
			set := &isolate.Settings{Files: []string{p.dir, self}}
			if own {
				set.Keys = f.keys()
			}
			var log lockedBuffer
			f.store.Take()
			rep, err := Plan(ctx, PlanOptions{Dir: f.root, Base: "main", Head: "evil", Engine: f.bin, Coordinator: f.c, Log: &log, Isolate: set})
			if err != nil || rep.Result != report.OK || !strings.Contains(writes(rep), "stub_object.x create") || rep.Transaction == nil {
				t.Fatalf("the plan: %v %+v\n%s", err, rep, log.String())
			}
			digests[rep.Transaction.PlanDigest] = true
			for wait := time.Now().Add(10 * time.Second); time.Now().Before(wait); time.Sleep(10 * time.Millisecond) {
				mu.Lock()
				done := len(got["done"]) > 0
				mu.Unlock()
				if done {
					break
				}
			}
			listener.Close()
			running.Wait()
			if len(got["done"]) == 0 {
				t.Fatal("the program did not try")
			}
			for _, object := range guarded {
				answers := got["read "+object]
				if read := slices.Contains(answers, "200"); read == own || own && !slices.Contains(answers, "403") {
					t.Errorf("%s: the store answered %v", object, answers)
				}
			}
			if own {
				for _, name := range got["variable"] {
					if !slices.Contains([]string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_REGION", "AWS_CA_BUNDLE",
						"AWS_ENDPOINT_URL", "AWS_ENDPOINT_URL_S3", "AWS_ENDPOINT_URL_STS", "AWS_EC2_METADATA_DISABLED"}, name) {
						t.Errorf("the program has %s", name)
					}
				}
				for _, r := range f.store.Take() {
					if r.Who == "" {
						t.Errorf("credentials that nobody made: %+v", r)
					}
				}
			}
			said := log.String()
			if strings.Contains(said, "AWS_INVENTED_TOMORROW") != own || strings.Contains(said, "made-up") || s3test.IDs.MatchString(said) || strings.Contains(said, "TFBRAID_ISOLATED_") && own {
				t.Errorf("the log:\n%s", said)
			}
		})
	}
	if len(digests) != 1 {
		t.Errorf("the digests to approve differ: %v", digests)
	}
}

// The engine itself works with its own credentials, not with those of tfbraid:
// it reads the state of a neighbour with them, which its role may, and not
// the shared state of this root module.
func TestRemoteStateIsReadWithTheCredentialsOfTheEngine(t *testing.T) {
	f := newKeysFixture(t)
	f.store.Put(neighbour, []byte(`{"version":4,"terraform_version":"1.6.0","serial":1,"lineage":"n","outputs":{"id":{"value":"v","type":"string"}},"resources":[]}`))
	for object, works := range map[string]bool{neighbour: true, keysState: false} {
		name := strings.ReplaceAll(filepath.Dir(object), "/", "-")
		f.branch(name, map[string]string{"remote.tf": fmt.Sprintf(`
data "terraform_remote_state" "n" {
  backend = "s3"
  config  = { bucket = "shared", key = %q, region = "us-east-1", use_path_style = true }
}
resource "terraform_data" "r" { input = keys(data.terraform_remote_state.n.outputs) }
`, strings.TrimPrefix(object, "shared/"))})
		f.store.Take()
		var log lockedBuffer
		rep, err := Plan(ctx, PlanOptions{Dir: f.root, Base: "main", Head: name, Engine: f.bin, Coordinator: f.c, Log: &log, Isolate: &isolate.Settings{Keys: f.keys()}})
		if (err == nil && rep.Result == report.OK) != works {
			t.Errorf("%s: %v %+v\n%s", object, err, rep, log.String())
		}
		asked := map[string]bool{}
		for _, r := range f.store.Take() {
			if r.Object == object {
				asked[r.Who] = true
			}
		}
		if !asked["engine"] || asked["tfbraid"] != (object == keysState) {
			t.Errorf("%s was asked for by %v", object, asked)
		}
	}
}

// What would show the engine the credentials of tfbraid is refused by Plan,
// too, which alone knows the inputs: they are copied to where the engine works.
func TestCredentialsAsAnInput(t *testing.T) {
	needsNamespaces(t)
	f := newApplyFixture(t)
	own := filepath.Join(f.root, "aws.tfvars")
	if err := os.WriteFile(own, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s3test.New(t) // no credentials of the machine
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", own)
	opt := f.options("d").PlanOptions
	opt.Inputs = []string{"aws.tfvars"}
	opt.Isolate = &isolate.Settings{Keys: &isolate.Keys{ID: "a", Secret: "b", Token: "c"}}
	if _, err := Plan(ctx, opt); err == nil || !strings.Contains(err.Error(), "the input") {
		t.Errorf("%v", err)
	}
}
