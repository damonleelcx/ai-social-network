# The Play app on the China server

The Google Play build of the Android app (`space.herosagent.synagent`) talks to the China copy
at `https://suki.zhiyuwujie.top` for everything. Three things it needs are blocked from mainland
China, so they go through a small relay that stays in the US. The US copy's accounts move to
China, and the rest of the US copy is retired.

| Stays in the US (relay) | Why |
|---|---|
| Google sign-in keys: `GET https://www.googleapis.com/oauth2/v3/certs` | the server checks the app's Google ID token against them; `www.googleapis.com` is blocked from China |
| Play purchase checks: `POST https://oauth2.googleapis.com/token`, `GET`/`POST …/androidpublisher/v3/applications/space.herosagent.synagent/purchases/products/{product}/tokens/{token}[:consume]` | both hosts are blocked from China |
| Push: `POST https://exp.host/--/api/v2/push/send` | Expo isn't usable from China |

Everything else (accounts, chats, photos, the model, pictures, voice, places, payments other
than Play) runs on the China copy, with its data in China.

## Request flows

Before:

```
Play app ──► match.heros-agent.space (US copy, AWS)
               ├─ Postgres, MongoDB, S3 photos  (US accounts)
               ├─ www.googleapis.com, oauth2/androidpublisher.googleapis.com, exp.host
               └─ peer link ──► suki.zhiyuwujie.top (China copy: mini program, China accounts)
```

After:

```
Play app ──► suki.zhiyuwujie.top (China copy, Alibaba Cloud Hangzhou)
               ├─ Postgres, MongoDB, /photos  (China accounts + the moved US accounts)
               ├─ TokenHub (model, pictures, voice), Photon (places)
               └─ signed HTTPS ──► relay.heros-agent.space (cmd/usrelay, AWS, no data)
                                     ├─► www.googleapis.com/oauth2/v3/certs
                                     ├─► oauth2.googleapis.com/token
                                     ├─► androidpublisher.googleapis.com (this package only)
                                     └─► exp.host push
```

Google Sign-In itself happens on the phone (outside China it reaches Google); the server only
checks the ID token, which is what needs the keys.

### The relay

- **Code:** `internal/relay` (signing and the handler), `cmd/usrelay` (the binary), Dockerfile
  target `usrelay`, manifests `deploy/us-relay/relay.yaml`, deploy `deploy/us-relay/deploy.sh` or
  the `US relay` workflow.
- **Auth:** every request carries `X-Synagent-Relay-Timestamp`, `-Nonce` (128 random bits) and
  `-Signature` = HMAC-SHA256(secret, method, path, timestamp, nonce, SHA-256 of the body). The
  relay refuses a missing or wrong signature, a timestamp more than 60 s off, and a nonce it has
  seen (kept for twice the window, in memory, so the relay runs one replica). The secret is
  `SYN_RELAY_SECRET` on both sides, at least 32 characters. It is a separate secret from the peer
  link's, which has no replay protection.
- **Allowlist:** exactly `GET /google/certs`, `POST /google/token` (form body), `POST /expo/push`
  (JSON body), and `GET …/purchases/products/{product}/tokens/{token}` / `POST …:consume` for
  the one configured package, with product and token checked against strict patterns. No query
  strings, no other hosts, no redirects followed. Anything else is 404/405 before any upstream
  call. The Google v1 PEM keys aren't used by the code, so they aren't allowed.
- **Hygiene:** the upstream request is built fresh: only `Content-Type`, `Accept`, a fixed
  `User-Agent`, and (Play calls only) the caller's `Authorization: Bearer` access token. Only
  `Content-Type` and `Cache-Control` come back. Requests are capped at 64 KiB, responses at
  1 MiB; upstream calls time out after 15 s. Logs carry the route name, status and duration,
  never paths (they hold purchase tokens), bodies or headers. `GET /healthz` is open.
- **What passes through it:** Google's public keys; the Play service account's signed assertion
  and the one-hour access token it's exchanged for (the private key stays in China); purchase
  tokens and their status; push tokens with each notification's title and body. Nothing is
  stored.

### China-side configuration

New settings (`internal/config`); the defaults are unchanged, so the US copy and development
behave as before:

| Variable | Default | China copy |
|---|---|---|
| `SYN_RELAY_URL` | empty (no relay) | `https://relay.heros-agent.space` |
| `SYN_RELAY_SECRET` | | in the `synagent` secret |
| `SYN_GOOGLE_CERTS_URL` | relay `/google/certs`, else Google | set explicitly |
| `SYN_GOOGLE_TOKEN_URL` | relay `/google/token`, else Google | set explicitly |
| `SYN_GOOGLE_PLAY_API_URL` | the relay, else `https://androidpublisher.googleapis.com` | set explicitly |
| `SYN_EXPO_PUSH_URL` | relay `/expo/push`, else Expo; `off` disables | set explicitly |
| `SYN_READ_ONLY` | `false` | (the US copy during the move) |

The service account's JWT is always addressed (`aud`) to `https://oauth2.googleapis.com/token`,
wherever the request is sent. The client that calls Google and Expo signs only requests whose
URL is under `SYN_RELAY_URL`, so the secret never goes anywhere else.

`SYN_GOOGLE_CLIENT_ID` (the OAuth web client id, the same value as the app's
`EXPO_PUBLIC_GOOGLE_WEB_CLIENT_ID`) and `SYN_GOOGLE_PLAY_SERVICE_ACCOUNT` move from the US
secrets to the China `synagent` secret. The Android app makes no browser requests, so CORS
doesn't apply, and it declares no Android App Links, so no `assetlinks.json` is needed.

## Where data lives

| Data | Before | After |
|---|---|---|
| US accounts (profile, sessions, credits, matches, plans, memories, referrals, notifications, …) | US Postgres | China Postgres |
| Chats with Suki and between people | US MongoDB `synagent` | China MongoDB `synagent` |
| Photos and plan pictures | S3 `synagent-photos-373468206837` | China node disk, `/photos` volume, same keys |
| China accounts | China | China (unchanged) |
| Relay | — | nothing stored; an in-memory nonce cache |
| Mail | US `heros` mail service | unchanged; the China copy has no SMTP yet (see open items) |

## Existing US users

**What the peer link does today** (`internal/httpapi/peer.go`): each account lives in one copy.
A session token says where (`cn.` prefix for China); the other copy forwards that person's
requests there. Signing in by address tries the other copy when this one doesn't know the
address; sign-up asks it whether the address is taken (by hash); Google/WeChat sign-in asks it
for a session when the identity is theirs. So today a US user using the China server would be
proxied, request by request, to the US copy. That needs the full US copy (databases included),
which is going away, so the peer link can only bridge the move, not replace it.

**Chosen path: both.** The peer link keeps US users working through China until the cutover, and
`cmd/migrate-us-to-cn` then copies their data into China (approved by the owner). After that:

- Moved accounts keep their ids, so Play purchases (tagged with a hash of the user id) still
  match, and their existing sessions keep working: the China copy now serves a session it holds
  itself even if the token has no `cn.` prefix, instead of forwarding it. No data rewrite is
  needed for the region: it lives only in token prefixes and the peer link.
- Signing in with Google or by address finds the account locally first, so nothing bounces to
  the US.

### The migration tool

`migrate-us-to-cn copy|verify` (`cmd/migrate-us-to-cn`, `internal/migrate`). Also built into the
app image as `/migrate-us-to-cn`.

- **Postgres:** every table in `public` and `hidden` both sides have, read as text and written
  with the target's types (exact for every type), parents before children, in one transaction.
  User data is upserted by primary key (an unchanged row isn't touched); shared tables (place
  cache, plan pictures, ban list) keep China's row if there is one. Skipped: `schema_migrations`,
  `auth_failures` (throttling), `outbox` (queued US mail; sending it from China would repeat it).
  The tool refuses to run if the source has a migration the target lacks.
- **Numeric ids:** bigserial ids (notifications, events, ledger, …) collide between copies, so US
  ids move by a fixed 1,000,000,000,000, along with every column pointing at them (foreign keys,
  and `episode_summaries.upto_event_id`). Fixed, so re-runs land on the same rows; small enough
  to stay exact in JavaScript. Afterwards each China sequence moves past the moved ids, so newer
  rows still get higher ids.
- **MongoDB:** every collection, by `_id`, replacing only documents that differ, for threads whose
  owner (a conversation, match or group plan) is in the target.
- **Photos:** `photos.s3_key` of moved accounts and `scenes/<key>.jpg` of ready plan pictures,
  copied from the bucket (or a directory) to the China photo directory under the same key, unless
  already there with the same bytes. Voice isn't stored (only `tts_usage` counts, which move);
  invite posters are drawn on request.
- **Conflicts:** if a US account's address, or its Google/WeChat sign-in, already belongs to a
  China account, **the China account keeps it and the US account doesn't move**, with everything
  that belongs to it. Nobody is merged into another account by guesswork. The report lists these
  (`NOT MOVED: user <id> (a***@domain): …`) for support to resolve by hand; the peer link has
  prevented such duplicates since it existed, so expect none or few. Any other unique value taken
  in China (an invite code, say) leaves that one row out and counts it under `conflict`.
- **`--dry-run`:** does everything inside a Postgres transaction that is rolled back, and writes
  no documents or files, so its counts are exact.
- **`--since <RFC 3339>`:** only rows with any timestamp at or after it, messages created or read
  since, and photos added since. Deletions in the US aren't carried over by any mode.
- **`verify`:** compares every row (after the id shift), document and file between the two sides:
  `matched`, `differ`, `missing`, and exits non-zero unless all is equal. Accounts not moved for a
  conflict are counted under `skipped`, not `missing`.
- **Report:** a table per table/collection: `source inserted updated unchanged skipped conflict
  orphan matched differ missing`; `--report file.json` writes it as JSON too.

Never run `copy` again after the cutover: it would overwrite what people changed in China since
with the frozen US data.

## Runbook

Nothing here has been run. It moves personal data from the US to China; the owner approved that
on 2026-12-08.

### 0. Merge and deploy this change to the US copy

The US copy needs this build for `SYN_READ_ONLY`. Merging to `main` deploys it as usual
(`release.yml`). The China copy is deployed by hand in step 3.

### 1. Secrets (names only; values never go in the repo)

Generate one relay secret, for example `openssl rand -hex 32`, and put the same value in both:

- **AWS Secrets Manager:** secret `synagent/relay`, property `SYN_RELAY_SECRET`.
- **China node**, the `synagent` secret in namespace `synagent`: add `SYN_RELAY_SECRET`,
  `SYN_GOOGLE_CLIENT_ID` and `SYN_GOOGLE_PLAY_SERVICE_ACCOUNT` (the last two are today's
  US values, from `synagent/prod`). Do it from files so values stay out of shell history, for
  example on the node:

  ```
  k3s kubectl -n synagent get secret synagent -o json > /root/synagent-secret.json   # backup
  k3s kubectl -n synagent patch secret synagent --type merge \
    -p "{\"stringData\":{\"SYN_RELAY_SECRET\":\"$(cat /root/relay-secret)\"}}"
  k3s kubectl -n synagent patch secret synagent --type merge \
    -p "{\"stringData\":{\"SYN_GOOGLE_CLIENT_ID\":\"$(cat /root/google-client-id)\"}}"
  k3s kubectl -n synagent patch secret synagent --type json -p \
    "[{\"op\":\"add\",\"path\":\"/data/SYN_GOOGLE_PLAY_SERVICE_ACCOUNT\",\"value\":\"$(base64 -w0 /root/play-sa.json)\"}]"
  shred -u /root/relay-secret /root/google-client-id /root/play-sa.json
  ```

### 2. The relay (before the China deploy)

1. DNS: `relay.heros-agent.space` A record to the AWS node's public IP (Route53, the same zone as
   `match.heros-agent.space`, as in `deploy/bootstrap-aws.sh`).
2. Deploy: run the **US relay** workflow, or locally
   `INSTANCE=i-05f4712279b04fac5 deploy/us-relay/deploy.sh --dry-run`, then without `--dry-run`.
   It checks `https://relay.heros-agent.space/healthz` answers 200 and an unsigned
   `/google/certs` answers 401.

### 3. The China copy

`CN_HOST=root@121.43.114.65 CN_KEY=~/.ssh/suki_cn deploy/cn/deploy.sh`. It refuses to deploy
if the `synagent` secret lacks `SYN_RELAY_SECRET` (and warns about the Google keys). Check with
a debug build of the app pointed at `https://suki.zhiyuwujie.top`: Google sign-in, a Play test
purchase (license tester), and a push. The relay's log shows `certs`, `token`, `play.get`,
`play.consume` and `push` with status 200 (204 for a consume).

### 4. Rehearsal

Open the tunnels (step "Tunnels" below), then:

```
export MIGRATE_SOURCE_PG='postgres://…@127.0.0.1:15432/synagent?sslmode=disable'
export MIGRATE_TARGET_PG='postgres://…@127.0.0.1:25432/synagent?sslmode=disable'
export MIGRATE_SOURCE_MONGO='mongodb://…@127.0.0.1:15017/?authSource=admin&directConnection=true'
export MIGRATE_TARGET_MONGO='mongodb://…@127.0.0.1:25017/?authSource=admin&directConnection=true'
export AWS_PROFILE=…            # can read s3://synagent-photos-373468206837
go run ./cmd/migrate-us-to-cn copy --dry-run \
  --photos-from s3://synagent-photos-373468206837 --photos-to ./cn-photos --report dry-run.json
```

Read the `NOT MOVED` lines and the `conflict`/`orphan` columns. Then a first real copy, while
the US copy still runs (it is safe: the final pass catches up):

```
date -u +%Y-%m-%dT%H:%M:%SZ > first-copy-started     # for --since later
go run ./cmd/migrate-us-to-cn copy \
  --photos-from s3://synagent-photos-373468206837 --photos-to ./cn-photos --report copy-1.json
```

and push the photos up (see "Photos" below).

### 5. Cutover

1. **Freeze the US copy** (read-only: every change is refused with a "moving" message, reads
   work, no workers run):

   ```
   INSTANCE=i-05f4712279b04fac5 deploy/ssm.sh 'k3s kubectl -n synagent set env deploy/synagent-web deploy/synagent-worker SYN_READ_ONLY=true &&
     k3s kubectl -n synagent rollout status deploy/synagent-web && k3s kubectl -n synagent rollout status deploy/synagent-worker'
   ```

   Set the repository variable `US_APP_RETIRED=true` now, so a merge can't redeploy the US copy
   without the flag.
2. **Final delta:**

   ```
   go run ./cmd/migrate-us-to-cn copy --since "$(cat first-copy-started)" \
     --photos-from s3://synagent-photos-373468206837 --photos-to ./cn-photos --report copy-final.json
   ```

   A change that touched no timestamp column, and deletions, aren't in a delta. If verify (next)
   shows `differ` or `missing`, run the same command without `--since`: it is idempotent, and
   with the US frozen there is no race.
3. **Verify:** `go run ./cmd/migrate-us-to-cn verify --photos-from s3://synagent-photos-373468206837 --photos-to ./cn-photos --report verify.json`
   (after pushing the photos, with `--photos-to` pointing at the same local copy). It must exit 0.
4. **Remove the peer link on the China copy:** delete `SYN_PEER_URL` and `SYN_PEER_SECRET` from
   its `synagent` secret and restart `synagent-web`. From here the China copy runs alone.
5. **Ship the Play build pointing at China:** run the **Play bundle** workflow
   (`EXPO_PUBLIC_API_URL=https://suki.zhiyuwujie.top`), upload the `.aab` in Play Console.
6. **Keep the US copy read-only for N days** (suggested 14): older app builds still talk to it
   and can read their data, and anything missed can be recovered.
7. **Remove it:** delete namespace `synagent` on the AWS node (`k3s kubectl delete ns synagent`),
   which removes the app, its databases and its secrets. Keep `heros` (mail) and
   `synagent-relay`. Then, when no longer needed, the S3 photo bucket, the backups bucket and
   `synagent/prod` in Secrets Manager. Take a final `pg_dump`/`mongodump` first if you want an
   archive, and decide how long it is kept.

Order relative to the relay: the relay (step 2) goes before the China deploy (step 3), which goes
before any Play build points at China (cutover step 5). The relay stays after the US copy is
removed.

### Tunnels

US (AWS, through SSM; the node has no SSH):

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

The connection strings' users and passwords are each copy's `SYN_DATABASE_URL` and
`SYN_MONGO_URL` (US: `synagent/prod` in Secrets Manager; China: the `synagent` secret), with the
host and port replaced by the tunnel's. Stop the port-forwards afterwards (`pkill -f port-forward`
on each node).

### Photos

`--photos-to ./cn-photos` writes a local tree with the app's keys. Copy it into the China photo
volume and give it to the app's user:

```
PV=$(ssh -i ~/.ssh/suki_cn root@121.43.114.65 "k3s kubectl -n synagent get pvc photos -o jsonpath='{.spec.volumeName}'")
DIR=$(ssh -i ~/.ssh/suki_cn root@121.43.114.65 "ls -d /var/lib/rancher/k3s/storage/${PV}_synagent_photos")
rsync -a -e "ssh -i ~/.ssh/suki_cn" ./cn-photos/ "root@121.43.114.65:$DIR/"
ssh -i ~/.ssh/suki_cn root@121.43.114.65 "chown -R 65532:65532 $DIR"
```

## Open items for the owner

- **The China copy runs the China edition.** With `SYN_REGION=cn` the server uses the China
  wording and Suki's "finding company" persona (`i18n.UseChinaEdition`, `persona.ChinaEdition`),
  and serves the China legal pages, for everyone it serves, the Play app included. The Play
  listing and the moved US users currently get the dating product. Decide whether that's
  acceptable or the edition should follow the client; this change doesn't alter it.
- **Mail.** The China copy has no SMTP settings, so it logs emails instead of sending them:
  sign-up verification codes and password resets for Play users who use email (Google sign-in is
  unaffected). It needs a mail provider reachable from China (`SYN_SMTP_*`).
- **Other clients on `match.heros-agent.space`.** The web app (`/app`), the sideload APK
  (`packages.yml`, `eas.json` preview), the iOS build (`ios.yml`) and `DOWNLOAD_PAGE` in
  `mobile/src/lib/appUpdate.ts` still use the US domain, and stop working when the US copy is
  removed. They were out of scope here. The Play build doesn't use `DOWNLOAD_PAGE` (Play updates
  itself).
- **Privacy policy.** Users' data now lives in mainland China, and notifications and purchase
  checks pass through a US relay; the policy served at `/legal/privacy` (China edition) and the
  Play data-safety form should say so.
