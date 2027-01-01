package tx

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

func freshGuard(t *testing.T) (*writeGuard, func() int) {
	t.Helper()
	c := guardStore(t)
	mine := holds(t, c, true, roleClaims(t, "planned")...)
	return guardOf(t, c, true, mine), func() int { return len(footprintOf(t, c, mine)) }
}

// An ID that a value marked sensitive is has no key: a key is published.
func TestASensitiveCreatedIDIsNotClaimed(t *testing.T) {
	g, claims := freshGuard(t)
	before := claims()
	g.Created("aws_iam_role", "hidden-role")
	if claims() != before || len(g.own) != 0 {
		t.Errorf("claimed: %d, %v", claims()-before, g.own)
	}
}

// After the coordinator failed, a created object is not asked about for a
// while, and the report says how many could not be claimed.
func TestCreatedObjectsThatCouldNotBeClaimed(t *testing.T) {
	g, claims := freshGuard(t)
	store := &unheard{Coordinator: g.coordinator, err: errors.New("no route")}
	at := time.Now()
	g.coordinator, g.now = store, func() time.Time { return at }
	before := claims()
	g.Created("aws_vpc", "vpc-1")
	asked := store.loads
	store.err = nil
	g.Created("aws_vpc", "vpc-2")
	if store.loads != asked || claims() != before {
		t.Errorf("asked during the cooldown: %d loads, %d claims", store.loads-asked, claims()-before)
	}
	findings, refused := g.findings(registry.Registry{}, verify.Shown{}, nil)
	if refused || len(findings) != 1 || findings[0].Blocking || !strings.Contains(findings[0].Message, "2 objects that the apply created") {
		t.Errorf("%+v", findings)
	}
}

// Beyond its bound a created object is not claimed, and not the apply's own.
func TestTheBoundOfCreatedObjects(t *testing.T) {
	old := maxMadeObjects
	t.Cleanup(func() { maxMadeObjects = old })
	maxMadeObjects = 2
	g, claims := freshGuard(t)
	before := claims()
	for _, id := range []string{"vpc-1", "vpc-2", "vpc-3"} {
		g.Created("aws_vpc", id)
	}
	if claims() != before+2 || len(g.own) != 2 {
		t.Errorf("%d claimed, own %v", claims()-before, g.own)
	}
}

// Where the status of the holders could not be read at the end, none is waited
// for: it may have stopped since.
func TestARefusalWithoutTheStatusOfTheHolder(t *testing.T) {
	c := guardStore(t)
	other := holds(t, c, true, roleClaims(t, "app")...)
	g := guardOf(t, c, true, holds(t, c, true, roleClaims(t, "planned")...))
	if !writeRole(g, "app", false) {
		t.Fatal("not refused")
	}
	g.unread = true
	findings, _ := g.findings(registry.Registry{}, verify.Shown{}, []string{"tfbraid", "apply"})
	actions := findings[0].NextActions
	if len(actions) != 2 || actions[0].Action != "ask_human" || actions[0].Command != nil || actions[1].Action != "ask_human" ||
		!strings.Contains(findings[0].Message, "could not be read") || strings.Contains(findings[0].Message, other+" is ") {
		t.Errorf("%+v", findings[0])
	}
}

// A service that the plan writes and to which no write call came is said.
func TestWritesThatWereNotSeen(t *testing.T) {
	const aws = "registry.terraform.io/hashicorp/aws"
	writes := []discover.Write{
		{Type: "aws_iam_user", Provider: aws, Action: "create"}, {Type: "aws_s3_bucket", Provider: aws, Action: "update"},
		{Type: "aws_vpc", Provider: aws, Action: "delete"}, {Type: "aws_subnet", Provider: aws, Action: "forget"},
		{Type: "aws_lambda_function", Provider: aws, Action: "create"},
		{Type: "terraform_data", Provider: "terraform.io/builtin/terraform", Action: "create"},
	}
	got := unseenWrites(writes, map[string]int{"S3": 1})
	if len(got) != 1 || got[0].Code != "UNPREDICTED_CALL" || got[0].Blocking || !strings.Contains(got[0].Message, "of EC2 and IAM,") {
		t.Errorf("%+v", got)
	}
	if got := unseenWrites(writes, map[string]int{"S3": 1, "IAM": 2, "EC2": 1}); len(got) != 0 {
		t.Errorf("%+v", got)
	}
}
