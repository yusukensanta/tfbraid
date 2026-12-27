# ADR 0012: The coordinator in GCS speaks the JSON API itself

Status: accepted

Built: `internal/coord/gcs`, tested with a stand-in in the tests and with
fake-gcs-server 1.56.1. **Not tried on a real bucket.** "Not read at the source"
marks what is known from summaries of a web search of Google's documentation
only, because the pages could not be opened where this was written. The numbers
in brackets are the pages to compare it with, at the end.

## Context

ADR 0006 wants a coordinator on any store with compare-and-swap. Since the split
of the S3 coordinator, `internal/coord/object` has everything but the requests.
GCS needs three: read an object with its generation, store one under a
condition, and list. Issue 35 leaves open the client, the address, and what GCS
answers where S3 says 412 and 409.

## Decision

**`net/http`, and `golang.org/x/oauth2/google` for the credentials.** A small
caller of each library was added to tfbraid of December 2026 and built for
linux/amd64 with `-trimpath -ldflags '-s -w'`:

| Client | Binary | Modules in it | Packages |
|---|---|---|---|
| none | 20.8 MB | 37 | 389 |
| `net/http` and `golang.org/x/oauth2/google` v0.38.0 (chosen) | 21.2 MB | 39 | 400 |
| `net/http` and `cloud.google.com/go/auth` v0.24.8 | 32.3 MB | 58 | 602 |
| `cloud.google.com/go/storage` v1.72.0 | 52.7 MB | 79 | 867 |

Every module is one more to follow for known vulnerabilities. In exchange, the
repeats are ours. The library would repeat a conditional write as well (its
source: network errors, 408, 429, and 5xx), so the case of a lost answer is the
same with both, and `object` settles it.

**The address is `gcs://bucket/prefix`**, as Terraform calls its backend.
`gs://`, as gcloud writes it, is refused with a message that says so: with both,
one place would have two names.

**What GCS answers, and what follows:**

| Question | Answer | What tfbraid does |
|---|---|---|
| The condition | `ifGenerationMatch`: 0 only if there is no live object, a number only if that is the generation (from the API description that Google publishes with its Go modules). It fails with 412 (not read at the source [1]) | The generation is the version. It comes from the header `X-Goog-Generation` of the answer that has the content. A write without a condition has to say so: a version that is empty or 0 is an error, and nothing is sent |
| More than one write a second of one object | 429 (not read at the source [2]) | The same write is sent again after 1, 2, 4, 8, 16, and 16 seconds, each shortened at random by up to half. No wait begins later than a minute after the first try, so one request takes 106 seconds at most. This also meets the probe, which every opening to write sends twice. A 429 is never taken for a refused condition. Whether a refused write counts for the limit is not known |
| 408, 5xx, a failure of the network | may be sent again (not read at the source [3]) | The same. Nothing found says that such a write was not stored, so it counts as unknown, and the ID in the content tells |
| 409 | may be sent again after a look at the object (not read at the source [4]) | The same: the condition goes with it |
| Reading after a write, and listing | strongly consistent; an object that everybody may read can come from a cache (not read at the source [5]) | Objects are stored with `Cache-Control: no-store` |
| A bucket that does not exist | in the emulator the same 404 as for an object | Before a missing object is believed, one listing has to succeed. A mistyped bucket would read as a place where nothing was ever recorded, and a plan would go on |
| Listing from a key | `startOffset` has the key itself with it (API description) | `object` passes over it |
| The time of an object | `updated` changes with the metadata, too (API description) | `timeCreated` counts |
| Soft delete, versioning | conditions, reads, and listings are about live objects (API description). Soft delete is on by default for 7 days and keeps what is replaced, for which the bucket pays (not read at the source [6]) | Nothing. Both help to restore a registry that was deleted |
| Retention, holds | replacing gets 403 (not read at the source [4, 7]) | Opening to write reads the metadata of the registry and refuses if it names either. A retention that is set later is not seen before a write fails |
| Encryption | the default key of a bucket is used by the service agent of Google, without the client (not read at the source [8]) | Nothing. Keys that the client sends are not supported |

**Credentials** are the Application Default Credentials of the job. The variables
of the backend of Terraform (`GOOGLE_CREDENTIALS`, `GOOGLE_BACKEND_CREDENTIALS`,
`GOOGLE_OAUTH_ACCESS_TOKEN`) are not read. google-github-actions/auth writes its
file into the checkout, so one there is taken. One that git tracks, or that is
reached through a link that git tracks, is refused: a change could name a server
of its own for the exchange of the token of the job. The way to the file is
gone step by step, as the system goes it, so `link/../file` is where the link
leads. The same holds for the file of the login of gcloud below the home
directory.

The token is kept by tfbraid, not by the library, whose sources hold a lock and
the context that they were made with while they fetch one. It is renewed five
minutes before it ends, beside the requests, which go on with the old one. A
request that needs a new one waits no longer than its own context. A failure to
get one is tried again like any other, unless a server refused with a 4xx other
than 408 and 429, or the file with the token of the job cannot be read: the
library makes plain text of a cut connection, so what is not known counts as
something that passes. Tokens are fetched as long as the process runs, also
after an interrupt.

**HTTP/1.1 only.** The HTTP/2 of Go keeps its one connection after a request on
it has timed out. One that went silent would take every repetition for many
minutes. With HTTP/1.1 the connection is closed, and before another try the idle
ones are, too.

**An emulator** is named by `STORAGE_EMULATOR_HOST`, as for the libraries of
Google. It has to be on this machine, gets no credentials, and is named in the
log. Another address is an error, and is not ignored: otherwise one job would
have its log here and another there. It is a variable of the job, and nothing in
a repository can set it.

## Consequences

- The role that applies needs `storage.objects.delete`, because GCS asks for it
  where an object is replaced (not read at the source [9]). So that role can
  delete the log, which it cannot in S3.
- One state gets about one change of its registry a second at best. An apply
  makes several. More is a case for Postgres, as ADR 0006 says.
- `-isolate-credentials` is refused with this coordinator. It is for AWS, and the
  engine is given `GOOGLE_*` as it is.
- Azure Blob (issue 37) needs a third backend of `object`, with ETags as versions.
- What only a real bucket shows: the 429 and what counts for it, the 403 under
  retention, the answer for a missing object without the right to list, the
  roles with their conditions, a key of the bucket, and real credentials.

Pages: [1] [request preconditions](https://docs.cloud.google.com/storage/docs/request-preconditions),
[2] [quotas](https://docs.cloud.google.com/storage/quotas),
[3] [retry strategy](https://docs.cloud.google.com/storage/docs/retry-strategy),
[4] [status codes](https://docs.cloud.google.com/storage/docs/json_api/v1/status-codes),
[5] [consistency](https://docs.cloud.google.com/storage/docs/consistency),
[6] [soft delete](https://docs.cloud.google.com/storage/docs/soft-delete),
[7] [Bucket Lock](https://docs.cloud.google.com/storage/docs/bucket-lock),
[8] [customer-managed keys](https://docs.cloud.google.com/storage/docs/encryption/customer-managed-keys),
[9] [objects.insert](https://docs.cloud.google.com/storage/docs/json_api/v1/objects/insert).
