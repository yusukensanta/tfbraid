package proxy

import (
	"bytes"
	"cmp"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// Read is one object that a call asked about.
type Read struct {
	// Service is the service of AWS, as "IAM": one of the names in this file,
	// so it can be shown.
	Service string
	// Type is the resource type of the provider that manages such an object.
	Type string
	// ID is what the call names it by. It is empty for an object in a bucket,
	// which Bucket and Key name.
	ID string
	// Name says that ID is the name of the object, which its natural key is
	// made of.
	Name        bool
	Bucket, Key string
}

func compareReads(a, b Read) int {
	return cmp.Or(cmp.Compare(a.Type, b.Type), cmp.Compare(a.ID, b.ID), cmp.Compare(a.Bucket, b.Bucket),
		cmp.Compare(a.Key, b.Key), cmp.Compare(a.Service, b.Service))
}

// service is what decodes the calls to one kind of host. Another service is
// another entry of serviceOf.
type service struct {
	name string
	// query says that calls name their action and arguments as parameters,
	// and params which parameter names which type.
	params map[string]param
	// filters are the filters of EC2 that name objects by their ID.
	filters map[string]string
	// bucket is the bucket that the host names (S3 alone).
	bucket string
}

// param says what the value of a parameter names.
type param struct {
	typ  string
	name bool // Read.Name
}

var iamParams = map[string]param{
	"RoleName":                 {"aws_iam_role", true},
	"UserName":                 {"aws_iam_user", true},
	"GroupName":                {"aws_iam_group", true},
	"InstanceProfileName":      {"aws_iam_instance_profile", true},
	"PolicyArn":                {"aws_iam_policy", false},
	"OpenIDConnectProviderArn": {"aws_iam_openid_connect_provider", false},
}

// ec2Objects are the types by the name of the parameter, which EC2 numbers
// where there are several (VpcId.1), and by the name of the filter.
var ec2Objects = []struct {
	param, filter string
	types         []string
}{
	{"VpcId", "vpc-id", []string{"aws_vpc"}},
	{"SubnetId", "subnet-id", []string{"aws_subnet"}},
	{"GroupId", "group-id", []string{"aws_security_group"}},
	{"SecurityGroupRuleId", "security-group-rule-id", []string{"aws_vpc_security_group_ingress_rule", "aws_vpc_security_group_egress_rule"}},
	{"RouteTableId", "route-table-id", []string{"aws_route_table"}},
	{"InstanceId", "instance-id", []string{"aws_instance"}},
	{"InternetGatewayId", "internet-gateway-id", []string{"aws_internet_gateway"}},
	{"NatGatewayId", "nat-gateway-id", []string{"aws_nat_gateway"}},
	{"NetworkAclId", "network-acl-id", []string{"aws_network_acl"}},
	{"NetworkInterfaceId", "network-interface-id", []string{"aws_network_interface"}},
	{"VolumeId", "volume-id", []string{"aws_ebs_volume"}},
	{"AllocationId", "allocation-id", []string{"aws_eip"}},
}

// normalHost is a host as serviceOf compares it.
func normalHost(host string) string { return strings.ToLower(strings.TrimSuffix(host, ".")) }

// serviceOf returns the service whose calls go to a host, or the zero value
// for a host whose calls are not decoded. Only these are intercepted, so a host
// has to have one of the known forms as a whole:
//
//	[<bucket>.]s3[-fips|-accelerate][.dualstack][.<region>]
//	[<bucket>.]s3-<region>
//	iam|sts|ec2[-fips][.dualstack][.<region>]
//
// in front of the domain. S3 is looked for first: the labels in front of it are
// the name of a bucket, which can be anything.
func serviceOf(host string) service {
	rest, ok := "", false
	for _, suffix := range []string{".amazonaws.com", ".amazonaws.com.cn", ".api.aws"} {
		if rest, ok = strings.CutSuffix(host, suffix); ok {
			break
		}
	}
	if !ok {
		return service{}
	}
	labels := strings.Split(rest, ".")
	n := len(labels)
	// Where IAM and STS have no region, a word can stand in its place.
	if n > 1 && (region.MatchString(labels[n-1]) ||
		(labels[n-1] == "global" || labels[n-1] == "us-gov") && slices.Contains([]string{"iam", "iam-fips", "sts", "sts-fips"}, labels[n-2])) {
		n--
	}
	if n > 1 && labels[n-1] == "dualstack" {
		n--
	}
	switch l := labels[n-1]; {
	case l == "s3", l == "s3-fips", l == "s3-accelerate", strings.HasPrefix(l, "s3-") && region.MatchString(l[len("s3-"):]):
		return service{name: "S3", bucket: strings.Join(labels[:n-1], ".")}
	case n != 1:
		return service{}
	}
	switch strings.TrimSuffix(labels[0], "-fips") {
	case "iam":
		return service{name: "IAM", params: iamParams}
	case "sts":
		return service{name: "STS", params: map[string]param{}}
	case "ec2":
		params, filters := map[string]param{}, map[string]string{}
		for _, o := range ec2Objects {
			for i, typ := range o.types {
				// A second type of one ID has a parameter of its own name, which
				// no call can have.
				suffix := strings.Repeat("#", i)
				params[o.param+suffix] = param{typ: typ}
				filters[o.filter+suffix] = typ
			}
		}
		return service{name: "EC2", params: params, filters: filters}
	}
	return service{}
}

// region is the form of the name of a region.
var region = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-\d+$`)

// Decoded reports whether the calls to a host are intercepted and decoded.
func Decoded(host string) bool { return serviceOf(normalHost(host)).name != "" }

// maxForm is how much of a body with parameters is looked at. A longer one is
// sent on all the same, and the call is unknown.
const maxForm = 1 << 20

// decode returns what a request reads. known is false if it is a call that
// tfbraid cannot tell that of; it then adds nothing to the read set, which is
// what there is without the proxy (DESIGN.md 13.5). The body of the request
// is left as it was.
func decode(host string, r *http.Request) (reads []Read, known bool) {
	s := serviceOf(host)
	switch s.name {
	case "":
		return nil, false
	case "S3":
		return decodeS3(s.bucket, r)
	}
	params, ok := parameters(r)
	if !ok {
		return nil, false
	}
	action := params.Get("Action")
	if s.name == "STS" {
		return nil, action == "GetCallerIdentity" // it names no object
	}
	if !strings.HasPrefix(action, "Get") && !strings.HasPrefix(action, "List") && !strings.HasPrefix(action, "Describe") {
		return nil, false // no read
	}
	long := false
	add := func(typ, id string, name bool) {
		long = long || len(id) > maxID
		if id != "" && len(id) <= maxID {
			reads = append(reads, Read{Service: s.name, Type: typ, ID: id, Name: name})
		}
	}
	for key, values := range params {
		base, number, numbered := strings.Cut(key, ".")
		if numbered && !digits(number) {
			continue
		}
		for suffix := ""; ; suffix += "#" {
			p, ok := s.params[base+suffix]
			if !ok {
				break
			}
			for _, v := range values {
				add(p.typ, v, p.name)
			}
		}
	}
	// Filter.1.Name=vpc-id with Filter.1.Value.1=vpc-...
	named := map[string]string{} // the name of each filter, by its number
	for key, values := range params {
		n, ok := strings.CutPrefix(key, "Filter.")
		if n, ok = strings.CutSuffix(n, ".Name"); ok && digits(n) && len(values) > 0 {
			named[n] = values[0]
		}
	}
	for key, ids := range params {
		n, ok := strings.CutPrefix(key, "Filter.")
		if !ok {
			continue
		}
		n, number, ok := strings.Cut(n, ".Value.")
		if !ok || !digits(number) || named[n] == "" {
			continue
		}
		for suffix := ""; ; suffix += "#" {
			typ, ok := s.filters[named[n]+suffix]
			if !ok {
				break
			}
			for _, id := range ids {
				if !strings.ContainsAny(id, "*?") {
					add(typ, id, false)
				}
			}
		}
	}
	// An inline policy has an ID of its own, which a change of it claims.
	if s.name == "IAM" {
		for _, holder := range []string{"RoleName", "UserName", "GroupName"} {
			kind := strings.ToLower(strings.TrimSuffix(holder, "Name"))
			if params.Get("Action") == "Get"+strings.TrimSuffix(holder, "Name")+"Policy" && params.Get(holder) != "" && params.Get("PolicyName") != "" {
				add("aws_iam_"+kind+"_policy", params.Get(holder)+":"+params.Get("PolicyName"), false)
			}
		}
	}
	slices.SortFunc(reads, compareReads)
	reads = slices.Compact(reads)
	return reads, len(reads) > 0 && !long
}

func digits(s string) bool { return s != "" && strings.Trim(s, "0123456789") == "" }

// parameters returns the parameters of a call of the query protocol: those of
// the URL, and those of a form in the body, which is read and put back.
func parameters(r *http.Request) (url.Values, bool) {
	// A pair that cannot be parsed would be left out without a word.
	out, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, false
	}
	kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if r.Method != http.MethodPost || kind != "application/x-www-form-urlencoded" || r.Header.Get("Content-Encoding") != "" {
		return out, r.Method == http.MethodGet
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxForm+1))
	rest := io.Reader(r.Body)
	if err != nil {
		rest = &failed{err}
	}
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(body), rest), r.Body}
	if err != nil || len(body) > maxForm {
		return nil, false
	}
	form, err := url.ParseQuery(string(body))
	if err != nil {
		return nil, false
	}
	// A call that names two actions is none that can be told.
	if actions := slices.Concat(out["Action"], form["Action"]); len(out["Action"]) > 0 && len(form["Action"]) > 0 &&
		slices.ContainsFunc(actions, func(a string) bool { return a != actions[0] }) {
		return nil, false
	}
	for k, v := range form {
		out[k] = append(out[k], v...)
	}
	return out, true
}

type failed struct{ err error }

func (f *failed) Read([]byte) (int, error) { return 0, f.err }

// decodeS3 reads the bucket and the key of a GET or HEAD from the host and the
// path.
func decodeS3(bucket string, r *http.Request) ([]Read, bool) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return nil, false
	}
	key := strings.TrimPrefix(r.URL.Path, "/")
	if bucket == "" {
		bucket, key, _ = strings.Cut(key, "/")
	}
	if bucket == "" || strings.Contains(bucket, ":") || len(bucket) > maxID || len(key) > maxID {
		return nil, false // the list of buckets, or an ARN of an access point
	}
	// The bucket is read, too: an object needs it to be there.
	reads := []Read{{Service: "S3", Type: "aws_s3_bucket", ID: bucket, Name: true}}
	if key != "" {
		reads = append(reads, Read{Service: "S3", Type: "aws_s3_object", Bucket: bucket, Key: key})
	}
	return reads, true
}
