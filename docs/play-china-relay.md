# Suki on the China server, with a small US relay

Every client talks to the China copy at `https://suki.zhiyuwujie.top`: the Google Play app
(`space.herosagent.synagent`), the sideload APK, the iOS app, the web app and the WeChat mini
program. The China copy serves two editions from one database: the mini program gets the China
edition (Suki for finding company) and every other client the global one (Suki the matchmaker).
What mainland China can't reach goes through a small relay that stays on the AWS node. The US
copy's accounts move to China, the rest of the US copy is retired, and
`match.heros-agent.space` redirects to the China address.

| Stays in the US (relay) | Why |
|---|---|
| Google sign-in keys: `GET https://www.googleapis.com/oauth2/v3/certs` | the server checks the app's Google ID token against them; `www.googleapis.com` is blocked from China |
| Play purchase checks: `POST https://oauth2.googleapis.com/token`, `GET`/`POST …/androidpublisher/v3/applications/space.herosagent.synagent/purchases/products/{product}/tokens/{token}[:consume]` | both hosts are blocked from China |
| Push: `POST https://exp.host/--/api/v2/push/send` | Expo isn't usable from China |
| Email: submission to the AWS cluster's mail server (`heros/mail`, port 587) as `support@heros-agent.space` | the China copy has no mail server of its own |

Everything else (accounts, chats, photos, the model, pictures, voice, places, payments other
than Play) runs on the China copy, with its data in China.

## Request flows

Before:

```
Play / APK / iOS / web ──► match.heros-agent.space (US copy, AWS)
                             ├─ Postgres, MongoDB, S3 photos  (US accounts)
                             ├─ Google, Expo, heros/mail
                             └─ peer link ──► suki.zhiyuwujie.top (China copy: mini program)
```

After:

```
Play / APK / iOS / web  (X-Suki-Edition: global) ──┐
WeChat mini program     (X-Suki-Edition: china)  ──┴─► suki.zhiyuwujie.top (China copy, Hangzhou)
                                                         ├─ Postgres, MongoDB, /photos (everyone)
                                                         ├─ TokenHub (model, pictures, voice), Photon
                                                         └─ signed HTTPS ──► relay.heros-agent.space (AWS)
                                                                               ├─► Google keys, token, Play API
                                                                               ├─► Expo push
                                                                               └─► heros/mail:587 (STARTTLS, AUTH)
match.heros-agent.space/<path> ── 301 ──► suki.zhiyuwujie.top/<path>   (Traefik on the AWS node)
```

Google Sign-In itself happens on the phone (outside China it reaches Google); the server only
checks the ID token, which is what needs the keys.

## Editions

One server, one database, two editions (`internal/edition`).

- **Account edition** (`users.edition`, migration 0027): `global` or `china`. It is set when the
  account is made and never changes, and it decides everything the server does for that person
  when no request is in hand:
  - Suki's persona and prompts (`persona.System`, with the China edition note);
  - the server's own wording (`i18n.TFor`): Suki's fixed lines, date notes, notifications, emails;
  - the invite tool, which never pitches rewards in the China edition (WeChat's rule).

  An account made before editions were recorded has NULL, meaning the server's own: China on the
  China copy (they came from the mini program), global on the US copy. The migration tool writes
  `global` for every moved US account.
- **Client edition** (each request): what the client says it is, which decides the pages it
  sees, how it pays, and the edition of an account it makes. In order:
  1. the `X-Suki-Edition` header (`global` or `china`). Every app build sends it: the mobile app
     (`mobile/src/api/client.ts`) sends `global`, the mini program (`weixin/lib/api.js`) sends
     `china`;
  2. the `edition` query parameter, for links opened in a browser (legal pages, emails);
  3. China for a request from a mini program already released without the header, recognised by
     the Referer WeChat itself sets (`https://servicewechat.com/…`), or from WeChat's in-app
     browser (`MicroMessenger`);
  4. otherwise global.

  Unknown values are ignored. `Accept-Language` plays no part.
- **What follows which:**

| | Decided by |
|---|---|
| Suki's persona, prompts, replies, fixed lines | account |
| Notifications, push text, emails (and their "Open Suki" link) | account |
| Edition of a new account | client; WeChat sign-in is always China |
| Legal pages, home page | client (the China pages keep `edition=china` in their links) |
| Payments offered by `GET /v1/credits` | client: China gets WeChat Pay / virtual payment only, global gets Google Play and card only, as each store requires |
| Whether Suki says credits can be bought (her credits tool, run in a worker) | account |
| Prices | follow the payment method: CNY packs for WeChat, Play's own prices, USD for card |

  Someone who made their account in the mini program and later signs in to the Play app keeps
  the China-edition Suki, but is offered Google Play (store rules); the reverse holds too.
- **Model.** Both editions use the China copy's model, Tencent TokenHub `hy4`
  (`SYN_LLM_MODEL`). The US copy used `qwen3.8-max` / `qwen3.8-flash`. The global persona is
  written in English, and global users write in English, Korean, Japanese and Spanish more than
  the mini program's users do. Before cutover, try a few global conversations on `hy4`: the
  matchmaking tone, staying in the user's language, and the `<<mood=…>>` trailer. If they fall
  short, a per-edition model setting is the next step; this change doesn't add one.

## The relay

- **Code:** `internal/relay` (signing, the handler, the mail route and the China-side mailer),
  `cmd/usrelay`, Dockerfile target `usrelay`, manifests `deploy/us-relay/`.
- **Auth:** every request carries `X-Synagent-Relay-Timestamp`, `-Nonce` (128 random bits) and
  `-Signature` = HMAC-SHA256(secret, method, path, timestamp, nonce, SHA-256 of the body). The
  relay refuses a missing or wrong signature, a timestamp more than 60 s off, and a nonce it has
  seen (kept for twice the window, in memory, so the relay runs one replica). The secret is
  `SYN_RELAY_SECRET` on both sides, at least 32 characters.
- **Allowlist:** exactly `GET /google/certs`, `POST /google/token` (form), `POST /expo/push`
  (JSON), `GET …/purchases/products/{product}/tokens/{token}` and `POST …:consume` for the one
  configured package, and `POST /mail/send` (JSON). No query strings, no other hosts, no
  redirects followed. Anything else gets 404 or 405 before any upstream call.
- **Mail route:** the body is `{to, subject, text, html?, message_id?}`. Unknown fields (a
  `from`, extra headers) are refused, and there are at most 3 recipients, each a bare address.
  The subject is one line of up to 300 bytes; the message id is a safe token. The relay sends one
  message per recipient through docker-mailserver at `mail.heros.svc.cluster.local:587`:
  STARTTLS with the certificate checked against `mail.heros-agent.space`, AUTH as
  `support@heros-agent.space`, which is also the only From (display name "Suki"). Without a mail
  password the route answers 503.
- **Hygiene:** upstream requests are built fresh, with only `Content-Type`, `Accept`, a fixed
  `User-Agent` and (Play only) the caller's `Authorization: Bearer`. Only `Content-Type` and
  `Cache-Control` come back. Requests are capped at 64 KiB and responses at 1 MiB, with 15 s
  timeouts (30 s per mail). Logs carry the route name, status and duration, never paths, bodies,
  addresses or tokens. `GET /healthz` is open.
- **What passes through it:** Google's public keys; the Play service account's signed assertion
  and its one-hour access token (the private key stays in China); purchase tokens; push tokens
  with each notification's title and body; outgoing emails. Nothing is stored.
- **Secrets:** plain Kubernetes Secrets in namespace `synagent-relay` on the AWS node, made by
  `deploy/us-relay/secrets.sh` and never in the repo, AWS Secrets Manager or a terminal:
  - `relay` / `SYN_RELAY_SECRET`: generated on the node with `openssl rand -hex 32`;
  - `relay-mail` / `SYN_RELAY_SMTP_PASSWORD`: copied in-cluster, still base64, from the mail
    server's own secret in namespace `heros`.

  `secrets.sh copy-to-cn` streams the relay secret from the AWS node into the China copy's
  `synagent` secret through pipes; it is never shown.
- **Deploy:** `deploy/us-relay/deploy.sh` builds the arm64 image on your machine, streams it
  into the node's containerd (`k3s ctr images import`) over SSH and applies the manifests. The
  image is `imagePullPolicy: Never`, so no registry (ECR) is involved.
  - **Reaching the node:** with `US_SSH=user@host`, plain SSH, and no AWS service is used.
    Otherwise (the node has no key pair) `deploy/us-relay/node.sh` installs a one-time key over
    SSM, reads the node's host key over SSM to pin it, tunnels SSH through an SSM port forward,
    and removes the key on exit. That path needs the AWS CLI and its session-manager-plugin.
  - **Network:** the deploy adds a rule to `heros/mail`'s NetworkPolicy admitting the relay, as
    `deploy/deploy.sh` did for the app. The relay's own NetworkPolicy lets it out only to DNS,
    public HTTPS and `heros/mail:587`.
  - **CI:** the `US relay` workflow only tests the relay and builds its image.
- **Redirect:** `deploy/us-relay/redirect.yaml` (applied with `REDIRECT=1`, refused while
  namespace `synagent` exists) sends `match.heros-agent.space/<path>?<query>` to
  `https://suki.zhiyuwujie.top/<path>?<query>` with Traefik's permanent redirect, on HTTPS (its
  own cert-manager certificate) and HTTP.

## China-side configuration

New settings (`internal/config`). The defaults are unchanged, so the US copy behaves as before.

| Variable | Default | China copy |
|---|---|---|
| `SYN_RELAY_URL` | empty (no relay) | `https://relay.heros-agent.space` |
| `SYN_RELAY_SECRET` | | `synagent` secret |
| `SYN_GOOGLE_CERTS_URL` / `SYN_GOOGLE_TOKEN_URL` / `SYN_GOOGLE_PLAY_API_URL` | relay paths if `SYN_RELAY_URL`, else Google | set explicitly |
| `SYN_EXPO_PUSH_URL` | relay `/expo/push` if `SYN_RELAY_URL`, else Expo; `off` disables | set explicitly |
| `SYN_MAIL_VIA_RELAY` | `false` | `true` |
| `SYN_READ_ONLY` | `false` | (the US copy during the move) |

- **Token audience:** the service account's JWT is always addressed (`aud`) to
  `https://oauth2.googleapis.com/token`, wherever the request is sent.
- **Signing scope:** the outbound client signs only requests under `SYN_RELAY_URL`.
- **Secret keys:** `SYN_GOOGLE_CLIENT_ID` (the same value as the apps'
  `EXPO_PUBLIC_GOOGLE_WEB_CLIENT_ID`) and `SYN_GOOGLE_PLAY_SERVICE_ACCOUNT` go into the China
  `synagent` secret.
- **No CORS or App Links needed:** the apps make no cross-origin browser requests (the web app is
  served by the same server) and declare no Android App Links, so no `assetlinks.json` is needed.

## Clients

All of them now use `https://suki.zhiyuwujie.top`:

- `mobile/eas.json` (preview and production profiles), the `DEFAULT_API` in `app.config.ts` and
  `src/api/client.ts`, and `DOWNLOAD_PAGE` in `src/lib/appUpdate.ts` (`/?edition=global#download`);
- `.github/workflows/{play-bundle,packages,ios}.yml`;
- the web app, which is served by the server at `/app` and uses its own origin;
- `README.md` and `mobile/README.md`.

The mobile app sends `X-Suki-Edition: global` on every request and `edition=global` on legal
links. The mini program sends `X-Suki-Edition: china` and `edition=china` on its legal pages.

**Releases needed** (the server works with old builds too: the redirect, the Referer rule for old
mini programs, and NULL editions cover them, but old app builds keep the US address until
updated):

- **Play:** the **Play bundle** workflow, then upload the `.aab` in Play Console.
- **Sideload APK and iOS:** a merge to `main` that changes `mobile/` ships them through
  `release.yml` (the `native` job: `packages.yml` builds the APK and the iOS package, and
  publishes the GitHub release). This change touches `mobile/`, so **merging it releases them**.
  That's why the China copy is deployed from this branch before the merge (runbook step 3).
- **Mini program:** the header change ships with the next upload (`release.yml`, `weixin` job)
  and WeChat review. Until then the Referer rule keeps it on the China edition.
- **Old app builds:** they keep calling `match.heros-agent.space`. Once the redirect is up, GETs
  follow it. Whether a client re-sends a POST after a permanent redirect varies, so treat old
  builds as needing the update.

## Where data lives

| Data | Before | After |
|---|---|---|
| US accounts (profile, sessions, credits, matches, plans, memories, referrals, notifications, …) | US Postgres | China Postgres, `users.edition = global` |
| Chats with Suki and between people | US MongoDB `synagent` | China MongoDB `synagent` |
| Photos and plan pictures | S3 `synagent-photos-373468206837` | China node disk, `/photos` volume, same keys |
| China accounts | China | China (unchanged; edition NULL = China) |
| Relay | — | nothing stored; an in-memory nonce cache |
| Mail | sent from the US app through `heros/mail` | sent from the China copy through the relay and `heros/mail`; the mail server stays on AWS |

## Existing US users

**What the peer link does today** (`internal/httpapi/peer.go`): each account lives in one copy,
and the other copy forwards that person's requests there.

- A session token says where it lives (`cn.` prefix for China).
- Signing in by address tries the other copy when this one doesn't know the address.
- Sign-up asks the other copy whether the address is taken (by hash).
- Google or WeChat sign-in asks the other copy for a session when the identity is theirs.

That needs the full US copy, databases included, so the peer link can only bridge the move.

**Chosen path:** the peer link keeps US users working until cutover, then
`cmd/migrate-us-to-cn` copies their data into China (approved by the owner). After that:

- moved accounts keep their ids, so Play purchases (tagged with a hash of the user id) still
  match;
- their sessions keep working: the China copy serves a session it holds itself even without the
  `cn.` prefix;
- signing in finds the account locally first;
- they are global-edition accounts.

### The migration tool

`migrate-us-to-cn copy|verify` (`cmd/migrate-us-to-cn`, `internal/migrate`). It is also in the
app image as `/migrate-us-to-cn`.

- **Postgres:** every table in `public` and `hidden` that both sides have. Rows are read as text
  and written with the target's types, parents before children, in one transaction.
  - User data is upserted by primary key; shared tables (place cache, plan pictures, ban list)
    keep China's row.
  - Skipped tables: `schema_migrations`, `auth_failures`, `outbox` (queued US mail).
  - It refuses to run if the source has a migration the target lacks, or if `users.edition` is
    missing (deploy this version to both copies first).
- **Numeric ids:** US bigserial ids move up by 1,000,000,000,000, together with every column
  pointing at them (foreign keys, and `episode_summaries.upto_event_id`). Afterwards each China
  sequence moves past them.
- **Edition:** a moved account with no edition is written as `global`.
- **MongoDB:** every collection, by `_id`, for threads whose owner (conversation, match, group
  plan) is in the target; only documents that differ are replaced.
- **Photos:** `photos.s3_key` for moved accounts and `scenes/<key>.jpg` for ready plan pictures,
  copied to the China photo directory under the same key unless the same bytes are already
  there. Voice isn't stored; invite posters are drawn on request.
- **Conflicts:** if a US account's address or Google/WeChat sign-in already belongs to a China
  account, the China account keeps it and the US account doesn't move. The report lists it
  (`NOT MOVED: user <id> (a***@domain): …`). Any other unique value already taken in China
  leaves that one row out, counted under `conflict`.
- **Modes:**
  - `--dry-run`: a Postgres transaction rolled back, and nothing written elsewhere, so the counts
    are exact.
  - `--since <RFC 3339>`: only rows with a timestamp at or after it, messages created or read
    since, and photos added since. Deletions are never carried over.
  - `verify`: compares every row (after the id shift), document and file, and exits non-zero
    unless all are equal.

Never run `copy` again after cutover: it would overwrite China-side changes with frozen US data.

## Runbook

Nothing here has been run. Moving the US data to China was approved by the owner on 2026-12-08.

### Order

1. **Secrets on the AWS node and in China.**
2. **DNS and the relay** (before anything uses it).
3. **The China copy**, deployed from this branch before the merge, since the merge ships apps
   pointing at China.
4. **The merge to `main`**, which deploys the US copy with read-only support and releases the
   APK and iOS builds.
5. **Rehearsal and first copy.**
6. **Cutover:** freeze, delta, verify, peer link off, Play build.
7. **After N days:** retire the US copy, then add the redirect.

### 1. Secrets

```
# Relay secret (generated on the node) and the mail password (copied in-cluster). The first
# run without MAIL_SECRET/MAIL_KEY lists heros' secrets, by name, to pick from.
INSTANCE=i-05f4712279b04fac5 deploy/us-relay/secrets.sh init
INSTANCE=i-05f4712279b04fac5 MAIL_SECRET=<heros secret> MAIL_KEY=<key with support@'s password> deploy/us-relay/secrets.sh init
# Copy the relay secret into China's synagent secret, never shown (restarts China's pods):
CN_HOST=root@121.43.114.65 CN_KEY=~/.ssh/suki_cn INSTANCE=i-05f4712279b04fac5 deploy/us-relay/secrets.sh copy-to-cn
```

Also add `SYN_GOOGLE_CLIENT_ID` and `SYN_GOOGLE_PLAY_SERVICE_ACCOUNT` (today's US values) to
China's `synagent` secret on the China node, from files:

```
k3s kubectl -n synagent get secret synagent -o json > /root/synagent-secret.json   # backup
printf '{"stringData":{"SYN_GOOGLE_CLIENT_ID":"%s"}}' "$(cat /root/google-client-id)" > /root/p.json
k3s kubectl -n synagent patch secret synagent --type merge --patch-file /root/p.json
printf '{"data":{"SYN_GOOGLE_PLAY_SERVICE_ACCOUNT":"%s"}}' "$(base64 -w0 /root/play-sa.json)" > /root/p.json
k3s kubectl -n synagent patch secret synagent --type merge --patch-file /root/p.json
shred -u /root/p.json /root/google-client-id /root/play-sa.json
```

### 2. DNS and the relay

1. DNS: an A record for `relay.heros-agent.space` pointing at the AWS node's public IP.
2. `INSTANCE=i-05f4712279b04fac5 deploy/us-relay/deploy.sh --dry-run`, then run it without
   `--dry-run`. It checks that `/healthz` answers 200 and that an unsigned `/google/certs`
   answers 401.

### 3. The China copy (from this branch, before the merge)

`CN_HOST=root@121.43.114.65 CN_KEY=~/.ssh/suki_cn deploy/cn/deploy.sh`. It refuses to deploy if
the `synagent` secret lacks `SYN_RELAY_SECRET`. Migration 0027 runs at start; existing accounts
stay China edition. Then check:

- the mini program still shows the China edition;
- a debug app build pointed at China: email sign-up (the code arrives from
  `support@heros-agent.space`), Google sign-in, a Play test purchase, a push. The relay's log
  shows `mail`, `certs`, `token`, `play.get`, `play.consume` and `push`;
- a few global conversations on `hy4` (see "Model").

### 4. Merge

Merging to `main` deploys the US copy (with `SYN_READ_ONLY` support and migration 0027) and
releases the APK and iOS builds, which now point at China. Until cutover, US accounts using them
are forwarded to the US by the peer link.

### 5. Rehearsal and first copy

Open the tunnels ("Tunnels" below), then:

```
export MIGRATE_SOURCE_PG='postgres://…@127.0.0.1:15432/synagent?sslmode=disable'
export MIGRATE_TARGET_PG='postgres://…@127.0.0.1:25432/synagent?sslmode=disable'
export MIGRATE_SOURCE_MONGO='mongodb://…@127.0.0.1:15017/?authSource=admin&directConnection=true'
export MIGRATE_TARGET_MONGO='mongodb://…@127.0.0.1:25017/?authSource=admin&directConnection=true'
export AWS_PROFILE=…            # can read s3://synagent-photos-373468206837
go run ./cmd/migrate-us-to-cn copy --dry-run \
  --photos-from s3://synagent-photos-373468206837 --photos-to ./cn-photos --report dry-run.json
date -u +%Y-%m-%dT%H:%M:%SZ > first-copy-started
go run ./cmd/migrate-us-to-cn copy \
  --photos-from s3://synagent-photos-373468206837 --photos-to ./cn-photos --report copy-1.json
```

Read the `NOT MOVED` lines and the `conflict` and `orphan` columns, then push the photos up
("Photos" below).

### 6. Cutover

1. **Freeze the US copy:**

   ```
   INSTANCE=i-05f4712279b04fac5 deploy/ssm.sh 'k3s kubectl -n synagent set env deploy/synagent-web deploy/synagent-worker SYN_READ_ONLY=true &&
     k3s kubectl -n synagent rollout status deploy/synagent-web && k3s kubectl -n synagent rollout status deploy/synagent-worker'
   ```

   Then set the repository variable `US_APP_RETIRED=true`, so a merge can't redeploy the US copy
   without the flag.
2. **Final delta:**

   ```
   go run ./cmd/migrate-us-to-cn copy --since "$(cat first-copy-started)" \
     --photos-from s3://synagent-photos-373468206837 --photos-to ./cn-photos --report copy-final.json
   ```

   Push the photos again. If verify then shows `differ` or `missing`, run `copy` without
   `--since` (idempotent; there's no race with the US frozen).
3. **Verify:**
   `go run ./cmd/migrate-us-to-cn verify --photos-from s3://synagent-photos-373468206837 --photos-to ./cn-photos --report verify.json`
   must exit 0.
4. **Peer link off in China:** remove `SYN_PEER_URL` and `SYN_PEER_SECRET` from China's
   `synagent` secret and restart `synagent-web`.
5. **Play:** run the **Play bundle** workflow and upload the `.aab` in Play Console.
6. **Keep the US copy read-only for N days** (suggested 14) for old builds and anything missed.

### 7. Retire the US copy and redirect

1. Optionally take a final `pg_dump`/`mongodump` archive, and decide how long it is kept.
2. `k3s kubectl delete ns synagent` on the AWS node. Keep `heros` (mail) and `synagent-relay`.
3. `REDIRECT=1 INSTANCE=i-05f4712279b04fac5 deploy/us-relay/deploy.sh`, which now refuses while
   `synagent` exists. `match.heros-agent.space` then redirects to China.
4. When no longer needed: the S3 photo and backup buckets, `synagent/prod` in Secrets Manager,
   and the ECR repository.

### Tunnels

US (AWS, through SSM):

```
INSTANCE=i-05f4712279b04fac5 deploy/ssm.sh 'nohup k3s kubectl -n synagent port-forward pod/postgres-0 15432:5432 >/tmp/pf-pg.log 2>&1 &
  nohup k3s kubectl -n synagent port-forward pod/mongodb-0 15017:27017 >/tmp/pf-mongo.log 2>&1 &'
aws ssm start-session --target i-05f4712279b04fac5 --document-name AWS-StartPortForwardingSession \
  --parameters portNumber=15432,localPortNumber=15432 &
aws ssm start-session --target i-05f4712279b04fac5 --document-name AWS-StartPortForwardingSession \
  --parameters portNumber=15017,localPortNumber=15017 &
```

China (SSH):

```
ssh -i ~/.ssh/suki_cn root@121.43.114.65 'nohup k3s kubectl -n synagent port-forward pod/postgres-0 25432:5432 >/tmp/pf-pg.log 2>&1 &
  nohup k3s kubectl -n synagent port-forward pod/mongodb-0 25017:27017 >/tmp/pf-mongo.log 2>&1 &'
ssh -i ~/.ssh/suki_cn -N -L 25432:127.0.0.1:25432 -L 25017:127.0.0.1:25017 root@121.43.114.65 &
```

Each side's user and password are in its `SYN_DATABASE_URL` and `SYN_MONGO_URL` (US:
`synagent/prod`; China: the `synagent` secret); use the tunnel's host and port. Stop the
port-forwards afterwards (`pkill -f port-forward` on each node).

### Photos

```
PV=$(ssh -i ~/.ssh/suki_cn root@121.43.114.65 "k3s kubectl -n synagent get pvc photos -o jsonpath='{.spec.volumeName}'")
DIR=$(ssh -i ~/.ssh/suki_cn root@121.43.114.65 "ls -d /var/lib/rancher/k3s/storage/${PV}_synagent_photos")
rsync -a -e "ssh -i ~/.ssh/suki_cn" ./cn-photos/ "root@121.43.114.65:$DIR/"
ssh -i ~/.ssh/suki_cn root@121.43.114.65 "chown -R 65532:65532 $DIR"
```

## Open items for the owner

- **The global privacy policy and terms** (`internal/httpapi/legal/*/privacy.html`) still say
  data is stored in the United States on AWS. The China copy now serves them to global users
  whose data lives in mainland China, with notifications, purchase checks and email passing
  through the US relay. They need rewriting before cutover, and so does the Play data-safety
  form.
- **The model:** `hy4` for the global persona (see "Editions").
- **The China domain's home page:** browsers that say nothing now get the global site at
  `suki.zhiyuwujie.top` (with the ICP footer); the China one is at `/?edition=china` and in
  WeChat. Check that this fits the site's ICP filing.
- **Mail login:** the name of the `heros` secret holding `support@heros-agent.space`'s password
  (`secrets.sh init` lists them).
