# emma

Misskey / Mastodon の禁止メールドメインリストを自動更新する Go 製ツール。

使い捨てメールアドレスのブロックリストを外部ソース（GitHub 上の公開リスト等）から定期的に取得し、複数の Misskey / Mastodon インスタンスへ反映する。**安全最優先**（壊さない・空で上書きしない・急変を弾く）を全体方針として設計されている。

## 特徴

- **複数インスタンス対応**: `config.yaml` の `targets[]` に Misskey / Mastodon を混在させて何台でも登録できる
- **追加のみがデフォルト**: 削除は `ALLOW_REMOVAL`（既定 `false`）でオプトインしない限り行わない
- **初回ドライラン強制**: 状態ファイルが無いターゲットは強制的にドライラン実行され、実際の書き込みは行われない
- **急変ガード**: 前回比で大きく減少/増加した場合に書き込み中止・警告を行う（§ 急変ガード閾値 参照）
- **手動保護ドメイン**: `manual_domains`（グローバル・ターゲット別）は常に削除対象から保護される
- **通知**: Discord webhook（主）・Fediverse DM（補助）の2チャンネルへ状態遷移時に best-effort で通知
- **Graceful shutdown**: `SIGTERM`/`SIGINT` 受信後、実行中サイクルの完了を待ってから終了する

## セットアップ

### 1. トークンの発行

#### Misskey（admin トークン）

1. 管理者アカウントで Misskey にログインし、設定 → API → アクセストークンの発行画面を開く
2. 以下のスコープを付与してトークンを発行する:
   - `read:admin:meta`（現在のブロックリスト読み取り）
   - `write:admin:meta`（ブロックリスト更新・`emailRequiredForSignup` 切替）
3. `config.yaml` の `targets[].token_env` に指定した環境変数名（例: `MISSKEY1_TOKEN`）にこの値を設定する

#### Mastodon（admin トークン）

1. 管理者アカウントで Mastodon にログインし、開発 → 新規アプリケーションを作成
2. 以下のスコープを付与する:
   - `admin:read:email_domain_blocks`
   - `admin:write:email_domain_blocks`
3. 発行されたアクセストークンを `targets[].token_env` の環境変数に設定する

#### 通知トークン（任意）

Fediverse 通知を使う場合、**admin トークンとは別に** DM 送信専用のトークンを発行する。

- Misskey: `write:notes` スコープのみ
- Mastodon: `write:statuses` スコープのみ

Discord 通知を使う場合は、Discord のチャンネル設定から Webhook URL を発行する（URL 自体が実質シークレットなので取り扱いに注意する）。

### 2. `config.yaml` の作成

`config.yaml.example` をコピーして `config.yaml` を作成し、環境に合わせて編集する（`config.yaml` は `.gitignore` 対象）。

```bash
cp config.yaml.example config.yaml
cp .env.example .env
```

複数インスタンス設定例:

```yaml
targets:
  - name: misskey-1
    type: misskey
    url: https://misskey1.example
    token_env: MISSKEY1_TOKEN
    allow_removal: false
    dry_run: false
    manual_domains: []
    email_required: # Misskey 専用・任意
      on_cron: "0 22 * * *" # 引用符必須（YAML の boolean 誤認防止）
      off_cron: "0 8 * * *"
  - name: mastodon-1
    type: mastodon
    url: https://mastodon1.example
    token_env: MASTODON1_TOKEN

manual_domains: # グローバル（全ターゲット共通）
  - example-protected.test

sources:
  - type: url
    url: https://raw.githubusercontent.com/chan-mai/kukulu-disposable-email-list/main/domains.txt
  - type: url
    url: https://raw.githubusercontent.com/disposable-email-domains/disposable-email-domains/main/disposable_email_blocklist.conf
  - type: file
    path: ./assets/custom-domains.txt

notify:
  events: [failing, gone, recovered, source_error, anomaly]
  discord:
    enabled: true
    webhook_url_env: DISCORD_WEBHOOK_URL
  fediverse:
    enabled: true
    type: misskey
    url: https://misskey-home.example
    token_env: NOTIFY_TOKEN
```

`allow_removal` / `dry_run` はターゲット単位で env のグローバル既定を上書きできる（未指定時はグローバル既定に従う）。

`dry_run: true`（またはグローバル `DRY_RUN=true`）のターゲットは実際の書き込みを行わない。この状態は
`target_status: ok` かつ `last_applied_count: 0`（初回以降も変化しない）という、一見健全に見える
state になるため気づきにくい。emma は起動時に dry-run で動作するターゲット名を1行の Warn ログ
（`scheduler: dry-runで動作するターゲットがあります`）で出力するので、本番環境では起動ログに
意図しないターゲットが含まれていないか必ず確認すること。

### 3. 環境変数

トークン・webhook URL は `config.yaml` に直書きせず、必ず環境変数（`.env` 等）で渡す。一覧は `.env.example` を参照。主なもの:

| env | 既定値 | 用途 |
|---|---|---|
| `CONFIG_PATH` | （探索順） | `config.yaml` のパス（`--config` フラグが優先） |
| `STATE_DIR` | `./state` | 状態ファイル格納先 |
| `UPDATE_INTERVAL_HOURS` | `24` | 更新間隔（時間） |
| `LOG_LEVEL` / `LOG_FORMAT` | `info` / `text` | ログレベル・形式（`json` にも切替可） |
| `ALLOW_REMOVAL` / `DRY_RUN` | `false` / `false` | 削除許可・ドライランのグローバル既定 |
| `RETRY_MAX` / `RETRY_BASE_MS` / `RETRY_CAP_S` | `3` / `1000` / `30` | HTTP リトライ設定 |
| `HTTP_TIMEOUT_S` / `TARGET_DEADLINE_S` | `30` / `300` | リクエストタイムアウト・ターゲット単位デッドライン |
| `FAIL_NOTIFY_THRESHOLD` | `3` | 連続失敗の通知閾値 |
| `ANOMALY_DECREASE_PCT` / `ANOMALY_INCREASE_PCT` / `ANOMALY_MIN_COUNT` | `20` / `50` / `100` | 急変ガード閾値 |
| `MASTODON_MAX_ADDS_PER_RUN` | `250` | Mastodon: 1サイクルあたりの新規追加件数上限（レート制限対策。§3.1参照） |
| `DISCORD_WEBHOOK_URL` / `NOTIFY_TOKEN` | — | 通知チャンネル（`notify.*.enabled=true` のとき必須） |
| 各ターゲットの `*_TOKEN` | — | `targets[].token_env` が指す admin トークン |

#### 3.1. Mastodon の初回バックフィルとレート制限

Mastodon の禁止メールドメイン追加は 1 ドメイン = 1 POST であり、Mastodon 側の
Rack::Attack スロットル（既定で概ね 300 req / 5 分）に阻まれる。ソースが
数千件規模の場合、1 サイクルでは全件を反映しきれない。

emma は `MASTODON_MAX_ADDS_PER_RUN`（既定 250 件）を上限に追加を行い、上限到達
または実際に 429 を受けた時点でそのサイクルを打ち切る。この打ち切りは
**失敗（failing）として扱われない** — `target_status` は `ok` のまま維持され、
`last_applied_count` にはそのサイクルまでの進捗が保存される。ログには
「レート制限/上限のため一部のみ適用しました（次サイクルで継続）」という
Warn が出力される。残りは次サイクル以降で継続され、複数サイクルをかけて
ソースの全件に収束する。なお、追加がこの打ち切りで中断したサイクルでは
削除（`allow_removal: true` の場合の delist 反映）も行われない。バックフィルが
長引く間は削除系の反映も同様に遅延する点に留意すること。

初回バックフィル（新規ターゲット追加時・ソースを大幅に増やした時など）を
早く収束させたい場合は、収束するまでの間だけ `UPDATE_INTERVAL_HOURS` を
短く（例: `1`）設定し、`state/<target>.json` の `last_applied_count` が
ソース件数に近づいたら既定値（`24`）に戻すこと。バックフィル中は毎サイクル
「増加」急変ガード（`anomaly` イベント）が Warn 通知を出し得る（前回件数が
desired 件数より大幅に少ないため）。通知が過多な場合は `notify.events` から
`anomaly` を一時的に外してよい。

### 4. 起動

#### ローカルバイナリ

```bash
go build -o emma ./cmd/emma
./emma --config ./config.yaml
```

初回起動時は全ターゲットが強制的にドライラン実行され、実際の書き込みは行われない（差分はログに出力される）。状態ファイル（`state/<name>.json`）が作成された次回以降から通常実行になる。

停止は `Ctrl+C`（`SIGINT`）または `SIGTERM` で行う。実行中サイクルの完了を待ってから終了する（最大30秒。超過時は強制終了）。

#### Docker

```bash
docker compose up -d --build
docker compose logs -f
docker compose stop # SIGTERM を送信し、Graceful shutdown させる
```

`docker-compose.yml` は `config.yaml` を read-only でマウントし、状態ファイルは名前付きボリューム（`emma-state`）で永続化する。トークン等の環境変数は `.env` から読み込まれる。

## 開発

```bash
go vet ./...
gofmt -l .
go build ./...
go test -race -cover ./...
```

- テストは `net/http/httptest` で外部 API をモックしており、実インスタンスへの通信は行わない
- コード変更時は Conventional Commits に準拠したメッセージでコミットする

## ディレクトリ構成

```
cmd/emma/          # エントリーポイント
internal/
  config/          # 設定読込・バリデーション・ロガー
  state/           # 状態ファイル I/O（atomic write）
  httpclient/      # リトライ付き HTTP クライアント
  source/          # ソース取得・正規化
  provider/        # Misskey/Mastodon Provider
  safety/          # 初回ガード・急変ガード
  notify/          # Discord/Fediverse 通知
  scheduler/       # 定期実行・cron・Graceful shutdown
testdata/          # テストフィクスチャ
config.yaml.example
Dockerfile
docker-compose.yml
```

## ライセンス

MIT License（`LICENSE` を参照）
