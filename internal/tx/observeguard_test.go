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
	"github.com/yusukensanta/tfbraid/internal/verify"
)

// inIAM calls IAM of moto itself, so that a test can make and look at objects
// that no state manages.
func inIAM(t *testing.T, action string, values ...string) (status int, body string) {
	t.Helper()
	return inService(t, "iam.amazonaws.com", "iam", "2010-05-08", action, values...)
}

func inService(t *testing.T, host, service, version, action string, values ...string) (status int, body string) {
	t.Helper()
	form := url.Values{"Action": {action}, "Version": {version}}
	for i := 0; i+1 < len(values); i += 2 {
		form.Set(values[i], values[i+1])
	}
	r, err := http.NewRequest("POST", "http://"+host+"/", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20260101/us-east-1/"+service+"/aws4_request, SignedHeaders=host, Signature=0")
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
					Observe: true, ObserveWrites: true, Enforce: c.enforce, Log: &log},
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

// inEC2 is inIAM for EC2, and returns the first value of the element of the
// answer.
func inEC2(t *testing.T, element, action string, values ...string) string {
	t.Helper()
	status, body := inService(t, "ec2.us-east-1.amazonaws.com", "ec2", "2016-11-15", action, values...)
	_, rest, found := strings.Cut(body, "<"+element+">")
	value, _, _ := strings.Cut(rest, "<")
	if status != http.StatusOK || !found {
		t.Fatalf("%s: %d %s", action, status, body)
	}
	return value
}

// An ordinary apply of the aws provider into a VPC, a subnet, and a group that
// another transaction reads: enforce refuses nothing and reports nothing. What
// it adds are claims on the five objects that it creates and whose IDs no plan
// knows, and on the route of the new table.
func TestObserveAnOrdinaryApply(t *testing.T) {
	ctx := boundedTest(t)
	engineBinary(t)
	emulatedAWS(t)
	name := "tfbraid-ordinary-" + strings.ToLower(newID(time.Now()))
	vpc := inEC2(t, "vpcId", "CreateVpc", "CidrBlock", "10.20.0.0/16")
	subnet := inEC2(t, "subnetId", "CreateSubnet", "VpcId", vpc, "CidrBlock", "10.20.1.0/24")
	group := inEC2(t, "groupId", "CreateSecurityGroup", "VpcId", vpc, "GroupName", name, "GroupDescription", "shared")
	f := newFixture(t, ".", "", map[string]string{"main.tf": `terraform {
  required_providers {
    aws = { source = "hashicorp/aws" }
  }
}
provider "aws" {}
`})
	lock, err := os.ReadFile(filepath.Join(f.root, lockFile))
	if err != nil {
		t.Fatal(err)
	}
	f.commit(map[string]string{lockFile: string(lock)})
	f.branch("change", map[string]string{"new.tf": `resource "aws_route_table" "new" {
  vpc_id = "` + vpc + `"
}
resource "aws_route_table_association" "new" {
  route_table_id = aws_route_table.new.id
  subnet_id      = "` + subnet + `"
}
resource "aws_eip" "new" {
  domain = "vpc"
}
resource "aws_nat_gateway" "new" {
  subnet_id     = "` + subnet + `"
  allocation_id = aws_eip.new.id
}
resource "aws_route" "new" {
  route_table_id         = aws_route_table.new.id
  destination_cidr_block = "0.0.0.0/0"
  nat_gateway_id         = aws_nat_gateway.new.id
}
resource "aws_vpc_security_group_ingress_rule" "new" {
  security_group_id = "` + group + `"
  cidr_ipv4         = "10.0.0.0/8"
  ip_protocol       = "tcp"
  from_port         = 443
  to_port           = 443
}
resource "aws_instance" "new" {
  ami                    = "ami-12c6146b"
  instance_type          = "t3.micro"
  subnet_id              = "` + subnet + `"
  vpc_security_group_ids = ["` + group + `"]
  tags                   = { Name = "` + name + `" }
}
resource "aws_iam_role" "new" {
  name = "` + name + `"
  assume_role_policy = jsonencode({
    Version   = "2012-10-17"
    Statement = [{ Effect = "Allow", Action = "sts:AssumeRole", Principal = { Service = "ec2.amazonaws.com" } }]
  })
}
resource "aws_iam_role_policy" "new" {
  name = "in"
  role = aws_iam_role.new.name
  policy = jsonencode({
    Version   = "2012-10-17"
    Statement = [{ Effect = "Allow", Action = "s3:ListAllMyBuckets", Resource = "*" }]
  })
}
resource "aws_iam_instance_profile" "new" {
  name = "` + name + `"
  role = aws_iam_role.new.name
}
`})
	db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	var read []footprint.Claim
	for typ, id := range map[string]string{"aws_vpc": vpc, "aws_subnet": subnet, "aws_security_group": group} {
		read = append(read, builtinPolicy(t).Read("aws", typ, id, false, "test")...)
	}
	holds(t, db, true, read...)
	var log bytes.Buffer
	rep, err := Apply(ctx, ApplyOptions{
		PlanOptions: PlanOptions{Dir: f.root, Base: "main", Head: "change", Engine: f.bin, Coordinator: db, PRRef: "o/r#1",
			Observe: true, ObserveWrites: true, Enforce: true, Log: &log},
		AutoApprove: true, Actor: registry.Actor{Kind: "agent", Name: "test"},
	})
	if err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	if rep.Result != report.OK || slices.ContainsFunc(rep.Findings, func(f report.Finding) bool {
		return f.Code == "UNPREDICTED_CALL" || f.Code == "REAL_RESOURCE"
	}) {
		t.Errorf("%s %+v\n%s", rep.Result, rep.Findings, log.String())
	}
	reg, _, err := db.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tx, _ := reg.Find(rep.Transaction.ID)
	var added []string
	for _, c := range tx.Claims {
		if strings.HasPrefix(c.Reason, verify.ObservedWrite) {
			added = append(added, string(c.Key))
		}
	}
	var of []string
	for _, key := range added {
		typ, _, _ := strings.Cut(strings.TrimPrefix(key, "real:aws/"), "/")
		of = append(of, typ)
	}
	slices.Sort(of)
	if strings.Join(of, " ") != "aws_eip aws_instance aws_nat_gateway aws_route aws_route_table aws_vpc_security_group_ingress_rule" {
		t.Errorf("added: %q", added)
	}
	// Every call of this apply is one that the proxy knows: a provider that
	// comes to send a parameter which the table does not name shows here.
	if !strings.Contains(log.String(), "write calls of the apply were seen, of which 0 could not be decoded") {
		t.Errorf("not every write of the apply was decoded:\n%s", log.String())
	}
}

// An endpoint of the provider's own, over plain HTTP on this machine, leads its
// writes around the proxy. The apply says that it saw none of them.
func TestObserveAWriteThatGoesAroundTheProxy(t *testing.T) {
	ctx := boundedTest(t)
	engineBinary(t)
	emulatedAWS(t)
	name := "tfbraid-around-" + strings.ToLower(newID(time.Now()))
	f := newFixture(t, ".", "", map[string]string{"main.tf": `terraform {
  required_providers {
    aws = { source = "hashicorp/aws" }
  }
}
provider "aws" {
  endpoints {
    iam = "` + os.Getenv("TFBRAID_TEST_MOTO") + `"
  }
}
`})
	lock, err := os.ReadFile(filepath.Join(f.root, lockFile))
	if err != nil {
		t.Fatal(err)
	}
	f.commit(map[string]string{lockFile: string(lock)})
	f.branch("change", map[string]string{"new.tf": `resource "aws_iam_user" "new" { name = "` + name + `" }
`})
	db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	var log bytes.Buffer
	rep, err := Apply(ctx, ApplyOptions{
		PlanOptions: PlanOptions{Dir: f.root, Base: "main", Head: "change", Engine: f.bin, Coordinator: db, PRRef: "o/r#1",
			Observe: true, ObserveWrites: true, Enforce: true, Log: &log},
		AutoApprove: true, Actor: registry.Actor{Kind: "agent", Name: "test"},
	})
	if err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	if rep.Result != report.OK || !slices.ContainsFunc(rep.Findings, func(f report.Finding) bool {
		return f.Code == "UNPREDICTED_CALL" && !f.Blocking && strings.Contains(f.Message, "of IAM, and no write call")
	}) {
		t.Errorf("%s %+v\n%s", rep.Result, rep.Findings, log.String())
	}
}
