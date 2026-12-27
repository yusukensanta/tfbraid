# ADR 0013: The coordinator in Azure Blob Storage speaks the REST API itself

Status: accepted

Built: `internal/coord/azblob`, tested with a stand-in in the tests and with
Azurite 3.38.0, the emulator of Microsoft. **Not tried on a real storage
account.** The pages of learn.microsoft.com could not be opened where this was
written. So every statement has a mark:

- **[R]** read at the source: the Azure SDK for Go (azblob 1.8.4, azidentity
  1.15.0), azure-cli, Azure/login, and the documentation of Azure and Entra as
  Microsoft keeps it on GitHub;
- **[E]** seen with Azurite;
- **[S]** known from summaries of a web search only;
- **[A]** assumed.

## Context

ADR 0006 wants a coordinator on any store with compare-and-swap, and ADR 0012
split the requests from the rest. Azure needs a third backend of
`internal/coord/object`. Issue 37 leaves open the address, the client, and what
Azure answers.

## Decision

**`net/http`, and no new module.** Built for linux/amd64 with `-trimpath
-ldflags '-s -w'` in December 2026. The first two lines are tfbraid before this
change and with a stub of a few lines that uses the same packages:

| Client | Binary | Modules in it | Packages |
|---|---|---|---|
| none | 21.28 MB | 39 | 402 |
| `net/http` and `encoding/xml` (chosen) | 21.28 MB | 39 | 402 |
| azidentity 1.15.0 for the tokens alone | 23.05 MB | 48 | 471 |
| azblob 1.8.4 and azidentity 1.15.0 | 26.45 MB | 58 | 537 |

The coordinator sends five kinds of requests, and a token is one or two more. The default
credentials of the SDK also start `az`, `azd`, and PowerShell where nothing
else is found [R].

**The address is `azblob://account/container/prefix`.** A container has its name
within its account only, so the account belongs to it. `azurerm://`, `abfss://`,
`https://`, and the like are refused with a message that has the right form, and
the address is not repeated: it can have a signature in it. So are `?`, `#`,
`@`, and a backslash in the prefix, and a part of it that is empty or ends with
a dot, which Azure advises against [R]. The prefix has at most 800 bytes and 50
parts: a name has at most 1,024 characters and 254 parts, or 63 with a
hierarchical namespace [R]. The public cloud only: another `AZURE_AUTHORITY_HOST` is an error.

**What Azure answers, and what follows:**

| Question | Answer | What tfbraid does |
|---|---|---|
| `If-Match` with another ETag | 412 `ConditionNotMet` [R, E] | the condition is false |
| `If-None-Match: *`, and the blob is there | 409 `BlobAlreadyExists` [E, S]. The reference is said to have 412 [S] | the condition is false, with either status and with `ConditionNotMet` |
| `If-None-Match: *` by an identity that may add blobs and not replace them, and the blob is there | 403 `UnauthorizedBlobOverwrite` [A]; the SDK has the code, and its tests expect it for writing blocks with a signature of that kind [R] | the condition is false. So a plan finds the key that another one has just made |
| `If-Match`, and there is no blob | 412 `ConditionNotMet` [E]; 404 `BlobNotFound` [A] | the condition is false |
| `If-Match` with the version that no blob has, for the check of the store | 412 [E] | it is `"0x8D0000000000001"`, in the form of a real ETag. Those are made from the time [A], and that is April 2013. A 400 for its form shows nothing of conditions, so opening fails |
| Somebody has a lease on the blob | 412 [R] `LeaseIdMissing` [E] | no false condition. Sent again like a failure that can pass, then an error. See below |
| 412 with another code, or with none | not known | an error, and not sent again |
| 409 with another code, as `BlobImmutableDueToPolicy` | [S] | the same error. S3 says 409 to a write that got in the way of another, so its rule would be wrong here |
| 408, 429, 5xx, a failure of the network | the SDK sends these again (of the 5xx: 500, 502, 503, 504) [R] | the same write with the same condition after 1, 2, 4, 8, 16, and 16 seconds, each shortened at random by up to half. No wait begins later than a minute after the first try, so one request takes 106 seconds at most |
| The answer to a write is lost | the repetition gets 409 or 412 [E] | `object` reads the object back and looks for its own ID |
| No such blob, no such container | 404 `BlobNotFound`, 404 `ContainerNotFound` [E] | only the first is a missing object. Any other 404 is an error: a mistyped name would read as a place where nothing was ever recorded |
| The ETag | is another one after every write [R], also of the same content [E] | the version. It comes from the answer that has the content. One that is empty, weak, or `*` is an error, and nothing is sent |
| Reading after a write, and listing | strongly consistent [R] | nothing |
| A listing | a page can be empty and have a `NextMarker` [S]; `startFrom` begins with that name itself [R, E], since version 2026-02-06 of the API [R] | goes on until there is no marker. A marker that comes again is an error |
| A hierarchical namespace | lists directories as well [A] | passes over them |
| Soft delete, versioning | what is replaced is kept [R], and listed only when asked for [R for soft delete, A for versions] | nothing. Both help to restore a registry that was deleted, and cost storage |
| A policy for immutable storage, a legal hold | blobs can be created and not replaced; with versioning they can be [R] | opening to write reads the properties of the container, before anything is written, and of the registry. It refuses either, also with versioning, and an answer that does not say. A policy that is set later is not seen before a write fails |
| The clock of this machine | nothing is known of a check for requests with a token | no date is sent, as the SDK sends none [R]. How long a token lasts is counted from when it was asked for |

**A lease on the registry.** tfbraid takes no leases. If somebody else has one,
such as a backup, nothing was stored, and the condition may still be true. Taken for a
false condition, it would make the renewal of a transaction's lease read and try
without end. So the write is sent again with the same condition, for 24 to 47
seconds in all. That is enough for the shorter ones of the leases with an end, which last 15 to
60 seconds [R]. Then it is an error that says that somebody holds a lease. What happens to an apply then:

- Before the engine has started, it ends with exit code 1, and no resource was
  changed.
- Afterwards, the resources are changed. It ends with exit code 4, "the
  transaction log could not be updated". The transaction stays `APPLYING` or
  `APPLIED` and keeps what it holds. Once its lease has run out and the one on the blob
  has ended, `recover` settles it; that was tried.
- Opening to write refuses a registry with a lease at once, before anything else
  happens.

**Credentials** are tokens of Microsoft Entra ID, by exactly one way. No other is
tried where it fails, because that would be somebody else:

1. `AZURE_TOKEN_CREDENTIALS=AzureCLICredential`: the login of `az`, as the SDK
   calls it [R]. Any other value is an error.
2. `AZURE_CLIENT_SECRET` or `AZURE_FEDERATED_TOKEN_FILE`, with
   `AZURE_TENANT_ID` and `AZURE_CLIENT_ID`. Both together are an error.
3. The token of the job from GitHub (`ACTIONS_ID_TOKEN_REQUEST_URL`), with the same two. GitHub
   sets it in every job with `id-token: write`, so what is named goes first. Each renewal
   asks for a new one.
4. Without a tenant, the managed identity of the machine, from the metadata
   service of a virtual machine. `AZURE_CLIENT_ID` chooses one that was assigned.

The log names the way and no value. A token is for the audience of the one
account, `https://<account>.blob.core.windows.net` [R]; Azurite refuses one that
is for another [E]. No redirect is followed.

Not taken: shared keys, connection strings, and signatures (SAS), which no role
limits; a certificate; the identities of App Service, Azure Arc, and Service
Fabric. `azure/login` leaves a login of `az`, or of PowerShell, and nothing else [R]. That login
has one token of GitHub, which ends during a long job [S]. tfbraid does not need it there.

**The login of az** is there for a person who has to `recover` or `land` from a
laptop. It is never taken by itself. `az` is started without a shell, by the path
that `PATH` gives, in its own directory, with a time limit, and without
extensions: those of the user, of the system, and of a developer are each switched off by a variable,
which goes before the settings of `az` [R]. Its output is repeated nowhere. `az` may not be
of the repository, and neither may anything in the directory with its settings, of which several
files say where it sends what it has, nor a link on the way there. With `plan -isolate` it is an error: `az` would run outside of
the isolation.

**An emulator** is named by `TFBRAID_AZBLOB_EMULATOR`, with https and an address of
loopback, no name. It gets a token that nobody signed, no real credentials
are looked for, and the log says it each time. It is a variable of the job, and nothing
in a repository can set it.

## Consequences

- The role that applies needs no right to delete, unlike with GCS. It
  can overwrite.
- Opening to write needs `containers/read` for the check of policies. A plan does
  not.
- `-isolate-credentials` is refused with this coordinator, as with GCS: the engine
  is given `AZURE_*` and `ARM_*` as they are.
- The cache for tokens is shared with GCS (`internal/coord/tokens`).

**What only a real account shows:** the status for `If-None-Match: *` where the blob
is there; that the version that no blob has gets 412 (with 400, nothing could be
opened to write); `If-Match` without a blob; the
status for a create by an identity that may only add; the audience of one account, by each way to a token; the roles and their conditions; the answer under a policy or a hold; how
Azure slows down many writes; accounts with a hierarchical namespace; real
credentials of every kind, and `az` itself.

Pages to compare this with:
[conditional headers](https://learn.microsoft.com/rest/api/storageservices/specifying-conditional-headers-for-blob-service-operations),
[Put Blob](https://learn.microsoft.com/rest/api/storageservices/put-blob),
[error codes](https://learn.microsoft.com/rest/api/storageservices/blob-service-error-codes),
[List Blobs](https://learn.microsoft.com/rest/api/storageservices/list-blobs),
[concurrency](https://learn.microsoft.com/azure/storage/blobs/concurrency-manage),
[immutable storage](https://learn.microsoft.com/azure/storage/blobs/immutable-storage-overview),
[rights by operation](https://learn.microsoft.com/rest/api/storageservices/authorize-with-azure-active-directory#permissions-for-calling-data-operations),
[resource IDs](https://learn.microsoft.com/azure/storage/blobs/authorize-access-azure-active-directory).
