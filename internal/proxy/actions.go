package proxy

import (
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// This file is the table of the write calls of IAM and EC2 that tfbraid knows
// (DESIGN.md 13.5, layer 3). An entry names every parameter that it knows of
// its action: those whose object it writes, and those that only refer to an
// object or are plain values. A request with any other parameter is unknown.
// An action belongs here only where the key of everything that it writes can be
// made as layer 1 makes it; one of which that is not so is left out, and is
// unknown. A test has a case for every entry.

// written is one object that the value of a parameter names, and is written.
type written struct {
	typ   string
	name  bool // Target.Name
	child bool // Target.Child
}

// entry is what is known of one action.
type entry struct {
	// writes are the parameters that name what is written. Each has to be in
	// the request, unless it is in optional.
	writes   map[string][]written
	optional []string
	// other are the parameters that write nothing: references and values.
	other []string
	// nothing says that the action writes nothing that is there: it makes a new
	// object, and what else it names it only refers to.
	nothing bool
	// tags says that ResourceId.N names what is written, of the type that its
	// prefix says.
	tags bool
}

// resourceIDs are the types by how an ID of EC2 begins, for the calls that name
// objects of any type. A subnet, a route table, an ACL, and a gateway are not
// here: a change of one claims its VPC too, which the call does not name.
var resourceIDs = map[string]string{
	"vpc-": "aws_vpc", "sg-": "aws_security_group", "i-": "aws_instance", "nat-": "aws_nat_gateway",
	"eni-": "aws_network_interface", "vol-": "aws_ebs_volume", "eipalloc-": "aws_eip",
}

// idPrefixes are how the IDs of EC2 begin, by the type. An ID of another form
// is none that a key can be made of: it is not what the provider would send,
// and could name the object in a way that does not meet its key.
var idPrefixes = map[string]string{
	"aws_vpc": "vpc", "aws_subnet": "subnet", "aws_security_group": "sg", "aws_route_table": "rtb", "aws_instance": "i",
	"aws_internet_gateway": "igw", "aws_vpn_gateway": "vgw", "aws_nat_gateway": "nat", "aws_network_acl": "acl",
	"aws_network_interface": "eni", "aws_ebs_volume": "vol", "aws_eip": "eipalloc",
	"aws_vpc_security_group_ingress_rule": "sgr", "aws_vpc_security_group_egress_rule": "sgr",
}

// idTail is what follows the prefix and "-" in an ID of EC2.
var idTail = regexp.MustCompile(`^[0-9a-z]+$`)

// wellFormed reports whether the ID of a target, and of the parts of it, has the
// form of its type.
func wellFormed(t Target) bool {
	if prefix, ok := idPrefixes[t.Type]; ok && t.ID != "" {
		tail, found := strings.CutPrefix(t.ID, prefix+"-")
		// A gateway of either type is claimed under both (see together).
		if !found && (prefix == "igw" || prefix == "vgw") {
			tail, found = strings.CutPrefix(t.ID, map[string]string{"igw": "vgw-", "vgw": "igw-"}[prefix])
		}
		if !found || !idTail.MatchString(tail) {
			return false
		}
	}
	return !slices.ContainsFunc(t.Parts, func(part Target) bool { return !wellFormed(part) })
}

// actions are the entries by service and action.
var actions = map[string]map[string]entry{"IAM": iamActions(), "EC2": ec2Actions()}

func iamActions() map[string]entry {
	out := map[string]entry{}
	tags := []string{"Tags.member.N.Key", "Tags.member.N.Value"}
	// own is an action on one object that it names.
	own := func(param, typ string, of []string, names ...string) {
		for _, a := range names {
			out[a] = entry{writes: map[string][]written{param: {{typ: typ, name: true}}}, other: of}
		}
	}
	create := slices.Concat(tags, []string{"Path", "Description", "MaxSessionDuration", "PermissionsBoundary", "AssumeRolePolicyDocument"})
	own("RoleName", "aws_iam_role", create, "CreateRole")
	own("RoleName", "aws_iam_role", []string{"Description", "MaxSessionDuration"}, "UpdateRole", "UpdateRoleDescription")
	own("RoleName", "aws_iam_role", []string{"PolicyDocument"}, "UpdateAssumeRolePolicy")
	own("RoleName", "aws_iam_role", tags, "TagRole")
	own("RoleName", "aws_iam_role", []string{"TagKeys.member.N"}, "UntagRole")
	own("RoleName", "aws_iam_role", []string{"PermissionsBoundary"}, "PutRolePermissionsBoundary")
	own("RoleName", "aws_iam_role", nil, "DeleteRole", "DeleteRolePermissionsBoundary")
	own("UserName", "aws_iam_user", create, "CreateUser")
	// A new name is another object, which the entry does not name.
	own("UserName", "aws_iam_user", []string{"NewPath"}, "UpdateUser")
	own("UserName", "aws_iam_user", tags, "TagUser")
	own("UserName", "aws_iam_user", []string{"TagKeys.member.N"}, "UntagUser")
	own("UserName", "aws_iam_user", []string{"PermissionsBoundary"}, "PutUserPermissionsBoundary")
	own("UserName", "aws_iam_user", nil, "DeleteUser", "DeleteUserPermissionsBoundary")
	own("GroupName", "aws_iam_group", []string{"Path"}, "CreateGroup")
	own("GroupName", "aws_iam_group", []string{"NewPath"}, "UpdateGroup")
	own("GroupName", "aws_iam_group", nil, "DeleteGroup")
	own("InstanceProfileName", "aws_iam_instance_profile", slices.Concat(tags, []string{"Path"}), "CreateInstanceProfile")
	// A change of an instance profile that is there, its tags and its delete
	// included, claims its role, which these calls do not name.
	own("PolicyName", "aws_iam_policy", slices.Concat(tags, []string{"Path", "Description", "PolicyDocument"}), "CreatePolicy")
	policy := func(of []string, names ...string) {
		for _, a := range names {
			out[a] = entry{writes: map[string][]written{"PolicyArn": {{typ: "aws_iam_policy"}}}, other: of}
		}
	}
	policy([]string{"PolicyDocument", "SetAsDefault"}, "CreatePolicyVersion")
	policy([]string{"VersionId"}, "DeletePolicyVersion", "SetDefaultPolicyVersion")
	policy(tags, "TagPolicy")
	policy([]string{"TagKeys.member.N"}, "UntagPolicy")
	policy(nil, "DeletePolicy")
	profile := entry{writes: map[string][]written{
		"InstanceProfileName": {{typ: "aws_iam_instance_profile", name: true}},
		"RoleName":            {{typ: "aws_iam_role", name: true, child: true}},
	}}
	out["AddRoleToInstanceProfile"], out["RemoveRoleFromInstanceProfile"] = profile, profile
	for _, holder := range []string{"Role", "User", "Group"} {
		of := written{typ: "aws_iam_" + strings.ToLower(holder), name: true, child: true}
		attach := entry{writes: map[string][]written{holder + "Name": {of}, "PolicyArn": {{typ: "aws_iam_policy", child: true}}}}
		out["Attach"+holder+"Policy"], out["Detach"+holder+"Policy"] = attach, attach
		inline := map[string][]written{holder + "Name": {of}}
		// The name of an inline policy is part of the pair, which is added.
		out["Put"+holder+"Policy"] = entry{writes: inline, other: []string{"PolicyName", "PolicyDocument"}}
		out["Delete"+holder+"Policy"] = entry{writes: inline, other: []string{"PolicyName"}}
	}
	return out
}

func ec2Actions() map[string]entry {
	out := map[string]entry{}
	tagged := []string{"TagSpecification.N.ResourceType", "TagSpecification.N.Tag.N.Key", "TagSpecification.N.Tag.N.Value"}
	with := func(more ...string) []string { return slices.Concat(tagged, more) }
	one := func(typ string) []written { return []written{{typ: typ}} }
	added := func(typ string) []written { return []written{{typ: typ, child: true}} }
	// alone is an action on one object that it names, which it writes alone.
	alone := func(param, typ string, other []string, names ...string) {
		for _, a := range names {
			out[a] = entry{writes: map[string][]written{param: one(typ)}, other: other}
		}
	}
	// under is one that only adds to what it names.
	under := func(param, typ string, other []string, names ...string) {
		for _, a := range names {
			out[a] = entry{writes: map[string][]written{param: added(typ)}, other: other}
		}
	}
	makes := func(name string, other []string) { out[name] = entry{nothing: true, other: other} }

	makes("CreateVpc", with("CidrBlock", "InstanceTenancy", "AmazonProvidedIpv6CidrBlock"))
	alone("VpcId", "aws_vpc", []string{"EnableDnsSupport.Value", "EnableDnsHostnames.Value",
		"EnableNetworkAddressUsageMetrics.Value"}, "ModifyVpcAttribute")
	alone("VpcId", "aws_vpc", nil, "DeleteVpc")
	under("VpcId", "aws_vpc", with("CidrBlock", "Ipv6CidrBlock", "AvailabilityZone", "AvailabilityZoneId", "Ipv6Native"), "CreateSubnet")
	// A change of a subnet, a route table, an ACL, or a gateway that is there
	// claims its VPC, which the call that makes it does not name.

	// CreateSecurityGroup claims a name in a VPC, which a plan keys with what
	// the call need not say, and so it is not here.
	alone("GroupId", "aws_security_group", nil, "DeleteSecurityGroup")
	permissions := []string{"IpProtocol", "FromPort", "ToPort", "CidrIp"}
	for _, p := range []string{"IpProtocol", "FromPort", "ToPort", "IpRanges.N.CidrIp", "IpRanges.N.Description",
		"Ipv6Ranges.N.CidrIpv6", "Ipv6Ranges.N.Description", "PrefixListIds.N.PrefixListId", "PrefixListIds.N.Description",
		"UserIdGroupPairs.N.GroupId", "UserIdGroupPairs.N.UserId", "UserIdGroupPairs.N.Description", "UserIdGroupPairs.N.VpcId"} {
		permissions = append(permissions, "IpPermissions.N."+p)
	}
	under("GroupId", "aws_security_group", with(permissions...), "AuthorizeSecurityGroupIngress", "AuthorizeSecurityGroupEgress")
	// A rule is revoked by its ID. One that is named by what it permits has
	// an ID that the call does not say. Which of the two types an ID is of,
	// it does not say either, and both are claimed.
	revoke := entry{writes: map[string][]written{
		"GroupId":               added("aws_security_group"),
		"SecurityGroupRuleId.N": {{typ: "aws_vpc_security_group_ingress_rule"}, {typ: "aws_vpc_security_group_egress_rule"}},
	}}
	out["RevokeSecurityGroupIngress"], out["RevokeSecurityGroupEgress"] = revoke, revoke

	under("VpcId", "aws_vpc", tagged, "CreateRouteTable")
	destinations := []string{"DestinationCidrBlock", "DestinationIpv6CidrBlock", "DestinationPrefixListId"}
	targets := slices.Concat(destinations, []string{"GatewayId", "NatGatewayId", "InstanceId", "NetworkInterfaceId",
		"TransitGatewayId", "VpcPeeringConnectionId", "VpcEndpointId", "EgressOnlyInternetGatewayId", "CarrierGatewayId",
		"LocalGatewayId", "CoreNetworkArn"})
	under("RouteTableId", "aws_route_table", targets, "CreateRoute", "ReplaceRoute")
	under("RouteTableId", "aws_route_table", destinations, "DeleteRoute")
	out["AssociateRouteTable"] = entry{
		writes:   map[string][]written{"RouteTableId": added("aws_route_table"), "SubnetId": added("aws_subnet")},
		optional: []string{"SubnetId"},
		// A gateway is of one of two types, by its ID: see targets.
		other: with("GatewayId"),
	}

	makes("CreateInternetGateway", tagged)
	attach := entry{writes: map[string][]written{
		"InternetGatewayId": one("aws_internet_gateway"),
		// The VPC, and the one place that it has for a gateway.
		"VpcId": {{typ: "aws_vpc", child: true}, {typ: "aws_internet_gateway_attachment"}},
	}}
	out["AttachInternetGateway"], out["DetachInternetGateway"] = attach, attach

	makes("CreateNatGateway", with("SubnetId", "AllocationId", "ConnectivityType", "PrivateIpAddress"))
	alone("NatGatewayId", "aws_nat_gateway", nil, "DeleteNatGateway")
	makes("AllocateAddress", with("Domain", "NetworkBorderGroup", "PublicIpv4Pool"))
	alone("AllocationId", "aws_eip", []string{"NetworkBorderGroup"}, "ReleaseAddress")

	makes("RunInstances", with("ImageId", "InstanceType", "MinCount", "MaxCount", "SubnetId", "SecurityGroupId.N", "KeyName",
		"UserData", "IamInstanceProfile.Name", "IamInstanceProfile.Arn", "Monitoring.Enabled", "EbsOptimized",
		"DisableApiTermination", "DisableApiStop", "InstanceInitiatedShutdownBehavior", "PrivateIpAddress",
		"Placement.AvailabilityZone", "Placement.Tenancy", "CreditSpecification.CpuCredits", "HibernationOptions.Configured",
		"MetadataOptions.HttpEndpoint", "MetadataOptions.HttpTokens", "MetadataOptions.HttpPutResponseHopLimit",
		"MetadataOptions.InstanceMetadataTags", "BlockDeviceMapping.N.DeviceName", "BlockDeviceMapping.N.Ebs.VolumeSize",
		"BlockDeviceMapping.N.Ebs.VolumeType", "BlockDeviceMapping.N.Ebs.DeleteOnTermination", "BlockDeviceMapping.N.Ebs.Encrypted",
		"BlockDeviceMapping.N.Ebs.KmsKeyId", "BlockDeviceMapping.N.Ebs.Iops", "BlockDeviceMapping.N.Ebs.Throughput"))
	alone("InstanceId", "aws_instance", []string{"InstanceType.Value", "GroupId.N", "DisableApiTermination.Value", "DisableApiStop.Value",
		"UserData.Value", "SourceDestCheck.Value", "EbsOptimized.Value", "InstanceInitiatedShutdownBehavior.Value"}, "ModifyInstanceAttribute")
	alone("InstanceId", "aws_instance", []string{"HttpTokens", "HttpEndpoint", "HttpPutResponseHopLimit", "InstanceMetadataTags",
		"HttpProtocolIpv6"}, "ModifyInstanceMetadataOptions")
	alone("InstanceId.N", "aws_instance", []string{"Force", "Hibernate", "SkipOsShutdown"},
		"TerminateInstances", "StopInstances", "StartInstances", "RebootInstances", "MonitorInstances", "UnmonitorInstances")

	makes("CreateNetworkInterface", with("SubnetId", "SecurityGroupId.N", "Description", "PrivateIpAddress", "InterfaceType"))
	alone("NetworkInterfaceId", "aws_network_interface", nil, "DeleteNetworkInterface")
	makes("CreateVolume", with("AvailabilityZone", "Size", "VolumeType", "Iops", "Throughput", "Encrypted", "KmsKeyId", "SnapshotId"))
	alone("VolumeId", "aws_ebs_volume", []string{"Size", "VolumeType", "Iops", "Throughput", "MultiAttachEnabled"}, "ModifyVolume")
	alone("VolumeId", "aws_ebs_volume", nil, "DeleteVolume")

	under("VpcId", "aws_vpc", tagged, "CreateNetworkAcl")
	// The entries of an ACL have a key of three parts, which is not made here.
	makes("CreateFlowLogs", with("ResourceId.N", "ResourceType", "TrafficType", "LogDestination", "LogDestinationType",
		"LogGroupName", "DeliverLogsPermissionArn", "LogFormat", "MaxAggregationInterval"))
	out["CreateVpcEndpoint"] = entry{
		writes:   map[string][]written{"VpcId": added("aws_vpc"), "RouteTableId.N": added("aws_route_table")},
		optional: []string{"RouteTableId.N"},
		other:    with("ServiceName", "VpcEndpointType", "PolicyDocument", "PrivateDnsEnabled", "SubnetId.N", "SecurityGroupId.N", "IpAddressType"),
	}
	keys := []string{"Tag.N.Key", "Tag.N.Value"}
	out["CreateTags"] = entry{tags: true, other: keys}
	out["DeleteTags"] = entry{tags: true, other: keys}
	return out
}

// Actions are the actions of the table, as "service:action".
func Actions() []string {
	var out []string
	for service, entries := range actions {
		for action := range entries {
			out = append(out, service+":"+action)
		}
	}
	slices.Sort(out)
	return out
}

// usable reports whether a value of a request can be the ID in a key.
func usable(id string) bool {
	return len(id) <= maxID && id != "*" && utf8.ValidString(id) && !strings.ContainsFunc(id, unicode.IsControl)
}

// indexed is the name of a parameter with each number in it written as N.
func indexed(param string) string {
	parts := strings.Split(param, ".")
	for i, p := range parts {
		if digits(p) {
			parts[i] = "N"
		}
	}
	return strings.Join(parts, ".")
}

// targets are what a request of the action writes, and whether that can be
// told in full.
func (e entry) targets(service, action string, params url.Values) (out []Target, known bool) {
	common := []string{"Action", "Version"}
	if service == "EC2" {
		common = append(common, "DryRun", "ClientToken")
	}
	has := map[string]bool{}
	names := make([]string, 0, len(params))
	for name := range params {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		values := params[name]
		// A list has a number in each name. A name that comes twice is none.
		if len(values) != 1 && name != "Action" {
			return nil, false
		}
		pattern, v := indexed(name), values[0]
		switch of, isWritten := e.writes[pattern]; {
		case isWritten:
			if v == "" || !usable(v) {
				return nil, false
			}
			has[pattern] = true
			for _, o := range of {
				target := Target{Type: o.typ, ID: v, Name: o.name, Child: o.child}
				// One ID that can be of one of several types is claimed under
				// each, and listed as unpredicted where none of them is held.
				for _, other := range of {
					if pattern == "SecurityGroupRuleId.N" && other.typ != o.typ {
						target.Parts = append(target.Parts, Target{Type: other.typ, ID: v})
					}
				}
				out = append(out, target)
				// A policy that is changed is claimed by its name as well, as
				// a plan claims it: the ARN ends with it.
				if o.typ == "aws_iam_policy" && pattern == "PolicyArn" && !o.child {
					name := v[strings.LastIndex(v, "/")+1:]
					if name == "" || name == v {
						return nil, false
					}
					out = append(out, Target{Type: o.typ, ID: name, Name: true})
				}
			}
		case e.tags && pattern == "ResourceId.N":
			typ := ""
			for prefix, t := range resourceIDs {
				if strings.HasPrefix(v, prefix) {
					typ = t
				}
			}
			if typ == "" || !usable(v) {
				return nil, false
			}
			out = append(out, Target{Type: typ, ID: v})
		case !slices.Contains(e.other, pattern) && !slices.Contains(common, pattern):
			return nil, false
		}
	}
	for pattern := range e.writes {
		if !has[pattern] && !slices.Contains(e.optional, pattern) {
			return nil, false
		}
	}
	more, ok := together(action, params)
	if !ok {
		return nil, false
	}
	out = append(out, more...)
	if service == "EC2" && slices.ContainsFunc(out, func(t Target) bool { return !wellFormed(t) }) {
		return nil, false
	}
	// Nothing to claim is said by an entry on purpose, and by nothing else.
	return out, e.nothing || len(out) > 0
}

// together are what two parameters name as one, which two calls on the same
// pair write alike although each only adds to its parents.
func together(action string, params url.Values) (out []Target, known bool) {
	usableAll := true
	pair := func(typ string, attributes []string, parts []Target, from ...string) {
		t := Target{Type: typ, Attributes: attributes, Parts: parts}
		for _, param := range from {
			v := params.Get(param)
			usableAll = usableAll && v != "" && usable(v)
			t.Values = append(t.Values, v)
		}
		out = append(out, t)
	}
	part := func(typ, param string) Target { return Target{Type: typ, ID: params.Get(param)} }
	for _, holder := range []string{"Role", "User", "Group"} {
		kind, name := strings.ToLower(holder), holder+"Name"
		of := part("aws_iam_"+kind, name)
		of.Name = true
		switch action {
		case "Attach" + holder + "Policy", "Detach" + holder + "Policy":
			pair("aws_iam_"+kind+"_policy_attachment", []string{kind, "policy_arn"},
				[]Target{of, part("aws_iam_policy", "PolicyArn")}, name, "PolicyArn")
		case "Put" + holder + "Policy", "Delete" + holder + "Policy":
			pair("aws_iam_"+kind+"_policy", []string{kind, "name"}, []Target{of}, name, "PolicyName")
			out[len(out)-1].ID = params.Get(name) + ":" + params.Get("PolicyName")
		}
	}
	table := part("aws_route_table", "RouteTableId")
	switch action {
	case "AttachInternetGateway", "DetachInternetGateway":
		id := params.Get("InternetGatewayId") + ":" + params.Get("VpcId")
		out = append(out, Target{Type: "aws_internet_gateway_attachment", ID: id,
			Parts: []Target{part("aws_internet_gateway", "InternetGatewayId")}})
	case "CreateRoute", "ReplaceRoute", "DeleteRoute":
		for _, p := range [][2]string{
			{"DestinationCidrBlock", "destination_cidr_block"}, {"DestinationIpv6CidrBlock", "destination_ipv6_cidr_block"},
			{"DestinationPrefixListId", "destination_prefix_list_id"},
		} {
			if params.Has(p[0]) {
				pair("aws_route", []string{"route_table_id", p[1]}, []Target{table}, "RouteTableId", p[0])
			}
		}
		// A route has one destination.
		if len(out) != 1 {
			return nil, false
		}
	case "AssociateRouteTable":
		// The policy keys the association by the subnet, or by the gateway,
		// alone: it has one route table.
		subnet, gateway := params.Get("SubnetId"), params.Get("GatewayId")
		switch {
		case subnet != "" && gateway == "":
			out = append(out, Target{Type: "aws_route_table_association", ID: subnet,
				Parts: []Target{part("aws_subnet", "SubnetId"), table}})
		case subnet == "" && usable(gateway) && (strings.HasPrefix(gateway, "igw-") || strings.HasPrefix(gateway, "vgw-")):
			// The rule claims the gateway under both types that it can be of.
			out = append(out, Target{Type: "aws_route_table_association", ID: gateway, Parts: []Target{table}},
				Target{Type: "aws_internet_gateway", ID: gateway, Child: true},
				Target{Type: "aws_vpn_gateway", ID: gateway, Child: true})
		default:
			return nil, false
		}
	}
	return out, usableAll
}
