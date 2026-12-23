# The trial on real AWS

`e2e/aws.sh` runs the whole flow against an emulator in CI. This directory is
for running the same flow on a real AWS account, from GitHub Actions, without
any stored key: the job proves to AWS who it is with a token from GitHub
(OpenID Connect), and gets credentials that last an hour.

Use an account that holds nothing else. The roles below can only touch what is
named `tfbraid-trial-*`, but an account of its own is the limit that does not
depend on a policy being right.

## Names

| What | Name |
|---|---|
| Region | `ap-northeast-1` |
| CloudFormation stack | `tfbraid-trial` |
| Role for applies | `tfbraid-trial-apply` |
| Role for plans, read-only | `tfbraid-trial-plan` |
| Budget | `tfbraid-trial`, 5 USD a month |
| GitHub environment | `aws-trial` |
| Secret of the environment | `TFBRAID_TRIAL_AWS_ACCOUNT_ID` |
| Workflow | `trial-aws` (`.github/workflows/trial-aws.yml`) |
| Made by a run, removed at its end | buckets `tfbraid-trial-<run>-state` and `-log`; queues `tfbraid-trial-<run>-jobs`, `-mail`, `-dead`, `-slow`; topic `tfbraid-trial-<run>-fresh` |

`<run>` is the ID of the workflow run and its attempt, so two runs never share
a name.

## Set up, once

1. The environment in GitHub, with yourself as the reviewer who must approve
   each job, and `main` as the only branch that may use it. The roles trust the
   environment, not a branch, so these two settings are what keeps other
   branches and pull requests from using the roles.

   ```bash
   gh api -X PUT repos/yusukensanta/tfbraid/environments/aws-trial --input - <<'JSON'
   {
     "reviewers": [{ "type": "User", "id": 4034447 }],
     "deployment_branch_policy": { "protected_branches": false, "custom_branch_policies": true }
   }
   JSON
   ```

   ```bash
   gh api -X POST repos/yusukensanta/tfbraid/environments/aws-trial/deployment-branch-policies -f name=main -f type=branch
   ```

2. The subject of the token. Start the workflow with `do: subject`, approve it,
   and read `sub` in the summary of the run. It should be the default of the
   parameter `GitHubSubject` in `bootstrap.yaml`; if it differs, pass what was
   printed in the next step.

   ```bash
   gh workflow run trial-aws -R yusukensanta/tfbraid -f do=subject
   ```

3. The identity provider of GitHub in the AWS account. An account has one for
   all repositories that use it, so it is made once and on its own, not by the
   stack below. It costs nothing. See whether the account has it:

   ```bash
   aws iam list-open-id-connect-providers --query 'OpenIDConnectProviderList[?contains(Arn, `token.actions.githubusercontent.com`)].Arn' --output text
   ```

   If that prints nothing, make it:

   ```bash
   aws iam create-open-id-connect-provider --url https://token.actions.githubusercontent.com --client-id-list sts.amazonaws.com
   ```

   The provider alone lets nobody in. Who may take a role is in the trust
   policy of each role.

4. The stack, with the two roles and the budget alarm:

   ```bash
   aws cloudformation deploy --region ap-northeast-1 --stack-name tfbraid-trial \
     --template-file e2e/trial/bootstrap.yaml --capabilities CAPABILITY_NAMED_IAM \
     --parameter-overrides AlertEmail=<your address>
   ```

   Add `GitHubSubject=<what step 2 printed>` if it differed. Without
   `AlertEmail` there is no budget alarm.

5. The account ID, as a secret of the environment. An account ID is not a
   credential, but the log of a public repository shows the inputs of every
   step, and only a secret is masked there:

   ```bash
   gh secret set TFBRAID_TRIAL_AWS_ACCOUNT_ID -R yusukensanta/tfbraid --env aws-trial \
     --body "$(aws sts get-caller-identity --query Account --output text)"
   ```

## If the job cannot take the role

"The web identity token provided could not be validated" means that AWS could
not check the token against an identity provider of the account, before any
role or subject is looked at. See what the account has:

```bash
aws iam list-open-id-connect-providers
```

```bash
aws iam get-open-id-connect-provider --open-id-connect-provider-arn \
  "arn:aws:iam::$(aws sts get-caller-identity --query Account --output text):oidc-provider/token.actions.githubusercontent.com"
```

The provider must exist under exactly that name, and `ClientIDList` must hold
`sts.amazonaws.com`. "Request ARN is invalid" means that the secret with the
account ID is missing. "Not authorized to perform sts:AssumeRoleWithWebIdentity"
is the other failure: then the subject of the token is not the one the roles
trust; `do: subject` prints it.

## Run

```bash
gh workflow run trial-aws -R yusukensanta/tfbraid -f do=run -f engine=tofu
```

The job waits for your approval, runs for about ten minutes, and writes its
steps to the summary of the run. It removes what it made, also when it fails.
`do: sweep` removes whatever any earlier run left behind.

## Take it down

```bash
aws cloudformation delete-stack --region ap-northeast-1 --stack-name tfbraid-trial
```

The identity provider stays. Remove it only if nothing else in the account
uses it:

```bash
aws iam delete-open-id-connect-provider --open-id-connect-provider-arn \
  "arn:aws:iam::$(aws sts get-caller-identity --query Account --output text):oidc-provider/token.actions.githubusercontent.com"
```

## By hand

With credentials of the account in the environment, and the AWS CLI:

```bash
E2E_REAL_AWS=<account ID> e2e/aws.sh
```

The script refuses to run if the credentials belong to another account.
