package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// A request on a guarded host is no write only where it is positively a read.
// Everything else is a write, decoded or unknown.
func TestOnlyAReadIsNoWrite(t *testing.T) {
	const ec2, iam, s3 = "ec2.us-east-1.amazonaws.com", "iam.amazonaws.com", "logs.s3.amazonaws.com"
	const read, unknown, write = "read", "unknown", "write"
	for _, c := range []struct {
		method, host, target, kind, body, want string
	}{
		{"GET", ec2, "/?Action=DescribeVpcs", "", "", read},
		{"POST", ec2, "/", "form", "Action=DescribeVpcs", read},
		{"POST", iam, "/", "form", "Action=ListRoles", read},
		{"GET", ec2, "/?Action=TerminateInstances&InstanceId.1=i-1&X-Amz-Credential=a;b", "", "", unknown},
		{"GET", ec2, "/?Action=DescribeVpcs&x=%zz", "", "", unknown},
		{"GET", ec2, "/?Action=DescribeVpcs", "form", "", unknown},
		{"GET", ec2, "/?Action=DescribeVpcs", "", "Action=TerminateInstances&InstanceId.1=i-1", unknown},
		{"HEAD", ec2, "/?Action=DescribeVpcs", "", "", unknown},
		{"GET", ec2, "/", "", "", unknown},
		{"GET", ec2, "/?Action=DescribeVpcs%20", "", "", unknown},
		{"GET", ec2, "/?Action=DescribeVpcs&Action=DescribeVpcs", "", "", unknown},
		{"POST", ec2, "/?Action=DescribeVpcs", "form", "Action=DescribeVpcs", unknown},
		{"PUT", ec2, "/?Action=DescribeVpcs", "", "", read},
		{"POST", iam, "/", "json", `{"Action":"DeleteRole"}`, unknown},
		{"GET", s3, "/a", "", "", read},
		{"HEAD", s3, "/a", "", "", read},
		{"OPTIONS", s3, "/a", "", "", read},
		{"PATCH", s3, "/a", "", "", unknown},
		{"PROPFIND", s3, "/a", "", "", unknown},
		{"PUT", s3, "/a+b", "", "", unknown},
		{"PUT", s3, "/a%2Bb", "", "", write},
		{"PUT", s3, "/a%20b", "", "", write},
	} {
		var body io.Reader
		if c.body != "" {
			body = strings.NewReader(c.body)
		}
		r := httptest.NewRequest(c.method, c.target, body)
		switch c.kind {
		case "form":
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		case "json":
			r.Header.Set("Content-Type", "application/x-amz-json-1.1")
		}
		call, _, isWrite := decodeWrite(c.host, r)
		got := read
		switch {
		case isWrite && call.Unknown:
			got = unknown
		case isWrite:
			got = write
		}
		// A PUT that only reads is no request of the SDK: it is not a read.
		want := c.want
		if c.method == "PUT" && c.host == ec2 {
			want = unknown
		}
		if got != want {
			t.Errorf("%s %s%s %s %q: %s, want %s", c.method, c.host, c.target, c.kind, c.body, got, want)
		}
	}
}

// An ID of another form than EC2 gives is none that a key is made of.
func TestAnIDOfAnotherForm(t *testing.T) {
	for _, body := range []string{
		"Action=DeleteVpc&VpcId=VPC-1", "Action=DeleteVpc&VpcId=vpc-1%20", "Action=DeleteVpc&VpcId=sg-1",
		"Action=DeleteVpc&VpcId=vpc-", "Action=DeleteVpc&VpcId=1", "Action=DeleteNetworkInterface&NetworkInterfaceId=eni-attach-1",
		"Action=CreateTags&ResourceId.1=eni-attach-1&Tag.1.Key=k", "Action=CreateRoute&RouteTableId=RTB-1&DestinationCidrBlock=a",
		"Action=AssociateRouteTable&RouteTableId=rtb-1&SubnetId=SUBNET-1",
		"Action=RevokeSecurityGroupIngress&GroupId=sg-1&SecurityGroupRuleId.1=sg-1",
	} {
		if call := request(t, "EC2", body); !call.Unknown || len(call.Targets) != 0 {
			t.Errorf("%s: %q", body, targets(call))
		}
	}
}

// What a creating call made is read from an answer that says so, and each ID as
// a whole.
func TestTheIDsOfAnAnswer(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		body   string
		want   []string
	}{
		"one":                   {200, "<R><vpcId>vpc-1</vpcId></R>", []string{"aws_vpc vpc-1"}},
		"in pieces":             {200, "<R><vpcId><![CDATA[vpc-]]>12</vpcId></R>", []string{"aws_vpc vpc-12"}},
		"text after the end":    {200, "<R><a><vpcId>vpc-1</vpcId>stray</a></R>", []string{"aws_vpc vpc-1"}},
		"empty, then text":      {200, "<R><a><vpcId></vpcId>stray</a></R>", nil},
		"an answer of an error": {400, "<R><vpcId>vpc-1</vpcId></R>", nil},
		"a redirect":            {301, "<R><vpcId>vpc-1</vpcId></R>", nil},
	} {
		g := &guarding{}
		answer := &http.Response{StatusCode: c.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(c.body))}
		noteCreated(g, "EC2", "CreateVpc", answer)
		if !slices.Equal(g.made, c.want) {
			t.Errorf("%s: %q", name, g.made)
		}
		if left, err := io.ReadAll(answer.Body); err != nil || string(left) != c.body {
			t.Errorf("%s: the answer was not left: %q %v", name, left, err)
		}
	}
}
