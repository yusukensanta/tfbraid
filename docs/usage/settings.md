# Settings in the repository

Part of [Using tfbraid](../usage.md). The file `.tfbraid/config.yaml`, and what wins over it.

Settings that every job shares go into `.tfbraid/config.yaml` at the top of the
repository. Every field is optional:

```yaml
version: 1
engine: tofu                                  # terraform | tofu | auto
coordinator: s3://my-bucket/tfbraid/v1/prod   # or gcs://…, azblob://…, postgres://…, sqlite:/path/to/log.db, or auto
allow_untested_engine: false
inputs:                                       # what -input names, for every plan
  - terraform.tfvars
keep_state: /mnt/encrypted/tfbraid            # what -keep-state names; not set: nothing is kept
mode: aggressive                              # or strict
lfs:
  leave: [docs/media, assets]                 # files of Git LFS there are not fetched
```

- `engine`: `terraform` or `tofu`, as found in `PATH`. `auto`, the default,
  takes `terraform` if it is installed, else `tofu`. If a file named
  `terraform-bin` or `tofu-bin` is beside the one that `PATH` gives, tfbraid
  runs that: it is the engine behind the wrapper script of
  `hashicorp/setup-terraform` and `opentofu/setup-opentofu`. The same holds for
  a name given with `-engine` or `TFBRAID_ENGINE`; a path is used as given.
- `coordinator`: as `-coordinator` takes it. `auto`, the default, is described
  above.
- `allow_untested_engine`: what `-allow-untested-engine` sets.
- `inputs`: files and directories that every plan needs and git does not
  track, as `-input` takes them: a list of paths relative to the root module.
  See [Name what git ignores](rules-to-keep.md#rules-to-keep).
- `keep_state`: a directory, as `-keep-state` of `apply`, `rollback`, and
  `reconcile -apply` takes it. If the changes are applied and the backend does not take the state, the
  state of the transaction is written there, for `tfbraid recover -state`. A
  relative path is a place in the root module, and so in the checkout: name
  a whole path outside of it, such as one on an encrypted volume. A place in
  the checkout that a symbolic link leads to is refused before anything is
  planned, since the link could be one of the pull request: the result is
  `unsupported`, exit code 5, the finding names the link as
  `cfg:file:<path>`, and the log says where it points. Without the
  field and the option nothing is kept. See
  [When the backend refuses the state](troubleshooting.md#when-the-backend-refuses-the-state).
- `lfs`: `leave` is a list of files and directories, relative to the top of the
  repository, without patterns. It says that **neither the configuration nor a
  provider reads them**. Files of Git LFS there are not fetched and
  stay pointers; submodules are part of the paths. If it is wrong, tfbraid
  refuses a pointer that the configuration reads with `file` or the like, but it
  cannot see one that a provider opens: that plan is made from the pointer. A
  tfbraid that does not know the field yet ends every command with
  `unknown field "lfs"`, so update all jobs before you merge it.
- `mode`: `strict` turns [strict mode](rollback-and-reconcile.md#strict-mode) on and keeps it on.
  `aggressive`, the default, leaves it to the coordinator: it does not turn off
  what tfbraid has switched on.
- `apply_on` exists with one value (`pr`). Its other value is refused as not
  built yet.
- `proxy`: `off`, the default, or `observe`, `observe-writes`, or `enforce`, which are
  experimental. See [Observing reads and guarding writes](proxy.md).

An unknown field or another `version` is an error with the number of the line;
the log of the run names the field.

**The file counts as it is on the base branch.** Plan and apply read it from
the commit `-base`, never from the pull request or the work tree, so a pull
request cannot change the checks that apply to itself. A change to the file
takes effect when it is merged. Rollback, land, recover, and
reconcile read it from their `-base`, which is `HEAD` unless you say otherwise.
Status, show, mode, and export read it from `HEAD`:
run them in a checkout of the base branch. One consequence: a pull request that
changes `coordinator` is applied with the old one, so land it with
`-coordinator` and the old value.

In a job of GitHub Actions for a pull request (`GITHUB_BASE_REF`, in a run for
`pull_request` or `pull_request_target`) the change is checked out, so `HEAD` is
no base there. Every command whose base is `HEAD` (status, show, export, mode, and
land, recover, rollback, and reconcile without `-base` or with `-base HEAD`) reads
the file from the base of the pull request, as `origin/` has it: the coordinator,
the mode, and every other setting are those of the base branch, as for plan and
apply. The job has to have fetched that branch, which the GitHub Action does before
each of these commands. Without it the command ends with an
error that says so, and does not read the file of the change. `tfbraid show` reads
`.tfbraid/policy.yaml`, by which it writes keys, from the same commit as the file.
`-coordinator` and `TFBRAID_COORDINATOR` win over the file as anywhere.

**In every other run `HEAD` is read, as before.** tfbraid knows a pull request by
`GITHUB_BASE_REF` alone, and GitHub sets that variable only in a run for `pull_request`
or `pull_request_target`. So a command whose base is `HEAD` reads the file of the
change wherever a job of another event checks the change out:

- a run for `merge_group`, whose checkout is the branch of the merge queue, with the
  change merged in;
- a run for `issue_comment` that checks out the head of the pull request;
- a run by hand (`workflow_dispatch`) on the branch of a pull request;
- another CI.

There, give `-base` and the base branch, such as `origin/main` after a fetch, to the
commands that take it: land, recover, rollback, and reconcile, for which the action has
the input `base`. Run status, show, export, and mode in a checkout of the base branch.
What is said here of the three events is from GitHub's documentation of the variable
and of the events; none of them was tried with tfbraid.

**A root module in a checkout of another repository.** Where `-dir`, or
`working-directory` of the action, is in a clone of another repository than the one of
the pull request, the name is still that of the pull request: the file is read from
`origin/` and the name of the base branch of the pull request, in that clone. If that
clone has a branch of the name, as where both repositories call it `main`, its file
is read. If it has none, the command ends with the error that says to fetch the branch,
and the action fails the step when it has tried that fetch. Then give `-base` and a
branch of that clone, such as `origin/main`, to the commands that take it. Status, show,
export, and mode take none: run them in a job of another event, or, in a step that
starts tfbraid itself, without the variable, as `env -u GITHUB_BASE_REF tfbraid status`,
which reads what is checked out there.

Only the name `HEAD` is replaced so, given or not. Every other value of `-base` is what
the command was told, and the file is read from that commit: a branch, the ID of a
commit, and also `@` or `HEAD~0`, which name the commit that is checked out.

Only the settings move. What the command compares or applies is still its base:

- `plan -base HEAD` and `apply -base HEAD` in such a job plan against `HEAD` and take the
  file from the base of the pull request.
- Reconcile and rollback without `-base` compare and apply `HEAD`, the change, with the
  settings of the base of the pull request. Give them `-base` and the base branch, such
  as `origin/main`, or run them in a checkout of the base branch.
- The rules of `.tfbraid/policy.yaml` belong to the plan: plan, apply, rollback, and
  reconcile read them from the commit that they plan against, and recover from the base
  commit that the transaction recorded. With `-base` and the base branch, that commit
  and the commit of the file are the same.

One thing of a derived coordinator is read from the checkout, in every job: the
workspace that is selected, which is `TF_WORKSPACE` or else the file
`.terraform/environment` that the engine wrote. A command that derives the coordinator
refuses a root module whose checked-out commit has an entry `.terraform`: see
[Workspaces](coordinator.md#workspaces-and-one-coordinator-for-each-state).

**Settings of AWS in the repository count as the base branch has them, too.** They say
with which account tfbraid reads a coordinator in S3 and the engine a state there, and they
can name a program that gives the credentials (`credential_process`). So every command
stops, before it opens the coordinator or runs an engine, if a file that
`AWS_CONFIG_FILE` or `AWS_SHARED_CREDENTIALS_FILE` leads to is one of the repository
and is not the same in the base. The same goes for `~/.aws/config` and
`~/.aws/credentials` where the home directory is in the repository. The log names the
file and what leads to it. plan, apply, rollback and reconcile answer with a report:
`blocked`, exit code 3, with the finding `SETTINGS_IN_REPOSITORY`, the file as its key,
and the next action `ask_human`. The other commands end with an error, exit code 1.

The base is the commit of `-base`, the one that the file is read from. A command that has none (status, show, export, mode),
or was given none or `HEAD` (land, recover, rollback, reconcile), takes the base of the
pull request where GitHub Actions names one (`GITHUB_BASE_REF`, in
a run for `pull_request` or `pull_request_target`, as `origin/` has it), and otherwise
what is checked out: then only what is not committed differs. So in every other job that
checks out a change (a run for a comment or by hand, another CI), give `-base` to the
commands that take it, and run status, show, export and mode in a checkout of the base
branch.

A file that is the same in the base can still name a program, and the program, or a file
that it reads, can be of the change. So where another commit than the base is checked
out, a file that the repository tracks and that names a program is refused whatever the
base has. In plan, apply and rollback this goes for a file that the backend names, too.
(That such a file is as the base has it is part of the comparison of the backend, which
is older; a root module that a change adds brings its own.)

**So do the files that these settings name in turn.** They are the token that
`AWS_WEB_IDENTITY_TOKEN_FILE`, `AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE`, or a setting
`web_identity_token_file` names, the certificates of `AWS_CA_BUNDLE` or `ca_bundle`, and,
in a checkout of the base, the files that the command of a `credential_process` names by
a path: the program, where it is not one that is looked for in `PATH`, and the arguments
that have the form of a path (for a checkout of another commit, see below). tfbraid
reads the files with settings for these wherever they are, also one that a
step of the job wrote and one of the home directory. A value is taken as the AWS SDK
reads it that tfbraid is built with: without a pair of quotes around it, without a
comment that begins with ` #` or ` ;`, and with the lines that go on below it, which
begin with a blank. It is taken as a reader of single lines has it as well, since an
engine has an SDK of its own. A path that is not whole is taken as
its readers take it: from the root module, where the engine runs, and from the directory
that tfbraid runs in. Each of these files that the repository has, has to be the same in
the base, and a link on the way to it as well; the log names the file and the variable
or the setting that leads to it, and the answer is the same finding or error. A file that git does not track and a file outside of
the checkout are taken as they are, by a whole path or by another one. This goes for
what a file names that the backend names, too (`shared_config_files`,
`shared_credentials_files`, and any other argument that names a file), wherever that
file is: in the repository, or outside of it where a step of the job wrote it. Every
command reads the block of the root module as the checkout has it, and what `init`
recorded in `.terraform`, which has the arguments that `-backend-config` gave; plan,
apply and rollback read the block as the base has it as well, in a root module that
the base has. A file that is named and is not there names nothing. A block that cannot
be read names nothing in the commands that do not plan; those that plan refuse it. An `endpoint_url` names a server and no file, and is part of
the file that it is written in.

**The command of a `credential_process` is not compared while the files of the checkout
can be of a change.** That is while another commit than the base is checked out, and
also while the base is checked out and a file that git tracks is not as the commit has
it: changed in the work tree, staged, or brought by a merge that is not committed. A
file that git does not track, as one that a step of the job wrote, does not count for
this. A program of the repository can read other files of it, so that the program is
as the base has it says little. Such a command passes only if it is a program outside
of the checkout with plain arguments that name nothing in the checkout:

```ini
credential_process = aws-vault exec prod --json
credential_process = /usr/local/bin/creds --profile x
credential_process = "/opt/tools/credentials.sh" name "a value with blanks"
```

It is refused, with the same finding or error, in these cases. They are asked in this
order, and the log says which one it was:

- **It has a sign that a shell reads in its own way**, or that makes a word stand for
  other words: any of `` $ ` ; | & < > * ? [ ] { } # ! ``, a line break, and on Linux
  and macOS `( ) ~ \`, on Windows `% ^` and, outside of double quotes, `( )`. This
  holds between quotes, too. So `$GITHUB_WORKSPACE/ci/creds.sh`, `creds 2>/dev/null`,
  `creds | jq .`, and a comment behind the command are refused. A quote that is not
  closed is refused as well.
- **A word of it names something in the checkout**: a file or a directory of the
  repository, or anything else that lies in the checkout, also a file that git does not
  track, and also by a link. A word is looked at as it is written, as what follows a `=`
  in it (`--config=ci/helper.json`, `NAME=value`), and, for a variable in front of the
  program (`NAME=value`, `NAME+=value`), as each part of a list (`PATH=/usr/bin:ci`). A
  word without a directory is looked for in the root module and in the directory that
  tfbraid runs in, so `sh creds.sh` and `go run ./ci/creds` are refused where these are
  in the checkout. Every such word is looked for in the directories of `PATH` as well,
  and on Windows with the endings of `PATHEXT`: with a directory of the checkout in
  `PATH`, a name that is a file there is refused wherever it stands in the command. The
  finding has the file or the directory as its key.

  One kind of word is refused for less: an argument that is a name alone, with no `/`
  and no `=` in it, and that is not the program. It is refused where it is the name of
  a file there, or of a link to one, and not where it is the name of a directory. So
  `aws-vault exec prod --json` passes beside a directory `prod`, and is refused beside
  a file `prod`. Written as a path or behind a `=`, the directory is refused:
  `tool ./prod`, `tool prod/`, `tool --env=prod`, and `.` and `..`.
- **A word of it is the name of a program that takes what it runs from elsewhere.** The
  name counts without its directory, without an ending such as `.exe`, `-dbg`, or
  `.distrib`, and without a version (`python3.12`, `bash-5.2`, `node-18`). There are
  three kinds, each a list in `internal/tx/awscommand.go`, and the log says which kind
  a word was taken for:
  - *a shell or an interpreter* (`sh`, `bash`, `zsh`, `python`, `node`, `perl`, `ruby`,
    `pwsh`, `osascript`, `busybox`, and others): refused wherever it is a word of the
    command, also behind a `=` (`--shell=/bin/bash`). `python3 -m pkg` and
    `sh -c '...'` name no file, and run files of the directory that they run in;
  - *a tool that builds or runs a project* (`make`, `go`, `npm`, `git`, `docker`,
    `terraform`, `tofu`, `kubectl`, `nix-shell`, `pytest`, and others): refused as the
    program of the command, and as the word behind a word `--`;
  - *a program that runs the command behind it* (`env`, `exec`, `timeout`, `sudo`,
    `xargs`, `chronic`, `nice`, and others): refused in the same two places.

  A tool or a wrapper passes as any other argument, because profiles, roles, and
  sessions have such names: `aws-vault exec terraform --json`,
  `granted credential-process --profile go`, and `--session-name make` pass, and
  `aws-vault exec prod -- terraform output` is refused. A word with a colon that is not
  the one of a drive, as an ARN, a URL, or `op://vault/item`, is the name of no program.
  If a program of yours has a name of these lists, name it by its whole path under
  another name, or call it from a script outside of the checkout.

**What tfbraid does not follow, and what it does not check.** Read this before you rely
on the check:

- It does not follow what a program outside of the checkout does. A program on `PATH`
  or under a whole path can read files of the directory that it runs in, take a file
  from an argument that is written in a way of its own (`-fci/Makefile`, a list with
  commas), or start another program. tfbraid reads the command, and not the program.
- The lists of names are lists. A program that is on none passes, and so does a tool
  or a wrapper behind a program that is on none: `some-wrapper terraform output`
  passes. A bare argument that is the name of a directory passes whatever the program
  does with it: `-C prod`, `--dir prod`, and a tool that is not on the lists and runs
  a directory by its name.
- The words of a command are tried in two directories: the root module of the checkout,
  where the engine runs that reads the shared state, and the directory that tfbraid
  runs in. The engines that plan and apply a change run
  in a private workspace, which is a copy of a commit in another directory. A word that
  is not a whole path names a file of that copy there, which is of the commit that is
  planned or applied.
- Without a git repository nothing of this section is checked, since there is no base
  and no change. Without git on the machine, `status`, `show`, `export`, and `mode`
  check nothing of it either; the other commands end with an error.
- A file with settings is read for three settings: `web_identity_token_file`,
  `ca_bundle`, and `credential_process`, in every profile, whichever profile is used.
  A setting that names a server (`endpoint_url`, the sections `services`,
  `ec2_metadata_service_endpoint`, `sso_start_url`) and the caches below `~/.aws`
  (`sso`, `login`) are covered only where the file is one that git tracks: then it is
  compared with the base as a whole. In a file that the job wrote they are the job's.

Where that is not enough, get the credentials in a step before tfbraid, or run tfbraid
in a checkout of the base.

What to do:

- **A pull request that changes such a file** is not planned or applied from a checkout of
  itself, which is what the examples under [GitHub Actions](github-actions.md#github-actions) check out.
  Change the file in a pull request of its own and merge that without tfbraid. Or run
  tfbraid in a checkout of the base branch and give plan and apply the change with
  `-head`: then the file of the base branch is the one that is used.
- **A job whose `credential_process` names a program of the checkout, or is written for
  a shell**, is refused while a change is checked out. Put what the command does into a
  program outside of the checkout, such as a script that a step of the job writes to
  `$RUNNER_TEMP` or one that the image of the runner has, and name it by its whole path
  with plain arguments. Or get the credentials in a step before tfbraid
  (`aws-actions/configure-aws-credentials`), which needs no `credential_process`. Or
  run tfbraid in a checkout of the base branch and give plan and apply the change with
  `-head`.
- **A branch from before the base branch changed the file** is refused where the job
  checks out the branch itself, as the examples do for an apply. Bring the branch up to
  date.
- Or have a step of the job write the settings to a file that git does not track. Such a
  file is not of the repository, wherever it lies, and nothing is asked of it.

A link of the repository on the way to the file has to be the same link in the base. One
that leads out of the repository, a file of a submodule, and a file of another
repository that lies in the checkout are refused always, since no commit of the
repository has what they say. A file that a repository around the checkout has, as a
`~/.aws/config` that is kept in git with other files of a home directory, is not looked
at: no change of this repository alters it. Nor is anything looked at where git is not
installed, and the commands that need it fail by themselves. With
[`-isolate`](isolation.md#running-the-engine-apart) the rule is stricter, and covers the settings of
other tools as well.

What wins: an option, then `TFBRAID_ENGINE` and `TFBRAID_COORDINATOR`, then the
file, then the default. `auto` can be given at every level. `-input` does not
replace `inputs` of the file: it adds to it. `-keep-state` wins over
`keep_state`, and no variable names that place. The GitHub Action follows the same
order: its inputs are options.
