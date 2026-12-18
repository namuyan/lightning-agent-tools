# SCB（Static Channel Backup）運用と復元の手順

## これは何を守るか
- 守るもの：**チャネル内の自分側の資金**。復元すると相手に強制クローズを依頼し、資金がオンチェーンに戻る。チャネルは元に戻らない。
- 守らないもの：オンチェーンの残高（**シード**だけで復元できる）、相手側の残高、Alby Hub / LNDg の設定。
- SCB は LND がシード由来の鍵で暗号化済み。シードがなければ誰も読めない。
- SCB が更新されるのはチャネルの開設・クローズのときだけ。チャネルが動いていない間、ファイルが古いのは正常。

## 構成
```
~/.lnd/.../channel.backup
   │ lnops-scb.path（変更を検知）／ lnops-scb-check.timer（毎日 04:20）
   ▼
/opt/lnops/scb/scb-backup.sh
   ├─ verifychanbackup で検証
   ├─ 別ディスクへ世代つきコピー（SCB_KEEP 世代）
   └─ Telegram へファイル送信（更新時）、毎日 OK メッセージ（check 時）
```
日次チェックは「バックアップ内のチャネル数 ＝ lnd の open チャネル数」を確認する。食い違い、検証失敗、コピー失敗は Telegram に `SCB backup ERROR` で届く。

## 導入
```
cd lightning-mcp-server/deploy/scb
./install.sh                      # ファイル配置と unit の登録（有効化はしない）
vi /opt/lnops/scb/scb.env         # SCB_DEST_DIRS を別ディスクのパスにする
/opt/lnops/scb/scb-backup.sh check
./install.sh --enable             # path と timer を有効化
```
- 別ディスクはマウントされた状態で、`SCB_DEST_DIRS` が LND_DIR と別のデバイス上にあること（深いパスでも可）。未マウントだとルートのディスク上の空ディレクトリになるため、`SCB_REQUIRE_MOUNT=1` が拒否して通知する。確認：`findmnt -T <保存先>`
- 必要なもの：`lncli`、`python3`、`curl`、`sha256sum`。macaroon は readonly のみ使う。
- 動作確認：`journalctl -u lnops-scb.service -u lnops-scb-check.service --since today`

## 定期的に確認すること
- 毎日 Telegram に `SCB OK ... N channels` が届く。届かない日は timer が止まっている。`systemctl list-timers | grep scb`
- チャネルを開設・クローズした直後に、新しい SCB ファイルが Telegram に届く。
- 3か月に1回、Telegram から SCB を1つ保存し、別ディスクの `channel.backup.latest` と `sha256sum` が一致するか確認する。

## 復元（災害時専用）
**稼働中のノードに古い SCB を当てない。** 復元は、LND のデータを失ったときだけ使う。

1. 新しい環境に bitcoind と LND を入れる（`~/.lnd` は空の状態）。
2. 最新の SCB を用意する：別ディスクの `channel.backup.latest`、または Telegram のファイル。
3. シード（24語）でウォレットを作る：
   `lncli create`（既存のシードを入力。パスフレーズがあれば入力。address look-ahead は大きめ、例 2500）
   `lncli create --help` に `--multi_file` があれば、その場で SCB も渡せる。
4. 同期が終わったら SCB を適用する：
   `lncli restorechanbackup --multi_file /path/to/channel.backup`
5. LND が相手に強制クローズを依頼する。相手がオンラインになるまで待つ。資金はクローズ後、オンチェーンの残高に戻る（時間がかかることがある）。
6. 戻ったら新しくチャネルを開設する。

## 復元の訓練（1回やっておく）
本番の資金では試さない。regtest か testnet で、チャネルを1本開き、LND のデータを消して、上の手順で復元できることを確認する。`verifychanbackup` が通ることは日次で確認されるが、復元そのものは訓練でしか確かめられない。

## 手元で動作を確かめる項目（初回のみ）
- `lncli exportchanbackup --all` の JSON に `multi_chan_backup.chan_points` があるか（日次チェックの前提）。違う形式なら `chan_counts()` を直す。
- `lncli verifychanbackup` が readonly.macaroon で通るか。
