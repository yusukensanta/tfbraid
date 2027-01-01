package proxy

import (
	"bytes"
	"compress/gzip"
	"encoding/xml"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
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
	// key of an object, beside ID or in place of it.
	Attributes, Values []string
	// Parts are the objects that an object which is named together is made of
	// or lies in. They decide nothing of whether a write is sent: only what is
	// said of it, since a plan could not name a pair of which the apply made
	// one, and has claimed the whole of what it holds alone.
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

// readAction is the name of an action of IAM or EC2 that reads, as a whole.
var readAction = regexp.MustCompile(`^(Get|List|Describe)[A-Za-z]*$`)

// isRead reports whether a request of IAM or EC2 is positively one that reads:
// its parameters are all understood, they name one action, once, that reads,
// and a GET has no body beside them. Everything else is taken for a write.
func isRead(r *http.Request, params url.Values) bool {
	if r.Method == http.MethodGet && (r.ContentLength != 0 || r.Header.Get("Content-Type") != "") {
		return false
	}
	return len(params["Action"]) == 1 && readAction.MatchString(params.Get("Action"))
}

// decodeWrite returns what a request writes. write is false if it is no write
// call. The world is closed: a call is known only where the table names its
// action and every one of its parameters, and tfbraid can make the key of each
// object that it writes. Any other write call is Unknown, as a whole. The body
// of the request is left as it was.
func decodeWrite(host string, r *http.Request) (call Call, action string, write bool) {
	s := serviceOf(host)
	call.Service = s.name
	unknown := Call{Service: s.name, Unknown: true}
	switch s.name {
	case "", "STS": // STS has no write
		return call, "", false
	case "S3":
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			return call, "", false
		case http.MethodPut, http.MethodPost, http.MethodDelete:
			if call.Targets = s3Targets(s.bucket, r); call.Targets != nil {
				return call, "", true
			}
		}
		return unknown, "", true
	}
	params, ok := parameters(r)
	if !ok {
		return unknown, "", true
	}
	if isRead(r, params) {
		return call, params.Get("Action"), false
	}
	// A call that names no action, or two, is none that can be told.
	if len(params["Action"]) != 1 {
		return unknown, "", true
	}
	action = params.Get("Action")
	entry, listed := actions[s.name][action]
	if !listed {
		return unknown, action, true
	}
	targets, known := entry.targets(s.name, action, params)
	if !known {
		return unknown, action, true
	}
	call.Targets = targets
	return call, action, true
}

// s3OfBucket are the settings of a bucket, of which it has one each, and what
// else a call on a bucket can have in its query; s3OfObject the same of an
// object.
var (
	s3OfBucket = []string{"abac", "accelerate", "acl", "analytics", "cors", "encryption", "intelligent-tiering", "inventory",
		"lifecycle", "logging", "metrics", "notification", "object-lock", "ownershipControls", "policy", "publicAccessBlock",
		"replication", "requestPayment", "tagging", "versioning", "website", "id", "x-id"}
	s3OfObject = []string{"acl", "legal-hold", "partNumber", "retention", "tagging", "uploadId", "uploads", "versionId", "x-id"}
)

// s3Targets are the objects that a PUT, POST, or DELETE of S3 writes, or nil
// where that cannot be told.
func s3Targets(bucket string, r *http.Request) []Target {
	// A "+" that is written as it is means a space to some of S3 and a plus to
	// others, so which object it names cannot be told. The SDK writes neither
	// so: a plus is "%2B", and a space "%20".
	if strings.Contains(r.URL.EscapedPath(), "+") {
		return nil
	}
	key := strings.TrimPrefix(r.URL.Path, "/")
	if bucket == "" {
		bucket, key, _ = strings.Cut(key, "/")
	}
	if bucket == "" || strings.Contains(bucket, ":") || !usable(bucket) || !usable(key) {
		return nil
	}
	known := s3OfObject
	if key == "" {
		// A POST on a bucket names what it writes in its body.
		if r.Method == http.MethodPost {
			return nil
		}
		known = s3OfBucket
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil
	}
	for name := range query {
		if !slices.Contains(known, name) {
			return nil
		}
	}
	of := Target{Type: "aws_s3_bucket", ID: bucket, Name: true}
	if key == "" {
		return []Target{of}
	}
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
	"EC2:CreateVpc": {"vpcId", "aws_vpc"}, "EC2:CreateSubnet": {"subnetId", "aws_subnet"},
	"EC2:CreateSecurityGroup": {"groupId", "aws_security_group"}, "EC2:CreateRouteTable": {"routeTableId", "aws_route_table"},
	"EC2:CreateInternetGateway": {"internetGatewayId", "aws_internet_gateway"}, "EC2:CreateNatGateway": {"natGatewayId", "aws_nat_gateway"},
	"EC2:CreateNetworkInterface": {"networkInterfaceId", "aws_network_interface"}, "EC2:CreateNetworkAcl": {"networkAclId", "aws_network_acl"},
	"EC2:CreateVolume": {"volumeId", "aws_ebs_volume"}, "EC2:AllocateAddress": {"allocationId", "aws_eip"},
	"EC2:CreateVpcEndpoint":             {"vpcEndpointId", "aws_vpc_endpoint"},
	"EC2:RunInstances":                  {"instanceId", "aws_instance"},
	"EC2:AuthorizeSecurityGroupIngress": {"securityGroupRuleId", "aws_vpc_security_group_ingress_rule"},
	"EC2:AuthorizeSecurityGroupEgress":  {"securityGroupRuleId", "aws_vpc_security_group_egress_rule"},
	"IAM:CreatePolicy":                  {"Arn", "aws_iam_policy"},
}

// maxAnswerRead is how much of the answer to a creating call is looked at.
const maxAnswerRead = 1 << 20

// noteCreated reads the IDs of what a call created out of its answer, and
// leaves the answer as it was. Nothing else of it is kept.
func noteCreated(guard Guard, service, action string, answer *http.Response) {
	what, ok := created[service+":"+action]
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
	// The text of the element can come in pieces, as around a CDATA section, and
	// is the ID only as a whole, where the element ends.
	inside := false
	var id strings.Builder
	for {
		token, err := d.Token()
		if err != nil {
			return
		}
		switch t := token.(type) {
		case xml.StartElement:
			inside = t.Name.Local == what.element
			id.Reset()
		case xml.CharData:
			if inside && id.Len() <= maxID {
				id.Write(t)
			}
		case xml.EndElement:
			if value := strings.TrimSpace(id.String()); inside && value != "" && len(value) <= maxID {
				guard.Created(what.typ, value)
			}
			inside = false
		}
	}
}
