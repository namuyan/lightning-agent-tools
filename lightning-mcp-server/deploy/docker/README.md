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
| `mcp` | ×（`agent` プロファイル） | エージェント用 MCP サーバー（stdio） | readonly.macaroon、ops.db は読み取りのみ |

- ホスト側のユーザーは1つ（`/opt/lnops` の所有者）。全コンテナがこの UID で動く
- 権限の分離はマウントで行う。`mcp` には実行用の鍵・`approvals/`・`guardrails.yaml` の書き込みを一切渡さない
- `network_mode: host` なので、LND は `localhost:10009`、loopd は `localhost:8081` のまま接続できる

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

LND を止める保守のときは、先に `touch /opt/lnops/control/MAINTENANCE` を置く（終わったら消す）。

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

## MCP サーバーの単体テスト

```bash
docker compose run --rm -T mcp <<'EOF'
{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/list"}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"ops_get_briefing","arguments":{"job":"daily"}}}
EOF
```

ジョブを変えるときは `docker compose run --rm -T mcp lnops serve --live=grpc --ops --profile=weekly`。

## 未対応（エージェントの実行環境が決まってから）

- エージェント本体（Muse の実行環境）のコンテナと、daily / weekly の定期起動
- `lnops-alert.path` の代わり（アラートが出たら alert ジョブを起動する仕組み）
- `rebalance_cmd` で使う外部リバランサー（rebalance-lnd など）はイメージに入っていない。Phase 2 でイメージに追加する

## 注意

- LND の tls.cert を作り直したら `/opt/lnops/secrets/*/tls.cert` を消して `./setup-host.sh` を再実行する
- `docker` グループに入っているユーザーは実質 root 権限を持つ。エージェントの実行環境をホストで動かす場合、そのユーザーを `docker` グループに入れないこと
