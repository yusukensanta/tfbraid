package main

import (
	"bytes"
	"encoding/xml"
	"io"
	"strings"
)

// associations is what the answers of EC2 said about the associations of
// route tables and network ACLs: for the ID of an association, the subnet,
// the gateway, or the VPC that it belongs to. ReplaceRouteTableAssociation and
// ReplaceNetworkAclAssociation name only the ID of the association, and what
// they change is the subnet or the VPC behind it.
type associations map[string]params

// element is an XML element as it comes.
type element struct {
	Name     string
	Text     string
	Children []element
}

func (e element) child(name string) string {
	for _, c := range e.Children {
		if c.Name == name {
			return strings.TrimSpace(c.Text)
		}
	}
	return ""
}

// learn reads one answer. What is no XML has no association for us.
func (a associations) learn(body []byte) {
	if !bytes.Contains(body, []byte("ssociationId>")) {
		return
	}
	root, err := parseXML(body)
	if err != nil {
		return
	}
	a.walk(root, "")
}

func (a associations) walk(e element, vpc string) {
	if v := e.child("vpcId"); v != "" {
		vpc = v
	}
	for _, name := range []string{"routeTableAssociationId", "networkAclAssociationId"} {
		id := e.child(name)
		if id == "" {
			continue
		}
		p := params{}
		for param, child := range map[string]string{"Association.SubnetId": "subnetId", "Association.GatewayId": "gatewayId"} {
			if v := e.child(child); v != "" {
				p.add(param, v)
			}
		}
		if e.child("main") == "true" && vpc != "" {
			p.add("Association.MainVpcId", vpc)
		}
		a[id] = p
	}
	for _, c := range e.Children {
		a.walk(c, vpc)
	}
}

// parseXML reads a document into elements.
func parseXML(body []byte) (element, error) {
	d := xml.NewDecoder(bytes.NewReader(body))
	stack := []*element{{}}
	for {
		token, err := d.Token()
		if err == io.EOF {
			return *stack[0], nil
		}
		if err != nil {
			return element{}, err
		}
		switch t := token.(type) {
		case xml.StartElement:
			stack = append(stack, &element{Name: t.Name.Local})
		case xml.CharData:
			stack[len(stack)-1].Text += string(t)
		case xml.EndElement:
			last := len(stack) - 1
			stack[last-1].Children = append(stack[last-1].Children, *stack[last])
			stack = stack[:last]
		}
	}
}
