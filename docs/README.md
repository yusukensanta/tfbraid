# Documentation

| Document | What it is |
|---|---|
| [usage.md](usage.md) | How to use tfbraid: the life of a change, and the pages of [usage/](usage/) for the coordinator, what to do when something goes wrong, the GitHub Action, and the rest |
| [DESIGN.md](DESIGN.md) | The design and its reasons. Its first section says what is built |
| [policy-aws.md](policy-aws.md) | The rules that ship for the AWS provider: what a change of each resource type contends on, and how far it can be undone |
| [policy-gcp.md](policy-gcp.md) | The rules that ship for the Google provider, how far they were checked, and which types have none |
| [policy-azure.md](policy-azure.md) | The rules that ship for the Azure provider, how far they were checked, and which types have none |
| [adr/](adr/) | The decisions that shaped the design, one record each |
| [spec/](spec/) | The formats of the JSON report, of `tfbraid export`, and of `tfbraid show`, as schemas with examples |
| [validation/](validation/) | What was checked, how to repeat it, and what was not checked |
| [images/](images/) | The logo and the mark alone, for light and for dark ground. Two lanes are changes that run side by side; the trunk that they pass is the one state |
| [research.md](research.md) | Prior art, market notes, and research questions |

At the top of the repository: [README](../README.md), [ROADMAP](../ROADMAP.md)
for what comes next, and [CONTRIBUTING](../CONTRIBUTING.md) for how to work on
tfbraid.
