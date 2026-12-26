package verify

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/footprint"
)

// recorded is a planned change of e2e/predicted, with the keys that v0.3.3
// made of it.
type recorded struct {
	Step, Address, Type string
	Before, After       object
	Unknown, Sensitive  any
	SensitiveBefore     any      `json:"sensitive_before"`
	OwnCreate           []string `json:"own_create"`
	Generated           []string
	Keys                []string // "<mode> <key>"
	Exclusive           bool
}

const recordedFile = "testdata/aws-keys-v0.3.3.jsonl"

func loadRecorded(t *testing.T) []recorded {
	t.Helper()
	data, err := os.ReadFile(recordedFile)
	if err != nil {
		t.Fatal(err)
	}
	var out []recorded
	for i, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		if i == 0 {
			continue // the note
		}
		var r recorded
		d := json.NewDecoder(bytes.NewReader(line))
		d.UseNumber()
		if err := d.Decode(&r); err != nil {
			t.Fatalf("%s:%d: %v", recordedFile, i+1, err)
		}
		out = append(out, r)
	}
	return out
}

func (r recorded) change() Change {
	c := Change{
		Address: r.Address, Type: r.Type, Provider: awsProvider,
		AfterUnknown: r.Unknown, BeforeSensitive: r.SensitiveBefore, AfterSensitive: r.Sensitive,
		OwnCreate: func(a string) bool { return slices.Contains(r.OwnCreate, a) },
		Generated: func(a string) bool { return slices.Contains(r.Generated, a) },
	}
	if r.Before != nil {
		c.Before = r.Before
	}
	if r.After != nil {
		c.After = r.After
	}
	return c
}

// renamed are the types that got a `same_as` after v0.3.3: their keys are made
// under the other type since. Everything else is only ever added to.
var renamed = strings.NewReplacer(
	"/aws_docdb_cluster/", "/aws_rds_cluster/",
	"/aws_neptune_cluster/", "/aws_rds_cluster/",
	"/aws_elasticsearch_domain/", "/aws_opensearch_domain/",
)

// Every key that v0.3.3 made for the changes of e2e/predicted is still made,
// in the same mode, whatever the type. A key that is gone is a conflict that
// nobody finds, now or with a transaction that an older version reserved.
// What came since is counted by type: a new kind of key is meant, or a mistake.
func TestKeysOfV033(t *testing.T) {
	policy := builtinPolicy(t)
	seen, added := map[string]bool{}, map[string]int{}
	for _, r := range loadRecorded(t) {
		seen[r.Type] = true
		claims, why := policy.Keys(r.change())
		if (why != "") != r.Exclusive {
			t.Errorf("%s, %s: exclusive: %q; v0.3.3: %t", r.Step, r.Address, why, r.Exclusive)
			continue
		}
		var now []string
		for _, c := range claims {
			now = append(now, string(c.Mode)+" "+string(c.Key))
		}
		var before []string
		for _, key := range r.Keys {
			before = append(before, renamed.Replace(key))
			if !slices.Contains(now, renamed.Replace(key)) {
				t.Errorf("%s, %s: the key %s is no longer made: %q", r.Step, r.Address, renamed.Replace(key), now)
			}
		}
		for _, key := range now {
			if !slices.Contains(before, key) {
				added[r.Type]++
			}
		}
	}
	for _, typ := range policy.Types() {
		if !seen[typ] && !slices.Contains(notRecorded, typ) {
			t.Errorf("%s has a rule and no recorded change", typ)
		}
	}
	want := []string{
		"aws_db_instance", "aws_db_snapshot", "aws_ecs_cluster", "aws_ecs_cluster_capacity_providers", "aws_ecs_service",
		"aws_kms_replica_external_key", "aws_kms_replica_key", "aws_lambda_event_source_mapping", "aws_lambda_resource_policy",
		"aws_secretsmanager_secret", "aws_secretsmanager_secret_policy", "aws_secretsmanager_secret_rotation", "aws_secretsmanager_secret_version",
	}
	var got []string
	for typ := range added {
		got = append(got, typ)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("new keys for %q, want %q", got, want)
	}
}

// notRecorded are the types with a rule of which v0.3.3 had no plan: the two
// that have their rule since, and one that the emulator refuses to plan.
var notRecorded = []string{"aws_docdb_cluster_instance", "aws_neptune_cluster_instance", "aws_sfn_state_machine"}

// waitSince are the pairs of resources in e2e/predicted of which some changes
// wait for each other and did not with the keys of v0.3.3, with the number of
// pairs of changes and the reason.
var waitSince = map[string]int{
	// The list of capacity providers is the cluster's, which has it once.
	"ecs: aws_ecs_cluster.a and ecs: aws_ecs_cluster_capacity_providers.a": 6,
	// A service is part of the cluster, and the list is w on it.
	"ecs: aws_ecs_cluster_capacity_providers.a and ecs: aws_ecs_service.a": 9,
	// A snapshot is taken of the instance.
	"rds: aws_db_instance.a and rds: aws_db_snapshot.a": 6,
	// Two attempts that create domains of one name, under two types.
	"aws_elasticsearch_domain: aws_elasticsearch_domain.a and aws_opensearch_domain: aws_opensearch_domain.a": 1,
}

// What the keys that came since v0.3.3 cost: every two changes of
// e2e/predicted at two addresses are compared, with the old keys and with the
// new ones. None may run together that waited, and each new wait has a reason.
func TestWhatWaitsSinceV033(t *testing.T) {
	policy := builtinPolicy(t)
	type side struct {
		r        recorded
		old, now *footprint.Footprint
	}
	var sides []side
	for _, r := range loadRecorded(t) {
		if r.Exclusive {
			continue
		}
		var old []footprint.Claim
		for _, key := range r.Keys {
			mode, key, _ := strings.Cut(key, " ")
			old = append(old, footprint.Claim{Key: footprint.Key(key), Mode: footprint.Mode(mode)})
		}
		before, err := footprint.New(old)
		if err != nil {
			t.Fatal(err)
		}
		now, err := footprint.New(mustClaims(t, policy, r.change()))
		if err != nil {
			t.Fatal(err)
		}
		sides = append(sides, side{r, before, now})
	}
	pairs, waited, found := 0, 0, map[string]int{}
	for i, a := range sides {
		for _, b := range sides[i+1:] {
			caseOf := func(r recorded) string { name, _, _ := strings.Cut(r.Step, ","); return name }
			if a.r.Address == b.r.Address && caseOf(a.r) == caseOf(b.r) {
				continue // one resource in two steps
			}
			pairs++
			old, now := len(footprint.Conflicts(a.old, b.old)) > 0, len(footprint.Conflicts(a.now, b.now)) > 0
			switch {
			case old && !now:
				t.Errorf("%s, %s and %s, %s ran apart and run together now", a.r.Step, a.r.Address, b.r.Step, b.r.Address)
			case old:
				waited++
			case now:
				names := []string{caseOf(a.r) + ": " + a.r.Address, caseOf(b.r) + ": " + b.r.Address}
				slices.Sort(names)
				found[names[0]+" and "+names[1]]++
			}
		}
	}
	if !maps.Equal(found, waitSince) {
		t.Errorf("of %d pairs %d waited, and these do since:\n%v\nwant\n%v", pairs, waited, found, waitSince)
	}
}
