package tx

import (
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/proxy"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

// keptCalls is a guard that keeps the calls that it is asked about.
type keptCalls struct {
	mu    sync.Mutex
	calls []proxy.Call
}

func (r *keptCalls) Write(_ *http.Request, c proxy.Call) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, c)
	return false
}

func (r *keptCalls) Created(string, string) {}

// An entry of the table claims at least what layer 1 claims for the change that
// makes the call, or the action is not in the table: a call that claimed less
// would pass while another holds what is left out. What is left out all the
// same is listed here, each with its reason.
func TestEveryActionClaimsWhatThePlanWould(t *testing.T) {
	type v = map[string]any
	create := func(typ string, values v) verify.Change { return made(typ, values) }
	update := func(typ string, values v) verify.Change {
		return verify.Change{Type: typ, Before: values, After: values}
	}
	del := func(typ string, values v) verify.Change { return verify.Change{Type: typ, Before: values} }
	const arn = "arn:aws:iam::1:policy/p"
	role, user, group := v{"name": "r", "id": "r"}, v{"name": "u", "id": "u"}, v{"name": "g", "id": "g"}
	policy := v{"name": "p", "id": arn}
	sg := v{"id": "sg-1", "vpc_id": "vpc-1", "name": "web"}
	route := v{"route_table_id": "rtb-1", "destination_cidr_block": "10.0.0.0/8", "destination_ipv6_cidr_block": nil,
		"destination_prefix_list_id": nil}
	gateway := v{"internet_gateway_id": "igw-1", "vpc_id": "vpc-1", "id": "igw-1:vpc-1"}
	rule := v{"security_group_id": "sg-1", "id": "sgr-1"}

	type one struct {
		change verify.Change
		form   string
	}
	cases := map[string][]one{}
	iam := func(action, form string, change verify.Change) {
		cases["IAM:"+action] = append(cases["IAM:"+action], one{change, form})
	}
	ec2 := func(action, form string, change verify.Change) {
		cases["EC2:"+action] = append(cases["EC2:"+action], one{change, form})
	}
	for holder, values := range map[string]v{"Role": role, "User": user, "Group": group} {
		kind := strings.ToLower(holder)
		name := values["name"].(string)
		of := holder + "Name=" + name
		iam("Create"+holder, of, create("aws_iam_"+kind, v{"name": name}))
		iam("Delete"+holder, of, del("aws_iam_"+kind, values))
		iam("Update"+holder, of, update("aws_iam_"+kind, values))
		attachment := v{kind: name, "policy_arn": arn}
		iam("Attach"+holder+"Policy", of+"&PolicyArn="+arn, create("aws_iam_"+kind+"_policy_attachment", attachment))
		iam("Detach"+holder+"Policy", of+"&PolicyArn="+arn, del("aws_iam_"+kind+"_policy_attachment", attachment))
		inline := v{kind: name, "name": "in", "id": name + ":in"}
		iam("Put"+holder+"Policy", of+"&PolicyName=in", update("aws_iam_"+kind+"_policy", inline))
		iam("Delete"+holder+"Policy", of+"&PolicyName=in", del("aws_iam_"+kind+"_policy", inline))
	}
	for _, action := range []string{"UpdateRoleDescription", "UpdateAssumeRolePolicy", "TagRole", "UntagRole",
		"PutRolePermissionsBoundary", "DeleteRolePermissionsBoundary"} {
		iam(action, "RoleName=r", update("aws_iam_role", role))
	}
	for _, action := range []string{"TagUser", "UntagUser", "PutUserPermissionsBoundary", "DeleteUserPermissionsBoundary"} {
		iam(action, "UserName=u", update("aws_iam_user", user))
	}
	profile := v{"name": "p", "id": "p", "role": "r"}
	iam("CreateInstanceProfile", "InstanceProfileName=p", create("aws_iam_instance_profile", v{"name": "p", "role": "r"}))
	iam("AddRoleToInstanceProfile", "InstanceProfileName=p&RoleName=r", update("aws_iam_instance_profile", profile))
	iam("RemoveRoleFromInstanceProfile", "InstanceProfileName=p&RoleName=r", update("aws_iam_instance_profile", profile))
	iam("CreatePolicy", "PolicyName=p", create("aws_iam_policy", v{"name": "p"}))
	iam("DeletePolicy", "PolicyArn="+arn, del("aws_iam_policy", policy))
	for _, action := range []string{"CreatePolicyVersion", "DeletePolicyVersion", "SetDefaultPolicyVersion", "TagPolicy", "UntagPolicy"} {
		iam(action, "PolicyArn="+arn, update("aws_iam_policy", policy))
	}

	ec2("CreateVpc", "CidrBlock=10.0.0.0%2F16", create("aws_vpc", v{}))
	ec2("ModifyVpcAttribute", "VpcId=vpc-1", update("aws_vpc", v{"id": "vpc-1"}))
	ec2("DeleteVpc", "VpcId=vpc-1", del("aws_vpc", v{"id": "vpc-1"}))
	ec2("CreateSubnet", "VpcId=vpc-1", create("aws_subnet", v{"vpc_id": "vpc-1"}))
	ec2("DeleteSecurityGroup", "GroupId=sg-1", del("aws_security_group", sg))
	for action, kind := range map[string]string{"Ingress": "ingress", "Egress": "egress"} {
		typ := "aws_vpc_security_group_" + kind + "_rule"
		ec2("AuthorizeSecurityGroup"+action, "GroupId=sg-1", create(typ, v{"security_group_id": "sg-1"}))
		ec2("RevokeSecurityGroup"+action, "GroupId=sg-1&SecurityGroupRuleId.1=sgr-1", del(typ, rule))
	}
	ec2("CreateRouteTable", "VpcId=vpc-1", create("aws_route_table", v{"vpc_id": "vpc-1"}))
	destination := "RouteTableId=rtb-1&DestinationCidrBlock=10.0.0.0%2F8"
	ec2("CreateRoute", destination, create("aws_route", route))
	ec2("ReplaceRoute", destination, update("aws_route", route))
	ec2("DeleteRoute", destination, del("aws_route", route))
	ec2("AssociateRouteTable", "RouteTableId=rtb-1&SubnetId=subnet-1",
		create("aws_route_table_association", v{"route_table_id": "rtb-1", "subnet_id": "subnet-1", "gateway_id": nil}))
	// The other kinds of destination, and the association of a gateway.
	for param, attribute := range map[string]string{"DestinationIpv6CidrBlock": "destination_ipv6_cidr_block",
		"DestinationPrefixListId": "destination_prefix_list_id"} {
		other := v{"route_table_id": "rtb-1", "destination_cidr_block": nil, "destination_ipv6_cidr_block": nil,
			"destination_prefix_list_id": nil}
		other[attribute] = "d1"
		ec2("CreateRoute", "RouteTableId=rtb-1&"+param+"=d1", create("aws_route", other))
		ec2("DeleteRoute", "RouteTableId=rtb-1&"+param+"=d1", del("aws_route", other))
	}
	ec2("AssociateRouteTable", "RouteTableId=rtb-1&GatewayId=igw-1",
		create("aws_route_table_association", v{"route_table_id": "rtb-1", "subnet_id": nil, "gateway_id": "igw-1"}))
	ec2("CreateInternetGateway", "", create("aws_internet_gateway", v{"vpc_id": "vpc-1"}))
	ec2("AttachInternetGateway", "InternetGatewayId=igw-1&VpcId=vpc-1", create("aws_internet_gateway_attachment",
		v{"internet_gateway_id": "igw-1", "vpc_id": "vpc-1"}))
	ec2("DetachInternetGateway", "InternetGatewayId=igw-1&VpcId=vpc-1", del("aws_internet_gateway_attachment", gateway))
	ec2("CreateNatGateway", "SubnetId=subnet-1&AllocationId=eipalloc-1", create("aws_nat_gateway", v{"subnet_id": "subnet-1"}))
	ec2("DeleteNatGateway", "NatGatewayId=nat-1", del("aws_nat_gateway", v{"id": "nat-1"}))
	ec2("AllocateAddress", "Domain=vpc", create("aws_eip", v{}))
	ec2("ReleaseAddress", "AllocationId=eipalloc-1", del("aws_eip", v{"id": "eipalloc-1"}))
	ec2("RunInstances", "ImageId=ami-1&SubnetId=subnet-1", create("aws_instance", v{"subnet_id": "subnet-1"}))
	ec2("ModifyInstanceAttribute", "InstanceId=i-1", update("aws_instance", v{"id": "i-1"}))
	ec2("ModifyInstanceMetadataOptions", "InstanceId=i-1", update("aws_instance", v{"id": "i-1"}))
	ec2("TerminateInstances", "InstanceId.1=i-1", del("aws_instance", v{"id": "i-1"}))
	for _, action := range []string{"StopInstances", "StartInstances", "RebootInstances", "MonitorInstances", "UnmonitorInstances"} {
		ec2(action, "InstanceId.1=i-1", update("aws_instance", v{"id": "i-1"}))
	}
	ec2("CreateNetworkInterface", "SubnetId=subnet-1", create("aws_network_interface", v{"subnet_id": "subnet-1"}))
	ec2("DeleteNetworkInterface", "NetworkInterfaceId=eni-1", del("aws_network_interface", v{"id": "eni-1"}))
	ec2("CreateVolume", "Size=1", create("aws_ebs_volume", v{}))
	ec2("ModifyVolume", "VolumeId=vol-1", update("aws_ebs_volume", v{"id": "vol-1"}))
	ec2("DeleteVolume", "VolumeId=vol-1", del("aws_ebs_volume", v{"id": "vol-1"}))
	ec2("CreateNetworkAcl", "VpcId=vpc-1", create("aws_network_acl", v{"vpc_id": "vpc-1", "subnet_ids": []any{"subnet-1"}}))
	ec2("CreateFlowLogs", "ResourceId.1=vpc-1", create("aws_flow_log", v{"vpc_id": "vpc-1"}))
	ec2("CreateVpcEndpoint", "VpcId=vpc-1&RouteTableId.1=rtb-1",
		create("aws_vpc_endpoint", v{"vpc_id": "vpc-1", "route_table_ids": []any{"rtb-1"}}))
	ec2("CreateTags", "ResourceId.1=vpc-1", update("aws_vpc", v{"id": "vpc-1"}))
	ec2("DeleteTags", "ResourceId.1=sg-1", update("aws_security_group", sg))

	// What layer 1 claims and the call does not, by the beginning of the key.
	exceptions := map[string][]string{
		// The name of a group, which the call does not say. Who creates a group
		// of that name holds it, and AWS refuses a second one in the VPC while
		// this one is there.
		"EC2:DeleteSecurityGroup": {"real:aws/aws_security_group/name=", "real:aws/aws_security_group/vpc_id="},
		"EC2:DeleteTags":          {"real:aws/aws_security_group/name=", "real:aws/aws_security_group/vpc_id="},
		// What a later call of the same change makes, and claims or counts.
		"IAM:CreateInstanceProfile": {"real:aws/aws_iam_role/"},                                         // AddRoleToInstanceProfile
		"EC2:CreateInternetGateway": {"real:aws/aws_vpc/", "real:aws/aws_internet_gateway_attachment/"}, // AttachInternetGateway
		"EC2:CreateNetworkAcl":      {"real:aws/aws_subnet/", "real:aws/aws_network_acl_association/"},  // ReplaceNetworkAclAssociation, unknown
	}

	listed := proxy.Actions()
	for name := range cases {
		if !slices.Contains(listed, name) {
			t.Errorf("%s has a case and no entry", name)
		}
	}
	for _, name := range listed {
		of, ok := cases[name]
		if !ok {
			t.Errorf("%s has no case", name)
			continue
		}
		for _, c := range of {
			t.Run(name, func(t *testing.T) {
				bounded := boundedTest(t)
				noDNS(t)
				service, action, _ := strings.Cut(name, ":")
				host := map[string]string{"IAM": iamHost, "EC2": ec2Host}[service]
				guard := &keptCalls{}
				provide(bounded, t, guard, []call{{host: host, form: strings.TrimSuffix("Action="+action+"&"+c.form, "&")}})
				if len(guard.calls) > 1 {
					t.Fatalf("%+v", guard.calls)
				}
				g := &writeGuard{policy: builtinPolicy(t)}
				claimed := map[footprint.Key]footprint.Mode{}
				for _, one := range guard.calls {
					for _, target := range one.Targets {
						for _, claim := range g.claimsOf(service, target) {
							if claimed[claim.Key] != footprint.Write {
								claimed[claim.Key] = claim.Mode
							}
						}
					}
				}
				var missing []string
				for _, claim := range claimsOfPlan(t, c.change) {
					key := string(claim.Key)
					// The claim on a type as a whole is of strict mode, and holds
					// the key of every object of the type.
					if !strings.HasPrefix(key, "real:") || strings.HasSuffix(key, "/*") {
						continue
					}
					if mode := claimed[claim.Key]; mode != footprint.Write && mode != claim.Mode {
						excepted := slices.ContainsFunc(exceptions[name], func(prefix string) bool { return strings.HasPrefix(key, prefix) })
						if !excepted {
							missing = append(missing, key+" "+string(claim.Mode))
						}
					}
				}
				if len(missing) > 0 {
					t.Errorf("layer 1 claims, and the call does not: %q (claimed %v)", missing, claimed)
				}
			})
		}
	}
}
