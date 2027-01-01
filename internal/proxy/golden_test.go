package proxy

import (
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// golden is every entry of the table: what it writes, and after the bar every
// parameter that it takes for one that writes nothing. A parameter that is moved
// from the one side to the other passes silently, so each is written here once
// more, and a change of the table is a change of this list.
var golden = map[string]string{
	"EC2:AllocateAddress":               "nothing | Domain NetworkBorderGroup PublicIpv4Pool TagSpecification.N.ResourceType TagSpecification.N.Tag.N.Key TagSpecification.N.Tag.N.Value",
	"EC2:AssociateRouteTable":           "RouteTableId>aws_route_table child, SubnetId>aws_subnet child optional | GatewayId TagSpecification.N.ResourceType TagSpecification.N.Tag.N.Key TagSpecification.N.Tag.N.Value",
	"EC2:AttachInternetGateway":         "InternetGatewayId>aws_internet_gateway, VpcId>aws_internet_gateway_attachment, VpcId>aws_vpc child | ",
	"EC2:AuthorizeSecurityGroupEgress":  "GroupId>aws_security_group child | CidrIp FromPort IpPermissions.N.FromPort IpPermissions.N.IpProtocol IpPermissions.N.IpRanges.N.CidrIp IpPermissions.N.IpRanges.N.Description IpPermissions.N.Ipv6Ranges.N.CidrIpv6 IpPermissions.N.Ipv6Ranges.N.Description IpPermissions.N.PrefixListIds.N.Description IpPermissions.N.PrefixListIds.N.PrefixListId IpPermissions.N.ToPort IpPermissions.N.UserIdGroupPairs.N.Description IpPermissions.N.UserIdGroupPairs.N.GroupId IpPermissions.N.UserIdGroupPairs.N.UserId IpPermissions.N.UserIdGroupPairs.N.VpcId IpProtocol TagSpecification.N.ResourceType TagSpecification.N.Tag.N.Key TagSpecification.N.Tag.N.Value ToPort",
	"EC2:AuthorizeSecurityGroupIngress": "GroupId>aws_security_group child | CidrIp FromPort IpPermissions.N.FromPort IpPermissions.N.IpProtocol IpPermissions.N.IpRanges.N.CidrIp IpPermissions.N.IpRanges.N.Description IpPermissions.N.Ipv6Ranges.N.CidrIpv6 IpPermissions.N.Ipv6Ranges.N.Description IpPermissions.N.PrefixListIds.N.Description IpPermissions.N.PrefixListIds.N.PrefixListId IpPermissions.N.ToPort IpPermissions.N.UserIdGroupPairs.N.Description IpPermissions.N.UserIdGroupPairs.N.GroupId IpPermissions.N.UserIdGroupPairs.N.UserId IpPermissions.N.UserIdGroupPairs.N.VpcId IpProtocol TagSpecification.N.ResourceType TagSpecification.N.Tag.N.Key TagSpecification.N.Tag.N.Value ToPort",
	"EC2:CreateFlowLogs":                "nothing | DeliverLogsPermissionArn LogDestination LogDestinationType LogFormat LogGroupName MaxAggregationInterval ResourceId.N ResourceType TagSpecification.N.ResourceType TagSpecification.N.Tag.N.Key TagSpecification.N.Tag.N.Value TrafficType",
	"EC2:CreateInternetGateway":         "nothing | TagSpecification.N.ResourceType TagSpecification.N.Tag.N.Key TagSpecification.N.Tag.N.Value",
	"EC2:CreateNatGateway":              "nothing | AllocationId ConnectivityType PrivateIpAddress SubnetId TagSpecification.N.ResourceType TagSpecification.N.Tag.N.Key TagSpecification.N.Tag.N.Value",
	"EC2:CreateNetworkAcl":              "VpcId>aws_vpc child | TagSpecification.N.ResourceType TagSpecification.N.Tag.N.Key TagSpecification.N.Tag.N.Value",
	"EC2:CreateNetworkInterface":        "nothing | Description InterfaceType PrivateIpAddress SecurityGroupId.N SubnetId TagSpecification.N.ResourceType TagSpecification.N.Tag.N.Key TagSpecification.N.Tag.N.Value",
	"EC2:CreateRoute":                   "RouteTableId>aws_route_table child | CarrierGatewayId CoreNetworkArn DestinationCidrBlock DestinationIpv6CidrBlock DestinationPrefixListId EgressOnlyInternetGatewayId GatewayId InstanceId LocalGatewayId NatGatewayId NetworkInterfaceId TransitGatewayId VpcEndpointId VpcPeeringConnectionId",
	"EC2:CreateRouteTable":              "VpcId>aws_vpc child | TagSpecification.N.ResourceType TagSpecification.N.Tag.N.Key TagSpecification.N.Tag.N.Value",
	"EC2:CreateSubnet":                  "VpcId>aws_vpc child | AvailabilityZone AvailabilityZoneId CidrBlock Ipv6CidrBlock Ipv6Native TagSpecification.N.ResourceType TagSpecification.N.Tag.N.Key TagSpecification.N.Tag.N.Value",
	"EC2:CreateTags":                    "tags | Tag.N.Key Tag.N.Value",
	"EC2:CreateVolume":                  "nothing | AvailabilityZone Encrypted Iops KmsKeyId Size SnapshotId TagSpecification.N.ResourceType TagSpecification.N.Tag.N.Key TagSpecification.N.Tag.N.Value Throughput VolumeType",
	"EC2:CreateVpc":                     "nothing | AmazonProvidedIpv6CidrBlock CidrBlock InstanceTenancy TagSpecification.N.ResourceType TagSpecification.N.Tag.N.Key TagSpecification.N.Tag.N.Value",
	"EC2:CreateVpcEndpoint":             "RouteTableId.N>aws_route_table child optional, VpcId>aws_vpc child | IpAddressType PolicyDocument PrivateDnsEnabled SecurityGroupId.N ServiceName SubnetId.N TagSpecification.N.ResourceType TagSpecification.N.Tag.N.Key TagSpecification.N.Tag.N.Value VpcEndpointType",
	"EC2:DeleteNatGateway":              "NatGatewayId>aws_nat_gateway | ",
	"EC2:DeleteNetworkInterface":        "NetworkInterfaceId>aws_network_interface | ",
	"EC2:DeleteRoute":                   "RouteTableId>aws_route_table child | DestinationCidrBlock DestinationIpv6CidrBlock DestinationPrefixListId",
	"EC2:DeleteSecurityGroup":           "GroupId>aws_security_group | ",
	"EC2:DeleteTags":                    "tags | Tag.N.Key Tag.N.Value",
	"EC2:DeleteVolume":                  "VolumeId>aws_ebs_volume | ",
	"EC2:DeleteVpc":                     "VpcId>aws_vpc | ",
	"EC2:DetachInternetGateway":         "InternetGatewayId>aws_internet_gateway, VpcId>aws_internet_gateway_attachment, VpcId>aws_vpc child | ",
	"EC2:ModifyInstanceAttribute":       "InstanceId>aws_instance | DisableApiStop.Value DisableApiTermination.Value EbsOptimized.Value GroupId.N InstanceInitiatedShutdownBehavior.Value InstanceType.Value SourceDestCheck.Value UserData.Value",
	"EC2:ModifyInstanceMetadataOptions": "InstanceId>aws_instance | HttpEndpoint HttpProtocolIpv6 HttpPutResponseHopLimit HttpTokens InstanceMetadataTags",
	"EC2:ModifyVolume":                  "VolumeId>aws_ebs_volume | Iops MultiAttachEnabled Size Throughput VolumeType",
	"EC2:ModifyVpcAttribute":            "VpcId>aws_vpc | EnableDnsHostnames.Value EnableDnsSupport.Value EnableNetworkAddressUsageMetrics.Value",
	"EC2:MonitorInstances":              "InstanceId.N>aws_instance | Force Hibernate SkipOsShutdown",
	"EC2:RebootInstances":               "InstanceId.N>aws_instance | Force Hibernate SkipOsShutdown",
	"EC2:ReleaseAddress":                "AllocationId>aws_eip | NetworkBorderGroup",
	"EC2:ReplaceRoute":                  "RouteTableId>aws_route_table child | CarrierGatewayId CoreNetworkArn DestinationCidrBlock DestinationIpv6CidrBlock DestinationPrefixListId EgressOnlyInternetGatewayId GatewayId InstanceId LocalGatewayId NatGatewayId NetworkInterfaceId TransitGatewayId VpcEndpointId VpcPeeringConnectionId",
	"EC2:RevokeSecurityGroupEgress":     "GroupId>aws_security_group child, SecurityGroupRuleId.N>aws_vpc_security_group_egress_rule, SecurityGroupRuleId.N>aws_vpc_security_group_ingress_rule | ",
	"EC2:RevokeSecurityGroupIngress":    "GroupId>aws_security_group child, SecurityGroupRuleId.N>aws_vpc_security_group_egress_rule, SecurityGroupRuleId.N>aws_vpc_security_group_ingress_rule | ",
	"EC2:RunInstances":                  "nothing | BlockDeviceMapping.N.DeviceName BlockDeviceMapping.N.Ebs.DeleteOnTermination BlockDeviceMapping.N.Ebs.Encrypted BlockDeviceMapping.N.Ebs.Iops BlockDeviceMapping.N.Ebs.KmsKeyId BlockDeviceMapping.N.Ebs.Throughput BlockDeviceMapping.N.Ebs.VolumeSize BlockDeviceMapping.N.Ebs.VolumeType CreditSpecification.CpuCredits DisableApiStop DisableApiTermination EbsOptimized HibernationOptions.Configured IamInstanceProfile.Arn IamInstanceProfile.Name ImageId InstanceInitiatedShutdownBehavior InstanceType KeyName MaxCount MetadataOptions.HttpEndpoint MetadataOptions.HttpPutResponseHopLimit MetadataOptions.HttpTokens MetadataOptions.InstanceMetadataTags MinCount Monitoring.Enabled Placement.AvailabilityZone Placement.Tenancy PrivateIpAddress SecurityGroupId.N SubnetId TagSpecification.N.ResourceType TagSpecification.N.Tag.N.Key TagSpecification.N.Tag.N.Value UserData",
	"EC2:StartInstances":                "InstanceId.N>aws_instance | Force Hibernate SkipOsShutdown",
	"EC2:StopInstances":                 "InstanceId.N>aws_instance | Force Hibernate SkipOsShutdown",
	"EC2:TerminateInstances":            "InstanceId.N>aws_instance | Force Hibernate SkipOsShutdown",
	"EC2:UnmonitorInstances":            "InstanceId.N>aws_instance | Force Hibernate SkipOsShutdown",
	"IAM:AddRoleToInstanceProfile":      "InstanceProfileName>aws_iam_instance_profile name, RoleName>aws_iam_role name child | ",
	"IAM:AttachGroupPolicy":             "GroupName>aws_iam_group name child, PolicyArn>aws_iam_policy child | ",
	"IAM:AttachRolePolicy":              "PolicyArn>aws_iam_policy child, RoleName>aws_iam_role name child | ",
	"IAM:AttachUserPolicy":              "PolicyArn>aws_iam_policy child, UserName>aws_iam_user name child | ",
	"IAM:CreateGroup":                   "GroupName>aws_iam_group name | Path",
	"IAM:CreateInstanceProfile":         "InstanceProfileName>aws_iam_instance_profile name | Path Tags.member.N.Key Tags.member.N.Value",
	"IAM:CreatePolicy":                  "PolicyName>aws_iam_policy name | Description Path PolicyDocument Tags.member.N.Key Tags.member.N.Value",
	"IAM:CreatePolicyVersion":           "PolicyArn>aws_iam_policy | PolicyDocument SetAsDefault",
	"IAM:CreateRole":                    "RoleName>aws_iam_role name | AssumeRolePolicyDocument Description MaxSessionDuration Path PermissionsBoundary Tags.member.N.Key Tags.member.N.Value",
	"IAM:CreateUser":                    "UserName>aws_iam_user name | AssumeRolePolicyDocument Description MaxSessionDuration Path PermissionsBoundary Tags.member.N.Key Tags.member.N.Value",
	"IAM:DeleteGroup":                   "GroupName>aws_iam_group name | ",
	"IAM:DeleteGroupPolicy":             "GroupName>aws_iam_group name child | PolicyName",
	"IAM:DeletePolicy":                  "PolicyArn>aws_iam_policy | ",
	"IAM:DeletePolicyVersion":           "PolicyArn>aws_iam_policy | VersionId",
	"IAM:DeleteRole":                    "RoleName>aws_iam_role name | ",
	"IAM:DeleteRolePermissionsBoundary": "RoleName>aws_iam_role name | ",
	"IAM:DeleteRolePolicy":              "RoleName>aws_iam_role name child | PolicyName",
	"IAM:DeleteUser":                    "UserName>aws_iam_user name | ",
	"IAM:DeleteUserPermissionsBoundary": "UserName>aws_iam_user name | ",
	"IAM:DeleteUserPolicy":              "UserName>aws_iam_user name child | PolicyName",
	"IAM:DetachGroupPolicy":             "GroupName>aws_iam_group name child, PolicyArn>aws_iam_policy child | ",
	"IAM:DetachRolePolicy":              "PolicyArn>aws_iam_policy child, RoleName>aws_iam_role name child | ",
	"IAM:DetachUserPolicy":              "PolicyArn>aws_iam_policy child, UserName>aws_iam_user name child | ",
	"IAM:PutGroupPolicy":                "GroupName>aws_iam_group name child | PolicyDocument PolicyName",
	"IAM:PutRolePermissionsBoundary":    "RoleName>aws_iam_role name | PermissionsBoundary",
	"IAM:PutRolePolicy":                 "RoleName>aws_iam_role name child | PolicyDocument PolicyName",
	"IAM:PutUserPermissionsBoundary":    "UserName>aws_iam_user name | PermissionsBoundary",
	"IAM:PutUserPolicy":                 "UserName>aws_iam_user name child | PolicyDocument PolicyName",
	"IAM:RemoveRoleFromInstanceProfile": "InstanceProfileName>aws_iam_instance_profile name, RoleName>aws_iam_role name child | ",
	"IAM:SetDefaultPolicyVersion":       "PolicyArn>aws_iam_policy | VersionId",
	"IAM:TagPolicy":                     "PolicyArn>aws_iam_policy | Tags.member.N.Key Tags.member.N.Value",
	"IAM:TagRole":                       "RoleName>aws_iam_role name | Tags.member.N.Key Tags.member.N.Value",
	"IAM:TagUser":                       "UserName>aws_iam_user name | Tags.member.N.Key Tags.member.N.Value",
	"IAM:UntagPolicy":                   "PolicyArn>aws_iam_policy | TagKeys.member.N",
	"IAM:UntagRole":                     "RoleName>aws_iam_role name | TagKeys.member.N",
	"IAM:UntagUser":                     "UserName>aws_iam_user name | TagKeys.member.N",
	"IAM:UpdateAssumeRolePolicy":        "RoleName>aws_iam_role name | PolicyDocument",
	"IAM:UpdateGroup":                   "GroupName>aws_iam_group name | NewPath",
	"IAM:UpdateRole":                    "RoleName>aws_iam_role name | Description MaxSessionDuration",
	"IAM:UpdateRoleDescription":         "RoleName>aws_iam_role name | Description MaxSessionDuration",
	"IAM:UpdateUser":                    "UserName>aws_iam_user name | NewPath",
}

// described is an entry in the form of golden.
func described(e entry) string {
	var out []string
	for _, p := range slices.Sorted(maps.Keys(e.writes)) {
		for _, o := range e.writes[p] {
			s := p + ">" + o.typ
			if o.name {
				s += " name"
			}
			if o.child {
				s += " child"
			}
			if slices.Contains(e.optional, p) {
				s += " optional"
			}
			out = append(out, s)
		}
	}
	slices.Sort(out)
	if e.nothing {
		out = append(out, "nothing")
	}
	if e.tags {
		out = append(out, "tags")
	}
	other := slices.Clone(e.other)
	slices.Sort(other)
	return strings.Join(out, ", ") + " | " + strings.Join(other, " ")
}

func TestTheTableIsAsWrittenDown(t *testing.T) {
	seen := map[string]bool{}
	for service, entries := range actions {
		for action, e := range entries {
			name := service + ":" + action
			seen[name] = true
			if got := described(e); got != golden[name] {
				t.Errorf("%s:\n got %q\nwant %q", name, got, golden[name])
			}
		}
	}
	for name := range golden {
		if !seen[name] {
			t.Errorf("%s is written down and has no entry", name)
		}
	}
}

// The answer to each of these has the ID of what the call made, in this
// element, for an object of this type.
func TestWhatIsTakenForCreated(t *testing.T) {
	want := map[string]string{
		"EC2:CreateVpc": "vpcId aws_vpc", "EC2:CreateSubnet": "subnetId aws_subnet",
		"EC2:CreateSecurityGroup": "groupId aws_security_group", "EC2:CreateRouteTable": "routeTableId aws_route_table",
		"EC2:CreateInternetGateway": "internetGatewayId aws_internet_gateway", "EC2:CreateNatGateway": "natGatewayId aws_nat_gateway",
		"EC2:CreateNetworkInterface": "networkInterfaceId aws_network_interface", "EC2:CreateNetworkAcl": "networkAclId aws_network_acl",
		"EC2:CreateVolume": "volumeId aws_ebs_volume", "EC2:AllocateAddress": "allocationId aws_eip",
		"EC2:RunInstances":                  "instanceId aws_instance",
		"EC2:AuthorizeSecurityGroupIngress": "securityGroupRuleId aws_vpc_security_group_ingress_rule",
		"EC2:AuthorizeSecurityGroupEgress":  "securityGroupRuleId aws_vpc_security_group_egress_rule",
		"EC2:CreateVpcEndpoint":             "vpcEndpointId aws_vpc_endpoint",
		"IAM:CreatePolicy":                  "Arn aws_iam_policy",
	}
	got := map[string]string{}
	for name, c := range created {
		got[name] = c.element + " " + c.typ
	}
	if !maps.Equal(got, want) {
		t.Errorf("%q", got)
	}
	for name, w := range want {
		service, action, _ := strings.Cut(name, ":")
		element, typ, _ := strings.Cut(w, " ")
		g := &guarding{}
		answer := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(
			"<R><other>no</other><" + element + ">made-1</" + element + "></R>"))}
		noteCreated(g, service, action, answer)
		if !slices.Equal(g.made, []string{typ + " made-1"}) {
			t.Errorf("%s: %q", name, g.made)
		}
	}
}
