package proxy

import (
	"bytes"
	"compress/gzip"
	"encoding/xml"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// This file is layer 3 of DESIGN.md 13.5: what a write call of an apply writes,
// what a Guard says about it, the answer to a call that it refuses, and the IDs
// of the objects that a call created.

// Target is one object that a write call writes.
type Target struct {
	Type, ID string
	// Also are further types under which one ID may be known, such as a rule
	// of a security group, which is of one of two types.
	Also []string
	// Name says that ID is the name of the object (Read.Name).
	Name bool
	// Attributes and Values name the object together, such as the bucket and
	// key of an object, beside ID or in place of it.
	Attributes, Values []string
	// Parts are the objects that an object which is named together is made of
	// or lies in. Whoever holds one of them alone holds it too, and one that
	// the apply made makes it the apply's own.
	Parts []Target
	// Child says that the call only adds to the object, or takes from it, what
	// others can add beside, as a rule of a group: mode c, and w otherwise.
	Child bool
}

// Call is a write call before it is sent on.
type Call struct {
	Service string
	Targets []Target
	// Unknown says that what the call writes cannot be told. A call that is
	// known can have no target: it makes a new object and writes no other.
	Unknown bool
}

// Guard is asked about every write call that can be decoded, before it is sent
// on. With one, the proxy is that of an apply: it cuts no call that was sent.
type Guard interface {
	// Write says whether the call is refused. It is not sent on then.
	Write(r *http.Request, call Call) (refuse bool)
	// Created is told of an object that a call created, by the ID that the
	// answer has.
	Created(typ, id string)
}

// written is one object that an action writes: the parameter that names it,
// and the type.
type written struct {
	param, typ string
	name       bool     // Target.Name
	child      bool     // Target.Child
	also       []string // Target.Also
}

// w is an object that an action writes alone, and c one that it only adds to.
func w(param, typ string) written { return written{param: param, typ: typ} }
func c(param, typ string) written { return written{param: param, typ: typ, child: true} }

// named says that the parameter holds the name of the object.
func named(of written) written {
	of.name = true
	return of
}

// actions say what each action of IAM and EC2 writes. It is what the built-in
// policy claims for the resource that makes the call: the object that is acted
// on, and what contains it where the rule of its type says so. Every other
// parameter that holds an ID only refers to an object, as the subnet of an
// instance, and is not written. An action that is not here is unknown.
var actions = map[string]map[string][]written{"IAM": iamActions(), "EC2": ec2Actions}

func iamActions() map[string][]written {
	role, user, group := named(w("RoleName", "aws_iam_role")), named(w("UserName", "aws_iam_user")), named(w("GroupName", "aws_iam_group"))
	child := func(of written) written {
		of.child = true
		return of
	}
	profile := named(w("InstanceProfileName", "aws_iam_instance_profile"))
	policy, attached := w("PolicyArn", "aws_iam_policy"), c("PolicyArn", "aws_iam_policy")
	out := map[string][]written{
		"CreatePolicy":             {named(w("PolicyName", "aws_iam_policy"))},
		"AddRoleToInstanceProfile": {profile, child(role)}, "RemoveRoleFromInstanceProfile": {profile, child(role)},
		"AddUserToGroup": {child(user), child(group)}, "RemoveUserFromGroup": {child(user), child(group)},
	}
	each := func(of written, actions ...string) {
		for _, a := range actions {
			out[a] = []written{of}
		}
	}
	each(role, "CreateRole", "UpdateRole", "UpdateRoleDescription", "DeleteRole", "UpdateAssumeRolePolicy", "TagRole", "UntagRole",
		"PutRolePermissionsBoundary", "DeleteRolePermissionsBoundary")
	each(user, "CreateUser", "UpdateUser", "DeleteUser", "TagUser", "UntagUser", "PutUserPermissionsBoundary", "DeleteUserPermissionsBoundary")
	each(group, "CreateGroup", "UpdateGroup", "DeleteGroup")
	each(profile, "CreateInstanceProfile", "DeleteInstanceProfile", "TagInstanceProfile", "UntagInstanceProfile")
	each(policy, "CreatePolicyVersion", "DeletePolicy", "DeletePolicyVersion", "SetDefaultPolicyVersion", "TagPolicy", "UntagPolicy")
	each(child(user), "CreateAccessKey", "UpdateAccessKey", "DeleteAccessKey", "CreateLoginProfile", "UpdateLoginProfile", "DeleteLoginProfile")
	for holder, of := range map[string]written{"Role": role, "User": user, "Group": group} {
		out["Attach"+holder+"Policy"] = []written{child(of), attached}
		out["Detach"+holder+"Policy"] = []written{child(of), attached}
		out["Put"+holder+"Policy"] = []written{child(of)}
		out["Delete"+holder+"Policy"] = []written{child(of)}
	}
	return out
}

var ec2Actions = func() map[string][]written {
	vpc, vpcChild := w("VpcId", "aws_vpc"), c("VpcId", "aws_vpc")
	group, table := c("GroupId", "aws_security_group"), c("RouteTableId", "aws_route_table")
	acl := c("NetworkAclId", "aws_network_acl")
	ruleID := written{param: "SecurityGroupRuleId", typ: "aws_vpc_security_group_ingress_rule",
		also: []string{"aws_vpc_security_group_egress_rule", "aws_security_group_rule"}}
	gateway := w("InternetGatewayId", "aws_internet_gateway")
	out := map[string][]written{
		// These make a new object, and write none that is there.
		"CreateVpc": nil, "CreateSecurityGroup": nil, "CreateInternetGateway": nil, "CreateNatGateway": nil,
		"AllocateAddress": nil, "RunInstances": nil, "CreateNetworkInterface": nil, "CreateVolume": nil, "CreateFlowLogs": nil,

		"ModifyVpcAttribute": {vpc}, "DeleteVpc": {vpc},
		"CreateSubnet": {vpcChild}, "ModifySubnetAttribute": {w("SubnetId", "aws_subnet")}, "DeleteSubnet": {w("SubnetId", "aws_subnet")},
		"DeleteSecurityGroup":           {w("GroupId", "aws_security_group")},
		"AuthorizeSecurityGroupIngress": {group}, "AuthorizeSecurityGroupEgress": {group},
		"RevokeSecurityGroupIngress": {group, ruleID}, "RevokeSecurityGroupEgress": {group, ruleID},
		"ModifySecurityGroupRules":                   {group},
		"UpdateSecurityGroupRuleDescriptionsIngress": {group},
		"UpdateSecurityGroupRuleDescriptionsEgress":  {group},
		"CreateRouteTable":                           {vpcChild}, "DeleteRouteTable": {w("RouteTableId", "aws_route_table")},
		"CreateRoute": {table}, "ReplaceRoute": {table}, "DeleteRoute": {table},
		"AssociateRouteTable": {table, c("SubnetId", "aws_subnet")}, "ReplaceRouteTableAssociation": {table},
		"DeleteInternetGateway": {gateway}, "AttachInternetGateway": {gateway, vpcChild}, "DetachInternetGateway": {gateway, vpcChild},
		"DeleteNatGateway":                {w("NatGatewayId", "aws_nat_gateway")},
		"ReleaseAddress":                  {w("AllocationId", "aws_eip")},
		"ModifyNetworkInterfaceAttribute": {w("NetworkInterfaceId", "aws_network_interface")},
		"DeleteNetworkInterface":          {w("NetworkInterfaceId", "aws_network_interface")},
		"ModifyVolume":                    {w("VolumeId", "aws_ebs_volume")}, "DeleteVolume": {w("VolumeId", "aws_ebs_volume")},
		"CreateNetworkAcl": {vpcChild}, "DeleteNetworkAcl": {w("NetworkAclId", "aws_network_acl")},
		"CreateNetworkAclEntry": {acl}, "ReplaceNetworkAclEntry": {acl}, "DeleteNetworkAclEntry": {acl},
		"CreateVpcEndpoint":  {vpcChild, table},
		"ModifyVpcEndpoint":  {c("VpcEndpointId", "aws_vpc_endpoint"), c("AddRouteTableId", "aws_route_table"), c("RemoveRouteTableId", "aws_route_table")},
		"DeleteVpcEndpoints": {w("VpcEndpointId", "aws_vpc_endpoint")},
		// The objects of these are of any type: see resourceIDs.
		"CreateTags": nil, "DeleteTags": nil,
	}
	for _, a := range []string{"ModifyInstanceAttribute", "ModifyInstanceMetadataOptions", "TerminateInstances", "StopInstances",
		"StartInstances", "RebootInstances", "MonitorInstances", "UnmonitorInstances"} {
		out[a] = []written{w("InstanceId", "aws_instance")}
	}
	return out
}()

// usable reports whether a value of a request can be the ID in a key.
func usable(id string) bool {
	return len(id) <= maxID && id != "*" && utf8.ValidString(id) && !strings.ContainsFunc(id, unicode.IsControl)
}

// resourceIDs are the types by how an ID of EC2 begins, for the calls that name
// objects of any type, such as CreateTags.
var resourceIDs = map[string]string{
	"vpc-": "aws_vpc", "subnet-": "aws_subnet", "sg-": "aws_security_group", "rtb-": "aws_route_table", "i-": "aws_instance",
	"igw-": "aws_internet_gateway", "nat-": "aws_nat_gateway", "acl-": "aws_network_acl", "eni-": "aws_network_interface",
	"vol-": "aws_ebs_volume", "eipalloc-": "aws_eip",
}

// isWrite reports whether a call of a service that is decoded writes. A call
// that only reads, and every call of STS, writes nothing.
func isWrite(s service, r *http.Request, action string) bool {
	switch s.name {
	case "STS":
		return false
	case "S3":
		return r.Method == http.MethodPut || r.Method == http.MethodPost || r.Method == http.MethodDelete
	}
	return !strings.HasPrefix(action, "Get") && !strings.HasPrefix(action, "List") && !strings.HasPrefix(action, "Describe")
}

// decodeWrite returns what a request writes. write is false if it is no write
// call. The body of the request is left as it was.
func decodeWrite(host string, r *http.Request) (call Call, action string, write bool) {
	s := serviceOf(host)
	call.Service = s.name
	unknown := Call{Service: s.name, Unknown: true}
	switch s.name {
	case "":
		return call, "", false
	case "S3":
		if !isWrite(s, r, "") {
			return call, "", false
		}
		if call.Targets = s3Targets(s.bucket, r); call.Targets == nil {
			return unknown, "", true
		}
		return call, "", true
	}
	params, ok := parameters(r)
	if !ok {
		return unknown, "", r.Method != http.MethodGet && s.name != "STS"
	}
	action = params.Get("Action")
	// A call that names two actions is none that can be told.
	if slices.ContainsFunc(params["Action"], func(a string) bool { return a != action }) {
		return unknown, "", s.name != "STS"
	}
	if !isWrite(s, r, action) {
		return call, action, false
	}
	of, known := actions[s.name][action]
	if !known {
		return unknown, action, true
	}
	bad := false
	add := func(t Target) {
		for _, v := range append([]string{t.ID}, t.Values...) {
			bad = bad || !usable(v)
		}
		call.Targets = append(call.Targets, t)
	}
	for _, key := range slices.Sorted(maps.Keys(params)) {
		base, number, numbered := strings.Cut(key, ".")
		if numbered && !digits(number) {
			continue
		}
		for _, v := range params[key] {
			if v == "" {
				continue
			}
			for _, o := range of {
				if o.param == base {
					add(Target{Type: o.typ, Also: o.also, ID: v, Name: o.name, Child: o.child})
				}
			}
			if base == "ResourceId" && (action == "CreateTags" || action == "DeleteTags") {
				for prefix, typ := range resourceIDs {
					if strings.HasPrefix(v, prefix) {
						add(Target{Type: typ, ID: v})
					}
				}
			}
		}
	}
	// What two of them name together, which two calls on the same pair write
	// alike although each adds to its parents only.
	together := func(t Target, from ...string) {
		for _, param := range from {
			v := params.Get(param)
			if v == "" {
				return
			}
			t.Values = append(t.Values, v)
		}
		add(t)
	}
	part := func(typ, param string) Target { return Target{Type: typ, ID: params.Get(param)} }
	for _, holder := range []string{"Role", "User", "Group"} {
		kind, name := strings.ToLower(holder), holder+"Name"
		of := part("aws_iam_"+kind, name)
		of.Name = true
		switch action {
		case "Attach" + holder + "Policy", "Detach" + holder + "Policy":
			together(Target{Type: "aws_iam_" + kind + "_policy_attachment", Attributes: []string{kind, "policy_arn"},
				Parts: []Target{of, part("aws_iam_policy", "PolicyArn")}}, name, "PolicyArn")
		case "Put" + holder + "Policy", "Delete" + holder + "Policy":
			if params.Get(name) != "" && params.Get("PolicyName") != "" {
				together(Target{Type: "aws_iam_" + kind + "_policy", Attributes: []string{kind, "name"},
					ID: params.Get(name) + ":" + params.Get("PolicyName"), Parts: []Target{of}}, name, "PolicyName")
			}
		}
	}
	table := []Target{part("aws_route_table", "RouteTableId")}
	switch action {
	case "CreateRoute", "ReplaceRoute", "DeleteRoute":
		for _, p := range [][2]string{
			{"DestinationCidrBlock", "destination_cidr_block"}, {"DestinationIpv6CidrBlock", "destination_ipv6_cidr_block"},
			{"DestinationPrefixListId", "destination_prefix_list_id"},
		} {
			together(Target{Type: "aws_route", Attributes: []string{"route_table_id", p[1]}, Parts: table}, "RouteTableId", p[0])
		}
	case "AssociateRouteTable":
		// The policy keys the association by the subnet, or by the gateway,
		// alone: it has one route table.
		if v := params.Get("SubnetId"); v != "" {
			add(Target{Type: "aws_route_table_association", ID: v, Parts: append([]Target{part("aws_subnet", "SubnetId")}, table...)})
		}
		if v := params.Get("GatewayId"); v != "" {
			typ := "aws_internet_gateway"
			if strings.HasPrefix(v, "vgw-") {
				typ = "aws_vpn_gateway"
			}
			add(Target{Type: "aws_route_table_association", ID: v, Parts: table})
			add(Target{Type: typ, ID: v, Child: true})
		}
	}
	// An action that writes something, and no parameter of the table names it,
	// as a delete by name where the table has the ID.
	if bad || len(of) > 0 && len(call.Targets) == 0 {
		return unknown, action, true
	}
	return call, action, true
}

// s3Targets are the objects that a PUT, POST, or DELETE of S3 writes, or nil
// where that cannot be told.
func s3Targets(bucket string, r *http.Request) []Target {
	key := strings.TrimPrefix(r.URL.Path, "/")
	if bucket == "" {
		bucket, key, _ = strings.Cut(key, "/")
	}
	if bucket == "" || strings.Contains(bucket, ":") || !usable(bucket) || !usable(key) {
		return nil
	}
	if key == "" {
		// Many objects in one call are named in its body, which is not read.
		if r.URL.Query().Has("delete") {
			return nil
		}
		// The bucket itself, or one of its settings, which a bucket has once.
		return []Target{{Type: "aws_s3_bucket", ID: bucket, Name: true}}
	}
	of := Target{Type: "aws_s3_bucket", ID: bucket, Name: true}
	in := of
	in.Child = true
	return []Target{in, {Type: "aws_s3_object", Attributes: []string{"bucket", "key"}, Values: []string{bucket, key}, Parts: []Target{of}}}
}

// refusedCode is the code of the answer to a call that is refused. It is one
// that no SDK and no provider knows, so that neither sends the call again.
const refusedCode = "TfbraidRefused"

// refusedText is all that the answer says: nothing of the call is in it.
const refusedText = "tfbraid refused this call: another transaction holds what it writes, or that could not be checked. The report of the apply says more."

// refuse answers a call in the form of errors of its service.
func refuse(w http.ResponseWriter, service string) {
	var body string
	switch service {
	case "EC2":
		body = "<Response><Errors><Error><Code>" + refusedCode + "</Code><Message>" + refusedText + "</Message></Error></Errors><RequestID>tfbraid</RequestID></Response>"
	case "S3":
		body = "<Error><Code>" + refusedCode + "</Code><Message>" + refusedText + "</Message><RequestId>tfbraid</RequestId></Error>"
	default:
		body = "<ErrorResponse><Error><Type>Sender</Type><Code>" + refusedCode + "</Code><Message>" + refusedText + "</Message></Error><RequestId>tfbraid</RequestId></ErrorResponse>"
	}
	w.Header().Set("Content-Type", "text/xml")
	w.WriteHeader(http.StatusForbidden)
	io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>`+body)
}

// created says which element of the answer to an action has the ID of what it
// created. An object that has this ID is the apply's own: nobody else can have
// known it.
var created = map[string]struct{ element, typ string }{
	"CreateVpc": {"vpcId", "aws_vpc"}, "CreateSubnet": {"subnetId", "aws_subnet"},
	"CreateSecurityGroup": {"groupId", "aws_security_group"}, "CreateRouteTable": {"routeTableId", "aws_route_table"},
	"CreateInternetGateway": {"internetGatewayId", "aws_internet_gateway"}, "CreateNatGateway": {"natGatewayId", "aws_nat_gateway"},
	"CreateNetworkInterface": {"networkInterfaceId", "aws_network_interface"}, "CreateNetworkAcl": {"networkAclId", "aws_network_acl"},
	"CreateVolume": {"volumeId", "aws_ebs_volume"}, "AllocateAddress": {"allocationId", "aws_eip"},
	"CreateVpcEndpoint":             {"vpcEndpointId", "aws_vpc_endpoint"},
	"RunInstances":                  {"instanceId", "aws_instance"},
	"AuthorizeSecurityGroupIngress": {"securityGroupRuleId", "aws_vpc_security_group_ingress_rule"},
	"AuthorizeSecurityGroupEgress":  {"securityGroupRuleId", "aws_vpc_security_group_egress_rule"},
	"CreatePolicy":                  {"Arn", "aws_iam_policy"},
}

// maxAnswerRead is how much of the answer to a creating call is looked at.
const maxAnswerRead = 1 << 20

// noteCreated reads the IDs of what a call created out of its answer, and
// leaves the answer as it was. Nothing else of it is kept.
func noteCreated(guard Guard, action string, answer *http.Response) {
	what, ok := created[action]
	if !ok || answer.StatusCode/100 != 2 {
		return
	}
	body, err := io.ReadAll(io.LimitReader(answer.Body, maxAnswerRead))
	rest := io.Reader(answer.Body)
	if err != nil {
		rest = &failed{err}
	}
	answer.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(body), rest), answer.Body}
	text := io.Reader(bytes.NewReader(body))
	switch answer.Header.Get("Content-Encoding") {
	case "":
	case "gzip":
		z, err := gzip.NewReader(text)
		if err != nil {
			return
		}
		text = io.LimitReader(z, maxAnswerRead)
	default:
		return
	}
	d := xml.NewDecoder(text)
	inside := false
	for {
		token, err := d.Token()
		if err != nil {
			return
		}
		switch t := token.(type) {
		case xml.StartElement:
			inside = t.Name.Local == what.element
		case xml.CharData:
			if id := strings.TrimSpace(string(t)); inside && id != "" && len(id) <= maxID {
				guard.Created(what.typ, id)
			}
		case xml.EndElement:
			inside = false
		}
	}
}
