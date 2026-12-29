# Rules to keep

Part of [Using tfbraid](../usage.md). What every job and every person has to keep to.

- **Every apply goes through tfbraid.** A plain `terraform apply` from a branch
  does not see reservations and can undo the changes of others.
- **Land after every merge.** A transaction that is not landed blocks others.
  Land in a checkout of the base branch that has the merge, never in one of
  the pull request.
- **Apply before the merge.** A pull request that is merged is in its base
  branch, and nothing of it is left to apply: where the state then lacks
  what the base branch says, an apply of it is refused with
  `MERGED_NOT_APPLIED`.
- **Fetch the base branch before every plan and apply.** tfbraid plans on the
  commit that `-base` stands for in your clone and does not fetch. The GitHub
  Action does it for a base of the form `origin/main`, and for no other name.
- **Commit what the plan needs.** tfbraid plans commits, not the work tree:
  an uncommitted change of a tracked file is left out, with a warning.
- **Name what git ignores.** A file or directory that the plan needs and git
  does not track, such as `terraform.tfvars` or a built artifact, is given with
  `-input`, relative to the root module and once for each path:

  ```bash
  tfbraid plan -base origin/main -input terraform.tfvars -input build
  ```

  What every plan needs can be listed once, as `inputs` in
  `.tfbraid/config.yaml`; `-input` adds to that list. In a repository with
  several root modules, each of them needs what the list names. The GitHub
  Action takes the paths in its input `inputs`, one on each line.

  Give the same inputs to `plan` and `apply`; `land` needs none. A transaction
  records the paths of its inputs, not their content. `recover`, and an apply
  or a rollback that continues its transaction after `PARTIAL_APPLY`, use the recorded paths
  when you give no `-input`, and say so. If you give others, those are used,
  with a warning.

  tfbraid copies these files beside both the base and the head
  configuration. So a new value in such a file is never the change of a pull
  request: it shows as `pending` in the plan of a change that depends on it, and
  the digest of that plan changes with it. A path that leaves the root module,
  goes through a symbolic link, does not exist, or is tracked by git is refused.
  Single values can also come through the environment (`TF_VAR_...`).
- **Give the engine only these options through the environment:** `-var`,
  `-var-file`, `-parallelism`, `-lock-timeout`, `-input`, `-no-color`, and
  `-compact-warnings`. Terraform and OpenTofu add what `TF_CLI_ARGS` holds to
  every command, and what `TF_CLI_ARGS_plan`, `TF_CLI_ARGS_apply`,
  `TF_CLI_ARGS_state_push`, and the like hold to that command. tfbraid looks at
  all of these variables, also at one for a command that it does not run. If
  one holds another option, tfbraid stops before it runs the engine and names
  the variable and the option: take the option out, or unset the variable for
  the steps that run tfbraid.

  The other options would change what is planned and applied, or switch off a
  check of the shared state: `-target`, `-replace`, `-destroy`, `-refresh`,
  `-state`, and `-backend-config`, `-force` for a `state push`, and `-lock`,
  with which a push or an apply would write the shared state while someone
  else holds its lock.

  An engine takes an option only for the commands that have it, and stops with
  an error of its own at any other. `TF_CLI_ARGS` goes to every command, and
  the first one that tfbraid runs is `version`: of the options above, it has
  `-no-color` in every supported version and no other. So an option such as
  `-var-file` belongs in `TF_CLI_ARGS_plan`, and not in `TF_CLI_ARGS`.

  **Give `-var` and `-var-file` to `plan`, and to nothing else:**

  ```bash
  export TF_CLI_ARGS_plan='-var-file=envs/prod.tfvars'
  ```

  tfbraid passes these two on wherever it reads resources again, as `recover` and
  `reconcile` do and a plan that is made twice, so that it looks in the same region
  and account. An apply has the values in its plan.
  - A path is relative to the root module. The file is that of the commit, so it
    must be in the repository or an `-input`. A file that is only in your work tree
    is not found, unless you name it with an absolute path.
  - Take both out of `TF_CLI_ARGS_apply` and `TF_CLI_ARGS_import`. The same options
    there, in the same order, do no harm to the reading, but Terraform 1.6.6 and
    OpenTofu 1.6.3 refuse them beside a saved plan, so that no apply gets through.
    Others than for `plan` are refused by tfbraid before it reserves anything.
  - Put an option with a space or another special character into single quotes, as
    in `'-var=name=a b'`. tfbraid refuses a value that the versions of the engines
    read in different ways, such as one with a `;` outside of quotes, and one with a
    dash after a space, also in quotes.
  - Run `recover` and `reconcile` with the same `TF_CLI_ARGS_plan` as the apply. A
    secret is better in `TF_VAR_<name>`, which every command of the engine reads by
    itself.
- **Check out submodules, with their history.** A module in a submodule is
  planned at the commits that the base branch and the pull request record.
  tfbraid reads both from the checkout of the submodule, so run
  `git submodule update --init --recursive` and do not clone submodules
  shallowly. In GitHub Actions: `submodules: recursive` beside `fetch-depth: 0`.
- **Set up the filters of git where tfbraid runs.** Files are planned as a
  `git checkout` gives them: line endings are converted where `.gitattributes`
  asks for it, and the filters of your git configuration run. The attributes
  come from the commit, and the command of a filter from the git configuration
  only; give it as a program on the `PATH` or as an absolute path, not relative
  to the repository. A filter that fails stops the command, `required` or not,
  and it cannot ask for a password: set up a credential helper.
  - The approval of a plan covers what your filters made of the files. So plan
    and apply with the same git configuration, or the apply answers
    `PLAN_CHANGED`. It does so as well when a file that a filter makes, such as
    an encrypted one, was changed on the base branch since; the log then names
    the files. A change of a file in Git LFS or of one whose line endings are
    converted does not do that, but the setting does: `core.autocrlf` or
    `core.eol` that writes CR LF has to be the same for plan and apply.
  - A filter must not change the configuration itself (`.tf`, `.tofu`, the lock
    file) in more than its line endings: that is `UNSUPPORTED`. A variable file
    that a filter decrypts is fine, and the log names it.
- **Files in Git LFS.** tfbraid fetches their content for `plan`, `apply`,
  `rollback`, `recover`, and `reconcile`. The job needs `git lfs install` and
  credentials that can read from the LFS server; in GitHub Actions, those that
  `actions/checkout` leaves in the clone, with `contents: read`.
  The image of tfbraid has git and not Git LFS: add it to your own image with
  `apk add git-lfs` and `git lfs install --system`.
  - If a pointer is left, the command answers `UNSUPPORTED` and names the file,
    also for a file that the configuration does not read, because tfbraid cannot
    see what a provider opens. So do not set `GIT_LFS_SKIP_SMUDGE` for tfbraid.
    If the content cannot be fetched, the command ends with an error, and the
    log names the file and has what Git LFS said.
  - If a file or directory is one that Terraform never needs, such as videos, name
    it in `lfs: leave` of [the settings](settings.md#settings-in-the-repository) on the base
    branch. Its files in Git LFS are then not fetched, and a job that needs no
    others does not need Git LFS.
  - `.lfsconfig` of the repository is not read, because a pull request can
    change the server in it. If your LFS server is only named there, name it in
    the job: `git config lfs.url https://lfs.example.com/repository`.
  - "The content of a file of Git LFS is not what its pointer in the commit
    says": the copy in the clone was damaged or replaced. `git lfs fsck` finds
    it; a fresh clone has it right.
  - `land` and `reconcile` bring outputs up to date in your work tree, with its
    files as they are there. If a file of Git LFS is only a pointer in it, and
    `lfs: leave` does not name it, they leave the outputs as they are, because
    one could get a value made from the pointer. A note `NOT_SETTLED` says so,
    and the log names the file. Clone with the content for these two:
    `lfs: true` for `actions/checkout`, or `git lfs pull` before the command.
    For a file below `.terraform/modules`, run `git lfs install`, delete that
    directory, and run `init` again.
    What another filter makes is not checked there, so a file that is encrypted
    in git has to be decrypted in the work tree of these jobs, too.
- **Give a job only what the pull request may have.** Planning runs code
  from the pull request, and so does applying. Whatever the job holds, that
  code can take: the cloud credentials, a token, the files of the runner. So
  run plan with read-only cloud credentials and without a token that can
  write, and let a job that runs nothing of the pull request post the
  comment: the workflows under [GitHub Actions](github-actions.md#github-actions) do. A token
  with `pull-requests: write` in the job of a plan lets a thief write
  comments on pull requests, and approve them if the repository setting
  "Allow GitHub Actions to create and approve pull requests" is on: keep it
  off.
- **Pin what `init` fetches.** Commit `.terraform.lock.hcl`, and name modules
  by a commit or by an exact version of a registry, not by a branch or a
  range. The digest covers the versions of the providers and the modules that
  were downloaded, so a newer one after the approval is found: the apply ends
  with `PLAN_CHANGED`. But it is found after the plan of the apply, for which
  the newer provider was started, and an `external` program of the newer
  module ran, with the credentials of the apply. What the commit pins cannot
  move. Of a provider the digest has the version and not the content; the
  hashes of a committed lock file are what the engine checks.
- **Keep the names of a private workspace out of the repository.** tfbraid
  refuses a commit, with the result `unsupported`, whose root module has a
  file, a directory, or a link named `.terraform`, `terraform.tfstate`,
  `terraform.tfstate.backup`, `terraform.tfstate.d`,
  `.terraform.tfstate.lock.info`, `errored.tfstate`, or a name that begins
  with `tfbraid_override.`; a lock file `.terraform.lock.hcl` that is a link;
  and a root module whose directory, or one above it, is a link. It writes
  the state of its private workspace there, and a link would send that
  elsewhere. Most repositories ignore these names already. The finding names
  the file or the link as `cfg:file:<path>`, and the log of the run says what
  was found there: a file, a directory, or a link and where it points.
- **No backend in an override file.** A commit whose root module has
  `override.tf` or a file ending in `_override.tf` (or `.tofu`, `.tf.json`,
  `.tofu.json`) with a `backend`, `cloud`, or `state_store` block is refused
  as `unsupported`: tfbraid gives the private workspace its backend with an
  override file of its own, and yours would take it away. A backend block
  belongs in an ordinary file. The finding has the file as a key.
- **No change of the backend in a pull request.** A change that adds, removes,
  or changes a `backend`, `cloud`, or `state_store` block of the root module is
  refused as `unsupported`, with the file as a key. With OpenTofu that goes
  for the variables, locals, and files that such a block is made of; keep
  these simple, since tfbraid refuses what it cannot follow, such as a
  variable that is defined in a `.tf.json` or an override file, or
  `templatefile`. Moving the
  block to another file or formatting it is fine. How to change it:
  [Changing the backend](coordinator.md#changing-the-backend).
- **Name the directory of the root module itself.** tfbraid stops if a
  symbolic link of the repository is on the way to `-dir`
  (`working-directory` of the action), or if the directory is in a submodule:
  the commit that is checked out decides where these lead. Name the real
  directory, or clone the repository of the submodule by itself. In a work
  directory that is used again, as on a self-hosted runner, git leaves a
  submodule of an earlier checkout where it was; tfbraid says so and stops
  until you remove that directory and check out again. It also stops if git takes
  the directory, or one above it in the checkout, for a repository of its own,
  because it has files such as `HEAD` with `objects` or `refs`: tfbraid uses
  the repository that the checkout belongs to. If you set `GIT_DIR`, set
  `GIT_WORK_TREE` as well, both to absolute paths. The GitHub Action checks the
  same before it fetches. Links outside
  of the repository, as in the path of a home directory, are fine. In a
  workflow step, give the directory with `-dir` and not with the
  `working-directory` of the step, which resolves links before tfbraid starts.
- **Run tfbraid where the backend is that of the base branch.** tfbraid reads
  and writes the state through the backend that you initialized in the work
  tree. If the block there is not that of the commit `-base` (for `land`
  without `-base`: of the commit that is checked out), it ends with an error
  before it reads the state. `land -base` in a checkout with other files than
  those of that commit does not read the state: it lands, and says in a note
  that the outputs were not settled. If your job writes the backend into a file that
  git does not track, name that file with `-input` or in `inputs`; `land`
  takes it from what the transaction recorded. If your job fills a placeholder
  into a file that git does track, that does not work, because the block is
  then never that of a commit: leave the argument out of the block and give it
  with `init -backend-config`, or write the whole block into an untracked file.
- **Keep the arguments of init out of the pull request.** tfbraid does not see
  what `init -backend-config=...` was given, nor a variable of the backend
  that a job gives to OpenTofu, but for the content of a file of the repository that
  such an argument names. A job that gives values from its workflow
  chooses the state itself. A job that takes them from a file of the checkout
  lets the pull request choose: in a job for pull requests, take that file
  from the base branch, or write the values into the workflow or the backend
  block:

  ```bash
  git show origin/main:prod.s3.tfbackend > "$RUNNER_TEMP/prod.s3.tfbackend"
  ```

  ```bash
  terraform init -backend-config="$RUNNER_TEMP/prod.s3.tfbackend"
  ```

  The log has a warning where a pull request changes a file that looks like
  one, such as `*.tfbackend`.
- Set `TF_PLUGIN_CACHE_DIR`. tfbraid initializes two private copies for each
  plan, and without the cache each one downloads the providers. Make the
  cache anew in every job. A cache that jobs share
  on a runner that is kept between them is a place that code of an earlier
  job could have written: commit the lock file, against whose hashes the
  engine checks a cached provider, or do not share it.
  Nor may two jobs use one cache at the same time: Terraform does not promise
  that this works, and a job then fails with "text file busy" or with checksums
  that do not match. Within one command, tfbraid sees to it.
