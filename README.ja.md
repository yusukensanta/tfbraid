<h1>
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/logo-dark.svg">
    <img src="docs/images/logo-light.svg" alt="tfbraid" width="341" height="90">
  </picture>
</h1>

[English](README.md) | 日本語

**たくさんのプルリクエストを、1つの Terraform state に、同時に適用する。**

tfbraid は、1つの Terraform / OpenTofu の state に対する変更を、並行して plan・apply
するツールです。同じインフラに多くのプルリクエストを出すチームや AI エージェントのために
作られています。

> この文書は [README.md](README.md) の日本語訳です。内容が食い違う場合は英語版が正です。
> 詳しい使い方などの他の文書は、英語のみです。

## 何が問題か

1つの state にはロックが1つしかありません。ある `apply` が動いている間、他のプルリクエストは
すべて待たされます。まったく関係のない変更でも同じです。よくある回避策には、それぞれ代償が
あります。

- **state を細かく分割する:** 手間が大きく、state をまたぐ依存関係が見えにくくなります。
- **apply を順番待ちにする:** 安全ですが遅くなります。互いに無関係な10件の変更も、1件ずつ
  順に実行されます。

## tfbraid がすること

tfbraid は、それぞれの変更が**何を書き換えるか**と、その plan が**何に依存したか**を調べます。
これを変更の「フットプリント(足跡)」と呼びます。

- フットプリントが重ならない2つの変更は、**同時に**適用されます。
- 重なる2つは同時には適用されません。片方が先に進み、もう片方は「待つ」か
  「plan し直す」よう伝えられます。
- 利用者が宣言するものはありません。フットプリントは `.tf` ファイルの差分と plan から
  求められます。

```mermaid
flowchart LR
    A[PR A: バケット] --> F{フットプリントは<br>重なるか?}
    B[PR B: DNS レコード] --> F
    C[PR C: 同じバケット] --> F
    F -- 重ならない --> P[A と B は<br>同時に適用される]
    F -- 重なる --> W[C は A を待ち、<br>plan し直す]
```

変更が待たされるときは、その理由と次にすべきこと(待つ、変更を分割する、plan し直す)が
レポートに書かれます。レポートは、プログラムやエージェントが処理できる JSON と、人が読む
テキストの両方で出力されます。コーディネーターが、それより前に再試行しても意味のない時刻を
把握している場合は、その時刻もレポートに含まれます。

## なぜ安全か

並行して動かすのが基本なので、安全を支える仕組みが重要です。

1. **apply の前に予約する。** 変更は、まず自分のフットプリントを予約します。予約中は、
   他の変更が同じものを書き換えることも、その変更が読んだものを変えることもできません。
2. **承認されたものだけを適用する。** plan にはダイジェスト(要約値)があります。apply は、
   plan が承認されたときと同じコミットの同じ内容である場合にだけ実行されます。
3. **専用の作業場所を使う。** それぞれの apply は state のコピーの上で動き、自分が変更した
   リソースだけを書き戻します。
4. **復旧と照合ができる。** すべての手順はジャーナル(記録)に残ります。`recover` は、途中で
   止まった apply が何をしたかを調べて state を最新にし、`reconcile` は実際のリソースとの
   食い違いを見つけて直します。

tfbraid は、手を加えていない `terraform` / `tofu` のバイナリをそのまま実行し、バックエンドと
state にも手を加えません。専用のサーバーも不要です。ジョブ同士は、すでにお使いの
オブジェクトストレージの中の決まった場所(プレフィックス)を通じて連携します。

## 試してみる

git と、Terraform または OpenTofu の 1.6 以降が必要です。

```bash
go install github.com/yusukensanta/tfbraid/cmd/tfbraid@latest
```

バイナリとコンテナイメージは
[リリースページ](https://github.com/yusukensanta/tfbraid/releases)にあります。

**1. plan する。** `init` 済みのルートモジュールで、変更をコミットしたブランチ上で実行します。
直前にベースブランチを取得しておきます。

```bash
git fetch origin main
```

```bash
tfbraid plan -base origin/main
```

このコマンドは何も変更しません。ブランチが何を変えるかを表示します。`-json` を付けると
フットプリントも出力されます。

**2. apply する。** 同じ state に apply するすべてのプロセスは、同じ「コーディネーター」を
使う必要があります。コーディネーターは予約を保存する場所です。まず試すだけなら、ローカルの
ファイルで足ります。

```bash
tfbraid apply -base origin/main -coordinator sqlite:/tmp/tfbraid.db -auto-approve
```

実際の運用では、`-coordinator s3://bucket/prefix` のように、オブジェクトストレージの
プレフィックスを指定します。このオプションを省くと、tfbraid はベースブランチの
`.tfbraid/config.yaml` から読むか、backend ブロックから導きます。

apply は自分のトランザクションの ID を表示します。このトランザクションは、変更が
「着地(land)」するまで予約を持ち続けます。

**3. land する。** ブランチをマージした後、ベースブランチをチェックアウトした場所で、
その ID を `<transaction ID>` の位置に指定して実行します。

```bash
tfbraid land <transaction ID> -base origin/main -coordinator sqlite:/tmp/tfbraid.db
```

ベースブランチにその変更が入っていることを確かめ、変更が予約していたものを解放します。

全体の流れと、問題が起きたときの対処は [docs/usage.md](docs/usage.md)(英語)にあります。

## GitHub Actions で使う

```yaml
- uses: yusukensanta/tfbraid@<リリースのコミット SHA(完全な形)>
  with:
    command: plan
```

このアクションは、プルリクエストごとに plan を実行し、結果をコメントとして投稿します。
GitHub 上で承認すると、承認された plan とまったく同じ内容の apply が始まります。
その実行の中で、続けてプルリクエストのマージと land まで行うこともできます。

plan はプルリクエストのコードを実行します。そのため、plan を行うジョブにはトークンを
持たせません。このジョブはレポートとコメントをファイルに書き出すだけで、コメントの投稿は、
プルリクエストのコードを一切実行しない別のワークフローが行います。
コピーして使えるワークフロー、それぞれが誰を信頼できるか、plan の承認が何を意味するかは
[docs/usage/github-actions.md](docs/usage/github-actions.md#github-actions)(英語)にあります。

## 現在できること

| | |
|---|---|
| **コマンド** | `plan`、`apply`、`land`、`status`、`show`、`recover`、`reconcile`、`rollback`、`export`、`mode` |
| **GitHub Action で使えるもの** | `show` と `mode` を除くすべて。`recover` は、1つのトランザクションの復旧だけを行う。`rollback` は、1つのトランザクションを対象に、その plan のダイジェストで承認されたものだけを実行する。`land` には、変更のプルリクエストか、rollback の ID を指定する。マージ済みの変更の rollback は、それを打ち消すコミット(revert コミット)がブランチにプッシュされている場合にだけ Action から land でき、そうでなければ手元のマシンで land する |
| **対応エンジン** | Terraform 1.6〜1.17、OpenTofu 1.6〜1.13。テストを実行しているのは、1.6 とそれぞれの最新3つのマイナーバージョン(Terraform 1.15〜1.17、OpenTofu 1.11〜1.13) |
| **コーディネーター** | S3。Google Cloud Storage と Azure Blob Storage はエミュレーターでのみ確認。Postgres は1台のマシン上の PostgreSQL 16 と 18 でのみ確認し、マネージドサービスでは未確認。1台のマシン用にローカルの SQLite ファイル |
| **テストした範囲** | 組み込みリソース、およびエミュレーターに対する AWS プロバイダー。基本の流れは、各エンジンで実際の AWS アカウントでも確認 |

1つのセキュリティグループに属する2つのルールのように、1つの実体に対する2つの変更が別々の
アドレスを持つ場合も、衝突です。tfbraid は
[AWS のリソース型ごとのルール](docs/policy-aws.md)(英語)と
[Google Cloud のリソース型ごとのルール](docs/policy-gcp.md)(英語)によって、どちらかが apply
される前にこの衝突を検出します。Google Cloud のルールはプロバイダーのソースをもとに書いたもので、
実際のプロジェクトでは確認していません。
[Azure のリソース型ごとのルール](docs/policy-azure.md)(英語)は、リリース版のプロバイダーが作った
plan で確認していますが、実際のサブスクリプションでは確認していません。

変更が、ルールのない型のリソースを書き換える場合、plan はそのことを、型の名前とともに
コメントと JSON レポート(`types_without_rule`)に示します。そのような型の実体について
tfbraid が知っているのは実体そのものだけで、それが何に属するかは分かりません。そのため、
この種の衝突は apply の前に見つからないことがあり、その結果を見つけるのは `reconcile`
です。これによってブロックされるものはありません。ルールの書き方は
[リソース型ごとのルール](docs/usage/resource-types.md)(英語)にあります。

tfbraid はまだ新しいツールです。まずは、壊れても直せる state で試してください。

## さらに読む

以下の文書は英語です。

- [docs/usage.md](docs/usage.md): 使い方、GitHub Action、問題が起きたときの対処
- [docs/DESIGN.md](docs/DESIGN.md): 設計。最初の節に、何が実装済みかが書かれています
- [ROADMAP.md](ROADMAP.md): 今後の予定
- [CONTRIBUTING.md](CONTRIBUTING.md) と [SECURITY.md](SECURITY.md)
- [docs/](docs/): その他すべて

## ライセンス

[MIT](LICENSE)
