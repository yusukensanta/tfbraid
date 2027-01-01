package proxy

import (
	"bytes"
	"compress/gzip"
	"encoding/xml"
	"io"
	"net/http"
	"strings"
)

// This file is layer 3 of DESIGN.md 13.5: what a write call of an apply writes,
// what a Guard says about it, the answer to a call that it refuses, and the IDs
// of the objects that a call created.

// Target is one object that a write call writes.
type Target struct {
	Type, ID string
	// Name says that ID is the name of the object (Read.Name).
	Name bool
	// Attributes and Values name the object together, such as the bucket and
	// key of an object, in place of ID.
	Attributes, Values []string
	// Child says that the call only adds to the object, or takes from it, what
	// others can add beside, as a rule of a group: mode c, and w otherwise.
	Child bool
}

// Call is a write call before it is sent on.
type Call struct {
	Service string
	Targets []Target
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

// child is what a call only adds to: the parameters that name a parent.
type child struct {
	parents []string
}

// childActions are the actions that leave alone what others add to the object
// that the parameter names. Every other parameter of an action, and every
// action that is not here, writes its object alone (mode w): what is not known
// to commute does not.
var childActions = map[string]child{
	"AttachRolePolicy": {[]string{"RoleName", "PolicyArn"}}, "DetachRolePolicy": {[]string{"RoleName", "PolicyArn"}},
	"AttachUserPolicy": {[]string{"UserName", "PolicyArn"}}, "DetachUserPolicy": {[]string{"UserName", "PolicyArn"}},
	"AttachGroupPolicy": {[]string{"GroupName", "PolicyArn"}}, "DetachGroupPolicy": {[]string{"GroupName", "PolicyArn"}},
	"PutRolePolicy": {[]string{"RoleName"}}, "DeleteRolePolicy": {[]string{"RoleName"}},
	"PutUserPolicy": {[]string{"UserName"}}, "DeleteUserPolicy": {[]string{"UserName"}},
	"PutGroupPolicy": {[]string{"GroupName"}}, "DeleteGroupPolicy": {[]string{"GroupName"}},
	"AddRoleToInstanceProfile": {[]string{"RoleName"}}, "RemoveRoleFromInstanceProfile": {[]string{"RoleName"}},
	"AddUserToGroup": {[]string{"UserName", "GroupName"}}, "RemoveUserFromGroup": {[]string{"UserName", "GroupName"}},
	"CreateAccessKey": {[]string{"UserName"}},

	"AuthorizeSecurityGroupIngress": {[]string{"GroupId"}}, "AuthorizeSecurityGroupEgress": {[]string{"GroupId"}},
	"RevokeSecurityGroupIngress": {[]string{"GroupId"}}, "RevokeSecurityGroupEgress": {[]string{"GroupId"}},
	"CreateSubnet": {[]string{"VpcId"}}, "CreateRouteTable": {[]string{"VpcId"}},
	"CreateSecurityGroup": {[]string{"VpcId"}}, "CreateNetworkAcl": {[]string{"VpcId"}},
	"AttachInternetGateway": {[]string{"VpcId"}},
	"CreateRoute":           {[]string{"RouteTableId"}}, "ReplaceRoute": {[]string{"RouteTableId"}}, "DeleteRoute": {[]string{"RouteTableId"}},
	"AssociateRouteTable":    {[]string{"RouteTableId", "SubnetId"}},
	"RunInstances":           {[]string{"SubnetId", "SecurityGroupId"}},
	"CreateNatGateway":       {[]string{"SubnetId"}},
	"CreateNetworkInterface": {[]string{"SubnetId", "SecurityGroupId"}},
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
// call; a write call without targets is one of which nobody can tell what it
// writes. The body of the request is left as it was.
func decodeWrite(host string, r *http.Request) (call Call, action string, write bool) {
	s := serviceOf(host)
	call.Service = s.name
	switch s.name {
	case "":
		return call, "", false
	case "S3":
		if !isWrite(s, r, "") {
			return call, "", false
		}
		call.Targets = s3Targets(s.bucket, r)
		return call, "", true
	}
	params, ok := parameters(r)
	if !ok {
		return call, "", r.Method != http.MethodGet && s.name != "STS"
	}
	action = params.Get("Action")
	if !isWrite(s, r, action) {
		return call, action, false
	}
	parents := childActions[action].parents
	add := func(t Target) {
		if len(t.ID) <= maxID && (t.ID != "" || len(t.Values) > 0) {
			call.Targets = append(call.Targets, t)
		}
	}
	isParent := func(param string) bool {
		for _, p := range parents {
			if p == param {
				return true
			}
		}
		return false
	}
	for key, values := range params {
		base, number, numbered := strings.Cut(key, ".")
		if numbered && !digits(number) {
			continue
		}
		for _, v := range values {
			switch {
			case s.name == "IAM":
				if p, ok := s.params[base]; ok {
					add(Target{Type: p.typ, ID: v, Name: p.name, Child: isParent(base)})
				}
				if base == "PolicyName" && action == "CreatePolicy" {
					add(Target{Type: "aws_iam_policy", ID: v, Name: true})
				}
			case base == "ResourceId":
				for prefix, typ := range resourceIDs {
					if strings.HasPrefix(v, prefix) {
						add(Target{Type: typ, ID: v})
					}
				}
			default:
				name := base
				if name == "SecurityGroupId" {
					name = "GroupId"
				}
				for suffix := ""; ; suffix += "#" {
					p, ok := s.params[name+suffix]
					if !ok {
						break
					}
					add(Target{Type: p.typ, ID: v, Child: isParent(base)})
				}
			}
		}
	}
	// What two of them name together, which two calls on the same pair write
	// alike although each adds to its parents only.
	together := func(typ string, attributes []string, from ...string) {
		t := Target{Type: typ, Attributes: attributes}
		for _, param := range from {
			v := params.Get(param)
			if v == "" {
				return
			}
			t.Values = append(t.Values, v)
		}
		add(t)
	}
	for _, holder := range []string{"Role", "User", "Group"} {
		kind, name := strings.ToLower(holder), holder+"Name"
		switch action {
		case "Attach" + holder + "Policy", "Detach" + holder + "Policy":
			together("aws_iam_"+kind+"_policy_attachment", []string{kind, "policy_arn"}, name, "PolicyArn")
		case "Put" + holder + "Policy", "Delete" + holder + "Policy":
			together("aws_iam_"+kind+"_policy", []string{kind, "name"}, name, "PolicyName")
			if params.Get(name) != "" && params.Get("PolicyName") != "" {
				add(Target{Type: "aws_iam_" + kind + "_policy", ID: params.Get(name) + ":" + params.Get("PolicyName")})
			}
		}
	}
	switch action {
	case "CreateRoute", "ReplaceRoute", "DeleteRoute":
		for param, attribute := range map[string]string{
			"DestinationCidrBlock": "destination_cidr_block", "DestinationIpv6CidrBlock": "destination_ipv6_cidr_block",
			"DestinationPrefixListId": "destination_prefix_list_id",
		} {
			together("aws_route", []string{"route_table_id", attribute}, "RouteTableId", param)
		}
	case "AssociateRouteTable":
		if v := params.Get("SubnetId"); v != "" {
			add(Target{Type: "aws_route_table_association", ID: v})
		}
	}
	return call, action, true
}

// s3Targets are the objects that a PUT, POST, or DELETE of S3 writes.
func s3Targets(bucket string, r *http.Request) []Target {
	key := strings.TrimPrefix(r.URL.Path, "/")
	if bucket == "" {
		bucket, key, _ = strings.Cut(key, "/")
	}
	if bucket == "" || strings.Contains(bucket, ":") || len(bucket) > maxID || len(key) > maxID {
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
	return []Target{
		{Type: "aws_s3_bucket", ID: bucket, Name: true, Child: true},
		{Type: "aws_s3_object", Attributes: []string{"bucket", "key"}, Values: []string{bucket, key}},
	}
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
