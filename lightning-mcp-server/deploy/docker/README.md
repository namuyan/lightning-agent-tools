# lnops を Docker でまとめて動かす

systemd ユニット（`deploy/systemd/`）の代わりに、docker compose で lnops 一式を動かすための構成。LND・loopd・Alby Hub はこのスタックに含めない（ホスト上で今まで通り動かす）。

## 構成

| サービス | 常駐 | 内容 | 見える認証情報 |
|---|---|---|---|
| `collect` | ○ | LND を読んで ops.db に記録 | readonly.macaroon |
| `execute` | ○（15分ごとに `execute run`） | 提案の検証と実行 | 限定マカロン、Loop |
| `quotes` | ○（6時間ごとに `execute quotes`） | Loop の見積もりと実費の照合 | Loop のみ |
| `notify` | ○ | Telegram 通知と承認コマンド | 限定マカロン、Loop、notify.yaml |
| `feepolicy` | ○（01:00 / 09:00 / 17:00） | 承認された手数料の表から charge-lnd を実行（別イメージ `lnops-feepolicy:local`） | 限定マカロン |
| `mcp-remote` | ○（`remote` プロファイル） | Muse などクラウドのエージェント用のリモート MCP（HTTP、トークン認証、提案は全件承認制。手順は `../remote/README.md`） | なし（LND につながない）、トークン、ops.db は読み取りのみ |
| `mcp` | ×（`agent` プロファイル） | 手動の試験用の MCP サーバー（stdio） | readonly.macaroon、ops.db は読み取りのみ |

- ホスト側のユーザーは1つ（`/opt/lnops` の所有者）。全コンテナがこの UID で動く
- 権限の分離はマウントで行う。`mcp-remote`・`mcp` には実行用の鍵・`approvals/`・`guardrails.yaml` の書き込みを一切渡さない
- `network_mode: host` なので、LND は `localhost:10009`、loopd は `localhost:8081`（`.env` の `LOOP_REST_URL` で変更）のまま接続できる

## 初回セットアップ

```bash
cd lightning-mcp-server/deploy/docker
./setup-host.sh                 # /opt/lnops を作成し、設定と認証情報をコピー
cp .env.example .env            # LNOPS_UID / LNOPS_GID を `id -u` / `id -g` に合わせる
vi /opt/lnops/notify/notify.yaml
docker compose build
docker compose run --rm collect lnops collect --init-db
docker compose run --rm collect lnops collect --once=all   # 1回だけ収集して動作確認
```

## 起動・停止・状態

```bash
docker compose up -d            # 全部起動
docker compose ps               # 状態
docker compose logs -f          # 全部のログ
docker compose logs -f collect  # 1つだけ
docker compose restart notify   # 1つだけ再起動
docker compose down             # 全部停止
```

`mcp-remote` は `remote` プロファイルなので、`docker compose up -d` では起動も更新もされない。`docker compose --profile remote up -d mcp-remote` を別に実行する。

LND だけを止める保守のときは、先に `lnopsctl maintenance on`（終わったら `off`）。ホストの再起動では自動で置かれ、同期後に自動で外れる（[deploy/node](../node/README.md)「計画停止」）。

## 更新（git pull のあと）

```bash
git pull
cd lightning-mcp-server/deploy/docker
docker compose build
docker compose up -d
docker compose --profile remote up -d mcp-remote     # 使っている場合。これがないと古いイメージのまま
cp ../agent/AGENT.md /opt/lnops/agent/AGENT.md       # setup-host.sh は既存の AGENT.md を上書きしない
```

- `rebalance.macaroon` がまだないとき（循環リバランスを入れた版への最初の更新）：`docker compose up -d` の**前に** `./setup-host.sh`（既存の設定・認証情報はそのまま）。`deploy/node/` を入れているなら `../node/install.sh` も
- `rebalance.perms` が変わったとき（探査を入れた版への最初の更新など）：`rm /opt/lnops/secrets/rebalance/rebalance.macaroon && ./setup-host.sh && (cd ../node && ./install.sh)` で作り直す。古いままだと探査は送らずに中止する（リバランスには影響しない）
- `guardrails.yaml` に新しい項目を書くのは、更新した版が動いてから（古い版は知らない項目があると起動しない）。書いたら `docker compose restart collect mcp-remote`
- `executor.perms` が変わったとき：`/opt/lnops/secrets/executor/executor.macaroon` を消して `./setup-host.sh`。`deploy/node/` を入れているなら `../node/install.sh` も（自動の作り直しに使う写しを更新する）
- スキーマの変更は起動時に自動で入る
- `git pull` が以前の未追跡ファイルで止まったら、`deploy/docker/` の中の `.env` 以外の該当ファイルを消してから

## 人間の操作

```bash
docker compose exec execute lnops execute list                     # 承認待ち
docker compose exec execute lnops execute approve <id>
docker compose exec execute lnops execute reject <id> "理由"
touch /opt/lnops/control/HALT                                      # 自動実行を全停止（消すと再開）
docker compose exec notify lnops notify --config=/opt/lnops/notify/notify.yaml test   # 通知テスト
docker compose exec collect sqlite3 -readonly /opt/lnops/data/ops.db \
  "select * from channel_health order by rowid desc limit 10;"
```

## 手数料の表（charge-lnd）

仕様は Project の `impl/IMPL_17_FEE_POLICY.md`。表が承認されるまで `feepolicy` は何もしない。

表がある間、charge-lnd は全チャネル（A/B の A群と、`fee_ppm` の実験中のチャネルを除く）の outbound 手数料を書き換える。そのため個別の `fee_update` と `fee_ppm` の実験は却下される（1日のうちに表の値へ戻されるため）。特定のチャネルの手数料は表の `overrides` で変える。

初回の準備（限定マカロンに charge-lnd が使う読み取りの権限を足すため、作り直す）：

```bash
cd ~/lightning-agent-tools && git pull
rm /opt/lnops/secrets/executor/executor.macaroon
lightning-mcp-server/deploy/docker/setup-host.sh          # 新しい executor.perms で作り直す
lightning-mcp-server/deploy/node/install.sh               # creds-sync 用の executor.perms も更新
cd lightning-mcp-server/deploy/docker
docker compose build && docker compose up -d
```

最初の表を出す（Telegram に承認待ちが届く）：

```bash
cp ../fee_policy.example.json /opt/lnops/config/fee_policy.draft.json   # 値を編集する
docker compose exec execute lnops execute fee-policy propose /opt/lnops/config/fee_policy.draft.json
docker compose exec execute lnops execute run       # 15分待たずに承認待ちへ
```

確認・手動実行：

```bash
docker compose exec feepolicy lnops execute fee-policy show     # 表、各チャネルの帯と試算、前回の実行
docker compose exec feepolicy lnops execute fee-policy render   # 生成される charge.config
docker compose exec feepolicy lnops execute fee-policy run      # 今すぐ1回（dry-run 中は報告だけ）
docker compose logs --since 1h feepolicy
```

- 実行時刻は `.env` の `LNOPS_FEEPOLICY_AT=01:00,09:00,17:00`（変えたら `docker compose up -d`）
- HALT・MAINTENANCE・LND の同期停止のときは見送る。dry-run 中は `charge-lnd --dry-run`
- 変更したチャネルは ledger（`fpr-…`）と Telegram に出る。dry-run の報告は内容が変わったときだけ

## 循環リバランス

仕様は Project の `impl/IMPL_18_REBALANCE.md`。余っているチャネルから出て、足りないチャネルへ戻る支払いを自分宛てに行う。経路探し・分割・再試行は LND が行い、lnops は承認・上限・記録を受け持つ。外部のツールは使わない。

- 支払いができる専用のマカロン `/opt/lnops/secrets/rebalance/rebalance.macaroon`（権限は `rebalance.perms`）を使う。`setup-host.sh` が作り、`execute` と `notify`（Telegram での承認）だけにマウントする。LND の仕組みでは「自分宛てだけ」に絞れないので、扱いに注意する
- **止めたいとき**：このファイルを消す（ほかの機能は動き続け、リバランスだけ却下される）
- 提案・Loop と同じ dry-run に従う。dry-run の間は承認しても支払わない
- 1回の承認で最長5分（試行2分 ＋ 結果待ち3分）かかる。その間 Telegram のコマンドは待たされる（止めるときは `touch /opt/lnops/control/HALT`。すでに出た支払いは止まらない）
- 5分で結果が出なければ、上限の額を予算から差し引いたまま「結果待ち」にし、`collect` が15分ごとに確かめて実費に置き換える（`rebalance_result` の通知）

## dry-run から本番へ

二重に止めてある。両方を外したときだけ実際に LND が変更される。

1. `.env` の `LNOPS_FORCE_DRY_RUN=1` → `0` にして `docker compose up -d`
2. `/opt/lnops/config/guardrails.yaml` の `dry_run: true` → `false`

### 手数料の表（charge-lnd）だけ本番にする

提案・Loop は dry-run のまま、承認済みの表だけを実際に適用する。こちらも二重。

1. `.env` に `LNOPS_FEEPOLICY_FORCE_DRY_RUN=0` を足して `docker compose up -d`
2. `/opt/lnops/config/guardrails.yaml` に `fee_policy_dry_run: false` を足す（`dry_run: true` はそのまま）
3. 確認：`docker compose exec feepolicy lnops execute fee-policy run` → ログに `charge-lnd (dry_run=false)`、Telegram の `/status` に `fee_policy_dry_run=false`

戻すときはどちらか一方を元に戻す。

## 日誌

エージェントの実行ごとの記録。Telegram で `/diary`（最新の日）、`/diary 12-21`、`/diary 昨日`、`/diary list`（直近30日の一覧。実行がなかった日も出る）。サーバーから自動では送らない。

- 保存先は `/opt/lnops/agent/state/diary/`：`YYYY-MM-DD.md` と `index.md`（コンソールで `less` でも読める）、元データは `entries/*.json`。Markdown は毎回 `entries/` から作り直すので、手で直しても次の書き込みで戻る
- 本文はエージェント（`ops_end_run` の `diary_ja`）、「事実欄」はサーバーが ops.db から書く。`run_id` ごとに1件で、再送しても増えない
- エージェントが日誌を読み返すツールはない（kb の外に置いている）
- Loop の費用は `quotes` が6時間ごとに同期するので、流動性の操作だけは前回の実行の6時間前から載せる（同じ操作が2日続けて載ることがある）

## MCP サーバーの単体テスト

```bash
docker compose run --rm -T mcp <<'EOF'
{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/list"}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"ops_get_briefing","arguments":{"job":"daily"}}}
EOF
```

ヒアドキュメントだと入力がすぐ閉じて応答の前に終わることがある。そのときは `{ cat requests.jsonl; sleep 5; } | docker compose run --rm -T mcp` のように最後に待ちを入れる。

ジョブを変えるときは `docker compose run --rm -T mcp lnops serve --live=grpc --ops --profile=weekly`。

## 未対応

- アラートが出たら alert ジョブを起動する仕組み（クラウドのエージェントはこちらから起動できないので、アラートは Telegram で人が受ける）

## 注意

- `/opt/lnops/config/guardrails.yaml` を変えたら `docker compose restart collect mcp-remote`（この2つは起動時にしか読まない。execute・feepolicy は実行ごとに読む）
- `.env` を変えたら `docker compose up -d`（`restart` では環境変数とマウントが変わらない）
- LND・loopd の tls.cert やマカロンが変わったときは、`deploy/node/` の `creds-sync.sh` を入れていれば自動で `/opt/lnops/secrets/` に反映される。入れていなければ `/opt/lnops/secrets/*/tls.cert` を消して `./setup-host.sh` を再実行する
- `docker` グループに入っているユーザーは実質 root 権限を持つ。エージェントの実行環境をホストで動かす場合、そのユーザーを `docker` グループに入れないこと
