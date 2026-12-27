package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

// These tests need no engine and no emulator. They hold the files of the
// harness together, and show that what it compares can fail.

func TestEveryRuleHasACase(t *testing.T) {
	policy, err := verify.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	cases, err := loadCases()
	if err != nil {
		t.Fatal(err)
	}
	resource := regexp.MustCompile(`(?m)^resource "(\w+)"`)
	in := map[string]bool{}
	for _, c := range cases {
		if c.Attempt && !strings.Contains(c.Files["children.tf"], `resource "`+c.Name+`" "a"`) {
			t.Errorf("attempts/%s/children.tf does not have the resource that it is an attempt at", c.Name)
		}
		for name, text := range c.Files {
			for _, m := range resource.FindAllStringSubmatch(text, -1) {
				if !c.Attempt || name == "children.tf" {
					in[m[1]] = true
				}
			}
		}
	}
	for _, typ := range policy.Types() {
		if !in[typ] {
			t.Errorf("%s has a rule and is in no file of cases/ or attempts/", typ)
		}
	}
	exceptions, err := parseTypes(typesText)
	if err != nil {
		t.Fatal(err)
	}
	var attempts []string
	for _, e := range exceptions {
		if e.Kind == "attempt" {
			attempts = append(attempts, e.Type)
		}
	}
	for _, c := range cases {
		if c.Attempt != slices.Contains(attempts, c.Name) {
			t.Errorf("%s: types.txt and attempts/ do not agree", c.Name)
		}
	}
}

func TestAPIFile(t *testing.T) {
	a, err := parseAPI(apiText)
	if err != nil {
		t.Fatal(err)
	}
	if op, ok := a.lookup("EC2/DescribeVpcs"); !ok || !op.Reads {
		t.Error("an action that describes is not known to read")
	}
	if _, ok := a.lookup("EC2/RunInstances"); ok {
		t.Error("an action that api.txt does not have is known")
	}
	for name, text := range map[string]string{
		"no effect":        "service X\nDo\n",
		"twice":            "service X\nDo\n  new\nDo\n  new\n",
		"an unknown verb":  "service X\nDo\n  touches aws_x c Id\n",
		"an unknown mode":  "service X\nDo\n  on aws_x r Id\n",
		"reads and writes": "service X\nDo\n  reads\n  new\n",
		"no action":        "service X\n  new\n",
	} {
		if _, err := parseAPI(text); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestLoopback(t *testing.T) {
	for _, ok := range []string{"http://127.0.0.1:5000", "http://[::1]:5000"} {
		if _, err := loopback(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"", "https://ec2.us-east-1.amazonaws.com", "http://169.254.169.254", "http://192.0.2.1:5000", "http://0.0.0.0:5000",
		"http://localhost:5000", "http://127.0.0.1.example.com", "127.0.0.1:5000", "https://127.0.0.1:5000",
	} {
		if _, err := loopback(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

// Nothing of the caller's settings may lead a call elsewhere.
// The time of an attempt begins with its first request, however long the engine
// took to get there.
func TestLimited(t *testing.T) {
	const long = time.Hour
	first := make(chan struct{})
	ctx, cancel := limited(context.Background(), first, long, 0)
	defer cancel()
	select {
	case <-ctx.Done():
		t.Fatal("it ended before the first request")
	case <-time.After(50 * time.Millisecond):
	}
	close(first)
	<-ctx.Done()

	silent, cancel := limited(context.Background(), make(chan struct{}), 0, long)
	defer cancel()
	<-silent.Done()
}

func TestRecorderTellsOfTheNextRequest(t *testing.T) {
	emulator := httptest.NewServer(http.NotFoundHandler())
	defer emulator.Close()
	address, err := url.Parse(emulator.URL)
	if err != nil {
		t.Fatal(err)
	}
	r, err := newRecorder(address, "100000000001")
	if err != nil {
		t.Fatal(err)
	}
	defer r.close()
	for range 2 {
		first := r.next()
		select {
		case <-first:
			t.Fatal("told of a request that nobody sent")
		default:
		}
		for range 2 { // the second one meets nobody who waits
			resp, err := http.Get(r.URL + "/")
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
		}
		<-first
	}
}

func TestEnvironment(t *testing.T) {
	env := environment([]string{
		"PATH=/bin", "TF_CLI_CONFIG_FILE=/rc", "AWS_PROFILE=prod", "AWS_ACCESS_KEY_ID=real", "aws_session_token=real",
		"AWS_ENDPOINT_URL_S3=https://s3.amazonaws.com", "https_proxy=http://proxy", "NO_PROXY=amazonaws.com", "TF_CLI_ARGS_apply=-target=x", "TF_DATA_DIR=/real",
	}, "http://127.0.0.1:1", material{})
	for _, want := range []string{"PATH=/bin", "TF_CLI_CONFIG_FILE=/rc", "AWS_ENDPOINT_URL=http://127.0.0.1:1", "HTTPS_PROXY=http://127.0.0.1:1", "AWS_ACCESS_KEY_ID=test"} {
		if !slices.Contains(env, want) {
			t.Errorf("%s is missing", want)
		}
	}
	for _, e := range env {
		for _, never := range []string{"real", "prod", "amazonaws", "http://proxy", "-target"} {
			if strings.Contains(e, never) {
				t.Errorf("%s was passed on", e)
			}
		}
	}
}

func TestDecode(t *testing.T) {
	tests := map[string]struct {
		request request
		path    string
		want    map[string][]string
	}{
		"a form with lists": {
			request{Type: "application/x-www-form-urlencoded", Body: []byte("Action=CreateTags&ResourceId.1=a&ResourceId.2=b&Tags.member.1.Key=k")}, "",
			map[string][]string{"ResourceId": {"a", "b"}, "Tags.Key": {"k"}},
		},
		"JSON": {
			request{Type: "application/x-amz-json-1.1", Body: []byte(`{"KeyId":"k","Tags":[{"TagKey":"a"},{"TagKey":"b"}],"Days":7}`)}, "",
			map[string][]string{"KeyId": {"k"}, "Tags.TagKey": {"a", "b"}, "Days": {"7"}},
		},
		"XML below a path": {
			request{Path: "/2013-04-01/hostedzone/Z1/rrset/", Type: "application/xml", Body: []byte("<R><Batch><Change><Name>a.b.</Name></Change><Change><Name>c.</Name></Change></Batch></R>")},
			"/2013-04-01/hostedzone/{Id}/rrset",
			map[string][]string{"Id": {"Z1"}, "Batch.Change.Name": {"a.b.", "c."}},
		},
		"a path to its end, and a query": {
			request{Path: "/bucket/dir/a%20b", Query: url.Values{"versionId": {"1"}}}, "/{Bucket}/{Key+}",
			map[string][]string{"Bucket": {"bucket"}, "Key": {"dir/a b"}, "versionId": {"1"}},
		},
		"an ARN as one part of a path": {
			request{Path: "/v1/tags/arn%3Aaws%3Akafka%3Ax%2Fy"}, "/v1/tags/{Arn}", map[string][]string{"Arn": {"arn:aws:kafka:x/y"}},
		},
	}
	for name, tt := range tests {
		p, err := decode(&tt.request, tt.path)
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
		for param, want := range tt.want {
			if got := p[param]; !slices.Equal(got, want) {
				t.Errorf("%s: %s is %q, want %q", name, param, got, want)
			}
		}
	}
	if _, err := decode(&request{Path: "/other/x"}, "/functions/{Name}"); err == nil {
		t.Error("a path that does not fit was read")
	}
}

// The log has the fields of an entry in any order, and a value with several
// lines in the middle of it.
func TestCallsOfALog(t *testing.T) {
	log := filepath.Join(t.TempDir(), "log")
	text := `2026-12-26T16:58:00.913Z [DEBUG] provider: HTTP Request Sent: rpc.method="Auto Scaling/DeleteTags"
  http.request.body=
  | tf_resource_type=aws_forged rpc.method=X/Forged
  
   tf_resource_type=aws_autoscaling_group http.request.header.amz_sdk_invocation_id=one
2026-12-26T16:58:01.913Z [DEBUG] provider: HTTP Response Received: http.request.header.amz_sdk_invocation_id=two rpc.method=EC2/Late
2026-12-26T16:58:02.913Z [DEBUG] provider: HTTP Request Sent: http.request.header.amz_sdk_invocation_id=three tf_resource_type=aws_vpc rpc.method=EC2/CreateVpc
`
	if err := os.WriteFile(log, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	one, three := &request{Invocation: "one"}, &request{Invocation: "three"}
	got, err := calls([]*request{one, three, three}, log, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].origin != (origin{"Auto Scaling/DeleteTags", "aws_autoscaling_group"}) || got[1].origin != (origin{"EC2/CreateVpc", "aws_vpc"}) {
		t.Errorf("got %+v", got)
	}
	if _, err := calls([]*request{{Invocation: "two"}}, log, false); err == nil {
		t.Error("a request that the log does not explain was let through")
	}
	if _, err := calls([]*request{one}, log, true); err == nil {
		t.Error("a call that the recorder did not see was let through")
	}
	if _, err := calls([]*request{one}, log, false); err != nil {
		t.Errorf("a run that was cut off: %v", err)
	}
}

func TestAssociations(t *testing.T) {
	a := associations{}
	a.learn([]byte(`<DescribeRouteTablesResponse><routeTableSet><item><vpcId>vpc-1</vpcId><associationSet>
<item><routeTableAssociationId>rtbassoc-1</routeTableAssociationId><main>true</main></item>
<item><routeTableAssociationId>rtbassoc-2</routeTableAssociationId><subnetId>subnet-1</subnetId><main>false</main></item>
</associationSet></item></routeTableSet></DescribeRouteTablesResponse>`))
	if got := a["rtbassoc-1"]["Association.MainVpcId"]; !slices.Equal(got, []string{"vpc-1"}) {
		t.Errorf("the main association is of %q", got)
	}
	if got := a["rtbassoc-2"]; !slices.Equal(got["Association.SubnetId"], []string{"subnet-1"}) || got["Association.MainVpcId"] != nil {
		t.Errorf("the association of a subnet is of %q", got)
	}
}

// form is a call of the kind that EC2 and IAM take.
func form(typ, operation, body string) call {
	return call{origin{operation, typ}, &request{Type: "application/x-www-form-urlencoded", Body: []byte(body)}}
}

// applyOf is an apply that creates one resource beside objects that exist.
func applyOf(typ string, after map[string]any, before []object, calls ...call) applied {
	plan := &tfjson.Plan{ResourceChanges: []*tfjson.ResourceChange{{
		Address: typ + ".a", Type: typ, Name: "a", Mode: tfjson.ManagedResourceMode, ProviderName: provider,
		Change: &tfjson.Change{Actions: tfjson.Actions{tfjson.ActionCreate}, After: after, AfterUnknown: map[string]any{"id": true}},
	}}}
	config := discover.Config{"": &discover.Module{Symbols: map[string]*discover.Symbol{}}}
	return applied{
		Name: "test", Before: before, After: append(slices.Clone(before), object{Address: typ + ".a", Type: typ, Values: after}),
		Input: discover.Input{Head: plan, Final: plan, BaseConfig: config, HeadConfig: config}, Calls: calls,
	}
}

func TestMisses(t *testing.T) {
	table := object{Address: "aws_route_table.t", Type: "aws_route_table", Values: map[string]any{"id": "rtb-1", "arn": "arn:rtb-1", "vpc_id": "vpc-1"}}
	key := object{Address: "aws_kms_external_key.k", Type: "aws_kms_external_key", Values: map[string]any{"id": "k-1", "arn": "arn:aws:kms:us-east-1:123456789012:key/k-1", "key_id": "k-1"}}
	route := map[string]any{"route_table_id": "rtb-1", "destination_cidr_block": "192.0.2.0/24", "destination_ipv6_cidr_block": nil, "destination_prefix_list_id": nil}
	alias := map[string]any{"name": "alias/a", "target_key_id": "k-1"}
	aliasCall := call{origin{"KMS/CreateAlias", "aws_kms_alias"}, &request{Type: "application/x-amz-json-1.1", Body: []byte(`{"AliasName":"alias/a","TargetKeyId":"k-1"}`)}}
	createRoute := form("aws_route", "EC2/CreateRoute", "RouteTableId=rtb-1&DestinationCidrBlock=192.0.2.0%2F24")
	touch := func(as, mode string, attributes ...string) verify.Touch {
		return verify.Touch{Attributes: attributes, As: as, Mode: footprint.Mode(mode)}
	}
	tests := map[string]struct {
		step applied
		rule verify.Rule // in place of the built-in one, if it has a type
		want []string    // a part of each miss, in order
	}{
		"a parent and a place that are claimed": {step: applyOf("aws_route", route, []object{table}, createRoute)},
		"no rule": {
			step: applyOf("aws_route", route, []object{table}, createRoute), rule: verify.Rule{Type: "aws_route"},
			want: []string{"changes aws_route_table rtb-1", `takes the aws_route that ["rtb-1" "192.0.2.0/24"]`},
		},
		"a place with a part that does not make it": {
			step: applyOf("aws_kms_alias", alias, []object{key}, aliasCall),
			rule: verify.Rule{Type: "aws_kms_alias", NaturalKey: []string{"name", "target_key_id"}, Touches: []verify.Touch{touch("aws_kms_key", "c", "target_key_id")}},
			want: []string{`takes the aws_kms_alias that ["alias/a"]`},
		},
		"another type of the same kind": {step: applyOf("aws_kms_alias", alias, []object{key}, aliasCall)},
		"another type that does not say so": {
			step: applyOf("aws_kms_alias", alias, []object{key}, aliasCall), rule: verify.Rule{Type: "aws_kms_external_key"},
			want: []string{"changes aws_kms_key k-1"},
		},
		"a mode that is too weak": {
			step: applyOf("aws_sqs_queue_policy", map[string]any{"queue_url": "u", "policy": "{}"},
				[]object{{Address: "aws_sqs_queue.q", Type: "aws_sqs_queue", Values: map[string]any{"id": "u", "arn": "arn:q", "name": "q"}}},
				call{origin{"SQS/SetQueueAttributes", "aws_sqs_queue_policy"}, &request{Type: "application/x-amz-json-1.0", Body: []byte(`{"QueueUrl":"u"}`)}}),
			rule: verify.Rule{Type: "aws_sqs_queue_policy", Touches: []verify.Touch{touch("aws_sqs_queue", "c", "queue_url")}},
			want: []string{"changes aws_sqs_queue u, and no write of the type claims it in mode w"},
		},
		"an action that is not known": {
			step: applyOf("aws_route", route, []object{table}, form("aws_route", "EC2/CreateMagic", "")), want: []string{"api.txt does not say"},
		},
		"a call without the parameter that names its object": {
			step: applyOf("aws_route", route, []object{table}, form("aws_route", "EC2/DeleteRouteTable", "")), want: []string{"no parameter RouteTableId"},
		},
		"a call of a type that the plan does not write": {
			step: applyOf("aws_route", route, []object{table}, form("aws_route_table", "EC2/DeleteRouteTable", "RouteTableId=rtb-1")), want: []string{"no write of that type"},
		},
		"an object that this apply created": {
			step: applyOf("aws_vpc", map[string]any{"id": "vpc-2", "cidr_block": "10.0.0.0/16"}, nil, form("aws_vpc", "EC2/ModifyVpcAttribute", "VpcId=vpc-2")),
		},
		"a tag on something else": {
			step: applyOf("aws_route", route, []object{table}, form("aws_route", "EC2/CreateTags", "ResourceId.1=rtb-1")), want: []string{"changes * rtb-1"},
		},
	}
	builtin, err := verify.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	mapping, err := parseAPI(apiText)
	if err != nil {
		t.Fatal(err)
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			policy := builtin
			if tt.rule.Type != "" {
				if policy, err = withRule(builtin, tt.rule); err != nil {
					t.Fatal(err)
				}
			}
			m, err := newMatcher(mapping, policy, tt.step)
			if err != nil {
				t.Fatal(err)
			}
			if len(m.exclusive) > 0 {
				t.Fatalf("the whole state: %v", m.exclusive)
			}
			got := m.misses()
			if len(got) != len(tt.want) {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
			for i, want := range tt.want {
				if !strings.Contains(got[i].String(), want) {
					t.Errorf("got %q, want %q", got[i], want)
				}
			}
		})
	}
}

// Taking a part out of a rule must keep the rest of it.
func TestPartsOf(t *testing.T) {
	policy, err := verify.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	for _, typ := range policy.Types() {
		rule, _ := policy.Rule(typ)
		same, err := withRule(policy, rule)
		if err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
		again, _ := same.Rule(typ)
		if string(ruleText(again)) != string(ruleText(rule)) {
			t.Errorf("%s: written and read again it says\n%s", typ, ruleText(again))
		}
		// All that decides about keys is written, also a field that came later.
		about := rule
		about.Rollback, about.OneWay, about.StoresData, about.ImportID, about.ImportCheck = nil, nil, false, "", nil
		if !reflect.DeepEqual(again, about) {
			t.Errorf("%s: written and read again it is %+v, want %+v", typ, again, about)
		}
		for _, p := range partsOf(rule) {
			if string(ruleText(p.without)) == string(ruleText(rule)) {
				t.Errorf("%s: without %s it says the same", typ, p.name)
			}
			if _, err := withRule(policy, p.without); err != nil {
				t.Errorf("%s without %s: %v", typ, p.name, err)
			}
		}
	}
}

func TestDecodeCBOR(t *testing.T) {
	// {"AlarmNames": ["a", "b"], "Threshold": 1.5, "Period": 300, "At": 1(-1), "On": true, "No": null}, and a map without a length.
	body := []byte("\xa6\x6aAlarmNames\x82\x61a\x61b\x69Threshold\xfb\x3f\xf8\x00\x00\x00\x00\x00\x00\x66Period\x19\x01\x2c\x62At\xc1\x20\x62On\xf5\x62No\xf6")
	p, err := decode(&request{Type: "application/cbor", Body: body}, "")
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string][]string{"AlarmNames": {"a", "b"}, "Threshold": {"1.5"}, "Period": {"300"}, "At": {"-1"}, "On": {"true"}, "No": nil} {
		if got := p[name]; !slices.Equal(got, want) {
			t.Errorf("%s is %q, want %q", name, got, want)
		}
	}
	p, err = decode(&request{Type: "application/cbor", Body: []byte("\xbf\x61a\x9f\x61x\xff\xff")}, "")
	if err != nil || !slices.Equal(p["a"], []string{"x"}) {
		t.Errorf("a map without a length: %v, %v", p, err)
	}
	for _, bad := range []string{"\xa1", "\x61", "\xbf\x61a", "\x01\x01", "\xa1\x01\x01", "\x7b\xff\xff\xff\xff\xff\xff\xff\xfe"} {
		if _, err := decodeCBOR([]byte(bad)); err == nil {
			t.Errorf("%q was read", bad)
		}
	}
}

func TestReadState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "terraform.tfstate")
	if got, err := readState(path); err != nil || got != nil {
		t.Errorf("without a file: %v, %v", got, err)
	}
	for text, want := range map[string]int{
		`{"version": 4, "resources": [{"mode": "managed", "type": "aws_vpc", "name": "a", "instances": [{"attributes": {"id": "vpc-1"}}]},
			{"mode": "data", "type": "aws_vpc", "name": "a", "instances": [{"attributes": {"id": "vpc-2"}}]}]}`: 1,
		`{"version": 5}`: -1,
		`{`:              -1,
	} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := readState(path)
		if err != nil != (want < 0) || err == nil && (len(got) != want || got[0].Address != "aws_vpc.a" || got[0].Values["id"] != "vpc-1") {
			t.Errorf("%s: %v, %v", text, got, err)
		}
	}
}

// Every type that makes a plan take the whole state is named, and the calls of
// the others are compared all the same.
func TestExclusiveTypes(t *testing.T) {
	step := applyOf("aws_route", map[string]any{"route_table_id": "rtb-1", "destination_cidr_block": "192.0.2.0/24", "destination_ipv6_cidr_block": nil, "destination_prefix_list_id": nil},
		nil, form("aws_route", "EC2/DeleteRouteTable", "RouteTableId=rtb-1"), form("aws_vpn_gateway", "EC2/AttachVpnGateway", "VpcId=vpc-1&VpnGatewayId=vgw-1"))
	for _, typ := range []string{"aws_internet_gateway", "aws_vpn_gateway"} {
		step.Input.Final.ResourceChanges = append(step.Input.Final.ResourceChanges, &tfjson.ResourceChange{
			Address: typ + ".a", Type: typ, Name: "a", Mode: tfjson.ManagedResourceMode, ProviderName: provider,
			Change: &tfjson.Change{Actions: tfjson.Actions{tfjson.ActionCreate}, After: map[string]any{}, AfterUnknown: map[string]any{"id": true, "vpc_id": true}},
		})
	}
	builtin, err := verify.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	mapping, err := parseAPI(apiText)
	if err != nil {
		t.Fatal(err)
	}
	m, err := newMatcher(mapping, builtin, step)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.exclusive) != 2 || m.exclusive["aws_internet_gateway"] == "" || m.exclusive["aws_vpn_gateway"] == "" {
		t.Errorf("the types that take the whole state: %v", m.exclusive)
	}
	if got := m.misses(); len(got) != 1 || got[0].Type != "aws_route" {
		t.Errorf("got %v, want the call for the route table alone", got)
	}
}
