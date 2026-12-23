# deploy/node：ノードの見張り役と管理コマンド

- `lnopsctl`：関連するサービスの一覧（`docker compose ps` のようなもの）、ログ、再起動
- `lnd-watchdog.sh`：lnd の同期停止の自動検知と復旧
- `creds-sync.sh`：認証情報（tls.cert・マカロン）の自動同期と、tls.cert の期限前の自動更新
- `loop-backup.sh`：loopd の DB（スワップ中の返金に必要）を別ディスクへ世代つきで保存

## lnopsctl

システムのユニットとユーザーのユニット（`--user`）、タイマー、docker のコンテナ（compose 以外も）、charge-lnd の cron をまとめて表示する。どちらのスコープにあるかは自動で判断するので、`--user` を付け忘れることがない。

```bash
lnopsctl                       # 一覧（ユニット・コンテナのメモリ、タイマーの前回・次回、cron、ホストのメモリ、lnd の同期）
lnopsctl logs lnd              # lnd のログ（journalctl --user -u lnd.service）
lnopsctl logs lnd -f           # 追いかけ表示
lnopsctl logs watchdog -f      # 見張り役
lnopsctl logs scb-check        # SCB の日次チェック
lnopsctl logs collect -f       # コンテナ（compose のサービス名かコンテナ名）
lnopsctl restart notify        # 1つだけ再起動（lnd と bitcoind は yes の入力が必要）
lnopsctl maintenance on|off    # 計画停止の印（見張り役が動かず、稼働率からも除外）
```

表示するユニットの名前のパターンは `/opt/lnops/node/ctl.env` で変えられる（`UNIT_PATTERNS`、`CRON_PATTERN`）。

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
| `/opt/lnops/control/MAINTENANCE` がある | 何もしない（計画停止）。再起動のときに自動で置かれたものは、同期を確認して外す |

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

**ホストの再起動・シャットダウンでは自動**（`lnops-maintenance.service`、`./install.sh --enable` で有効になる）。`sudo reboot` するだけでよい。

1. 停止するとき、lnd より先に `MAINTENANCE` を置く（中身は `auto-shutdown <時刻>`）
2. 起動後、見張り役（起動5分後から2分ごと）が `synced_to_chain: true` を確認したら外し、Telegram に知らせる
3. 見張り役が確認を始めてから `AUTO_MAINT_MINUTES`（既定 30分）たっても同期しなければ、外して警告する。通常の監視に戻るので、印が残って監視が止まったままにはならない

- 手で置いた印（`lnopsctl maintenance on` や `touch`）には触らない。再起動しても残るので、手で外す
- 停電や強制的な電源断では置かれない（計画外の停止として扱う）
- ホストを動かしたまま lnd だけを止める保守では、`lnopsctl maintenance on`、終わったら `lnopsctl maintenance off`

印がある間は collect の稼働率の計算からも除外される。


## 認証情報の自動同期と tls.cert の自動更新（creds-sync.sh）

目的：**人が気づかないうちに、Docker 側の認証情報が古くなって数日止まる**ことをなくす。普段の作業で人の手は要らない。

| いつ | 何をするか |
|---|---|
| `~/.lnd/tls.cert`、`readonly.macaroon`、`~/.loop/mainnet/tls.cert`、`loop.macaroon` が変わったとき（`lnops-creds.path`） | `/opt/lnops/secrets/` の該当ファイルを置き換え（0600、古いものは `~/.local/state/lnops-creds/old/` に10件）、それを使うコンテナだけ再起動し、Telegram で知らせる |
| lnd が `executor.macaroon` を受け付けなくなったとき（マカロンの鍵が作り直された） | 同じ権限（`docker/executor.perms`）で作り直して置き換え、`execute`・`notify` を再起動。`rebalance.macaroon` も同じ（`docker/rebalance.perms`） |
| 毎日 04:40（`lnops-creds-check.timer`） | 上の同期 ＋ **コンテナが使うファイルで実際に lnd・loopd を呼んで通るか試す** ＋ 期限の確認 ＋ Loop DB のバックアップの古さの確認。結果を `OK: ...` か `PROBLEM: ...` で毎日1通送る |
| tls.cert の期限が 21日以内になったとき | 自動で作り直す（下記） |

毎日の OK が届かないこと自体も異常のしるしになる（SCB の OK と同じ考え方）。

### tls.cert の自動更新の流れ（lnd）

1. 前提を確認：`wallet-unlock-password-file` がある、`tls.key` がある、lnd が同期済み、`MAINTENANCE` が置かれていない（人の保守中なら翌日に回す）
2. `MAINTENANCE` を置く（見張り役・通知・稼働率の計算から外れる）
3. `tls.cert`・`tls.key` を退避して lnd を再起動 → lnd が新しい組を作る
4. 新しい証明書で応答し、`synced_to_chain: true` になるまで最大20分待つ
5. 成功：loopd と `LND_DEPENDENT_UNITS` を再起動、secrets を同期、コンテナを再起動、`MAINTENANCE` を外して通知
6. 失敗：**古い組（まだ有効）を戻して lnd を再起動**し、通知。翌日に再挑戦。21日の猶予があるので、毎日失敗しても期限までに人が対処できる

loopd も同じ流れ（loopd の再起動だけで済む）。手で今すぐ更新するときは `creds-sync.sh renew lnd` / `renew loop`。

### 導入

```bash
cd ~/lightning-agent-tools/lightning-mcp-server/deploy/node
./install.sh                                  # ファイルとユニットを配置（有効化はしない）
vi /opt/lnops/node/creds.env                  # LND_DEPENDENT_UNITS を確認（下記）
/opt/lnops/node/creds-sync.sh status          # 期限、同じ/違う、実際に通るか
/opt/lnops/node/loop-backup.sh status         # DB の場所と形式、保存先
/opt/lnops/node/creds-sync.sh test            # Telegram に届くか
./install.sh --enable-creds                   # 有効化（Loop DB を1回保存してから）
lnopsctl logs creds-check                     # ログ
```

**Alby Hub と LNDg**：lnd の tls.cert が変わると、起動時に証明書を読み込むアプリは再起動が要る。systemd の `--user` ユニットなら `creds.env` の `LND_DEPENDENT_UNITS` にユニット名を（例 `"albyhub.service"`）、Docker のコンテナなら `LND_DEPENDENT_CONTAINERS` にコンテナ名を（`docker ps` の NAMES 列、例 `"lndg"`）書く。`creds-sync.sh status` で名前の誤りを警告する。Alby Hub が証明書を**ファイルではなく設定画面に貼り付けた形で持っている**場合は、自動では直せない。その場合は `LND_CERT_FILE` 環境変数でファイルを読む形に切り替えるのが望ましい。charge-lnd は毎回ファイルを読むので対応不要。

## Loop DB のバックアップ（loop-backup.sh）

- 10分ごとに `loop listswaps` の内容を見て、**スワップが増えた・状態が変わったときに**保存する。変化がなくても1日1回は保存
- SQLite（`loop_sqlite.db`、既定）は SQLite のオンラインバックアップで一貫した写しを取り、`integrity_check` で確認する。古い bbolt（`loop.db`）は2回読んで一致したときだけ採用
- 保存先は `/srv/data/backups/loopd/`（`loop-*.db` を30世代＋`loop.db.latest`）。`~/.loop` と同じディスクなら書かずにエラー
- DB は暗号化されていないので Telegram には送らない。エラーだけ通知し、成功は毎日の `creds OK` の「loop DB backup Nh ago」で確認できる（36時間を超えると PROBLEM）
- 復元：loopd を止め、`~/.loop/mainnet/loop_sqlite.db`（と `-wal`・`-shm`）を退避して `loop.db.latest` を `loop_sqlite.db` として置き、loopd を起動する
