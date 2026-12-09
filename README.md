# api-gatewahy

The MTGBAN API gateway. It fronts the per-game BAN price APIs behind one
bearer key per customer, valid across every game the customer's plan
covers, instead of the per-game signed links the website mints today.
Requests carry the customer's key; the gateway resolves it against
entitlements in Postgres, mints a short-lived backend signature for the
target game, and reverse-proxies to that game's own API host.

Accounts, keys, and entitlements are managed by operators through this
binary's admin subcommands in phase 1. Phase 2 adds Stripe billing so
entitlements are written directly from checkout and webhooks, and phase 3
adds the customer portal for self-service signup and account management.
The gateway also runs a background prober (which also pings the database,
alerting Discord on a state change in either), a daily usage summary posted
to Discord, and cache invalidation over Postgres LISTEN/NOTIFY so key and
entitlement changes take effect without a restart.

## Public API

Base URL: `https://api.mtgban.com/v1/{game}/`, forwarding to that game's
`/api/mtgban/...` paths (retail, buylist, all, sealed, sets, stores,
search). `https://api.mtgban.com/v2/{game}/` forwards the same paths to
the game's `/api/v2/...`, the price API keyed by finish and condition,
plus `singles.json` and `singles/...`, of which `all` is an alias,
`graded.json` and `graded/...`, slabs, which need the `graded` mode,
`finishes.json`, the finish list, price history at `history...`,
which needs the `history` mode, and the newspaper's reports at
`newspaper/reports.json` and `newspaper/{report}.json` or `.csv`, which
need the `newspaper` mode beside a store scope. A history or newspaper
answer is one key's own read, so every response the site sends on those
routes carries `Cache-Control: private` and a shared cache never serves
one key's paid answer to another; its `max-age`, `ETag` and
`Last-Modified` pass through, so a client still revalidates. The
gateway's own refusals and errors there carry no `Cache-Control`.
Only `GET` is accepted; any other method under `/v1/` or `/v2/` is 405.

Authenticate with either:

1. `Authorization: Bearer ban_live_...`, the form to use in production.
2. `?key=ban_live_...`, a convenience for curl and for spreadsheet tools
   that cannot set a header. The key travels in the URL, so it lands in
   access logs, proxy logs, and browser history; prefer the header wherever
   the caller can send one.

A key's prefix records the kind of access the account had when the key was
minted: `ban_live_` for a paid plan and `ban_demo_` for a trial or manual
access. Both kinds work the same way, the kind is stored with the key, and an
admin can see it on the account page. The gateway still accepts keys minted
with the old `mtgban_live_` prefix.

A request with neither returns 401. Errors are JSON:

```json
{"error": "plan does not include game", "game": "pokemon"}
```

| Status | Meaning |
| --- | --- |
| 401 | Missing, malformed, revoked, or unknown key, or the account is suspended. |
| 403 | Key valid, but the plan lacks the game, has no store scope, or lacks the mode, or lacks the history lookback. Body names which. |
| 404 | Unknown game or path. |
| 405 | A method other than `GET` under `/v1/` or `/v2/`. |
| 429 | Three sources: per-IP before the key is read (`Retry-After: 1`), per-account once it resolves (carries `RateLimit-Limit`), or an upstream 429 passed straight through, which, like 304, is not JSON. |
| 400, 404 and 503 on `/v2/{game}/history...` and `/v2/{game}/newspaper/...` | The endpoint's own answer, passed through with its body and headers (`ETag`, `Retry-After`, and `Cache-Control` made `private`, as on every history and newspaper answer). |
| 502 | Upstream unreachable or misconfigured, rejected the gateway's signature, or returned any status outside 2xx except 304 and 429 (redirects included), except on history and newspaper routes, whose 400, 404 and 503 pass through; 401 and 403 are never passed through, history and newspaper routes included. |
| 503 | Database unavailable or the lookup timed out, and the key was not in cache. |
| 504 | Upstream exceeded the timeout. |

Meta endpoints, unauthenticated: `/healthz` (liveness only: 200 whenever the
process is serving and at least one game is configured, with no database
check, so a DB blip cannot get the container restarted and its resolver
cache wiped; the background prober reports database health as a Discord
alert instead) and `/v1/games.json` (the configured game names), also served
as `/v2/games.json` so a v2 client needs nothing from v1.

## Customer pages

When `GATEWAY_SESSION_SECRET` is set the gateway also serves the customer
portal on the same host. Game sites render the pricing page and hand off
here; every page links back to the site the customer came from. Portal
pages send `X-Frame-Options: DENY`, `Content-Security-Policy: frame-ancestors
'none'`, and `Referrer-Policy: no-referrer`; `/static/portal.css` is the
only static asset.

| Route | Auth | Purpose |
| --- | --- | --- |
| `GET /` | none | Redirects to `pricing_url`. |
| `GET /checkout` | none | Receives the plan from a game site's configurator; shows login or the confirm page. |
| `POST /checkout` | session + CSRF | Creates the Stripe Checkout Session. |
| `GET /checkout/success`, `/checkout/cancel` | session (success only) | Landing after Stripe. |
| `GET /login`, `POST /login`, `GET /login/{token}`, `POST /login/{token}` | none | Magic-link sign-in; links live 15 minutes. `GET /login/{token}` confirms and `POST /login/{token}` signs in; the link is consumed on the sign-in POST. |
| `POST /logout` | session + CSRF | Clears the cookie and bumps the account's session epoch, so every cookie issued before it stops working. |
| `GET /account`, `POST /account/keys`, `POST /account/keys/{id}/revoke`, `POST /account/plan`, `GET /portal` | session (+ CSRF on POST) | Keys, usage, entitlements, Stripe portal, plan change. |
| `GET /trial`, `POST /trial`, `GET /session`, `POST /session` | signed handoff token | `GET /trial` and `GET /session` show a confirm page; `POST /trial` grants the Patreon trial and `POST /session` signs in. Each handoff token is single-use (its nonce is burned on accept). |
| `GET /admin/...` | session, email in `admin_emails` | Accounts, entitlements, invites, usage, reconcile. The usage page also shows usage per key by day, and the paths a key requests. Each account page shows an activity log of admin actions taken on it, from the web admin and from the CLI alike. |

The admin section's seven `POST` routes (status, note, key revoke,
entitlement add, entitlement end, invite, and reconcile) all go through
`withAdmin`, which checks the session and the CSRF token the same way
`withSession` does for everyone else.

The account page asks for a label on every key and holds an account to at most
five unrevoked keys; `key create` is the operator escape hatch and skips
both rules. The request limit applies to the account, so extra keys do not add
throughput.

Sessions are a signed cookie (`ban_session`, 30 days, host-only); suspending
an account ends its sessions on the next request. The trial lasts
`trial_days` (15 by default) of every store and every mode but history
(newspaper included), for every configured game, once per Patreon email every 180
days; a reminder mails three days before it ends. Rotating
`GATEWAY_SESSION_SECRET` signs everyone out, which is the emergency
logout. Cookies issued before purpose binding are rejected once, signing
everyone out and dropping any saved checkout.
A Patreon handoff token names the game site that minted
it and is verified with that game's `secret` from `games`, the same value
the site keeps under `api_user_secrets["gateway@mtgban.com"]`, so the
handoff needs no secret of its own. Token-consuming posts (`/login/{token}`, `/trial`,
`/session`) are accepted only from the gateway's own origin, checked in
order from `Sec-Fetch-Site`, then `Origin`, then `Referer`, so a foreign
page cannot sign a visitor into someone else's account; the sign-in email
form (`POST /login`) has the same requirement. An account can create at
most 10 keys per hour, and the sign-in link form at most
`login_links_per_hour` (5 by default) per IP and per email; both caps are
counted in the gateway's own memory, so they are exact only because it
runs as a single instance (see Configuration).

## Admin subcommands

All admin subcommands take `-config <path>` (or `BAN_CONFIG_PATH`). The flag
may appear anywhere in the command line, before or after the verb:
`account add -config config.json -email x@example.com` and
`account -config config.json add -email x@example.com` are the same command.

`account add | suspend | reinstate | list`

- `add -email -note`: creates an account.
- `suspend -email`, `reinstate -email`: flips status between `active` and
  `suspended`.
- `list`: table of every account.

`key create | revoke | list`

- `create -email -label`: prints the plaintext key once.
- `revoke -prefix`: revokes by the prefix shown in `key list`.
- `list -email`: table of an account's keys.

`grant add | end | list`

- `add -email -games -stores -modes -lookback -until -note`: `-games` is a
  comma-separated game list, each name one of the games in the config,
  `-stores` is `ALL_ACCESS`, `BASE_ACCESS`, or a comma-separated list of
  backend store shorthands, `-modes` is a comma-separated subset of
  `retail,buylist,sealed,graded,newspaper` (`newspaper` needs `-stores` like any
  price mode), or `history` alone, which takes no `-stores`
  and needs `-lookback <days>` (1 to 3650), `-until` is `YYYY-MM-DD`
  (open-ended if omitted) and must be in the future. Operators type
  shorthands exactly as the backend spells them, for example `TCGLow` or
  `CK`; they are
  case-sensitive and only their syntax is checked (no spaces inside a
  shorthand), so a typo grants nothing rather than failing. The admin
  page's manual entitlement form works the same way, with a lookback
  field.
- `end -id`: ends a manual or trial entitlement by id as of now. A Stripe row is
  refused: cancel it in Stripe, or `account suspend` for an immediate cut-off.
- `list -email`: table of an account's entitlements, with each history
  row's lookback.

`usage`: `-since -until -email`, dates as `YYYY-MM-DD`; since must not be
after until. Defaults to the last 30 days, all accounts; an `-until` more
than 30 days back needs an explicit `-since` too, or since defaults past it
and the command fails. Prints requests, bytes, and errors by account and
game.

### Billing subcommands

These need `STRIPE_SECRET_KEY` in the environment.

`catalog seed [-dry-run]`: creates or updates one Stripe Product per catalog package and
add-on and one Price per item and interval, looked up by `lookup_key`
(`starter_monthly`, `extra_game_quarterly`, ...). Rerunning is a no-op unless
the catalog changed; a changed amount creates a replacement Price and archives
the old one. An add-on whose catalog `first_monthly` is set is stepped: it is
seeded as one graduated tiered Price per interval, tier one `up_to` 1 at the
first amount for the period and tier two open at the repeat amount. The seed
reads the price list with `data.tiers` expanded so it can see the tiers, and a
changed step, or a flat Price under a stepped spec or the reverse, is drift
like a changed amount: replaced and archived. Run it in test mode and again in
live mode. Run it with a catalog that lists the `history` package only after
this version is deployed: a history subscription's webhook cannot reconcile
before the gateway accepts scope-less history rows. The same holds for a
catalog that lists the `newspaper` add-on: seed it only once the gateway that
knows the `newspaper` mode is deployed, or a bought add-on reconciles into a
mode the gateway refuses. `-dry-run` prints the same lines prefixed
"would be" and writes nothing, so run it first in live mode. Either form
also lists as `orphaned` every active Price on a catalog product that has
no lookup key, such as a replacement whose archive failed; no seed
revisits those, so archive them in the dashboard.

`checkout link -email -package [-games] [-stores] [-interval] [-invite]`:
prints a hosted Checkout URL for the account. `-games` defaults to `magic`
but is not forced into the list; pass a different value, for example
`-games pokemon`, and magic is left out of the plan. `-stores` applies to
`starter` only and lists store
family keys (`ck,scg`), resolved as described under
[Store families](#store-families); the package's bundled family is added on its own.
`-interval` defaults to `monthly`; `quarterly` needs `-invite` with a token
from `invite create`. The account must already exist (`account add`).

`invite create -interval quarterly [-email] [-days 14] [-note]`: prints a
one-time token, optionally bound to an email, that unlocks a non-public
interval for one checkout. The token is consumed when the Checkout Session is
created, and handed back if that creation fails. Landing on the cancel page
expires the session at Stripe first; the token comes back only once Stripe
confirms the expiry, so a session left open cannot be paid with a token that
was also reused. A session abandoned without the cancel page keeps its token
spent until Stripe expires it on its own.

`stripe reconcile [-sub sub_123]`: rebuilds the entitlement row for one
subscription, or for every subscription Stripe lists plus every active
`stripe` row Stripe no longer lists. `serve` runs the full pass nightly.

`portal link -email [-return URL]`: prints a Customer Portal URL where the
customer can update their card, see invoices, and cancel at period end.

`plan change -email -package [-games] [-stores] [-sub]`: rewrites the
subscription's items and metadata to the new plan with proration, keeping the
current interval, then reconciles. An upgrade is invoiced immediately; a
downgrade credits the next invoice instead. A declined card on an upgrade
fails the update and keeps the current plan, rather than leaving the
subscription past_due. `-games` and `-stores` start from the
subscription's current plan and change only when given, so a magic+pokemon
customer changing package alone keeps pokemon. The current stores carry over
only onto a package that still takes a store list; switching to one that
does not (`all_stores`, `all_data`) drops them even without `-stores`, and a
given `-stores` always wins. `-sub` is only needed when the account has more
than one active Stripe subscription. History is a plan of its own; an
account holds one subscription, so choosing history replaces a price plan
and the change confirmation says so. A bought mode add-on (`newspaper`)
carries over from the subscription's metadata onto a package it applies
to, and is dropped onto one it does not (`history`).

`serve -config`: runs the gateway HTTP server.

`version`: prints the build version.

## Configuration

JSON, named by `-config` or `BAN_CONFIG_PATH` (a `b2://` path needs
`BAN_CONFIG_KEY` and `BAN_CONFIG_SECRET`). See `config/config.go`.

| Key | Default |
| --- | --- |
| `port` | `8080` |
| `instance_name` | `api-gatewahy` |
| `link` | `http://www.mtgban.com` |
| `client_ip_header` | `DO-Connecting-IP` |
| `public_url` | `https://api.mtgban.com` |
| `gateway_email` | required, no default |
| `apiaccess_config` | required, no default |
| `observability_config` | (none, observability disabled) |
| `discord_api_notif_hook` | (none, alerts disabled) |
| `games` | required, no default |
| `cache_ttl_seconds` | `60` |
| `stale_grace_seconds` | `600` |
| `lookup_timeout_seconds` | `5` |
| `per_key_requests_per_sec` | `10` |
| `per_key_burst` | `5` |
| `per_key_history_requests_per_sec` | `1` |
| `per_key_history_burst` | `5` |
| `per_ip_requests_per_sec` | `50` |
| `per_ip_burst` | `100` |
| `upstream_timeout_seconds` | `300` |
| `sig_ttl_seconds` | `300` |
| `shutdown_grace_seconds` | `60` |
| `usage_retention_days` | `395` |
| `admin_actions_retention_days` | `90` |
| `stripe.grace_days` | `10` |
| `stripe.success_path` | `/checkout/success` |
| `stripe.cancel_path` | `/checkout/cancel` |
| `pricing_url` | `https://mtgban.com/api-plans` |
| `admin_emails` | (none) |
| `mail.from` | `MTGBAN <no-reply@mtgban.com>` |
| `trial_days` | `15` |
| `login_links_per_hour` | `5` |
| `history_on_sale` | `false` |

`cache_ttl_seconds` is how long a resolved key stays cached, and
`stale_grace_seconds` is how much longer the gateway keeps serving that
cached answer while the database is failing; past the two summed, a lookup
returns 503 instead. A revoked key may therefore keep working for at most
`cache_ttl_seconds + stale_grace_seconds` during a database outage, 11
minutes on the defaults. LISTEN/NOTIFY drops the cached entry immediately
when the database is reachable.

`lookup_timeout_seconds` bounds a single store lookup; past it the lookup
is treated as an error the same as a database failure, so a cached key is
served stale and an uncached one gets 503. Raise it if a slow-but-healthy
database routinely takes longer than the default 5 seconds to answer.

`client_ip_header` names the one header the gateway and the portal trust for
the client address. It defaults to `DO-Connecting-IP`, which DigitalOcean App
Platform's ingress sets to the real peer and which a client cannot forge
because the ingress overwrites it. The header must be one the trusted edge
sets or overwrites on every request; the listener is only reachable through
that edge. If a multi-valued header such as `X-Forwarded-For` is ever
configured, the last element is used, the one a proxy that appends would have
added, never the first, which the client controls. An inbound
`X-Forwarded-For` is otherwise never read: any client can send one, and the
value ends up in `usage.client_ip` and in what the game backends rate-limit
on. A value that is not an IP literal, a zoned IPv6 literal included, falls
back to the connection's peer address, and so does an empty
`client_ip_header`, which trusts nothing but the peer. Whatever address is
resolved is the `X-Forwarded-For` the gateway sends upstream, and the
configured header itself is stripped before forwarding.

Requests are throttled per address (`per_ip_requests_per_sec`, `per_ip_burst`)
before any key is read, so a stream of forged keys cannot turn into database
lookups. The per account limit (`per_key_requests_per_sec`, `per_key_burst`)
applies after the key resolves. History routes spend their own per-account
limiter (`per_key_history_requests_per_sec`, `per_key_history_burst`);
newspaper routes spend the per-account price limiter;
`RateLimit-Limit` names the rate of the limiter applied, rounded up to a
whole request. Usage rows are buffered and dropped rather than blocking a
request when the buffer is full;
the drop count is logged each flush interval.

The App Platform app runs a single instance, and the code relies on it.
The daily jobs (the usage summary, the nightly reconcile, the trial
reminders) run once, and every limit is kept in that one process: the
per-hour limits (10 keys per account, `login_links_per_hour`) and the
per-second request limits above are global, not per instance, and the
per-hour counters reset on a deploy. Reconciles of one subscription (its
webhooks, a plan change, the nightly pass) take a lock in the process, so
they apply one at a time; the CLI's `stripe reconcile` and `plan change`
run in a separate process and are not serialized with `serve`. A second
instance would run each job twice and multiply each limit.

`shutdown_grace_seconds` is how long a shutdown waits for in-flight requests
after SIGTERM, and any request still running when it expires is logged and
cut off. A download may run for `upstream_timeout_seconds`, so with the
defaults, a 60s grace against a 300s timeout, a slow download started just
before a deploy is dropped and the customer has to retry. An operator who
needs 300s downloads to survive a deploy has to raise the platform's own
termination grace to cover them (DigitalOcean App Platform allows up to
120s, which still leaves a gap) or lower `upstream_timeout_seconds` to fit
inside the grace. The defaults keep long downloads working outside deploys
and accept the loss during one.

`apiaccess_config` and `observability_config` are Postgres connections:
`host`, `port`, `user`, `password`, `dbname`, `sslmode`, plus optional pool
tuning (`readonly`, `max_open_conns`, `max_idle_conns`,
`conn_max_lifetime_seconds`). `readonly` has no effect on either: both
accept it so the key parses, and both ignore it, since the gateway only
writes to them. `games` maps a game name to
`{"upstream": "https://...", "secret": "..."}`; the secret must match the
value under that game's `api_user_secrets["gateway@mtgban.com"]`.
The gateway creates nothing in `observability_config`'s database: the
website owns that schema. Its role there needs `CONNECT` on the database,
`USAGE` on the schema and `INSERT` on `events`. A missing grant does not
stop the gateway: it shows only as `observability: insert batch` lines in
the log and as failed events in the daily summary. `instance_name` labels the
gateway's rows in `events`, and must not be `shared`, which the website
reserves.

The gateway owns its schema in `apiaccess_config`'s database, eleven
tables: `accounts`, `api_keys`, `entitlements`, `usage`, `invites`,
`stripe_events`, `magic_links`, `trials`, `handoff_nonces`,
`admin_actions`, and `schema_migrations`, which records the numbered
migrations in `apiaccess/migrations.go` that have run. Each migration runs
once. At startup every pending one runs inside a single transaction under
an advisory lock with a 5 s `lock_timeout`, so a boot that cannot get its
locks fails rather than queueing behind live traffic, and a failed boot
applies nothing. `schema_migrations` is created only when it is missing,
so the database role needs `CREATE` on the schema on the first boot after
the deploy that introduced it and on any boot that carries a new
migration, and on no other (the `apiaccess_app` role already has it).
After posting the daily summary at 00:05 UTC the gateway prunes `usage`
past `usage_retention_days`, `stripe_events` 30 days after they arrived,
`invites` 30 days after they expired, used or not, and `admin_actions`
past `admin_actions_retention_days` (`0` keeps them forever);
`magic_links` and `handoff_nonces` clear their own expired rows as they
are written.

`public_url` is where customers land after Stripe Checkout:
`stripe.success_path` and `stripe.cancel_path` are joined onto it.
`stripe.grace_days` is how long a `past_due` subscription keeps its access
past the start of the period it failed to pay for; `0` ends access at that
period's start. Stripe's own dunning emails and Smart Retries cover the
customer-facing reminders during that window.

## Environment variables

- `BAN_CONFIG_PATH`, `BAN_CONFIG_KEY`, `BAN_CONFIG_SECRET`: config location
  and B2 credentials when `-config` is not given.
- `APIACCESS_TEST_DSN`: Postgres DSN for the `apiaccess` and `billing`
  packages' DB tests; tests skip when it is unset. These packages share one
  scratch database, so run `go test -p 1 ./...` when the DSN is set. CI sets
  it against a `postgres:16` service and runs those tests on every push and
  pull request.
- `STRIPE_SECRET_KEY`: enables billing. `serve` mounts `/stripe/webhook` and
  runs the nightly reconcile only when it is set; the billing subcommands
  require it. Never put it in the config file.
- `STRIPE_WEBHOOK_SECRET`: the signing secret of the dashboard webhook
  endpoint. Required by `serve` when `STRIPE_SECRET_KEY` is set.
- `STRIPE_TEST_KEY`: a `sk_test_` key for the `billing` package's Stripe
  tests; tests skip when it is unset.
- `GATEWAY_SESSION_SECRET`: turns the customer pages on; at least 32
  characters. Signs the session, pending-checkout, and CSRF tokens.
- `MAIL_SMTP_HOST`, `MAIL_SMTP_PORT` (587), `MAIL_SMTP_USER`,
  `MAIL_SMTP_PASS`: SMTP for sign-in links and notices, STARTTLS except on
  port 465, which is implicit TLS. With no host, mail is written to the
  log instead, sign-in links included, which is only acceptable while no
  customer can reach the host.

## Running locally

The gateway needs a running game backend to proxy to. Against a local
website checkout:

1. Add `"gateway@mtgban.com": "<a secret>"` to that game's
   `api_user_secrets` and start the website with `-sig`.
2. Write a local `config.json` (gitignored) with `gateway_email`,
   `apiaccess_config` pointing at a scratch Postgres database, one entry
   under `games` whose `upstream` is `http://localhost:<website port>`
   and whose `secret` matches the one added above, and `link` set to that
   same `http://localhost:<website port>` (the website substitutes
   localhost for its own link when not serving from an mtgban.com host, so
   the gateway must mint signatures against the same link).
3. Create an account, grant it access, and mint a key:

   ```bash
   go run . account add -config config.json -email smoke@example.com
   go run . grant add -config config.json -email smoke@example.com \
     -games magic -stores ALL_ACCESS -modes retail,buylist,sealed
   go run . key create -config config.json -email smoke@example.com
   ```

4. Run the gateway and call it:

   ```bash
   go run . serve -config config.json &
   curl -s -H "Authorization: Bearer <key>" localhost:8080/v1/magic/stores.json
   ```

## Docker

```bash
docker build -t api-gatewahy:dev .
docker run --rm api-gatewahy:dev version
```

`CMD` is `serve`; pass `-config` or set `BAN_CONFIG_PATH` at runtime.

## Deploying

The DigitalOcean App Platform app builds this repo's `Dockerfile` from
`master`, region SF3, HTTP port 8080, health check `/healthz`, domain
`api.mtgban.com`, with `BAN_CONFIG_PATH`, `BAN_CONFIG_KEY`, and
`BAN_CONFIG_SECRET` set as encrypted env vars pointing at the production
config. Pushing a tag `vX.Y.Z` (or running the workflow manually) triggers
`.github/workflows/deploy.yml`, which installs `doctl` and runs
`doctl apps create-deployment` against the app recorded in the
`DO_APIGATEWAY_APP_ID` repo secret. The deployment builds master's head
whatever ref started it, so the workflow refuses any commit that is not
master's head, and waits up to 20 minutes for CI on that commit to pass
before deploying. Tag a commit once it is master's head.

The website module is pinned by commit, to a commit on the website's
`master`. The website rebase-merges its pull requests, which gives every
commit a new SHA, so a commit pinned from a PR branch is not the one that
lands. While a change spans both repos, build against a local website
checkout with `go work init . <path to mtgban-website>` (`go.work` is
gitignored) and re-pin once the website PR merges. The website's
[`docs/api-gateway-dependency.md`](https://github.com/mtgban/mtgban-website/blob/master/docs/api-gateway-dependency.md)
covers what the gateway imports from it, why, and which side deploys first.

### Backend contract

A game backend can still answer a bad gateway signature with HTTP 200 and a
JSON body of `{"error": "invalid signature"}` or
`{"error": "invalid or expired signature"}`, so the gateway sniffs the first
bytes of a 200 JSON response for `"error": "invalid` and turns that case into
a 502 rather than passing a success status with an error body to the
customer. That sniffer stays until every site deploys the status change
below.

The website now answers a refused or expired gateway signature with HTTP 401
(`invalid or expired signature`) and a key missing the required mode with
403. The history and newspaper pass-through excludes both, so a signing or
mode misconfiguration surfaces as a logged gateway 502 rather than reaching
the customer as their own refusal.

## Stripe

Billing is on when `STRIPE_SECRET_KEY` and `STRIPE_WEBHOOK_SECRET` are set.
`serve` then mounts `POST /stripe/webhook`, serves plain confirmation pages
at `stripe.success_path` and `stripe.cancel_path`, and runs
`stripe reconcile` for every subscription at 03:00 UTC, posting the summary
to Discord.

The webhook verifies the `Stripe-Signature` header, records the event id in
`stripe_events` so a redelivery is a no-op, finds the subscription the event
is about, and rebuilds that subscription's entitlement row from Stripe's
current state. It never reads plan data from the event body, so it accepts
events of any API version. A failed reconcile answers 500 and drops the
event's ledger row, and Stripe retries.

Dashboard setup, once per mode (test, then live):

1. `api-gatewahy catalog seed` to create the products and prices. A price
   change also moves the website pin and the site's pricing page; for the
   order those go in, and why, see the stepped add-ons release in
   [docs/release-1270.md](docs/release-1270.md).
2. Developers, Webhooks: add an endpoint for
   `https://api.mtgban.com/stripe/webhook` subscribed to
   `checkout.session.completed`, `customer.subscription.created`,
   `customer.subscription.updated`, `customer.subscription.deleted`,
   `invoice.paid`, and `invoice.payment_failed`. Copy its signing secret
   into `STRIPE_WEBHOOK_SECRET`.
3. Settings, Billing, Customer portal: allow payment method updates, invoice
   history, and cancellation at period end. Do not allow plan switching; the
   plan lives in subscription metadata that the portal would not update.
   Plan changes go through `plan change`.
4. Settings, Billing, Subscriptions and emails: turn on Smart Retries and the
   failed-payment emails, which are the customer-facing reminders during the
   `stripe.grace_days` window. Set the retry window's end action to cancel
   the subscription: `stripe.grace_days` only gates API access, so until the
   old subscription actually ends in Stripe the customer cannot buy a new
   plan, however long the retries run.

Every entitlement Stripe writes has `source = stripe` and `external_ref` set
to the subscription id; `grant list` shows them beside manual grants.

### Store families

The pricing page submits store family keys, one `stores` value per picked
family (`stores=ck&stores=scg`), and the gateway's change
plan link carries them comma-joined. A family is one store, keyed by its
scrapers' `ScraperInfo.Family` lowercased. The gateway keeps no store
list of its own: each game site serves its families publicly at
`GET /api-plans/stores.json` on the origin of that game's `games.<game>.upstream`,
as `{"game", "implied": [...], "stores": [...]}`, where each family is
`{"key", "name", "shorthands"}`. The starter package's `bundled_store` in
the site's price list (`"TCG"`) names the family every starter plan
includes; the gateway finds it under `implied` or `stores`, and it is never
a pick.

At checkout, on the confirm page, at plan change, and when the webhook or the
nightly reconcile writes an entitlement, the gateway fetches that list for
every game in the plan (five second timeout) and caches it per game for five
minutes; callers that arrive while a game's list is being fetched wait for
that one fetch. When a refresh fails it keeps serving the last list it had,
logs the error, and does not try that site again for 30 seconds; with nothing
cached the checkout page asks the customer to try again in a minute, and no
Stripe session or entitlement is created. Once a site's list has been stale
for an hour, one alert goes to the Discord hook for that failure window.
A request resolves its plan once and reuses the result, and the account and
admin pages read each game's list once per page. Every key
must be a selectable family on at least one of the plan's game sites, or the
customer sees "Store <key> is not available for the games you picked." The
extra store count is the number of keys past the package's included stores.

The entitlement's store scope is the sorted union of the shorthands of every
site's bundled family and of the picked families, exactly the list the
backend matches. The scope is whatever the sites list at that moment: a
reconcile that runs while a site is only partly loaded (a scraper not loaded
yet, so its shorthands are missing from stores.json) writes a narrower
explicit scope, and the next reconcile after the site recovers widens it
again. Presets (`ALL_ACCESS`, `BASE_ACCESS`) are unchanged.
Subscription metadata keeps the keys, so a reconcile follows the sites' current
shorthands; if a key stops resolving the reconcile alerts and leaves the row
as it was, except that a cancelled subscription still ends its row. The
account page's Change plan link maps a stored scope back to family keys and
drops any shorthand no current family owns; when one of the plan's sites
cannot be read it leaves the stores out of the link rather than narrow them.
A subscription whose metadata `stores` holds catalog shorthands (`CK`,
`SCG`) instead of family keys does not resolve, so its reconcile alerts
until an operator sets the metadata to family keys.

The config decoder rejects unknown keys, except `known_stores`, which an
older config may still set and which is ignored.

## Onboarding a game

For each game the gateway forwards to, an operator adds
`"gateway@mtgban.com": "<secret>"` to that game's `api_user_secrets` and
puts the matching upstream URL and secret under `games` in the gateway's
config. The gateway mints its own signature per request; it never reuses
a customer key against a game's `api_user_secrets` directly.
