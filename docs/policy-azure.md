# The built-in policy for Azure

tfbraid ships with rules for core resource types of the provider
`hashicorp/azurerm`. A rule says what a change of a resource contends on beyond
the resource itself, what names an object before it exists, and how far a
change can be undone. [DESIGN.md 13.4](DESIGN.md#134-shared-resource-classification)
defines the format and the modes; this page lists the rules that ship. The
rules for AWS are in [policy-aws.md](policy-aws.md) and those for Google Cloud
in [policy-gcp.md](policy-gcp.md). What is said in the first about the format
holds here.

The rules are in
[internal/verify/builtin.yaml](../internal/verify/builtin.yaml), with the reason
for each choice in a comment. They are for `azurerm` only: a resource of the
provider `azapi` or `azuread` has no rule, and its keys are in another scope
(DESIGN.md 13.5).

## How far the rules were checked

Read this before you rely on them. The rules were written from the source of
hashicorp/azurerm 4.81.0 and checked with the released provider and an engine,
without Azure:

- Every type and attribute is checked against the schema that Terraform 1.17.3
  prints for the provider.
- The keys of every rule are checked against plans that Terraform 1.17.3 made
  with the provider: of new objects, and of updates of objects whose state was
  written by hand. So it is known which values such a plan has, which it does
  not know, and in which form it has the name of a parent. OpenTofu 1.13.11
  made the same plans, value for value.
- The provider asks for a token before it plans. A program that stands in for
  the Azure CLI gave it one that is good for nothing, and the provider was set
  to ask Azure nothing. A proxy that lets nothing through counted the
  connections that were tried: none.
- What the provider stores after an apply, and where it takes a lock, was read
  in its source. No state of a real object was seen.

No rule was tried against a subscription of Azure, and nothing was applied.
There is no run like [e2e/predicted](../e2e/predicted) for these rules, which
compares the calls of the provider with the keys. A mistake here shows as a
conflict that is not found, which reconciliation catches after the fact
(DESIGN.md 13.9), or as a change that waits without need.
[internal/verify/testdata/azureplan](../internal/verify/testdata/azureplan/main.go)
says how the schema and the plans were written.

With another version of the provider a type can lack an attribute that its
rule names. A change of a resource of that type then takes the whole state
for itself, and the plan carries a note, `EXCLUSIVE_CHANGE`, that names the
type and the attribute. The schemas of 4.0.1 and 3.117.1 were compared with
the rules: they have every attribute but one, `storage_account_id` of
`azurerm_storage_container`. So with those versions every change of a
container takes the whole state, until a rule for the type in
`.tfbraid/policy.yaml` fits the provider in use
([Changing a rule](#changing-a-rule)). Version 5.0 is to remove
`storage_account_name` of that type, and then the same holds the other way
round.

## How to read the tables

Every write claims the object itself, by its `id`, exclusively. The tables do
not repeat that. A type that is in no table claims the object and nothing
else.

| Column | Meaning |
|---|---|
| Also claims | `` `azurerm_x` c by `attr` ``: the object of type `azurerm_x` that the attribute `attr` names, in mode `c`. Two changes that claim one object in mode `c` run together. A claim in mode `w` runs together with no other claim on that object. An entry by several attributes is a place that they name together, such as a name in a vault. `subnet.*.id` is the `id` of every element of `subnet` |
| Natural key | The attributes that name the object at Azure. Two transactions that both create an object with the same values wait for each other |
| Undo | `stores data`: a create is lossy to undo, a delete and a replace are irreversible. Empty: the classes of DESIGN.md 13.8 for the action alone |

The modes are chosen by what the provider does. It is `c` where the provider
writes the children of one parent at the same time, each with a call of its
own. Where the provider takes a lock on the parent first, Azure runs one
operation on the parent at a time, or the child is written by reading the
parent and writing it back. Nothing holds that lock between two jobs, so
there the mode is `w`, and it is `w` in doubt.

## IDs and names

The `id` of an object is its path at the resource manager:
`/subscriptions/{subscription}/resourceGroups/{group}/providers/{namespace}/{kind}/{name}`.
The provider makes it from the names as the configuration writes them. A
newer type refers to its parent by that ID, such as `key_vault_id` and
`server_id`. A claim by it meets the claim that every write of the parent
makes on itself, and a parent that does not exist yet has no ID, as with
every provider.

An older type refers to its parent by the name of the parent, beside
`resource_group_name`: `virtual_network_name`, `zone_name`,
`route_table_name`. No attribute of the parent has the two as one value, and
a key of several attributes has the names of the attributes in it, which
differ between parent and child. So a parent that is referred to by name
claims itself by its name alone, with an entry under its own type, and the
child claims that. What it costs: the claim is the same for two objects of
one name in two resource groups or subscriptions, so a change of a network
`main` waits for a new subnet in a network `main` of another resource group.

The subscription comes from the configuration of the provider. No attribute
of a resource has it before the object exists, so it is in no natural key:
two new objects of one name in resource groups of one name, in two
subscriptions, wait for each other.

## Upper and lower case

The resource manager does not tell upper case from lower in the name of a
resource group or of a resource, nor in an ID. The provider plans a name as
the configuration writes it. For these types the rule says `lower_case`
([DESIGN.md 13.4](DESIGN.md#134-shared-resource-classification)), so that
`Main` and `main` are one name, also where another resource refers to the
object by its name or its ID:

- `azurerm_resource_group`, `azurerm_virtual_network`, `azurerm_subnet`,
  `azurerm_virtual_network_peering`, `azurerm_network_security_group`,
  `azurerm_network_security_rule`, `azurerm_route_table`, `azurerm_route`,
  `azurerm_nat_gateway`, `azurerm_public_ip`, `azurerm_network_interface`,
  `azurerm_storage_account`, `azurerm_role_assignment`, `azurerm_key_vault`,
  `azurerm_user_assigned_identity`, `azurerm_dns_zone`, `azurerm_dns_a_record`,
  `azurerm_dns_aaaa_record`, `azurerm_dns_caa_record`,
  `azurerm_dns_cname_record`, `azurerm_dns_mx_record`, `azurerm_dns_ns_record`,
  `azurerm_dns_ptr_record`, `azurerm_dns_srv_record`, `azurerm_dns_txt_record`,
  `azurerm_private_dns_zone`, `azurerm_private_dns_a_record`,
  `azurerm_private_dns_aaaa_record`, `azurerm_private_dns_cname_record`,
  `azurerm_private_dns_mx_record`, `azurerm_private_dns_ptr_record`,
  `azurerm_private_dns_srv_record`, `azurerm_private_dns_txt_record`,
  `azurerm_private_dns_zone_virtual_network_link`, `azurerm_mssql_server`,
  `azurerm_postgresql_flexible_server`, `azurerm_kubernetes_cluster`,
  `azurerm_container_registry`, `azurerm_service_plan`,
  `azurerm_linux_web_app`, `azurerm_log_analytics_workspace`

These are the types of the resource manager that others refer to, and those
whose natural key is made of such names. It is not said for what is inside a
service and is named by the service: a container, a database, a secret, a
key, a certificate, a node pool. Their keys have the ID of the parent in
lower case all the same, and their own name as it is written.

## Networks

The provider takes a lock on the virtual network for every write of a subnet
or a peering, and reads the network and writes it back for its DNS servers.
So they claim their network in mode `w`: two new subnets of one network wait
for each other. A route does the same with its route table. A security rule
is a call of its own, without a lock, and claims its group in mode `c`.

An update of a virtual network reads all its subnets and writes them back.
So the network claims every subnet that its `subnet` argument lists, by the
ID. A network whose configuration leaves `subnet` out lists none
(`unset: none`). A subnet in that list that is new, or that the change
alters, has no ID in the plan: the plan cannot say what is attached to it,
and the change takes the whole state for itself, with the note
`EXCLUSIVE_CHANGE`. Subnets that are resources of their own do not have this
cost.

What attaches a security group, a route table, or a NAT gateway to a subnet
writes the subnet, and what attaches a security group to a network interface
writes the interface. They claim it in mode `w`, and what they attach in mode
`c`.

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `azurerm_virtual_network` | `azurerm_virtual_network` w by `name`; `azurerm_subnet` w by `subnet.*.id` | `resource_group_name`, `name` |  |
| `azurerm_subnet` | `azurerm_virtual_network` w by `virtual_network_name` | `resource_group_name`, `virtual_network_name`, `name` |  |
| `azurerm_virtual_network_dns_servers` | `azurerm_virtual_network` w by `virtual_network_id` |  |  |
| `azurerm_virtual_network_peering` | `azurerm_virtual_network` w by `virtual_network_name` | `resource_group_name`, `virtual_network_name`, `name` |  |
| `azurerm_network_security_group` | `azurerm_network_security_group` w by `name` | `resource_group_name`, `name` |  |
| `azurerm_network_security_rule` | `azurerm_network_security_group` c by `network_security_group_name` | `resource_group_name`, `network_security_group_name`, `name` |  |
| `azurerm_route_table` | `azurerm_route_table` w by `name` | `resource_group_name`, `name` |  |
| `azurerm_route` | `azurerm_route_table` w by `route_table_name` | `resource_group_name`, `route_table_name`, `name` |  |
| `azurerm_subnet_network_security_group_association` | `azurerm_subnet` w by `subnet_id`; `azurerm_network_security_group` c by `network_security_group_id` |  |  |
| `azurerm_subnet_route_table_association` | `azurerm_subnet` w by `subnet_id`; `azurerm_route_table` c by `route_table_id` |  |  |
| `azurerm_subnet_nat_gateway_association` | `azurerm_subnet` w by `subnet_id`; `azurerm_nat_gateway` c by `nat_gateway_id` |  |  |
| `azurerm_nat_gateway` |  | `resource_group_name`, `name` |  |
| `azurerm_public_ip` |  | `resource_group_name`, `name` |  |
| `azurerm_network_interface` |  | `resource_group_name`, `name` |  |
| `azurerm_network_interface_security_group_association` | `azurerm_network_interface` w by `network_interface_id`; `azurerm_network_security_group` c by `network_security_group_id` |  |  |

## Storage

The name of a storage account is unique in all of Azure. A container names
its account by `storage_account_name` or by `storage_account_id`, one of the
two, and the other is empty. The account and the name are a place, in either
form. A container that is written by the name of its account and one that is
written by the ID do not meet: see
[What the rules do not say](#what-the-rules-do-not-say).

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `azurerm_storage_account` | `azurerm_storage_account` w by `name` | `name` | stores data |
| `azurerm_storage_container` | `azurerm_storage_account` c by `storage_account_name`; `azurerm_storage_account` c by `storage_account_id`; `azurerm_storage_container` w by `storage_account_name`, `name`; `azurerm_storage_container` w by `storage_account_id`, `name` |  | stores data |

## Role assignments

Azure has one assignment of a role to a principal at a scope, and refuses a
second. All three are IDs, and they are the natural key. `principal_id` is
the object ID of the principal, and never a name or an address. An assignment
that names its role by `role_definition_name` has no ID of the role in the
plan, and no natural key. The name of a role definition of one's own is
unique in the directory.

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `azurerm_role_assignment` |  | `scope`, `role_definition_id`, `principal_id` |  |
| `azurerm_role_definition` |  | `name` |  |

## Key Vault

The name of a vault is unique in all of Azure. A secret, a key, and a
certificate are calls of their own, and claim their vault in mode `c`. An
access policy is an entry of a list that the vault holds: the provider locks
the vault, reads the list, and writes it back. So the access policies of one
vault wait for each other, and they run beside its secrets. A certificate
makes a secret and a key of its own name, so it claims those two places as
well. The value of a secret is in no key.

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `azurerm_key_vault` |  | `name` | stores data |
| `azurerm_key_vault_access_policy` | `azurerm_key_vault` c by `key_vault_id`; `azurerm_key_vault_access_policy` w by `key_vault_id` |  |  |
| `azurerm_key_vault_secret` | `azurerm_key_vault` c by `key_vault_id` | `key_vault_id`, `name` | stores data |
| `azurerm_key_vault_key` | `azurerm_key_vault` c by `key_vault_id` | `key_vault_id`, `name` | stores data |
| `azurerm_key_vault_certificate` | `azurerm_key_vault` c by `key_vault_id`; `azurerm_key_vault_secret` w by `key_vault_id`, `name`; `azurerm_key_vault_key` w by `key_vault_id`, `name` | `key_vault_id`, `name` | stores data |

## DNS

A record set is resource group, zone, name, and type; the type is the
resource type. Record sets are calls of their own and claim their zone in
mode `c`. Azure compares the names without upper and lower case.

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `azurerm_dns_zone` | `azurerm_dns_zone` w by `name` | `resource_group_name`, `name` |  |
| `azurerm_dns_a_record` | `azurerm_dns_zone` c by `zone_name` | `resource_group_name`, `zone_name`, `name` |  |
| `azurerm_dns_aaaa_record` | `azurerm_dns_zone` c by `zone_name` | `resource_group_name`, `zone_name`, `name` |  |
| `azurerm_dns_caa_record` | `azurerm_dns_zone` c by `zone_name` | `resource_group_name`, `zone_name`, `name` |  |
| `azurerm_dns_cname_record` | `azurerm_dns_zone` c by `zone_name` | `resource_group_name`, `zone_name`, `name` |  |
| `azurerm_dns_mx_record` | `azurerm_dns_zone` c by `zone_name` | `resource_group_name`, `zone_name`, `name` |  |
| `azurerm_dns_ns_record` | `azurerm_dns_zone` c by `zone_name` | `resource_group_name`, `zone_name`, `name` |  |
| `azurerm_dns_ptr_record` | `azurerm_dns_zone` c by `zone_name` | `resource_group_name`, `zone_name`, `name` |  |
| `azurerm_dns_srv_record` | `azurerm_dns_zone` c by `zone_name` | `resource_group_name`, `zone_name`, `name` |  |
| `azurerm_dns_txt_record` | `azurerm_dns_zone` c by `zone_name` | `resource_group_name`, `zone_name`, `name` |  |

A private zone is another type with the same shape. A link to a virtual
network is a child of the zone; it refers to the network and is no part of
it.

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `azurerm_private_dns_zone` | `azurerm_private_dns_zone` w by `name` | `resource_group_name`, `name` |  |
| `azurerm_private_dns_a_record` | `azurerm_private_dns_zone` c by `zone_name` | `resource_group_name`, `zone_name`, `name` |  |
| `azurerm_private_dns_aaaa_record` | `azurerm_private_dns_zone` c by `zone_name` | `resource_group_name`, `zone_name`, `name` |  |
| `azurerm_private_dns_cname_record` | `azurerm_private_dns_zone` c by `zone_name` | `resource_group_name`, `zone_name`, `name` |  |
| `azurerm_private_dns_mx_record` | `azurerm_private_dns_zone` c by `zone_name` | `resource_group_name`, `zone_name`, `name` |  |
| `azurerm_private_dns_ptr_record` | `azurerm_private_dns_zone` c by `zone_name` | `resource_group_name`, `zone_name`, `name` |  |
| `azurerm_private_dns_srv_record` | `azurerm_private_dns_zone` c by `zone_name` | `resource_group_name`, `zone_name`, `name` |  |
| `azurerm_private_dns_txt_record` | `azurerm_private_dns_zone` c by `zone_name` | `resource_group_name`, `zone_name`, `name` |  |
| `azurerm_private_dns_zone_virtual_network_link` | `azurerm_private_dns_zone` c by `private_dns_zone_name` | `resource_group_name`, `private_dns_zone_name`, `name` |  |

## Databases

The name of a server is unique in all of Azure, for SQL and for PostgreSQL.
A database and a firewall rule of an SQL server are calls of their own. The
provider takes a lock on a PostgreSQL flexible server for every database,
firewall rule, and setting, so those claim their server in mode `w`, and two
of them on one server wait for each other.

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `azurerm_mssql_server` |  | `name` | stores data |
| `azurerm_mssql_database` | `azurerm_mssql_server` c by `server_id` | `server_id`, `name` | stores data |
| `azurerm_mssql_firewall_rule` | `azurerm_mssql_server` c by `server_id` | `server_id`, `name` |  |
| `azurerm_postgresql_flexible_server` |  | `name` | stores data |
| `azurerm_postgresql_flexible_server_database` | `azurerm_postgresql_flexible_server` w by `server_id` | `server_id`, `name` | stores data |
| `azurerm_postgresql_flexible_server_firewall_rule` | `azurerm_postgresql_flexible_server` w by `server_id` | `server_id`, `name` |  |
| `azurerm_postgresql_flexible_server_configuration` | `azurerm_postgresql_flexible_server` w by `server_id` | `server_id`, `name` |  |

## Kubernetes Service

A node pool claims its cluster in mode `w`: whether Azure runs two operations
on one cluster at a time was not established.

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `azurerm_kubernetes_cluster` |  | `resource_group_name`, `name` |  |
| `azurerm_kubernetes_cluster_node_pool` | `azurerm_kubernetes_cluster` w by `kubernetes_cluster_id` | `kubernetes_cluster_id`, `name` |  |

## Other types

The name of a container registry and of a web app is unique in all of Azure.
Nothing claims its resource group, and a web app does not claim its service
plan: a reference is found in the configuration (DESIGN.md 13.1).

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `azurerm_resource_group` |  | `name` |  |
| `azurerm_user_assigned_identity` |  | `resource_group_name`, `name` |  |
| `azurerm_container_registry` |  | `name` | stores data |
| `azurerm_service_plan` |  | `resource_group_name`, `name` |  |
| `azurerm_linux_web_app` |  | `name` |  |
| `azurerm_log_analytics_workspace` |  | `resource_group_name`, `name` | stores data |

## Import IDs

No rule here has an `import_id`. `tfbraid recover` imports an object of these
types by the `id` that the apply reported, and does not look for an object
whose creation was cut off ([A job that died](usage/troubleshooting.md#a-job-that-died)).
The provider documents the formats; none was tried with an import, and recover
takes an object that an import ID finds for the one that the job was creating.

## What is left out

A type that is not in a table above has no rule: its changes claim the object
by its `id` and nothing else. These are left out on purpose:

- **`azurerm_storage_blob`.** It names its container in two forms, and the
  plan of a new blob knows only the one that is written. A place of account,
  container, and name would have a part that the plan does not know, and
  every new blob would take the whole state. `storage_container_id` is in
  recent versions of the provider only.
- **`azurerm_storage_queue`, `azurerm_storage_share`, `azurerm_storage_table`,
  and the other types inside a storage account.** They are in the same change
  from the name of the account to its ID as the container, and were not
  read.
- **`azurerm_federated_identity_credential`.** It names its identity in two
  forms, like a blob its container.
- **`azurerm_windows_web_app`, `azurerm_linux_function_app`,
  `azurerm_windows_function_app`, and their slots.** They share the names of
  web apps, and a natural key is of one type. A new function app and a new
  web app of one name are not found.
- **`azurerm_nat_gateway_public_ip_association`,
  `azurerm_network_interface_application_security_group_association`, and the
  other types that attach one object to another.** Not read.
- **`azurerm_management_lock`, `azurerm_role_management_policy`,
  `azurerm_resource_group_policy_assignment`.** Not read.
- **`azurerm_mssql_elasticpool`, `azurerm_mssql_virtual_network_rule`, the
  types of MySQL and of Cosmos DB, `azurerm_linux_virtual_machine`,
  `azurerm_managed_disk`, and every type that is not named on this page.**
  Not read.

## What the rules do not say

- **One parent, written by name and by ID.** A route names its table by
  `route_table_name` and `azurerm_subnet_route_table_association` by
  `route_table_id`. Each meets a change of the table itself. They do not meet
  each other, which is right for these two; a rule cannot make them meet
  where it would be needed. A container by the name of its account and a
  container of the same name by the ID of that account have two keys, and
  Azure refuses the second create.
- **The network of a subnet that is named by its ID.** What attaches a
  security group to a subnet claims the subnet, and not the virtual network:
  a rule cannot take the ID of the network out of the ID of the subnet. It
  meets an update of the network through the subnets that the network lists,
  and the delete of a network that lists none is found only by the reference
  in the configuration.
- **A subnet in `subnet` of a network, and a subnet resource of the same
  name.** The two write one object. They wait for each other, because the
  subnet resource claims the network; nothing says that they are one object.
- **Security rules in `security_rule` of a group, and routes in `route` of a
  table.** A rule resource and the group wait for each other, and nothing
  more is known. Two security rules of one group with one priority do not
  collide; Azure refuses the second.
- **A role that is written by name.** `role_definition_name` is in no key,
  and an assignment that is written with it has no natural key before it
  exists. The same assignment written once by name and once by ID is not
  found; Azure refuses the second create.
- **A scope or a role that the state has in another writing.** The provider
  stores the ID of a role definition as Azure returns it. Upper and lower
  case are one here; any other difference gives two keys.
- **Two access policies for one principal in one vault.** All access policies
  of a vault wait for each other, which covers it. The `access_policy`
  blocks of the vault write the same list, and wait for them as well.
- **Upper case inside a service.** The names of secrets, keys, certificates,
  containers, databases, and node pools are compared as they are written.
- **The subscription.** See [IDs and names](#ids-and-names).
- **What refers to an object.** A network interface does not claim its
  subnet or its public IP address, a web app not its service plan, a link of
  a private zone not the virtual network. References are found in the
  configuration (DESIGN.md 13.1).
- **Ranges.** Two subnets with overlapping ranges do not collide; Azure
  refuses the second.
- **A name that Azure keeps after a delete.** A vault, a secret, or a key
  that is deleted softly holds its name. Nothing here knows of it.
- **Updates that cannot be undone**, such as more storage for a server or a
  newer version of a database or a cluster. No type has `one-way`.
- **A transaction that an older tfbraid reserved in strict mode.** Before
  these rules, a write of one of these types claimed the type as a whole
  (DESIGN.md 13.4). A write that is planned with the rules does not, and does
  not wait for that claim; it meets the claim on the object by its `id` as
  before.

## Changing a rule

A repository replaces the rule of a type as a whole in `.tfbraid/policy.yaml`:

```yaml
version: 1
rules:
  # For a provider before `storage_account_id`: the account by its name only.
  - type: azurerm_storage_container
    stores_data: true
    touches:
      - { attribute: storage_account_name, as: azurerm_storage_account, mode: c }
      - { attributes: [storage_account_name, name], as: azurerm_storage_container, mode: w }
  # Here the subnets of a virtual network are resources of their own, always.
  - type: azurerm_virtual_network
    natural_key: [resource_group_name, name]
    lower_case: true
    touches:
      - { attribute: name, as: azurerm_virtual_network, mode: w }
  # Give this type the default again: the object and nothing else.
  - type: azurerm_public_ip
```

A rule of your own for a type that others refer to has to repeat the entry
under the type's own name, and `lower_case`, or the children no longer meet
it. Do not name an attribute that can hold a secret or personal data, such as
`value` of a secret or `administrator_login`: what a rule names is in the
keys, and those are in reports and in the coordinator.

To change the built-in policy, edit `internal/verify/builtin.yaml` and run
`go test ./internal/verify`. The tests say what is missing: the row of this
page, the entry of the tables in `azure_test.go`, and a plan of the provider
for a new type, which
[internal/verify/testdata/azureplan](../internal/verify/testdata/azureplan/main.go)
writes.
