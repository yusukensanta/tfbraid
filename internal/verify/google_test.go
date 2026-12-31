package verify

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/footprint"
)

// These tests are about the rules in builtin.yaml for the provider
// hashicorp/google. No engine can install that provider where they were
// written, and nothing here ran against Google Cloud. What stands in for it:
//
//   - the schema of the provider, as its own code gives it over the plugin
//     protocol (testdata/google-schema.json);
//   - the plans that the provider itself makes, asked in the same way, of new
//     objects and of a few updates (testdata/google-plans.json). They show what
//     a plan knows of project, region, and zone, and in which form it has the
//     name of a parent;
//   - what the provider stores after an apply, which was read in its source
//     and is written here by hand, in the changes of objects that exist.
//
// testdata/googleplan/main.go says how the two files are written.

const (
	googleProvider   = "registry.terraform.io/hashicorp/google"
	googleSchemaFile = "testdata/google-schema.json"
	googlePlansFile  = "testdata/google-plans.json"
	googleHelp       = "see internal/verify/testdata/googleplan/main.go for how to write " + googleSchemaFile + " and " + googlePlansFile + " again"
	googleDoc        = "../../docs/policy-gcp.md"
)

func googleTypes(policy *Policy) []string { return typesOf(policy, "google_") }

func TestBuiltinMatchesGoogleSchema(t *testing.T) {
	policy := builtinPolicy(t)
	if len(googleTypes(policy)) == 0 {
		t.Fatal("the built-in policy has no rules for hashicorp/google")
	}
	matchesSchema(t, policy, loadSchema(t, googleSchemaFile, "hashicorp/google"), googleTypes(policy), googleSchemaFile, googleHelp)
}

// googlePlan is one entry of google-plans.json: a configuration, and what the
// provider plans for it. Prior is the state of an object that exists, for the
// plan of an update.
type googlePlan struct {
	Name           string         `json:"name"`
	Type           string         `json:"type"`
	Config         map[string]any `json:"config"`
	Prior          any            `json:"prior"`
	After          any            `json:"after"`
	AfterUnknown   any            `json:"after_unknown"`
	AfterSensitive any            `json:"after_sensitive"`
}

// change is the write that an engine would report for the plan. The
// configuration is constants, so an argument is left out exactly when the
// case does not have it.
func (p googlePlan) change(address string) Change {
	return Change{
		Address: address, Type: p.Type, Provider: googleProvider,
		Before: p.Prior, After: p.After, AfterUnknown: p.AfterUnknown, AfterSensitive: p.AfterSensitive,
		Generated: func(attribute string) bool {
			top, _, _ := strings.Cut(attribute, ".")
			_, set := p.Config[top]
			return !set
		},
	}
}

func loadGooglePlans(t *testing.T) (plans map[string]googlePlan, version string) {
	t.Helper()
	data, err := os.ReadFile(googlePlansFile)
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Provider string       `json:"provider"`
		Version  string       `json:"version"`
		Plans    []googlePlan `json:"plans"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatalf("%s: %v", googlePlansFile, err)
	}
	if file.Provider != "hashicorp/google" || file.Version == "" || len(file.Plans) == 0 {
		t.Fatalf("%s: want the provider hashicorp/google, a version, and plans; got %q, %q, %d plans", googlePlansFile, file.Provider, file.Version, len(file.Plans))
	}
	plans = map[string]googlePlan{}
	for _, p := range file.Plans {
		if _, twice := plans[p.Name]; twice || p.Name == "" || p.After == nil {
			t.Fatalf("%s: the case %q is there twice, has no name, or has no plan; %s", googlePlansFile, p.Name, googleHelp)
		}
		plans[p.Name] = p
	}
	return plans, file.Version
}

// googleKeys returns the claims of a write as "mode key", without the scope,
// which is real:google/ for every one of them.
func googleKeys(t *testing.T, policy *Policy, c Change) []string {
	t.Helper()
	claims, why := policy.Keys(c)
	if why != "" {
		t.Fatalf("%s takes the whole state: %s", c.Address, why)
	}
	var out []string
	for _, claim := range claims {
		key, ok := strings.CutPrefix(string(claim.Key), "real:google/")
		if !ok {
			t.Fatalf("%s: the key %s is not in the scope of the provider", c.Address, claim.Key)
		}
		out = append(out, string(claim.Mode)+" "+key)
	}
	return out
}

// The keys and modes of each rule, from what the provider plans. Every type
// with a rule has a plan here, and every plan its keys: a new rule, or a new
// case, fails until somebody has read what it claims.
func TestBuiltinGooglePlans(t *testing.T) {
	policy := builtinPolicy(t)
	plans, version := loadGooglePlans(t)
	if schema := loadSchema(t, googleSchemaFile, "hashicorp/google"); schema.Version != version {
		t.Errorf("%s is of version %s and %s of %s; %s", googleSchemaFile, schema.Version, googlePlansFile, version, googleHelp)
	}
	want := map[string][]string{
		"the policy of a project": {
			"w google_project_iam_policy/p2",
		},
		"a binding of a project": {
			"c google_project_iam_policy/p2",
			"w google_project_iam_binding/project=p2,role=roles%2Fviewer",
		},
		"a member of a project": {
			"c google_project_iam_policy/p2",
			"c google_project_iam_binding/project=p2,role=roles%2Fviewer",
		},
		"a member of another role": {
			"c google_project_iam_policy/p2",
			"c google_project_iam_binding/project=p2,role=roles%2Feditor",
		},
		"a member of another project": {
			"c google_project_iam_policy/p3",
			"c google_project_iam_binding/project=p3,role=roles%2Fviewer",
		},
		"the audit configuration of a service": {
			"c google_project_iam_policy/p2",
			"w google_project_iam_audit_config/project=p2,service=allServices",
		},
		"a service account": {
			"c google_service_account/account_id=app",
			"w google_service_account/project=p1,account_id=app",
		},
		"a service account in a named project": {
			"c google_service_account/account_id=app",
			"w google_service_account/project=p2,account_id=app",
		},
		"the policy of a service account": {
			"w google_service_account_iam_policy/projects/p1/serviceAccounts/app@p1.iam.gserviceaccount.com",
		},
		"a binding of a service account": {
			"c google_service_account_iam_policy/projects/p1/serviceAccounts/app@p1.iam.gserviceaccount.com",
			"w google_service_account_iam_binding/service_account_id=projects%2Fp1%2FserviceAccounts%2Fapp@p1.iam.gserviceaccount.com,role=roles%2Fiam.serviceAccountUser",
		},
		"a member of a service account": {
			"c google_service_account_iam_policy/projects/p1/serviceAccounts/app@p1.iam.gserviceaccount.com",
			"c google_service_account_iam_binding/service_account_id=projects%2Fp1%2FserviceAccounts%2Fapp@p1.iam.gserviceaccount.com,role=roles%2Fiam.serviceAccountUser",
		},
		"a service of a project": {
			"c google_project_service/service=run.googleapis.com",
			"w google_project_service/project=p1,service=run.googleapis.com",
		},
		"a service of a named project": {
			"c google_project_service/service=run.googleapis.com",
			"w google_project_service/project=p1,service=run.googleapis.com",
		},
		"a network": {
			"w google_compute_network/n",
			"c google_compute_network/name=n",
			"w google_compute_network/project=p1,name=n",
		},
		"a subnetwork, its network by name": {
			"c google_compute_network/n",
			"w google_compute_subnetwork/name=s",
		},
		"a subnetwork in a named region, its network by self_link": {
			"c google_compute_network/https://www.googleapis.com/compute/v1/projects/p1/global/networks/n",
			"c google_compute_subnetwork/name=s",
			"w google_compute_subnetwork/project=p1,region=europe-west1,name=s",
		},
		"a firewall rule, its network by id": {
			"c google_compute_network/projects/p1/global/networks/n",
			"c google_compute_firewall/name=f",
			"w google_compute_firewall/project=p1,name=f",
		},
		"a route, its network by name": {
			"c google_compute_network/n",
			"c google_compute_route/name=r",
			"w google_compute_route/project=p1,name=r",
		},
		"an address": {
			"w google_compute_address/name=a",
		},
		"an address in a named region": {
			"c google_compute_address/name=a",
			"w google_compute_address/project=p1,region=europe-west1,name=a",
		},
		"a global address": {
			"c google_compute_global_address/name=a",
			"w google_compute_global_address/project=p1,name=a",
		},
		"a disk": {
			"w google_compute_disk/name=d",
		},
		"a disk in a named zone": {
			"c google_compute_disk/name=d",
			"w google_compute_disk/project=p1,zone=europe-west1-b,name=d",
		},
		"a bucket": {
			"w google_storage_bucket/name=b",
		},
		"an object": {
			"c google_storage_bucket/b",
			"w google_storage_bucket_object/bucket=b,name=dir%2Fk",
		},
		"the ACL of a bucket": {
			"c google_storage_bucket/b",
			"w google_storage_bucket_acl/b",
		},
		"an entry of the ACL of a bucket": {
			"c google_storage_bucket/b",
			"c google_storage_bucket_acl/b",
			"w google_storage_bucket_access_control/bucket=b,entity=allUsers",
		},
		"a zone": {
			"w google_dns_managed_zone/z",
			"c google_dns_managed_zone/name=z",
			"w google_dns_managed_zone/project=p1,name=z",
		},
		"a record set": {
			"c google_dns_managed_zone/z",
			"c google_dns_record_set/managed_zone=z,name=www.example.com.,type=A",
			"c google_dns_record_set/managed_zone=z,name=www.example.com,type=A",
			"c google_dns_record_set/managed_zone=z,name=,type=A",
			"c google_dns_record_set/managed_zone=z,name=www,type=A",
			"c google_dns_record_set/managed_zone=z,name=www.example,type=A",
			"w google_dns_record_set/project=p1,managed_zone=z,name=www.example.com.,type=A",
			"w google_dns_record_set/project=p1,managed_zone=z,name=www.example.com,type=A",
			"c google_dns_record_set/project=p1,managed_zone=z,name=,type=A",
			"c google_dns_record_set/project=p1,managed_zone=z,name=www,type=A",
			"c google_dns_record_set/project=p1,managed_zone=z,name=www.example,type=A",
		},
		"a record set in upper case, its zone by id": {
			"c google_dns_managed_zone/projects/p1/managedZones/z",
			"c google_dns_record_set/managed_zone=projects%2Fp1%2FmanagedZones%2Fz,name=WWW.Example.com.,type=A",
			"c google_dns_record_set/managed_zone=projects%2Fp1%2FmanagedZones%2Fz,name=www.example.com,type=A",
			"c google_dns_record_set/managed_zone=projects%2Fp1%2FmanagedZones%2Fz,name=,type=A",
			"c google_dns_record_set/managed_zone=projects%2Fp1%2FmanagedZones%2Fz,name=www,type=A",
			"c google_dns_record_set/managed_zone=projects%2Fp1%2FmanagedZones%2Fz,name=www.example,type=A",
			"w google_dns_record_set/project=p1,managed_zone=projects%2Fp1%2FmanagedZones%2Fz,name=WWW.Example.com.,type=A",
			"w google_dns_record_set/project=p1,managed_zone=projects%2Fp1%2FmanagedZones%2Fz,name=www.example.com,type=A",
			"c google_dns_record_set/project=p1,managed_zone=projects%2Fp1%2FmanagedZones%2Fz,name=,type=A",
			"c google_dns_record_set/project=p1,managed_zone=projects%2Fp1%2FmanagedZones%2Fz,name=www,type=A",
			"c google_dns_record_set/project=p1,managed_zone=projects%2Fp1%2FmanagedZones%2Fz,name=www.example,type=A",
		},
		"a database instance": {
			"w google_sql_database_instance/db",
			"c google_sql_database_instance/name=db",
			"w google_sql_database_instance/project=p1,name=db",
		},
		"a database instance without a name": {},
		"a database": {
			"w google_sql_database_instance/db",
			"c google_sql_database/instance=db,name=app",
			"w google_sql_database/project=p1,instance=db,name=app",
		},
		"a database user": {
			"c google_sql_database_instance/db",
			"c google_sql_user/instance=db,name=u",
			"w google_sql_user/project=p1,instance=db,name=u",
		},
		"a cluster": {
			"w google_container_cluster/c",
			"w google_container_cluster/name=c",
		},
		"a cluster in a named location": {
			"w google_container_cluster/c",
			"c google_container_cluster/name=c",
			"w google_container_cluster/project=p1,location=europe-west1,name=c",
		},
		"a node pool, its cluster by name": {
			"c google_container_cluster/c",
			"w google_container_node_pool/cluster=c,name=np",
		},
		"a node pool, its cluster by id": {
			"c google_container_cluster/projects/p1/locations/europe-west1/clusters/c",
			"c google_container_node_pool/cluster=projects%2Fp1%2Flocations%2Feurope-west1%2Fclusters%2Fc,name=np",
			"w google_container_node_pool/project=p1,location=europe-west1,cluster=projects%2Fp1%2Flocations%2Feurope-west1%2Fclusters%2Fc,name=np",
		},
		"a topic": {
			"c google_pubsub_topic/name=t",
			"w google_pubsub_topic/project=p1,name=t",
		},
		"a subscription": {
			"c google_pubsub_subscription/name=s",
			"w google_pubsub_subscription/project=p1,name=s",
		},
		"a key ring": {
			"c google_kms_key_ring/location=global,name=kr",
			"w google_kms_key_ring/project=p1,location=global,name=kr",
		},
		"a key": {
			"c google_kms_key_ring/projects/p1/locations/global/keyRings/kr",
			"w google_kms_crypto_key/key_ring=projects%2Fp1%2Flocations%2Fglobal%2FkeyRings%2Fkr,name=k",
		},
		"a secret": {
			"w google_secret_manager_secret/s",
			"c google_secret_manager_secret/secret_id=s",
			"w google_secret_manager_secret/project=p1,secret_id=s",
		},
		"a version of a secret, by its id": {
			"c google_secret_manager_secret/projects/p1/secrets/s",
		},
		"a version of a secret, by its short name": {
			"c google_secret_manager_secret/s",
		},
		"a service of Cloud Run": {
			"c google_cloud_run_v2_service/location=us-central1,name=svc",
			"w google_cloud_run_v2_service/project=p1,location=us-central1,name=svc",
		},
		"a dataset": {
			"w google_bigquery_dataset/ds",
			"c google_bigquery_dataset/dataset_id=ds",
			"w google_bigquery_dataset/project=p1,dataset_id=ds",
		},
		"a table": {
			"c google_bigquery_dataset/ds",
			"c google_bigquery_table/dataset_id=ds,table_id=t",
			"w google_bigquery_table/project=p1,dataset_id=ds,table_id=t",
		},
		"an update of a network": {
			"w google_compute_network/projects/p1/global/networks/n",
			"w google_compute_network/n",
			"w google_compute_network/https://www.googleapis.com/compute/v1/projects/p1/global/networks/n",
			"c google_compute_network/name=n",
			"w google_compute_network/project=p1,name=n",
		},
		"an update of a firewall rule, its network by name and as the state has it": {
			"w google_compute_firewall/projects/p1/global/firewalls/f",
			"c google_compute_network/https://www.googleapis.com/compute/v1/projects/p1/global/networks/n",
			"c google_compute_firewall/name=f",
			"w google_compute_firewall/project=p1,name=f",
		},
		"an update of a bucket": {
			"w google_storage_bucket/b",
			"w google_storage_bucket/https://www.googleapis.com/storage/v1/b/b",
			"w google_storage_bucket/name=b",
		},
	}
	planned := map[string]bool{}
	for name, p := range plans {
		planned[p.Type] = true
		if _, listed := policy.Rule(p.Type); !listed {
			t.Errorf("%s: the case %q is of %s, which has no rule", googlePlansFile, name, p.Type)
		}
		w, ok := want[name]
		if !ok {
			t.Errorf("the case %q has no keys in this test; it claims:\n%s", name, strings.Join(googleKeys(t, policy, p.change(p.Type+".a")), "\n"))
			continue
		}
		if got := googleKeys(t, policy, p.change(p.Type+".a")); !slices.Equal(got, w) {
			t.Errorf("%s:\n got %q\nwant %q", name, got, w)
		}
		// No rule names what the plan of its own type cannot have.
		if unfit := policy.Unfit(p.change(p.Type + ".a")); len(unfit) > 0 {
			t.Errorf("%s: the planned object does not fit %v of the rule", name, unfit)
		}
	}
	for name := range want {
		if _, ok := plans[name]; !ok {
			t.Errorf("this test has keys for %q, and %s has no such case", name, googlePlansFile)
		}
	}
	for _, typ := range googleTypes(policy) {
		if !planned[typ] {
			t.Errorf("%s has a rule and no plan in %s; %s", typ, googlePlansFile, googleHelp)
		}
	}
}

// existing is the write of an object that exists and stays: an update in
// place, with the values that the provider stores. They are written from its
// source: no state of a real object was seen.
func existing(typ string, state object) Change {
	return Change{Address: typ + ".old", Type: typ, Provider: googleProvider, Before: state, After: state}
}

// gone is its delete.
func gone(typ string, state object) Change {
	return Change{Address: typ + ".old", Type: typ, Provider: googleProvider, Before: state}
}

// Two changes to one real object under different addresses are reported as
// REAL_RESOURCE, and changes to two different objects are not (issue #41).
// The first change of each pair is planned by the provider; the second is
// another plan of it, or the change of an object that exists.
func TestBuiltinGoogleOneObject(t *testing.T) {
	policy := builtinPolicy(t)
	plans, _ := loadGooglePlans(t)
	plan := func(name string) Change {
		t.Helper()
		p, ok := plans[name]
		if !ok {
			t.Fatalf("%s has no case %q", googlePlansFile, name)
		}
		return p.change(p.Type + ".new")
	}
	const selfLink = "https://www.googleapis.com/compute/v1/projects/p1/global/networks/n"
	network := object{"id": "projects/p1/global/networks/n", "project": "p1", "name": "n", "self_link": selfLink}
	other := object{"id": "projects/p1/global/networks/m", "project": "p1", "name": "m", "self_link": "https://www.googleapis.com/compute/v1/projects/p1/global/networks/m"}
	firewall := func(network string) object {
		return object{"id": "projects/p1/global/firewalls/g", "project": "p1", "name": "g", "network": network,
			"self_link": "https://www.googleapis.com/compute/v1/projects/p1/global/firewalls/g"}
	}
	bucket := object{"id": "b", "name": "b", "project": "p1", "self_link": "https://www.googleapis.com/storage/v1/b/b"}
	zone := object{"id": "projects/p1/managedZones/z", "project": "p1", "name": "z", "dns_name": "example.com."}
	secret := object{"id": "projects/p1/secrets/s", "project": "p1", "secret_id": "s", "name": "projects/1234/secrets/s"}
	cluster := object{"id": "projects/p1/locations/europe-west1/clusters/c", "project": "p1", "location": "europe-west1", "name": "c"}
	instance := object{"id": "db", "project": "p1", "name": "db", "region": "us-central1", "self_link": "https://sqladmin.googleapis.com/sql/v1beta4/projects/p1/instances/db"}
	dataset := object{"id": "projects/p1/datasets/ds", "project": "p1", "dataset_id": "ds"}
	keyRing := object{"id": "projects/p1/locations/global/keyRings/kr", "project": "p1", "location": "global", "name": "kr"}
	const together, conflict = false, true
	for _, tt := range []struct {
		name string
		a, b Change
		want bool
	}{
		// IAM: the example of the issue.
		{"two members of one project", plan("a member of a project"), plan("a member of another role"), together},
		{"two members of one role", plan("a member of a project"), plan("a member of a project"), together},
		{"a member, and the binding of its role", plan("a member of a project"), plan("a binding of a project"), conflict},
		{"a member, and the binding of another role", plan("a member of another role"), plan("a binding of a project"), together},
		{"two bindings of one role", plan("a binding of a project"), plan("a binding of a project"), conflict},
		{"a member, and the policy of its project", plan("a member of a project"), plan("the policy of a project"), conflict},
		{"a binding, and the policy of its project", plan("a binding of a project"), plan("the policy of a project"), conflict},
		{"an audit configuration, and the policy of its project", plan("the audit configuration of a service"), plan("the policy of a project"), conflict},
		{"an audit configuration, and a binding", plan("the audit configuration of a service"), plan("a binding of a project"), together},
		{"a member, and the policy of another project", plan("a member of another project"), plan("the policy of a project"), together},
		{"a member of a service account, and its policy", plan("a member of a service account"), plan("the policy of a service account"), conflict},
		{"a member of a service account, and the binding of its role", plan("a member of a service account"), plan("a binding of a service account"), conflict},
		{"a member of a service account, and a member of a project", plan("a member of a service account"), plan("a member of a project"), together},

		// A network in the three forms that name it.
		{"a new subnetwork by name, and an update of its network", plan("a subnetwork, its network by name"), existing("google_compute_network", network), conflict},
		{"a new subnetwork by self_link, and an update of its network", plan("a subnetwork in a named region, its network by self_link"), existing("google_compute_network", network), conflict},
		{"a new firewall rule by id, and the delete of its network", plan("a firewall rule, its network by id"), gone("google_compute_network", network), conflict},
		{"a new route by name, and an update of its network", plan("a route, its network by name"), existing("google_compute_network", network), conflict},
		{"a firewall rule as the state has it, and an update of its network", gone("google_compute_firewall", firewall(selfLink)), plan("an update of a network"), conflict},
		{"an update of a firewall rule, and an update of its network", plan("an update of a firewall rule, its network by name and as the state has it"), plan("an update of a network"), conflict},
		{"a new firewall rule, and a firewall rule that exists, in one network", plan("a firewall rule, its network by id"), existing("google_compute_firewall", firewall(selfLink)), together},
		{"a new subnetwork, and a new route, in one network", plan("a subnetwork, its network by name"), plan("a route, its network by name"), together},
		{"a new subnetwork, and an update of another network", plan("a subnetwork, its network by name"), existing("google_compute_network", other), together},
		{"a new firewall rule, and the delete of another network", plan("a firewall rule, its network by id"), gone("google_compute_network", other), together},

		// Two new objects of one name.
		{"two new networks of one name", plan("a network"), plan("a network"), conflict},
		{"two new subnetworks of one name, one without its region", plan("a subnetwork, its network by name"), plan("a subnetwork in a named region, its network by self_link"), conflict},
		{"two new addresses of one name, one without its region", plan("an address"), plan("an address in a named region"), conflict},
		{"two new addresses of one name in one region", plan("an address in a named region"), plan("an address in a named region"), conflict},
		{"two new disks of one name, one without its zone", plan("a disk"), plan("a disk in a named zone"), conflict},
		{"two new clusters of one name, one without its location", plan("a cluster"), plan("a cluster in a named location"), conflict},
		{"two new service accounts of one name in one project", plan("a service account"), plan("a service account"), conflict},
		{"two new service accounts of one name in two projects", plan("a service account"), plan("a service account in a named project"), together},
		{"one service of one project, twice", plan("a service of a project"), plan("a service of a named project"), conflict},
		{"two new buckets of one name", plan("a bucket"), plan("a bucket"), conflict},
		{"an address, and a global address, of one name", plan("an address"), plan("a global address"), together},
		{"a topic, and a subscription", plan("a topic"), plan("a subscription"), together},

		// A bucket and what is in it.
		{"a new object, and an update of its bucket", plan("an object"), plan("an update of a bucket"), conflict},
		{"a new object, and the delete of its bucket", plan("an object"), gone("google_storage_bucket", bucket), conflict},
		{"one object, twice", plan("an object"), plan("an object"), conflict},
		{"an object, and an entry of the ACL", plan("an object"), plan("an entry of the ACL of a bucket"), together},
		{"an entry of the ACL, and the ACL", plan("an entry of the ACL of a bucket"), plan("the ACL of a bucket"), conflict},
		{"the ACL, twice", plan("the ACL of a bucket"), plan("the ACL of a bucket"), conflict},
		{"an object, and the ACL", plan("an object"), plan("the ACL of a bucket"), together},

		// DNS.
		{"a new record set, and an update of its zone", plan("a record set"), existing("google_dns_managed_zone", zone), conflict},
		{"a new record set by the id of its zone, and the delete of the zone", plan("a record set in upper case, its zone by id"), gone("google_dns_managed_zone", zone), conflict},
		{"one record set, twice", plan("a record set"), plan("a record set"), conflict},
		{"a record set, and an update of another zone", plan("a record set"), existing("google_dns_managed_zone", object{"id": "projects/p1/managedZones/y", "project": "p1", "name": "y", "dns_name": "example.org."}), together},
		{"a record set, and one of its name in upper case", plan("a record set"), existing("google_dns_record_set", object{"id": "projects/p1/managedZones/z/rrsets/WWW.example.com./A", "project": "p1", "managed_zone": "z", "name": "WWW.example.com.", "type": "A"}), conflict},

		// What belongs to an instance, a cluster, a key ring, a secret, a dataset.
		{"a new database, and an update of its instance", plan("a database"), existing("google_sql_database_instance", instance), conflict},
		{"a new user, and an update of its instance", plan("a database user"), existing("google_sql_database_instance", instance), conflict},
		{"a new database, and a new user, of one instance", plan("a database"), plan("a database user"), conflict},
		{"two new instances, one of them without a name", plan("a database instance"), plan("a database instance without a name"), together},
		{"two new instances of one name", plan("a database instance"), plan("a database instance"), conflict},
		{"a new node pool by name, and an update of its cluster", plan("a node pool, its cluster by name"), existing("google_container_cluster", cluster), conflict},
		{"a new node pool by id, and an update of its cluster", plan("a node pool, its cluster by id"), existing("google_container_cluster", cluster), conflict},
		{"a new key, and the change of its key ring", plan("a key"), existing("google_kms_key_ring", keyRing), conflict},
		{"a new version by id, and an update of its secret", plan("a version of a secret, by its id"), existing("google_secret_manager_secret", secret), conflict},
		{"a new version by the short name, and an update of its secret", plan("a version of a secret, by its short name"), existing("google_secret_manager_secret", secret), conflict},
		{"two new versions of one secret", plan("a version of a secret, by its id"), plan("a version of a secret, by its id"), together},
		{"a new table, and an update of its dataset", plan("a table"), existing("google_bigquery_dataset", dataset), conflict},
		{"one table, twice", plan("a table"), plan("a table"), conflict},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Two transactions, each with its own address for what it writes.
			tt.a.Address, tt.b.Address = "module.one."+tt.a.Address, "module.two."+tt.b.Address
			mine, err := footprint.New(mustClaims(t, policy, tt.a))
			if err != nil {
				t.Fatal(err)
			}
			theirs, err := footprint.New(mustClaims(t, policy, tt.b))
			if err != nil {
				t.Fatal(err)
			}
			for _, cs := range [][]footprint.Conflict{footprint.Conflicts(mine, theirs), footprint.Conflicts(theirs, mine)} {
				if (len(cs) > 0) != tt.want {
					t.Errorf("conflicts: %+v; want a conflict: %v", cs, tt.want)
				}
				for _, c := range cs {
					if c.Code != footprint.RealResource {
						t.Errorf("the conflict on %s has the code %s, want %s", c.Mine.Key, c.Code, footprint.RealResource)
					}
				}
			}
		})
	}
}

// What a plan of the provider does not show, and the rules rely on: the form
// in which the state has the name of a parent, and a secret that is named by
// its `name`, which has the number of the project. Each is claimed by the
// parent itself.
func TestBuiltinGoogleFormsOfAName(t *testing.T) {
	policy := builtinPolicy(t)
	meets := func(child, parent Change) bool {
		t.Helper()
		mine, err := footprint.New(mustClaims(t, policy, child))
		if err != nil {
			t.Fatal(err)
		}
		theirs, err := footprint.New(mustClaims(t, policy, parent))
		if err != nil {
			t.Fatal(err)
		}
		return len(footprint.Conflicts(mine, theirs)) > 0 && len(footprint.Conflicts(theirs, mine)) > 0
	}
	for _, tt := range []struct {
		name          string
		child, parent Change
	}{
		{"a subnetwork, by the self_link that the state has",
			gone("google_compute_subnetwork", object{"id": "projects/p/regions/r/subnetworks/s", "project": "p", "region": "r", "name": "s", "network": "https://www.googleapis.com/compute/v1/projects/p/global/networks/n"}),
			existing("google_compute_network", object{"id": "projects/p/global/networks/n", "project": "p", "name": "n", "self_link": "https://www.googleapis.com/compute/v1/projects/p/global/networks/n"})},
		{"a version, by the name of its secret",
			Change{Address: "google_secret_manager_secret_version.new", Type: "google_secret_manager_secret_version", Provider: googleProvider,
				After: object{"secret": "projects/1234/secrets/s"}, AfterUnknown: object{"id": true}},
			existing("google_secret_manager_secret", object{"id": "projects/p/secrets/s", "project": "p", "secret_id": "s", "name": "projects/1234/secrets/s"})},
		{"a version, by the id that the state has",
			gone("google_secret_manager_secret_version", object{"id": "projects/1234/secrets/s/versions/1", "secret": "projects/p/secrets/s"}),
			existing("google_secret_manager_secret", object{"id": "projects/p/secrets/s", "project": "p", "secret_id": "s", "name": "projects/1234/secrets/s"})},
		{"an entry of the ACL, by the self_link of its bucket",
			Change{Address: "google_storage_bucket_access_control.new", Type: "google_storage_bucket_access_control", Provider: googleProvider,
				After: object{"bucket": "https://www.googleapis.com/storage/v1/b/b", "entity": "allUsers"}, AfterUnknown: object{"id": true}},
			existing("google_storage_bucket", object{"id": "b", "name": "b", "self_link": "https://www.googleapis.com/storage/v1/b/b"})},
		{"a key, by the id of its key ring that the state has",
			gone("google_kms_crypto_key", object{"id": "projects/p/locations/global/keyRings/kr/cryptoKeys/k", "key_ring": "projects/p/locations/global/keyRings/kr", "name": "k"}),
			existing("google_kms_key_ring", object{"id": "projects/p/locations/global/keyRings/kr", "project": "p", "location": "global", "name": "kr"})},
	} {
		if !meets(tt.child, tt.parent) {
			t.Errorf("%s: its change does not meet a change of the parent", tt.name)
		}
	}
	// A new object has no self_link and no name of the API yet, and that is
	// no reason to take the whole state: the entry says `unset: none`. If the
	// configuration cannot be asked, it is one.
	plans, _ := loadGooglePlans(t)
	for _, name := range []string{"a network", "a bucket", "a secret", "a database instance without a name"} {
		c := plans[name].change("x.new")
		if _, why := policy.Keys(c); why != "" {
			t.Errorf("%s: takes the whole state: %s", name, why)
		}
		c.Generated = nil
		if _, why := policy.Keys(c); why == "" {
			t.Errorf("%s: an attribute that the plan does not know is passed over although nothing says that the configuration leaves it out", name)
		}
	}
	// A replacement claims the object that goes away by all of its names.
	replaced := plans["a network"].change("google_compute_network.n")
	replaced.Before, replaced.Replaced = object{"id": "projects/p1/global/networks/n", "project": "p1", "name": "n", "self_link": "https://www.googleapis.com/compute/v1/projects/p1/global/networks/n"}, true
	if got := googleKeys(t, policy, replaced); !slices.Contains(got, "w google_compute_network/https://www.googleapis.com/compute/v1/projects/p1/global/networks/n") {
		t.Errorf("a replaced network does not claim the self_link of the one that goes away: %q", got)
	}
}

// The mode of every entry that names a parent.
func TestBuiltinGoogleClasses(t *testing.T) {
	policy := builtinPolicy(t)
	const together, conflict = false, true
	tests := []struct {
		a, b, on string
		want     bool
	}{
		{"google_project_iam_member", "google_project_iam_member", "google_project_iam_policy", together},
		{"google_project_iam_member", "google_project_iam_binding", "google_project_iam_policy", together},
		{"google_project_iam_binding", "google_project_iam_audit_config", "google_project_iam_policy", together},
		{"google_project_iam_member", "google_project_iam_policy", "google_project_iam_policy", conflict},
		{"google_project_iam_binding", "google_project_iam_policy", "google_project_iam_policy", conflict},
		{"google_project_iam_audit_config", "google_project_iam_policy", "google_project_iam_policy", conflict},
		{"google_project_iam_policy", "google_project_iam_policy", "google_project_iam_policy", conflict},
		{"google_service_account_iam_member", "google_service_account_iam_binding", "google_service_account_iam_policy", together},
		{"google_service_account_iam_member", "google_service_account_iam_policy", "google_service_account_iam_policy", conflict},
		{"google_service_account_iam_binding", "google_service_account_iam_policy", "google_service_account_iam_policy", conflict},

		{"google_compute_subnetwork", "google_compute_firewall", "google_compute_network", together},
		{"google_compute_firewall", "google_compute_route", "google_compute_network", together},
		{"google_compute_subnetwork", "google_compute_network", "google_compute_network", conflict},
		{"google_compute_firewall", "google_compute_network", "google_compute_network", conflict},
		{"google_compute_route", "google_compute_network", "google_compute_network", conflict},

		{"google_storage_bucket_object", "google_storage_bucket_object", "google_storage_bucket", together},
		{"google_storage_bucket_object", "google_storage_bucket_acl", "google_storage_bucket", together},
		{"google_storage_bucket_object", "google_storage_bucket", "google_storage_bucket", conflict},
		{"google_storage_bucket_acl", "google_storage_bucket", "google_storage_bucket", conflict},
		{"google_storage_bucket_access_control", "google_storage_bucket", "google_storage_bucket", conflict},
		{"google_storage_bucket_access_control", "google_storage_bucket_access_control", "google_storage_bucket_acl", together},
		{"google_storage_bucket_access_control", "google_storage_bucket_acl", "google_storage_bucket_acl", conflict},

		{"google_dns_record_set", "google_dns_record_set", "google_dns_managed_zone", together},
		{"google_dns_record_set", "google_dns_managed_zone", "google_dns_managed_zone", conflict},

		// Cloud SQL runs one operation on an instance at a time.
		{"google_sql_user", "google_sql_user", "google_sql_database_instance", together},
		{"google_sql_database", "google_sql_database", "google_sql_database_instance", conflict},
		{"google_sql_database", "google_sql_user", "google_sql_database_instance", conflict},
		{"google_sql_user", "google_sql_database_instance", "google_sql_database_instance", conflict},

		{"google_container_node_pool", "google_container_node_pool", "google_container_cluster", together},
		{"google_container_node_pool", "google_container_cluster", "google_container_cluster", conflict},
		{"google_kms_crypto_key", "google_kms_crypto_key", "google_kms_key_ring", together},
		{"google_kms_crypto_key", "google_kms_key_ring", "google_kms_key_ring", conflict},
		{"google_secret_manager_secret_version", "google_secret_manager_secret_version", "google_secret_manager_secret", together},
		{"google_secret_manager_secret_version", "google_secret_manager_secret", "google_secret_manager_secret", conflict},
		{"google_bigquery_table", "google_bigquery_table", "google_bigquery_dataset", together},
		{"google_bigquery_table", "google_bigquery_dataset", "google_bigquery_dataset", conflict},

		// What refers to an object and is no part of it claims nothing of it.
		{"google_pubsub_subscription", "google_pubsub_topic", "google_pubsub_topic", together},
		{"google_compute_address", "google_compute_subnetwork", "google_compute_subnetwork", together},
		// A type without a rule claims itself and no parent.
		{"google_compute_instance", "google_compute_network", "google_compute_network", together},
	}
	for _, tt := range tests {
		key := footprint.Real("google", tt.on, "x")
		claims := func(typ string) *footprint.Footprint {
			var cs []footprint.Claim
			if mode := parentMode(t, policy, typ, tt.on); mode != "" {
				cs = append(cs, footprint.Claim{Key: key, Mode: mode})
			}
			fp, err := footprint.New(cs)
			if err != nil {
				t.Fatal(err)
			}
			return fp
		}
		a, b := claims(tt.a), claims(tt.b)
		if got, reverse := len(footprint.Conflicts(a, b)) > 0, len(footprint.Conflicts(b, a)) > 0; got != tt.want || reverse != tt.want {
			t.Errorf("%s (%q) and %s (%q) on one %s: conflict is %v, and %v asked the other way; want %v",
				tt.a, parentMode(t, policy, tt.a, tt.on), tt.b, parentMode(t, policy, tt.b, tt.on), tt.on, got, reverse, tt.want)
		}
	}
}

// Every rule, by what it says: what it touches, its natural key with the
// parts that a default stands for, and what it says about undoing. A rule
// that is added or changed fails here until this table says the same.
func TestBuiltinGoogleRules(t *testing.T) {
	policy := builtinPolicy(t)
	type says struct{ touches, natural, defaults, undo string }
	want := map[string]says{
		"google_project_iam_policy":       {touches: "google_project_iam_policy w project"},
		"google_project_iam_binding":      {touches: "google_project_iam_policy c project; google_project_iam_binding w project+role"},
		"google_project_iam_member":       {touches: "google_project_iam_policy c project; google_project_iam_binding c project+role"},
		"google_project_iam_audit_config": {touches: "google_project_iam_policy c project; google_project_iam_audit_config w project+service"},

		"google_service_account":             {natural: "project account_id", defaults: "project"},
		"google_service_account_iam_policy":  {touches: "google_service_account_iam_policy w service_account_id"},
		"google_service_account_iam_binding": {touches: "google_service_account_iam_policy c service_account_id; google_service_account_iam_binding w service_account_id+role"},
		"google_service_account_iam_member":  {touches: "google_service_account_iam_policy c service_account_id; google_service_account_iam_binding c service_account_id+role"},

		"google_project_service": {natural: "project service", defaults: "project"},

		"google_compute_network":        {touches: "google_compute_network w name; google_compute_network w self_link (unset: none)", natural: "project name", defaults: "project"},
		"google_compute_subnetwork":     {touches: "google_compute_network c network", natural: "project region name", defaults: "project region"},
		"google_compute_firewall":       {touches: "google_compute_network c network", natural: "project name", defaults: "project"},
		"google_compute_route":          {touches: "google_compute_network c network", natural: "project name", defaults: "project"},
		"google_compute_address":        {natural: "project region name", defaults: "project region"},
		"google_compute_global_address": {natural: "project name", defaults: "project"},
		"google_compute_disk":           {natural: "project zone name", defaults: "project zone", undo: "stores data"},

		"google_storage_bucket":                {touches: "google_storage_bucket w self_link (unset: none)", natural: "name", undo: "stores data"},
		"google_storage_bucket_object":         {touches: "google_storage_bucket c bucket; google_storage_bucket_object w bucket+name"},
		"google_storage_bucket_acl":            {touches: "google_storage_bucket c bucket; google_storage_bucket_acl w bucket"},
		"google_storage_bucket_access_control": {touches: "google_storage_bucket c bucket; google_storage_bucket_acl c bucket; google_storage_bucket_access_control w bucket+entity"},

		"google_dns_managed_zone": {touches: "google_dns_managed_zone w name", natural: "project name", defaults: "project"},
		"google_dns_record_set":   {touches: "google_dns_managed_zone c managed_zone", natural: "project managed_zone name type", defaults: "project"},

		"google_sql_database_instance": {touches: "google_sql_database_instance w name (unset: none)", natural: "project name", defaults: "project", undo: "stores data"},
		"google_sql_database":          {touches: "google_sql_database_instance w instance", natural: "project instance name", defaults: "project", undo: "stores data"},
		"google_sql_user":              {touches: "google_sql_database_instance c instance", natural: "project instance name", defaults: "project"},

		"google_container_cluster":   {touches: "google_container_cluster w name", natural: "project location name", defaults: "project location"},
		"google_container_node_pool": {touches: "google_container_cluster c cluster", natural: "project location cluster name", defaults: "project location"},

		"google_pubsub_topic":        {natural: "project name", defaults: "project"},
		"google_pubsub_subscription": {natural: "project name", defaults: "project"},

		"google_kms_key_ring":   {natural: "project location name", defaults: "project", undo: "create: irreversible"},
		"google_kms_crypto_key": {touches: "google_kms_key_ring c key_ring", natural: "key_ring name", undo: "stores data; create: irreversible"},

		"google_secret_manager_secret":         {touches: "google_secret_manager_secret w secret_id; google_secret_manager_secret w name (unset: none)", natural: "project secret_id", defaults: "project", undo: "stores data"},
		"google_secret_manager_secret_version": {touches: "google_secret_manager_secret c secret", undo: "stores data"},

		"google_cloud_run_v2_service": {natural: "project location name", defaults: "project"},

		"google_bigquery_dataset": {touches: "google_bigquery_dataset w dataset_id", natural: "project dataset_id", defaults: "project", undo: "stores data"},
		"google_bigquery_table":   {touches: "google_bigquery_dataset c dataset_id", natural: "project dataset_id table_id", defaults: "project", undo: "stores data"},
	}
	for _, typ := range googleTypes(policy) {
		rule, _ := policy.Rule(typ)
		var touches, undo []string
		for _, touch := range rule.Touches {
			s := fmt.Sprintf("%s %s %s", touch.As, touch.Mode, strings.Join(touch.Attributes, "+"))
			if touch.UnsetNone {
				s += " (unset: none)"
			}
			touches = append(touches, s)
		}
		if rule.StoresData {
			undo = append(undo, "stores data")
		}
		for _, action := range rollbackActions {
			if class, ok := rule.Rollback[action]; ok {
				undo = append(undo, action+": "+string(class))
			}
		}
		got := says{strings.Join(touches, "; "), strings.Join(rule.NaturalKey, " "), strings.Join(rule.DefaultParts, " "), strings.Join(undo, "; ")}
		w, ok := want[typ]
		if !ok {
			t.Errorf("%s has a rule that this test does not expect: %+v", typ, got)
		} else if got != w {
			t.Errorf("%s:\n got %+v\nwant %+v", typ, got, w)
		}
		// What the rules for this provider never have.
		switch {
		case rule.SameAs != "" || rule.ARNName != "" || rule.LowerCase || len(rule.OneWay) > 0 || len(rule.ImportCheck) > 0:
			t.Errorf("%s: its rule has a field that this test does not compare: %+v", typ, rule)
		case rule.ImportID != "":
			t.Errorf("%s has the import ID %q: no import of the provider was tried, and recover takes what an import ID finds for the object that a job was creating", typ, rule.ImportID)
		case rule.DNSName != "" && typ != "google_dns_record_set":
			t.Errorf("%s has dns_name", typ)
		}
		// A value that the provider fills in at the apply is unknown in the
		// plan: in an entry of touches it would take the whole state.
		for _, touch := range rule.Touches {
			for _, attribute := range touch.Attributes {
				if slices.Contains([]string{"region", "zone", "location", "member", "members"}, attribute) {
					t.Errorf("%s: an entry of touches names %q, which the plan does not know when it is left out, or which can be the address of a person", typ, attribute)
				}
				if attribute == "project" && !strings.HasPrefix(typ, "google_project_iam_") {
					t.Errorf("%s: an entry of touches names project, which only the IAM types of a project require", typ)
				}
			}
		}
		// A part of a natural key that the provider can fill in must be a
		// default part: without that, a create that leaves it out has no key
		// for its name at all.
		for _, attribute := range rule.NaturalKey {
			if slices.Contains([]string{"project", "region", "zone"}, attribute) && !slices.Contains(rule.DefaultParts, attribute) {
				t.Errorf("%s: %q is in the natural key and is no default part", typ, attribute)
			}
		}
	}
	for typ := range want {
		if _, listed := policy.Rule(typ); !listed {
			t.Errorf("this test expects a rule for %s, and there is none", typ)
		}
	}
	if rule, _ := policy.Rule("google_dns_record_set"); rule.DNSName != "name" {
		t.Errorf("google_dns_record_set: dns_name is %q, want name", rule.DNSName)
	}
}

func TestBuiltinGoogleRollback(t *testing.T) {
	policy := builtinPolicy(t)
	for _, tt := range []struct {
		typ, action string
		want        Class
	}{
		{"google_storage_bucket", "create", Lossy},
		{"google_storage_bucket", "delete", Irreversible},
		{"google_storage_bucket", "replace", Irreversible},
		{"google_compute_disk", "delete", Irreversible},
		{"google_sql_database_instance", "delete", Irreversible},
		{"google_sql_database", "delete", Irreversible},
		{"google_bigquery_dataset", "delete", Irreversible},
		{"google_bigquery_table", "replace", Irreversible},
		{"google_secret_manager_secret", "delete", Irreversible},
		{"google_secret_manager_secret_version", "delete", Irreversible},
		// Neither can be deleted: a create cannot be taken back.
		{"google_kms_key_ring", "create", Irreversible},
		{"google_kms_key_ring", "delete", Lossy},
		{"google_kms_crypto_key", "create", Irreversible},
		{"google_kms_crypto_key", "delete", Irreversible},
		// Types that hold nothing keep the classes of the action.
		{"google_compute_network", "create", Reversible},
		{"google_compute_network", "delete", Lossy},
		{"google_project_iam_member", "delete", Lossy},
		{"google_storage_bucket_object", "delete", Lossy},
		{"google_compute_instance", "delete", Lossy}, // no rule
	} {
		rule, _ := policy.Rule(tt.typ)
		if got := rule.RollbackClass(tt.action, nil); got != tt.want {
			t.Errorf("%s, %s: %s, want %s", tt.typ, tt.action, got, tt.want)
		}
	}
}

// docs/policy-gcp.md lists the rules for people, word for word: every rule
// has its row, and every row is a rule. It names the provider that the rules
// were checked against, and says how.
func TestBuiltinGoogleDocumented(t *testing.T) {
	data, err := os.ReadFile(googleDoc)
	if err != nil {
		t.Fatal(err)
	}
	doc := string(data)
	policy := builtinPolicy(t)
	lines := map[string]bool{}
	for _, line := range strings.Split(doc, "\n") {
		lines[line] = true
	}
	for _, typ := range googleTypes(policy) {
		rule, _ := policy.Rule(typ)
		if row := googleDocRow(rule); !lines[row] {
			t.Errorf("docs/policy-gcp.md has no row for %s that says what its rule says; it must be:\n%s", typ, row)
		}
	}
	for _, m := range regexp.MustCompile("(?m)^\\| `([a-z0-9_]+)` \\|").FindAllStringSubmatch(doc, -1) {
		if _, listed := policy.Rule(m[1]); !listed || !strings.HasPrefix(m[1], "google_") {
			t.Errorf("docs/policy-gcp.md has a row for %s, which has no rule for hashicorp/google", m[1])
		}
	}
	_, version := loadGooglePlans(t)
	for _, must := range []string{
		"hashicorp/google " + version,
		// The honest sentence: what the rules were checked against, and what not.
		"No rule was tried against a project of Google Cloud, and no plan of an engine with the provider was seen.",
	} {
		if !strings.Contains(doc, must) {
			t.Errorf("docs/policy-gcp.md does not say: %q", must)
		}
	}
	// The types that have no rule, and why: the list in the page is the one
	// that people read before they rely on a rule that is not there.
	_, left, found := strings.Cut(doc, "\n## What is left out\n")
	if !found {
		t.Fatal("docs/policy-gcp.md has no section \"What is left out\"")
	}
	for _, m := range regexp.MustCompile("`(google_[a-z0-9_]+)`").FindAllStringSubmatch(left, -1) {
		if _, listed := policy.Rule(m[1]); listed && !strings.Contains(left, "<!-- has a rule: "+m[1]+" -->") {
			t.Errorf("docs/policy-gcp.md names %s under \"What is left out\", and it has a rule", m[1])
		}
	}
	if _, example, found := strings.Cut(doc, "```yaml\n"); found {
		example, _, _ = strings.Cut(example, "```")
		if _, err := Parse([]byte(example)); err != nil {
			t.Errorf("the example of docs/policy-gcp.md does not load: %v\n%s", err, example)
		}
	} else {
		t.Error("docs/policy-gcp.md has no YAML example")
	}
	for _, from := range []string{"../../docs/DESIGN.md", "../../docs/README.md", "../../docs/usage/resource-types.md"} {
		text, err := os.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(text), "policy-gcp.md)") {
			t.Errorf("%s has no link to policy-gcp.md", from)
		}
	}
}

// googleDocRow is the row of docs/policy-gcp.md for a rule: that of
// policy-aws.md, with the parts of the natural key that a default stands for
// in a column of their own.
func googleDocRow(rule Rule) string {
	row := strings.TrimSuffix(docRow(rule), " |")
	// docRow ends with the column "Undo"; the default parts go before it.
	at := strings.LastIndex(row, " | ")
	parts := make([]string, len(rule.DefaultParts))
	for i, p := range rule.DefaultParts {
		parts[i] = "`" + p + "`"
	}
	return row[:at] + " | " + strings.Join(parts, ", ") + row[at:] + " |"
}
