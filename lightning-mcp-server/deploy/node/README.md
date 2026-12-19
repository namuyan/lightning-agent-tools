# lnd watchdog（同期停止の自動検知と復旧）

lnd が `synced_to_chain: false` のまま戻らない、または応答しない状態を2分ごとに確認し、条件を満たしたら診断情報を保存してから `systemctl --user restart lnd.service` を行う。結果は Telegram（`notify.yaml` の bot_token / chat_id）に送る。

## 再起動する条件

| 状態 | 動作 |
|---|---|
| `synced_to_chain: false` が 15分続き、lnd の高さが進んでいない（追いつき中ではない） | 再起動 |
| ユニットは動いているが `getinfo` が 10分応答しない | 再起動 |
| ウォレットがロックされている | 通知のみ（手で `lncli unlock`） |
| bitcoind が同期していない（IBD 中、headers > blocks） | 通知のみ（lnd を再起動しても直らない） |
| ユニットが停止・失敗している | 通知のみ（停止は人の判断、クラッシュは systemd の `Restart=` に任せる） |
| `/opt/lnops/control/MAINTENANCE` がある | 何もしない（計画停止） |

## 安全装置

- `lnd.conf` に `wallet-unlock-password-file` がなければ再起動しない（ロックされたまま戻るため）
- 再起動は 60分に1回まで、1日3回まで。超えたら通知のみ
- 再起動の前に診断情報（getinfo、bitcoind、ZMQ 設定、直近1時間のログ）を `~/.local/state/lnops-watchdog/diag-*.txt` に保存（最新20件）
- 最初は `DRY_RUN=1`（通知のみ）で入れる。数日様子を見てから `0` にする

## 導入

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

## 計画停止

保守で lnd を止めるときは、先に `touch /opt/lnops/control/MAINTENANCE`、終わったら削除する。collect の稼働率の計算からも除外される。
