# deploy/node：ノードの見張り役と管理コマンド

- `lnopsctl`：関連するサービスの一覧（`docker compose ps` のようなもの）、ログ、再起動
- `lnd-watchdog.sh`：lnd の同期停止の自動検知と復旧

## lnopsctl

システムのユニットとユーザーのユニット（`--user`）、タイマー、docker compose のサービス、charge-lnd の cron をまとめて表示する。どちらのスコープにあるかは自動で判断するので、`--user` を付け忘れることがない。

```bash
lnopsctl                       # 一覧（ユニット、タイマーの前回・次回、コンテナ、cron、lnd の同期）
lnopsctl logs lnd              # lnd のログ（journalctl --user -u lnd.service）
lnopsctl logs lnd -f           # 追いかけ表示
lnopsctl logs watchdog -f      # 見張り役
lnopsctl logs scb-check        # SCB の日次チェック
lnopsctl logs collect -f       # docker compose のサービス
lnopsctl restart notify        # 1つだけ再起動（lnd と bitcoind は yes の入力が必要）
lnopsctl maintenance on|off    # 計画停止の印（見張り役が動かず、稼働率からも除外）
```

表示する名前のパターンや docker compose の場所は `/opt/lnops/node/ctl.env` で変えられる（`UNIT_PATTERNS`、`COMPOSE_DIR`、`CRON_PATTERN`）。

## lnd watchdog（同期停止の自動検知と復旧）

lnd が `synced_to_chain: false` のまま戻らない、または応答しない状態を2分ごとに確認し、条件を満たしたら診断情報を保存してから `systemctl --user restart lnd.service` を行う。結果は Telegram（`notify.yaml` の bot_token / chat_id）に送る。

### 再起動する条件

| 状態 | 動作 |
|---|---|
| `synced_to_chain: false` が 15分続き、lnd の高さが進んでいない（追いつき中ではない） | 再起動 |
| ユニットは動いているが `getinfo` が 10分応答しない | 再起動 |
| ウォレットがロックされている | 通知のみ（手で `lncli unlock`） |
| bitcoind が同期していない（IBD 中、headers > blocks） | 通知のみ（lnd を再起動しても直らない） |
| ユニットが停止・失敗している | 通知のみ（停止は人の判断、クラッシュは systemd の `Restart=` に任せる） |
| `/opt/lnops/control/MAINTENANCE` がある | 何もしない（計画停止） |

### 安全装置

- `lnd.conf` に `wallet-unlock-password-file` がなければ再起動しない（ロックされたまま戻るため）
- 再起動は 60分に1回まで、1日3回まで。超えたら通知のみ
- 再起動の前に診断情報（getinfo、bitcoind、ZMQ 設定、直近1時間のログ）を `~/.local/state/lnops-watchdog/diag-*.txt` に保存（最新20件）
- 最初は `DRY_RUN=1`（通知のみ）で入れる。数日様子を見てから `0` にする

### 導入

```bash
cd ~/lightning-agent-tools/lightning-mcp-server/deploy/node
./install.sh
/opt/lnops/node/lnd-watchdog.sh status   # auto-unlock: yes になっているか
/opt/lnops/node/lnd-watchdog.sh test     # Telegram に届くか
./install.sh --enable
journalctl --user -u lnops-lnd-watchdog.service -f
```

`auto-unlock: NO` の場合は、先に lnd の自動アンロックを設定する（パスワードファイルを 0400 で置き、`lnd.conf` の `[Application Options]` に `wallet-unlock-password-file=` を書く）。

本番の再起動を有効にするとき：`/opt/lnops/node/watchdog.env` の `DRY_RUN=0`（次回の実行から反映）。

### 計画停止

保守で lnd を止めるときは、先に `touch /opt/lnops/control/MAINTENANCE`、終わったら削除する。collect の稼働率の計算からも除外される。
