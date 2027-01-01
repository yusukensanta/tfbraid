package tx

import (
	"bytes"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// inIAM calls IAM of moto itself, so that a test can make and look at objects
// that no state manages.
func inIAM(t *testing.T, action string, values ...string) (status int, body string) {
	t.Helper()
	form := url.Values{"Action": {action}, "Version": {"2010-05-08"}}
	for i := 0; i+1 < len(values); i += 2 {
		form.Set(values[i], values[i+1])
	}
	r, err := http.NewRequest("POST", "http://iam.amazonaws.com/", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20260101/us-east-1/iam/aws4_request, SignedHeaders=host, Signature=0")
	answer, err := toEmulator(strings.TrimPrefix(os.Getenv("TFBRAID_TEST_MOTO"), "http://")).RoundTrip(r)
	if err != nil {
		t.Fatal(err)
	}
	defer answer.Body.Close()
	data, err := io.ReadAll(answer.Body)
	if err != nil {
		t.Fatal(err)
	}
	return answer.StatusCode, string(data)
}

// The aws provider writes what its plan had not predicted, since the policy of
// the repository lacks the rule for it: "enforce" refuses the write of what
// another transaction holds, and "observe" sends it on and says so.
func TestObserveTheWritesOfAnApply(t *testing.T) {
	for _, c := range []struct {
		name    string
		user    bool // a create, of a user; else an attachment to a role
		enforce bool
	}{
		{name: "enforce refuses an attachment", enforce: true},
		{name: "enforce refuses a create", user: true, enforce: true},
		{name: "observe sends it on"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := boundedTest(t)
			engineBinary(t)
			emulatedAWS(t)
			name := "tfbraid-guard-" + strings.ToLower(newID(time.Now()))
			trust := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"ec2.amazonaws.com"}}]}`
			document := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:ListAllMyBuckets","Resource":"*"}]}`
			if !c.user {
				for _, call := range [][]string{
					{"CreateRole", "RoleName", name, "AssumeRolePolicyDocument", trust},
					{"CreatePolicy", "PolicyName", name, "PolicyDocument", document},
				} {
					if status, body := inIAM(t, call[0], call[1:]...); status != http.StatusOK {
						t.Fatalf("%s: %d %s", call[0], status, body)
					}
				}
			}
			f := newFixture(t, ".", "", map[string]string{
				"main.tf": `terraform {
  required_providers {
    aws = { source = "hashicorp/aws" }
  }
}
provider "aws" {}
`,
				// The rules of these two types, without what they touch and how
				// they are named.
				".tfbraid/policy.yaml": "version: 1\nrules:\n  - type: aws_iam_role_policy_attachment\n  - type: aws_iam_user\n",
			})
			lock, err := os.ReadFile(filepath.Join(f.root, lockFile))
			if err != nil {
				t.Fatal(err)
			}
			f.commit(map[string]string{lockFile: string(lock)})
			resource, typ := `resource "aws_iam_role_policy_attachment" "new" {
  role       = "`+name+`"
  policy_arn = "arn:aws:iam::123456789012:policy/`+name+`"
}
`, "aws_iam_role"
			if c.user {
				resource, typ = `resource "aws_iam_user" "new" { name = "`+name+`" }
`, "aws_iam_user"
			}
			f.branch("change", map[string]string{"new.tf": resource})
			db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			other := holds(t, db, true, builtinPolicy(t).Written("aws", typ, name, true, footprint.Write, "IAM")...)

			var log bytes.Buffer
			rep, err := Apply(ctx, ApplyOptions{
				PlanOptions: PlanOptions{Dir: f.root, Base: "main", Head: "change", Engine: f.bin, Coordinator: db, PRRef: "o/r#1",
					Observe: true, Enforce: c.enforce, Log: &log},
				AutoApprove: true, Actor: registry.Actor{Kind: "agent", Name: "test"},
			})
			if err != nil {
				t.Fatalf("%v\n%s", err, log.String())
			}
			reg, _, err := db.Load(ctx)
			if err != nil {
				t.Fatal(err)
			}
			tx, _ := reg.Find(rep.Transaction.ID)

			code, status := "UNPREDICTED_CALL", registry.Committed
			if c.enforce {
				code, status = "REAL_RESOURCE", registry.Partial
			}
			at := slices.IndexFunc(rep.Findings, func(f report.Finding) bool { return f.Code == code })
			if at < 0 || tx.Status != status {
				t.Fatalf("%s, %+v\n%s", tx.Status, rep.Findings, log.String())
			}
			if found := rep.Findings[at]; found.Blocking != c.enforce || len(found.ConflictsWith) != 1 || found.ConflictsWith[0].Tx != other {
				t.Errorf("%+v", found)
			}
			switch {
			case c.user:
				if status, body := inIAM(t, "GetUser", "UserName", name); status != http.StatusNotFound {
					t.Errorf("the user was made: %d %s", status, body)
				}
			default:
				status, body := inIAM(t, "ListAttachedRolePolicies", "RoleName", name)
				if status != http.StatusOK || strings.Contains(body, "<PolicyArn>") == c.enforce {
					t.Errorf("enforce %v, and the role has: %d %s", c.enforce, status, body)
				}
			}
		})
	}
}
