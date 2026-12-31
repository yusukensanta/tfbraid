package verify

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/footprint"
)

// These tests are about the rules in builtin.yaml for the provider
// hashicorp/azurerm. Nothing here ran against Azure. What stands in for it:
//
//   - the schema of the provider, as an engine prints it
//     (testdata/azurerm-schema.json);
//   - plans that an engine made with the released provider, of new objects
//     and of objects whose state was written by hand
//     (testdata/azurerm-plans.json). They show which values a plan knows, and
//     in which form it has the name of a parent;
//   - what the provider stores after an apply, which was read in its source
//     and is written by hand: in the `prior` of the plans of updates, and
//     here in the changes of objects that exist.
//
// testdata/azureplan/main.go says how the two files are written.

const (
	azureProvider   = "registry.terraform.io/hashicorp/azurerm"
	azureSchemaFile = "testdata/azurerm-schema.json"
	azurePlansFile  = "testdata/azurerm-plans.json"
	azureHelp       = "see internal/verify/testdata/azureplan/main.go for how to write " + azureSchemaFile + " and " + azurePlansFile + " again"
	azureDoc        = "../../docs/policy-azure.md"
	// wholeState stands for the keys of a change that takes the whole state.
	wholeState = "the whole state"
)

func azureTypes(policy *Policy) []string { return typesOf(policy, "azurerm_") }

func TestBuiltinMatchesAzureSchema(t *testing.T) {
	policy := builtinPolicy(t)
	if len(azureTypes(policy)) == 0 {
		t.Fatal("the built-in policy has no rules for hashicorp/azurerm")
	}
	matchesSchema(t, policy, loadSchema(t, azureSchemaFile, "hashicorp/azurerm"), azureTypes(policy), azureSchemaFile, azureHelp)
}

// azurePlan is one entry of azurerm-plans.json: a configuration, and what
// the engine plans for it. Before is the state of an object that exists, as
// the engine read it from the `prior` of the case.
type azurePlan struct {
	Name            string         `json:"name"`
	Type            string         `json:"type"`
	Config          map[string]any `json:"config"`
	Actions         []string       `json:"actions"`
	Before          any            `json:"before"`
	After           any            `json:"after"`
	AfterUnknown    any            `json:"after_unknown"`
	BeforeSensitive any            `json:"before_sensitive"`
	AfterSensitive  any            `json:"after_sensitive"`
}

// change is the write that the plan reports. The configuration is constants,
// so an argument is left out exactly when the case does not have it.
func (p azurePlan) change(address string) Change {
	return Change{
		Address: address, Type: p.Type, Provider: azureProvider,
		Before: p.Before, After: p.After, AfterUnknown: p.AfterUnknown,
		BeforeSensitive: p.BeforeSensitive, AfterSensitive: p.AfterSensitive,
		Generated: func(attribute string) bool {
			top, _, _ := strings.Cut(attribute, ".")
			_, set := p.Config[top]
			return !set
		},
	}
}

func loadAzurePlans(t *testing.T) (plans map[string]azurePlan, version, engine string) {
	t.Helper()
	data, err := os.ReadFile(azurePlansFile)
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Provider string      `json:"provider"`
		Version  string      `json:"version"`
		Engine   string      `json:"engine"`
		Plans    []azurePlan `json:"plans"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatalf("%s: %v", azurePlansFile, err)
	}
	if file.Provider != "hashicorp/azurerm" || file.Version == "" || file.Engine == "" || len(file.Plans) == 0 {
		t.Fatalf("%s: want the provider hashicorp/azurerm, a version, an engine, and plans; got %q, %q, %q, %d plans",
			azurePlansFile, file.Provider, file.Version, file.Engine, len(file.Plans))
	}
	plans = map[string]azurePlan{}
	for _, p := range file.Plans {
		if _, twice := plans[p.Name]; twice || p.Name == "" || p.After == nil || len(p.Actions) != 1 {
			t.Fatalf("%s: the case %q is there twice, has no name, or has no plan; %s", azurePlansFile, p.Name, azureHelp)
		}
		plans[p.Name] = p
	}
	return plans, file.Version, file.Engine
}

// azureKeys returns the claims of a write as "mode key", without the scope,
// which is real:azurerm/ for every one of them, or wholeState alone.
func azureKeys(t *testing.T, policy *Policy, c Change) []string {
	t.Helper()
	claims, why := policy.Keys(c)
	if why != "" {
		return []string{wholeState}
	}
	var out []string
	for _, claim := range claims {
		key, ok := strings.CutPrefix(string(claim.Key), "real:azurerm/")
		if !ok {
			t.Fatalf("%s: the key %s is not in the scope of the provider", c.Address, claim.Key)
		}
		out = append(out, string(claim.Mode)+" "+azureShort.Replace(key))
	}
	return out
}

// The subscription of every case, and how the keys of this file write an ID
// that begins with it: {s} as it stands, and {S} where it is a part of a key
// of several values, which has no slash.
const azureSubscription = "/subscriptions/00000000-0000-0000-0000-000000000001"

var azureShort = strings.NewReplacer(azureSubscription, "{s}", strings.ReplaceAll(azureSubscription, "/", "%2F"), "{S}")

// The keys and modes of each rule, from what the engine plans with the
// provider. Every type with a rule has a plan here, and every plan its keys:
// a new rule, or a new case, fails until somebody has read what it claims.
func TestBuiltinAzurePlans(t *testing.T) {
	policy := builtinPolicy(t)
	plans, version, _ := loadAzurePlans(t)
	if schema := loadSchema(t, azureSchemaFile, "hashicorp/azurerm"); schema.Version != version {
		t.Errorf("%s is of version %s and %s of %s; %s", azureSchemaFile, schema.Version, azurePlansFile, version, azureHelp)
	}
	want := azureWant
	planned := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(plans)) {
		p := plans[name]
		planned[p.Type] = true
		if _, listed := policy.Rule(p.Type); !listed {
			t.Errorf("%s: the case %q is of %s, which has no rule", azurePlansFile, name, p.Type)
		}
		got := azureKeys(t, policy, p.change(p.Type+".a"))
		w, ok := want[name]
		if !ok {
			t.Errorf("the case %q has no keys in this test; it claims:\n%s", name, azureLiteral(name, got))
			continue
		}
		if !slices.Equal(got, w) {
			t.Errorf("%s:\n got %q\nwant %q", name, got, w)
		}
		// No rule names what the plan of its own type cannot have.
		if unfit := policy.Unfit(p.change(p.Type + ".a")); len(unfit) > 0 {
			t.Errorf("%s: the planned object does not fit %v of the rule", name, unfit)
		}
	}
	for name := range want {
		if _, ok := plans[name]; !ok {
			t.Errorf("this test has keys for %q, and %s has no such case", name, azurePlansFile)
		}
	}
	for _, typ := range azureTypes(policy) {
		if !planned[typ] {
			t.Errorf("%s has a rule and no plan in %s; %s", typ, azurePlansFile, azureHelp)
		}
	}
}

// azureLiteral writes the keys of a case as an entry of azureWant.
func azureLiteral(name string, keys []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "\t%q: {\n", name)
	for _, key := range keys {
		fmt.Fprintf(&b, "\t\t%q,\n", key)
	}
	b.WriteString("\t},")
	return b.String()
}

var azureWant = map[string][]string{
	"a resource group": {
		"w azurerm_resource_group/name=rg",
	},
	"a resource group in upper case": {
		"w azurerm_resource_group/name=RG",
		"w azurerm_resource_group/name=rg",
	},
	"another resource group": {
		"w azurerm_resource_group/name=rg2",
	},
	"a virtual network": {
		"w azurerm_virtual_network/vnet",
		"w azurerm_virtual_network/resource_group_name=rg,name=vnet",
	},
	"a virtual network of the same name in another resource group": {
		"w azurerm_virtual_network/vnet",
		"w azurerm_virtual_network/resource_group_name=rg2,name=vnet",
	},
	"a virtual network with a subnet in it": {
		"the whole state",
	},
	"an update of a virtual network": {
		"w azurerm_virtual_network/{s}/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet",
		"w azurerm_virtual_network/{s}/resourcegroups/rg/providers/microsoft.network/virtualnetworks/vnet",
		"w azurerm_virtual_network/vnet",
		"w azurerm_subnet/{s}/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet/subnets/sn",
		"w azurerm_subnet/{s}/resourcegroups/rg/providers/microsoft.network/virtualnetworks/vnet/subnets/sn",
		"w azurerm_virtual_network/resource_group_name=rg,name=vnet",
	},
	"an update of a virtual network without subnets": {
		"w azurerm_virtual_network/{s}/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet",
		"w azurerm_virtual_network/{s}/resourcegroups/rg/providers/microsoft.network/virtualnetworks/vnet",
		"w azurerm_virtual_network/vnet",
		"w azurerm_virtual_network/resource_group_name=rg,name=vnet",
	},
	"an update of a virtual network with a subnet more in it": {
		"the whole state",
	},
	"an update of a virtual network with another range for the subnet in it": {
		"the whole state",
	},
	"a subnet": {
		"w azurerm_virtual_network/vnet",
		"w azurerm_subnet/resource_group_name=rg,virtual_network_name=vnet,name=sn",
	},
	"another subnet of the same network": {
		"w azurerm_virtual_network/vnet",
		"w azurerm_subnet/resource_group_name=rg,virtual_network_name=vnet,name=sn2",
	},
	"a subnet of another network": {
		"w azurerm_virtual_network/vnet2",
		"w azurerm_subnet/resource_group_name=rg,virtual_network_name=vnet2,name=sn",
	},
	"a subnet, its network in upper case": {
		"w azurerm_virtual_network/VNET",
		"w azurerm_virtual_network/vnet",
		"w azurerm_subnet/resource_group_name=RG,virtual_network_name=VNET,name=sn3",
		"w azurerm_subnet/resource_group_name=rg,virtual_network_name=vnet,name=sn3",
	},
	"an update of a subnet": {
		"w azurerm_subnet/{s}/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet/subnets/sn",
		"w azurerm_subnet/{s}/resourcegroups/rg/providers/microsoft.network/virtualnetworks/vnet/subnets/sn",
		"w azurerm_virtual_network/vnet",
		"w azurerm_subnet/resource_group_name=rg,virtual_network_name=vnet,name=sn",
	},
	"the DNS servers of a virtual network": {
		"w azurerm_virtual_network/{s}/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet",
		"w azurerm_virtual_network/{s}/resourcegroups/rg/providers/microsoft.network/virtualnetworks/vnet",
	},
	"a peering": {
		"w azurerm_virtual_network/vnet",
		"w azurerm_virtual_network_peering/resource_group_name=rg,virtual_network_name=vnet,name=peer",
	},
	"a network security group": {
		"w azurerm_network_security_group/nsg",
		"w azurerm_network_security_group/resource_group_name=rg,name=nsg",
	},
	"an update of a network security group": {
		"w azurerm_network_security_group/{s}/resourceGroups/rg/providers/Microsoft.Network/networkSecurityGroups/nsg",
		"w azurerm_network_security_group/{s}/resourcegroups/rg/providers/microsoft.network/networksecuritygroups/nsg",
		"w azurerm_network_security_group/nsg",
		"w azurerm_network_security_group/resource_group_name=rg,name=nsg",
	},
	"a security rule": {
		"c azurerm_network_security_group/nsg",
		"w azurerm_network_security_rule/resource_group_name=rg,network_security_group_name=nsg,name=allow-https",
	},
	"another security rule of the same group": {
		"c azurerm_network_security_group/nsg",
		"w azurerm_network_security_rule/resource_group_name=rg,network_security_group_name=nsg,name=allow-ssh",
	},
	"a security rule of another group": {
		"c azurerm_network_security_group/nsg2",
		"w azurerm_network_security_rule/resource_group_name=rg,network_security_group_name=nsg2,name=allow-https",
	},
	"a route table": {
		"w azurerm_route_table/rt",
		"w azurerm_route_table/resource_group_name=rg,name=rt",
	},
	"an update of a route table": {
		"w azurerm_route_table/{s}/resourceGroups/rg/providers/Microsoft.Network/routeTables/rt",
		"w azurerm_route_table/{s}/resourcegroups/rg/providers/microsoft.network/routetables/rt",
		"w azurerm_route_table/rt",
		"w azurerm_route_table/resource_group_name=rg,name=rt",
	},
	"a route": {
		"w azurerm_route_table/rt",
		"w azurerm_route/resource_group_name=rg,route_table_name=rt,name=default",
	},
	"another route of the same table": {
		"w azurerm_route_table/rt",
		"w azurerm_route/resource_group_name=rg,route_table_name=rt,name=onprem",
	},
	"a route of another table": {
		"w azurerm_route_table/rt2",
		"w azurerm_route/resource_group_name=rg,route_table_name=rt2,name=default",
	},
	"a security group for a subnet": {
		"w azurerm_subnet/{s}/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet/subnets/sn",
		"w azurerm_subnet/{s}/resourcegroups/rg/providers/microsoft.network/virtualnetworks/vnet/subnets/sn",
		"c azurerm_network_security_group/{s}/resourceGroups/rg/providers/Microsoft.Network/networkSecurityGroups/nsg",
		"c azurerm_network_security_group/{s}/resourcegroups/rg/providers/microsoft.network/networksecuritygroups/nsg",
	},
	"a security group for another subnet": {
		"w azurerm_subnet/{s}/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet/subnets/sn2",
		"w azurerm_subnet/{s}/resourcegroups/rg/providers/microsoft.network/virtualnetworks/vnet/subnets/sn2",
		"c azurerm_network_security_group/{s}/resourceGroups/rg/providers/Microsoft.Network/networkSecurityGroups/nsg",
		"c azurerm_network_security_group/{s}/resourcegroups/rg/providers/microsoft.network/networksecuritygroups/nsg",
	},
	"a route table for a subnet": {
		"w azurerm_subnet/{s}/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet/subnets/sn",
		"w azurerm_subnet/{s}/resourcegroups/rg/providers/microsoft.network/virtualnetworks/vnet/subnets/sn",
		"c azurerm_route_table/{s}/resourceGroups/rg/providers/Microsoft.Network/routeTables/rt",
		"c azurerm_route_table/{s}/resourcegroups/rg/providers/microsoft.network/routetables/rt",
	},
	"a NAT gateway for a subnet": {
		"w azurerm_subnet/{s}/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet/subnets/sn",
		"w azurerm_subnet/{s}/resourcegroups/rg/providers/microsoft.network/virtualnetworks/vnet/subnets/sn",
		"c azurerm_nat_gateway/{s}/resourceGroups/rg/providers/Microsoft.Network/natGateways/nat",
		"c azurerm_nat_gateway/{s}/resourcegroups/rg/providers/microsoft.network/natgateways/nat",
	},
	"a NAT gateway": {
		"w azurerm_nat_gateway/resource_group_name=rg,name=nat",
	},
	"an update of a NAT gateway": {
		"w azurerm_nat_gateway/{s}/resourceGroups/rg/providers/Microsoft.Network/natGateways/nat",
		"w azurerm_nat_gateway/{s}/resourcegroups/rg/providers/microsoft.network/natgateways/nat",
		"w azurerm_nat_gateway/resource_group_name=rg,name=nat",
	},
	"a public IP address": {
		"w azurerm_public_ip/resource_group_name=rg,name=pip",
	},
	"a network interface": {
		"w azurerm_network_interface/resource_group_name=rg,name=nic",
	},
	"an update of a network interface": {
		"w azurerm_network_interface/{s}/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/nic",
		"w azurerm_network_interface/{s}/resourcegroups/rg/providers/microsoft.network/networkinterfaces/nic",
		"w azurerm_network_interface/resource_group_name=rg,name=nic",
	},
	"a security group for a network interface": {
		"w azurerm_network_interface/{s}/resourceGroups/rg/providers/Microsoft.Network/networkInterfaces/nic",
		"w azurerm_network_interface/{s}/resourcegroups/rg/providers/microsoft.network/networkinterfaces/nic",
		"c azurerm_network_security_group/{s}/resourceGroups/rg/providers/Microsoft.Network/networkSecurityGroups/nsg",
		"c azurerm_network_security_group/{s}/resourcegroups/rg/providers/microsoft.network/networksecuritygroups/nsg",
	},
	"a storage account": {
		"w azurerm_storage_account/stacct",
		"w azurerm_storage_account/name=stacct",
	},
	"a storage account of the same name in another resource group": {
		"w azurerm_storage_account/stacct",
		"w azurerm_storage_account/name=stacct",
	},
	"an update of a storage account": {
		"w azurerm_storage_account/{s}/resourceGroups/rg/providers/Microsoft.Storage/storageAccounts/stacct",
		"w azurerm_storage_account/{s}/resourcegroups/rg/providers/microsoft.storage/storageaccounts/stacct",
		"w azurerm_storage_account/stacct",
		"w azurerm_storage_account/name=stacct",
	},
	"a container, its account by name": {
		"c azurerm_storage_account/stacct",
		"w azurerm_storage_container/storage_account_name=stacct,name=data",
	},
	"a container, its account by id": {
		"c azurerm_storage_account/{s}/resourceGroups/rg/providers/Microsoft.Storage/storageAccounts/stacct",
		"c azurerm_storage_account/{s}/resourcegroups/rg/providers/microsoft.storage/storageaccounts/stacct",
		"w azurerm_storage_container/storage_account_id={S}%2FresourceGroups%2Frg%2Fproviders%2FMicrosoft.Storage%2FstorageAccounts%2Fstacct,name=data",
		"w azurerm_storage_container/storage_account_id={S}%2Fresourcegroups%2Frg%2Fproviders%2Fmicrosoft.storage%2Fstorageaccounts%2Fstacct,name=data",
	},
	"another container, its account by id": {
		"c azurerm_storage_account/{s}/resourceGroups/rg/providers/Microsoft.Storage/storageAccounts/stacct",
		"c azurerm_storage_account/{s}/resourcegroups/rg/providers/microsoft.storage/storageaccounts/stacct",
		"w azurerm_storage_container/storage_account_id={S}%2FresourceGroups%2Frg%2Fproviders%2FMicrosoft.Storage%2FstorageAccounts%2Fstacct,name=logs",
		"w azurerm_storage_container/storage_account_id={S}%2Fresourcegroups%2Frg%2Fproviders%2Fmicrosoft.storage%2Fstorageaccounts%2Fstacct,name=logs",
	},
	"a container of another account": {
		"c azurerm_storage_account/other",
		"w azurerm_storage_container/storage_account_name=other,name=data",
	},
	"a role assignment": {
		"w azurerm_role_assignment/scope={S}%2FresourceGroups%2Frg,role_definition_id={S}%2Fproviders%2FMicrosoft.Authorization%2FroleDefinitions%2Facdd72a7-3385-48ef-bd42-f606fba81ae7,principal_id=00000000-0000-0000-0000-0000000000aa",
		"w azurerm_role_assignment/scope={S}%2Fresourcegroups%2Frg,role_definition_id={S}%2Fproviders%2Fmicrosoft.authorization%2Froledefinitions%2Facdd72a7-3385-48ef-bd42-f606fba81ae7,principal_id=00000000-0000-0000-0000-0000000000aa",
	},
	"a role assignment in upper case": {
		"w azurerm_role_assignment/scope={S}%2FresourceGroups%2FRG,role_definition_id={S}%2Fproviders%2FMicrosoft.Authorization%2FroleDefinitions%2FACDD72A7-3385-48EF-BD42-F606FBA81AE7,principal_id=00000000-0000-0000-0000-0000000000AA",
		"w azurerm_role_assignment/scope={S}%2Fresourcegroups%2Frg,role_definition_id={S}%2Fproviders%2Fmicrosoft.authorization%2Froledefinitions%2Facdd72a7-3385-48ef-bd42-f606fba81ae7,principal_id=00000000-0000-0000-0000-0000000000aa",
	},
	"a role assignment for another principal": {
		"w azurerm_role_assignment/scope={S}%2FresourceGroups%2Frg,role_definition_id={S}%2Fproviders%2FMicrosoft.Authorization%2FroleDefinitions%2Facdd72a7-3385-48ef-bd42-f606fba81ae7,principal_id=00000000-0000-0000-0000-0000000000bb",
		"w azurerm_role_assignment/scope={S}%2Fresourcegroups%2Frg,role_definition_id={S}%2Fproviders%2Fmicrosoft.authorization%2Froledefinitions%2Facdd72a7-3385-48ef-bd42-f606fba81ae7,principal_id=00000000-0000-0000-0000-0000000000bb",
	},
	// The role has no ID before the assignment exists.
	"a role assignment, its role by name": {},
	"a role definition": {
		"w azurerm_role_definition/name=operator",
	},
	"a key vault": {
		"w azurerm_key_vault/name=vault",
	},
	"a key vault of the same name in another resource group": {
		"w azurerm_key_vault/name=vault",
	},
	"an update of a key vault": {
		"w azurerm_key_vault/{s}/resourceGroups/rg/providers/Microsoft.KeyVault/vaults/vault",
		"w azurerm_key_vault/{s}/resourcegroups/rg/providers/microsoft.keyvault/vaults/vault",
		"w azurerm_key_vault/name=vault",
	},
	"an access policy": {
		"c azurerm_key_vault/{s}/resourceGroups/rg/providers/Microsoft.KeyVault/vaults/vault",
		"c azurerm_key_vault/{s}/resourcegroups/rg/providers/microsoft.keyvault/vaults/vault",
		"w azurerm_key_vault_access_policy/{s}/resourceGroups/rg/providers/Microsoft.KeyVault/vaults/vault",
		"w azurerm_key_vault_access_policy/{s}/resourcegroups/rg/providers/microsoft.keyvault/vaults/vault",
	},
	"an access policy for another principal": {
		"c azurerm_key_vault/{s}/resourceGroups/rg/providers/Microsoft.KeyVault/vaults/vault",
		"c azurerm_key_vault/{s}/resourcegroups/rg/providers/microsoft.keyvault/vaults/vault",
		"w azurerm_key_vault_access_policy/{s}/resourceGroups/rg/providers/Microsoft.KeyVault/vaults/vault",
		"w azurerm_key_vault_access_policy/{s}/resourcegroups/rg/providers/microsoft.keyvault/vaults/vault",
	},
	"a secret": {
		"c azurerm_key_vault/{s}/resourceGroups/rg/providers/Microsoft.KeyVault/vaults/vault",
		"c azurerm_key_vault/{s}/resourcegroups/rg/providers/microsoft.keyvault/vaults/vault",
		"w azurerm_key_vault_secret/key_vault_id={S}%2FresourceGroups%2Frg%2Fproviders%2FMicrosoft.KeyVault%2Fvaults%2Fvault,name=db-password",
		"w azurerm_key_vault_secret/key_vault_id={S}%2Fresourcegroups%2Frg%2Fproviders%2Fmicrosoft.keyvault%2Fvaults%2Fvault,name=db-password",
	},
	"a secret, its vault in upper case": {
		"c azurerm_key_vault/{s}/resourceGroups/RG/providers/Microsoft.KeyVault/vaults/VAULT",
		"c azurerm_key_vault/{s}/resourcegroups/rg/providers/microsoft.keyvault/vaults/vault",
		"w azurerm_key_vault_secret/key_vault_id={S}%2FresourceGroups%2FRG%2Fproviders%2FMicrosoft.KeyVault%2Fvaults%2FVAULT,name=db-password",
		"w azurerm_key_vault_secret/key_vault_id={S}%2Fresourcegroups%2Frg%2Fproviders%2Fmicrosoft.keyvault%2Fvaults%2Fvault,name=db-password",
	},
	"another secret": {
		"c azurerm_key_vault/{s}/resourceGroups/rg/providers/Microsoft.KeyVault/vaults/vault",
		"c azurerm_key_vault/{s}/resourcegroups/rg/providers/microsoft.keyvault/vaults/vault",
		"w azurerm_key_vault_secret/key_vault_id={S}%2FresourceGroups%2Frg%2Fproviders%2FMicrosoft.KeyVault%2Fvaults%2Fvault,name=api-token",
		"w azurerm_key_vault_secret/key_vault_id={S}%2Fresourcegroups%2Frg%2Fproviders%2Fmicrosoft.keyvault%2Fvaults%2Fvault,name=api-token",
	},
	"a key": {
		"c azurerm_key_vault/{s}/resourceGroups/rg/providers/Microsoft.KeyVault/vaults/vault",
		"c azurerm_key_vault/{s}/resourcegroups/rg/providers/microsoft.keyvault/vaults/vault",
		"w azurerm_key_vault_key/key_vault_id={S}%2FresourceGroups%2Frg%2Fproviders%2FMicrosoft.KeyVault%2Fvaults%2Fvault,name=signing",
		"w azurerm_key_vault_key/key_vault_id={S}%2Fresourcegroups%2Frg%2Fproviders%2Fmicrosoft.keyvault%2Fvaults%2Fvault,name=signing",
	},
	"a certificate": {
		"c azurerm_key_vault/{s}/resourceGroups/rg/providers/Microsoft.KeyVault/vaults/vault",
		"c azurerm_key_vault/{s}/resourcegroups/rg/providers/microsoft.keyvault/vaults/vault",
		"w azurerm_key_vault_secret/key_vault_id={S}%2FresourceGroups%2Frg%2Fproviders%2FMicrosoft.KeyVault%2Fvaults%2Fvault,name=tls",
		"w azurerm_key_vault_secret/key_vault_id={S}%2Fresourcegroups%2Frg%2Fproviders%2Fmicrosoft.keyvault%2Fvaults%2Fvault,name=tls",
		"w azurerm_key_vault_key/key_vault_id={S}%2FresourceGroups%2Frg%2Fproviders%2FMicrosoft.KeyVault%2Fvaults%2Fvault,name=tls",
		"w azurerm_key_vault_key/key_vault_id={S}%2Fresourcegroups%2Frg%2Fproviders%2Fmicrosoft.keyvault%2Fvaults%2Fvault,name=tls",
		"w azurerm_key_vault_certificate/key_vault_id={S}%2FresourceGroups%2Frg%2Fproviders%2FMicrosoft.KeyVault%2Fvaults%2Fvault,name=tls",
		"w azurerm_key_vault_certificate/key_vault_id={S}%2Fresourcegroups%2Frg%2Fproviders%2Fmicrosoft.keyvault%2Fvaults%2Fvault,name=tls",
	},
	"a certificate of the name of a secret": {
		"c azurerm_key_vault/{s}/resourceGroups/rg/providers/Microsoft.KeyVault/vaults/vault",
		"c azurerm_key_vault/{s}/resourcegroups/rg/providers/microsoft.keyvault/vaults/vault",
		"w azurerm_key_vault_secret/key_vault_id={S}%2FresourceGroups%2Frg%2Fproviders%2FMicrosoft.KeyVault%2Fvaults%2Fvault,name=db-password",
		"w azurerm_key_vault_secret/key_vault_id={S}%2Fresourcegroups%2Frg%2Fproviders%2Fmicrosoft.keyvault%2Fvaults%2Fvault,name=db-password",
		"w azurerm_key_vault_key/key_vault_id={S}%2FresourceGroups%2Frg%2Fproviders%2FMicrosoft.KeyVault%2Fvaults%2Fvault,name=db-password",
		"w azurerm_key_vault_key/key_vault_id={S}%2Fresourcegroups%2Frg%2Fproviders%2Fmicrosoft.keyvault%2Fvaults%2Fvault,name=db-password",
		"w azurerm_key_vault_certificate/key_vault_id={S}%2FresourceGroups%2Frg%2Fproviders%2FMicrosoft.KeyVault%2Fvaults%2Fvault,name=db-password",
		"w azurerm_key_vault_certificate/key_vault_id={S}%2Fresourcegroups%2Frg%2Fproviders%2Fmicrosoft.keyvault%2Fvaults%2Fvault,name=db-password",
	},
	"a certificate of the name of a key": {
		"c azurerm_key_vault/{s}/resourceGroups/rg/providers/Microsoft.KeyVault/vaults/vault",
		"c azurerm_key_vault/{s}/resourcegroups/rg/providers/microsoft.keyvault/vaults/vault",
		"w azurerm_key_vault_secret/key_vault_id={S}%2FresourceGroups%2Frg%2Fproviders%2FMicrosoft.KeyVault%2Fvaults%2Fvault,name=signing",
		"w azurerm_key_vault_secret/key_vault_id={S}%2Fresourcegroups%2Frg%2Fproviders%2Fmicrosoft.keyvault%2Fvaults%2Fvault,name=signing",
		"w azurerm_key_vault_key/key_vault_id={S}%2FresourceGroups%2Frg%2Fproviders%2FMicrosoft.KeyVault%2Fvaults%2Fvault,name=signing",
		"w azurerm_key_vault_key/key_vault_id={S}%2Fresourcegroups%2Frg%2Fproviders%2Fmicrosoft.keyvault%2Fvaults%2Fvault,name=signing",
		"w azurerm_key_vault_certificate/key_vault_id={S}%2FresourceGroups%2Frg%2Fproviders%2FMicrosoft.KeyVault%2Fvaults%2Fvault,name=signing",
		"w azurerm_key_vault_certificate/key_vault_id={S}%2Fresourcegroups%2Frg%2Fproviders%2Fmicrosoft.keyvault%2Fvaults%2Fvault,name=signing",
	},
	"a managed identity": {
		"w azurerm_user_assigned_identity/resource_group_name=rg,name=id",
	},
	"a DNS zone": {
		"w azurerm_dns_zone/example.com",
		"w azurerm_dns_zone/resource_group_name=rg,name=example.com",
	},
	"an update of a DNS zone": {
		"w azurerm_dns_zone/{s}/resourceGroups/rg/providers/Microsoft.Network/dnsZones/example.com",
		"w azurerm_dns_zone/{s}/resourcegroups/rg/providers/microsoft.network/dnszones/example.com",
		"w azurerm_dns_zone/example.com",
		"w azurerm_dns_zone/resource_group_name=rg,name=example.com",
	},
	"an A record": {
		"c azurerm_dns_zone/example.com",
		"w azurerm_dns_a_record/resource_group_name=rg,zone_name=example.com,name=www",
	},
	"an A record in upper case": {
		"c azurerm_dns_zone/Example.COM",
		"c azurerm_dns_zone/example.com",
		"w azurerm_dns_a_record/resource_group_name=RG,zone_name=Example.COM,name=WWW",
		"w azurerm_dns_a_record/resource_group_name=rg,zone_name=example.com,name=www",
	},
	"an A record of another name": {
		"c azurerm_dns_zone/example.com",
		"w azurerm_dns_a_record/resource_group_name=rg,zone_name=example.com,name=api",
	},
	"an A record of another zone": {
		"c azurerm_dns_zone/example.org",
		"w azurerm_dns_a_record/resource_group_name=rg,zone_name=example.org,name=www",
	},
	"an AAAA record": {
		"c azurerm_dns_zone/example.com",
		"w azurerm_dns_aaaa_record/resource_group_name=rg,zone_name=example.com,name=www",
	},
	"a CAA record": {
		"c azurerm_dns_zone/example.com",
		"w azurerm_dns_caa_record/resource_group_name=rg,zone_name=example.com,name=www",
	},
	"a CNAME record": {
		"c azurerm_dns_zone/example.com",
		"w azurerm_dns_cname_record/resource_group_name=rg,zone_name=example.com,name=www",
	},
	"an MX record": {
		"c azurerm_dns_zone/example.com",
		"w azurerm_dns_mx_record/resource_group_name=rg,zone_name=example.com,name=www",
	},
	"an NS record": {
		"c azurerm_dns_zone/example.com",
		"w azurerm_dns_ns_record/resource_group_name=rg,zone_name=example.com,name=www",
	},
	"a PTR record": {
		"c azurerm_dns_zone/example.com",
		"w azurerm_dns_ptr_record/resource_group_name=rg,zone_name=example.com,name=www",
	},
	"an SRV record": {
		"c azurerm_dns_zone/example.com",
		"w azurerm_dns_srv_record/resource_group_name=rg,zone_name=example.com,name=www",
	},
	"a TXT record": {
		"c azurerm_dns_zone/example.com",
		"w azurerm_dns_txt_record/resource_group_name=rg,zone_name=example.com,name=www",
	},
	"a private DNS zone": {
		"w azurerm_private_dns_zone/internal.example",
		"w azurerm_private_dns_zone/resource_group_name=rg,name=internal.example",
	},
	"a private A record": {
		"c azurerm_private_dns_zone/internal.example",
		"w azurerm_private_dns_a_record/resource_group_name=rg,zone_name=internal.example,name=db",
	},
	"another private A record": {
		"c azurerm_private_dns_zone/internal.example",
		"w azurerm_private_dns_a_record/resource_group_name=rg,zone_name=internal.example,name=cache",
	},
	"a private AAAA record": {
		"c azurerm_private_dns_zone/internal.example",
		"w azurerm_private_dns_aaaa_record/resource_group_name=rg,zone_name=internal.example,name=db",
	},
	"a private CNAME record": {
		"c azurerm_private_dns_zone/internal.example",
		"w azurerm_private_dns_cname_record/resource_group_name=rg,zone_name=internal.example,name=db",
	},
	"a private MX record": {
		"c azurerm_private_dns_zone/internal.example",
		"w azurerm_private_dns_mx_record/resource_group_name=rg,zone_name=internal.example,name=db",
	},
	"a private PTR record": {
		"c azurerm_private_dns_zone/internal.example",
		"w azurerm_private_dns_ptr_record/resource_group_name=rg,zone_name=internal.example,name=db",
	},
	"a private SRV record": {
		"c azurerm_private_dns_zone/internal.example",
		"w azurerm_private_dns_srv_record/resource_group_name=rg,zone_name=internal.example,name=db",
	},
	"a private TXT record": {
		"c azurerm_private_dns_zone/internal.example",
		"w azurerm_private_dns_txt_record/resource_group_name=rg,zone_name=internal.example,name=db",
	},
	"a link of a private DNS zone": {
		"c azurerm_private_dns_zone/internal.example",
		"w azurerm_private_dns_zone_virtual_network_link/resource_group_name=rg,private_dns_zone_name=internal.example,name=link",
	},
	"an SQL server": {
		"w azurerm_mssql_server/name=sqlsrv",
	},
	"an update of an SQL server": {
		"w azurerm_mssql_server/{s}/resourceGroups/rg/providers/Microsoft.Sql/servers/sqlsrv",
		"w azurerm_mssql_server/{s}/resourcegroups/rg/providers/microsoft.sql/servers/sqlsrv",
		"w azurerm_mssql_server/name=sqlsrv",
	},
	"an SQL database": {
		"c azurerm_mssql_server/{s}/resourceGroups/rg/providers/Microsoft.Sql/servers/sqlsrv",
		"c azurerm_mssql_server/{s}/resourcegroups/rg/providers/microsoft.sql/servers/sqlsrv",
		"w azurerm_mssql_database/server_id={S}%2FresourceGroups%2Frg%2Fproviders%2FMicrosoft.Sql%2Fservers%2Fsqlsrv,name=app",
		"w azurerm_mssql_database/server_id={S}%2Fresourcegroups%2Frg%2Fproviders%2Fmicrosoft.sql%2Fservers%2Fsqlsrv,name=app",
	},
	"another SQL database of the same server": {
		"c azurerm_mssql_server/{s}/resourceGroups/rg/providers/Microsoft.Sql/servers/sqlsrv",
		"c azurerm_mssql_server/{s}/resourcegroups/rg/providers/microsoft.sql/servers/sqlsrv",
		"w azurerm_mssql_database/server_id={S}%2FresourceGroups%2Frg%2Fproviders%2FMicrosoft.Sql%2Fservers%2Fsqlsrv,name=audit",
		"w azurerm_mssql_database/server_id={S}%2Fresourcegroups%2Frg%2Fproviders%2Fmicrosoft.sql%2Fservers%2Fsqlsrv,name=audit",
	},
	"a firewall rule of an SQL server": {
		"c azurerm_mssql_server/{s}/resourceGroups/rg/providers/Microsoft.Sql/servers/sqlsrv",
		"c azurerm_mssql_server/{s}/resourcegroups/rg/providers/microsoft.sql/servers/sqlsrv",
		"w azurerm_mssql_firewall_rule/server_id={S}%2FresourceGroups%2Frg%2Fproviders%2FMicrosoft.Sql%2Fservers%2Fsqlsrv,name=office",
		"w azurerm_mssql_firewall_rule/server_id={S}%2Fresourcegroups%2Frg%2Fproviders%2Fmicrosoft.sql%2Fservers%2Fsqlsrv,name=office",
	},
	"a PostgreSQL server": {
		"w azurerm_postgresql_flexible_server/name=pgsrv",
	},
	"a PostgreSQL database": {
		"w azurerm_postgresql_flexible_server/{s}/resourceGroups/rg/providers/Microsoft.DBforPostgreSQL/flexibleServers/pgsrv",
		"w azurerm_postgresql_flexible_server/{s}/resourcegroups/rg/providers/microsoft.dbforpostgresql/flexibleservers/pgsrv",
		"w azurerm_postgresql_flexible_server_database/server_id={S}%2FresourceGroups%2Frg%2Fproviders%2FMicrosoft.DBforPostgreSQL%2FflexibleServers%2Fpgsrv,name=app",
		"w azurerm_postgresql_flexible_server_database/server_id={S}%2Fresourcegroups%2Frg%2Fproviders%2Fmicrosoft.dbforpostgresql%2Fflexibleservers%2Fpgsrv,name=app",
	},
	"another PostgreSQL database of the same server": {
		"w azurerm_postgresql_flexible_server/{s}/resourceGroups/rg/providers/Microsoft.DBforPostgreSQL/flexibleServers/pgsrv",
		"w azurerm_postgresql_flexible_server/{s}/resourcegroups/rg/providers/microsoft.dbforpostgresql/flexibleservers/pgsrv",
		"w azurerm_postgresql_flexible_server_database/server_id={S}%2FresourceGroups%2Frg%2Fproviders%2FMicrosoft.DBforPostgreSQL%2FflexibleServers%2Fpgsrv,name=audit",
		"w azurerm_postgresql_flexible_server_database/server_id={S}%2Fresourcegroups%2Frg%2Fproviders%2Fmicrosoft.dbforpostgresql%2Fflexibleservers%2Fpgsrv,name=audit",
	},
	"a firewall rule of a PostgreSQL server": {
		"w azurerm_postgresql_flexible_server/{s}/resourceGroups/rg/providers/Microsoft.DBforPostgreSQL/flexibleServers/pgsrv",
		"w azurerm_postgresql_flexible_server/{s}/resourcegroups/rg/providers/microsoft.dbforpostgresql/flexibleservers/pgsrv",
		"w azurerm_postgresql_flexible_server_firewall_rule/server_id={S}%2FresourceGroups%2Frg%2Fproviders%2FMicrosoft.DBforPostgreSQL%2FflexibleServers%2Fpgsrv,name=office",
		"w azurerm_postgresql_flexible_server_firewall_rule/server_id={S}%2Fresourcegroups%2Frg%2Fproviders%2Fmicrosoft.dbforpostgresql%2Fflexibleservers%2Fpgsrv,name=office",
	},
	"a setting of a PostgreSQL server": {
		"w azurerm_postgresql_flexible_server/{s}/resourceGroups/rg/providers/Microsoft.DBforPostgreSQL/flexibleServers/pgsrv",
		"w azurerm_postgresql_flexible_server/{s}/resourcegroups/rg/providers/microsoft.dbforpostgresql/flexibleservers/pgsrv",
		"w azurerm_postgresql_flexible_server_configuration/server_id={S}%2FresourceGroups%2Frg%2Fproviders%2FMicrosoft.DBforPostgreSQL%2FflexibleServers%2Fpgsrv,name=backslash_quote",
		"w azurerm_postgresql_flexible_server_configuration/server_id={S}%2Fresourcegroups%2Frg%2Fproviders%2Fmicrosoft.dbforpostgresql%2Fflexibleservers%2Fpgsrv,name=backslash_quote",
	},
	"a Kubernetes cluster": {
		"w azurerm_kubernetes_cluster/resource_group_name=rg,name=aks",
	},
	"a node pool": {
		"w azurerm_kubernetes_cluster/{s}/resourceGroups/rg/providers/Microsoft.ContainerService/managedClusters/aks",
		"w azurerm_kubernetes_cluster/{s}/resourcegroups/rg/providers/microsoft.containerservice/managedclusters/aks",
		"w azurerm_kubernetes_cluster_node_pool/kubernetes_cluster_id={S}%2FresourceGroups%2Frg%2Fproviders%2FMicrosoft.ContainerService%2FmanagedClusters%2Faks,name=workers",
		"w azurerm_kubernetes_cluster_node_pool/kubernetes_cluster_id={S}%2Fresourcegroups%2Frg%2Fproviders%2Fmicrosoft.containerservice%2Fmanagedclusters%2Faks,name=workers",
	},
	"another node pool of the same cluster": {
		"w azurerm_kubernetes_cluster/{s}/resourceGroups/rg/providers/Microsoft.ContainerService/managedClusters/aks",
		"w azurerm_kubernetes_cluster/{s}/resourcegroups/rg/providers/microsoft.containerservice/managedclusters/aks",
		"w azurerm_kubernetes_cluster_node_pool/kubernetes_cluster_id={S}%2FresourceGroups%2Frg%2Fproviders%2FMicrosoft.ContainerService%2FmanagedClusters%2Faks,name=batch",
		"w azurerm_kubernetes_cluster_node_pool/kubernetes_cluster_id={S}%2Fresourcegroups%2Frg%2Fproviders%2Fmicrosoft.containerservice%2Fmanagedclusters%2Faks,name=batch",
	},
	"a container registry": {
		"w azurerm_container_registry/name=registry",
	},
	"a service plan": {
		"w azurerm_service_plan/resource_group_name=rg,name=plan",
	},
	"a web app": {
		"w azurerm_linux_web_app/name=webapp",
	},
	"a web app of the same name in another resource group": {
		"w azurerm_linux_web_app/name=webapp",
	},
	"a Log Analytics workspace": {
		"w azurerm_log_analytics_workspace/resource_group_name=rg,name=logs",
	},
}

// azureExisting is the write of an object that exists and stays: an update in
// place, with the values that the provider stores. They are written from its
// source: no state of a real object was seen.
func azureExisting(typ string, state object) Change {
	return Change{Address: typ + ".old", Type: typ, Provider: azureProvider, Before: state, After: state}
}

// azureGone is its delete.
func azureGone(typ string, state object) Change {
	return Change{Address: typ + ".old", Type: typ, Provider: azureProvider, Before: state}
}

// azureConflict reports whether two writes of two transactions meet, asked
// both ways, and fails if a conflict is not one on a real object.
func azureConflict(t *testing.T, policy *Policy, a, b Change) bool {
	t.Helper()
	// Two transactions, each with its own address for what it writes.
	a.Address, b.Address = "module.one."+a.Address, "module.two."+b.Address
	mine, err := footprint.New(mustClaims(t, policy, a))
	if err != nil {
		t.Fatal(err)
	}
	theirs, err := footprint.New(mustClaims(t, policy, b))
	if err != nil {
		t.Fatal(err)
	}
	one, other := footprint.Conflicts(mine, theirs), footprint.Conflicts(theirs, mine)
	if (len(one) > 0) != (len(other) > 0) {
		t.Fatalf("%s and %s: a conflict one way and none the other: %+v, %+v", a.Address, b.Address, one, other)
	}
	for _, c := range slices.Concat(one, other) {
		if c.Code != footprint.RealResource {
			t.Errorf("the conflict on %s has the code %s, want %s", c.Mine.Key, c.Code, footprint.RealResource)
		}
	}
	return len(one) > 0
}

// Two changes to one real object under different addresses are reported as
// REAL_RESOURCE, and changes to two different objects are not (issue #43).
// The first change of each pair is planned by an engine with the provider;
// the second is another such plan, or the change of an object that exists.
func TestBuiltinAzureOneObject(t *testing.T) {
	policy := builtinPolicy(t)
	plans, _, _ := loadAzurePlans(t)
	plan := func(name string) Change {
		t.Helper()
		p, ok := plans[name]
		if !ok {
			t.Fatalf("%s has no case %q", azurePlansFile, name)
		}
		return p.change(p.Type + ".new")
	}
	const group = azureSubscription + "/resourceGroups/rg"
	network := object{"id": group + "/providers/Microsoft.Network/virtualNetworks/vnet", "resource_group_name": "rg", "name": "vnet", "subnet": []any{}}
	otherNetwork := object{"id": group + "/providers/Microsoft.Network/virtualNetworks/hub", "resource_group_name": "rg", "name": "hub", "subnet": []any{}}
	subnet := object{"id": group + "/providers/Microsoft.Network/virtualNetworks/vnet/subnets/sn", "resource_group_name": "rg", "virtual_network_name": "vnet", "name": "sn"}
	securityGroup := object{"id": group + "/providers/Microsoft.Network/networkSecurityGroups/nsg", "resource_group_name": "rg", "name": "nsg"}
	routeTable := object{"id": group + "/providers/Microsoft.Network/routeTables/rt", "resource_group_name": "rg", "name": "rt"}
	account := object{"id": group + "/providers/Microsoft.Storage/storageAccounts/stacct", "resource_group_name": "rg", "name": "stacct"}
	vault := object{"id": group + "/providers/Microsoft.KeyVault/vaults/vault", "resource_group_name": "rg", "name": "vault"}
	otherVault := object{"id": group + "/providers/Microsoft.KeyVault/vaults/other", "resource_group_name": "rg", "name": "other"}
	zone := object{"id": group + "/providers/Microsoft.Network/dnsZones/example.com", "resource_group_name": "rg", "name": "example.com"}
	privateZone := object{"id": group + "/providers/Microsoft.Network/privateDnsZones/internal.example", "resource_group_name": "rg", "name": "internal.example"}
	postgres := object{"id": group + "/providers/Microsoft.DBforPostgreSQL/flexibleServers/pgsrv", "resource_group_name": "rg", "name": "pgsrv"}
	cluster := object{"id": group + "/providers/Microsoft.ContainerService/managedClusters/aks", "resource_group_name": "rg", "name": "aks"}
	const together, conflict = false, true
	for _, tt := range []struct {
		name string
		a, b Change
		want bool
	}{
		// A virtual network and its subnets: the example of the issue.
		{"two new subnets of one network", plan("a subnet"), plan("another subnet of the same network"), conflict},
		{"two new subnets of two networks", plan("a subnet"), plan("a subnet of another network"), together},
		{"one subnet, twice", plan("a subnet"), plan("a subnet"), conflict},
		{"a new subnet, and an update of its network", plan("a subnet"), plan("an update of a virtual network"), conflict},
		{"a new subnet, and the delete of its network", plan("a subnet"), azureGone("azurerm_virtual_network", network), conflict},
		{"a new subnet, and an update of another network", plan("a subnet"), azureExisting("azurerm_virtual_network", otherNetwork), together},
		{"a new subnet in upper case, and an update of its network", plan("a subnet, its network in upper case"), plan("an update of a virtual network"), conflict},
		{"an update of a subnet, and an update of its network", plan("an update of a subnet"), plan("an update of a virtual network"), conflict},
		{"the DNS servers of a network, and an update of it", plan("the DNS servers of a virtual network"), plan("an update of a virtual network"), conflict},
		{"the DNS servers of a network, twice", plan("the DNS servers of a virtual network"), plan("the DNS servers of a virtual network"), conflict},
		{"a peering, and a new subnet, of one network", plan("a peering"), plan("a subnet"), conflict},
		{"two new networks of one name in one resource group", plan("a virtual network"), plan("a virtual network"), conflict},

		// What is attached to a subnet writes the subnet.
		{"a security group for a subnet, and an update of the subnet", plan("a security group for a subnet"), plan("an update of a subnet"), conflict},
		{"a security group for a subnet, and the delete of the subnet", plan("a security group for a subnet"), azureGone("azurerm_subnet", subnet), conflict},
		{"a security group, and a route table, for one subnet", plan("a security group for a subnet"), plan("a route table for a subnet"), conflict},
		{"a route table, and a NAT gateway, for one subnet", plan("a route table for a subnet"), plan("a NAT gateway for a subnet"), conflict},
		{"a security group for two subnets", plan("a security group for a subnet"), plan("a security group for another subnet"), together},
		{"a security group for a subnet, and an update of the network that has the subnet", plan("a security group for a subnet"), plan("an update of a virtual network"), conflict},
		{"a security group for a subnet, and an update of a network without it", plan("a security group for a subnet"), plan("an update of a virtual network without subnets"), together},
		{"a security group for a subnet, and an update of the group", plan("a security group for a subnet"), plan("an update of a network security group"), conflict},
		{"a route table for a subnet, and an update of the table", plan("a route table for a subnet"), plan("an update of a route table"), conflict},
		{"a NAT gateway for a subnet, and an update of the gateway", plan("a NAT gateway for a subnet"), plan("an update of a NAT gateway"), conflict},
		{"a security group for an interface, and an update of the interface", plan("a security group for a network interface"), plan("an update of a network interface"), conflict},
		{"a security group for an interface, and for a subnet", plan("a security group for a network interface"), plan("a security group for a subnet"), together},

		// Security rules: calls of their own. Routes: one at a time.
		{"two new rules of one group", plan("a security rule"), plan("another security rule of the same group"), together},
		{"one rule, twice", plan("a security rule"), plan("a security rule"), conflict},
		{"a new rule, and an update of its group", plan("a security rule"), plan("an update of a network security group"), conflict},
		{"a new rule, and the delete of its group", plan("a security rule"), azureGone("azurerm_network_security_group", securityGroup), conflict},
		{"a new rule, and a new group of the name of its group", plan("a security rule"), plan("a network security group"), conflict},
		{"a rule of another group, and an update of a group", plan("a security rule of another group"), plan("an update of a network security group"), together},
		{"two new routes of one table", plan("a route"), plan("another route of the same table"), conflict},
		{"two new routes of two tables", plan("a route"), plan("a route of another table"), together},
		{"a new route, and an update of its table", plan("a route"), plan("an update of a route table"), conflict},
		{"a new route, and the delete of its table", plan("a route"), azureGone("azurerm_route_table", routeTable), conflict},

		// Names.
		{"two new resource groups of one name", plan("a resource group"), plan("a resource group"), conflict},
		{"two new resource groups of one name, one in upper case", plan("a resource group"), plan("a resource group in upper case"), conflict},
		{"two new resource groups", plan("a resource group"), plan("another resource group"), together},
		{"two new networks of one name in two resource groups", plan("a virtual network"), plan("a virtual network of the same name in another resource group"), conflict}, // by the name alone
		{"two new storage accounts of one name in two resource groups", plan("a storage account"), plan("a storage account of the same name in another resource group"), conflict},
		{"two new vaults of one name in two resource groups", plan("a key vault"), plan("a key vault of the same name in another resource group"), conflict},
		{"two new web apps of one name in two resource groups", plan("a web app"), plan("a web app of the same name in another resource group"), conflict},
		{"a public IP address, and a network interface", plan("a public IP address"), plan("a network interface"), together},
		{"a new interface, and an update of the subnet that it is in", plan("a network interface"), plan("an update of a subnet"), together},

		// Storage.
		{"a new container by name, and an update of its account", plan("a container, its account by name"), plan("an update of a storage account"), conflict},
		{"a new container by id, and an update of its account", plan("a container, its account by id"), plan("an update of a storage account"), conflict},
		{"a new container by id, and the delete of its account", plan("a container, its account by id"), azureGone("azurerm_storage_account", account), conflict},
		{"one container by name, twice", plan("a container, its account by name"), plan("a container, its account by name"), conflict},
		{"one container by id, twice", plan("a container, its account by id"), plan("a container, its account by id"), conflict},
		{"two containers of one account", plan("a container, its account by id"), plan("another container, its account by id"), together},
		{"two containers of one name in two accounts", plan("a container, its account by name"), plan("a container of another account"), together},

		// Role assignments.
		{"one role assignment, twice", plan("a role assignment"), plan("a role assignment"), conflict},
		{"one role assignment, once in upper case", plan("a role assignment"), plan("a role assignment in upper case"), conflict},
		{"one role for two principals", plan("a role assignment"), plan("a role assignment for another principal"), together},
		{"one role definition, twice", plan("a role definition"), plan("a role definition"), conflict},
		{"a role assignment, and a role definition", plan("a role assignment"), plan("a role definition"), together},

		// Key Vault.
		{"a new secret, and an update of its vault", plan("a secret"), plan("an update of a key vault"), conflict},
		{"a new secret in upper case, and an update of its vault", plan("a secret, its vault in upper case"), plan("an update of a key vault"), conflict},
		{"a new secret, and the delete of its vault", plan("a secret"), azureGone("azurerm_key_vault", vault), conflict},
		{"a new secret, and an update of another vault", plan("a secret"), azureExisting("azurerm_key_vault", otherVault), together},
		{"two new secrets of one vault", plan("a secret"), plan("another secret"), together},
		{"one secret, twice", plan("a secret"), plan("a secret"), conflict},
		{"one secret, twice, its vault once in upper case", plan("a secret"), plan("a secret, its vault in upper case"), conflict},
		{"a secret, and a key", plan("a secret"), plan("a key"), together},
		{"an access policy, and an update of its vault", plan("an access policy"), plan("an update of a key vault"), conflict},
		{"two access policies of one vault", plan("an access policy"), plan("an access policy for another principal"), conflict},
		{"an access policy, and a secret, of one vault", plan("an access policy"), plan("a secret"), together},
		{"a certificate, and a secret of its name", plan("a certificate of the name of a secret"), plan("a secret"), conflict},
		{"a certificate, and a key of its name", plan("a certificate of the name of a key"), plan("a key"), conflict},
		{"a certificate, and a secret of another name", plan("a certificate"), plan("a secret"), together},
		{"one certificate, twice", plan("a certificate"), plan("a certificate"), conflict},

		// DNS.
		{"two record sets of one zone", plan("an A record"), plan("an A record of another name"), together},
		{"one record set, twice", plan("an A record"), plan("an A record"), conflict},
		{"one record set, once in upper case", plan("an A record"), plan("an A record in upper case"), conflict},
		{"record sets of two kinds and one name", plan("an A record"), plan("a TXT record"), together},
		{"record sets of one name in two zones", plan("an A record"), plan("an A record of another zone"), together},
		{"a new record set, and an update of its zone", plan("an A record"), plan("an update of a DNS zone"), conflict},
		{"a new record set in upper case, and the delete of its zone", plan("an A record in upper case"), azureGone("azurerm_dns_zone", zone), conflict},
		{"a new record set, and a new zone of the name of its zone", plan("a CNAME record"), plan("a DNS zone"), conflict},
		{"two private record sets of one zone", plan("a private A record"), plan("another private A record"), together},
		{"a private record set, and the delete of its zone", plan("a private A record"), azureGone("azurerm_private_dns_zone", privateZone), conflict},
		{"a link, and the delete of its zone", plan("a link of a private DNS zone"), azureGone("azurerm_private_dns_zone", privateZone), conflict},
		{"a link, and a private record set", plan("a link of a private DNS zone"), plan("a private TXT record"), together},
		{"a link, and an update of the network that it names", plan("a link of a private DNS zone"), plan("an update of a virtual network"), together},
		{"a record set, and a private record set, of one name", plan("an A record"), plan("a private A record"), together},

		// Databases.
		{"two new databases of one SQL server", plan("an SQL database"), plan("another SQL database of the same server"), together},
		{"one SQL database, twice", plan("an SQL database"), plan("an SQL database"), conflict},
		{"a new SQL database, and an update of its server", plan("an SQL database"), plan("an update of an SQL server"), conflict},
		{"a firewall rule, and a database, of one SQL server", plan("a firewall rule of an SQL server"), plan("an SQL database"), together},
		{"a firewall rule, and an update of its SQL server", plan("a firewall rule of an SQL server"), plan("an update of an SQL server"), conflict},
		{"two new databases of one PostgreSQL server", plan("a PostgreSQL database"), plan("another PostgreSQL database of the same server"), conflict},
		{"a database, and a setting, of one PostgreSQL server", plan("a PostgreSQL database"), plan("a setting of a PostgreSQL server"), conflict},
		{"a firewall rule, and the delete of its PostgreSQL server", plan("a firewall rule of a PostgreSQL server"), azureGone("azurerm_postgresql_flexible_server", postgres), conflict},
		{"one setting of a PostgreSQL server, twice", plan("a setting of a PostgreSQL server"), plan("a setting of a PostgreSQL server"), conflict},
		{"a database of an SQL server, and one of a PostgreSQL server", plan("an SQL database"), plan("a PostgreSQL database"), together},

		// Kubernetes.
		{"two new node pools of one cluster", plan("a node pool"), plan("another node pool of the same cluster"), conflict},
		{"a new node pool, and an update of its cluster", plan("a node pool"), azureExisting("azurerm_kubernetes_cluster", cluster), conflict},
		{"a new cluster, and a new registry", plan("a Kubernetes cluster"), plan("a container registry"), together},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := azureConflict(t, policy, tt.a, tt.b); got != tt.want {
				t.Errorf("a conflict: %v, want %v", got, tt.want)
			}
		})
	}
}

// What a plan of a new object does not show, and the rules rely on: the form
// in which the state has a name, and what a rule says of upper and lower
// case, of a subnet that a virtual network has in it, and of an argument that
// is left out.
func TestBuiltinAzureFormsOfAName(t *testing.T) {
	policy := builtinPolicy(t)
	plans, _, _ := loadAzurePlans(t)
	const group = azureSubscription + "/resourceGroups/rg"
	const upper = azureSubscription + "/resourceGroups/RG"
	for _, tt := range []struct {
		name string
		a, b Change
	}{
		{"a subnet that the state has, and its network by another writing of the resource group",
			azureGone("azurerm_subnet", object{"id": upper + "/providers/Microsoft.Network/virtualNetworks/VNet/subnets/sn", "resource_group_name": "RG", "virtual_network_name": "VNet", "name": "sn"}),
			azureExisting("azurerm_virtual_network", object{"id": group + "/providers/Microsoft.Network/virtualNetworks/vnet", "resource_group_name": "rg", "name": "vnet", "subnet": []any{}})},
		{"a security group for a subnet, the ID in upper case, and the subnet",
			Change{Address: "azurerm_subnet_network_security_group_association.new", Type: "azurerm_subnet_network_security_group_association", Provider: azureProvider,
				After:        object{"subnet_id": upper + "/providers/Microsoft.Network/virtualNetworks/VNET/subnets/SN", "network_security_group_id": group + "/providers/Microsoft.Network/networkSecurityGroups/nsg"},
				AfterUnknown: object{"id": true}},
			azureExisting("azurerm_subnet", object{"id": group + "/providers/Microsoft.Network/virtualNetworks/vnet/subnets/sn", "resource_group_name": "rg", "virtual_network_name": "vnet", "name": "sn"})},
		{"a security group for a subnet, and the network that has the subnet in it",
			plans["a security group for a subnet"].change("x.new"),
			azureGone("azurerm_virtual_network", object{"id": group + "/providers/Microsoft.Network/virtualNetworks/vnet", "resource_group_name": "rg", "name": "vnet",
				"subnet": []any{object{"id": group + "/providers/Microsoft.Network/virtualNetworks/vnet/subnets/sn", "name": "sn"}}})},
		{"a container that the state has by the name of its account, and the account",
			azureGone("azurerm_storage_container", object{"id": "https://stacct.blob.core.windows.net/data", "name": "data", "storage_account_name": "stacct", "storage_account_id": ""}),
			azureExisting("azurerm_storage_account", object{"id": group + "/providers/Microsoft.Storage/storageAccounts/stacct", "resource_group_name": "rg", "name": "stacct"})},
		{"a container that the state has by the ID of its account, and the account",
			azureGone("azurerm_storage_container", object{"id": group + "/providers/Microsoft.Storage/storageAccounts/stacct/blobServices/default/containers/data", "name": "data", "storage_account_name": "", "storage_account_id": group + "/providers/Microsoft.Storage/storageAccounts/stacct"}),
			azureExisting("azurerm_storage_account", object{"id": upper + "/providers/Microsoft.Storage/storageAccounts/stacct", "resource_group_name": "RG", "name": "stacct"})},
		{"a role assignment that the state has, and a new one for the same principal",
			azureGone("azurerm_role_assignment", object{"id": group + "/providers/Microsoft.Authorization/roleAssignments/00000000-0000-0000-0000-0000000000cc",
				"name": "00000000-0000-0000-0000-0000000000cc", "scope": group, "principal_id": "00000000-0000-0000-0000-0000000000aa", "role_definition_name": "Reader",
				"role_definition_id": azureSubscription + "/providers/Microsoft.Authorization/roleDefinitions/acdd72a7-3385-48ef-bd42-f606fba81ae7"}),
			plans["a role assignment"].change("x.new")},
	} {
		if !azureConflict(t, policy, tt.a, tt.b) {
			t.Errorf("%s: the two changes do not meet", tt.name)
		}
	}

	// A new virtual network that leaves `subnet` out has no subnets, and that
	// is no reason to take the whole state: the entry says `unset: none`. If
	// the configuration cannot be asked, it is one.
	c := plans["a virtual network"].change("x.new")
	if _, why := policy.Keys(c); why != "" {
		t.Errorf("a new virtual network takes the whole state: %s", why)
	}
	c.Generated = nil
	if _, why := policy.Keys(c); why == "" {
		t.Error("a new virtual network: `subnet` is passed over although nothing says that the configuration leaves it out")
	}
	// A subnet in `subnet` that is new or changed has no ID in the plan. The
	// plan cannot say that nothing is attached to it, so the change takes the
	// whole state, and says which attribute it is.
	for _, name := range []string{"a virtual network with a subnet in it", "an update of a virtual network with a subnet more in it",
		"an update of a virtual network with another range for the subnet in it"} {
		if _, why := policy.Keys(plans[name].change("azurerm_virtual_network.x")); !strings.Contains(why, "subnet.*.id is not known before the apply") {
			t.Errorf("%s: want the whole state for subnet.*.id, got %q", name, why)
		}
	}
	// The other container of a pair of arguments is empty, in a plan and in
	// the state, and names nothing.
	for _, name := range []string{"a container, its account by name", "a container, its account by id"} {
		if _, why := policy.Keys(plans[name].change("azurerm_storage_container.x")); why != "" {
			t.Errorf("%s: takes the whole state: %s", name, why)
		}
	}
	// The value of a secret is in no key, and its plan marks it.
	secret := plans["a secret"]
	if marks, _ := secret.AfterSensitive.(map[string]any); marks["value"] != true {
		t.Errorf("the plan of a secret does not mark its value as sensitive: %v", secret.AfterSensitive)
	}
	for _, key := range azureKeys(t, policy, secret.change("azurerm_key_vault_secret.x")) {
		if strings.Contains(key, "not-a-secret") {
			t.Errorf("a key has the value of the secret: %s", key)
		}
	}
}

// The mode of every entry that names a parent.
func TestBuiltinAzureClasses(t *testing.T) {
	policy := builtinPolicy(t)
	const together, conflict = false, true
	tests := []struct {
		a, b, on string
		want     bool
	}{
		// The provider locks the network for a subnet, and the table for a route.
		{"azurerm_subnet", "azurerm_subnet", "azurerm_virtual_network", conflict},
		{"azurerm_subnet", "azurerm_virtual_network", "azurerm_virtual_network", conflict},
		{"azurerm_subnet", "azurerm_virtual_network_peering", "azurerm_virtual_network", conflict},
		{"azurerm_virtual_network_dns_servers", "azurerm_virtual_network", "azurerm_virtual_network", conflict},
		{"azurerm_route", "azurerm_route", "azurerm_route_table", conflict},
		{"azurerm_route", "azurerm_route_table", "azurerm_route_table", conflict},
		{"azurerm_route", "azurerm_subnet_route_table_association", "azurerm_route_table", conflict},
		{"azurerm_subnet_route_table_association", "azurerm_subnet_route_table_association", "azurerm_route_table", together},

		// A security rule is a call of its own.
		{"azurerm_network_security_rule", "azurerm_network_security_rule", "azurerm_network_security_group", together},
		{"azurerm_network_security_rule", "azurerm_subnet_network_security_group_association", "azurerm_network_security_group", together},
		{"azurerm_subnet_network_security_group_association", "azurerm_network_interface_security_group_association", "azurerm_network_security_group", together},
		{"azurerm_network_security_rule", "azurerm_network_security_group", "azurerm_network_security_group", conflict},
		{"azurerm_subnet_network_security_group_association", "azurerm_network_security_group", "azurerm_network_security_group", conflict},

		// What is attached to a subnet or an interface writes it.
		{"azurerm_subnet_network_security_group_association", "azurerm_subnet_route_table_association", "azurerm_subnet", conflict},
		{"azurerm_subnet_nat_gateway_association", "azurerm_subnet_route_table_association", "azurerm_subnet", conflict},
		{"azurerm_subnet_network_security_group_association", "azurerm_subnet", "azurerm_subnet", conflict},
		{"azurerm_subnet_network_security_group_association", "azurerm_virtual_network", "azurerm_subnet", conflict},
		{"azurerm_subnet_nat_gateway_association", "azurerm_subnet_nat_gateway_association", "azurerm_nat_gateway", together},
		{"azurerm_subnet_nat_gateway_association", "azurerm_nat_gateway", "azurerm_nat_gateway", conflict},
		{"azurerm_network_interface_security_group_association", "azurerm_network_interface", "azurerm_network_interface", conflict},

		{"azurerm_storage_container", "azurerm_storage_container", "azurerm_storage_account", together},
		{"azurerm_storage_container", "azurerm_storage_account", "azurerm_storage_account", conflict},

		{"azurerm_key_vault_secret", "azurerm_key_vault_key", "azurerm_key_vault", together},
		{"azurerm_key_vault_secret", "azurerm_key_vault_certificate", "azurerm_key_vault", together},
		{"azurerm_key_vault_secret", "azurerm_key_vault_access_policy", "azurerm_key_vault", together},
		{"azurerm_key_vault_secret", "azurerm_key_vault", "azurerm_key_vault", conflict},
		{"azurerm_key_vault_access_policy", "azurerm_key_vault", "azurerm_key_vault", conflict},
		{"azurerm_key_vault_access_policy", "azurerm_key_vault_access_policy", "azurerm_key_vault_access_policy", conflict},

		{"azurerm_dns_a_record", "azurerm_dns_txt_record", "azurerm_dns_zone", together},
		{"azurerm_dns_cname_record", "azurerm_dns_zone", "azurerm_dns_zone", conflict},
		{"azurerm_private_dns_a_record", "azurerm_private_dns_zone_virtual_network_link", "azurerm_private_dns_zone", together},
		{"azurerm_private_dns_a_record", "azurerm_private_dns_zone", "azurerm_private_dns_zone", conflict},
		{"azurerm_private_dns_zone_virtual_network_link", "azurerm_private_dns_zone", "azurerm_private_dns_zone", conflict},

		{"azurerm_mssql_database", "azurerm_mssql_firewall_rule", "azurerm_mssql_server", together},
		{"azurerm_mssql_database", "azurerm_mssql_server", "azurerm_mssql_server", conflict},
		// The provider locks the server for each of these.
		{"azurerm_postgresql_flexible_server_database", "azurerm_postgresql_flexible_server_database", "azurerm_postgresql_flexible_server", conflict},
		{"azurerm_postgresql_flexible_server_firewall_rule", "azurerm_postgresql_flexible_server_configuration", "azurerm_postgresql_flexible_server", conflict},
		{"azurerm_postgresql_flexible_server_configuration", "azurerm_postgresql_flexible_server", "azurerm_postgresql_flexible_server", conflict},
		{"azurerm_kubernetes_cluster_node_pool", "azurerm_kubernetes_cluster_node_pool", "azurerm_kubernetes_cluster", conflict},
		{"azurerm_kubernetes_cluster_node_pool", "azurerm_kubernetes_cluster", "azurerm_kubernetes_cluster", conflict},

		// What refers to an object and is no part of it claims nothing of it.
		{"azurerm_network_interface", "azurerm_subnet", "azurerm_subnet", together},
		{"azurerm_network_interface", "azurerm_public_ip", "azurerm_public_ip", together},
		{"azurerm_linux_web_app", "azurerm_service_plan", "azurerm_service_plan", together},
		{"azurerm_private_dns_zone_virtual_network_link", "azurerm_virtual_network", "azurerm_virtual_network", together},
		{"azurerm_virtual_network", "azurerm_resource_group", "azurerm_resource_group", together},
		// A type without a rule claims itself and no parent.
		{"azurerm_storage_blob", "azurerm_storage_account", "azurerm_storage_account", together},
	}
	for _, tt := range tests {
		key := footprint.Real("azurerm", tt.on, "x")
		claims := func(typ string) *footprint.Footprint {
			var cs []footprint.Claim
			if mode := parentMode(t, policy, typ, tt.on); mode != "" {
				cs = append(cs, footprint.Claim{Key: key, Mode: mode})
			}
			fp, err := footprint.New(cs)
			if err != nil {
				t.Fatal(err)
			}
			return fp
		}
		a, b := claims(tt.a), claims(tt.b)
		if got, reverse := len(footprint.Conflicts(a, b)) > 0, len(footprint.Conflicts(b, a)) > 0; got != tt.want || reverse != tt.want {
			t.Errorf("%s (%q) and %s (%q) on one %s: conflict is %v, and %v asked the other way; want %v",
				tt.a, parentMode(t, policy, tt.a, tt.on), tt.b, parentMode(t, policy, tt.b, tt.on), tt.on, got, reverse, tt.want)
		}
	}
}

// Every rule, by what it says: what it touches, its natural key, whether
// upper and lower case are one, and what it says about undoing. A rule that
// is added or changed fails here until this table says the same.
func TestBuiltinAzureRules(t *testing.T) {
	policy := builtinPolicy(t)
	type says struct {
		touches, natural string
		lower            bool
		undo             string
	}
	record := func(zone string) says {
		return says{touches: zone + " c zone_name", natural: "resource_group_name zone_name name", lower: true}
	}
	const inGroup = "resource_group_name name"
	want := map[string]says{
		"azurerm_resource_group": {natural: "name", lower: true},

		"azurerm_virtual_network":             {touches: "azurerm_virtual_network w name; azurerm_subnet w subnet.*.id (unset: none)", natural: inGroup, lower: true},
		"azurerm_subnet":                      {touches: "azurerm_virtual_network w virtual_network_name", natural: "resource_group_name virtual_network_name name", lower: true},
		"azurerm_virtual_network_dns_servers": {touches: "azurerm_virtual_network w virtual_network_id"},
		"azurerm_virtual_network_peering":     {touches: "azurerm_virtual_network w virtual_network_name", natural: "resource_group_name virtual_network_name name", lower: true},

		"azurerm_network_security_group": {touches: "azurerm_network_security_group w name", natural: inGroup, lower: true},
		"azurerm_network_security_rule":  {touches: "azurerm_network_security_group c network_security_group_name", natural: "resource_group_name network_security_group_name name", lower: true},
		"azurerm_route_table":            {touches: "azurerm_route_table w name", natural: inGroup, lower: true},
		"azurerm_route":                  {touches: "azurerm_route_table w route_table_name", natural: "resource_group_name route_table_name name", lower: true},

		"azurerm_subnet_network_security_group_association": {touches: "azurerm_subnet w subnet_id; azurerm_network_security_group c network_security_group_id"},
		"azurerm_subnet_route_table_association":            {touches: "azurerm_subnet w subnet_id; azurerm_route_table c route_table_id"},
		"azurerm_subnet_nat_gateway_association":            {touches: "azurerm_subnet w subnet_id; azurerm_nat_gateway c nat_gateway_id"},
		"azurerm_nat_gateway":                               {natural: inGroup, lower: true},

		"azurerm_public_ip":                                    {natural: inGroup, lower: true},
		"azurerm_network_interface":                            {natural: inGroup, lower: true},
		"azurerm_network_interface_security_group_association": {touches: "azurerm_network_interface w network_interface_id; azurerm_network_security_group c network_security_group_id"},

		"azurerm_storage_account": {touches: "azurerm_storage_account w name", natural: "name", lower: true, undo: "stores data"},
		"azurerm_storage_container": {touches: "azurerm_storage_account c storage_account_name; azurerm_storage_account c storage_account_id; " +
			"azurerm_storage_container w storage_account_name+name; azurerm_storage_container w storage_account_id+name", undo: "stores data"},

		"azurerm_role_assignment": {natural: "scope role_definition_id principal_id", lower: true},
		"azurerm_role_definition": {natural: "name"},

		"azurerm_key_vault":               {natural: "name", lower: true, undo: "stores data"},
		"azurerm_key_vault_access_policy": {touches: "azurerm_key_vault c key_vault_id; azurerm_key_vault_access_policy w key_vault_id"},
		"azurerm_key_vault_secret":        {touches: "azurerm_key_vault c key_vault_id", natural: "key_vault_id name", undo: "stores data"},
		"azurerm_key_vault_key":           {touches: "azurerm_key_vault c key_vault_id", natural: "key_vault_id name", undo: "stores data"},
		"azurerm_key_vault_certificate": {touches: "azurerm_key_vault c key_vault_id; azurerm_key_vault_secret w key_vault_id+name; azurerm_key_vault_key w key_vault_id+name",
			natural: "key_vault_id name", undo: "stores data"},

		"azurerm_user_assigned_identity": {natural: inGroup, lower: true},

		"azurerm_dns_zone":         {touches: "azurerm_dns_zone w name", natural: inGroup, lower: true},
		"azurerm_dns_a_record":     record("azurerm_dns_zone"),
		"azurerm_dns_aaaa_record":  record("azurerm_dns_zone"),
		"azurerm_dns_caa_record":   record("azurerm_dns_zone"),
		"azurerm_dns_cname_record": record("azurerm_dns_zone"),
		"azurerm_dns_mx_record":    record("azurerm_dns_zone"),
		"azurerm_dns_ns_record":    record("azurerm_dns_zone"),
		"azurerm_dns_ptr_record":   record("azurerm_dns_zone"),
		"azurerm_dns_srv_record":   record("azurerm_dns_zone"),
		"azurerm_dns_txt_record":   record("azurerm_dns_zone"),

		"azurerm_private_dns_zone":                      {touches: "azurerm_private_dns_zone w name", natural: inGroup, lower: true},
		"azurerm_private_dns_a_record":                  record("azurerm_private_dns_zone"),
		"azurerm_private_dns_aaaa_record":               record("azurerm_private_dns_zone"),
		"azurerm_private_dns_cname_record":              record("azurerm_private_dns_zone"),
		"azurerm_private_dns_mx_record":                 record("azurerm_private_dns_zone"),
		"azurerm_private_dns_ptr_record":                record("azurerm_private_dns_zone"),
		"azurerm_private_dns_srv_record":                record("azurerm_private_dns_zone"),
		"azurerm_private_dns_txt_record":                record("azurerm_private_dns_zone"),
		"azurerm_private_dns_zone_virtual_network_link": {touches: "azurerm_private_dns_zone c private_dns_zone_name", natural: "resource_group_name private_dns_zone_name name", lower: true},

		"azurerm_mssql_server":        {natural: "name", lower: true, undo: "stores data"},
		"azurerm_mssql_database":      {touches: "azurerm_mssql_server c server_id", natural: "server_id name", undo: "stores data"},
		"azurerm_mssql_firewall_rule": {touches: "azurerm_mssql_server c server_id", natural: "server_id name"},

		"azurerm_postgresql_flexible_server":               {natural: "name", lower: true, undo: "stores data"},
		"azurerm_postgresql_flexible_server_database":      {touches: "azurerm_postgresql_flexible_server w server_id", natural: "server_id name", undo: "stores data"},
		"azurerm_postgresql_flexible_server_firewall_rule": {touches: "azurerm_postgresql_flexible_server w server_id", natural: "server_id name"},
		"azurerm_postgresql_flexible_server_configuration": {touches: "azurerm_postgresql_flexible_server w server_id", natural: "server_id name"},

		"azurerm_kubernetes_cluster":           {natural: inGroup, lower: true},
		"azurerm_kubernetes_cluster_node_pool": {touches: "azurerm_kubernetes_cluster w kubernetes_cluster_id", natural: "kubernetes_cluster_id name"},

		"azurerm_container_registry":      {natural: "name", lower: true, undo: "stores data"},
		"azurerm_service_plan":            {natural: inGroup, lower: true},
		"azurerm_linux_web_app":           {natural: "name", lower: true},
		"azurerm_log_analytics_workspace": {natural: inGroup, lower: true, undo: "stores data"},
	}
	for _, typ := range azureTypes(policy) {
		rule, _ := policy.Rule(typ)
		var touches, undo []string
		for _, touch := range rule.Touches {
			s := fmt.Sprintf("%s %s %s", touch.As, touch.Mode, strings.Join(touch.Attributes, "+"))
			if touch.UnsetNone {
				s += " (unset: none)"
			}
			touches = append(touches, s)
		}
		if rule.StoresData {
			undo = append(undo, "stores data")
		}
		for _, action := range rollbackActions {
			if class, ok := rule.Rollback[action]; ok {
				undo = append(undo, action+": "+string(class))
			}
		}
		got := says{strings.Join(touches, "; "), strings.Join(rule.NaturalKey, " "), rule.LowerCase, strings.Join(undo, "; ")}
		w, ok := want[typ]
		if !ok {
			t.Errorf("%s has a rule that this test does not expect: %+v", typ, got)
		} else if got != w {
			t.Errorf("%s:\n got %+v\nwant %+v", typ, got, w)
		}
		// What the rules for this provider never have.
		switch {
		case rule.SameAs != "" || rule.ARNName != "" || rule.DNSName != "" || len(rule.DefaultParts) > 0 || len(rule.OneWay) > 0 || len(rule.ImportCheck) > 0:
			t.Errorf("%s: its rule has a field that this test does not compare: %+v", typ, rule)
		case rule.ImportID != "":
			t.Errorf("%s has the import ID %q: no import of the provider was tried, and recover takes what an import ID finds for the object that a job was creating", typ, rule.ImportID)
		}
		// What is in a key is in reports and in the coordinator. None of these
		// can be: the first is not known in most plans, the others can be the
		// name or the address of a person, or a secret.
		for _, attribute := range slices.Concat(rule.NaturalKey, touchedBy(rule)) {
			if slices.Contains([]string{"location", "role_definition_name", "principal_name", "administrator_login", "object_id", "value", "tags"}, attribute) {
				t.Errorf("%s: the rule names %q", typ, attribute)
			}
		}
		// The names of the resource manager are one in upper and lower case.
		// A natural key with the resource group in it is made of such names.
		if slices.Contains(rule.NaturalKey, "resource_group_name") && !rule.LowerCase {
			t.Errorf("%s: resource_group_name is in the natural key, and the rule does not say lower_case", typ)
		}
	}
	for typ := range want {
		if _, listed := policy.Rule(typ); !listed {
			t.Errorf("this test expects a rule for %s, and there is none", typ)
		}
	}
	// A type that others refer to says lower_case itself: the rule of the
	// child cannot say it for the parent.
	for _, typ := range azureTypes(policy) {
		rule, _ := policy.Rule(typ)
		for _, touch := range rule.Touches {
			if len(touch.Attributes) == 1 && touch.As != "azurerm_key_vault_access_policy" && !policy.lowerCase(touch.As) {
				t.Errorf("%s touches %s by %s, and the rule of %s does not say lower_case", typ, touch.As, touch.Attributes[0], touch.As)
			}
		}
	}
}

// touchedBy returns every attribute that an entry of a rule names.
func touchedBy(rule Rule) []string {
	var out []string
	for _, touch := range rule.Touches {
		out = append(out, touch.Attributes...)
	}
	return out
}

func TestBuiltinAzureRollback(t *testing.T) {
	policy := builtinPolicy(t)
	for _, tt := range []struct {
		typ, action string
		want        Class
	}{
		{"azurerm_storage_account", "create", Lossy},
		{"azurerm_storage_account", "delete", Irreversible},
		{"azurerm_storage_account", "replace", Irreversible},
		{"azurerm_storage_container", "delete", Irreversible},
		{"azurerm_key_vault", "delete", Irreversible},
		{"azurerm_key_vault_secret", "replace", Irreversible},
		{"azurerm_key_vault_key", "delete", Irreversible},
		{"azurerm_key_vault_certificate", "delete", Irreversible},
		{"azurerm_mssql_server", "delete", Irreversible},
		{"azurerm_mssql_database", "delete", Irreversible},
		{"azurerm_postgresql_flexible_server", "delete", Irreversible},
		{"azurerm_postgresql_flexible_server_database", "delete", Irreversible},
		{"azurerm_container_registry", "delete", Irreversible},
		{"azurerm_log_analytics_workspace", "delete", Irreversible},
		// Types that hold nothing keep the classes of the action.
		{"azurerm_virtual_network", "create", Reversible},
		{"azurerm_virtual_network", "delete", Lossy},
		{"azurerm_role_assignment", "delete", Lossy},
		{"azurerm_dns_a_record", "delete", Lossy},
		{"azurerm_resource_group", "delete", Lossy},
		{"azurerm_storage_blob", "delete", Lossy}, // no rule
	} {
		rule, _ := policy.Rule(tt.typ)
		if got := rule.RollbackClass(tt.action, nil); got != tt.want {
			t.Errorf("%s, %s: %s, want %s", tt.typ, tt.action, got, tt.want)
		}
	}
}

// docs/policy-azure.md lists the rules for people, word for word: every rule
// has its row, and every row is a rule. It names the provider and the engine
// that the rules were checked with, and says how.
func TestBuiltinAzureDocumented(t *testing.T) {
	data, err := os.ReadFile(azureDoc)
	if err != nil {
		t.Fatal(err)
	}
	doc := string(data)
	policy := builtinPolicy(t)
	lines := map[string]bool{}
	for _, line := range strings.Split(doc, "\n") {
		lines[line] = true
	}
	for _, typ := range azureTypes(policy) {
		rule, _ := policy.Rule(typ)
		if row := docRow(rule); !lines[row] {
			t.Errorf("docs/policy-azure.md has no row for %s that says what its rule says; it must be:\n%s", typ, row)
		}
	}
	for _, m := range regexp.MustCompile("(?m)^\\| `([a-z0-9_]+)` \\|").FindAllStringSubmatch(doc, -1) {
		if _, listed := policy.Rule(m[1]); !listed || !strings.HasPrefix(m[1], "azurerm_") {
			t.Errorf("docs/policy-azure.md has a row for %s, which has no rule for hashicorp/azurerm", m[1])
		}
	}
	_, version, engine := loadAzurePlans(t)
	for _, must := range []string{
		"hashicorp/azurerm " + version,
		engine,
		// The honest sentence: what the rules were checked against, and what not.
		"No rule was tried against a subscription of Azure, and nothing was applied.",
	} {
		if !strings.Contains(doc, must) {
			t.Errorf("docs/policy-azure.md does not say: %q", must)
		}
	}
	// The types whose names are one in upper and lower case.
	_, section, found := strings.Cut(doc, "\n## Upper and lower case\n")
	if !found {
		t.Fatal("docs/policy-azure.md has no section \"Upper and lower case\"")
	}
	section, _, _ = strings.Cut(section, "\n## ")
	for _, typ := range azureTypes(policy) {
		rule, _ := policy.Rule(typ)
		if listed := strings.Contains(section, "`"+typ+"`"); listed != rule.LowerCase {
			t.Errorf("docs/policy-azure.md lists %s under \"Upper and lower case\": %v; its rule says lower_case: %v", typ, listed, rule.LowerCase)
		}
	}
	// The types that have no rule, and why: the list in the page is the one
	// that people read before they rely on a rule that is not there.
	_, left, found := strings.Cut(doc, "\n## What is left out\n")
	if !found {
		t.Fatal("docs/policy-azure.md has no section \"What is left out\"")
	}
	left, _, _ = strings.Cut(left, "\n## ")
	for _, m := range regexp.MustCompile("`(azurerm_[a-z0-9_]+)`").FindAllStringSubmatch(left, -1) {
		if _, listed := policy.Rule(m[1]); listed {
			t.Errorf("docs/policy-azure.md names %s under \"What is left out\", and it has a rule", m[1])
		}
	}
	if _, example, found := strings.Cut(doc, "```yaml\n"); found {
		example, _, _ = strings.Cut(example, "```")
		if _, err := Parse([]byte(example)); err != nil {
			t.Errorf("the example of docs/policy-azure.md does not load: %v\n%s", err, example)
		}
	} else {
		t.Error("docs/policy-azure.md has no YAML example")
	}
	// The pages that lead here, and the number of types that each gives.
	count := fmt.Sprint(len(azureTypes(policy)))
	for from, number := range map[string]string{
		"../../docs/DESIGN.md":               "for " + count + " types of Azure",
		"../../docs/README.md":               "",
		"../../docs/usage/resource-types.md": count + " types: [policy-azure.md]",
		"../../docs/usage/upgrading.md":      "rules\nfor " + count + " of its resource types ([policy-azure.md]",
	} {
		text, err := os.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(text), "policy-azure.md)") {
			t.Errorf("%s has no link to policy-azure.md", from)
		}
		if !strings.Contains(string(text), number) {
			t.Errorf("%s does not say %q", from, number)
		}
	}
}
