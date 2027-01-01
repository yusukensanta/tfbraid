package tx

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/proxy"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

// claimsOfPlan are the claims on real objects that the plan of the changes has, made
// as layer 1 makes them.
func claimsOfPlan(t *testing.T, changes ...verify.Change) (out []footprint.Claim) {
	t.Helper()
	policy := builtinPolicy(t)
	for i, c := range changes {
		c.Address, c.Provider = c.Type+".n"+string(rune('a'+i)), "registry.terraform.io/hashicorp/aws"
		claims, exclusive := policy.Keys(c)
		if exclusive != "" {
			t.Fatal(exclusive)
		}
		out = append(out, claims...)
		out = append(out, policy.TypeKey(c)...)
		out = append(out, footprint.Claim{Key: footprint.Addr(c.Address), Mode: footprint.Write})
	}
	return out
}

// made is a create of a type with these values; its ID is not known.
func made(typ string, values map[string]any) verify.Change {
	return verify.Change{Type: typ, After: values, AfterUnknown: map[string]any{"id": true, "arn": true}}
}

// call is one call of a provider: where to, what, and what AWS answers.
type call struct{ host, form, answer string }

const ec2Host, iamHost, s3Host = "ec2.us-east-1.amazonaws.com", "iam.amazonaws.com", "shared-bucket.s3.us-east-1.amazonaws.com"

// provide sends the calls through a proxy that g guards, and returns the status
// of each answer.
func provide(ctx context.Context, t *testing.T, g proxy.Guard, calls []call) (statuses []int) {
	t.Helper()
	answer := ""
	p, err := proxy.Start(proxy.Options{Guard: g, Resolve: outside, Transport: answering(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200, Status: "200 OK", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Request: r,
			Header: http.Header{"Content-Type": {"text/xml"}}, Body: io.NopCloser(strings.NewReader(answer)),
		}, nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	at, err := url.Parse(p.URL())
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(p.Certificate())
	c := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(at), TLSClientConfig: &tls.Config{RootCAs: roots}}}
	defer c.CloseIdleConnections()
	for _, one := range calls {
		answer = one.answer
		method, path, body := "POST", "/", io.Reader(strings.NewReader(one.form))
		if one.host == s3Host {
			method, path, body = "PUT", one.form, strings.NewReader("x")
		}
		r, err := http.NewRequestWithContext(ctx, method, "https://"+one.host+path, body)
		if err != nil {
			t.Fatal(err)
		}
		if one.host != s3Host {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		response, err := c.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, response.Body)
		response.Body.Close()
		statuses = append(statuses, response.StatusCode)
	}
	return statuses
}

// An ordinary apply, whose calls name a shared parent that others read, is not
// refused and reports nothing: a parameter that refers to an object does not
// write it. What it adds are claims that no plan makes, and that the swap
// still decides: on what the apply creates, on a route of a table that it made
// or holds as a whole, and on a rule's ID under the other of its two types.
func TestOrdinaryAppliesAddOnlyTheChildrenOfWhatTheyHold(t *testing.T) {
	const route = "real:aws/aws_route/route_table_id="
	adds := map[string]string{
		"a VPC endpoint":                              "real:aws/aws_vpc_endpoint/vpce-new",
		"an instance in a shared subnet":              "real:aws/aws_instance/i-new",
		"an outgoing rule of a shared group, removed": "real:aws/aws_vpc_security_group_ingress_rule/sgr-out",
		"rules of a shared group, added and removed":  "real:aws/aws_vpc_security_group_ingress_rule/sgr-new real:aws/aws_vpc_security_group_egress_rule/sgr-old",
		"a NAT gateway with an address":               "real:aws/aws_nat_gateway/nat-new",
		"a group with its rules in a shared VPC":      "real:aws/aws_security_group/sg-new",
		"a subnet in a shared VPC":                    "real:aws/aws_subnet/subnet-new",
		"a table with a route in a shared VPC":        "real:aws/aws_route_table/rtb-new " + route + "rtb-new,destination_cidr_block=10.0.0.0%2F8",
		"a route of a table that lists its routes":    route + "rtb-1,destination_cidr_block=10.0.0.0%2F8",
	}
	type values = map[string]any
	one := func(form string) call { return call{host: ec2Host, form: form} }
	iam := func(form string) call { return call{host: iamHost, form: form} }
	creates := func(element, id, form string) call {
		return call{host: ec2Host, form: form, answer: "<R><set><item><" + element + ">" + id + "</" + element + "></item></set></R>"}
	}
	existing := func(typ string, v values) verify.Change { return verify.Change{Type: typ, Before: v, After: v} }
	for name, c := range map[string]struct {
		changes []verify.Change
		calls   []call
		// what others read meanwhile, by type and ID
		shared [][2]string
	}{
		"a route by a NAT gateway": {
			[]verify.Change{made("aws_route", values{"route_table_id": "rtb-1", "destination_cidr_block": "0.0.0.0/0", "nat_gateway_id": "nat-1",
				"destination_ipv6_cidr_block": nil, "destination_prefix_list_id": nil})},
			[]call{one("Action=CreateRoute&RouteTableId=rtb-1&DestinationCidrBlock=0.0.0.0%2F0&NatGatewayId=nat-1")},
			[][2]string{{"aws_nat_gateway", "nat-1"}},
		},
		"a route table association": {
			[]verify.Change{made("aws_route_table_association", values{"route_table_id": "rtb-1", "subnet_id": "subnet-1", "gateway_id": nil})},
			[]call{one("Action=AssociateRouteTable&RouteTableId=rtb-1&SubnetId=subnet-1")},
			nil,
		},
		"a VPC endpoint": {
			[]verify.Change{made("aws_vpc_endpoint", values{"vpc_id": "vpc-1", "route_table_ids": []any{"rtb-1"},
				"subnet_ids": []any{"subnet-1"}, "security_group_ids": []any{"sg-1"}})},
			[]call{
				creates("vpcEndpointId", "vpce-new", "Action=CreateVpcEndpoint&VpcId=vpc-1&RouteTableId.1=rtb-1&SubnetId.1=subnet-1&SecurityGroupId.1=sg-1"),
				one("Action=CreateTags&ResourceId.1=vpce-new&Tag.1.Key=a"),
				one("Action=ModifyVpcEndpoint&VpcEndpointId=vpce-new&PrivateDnsEnabled=true"),
			},
			[][2]string{{"aws_subnet", "subnet-1"}, {"aws_security_group", "sg-1"}},
		},
		"an instance in a shared subnet": {
			[]verify.Change{made("aws_instance", values{"subnet_id": "subnet-1", "vpc_security_group_ids": []any{"sg-1"}})},
			[]call{
				creates("instanceId", "i-new", "Action=RunInstances&SubnetId=subnet-1&SecurityGroupId.1=sg-1&TagSpecification.1.ResourceType=volume"),
				one("Action=CreateTags&ResourceId.1=i-new&Tag.1.Key=a"),
				one("Action=ModifyInstanceAttribute&InstanceId=i-new&GroupId.1=sg-1"),
			},
			[][2]string{{"aws_subnet", "subnet-1"}, {"aws_security_group", "sg-1"}},
		},
		"rules of a shared group, added and removed": {
			[]verify.Change{
				made("aws_vpc_security_group_ingress_rule", values{"security_group_id": "sg-1", "referenced_security_group_id": "sg-2"}),
				{Type: "aws_vpc_security_group_ingress_rule", Before: values{"id": "sgr-old", "security_group_id": "sg-1"}},
			},
			[]call{
				creates("securityGroupRuleId", "sgr-new", "Action=AuthorizeSecurityGroupIngress&GroupId=sg-1&IpPermissions.1.Groups.1.GroupId=sg-2"),
				one("Action=RevokeSecurityGroupIngress&GroupId=sg-1&SecurityGroupRuleId.1=sgr-old"),
			},
			[][2]string{{"aws_security_group", "sg-2"}},
		},
		"an outgoing rule of a shared group, removed": {
			[]verify.Change{{Type: "aws_vpc_security_group_egress_rule", Before: values{"id": "sgr-out", "security_group_id": "sg-1"}}},
			[]call{one("Action=RevokeSecurityGroupEgress&GroupId=sg-1&SecurityGroupRuleId.1=sgr-out")},
			nil,
		},
		"a NAT gateway with an address": {
			[]verify.Change{made("aws_nat_gateway", values{"subnet_id": "subnet-1", "allocation_id": "eipalloc-1"})},
			[]call{creates("natGatewayId", "nat-new", "Action=CreateNatGateway&SubnetId=subnet-1&AllocationId=eipalloc-1")},
			[][2]string{{"aws_subnet", "subnet-1"}, {"aws_eip", "eipalloc-1"}},
		},
		"an association of an address": {
			[]verify.Change{made("aws_eip_association", values{"instance_id": "i-1", "allocation_id": "eipalloc-1"})},
			[]call{one("Action=AssociateAddress&InstanceId=i-1&AllocationId=eipalloc-1")},
			[][2]string{{"aws_instance", "i-1"}, {"aws_eip", "eipalloc-1"}},
		},
		"a group with its rules in a shared VPC": {
			[]verify.Change{made("aws_security_group", values{"vpc_id": "vpc-1", "name": "web"})},
			[]call{
				creates("groupId", "sg-new", "Action=CreateSecurityGroup&VpcId=vpc-1&GroupName=web"),
				one("Action=AuthorizeSecurityGroupIngress&GroupId=sg-new"),
				one("Action=RevokeSecurityGroupEgress&GroupId=sg-new"),
			},
			[][2]string{{"aws_vpc", "vpc-1"}},
		},
		"a table with a route in a shared VPC": {
			[]verify.Change{made("aws_route_table", values{"vpc_id": "vpc-1"})},
			[]call{
				creates("routeTableId", "rtb-new", "Action=CreateRouteTable&VpcId=vpc-1"),
				one("Action=CreateRoute&RouteTableId=rtb-new&DestinationCidrBlock=10.0.0.0%2F8"),
			},
			nil,
		},
		"a route of a table that lists its routes": {
			[]verify.Change{existing("aws_route_table", values{"id": "rtb-1", "vpc_id": "vpc-1"})},
			[]call{one("Action=CreateRoute&RouteTableId=rtb-1&DestinationCidrBlock=10.0.0.0%2F8")},
			nil,
		},
		"a subnet in a shared VPC": {
			[]verify.Change{made("aws_subnet", values{"vpc_id": "vpc-1"})},
			[]call{creates("subnetId", "subnet-new", "Action=CreateSubnet&VpcId=vpc-1")},
			nil,
		},
		"a role with a policy, an attachment, and a profile": {
			[]verify.Change{
				made("aws_iam_role", values{"name": "App"}),
				made("aws_iam_role_policy", values{"role": "App", "name": "in"}),
				made("aws_iam_role_policy_attachment", values{"role": "App", "policy_arn": "arn:aws:iam::aws:policy/Read"}),
				made("aws_iam_instance_profile", values{"name": "app", "role": "App"}),
			},
			[]call{
				iam("Action=CreateRole&RoleName=App"),
				iam("Action=PutRolePolicy&RoleName=App&PolicyName=in"),
				iam("Action=AttachRolePolicy&RoleName=App&PolicyArn=arn:aws:iam::aws:policy%2FRead"),
				iam("Action=CreateInstanceProfile&InstanceProfileName=app"),
				iam("Action=AddRoleToInstanceProfile&InstanceProfileName=app&RoleName=App"),
			},
			nil,
		},
		"a policy of a shared role": {
			[]verify.Change{made("aws_iam_role_policy", values{"role": "shared", "name": "in"})},
			[]call{iam("Action=PutRolePolicy&RoleName=shared&PolicyName=in")},
			nil,
		},
		"an object of a shared bucket": {
			[]verify.Change{made("aws_s3_object", values{"bucket": "shared-bucket", "key": "a/b"})},
			[]call{{host: s3Host, form: "/a/b"}},
			nil,
		},
	} {
		t.Run(name, func(t *testing.T) {
			bounded := boundedTest(t)
			noDNS(t)
			db, err := sqlite.Open(bounded, filepath.Join(t.TempDir(), "log.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			// Another transaction reads the shared parents.
			var read []footprint.Claim
			for _, s := range c.shared {
				read = append(read, builtinPolicy(t).Read("aws", s[0], s[1], false, "test")...)
			}
			if len(read) > 0 {
				holds(t, db, true, read...)
			}
			mine := holds(t, db, true, claimsOfPlan(t, c.changes...)...)
			before := footprintOf(t, db, mine)
			g := guardOf(t, db, true, mine)
			for i, status := range provide(bounded, t, g, c.calls) {
				if status != 200 {
					t.Errorf("%s: %d", c.calls[i].form, status)
				}
			}
			findings, refused := g.findings(registry.Registry{}, verify.Shown{}, nil)
			var added []string
			for _, claim := range footprintOf(t, db, mine)[len(before):] {
				added = append(added, string(claim.Key))
			}
			if refused || len(findings) != 0 || strings.Join(added, " ") != adds[name] {
				t.Errorf("refused %v, findings %+v, added %q", refused, findings, added)
			}
		})
	}
}
