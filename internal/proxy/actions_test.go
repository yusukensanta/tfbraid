package proxy

import (
	"io"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func targets(call Call) (out []string) {
	for _, t := range call.Targets {
		s := t.Type + " " + t.ID
		if len(t.Values) > 0 {
			s += "[" + strings.Join(t.Values, ",") + "]"
		}
		if t.Child {
			s += " child"
		}
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}

// request is a call of IAM or EC2 as the SDK sends it, and what is made of it.
func request(t *testing.T, service, body string) Call {
	t.Helper()
	r := httptest.NewRequest("POST", "/", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	host := map[string]string{"IAM": "iam.amazonaws.com", "EC2": "ec2.us-east-1.amazonaws.com"}[service]
	call, _, write := decodeWrite(host, r)
	if !write {
		t.Errorf("%s: not taken for a write", body)
	}
	if left, err := io.ReadAll(r.Body); err != nil || string(left) != body {
		t.Errorf("%s: the body was not left: %q %v", body, left, err)
	}
	return call
}

// Every action of the table has a case here, with exactly what it writes. An
// entry without parameters writes nothing that is there, on purpose.
func TestEveryActionOfTheTable(t *testing.T) {
	type a struct {
		params string
		want   []string
	}
	of := func(params string, want ...string) a {
		slices.Sort(want)
		return a{params, want}
	}
	const vpc, rtb = "VpcId=vpc-1", "RouteTableId=rtb-1"
	role := func(more string) a { return of("RoleName=r"+more, "aws_iam_role r") }
	user := func(more string) a { return of("UserName=u"+more, "aws_iam_user u") }
	group := func(more string) a { return of("GroupName=g"+more, "aws_iam_group g") }
	profile := func(more string) a { return of("InstanceProfileName=p"+more, "aws_iam_instance_profile p") }
	policy := func(more string) a {
		return of("PolicyArn=arn:aws:iam::1:policy%2Fpath%2Fp"+more, "aws_iam_policy arn:aws:iam::1:policy/path/p", "aws_iam_policy p")
	}
	attach := func(holder, name string) a {
		kind := "aws_iam_" + strings.ToLower(holder)
		return of(holder+"Name="+name+"&PolicyArn=arn:p", "aws_iam_policy arn:p child", kind+" "+name+" child",
			kind+"_policy_attachment ["+name+",arn:p]")
	}
	inline := func(holder, name, more string) a {
		kind := "aws_iam_" + strings.ToLower(holder)
		return of(holder+"Name="+name+"&PolicyName=in"+more, kind+" "+name+" child", kind+"_policy "+name+":in["+name+",in]")
	}
	into := of("InstanceProfileName=p&RoleName=r", "aws_iam_instance_profile p", "aws_iam_role r child")
	instances := of("InstanceId.1=i-1&InstanceId.2=i-2", "aws_instance i-1", "aws_instance i-2")
	sg := "GroupId=sg-1&IpPermissions.1.IpProtocol=tcp&IpPermissions.1.FromPort=1&IpPermissions.1.IpRanges.1.CidrIp=10.0.0.0%2F8" +
		"&IpPermissions.1.UserIdGroupPairs.1.GroupId=sg-2"
	igw := of("InternetGatewayId=igw-1&"+vpc, "aws_internet_gateway igw-1", "aws_internet_gateway_attachment igw-1:vpc-1",
		"aws_internet_gateway_attachment vpc-1", "aws_vpc vpc-1 child")
	route := of(rtb+"&DestinationCidrBlock=10.0.0.0%2F8&NatGatewayId=nat-1", "aws_route [rtb-1,10.0.0.0/8]", "aws_route_table rtb-1 child")
	cases := map[string]map[string]a{
		"IAM": {
			"CreateRole": role("&Path=%2F&AssumeRolePolicyDocument=d&PermissionsBoundary=arn:b&Tags.member.1.Key=k&Tags.member.1.Value=v"),
			"UpdateRole": role("&Description=d"), "UpdateRoleDescription": role("&Description=d"),
			"UpdateAssumeRolePolicy": role("&PolicyDocument=d"), "TagRole": role("&Tags.member.1.Key=k"),
			"UntagRole": role("&TagKeys.member.1=k"), "PutRolePermissionsBoundary": role("&PermissionsBoundary=arn:b"),
			"DeleteRole": role(""), "DeleteRolePermissionsBoundary": role(""),
			"CreateUser": user("&Path=%2F"), "UpdateUser": user("&NewPath=%2Fa"), "TagUser": user("&Tags.member.1.Key=k"),
			"UntagUser": user("&TagKeys.member.1=k"), "PutUserPermissionsBoundary": user("&PermissionsBoundary=arn:b"),
			"DeleteUser": user(""), "DeleteUserPermissionsBoundary": user(""),
			"CreateGroup": group("&Path=%2F"), "UpdateGroup": group("&NewPath=%2Fa"), "DeleteGroup": group(""),
			"CreateInstanceProfile": profile("&Path=%2F"), "CreatePolicy": of("PolicyName=p&PolicyDocument=d", "aws_iam_policy p"),
			"CreatePolicyVersion": policy("&PolicyDocument=d&SetAsDefault=true"), "DeletePolicyVersion": policy("&VersionId=v1"),
			"SetDefaultPolicyVersion": policy("&VersionId=v1"), "TagPolicy": policy("&Tags.member.1.Key=k"),
			"UntagPolicy": policy("&TagKeys.member.1=k"), "DeletePolicy": policy(""),
			"AddRoleToInstanceProfile": into, "RemoveRoleFromInstanceProfile": into,
			"AttachRolePolicy": attach("Role", "r"), "DetachRolePolicy": attach("Role", "r"),
			"AttachUserPolicy": attach("User", "u"), "DetachUserPolicy": attach("User", "u"),
			"AttachGroupPolicy": attach("Group", "g"), "DetachGroupPolicy": attach("Group", "g"),
			"PutRolePolicy": inline("Role", "r", "&PolicyDocument=d"), "DeleteRolePolicy": inline("Role", "r", ""),
			"PutUserPolicy": inline("User", "u", "&PolicyDocument=d"), "DeleteUserPolicy": inline("User", "u", ""),
			"PutGroupPolicy": inline("Group", "g", "&PolicyDocument=d"), "DeleteGroupPolicy": inline("Group", "g", ""),
		},
		"EC2": {
			"CreateVpc":          of("CidrBlock=10.0.0.0%2F16&TagSpecification.1.ResourceType=vpc&TagSpecification.1.Tag.1.Key=k"),
			"ModifyVpcAttribute": of(vpc+"&EnableDnsHostnames.Value=true", "aws_vpc vpc-1"), "DeleteVpc": of(vpc, "aws_vpc vpc-1"),
			"CreateSubnet":                  of(vpc+"&CidrBlock=10.0.1.0%2F24", "aws_vpc vpc-1 child"),
			"DeleteSecurityGroup":           of("GroupId=sg-1", "aws_security_group sg-1"),
			"AuthorizeSecurityGroupIngress": of(sg, "aws_security_group sg-1 child"),
			"AuthorizeSecurityGroupEgress":  of(sg, "aws_security_group sg-1 child"),
			"RevokeSecurityGroupIngress": of("GroupId=sg-1&SecurityGroupRuleId.1=sgr-1", "aws_security_group sg-1 child",
				"aws_vpc_security_group_egress_rule sgr-1", "aws_vpc_security_group_ingress_rule sgr-1"),
			"RevokeSecurityGroupEgress": of("GroupId=sg-1&SecurityGroupRuleId.1=sgr-1", "aws_security_group sg-1 child",
				"aws_vpc_security_group_egress_rule sgr-1", "aws_vpc_security_group_ingress_rule sgr-1"),
			"CreateRouteTable": of(vpc, "aws_vpc vpc-1 child"),
			"CreateRoute":      route, "ReplaceRoute": route,
			"DeleteRoute": of(rtb+"&DestinationPrefixListId=pl-1", "aws_route [rtb-1,pl-1]", "aws_route_table rtb-1 child"),
			"AssociateRouteTable": of(rtb+"&SubnetId=subnet-1",
				"aws_route_table rtb-1 child", "aws_route_table_association subnet-1", "aws_subnet subnet-1 child"),
			"CreateInternetGateway": of(""),
			"AttachInternetGateway": igw, "DetachInternetGateway": igw,
			"CreateNatGateway": of("SubnetId=subnet-1&AllocationId=eipalloc-1&ClientToken=t"),
			"DeleteNatGateway": of("NatGatewayId=nat-1", "aws_nat_gateway nat-1"),
			"AllocateAddress":  of("Domain=vpc"), "ReleaseAddress": of("AllocationId=eipalloc-1", "aws_eip eipalloc-1"),
			"RunInstances":                  of("ImageId=ami-1&MinCount=1&MaxCount=1&SubnetId=subnet-1&SecurityGroupId.1=sg-1"),
			"ModifyInstanceAttribute":       of("InstanceId=i-1&GroupId.1=sg-1", "aws_instance i-1"),
			"ModifyInstanceMetadataOptions": of("InstanceId=i-1&HttpTokens=required", "aws_instance i-1"),
			"TerminateInstances":            instances,
			"StopInstances":                 instances,
			"StartInstances":                instances,
			"RebootInstances":               instances,
			"MonitorInstances":              instances,
			"UnmonitorInstances":            instances,
			"CreateNetworkInterface":        of("SubnetId=subnet-1&SecurityGroupId.1=sg-1"),
			"DeleteNetworkInterface":        of("NetworkInterfaceId=eni-1", "aws_network_interface eni-1"),
			"CreateVolume":                  of("AvailabilityZone=us-east-1a&Size=1"),
			"ModifyVolume":                  of("VolumeId=vol-1&Size=2", "aws_ebs_volume vol-1"),
			"DeleteVolume":                  of("VolumeId=vol-1", "aws_ebs_volume vol-1"),
			"CreateNetworkAcl":              of(vpc, "aws_vpc vpc-1 child"),
			"CreateFlowLogs":                of("ResourceId.1=vpc-1&ResourceType=VPC&TrafficType=ALL"),
			"CreateVpcEndpoint":             of(vpc+"&RouteTableId.1=rtb-1&SubnetId.1=subnet-1&ServiceName=s", "aws_route_table rtb-1 child", "aws_vpc vpc-1 child"),
			"CreateTags":                    of("ResourceId.1=vpc-1&ResourceId.2=sg-2&Tag.1.Key=k&Tag.1.Value=v", "aws_security_group sg-2", "aws_vpc vpc-1"),
			"DeleteTags":                    of("ResourceId.1=i-1&Tag.1.Key=k", "aws_instance i-1"),
		},
	}
	for service, entries := range actions {
		for name := range entries {
			if _, ok := cases[service][name]; !ok {
				t.Errorf("%s %s has no case", service, name)
			}
		}
	}
	for service, of := range cases {
		for name, c := range of {
			if _, ok := actions[service][name]; !ok {
				t.Errorf("%s %s has a case and no entry", service, name)
				continue
			}
			body := strings.TrimSuffix("Action="+name+"&Version=v&"+c.params, "&")
			call := request(t, service, body)
			if call.Unknown || !slices.Equal(targets(call), c.want) {
				t.Errorf("%s: unknown %t, %q", body, call.Unknown, targets(call))
			}
			// A parameter that the entry does not name makes the call unknown.
			if call := request(t, service, body+"&Surprise=1"); !call.Unknown || len(call.Targets) != 0 {
				t.Errorf("%s with a parameter of no entry: %q", name, targets(call))
			}
		}
	}
}

// What cannot be keyed in full is unknown as a whole: forwarded, counted, and
// never "nothing to claim".
func TestWhatIsNotKnownIsUnknown(t *testing.T) {
	for _, c := range []struct{ service, body string }{
		{"EC2", "Action=ModifySecurityGroupRules&GroupId=sg-1&SecurityGroupRule.1.SecurityGroupRuleId=sgr-1"},
		{"EC2", "Action=UpdateSecurityGroupRuleDescriptionsIngress&GroupId=sg-1"},
		{"EC2", "Action=UpdateSecurityGroupRuleDescriptionsEgress&GroupId=sg-1"},
		{"EC2", "Action=RevokeSecurityGroupIngress&GroupId=sg-1&IpPermissions.1.IpProtocol=tcp"},
		{"EC2", "Action=RevokeSecurityGroupEgress&GroupId=sg-1&CidrIp=10.0.0.0%2F8"},
		{"EC2", "Action=CreateNetworkAclEntry&NetworkAclId=acl-1&RuleNumber=1&Egress=false"},
		{"EC2", "Action=ReplaceNetworkAclEntry&NetworkAclId=acl-1&RuleNumber=1&Egress=false"},
		{"EC2", "Action=DeleteNetworkAclEntry&NetworkAclId=acl-1&RuleNumber=1&Egress=false"},
		{"IAM", "Action=AddUserToGroup&UserName=u&GroupName=g"},
		{"IAM", "Action=RemoveUserFromGroup&UserName=u&GroupName=g"},
		{"IAM", "Action=CreateLoginProfile&UserName=u&Password=p"},
		{"IAM", "Action=UpdateLoginProfile&UserName=u"},
		{"IAM", "Action=DeleteLoginProfile&UserName=u"},
		{"IAM", "Action=CreateAccessKey&UserName=u"},
		{"IAM", "Action=UpdateAccessKey&UserName=u&AccessKeyId=k&Status=Inactive"},
		{"IAM", "Action=DeleteAccessKey&UserName=u&AccessKeyId=k"},
		{"IAM", "Action=UpdateUser&UserName=u&NewUserName=v"},
		{"IAM", "Action=UpdateGroup&GroupName=g&NewGroupName=h"},
		{"IAM", "Action=UpdateAccountPasswordPolicy&MinimumPasswordLength=12"},
		{"IAM", "Action=CreateServiceLinkedRole&AWSServiceName=s"},
		{"EC2", "Action=ModifyVpcEndpoint&VpcEndpointId=vpce-1&AddRouteTableId.1=rtb-1"},
		{"EC2", "Action=ModifyVpcEndpoint&VpcEndpointId=vpce-1&RemoveRouteTableId.1=rtb-1"},
		{"EC2", "Action=ModifyVpcEndpoint&VpcEndpointId=vpce-1&PolicyDocument=d"},
		{"EC2", "Action=ReplaceRouteTableAssociation&AssociationId=rtbassoc-1&RouteTableId=rtb-1"},
		{"EC2", "Action=CreateSecurityGroup&VpcId=vpc-1&GroupName=g"},
		{"EC2", "Action=AssociateAddress&InstanceId=i-1&AllocationId=eipalloc-1"},
		{"EC2", "Action=CreateTags&ResourceId.1=vpce-1&Tag.1.Key=k"},
		{"EC2", "Action=CreateTags&ResourceId.1=sgr-1&Tag.1.Key=k"},
		{"EC2", "Action=CreateTags&ResourceId.1=vpc-1&ResourceId.2=rtbassoc-1&Tag.1.Key=k"},
		{"EC2", "Action=DeleteTags&ResourceId.1=zzz-1"},
		{"EC2", "Action=CreateTags&Tag.1.Key=k"},
		{"EC2", "Action=RunInstances&ImageId=ami-1&NetworkInterface.1.NetworkInterfaceId=eni-1"},
		// A change that claims a VPC, a table, or a role which the call does not name.
		{"EC2", "Action=DeleteSubnet&SubnetId=subnet-1"},
		{"EC2", "Action=ModifySubnetAttribute&SubnetId=subnet-1&MapPublicIpOnLaunch.Value=true"},
		{"EC2", "Action=DeleteRouteTable&RouteTableId=rtb-1"},
		{"EC2", "Action=DeleteNetworkAcl&NetworkAclId=acl-1"},
		{"EC2", "Action=DeleteInternetGateway&InternetGatewayId=igw-1"},
		{"EC2", "Action=DeleteVpcEndpoints&VpcEndpointId.1=vpce-1"},
		{"IAM", "Action=DeleteInstanceProfile&InstanceProfileName=p"},
		{"IAM", "Action=TagInstanceProfile&InstanceProfileName=p&Tags.member.1.Key=k"},
		{"IAM", "Action=UntagInstanceProfile&InstanceProfileName=p&TagKeys.member.1=k"},
		{"EC2", "Action=CreateTags&ResourceId.1=subnet-1&Tag.1.Key=k"},
		{"EC2", "Action=CreateTags&ResourceId.1=rtb-1&Tag.1.Key=k"},
		{"EC2", "Action=CreateTags&ResourceId.1=acl-1&Tag.1.Key=k"},
		{"EC2", "Action=CreateTags&ResourceId.1=igw-1&Tag.1.Key=k"},
		{"EC2", "Action=RevokeSecurityGroupIngress&SecurityGroupRuleId.1=sgr-1"},
		{"IAM", "Action=DeletePolicy&PolicyArn=nameless"},
		// A query that cannot be parsed would be left out without a word.
		// A scalar that comes twice.
		{"EC2", "Action=DeleteSubnet&SubnetId=subnet-1&SubnetId=subnet-2"},
		{"EC2", "Action=RunInstances&ImageId=ami-1&ImageId=ami-2"},
		// What an entry needs and does not get.
		{"EC2", "Action=ReleaseAddress&PublicIp=192.0.2.1"},
		{"EC2", "Action=ReleaseAddress"},
		{"EC2", "Action=DeleteSecurityGroup&GroupName=g"},
		{"EC2", "Action=AttachInternetGateway&InternetGatewayId=igw-1"},
		{"EC2", "Action=CreateRoute&RouteTableId=rtb-1"},
		{"EC2", "Action=CreateRoute&RouteTableId=rtb-1&DestinationCidrBlock=a&DestinationPrefixListId=b"},
		{"EC2", "Action=AssociateRouteTable&RouteTableId=rtb-1"},
		{"EC2", "Action=AssociateRouteTable&RouteTableId=rtb-1&GatewayId=zzz-1"},
		// Two actions, and IDs that no key can hold.
		{"EC2", "Action=DeleteVpc&Action=DeleteSubnet&VpcId=vpc-1"},
		{"EC2", "Action=DeleteVpc&VpcId=*"},
		{"IAM", "Action=DeleteRole&RoleName=a%00b"},
		{"IAM", "Action=DeleteRole&RoleName=a%ffb"},
		{"IAM", "Action=PutRolePolicy&RoleName=r&PolicyName=*&PolicyDocument=d"},
	} {
		if call := request(t, c.service, c.body); !call.Unknown || len(call.Targets) != 0 {
			t.Errorf("%s: unknown %t, %q", c.body, call.Unknown, targets(call))
		}
	}
}

// What S3 writes is told by its path and by the names in its query, of which
// every one is known.
func TestWhatACallOfS3Writes(t *testing.T) {
	object := []string{"aws_s3_bucket logs child", "aws_s3_object [logs,a/b]"}
	bucket := []string{"aws_s3_bucket logs"}
	for _, c := range []struct {
		method, target string
		unknown        bool
		want           []string
	}{
		{"PUT", "/", false, bucket},
		{"DELETE", "/?policy", false, bucket},
		{"PUT", "/?versioning", false, bucket},
		{"DELETE", "/?inventory&id=a", false, bucket},
		{"PUT", "/a/b", false, object},
		{"PUT", "/a/b?x-id=PutObject", false, object},
		{"POST", "/a/b?uploads", false, object},
		{"DELETE", "/a/b?versionId=1", false, object},
		{"POST", "/?delete", true, nil},
		{"POST", "/", true, nil},
		{"PUT", "/?surprise", true, nil},
		{"PUT", "/a/b?renameObject", true, nil},
		{"POST", "/a/b?restore", true, nil},
		{"PUT", "/a%0ab", true, nil},
		{"PUT", "/?policy;foo", true, nil},
		{"PUT", "/a/b?tagging&x=%zz", true, nil},
	} {
		r := httptest.NewRequest(c.method, c.target, nil)
		call, _, write := decodeWrite("logs.s3.amazonaws.com", r)
		if !write || call.Unknown != c.unknown || !slices.Equal(targets(call), c.want) {
			t.Errorf("%s %s: write %t, unknown %t, %q", c.method, c.target, write, call.Unknown, targets(call))
		}
	}
	for _, c := range []struct{ method, host, body string }{
		{"GET", "logs.s3.amazonaws.com", ""},
		{"POST", "sts.amazonaws.com", "Action=AssumeRole"},
		{"POST", "lambda.us-east-1.amazonaws.com", ""},
		{"POST", "iam.amazonaws.com", "Action=GetRole&RoleName=app"},
	} {
		r := httptest.NewRequest(c.method, "/", strings.NewReader(c.body))
		if c.body != "" {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		if call, _, write := decodeWrite(c.host, r); write {
			t.Errorf("%s %s %s: %+v", c.method, c.host, c.body, call)
		}
	}
}

// A query of the URL that cannot be parsed is not one without the pairs that
// failed: the call is unknown.
func TestAQueryThatCannotBeParsedIsUnknown(t *testing.T) {
	for _, target := range []string{"/?InstanceId.2=i-held;x", "/?a=%zz", "/?Action=DeleteVpc;"} {
		body := "Action=TerminateInstances&InstanceId.1=i-1"
		r := httptest.NewRequest("POST", "/", strings.NewReader(body))
		r.URL.RawQuery = target[2:]
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if call, _, write := decodeWrite("ec2.us-east-1.amazonaws.com", r); !write || !call.Unknown || len(call.Targets) != 0 {
			t.Errorf("%s: write %t, %+v", target, write, call)
		}
	}
}

// A gateway that is associated with a table is claimed under both of the types
// that it can be of, as the policy claims it.
func TestTheAssociationOfAGateway(t *testing.T) {
	call := request(t, "EC2", "Action=AssociateRouteTable&RouteTableId=rtb-1&GatewayId=igw-1")
	want := []string{"aws_internet_gateway igw-1 child", "aws_route_table rtb-1 child", "aws_route_table_association igw-1",
		"aws_vpn_gateway igw-1 child"}
	if call.Unknown || !slices.Equal(targets(call), want) {
		t.Errorf("unknown %t, %q", call.Unknown, targets(call))
	}
}
