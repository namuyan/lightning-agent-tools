# deploy/remote：Muse（スマホのエージェント）から lnops につなぐ

Meta Muse の Custom Connector から、自宅サーバーの lnops の MCP を使うための手順。

```
Muse（Meta のクラウド。定期実行で daily / weekly、会話）
   │ HTTPS ＋ Bearer トークン
   ▼
入口（既存の Cloudflare Tunnel、または DDNS ＋ TLS のリバースプロキシ）
   ▼
mcp-remote コンテナ  http://127.0.0.1:8790/mcp
   │  ops.db は読み取り専用。提案はキューに置くだけ
   ▼
execute → 全件 Telegram で承認待ち（ガードレールの範囲内でも自動では実行しない）
```

## 守りのしくみ

| しくみ | 内容 |
|---|---|
| トークン | `/opt/lnops/secrets/remote/tokens` に1行1つ（`ラベル トークン`）。32文字以上でないと起動しない。**リクエストのたびに読み直す**ので、行を消せばその場で無効になる |
| 承認制 | ここから来た提案は、手数料の変更も含めて全件 Telegram の承認待ちになる |
| 回数制限 | トークンごとに毎分120回まで。トークンを間違えた接続元は10分に10回まで |
| 見せる範囲 | `ops_*` だけ。LND に直接問い合わせる `node_*` は出さない |
| 待ち受け | 127.0.0.1 だけ。外からは入口（トンネル等）経由でしか届かない |
| 記録 | 接続ごとにラベル・接続元・パスをログに残す（トークンは書かない）。`lnopsctl logs mcp-remote` |
| 止まったら気づく | collect が、daily の完了が36時間、weekly が9日ないと Telegram に `agent_missed` を送る（最初の1回が終わるまでは送らない） |

## 1. トークンを作る

```bash
mkdir -p /opt/lnops/secrets/remote && chmod 700 /opt/lnops/secrets/remote
printf 'muse %s\n' "$(openssl rand -hex 32)" > /opt/lnops/secrets/remote/tokens
chmod 600 /opt/lnops/secrets/remote/tokens
cat /opt/lnops/secrets/remote/tokens     # 2列目がトークン。Muse に渡したら画面を消す
```

取り消し・作り直し：ファイルの行を消す（または書き換える）だけ。再起動は要らない。

## 2. コンテナを起動する

```bash
cd ~/lightning-agent-tools/lightning-mcp-server/deploy/docker
docker compose build
docker compose --profile remote up -d mcp-remote
curl -s http://127.0.0.1:8790/healthz                          # ok
curl -s -o /dev/null -w '%{http_code}\n' -X POST http://127.0.0.1:8790/mcp   # 401（トークンなし）
```

待ち受けのアドレスは `.env` の `LNOPS_REMOTE_ADDR`（既定 `127.0.0.1:8790`）。

## 3. 入口を用意する

### A. 既存の Cloudflare Tunnel に1行足す（おすすめ）

ポートを開けず、TLS も Cloudflare が受け持つ。cloudflared の設定（`config.yml`）の `ingress:` に、**最後の `- service: http_status:404` より前に**足す：

```yaml
  - hostname: lnops-xxxx.example.com     # 推測されにくい名前に
    service: http://127.0.0.1:8790
```

ダッシュボードで管理しているトンネルなら「Public Hostname」を追加し、Service を `HTTP` / `127.0.0.1:8790` にする。

- cloudflared を Docker のブリッジネットワークで動かしている場合、`127.0.0.1` はホストを指さない。cloudflared を `network_mode: host` にするか、`.env` の `LNOPS_REMOTE_ADDR=172.17.0.1:8790`（docker0 のアドレス）にして、Service もそれに合わせる
- Muse から 403 が返るときは、Cloudflare の Bot Fight Mode や WAF がはじいている可能性がある。そのホスト名だけ除外する
- Cloudflare Access（ログイン画面）は付けない。Muse はトークンしか送れないため

### B. DDNS のドメイン ＋ リバースプロキシ

ルーターでポートを開け、Caddy などで TLS を終端して `127.0.0.1:8790` へ流す。自宅の IP アドレスが知られる・ポートが開くので、A のほうが安全。Caddy の例：

```
lnops-xxxx.example.ddns.net {
    reverse_proxy 127.0.0.1:8790
}
```

どちらの場合も、外から確かめる：

```bash
curl -s https://<ホスト名>/healthz                                   # ok
curl -s -o /dev/null -w '%{http_code}\n' -X POST https://<ホスト名>/mcp   # 401
```

## 4. Muse に登録する

**ノード管理用の Muse は、2.5ちゃんねる（25ch.jp）など他人の文章が流れ込むサービスには参加させない。**

Muse のチャットに次を送る（URL を書き換える）。Custom Connector のカードが出たら「接続」を押し、API キー（Bearer トークン）を聞かれたらトークンを貼る。

```
Custom Connector を作ってください。
- 名前: lnops
- Remote MCP URL: https://<ホスト名>/mcp
- Transport: Streamable HTTP
- 認証: Bearer トークン（このあと私が入力します）
これは私の Lightning ノードの運用サーバーです。接続したら ops_get_briefing(job="daily") を1回呼んで、
node.synced と health_summary を日本語で教えてください。
```

接続できたら、指示書と定期実行を設定する：

```
次の指示書を、lnops を使うときの決まりとして守ってください（英語のまま）。
<AGENT.md の全文を貼る>

定期実行を2つ作ってください。
1. 毎日 03:30（日本時間）: lnops の daily ジョブ。AGENT.md の手順どおり ops_get_briefing(job="daily") から ops_end_run まで。
2. 毎週日曜 04:30（日本時間）: lnops の weekly ジョブ。同じく ops_get_briefing(job="weekly") から ops_end_run まで。
どちらも結果を私に日本語で3行以内で知らせてください。ノードのデータは Muse の記憶に保存しないでください。
```

- daily は collect の日次処理（02:00 以降）のあとに置く。候補はその日の分だけ有効
- 実行の結果は lnops 側に残る（`/opt/lnops/agent/state/runs/`）。Muse の記憶に頼らない

## 5. 確認

```bash
lnopsctl logs mcp-remote                     # muse POST /mcp from ... が出る
ls -t /opt/lnops/agent/state/runs | head     # 実行の記録
docker compose exec collect sqlite3 -readonly /opt/lnops/data/ops.db \
  "select proposal_id, status, metric, op, value from predictions order by created_ts desc limit 5;"
```

提案が出ると Telegram に承認待ちが届く。承認・却下は Telegram で行う（Muse のチャットでは承認しない）。

## 止めるとき

- 一時的に：`docker compose stop mcp-remote`
- トークンだけ無効に：`tokens` の行を消す
- 定期実行を止めたら、`agent_missed` の通知が来る。不要なら guardrails.yaml の `agent_daily_max_hours: 0`、`agent_weekly_max_days: 0`（collect の再起動で反映）
