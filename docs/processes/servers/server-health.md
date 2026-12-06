# Server health

**Actors**: Scheduler; check jobs (queue `checks`); the embedded proxy client; check-host.net; a member with `servers: manage` (`servers: view` sees only the health state on the list); subscriptions (through `EndpointCatalog`); the notifier.

Health reports whether a server works from Proxier's network in Russia. The proxy test measures client use from that network. An SSH self-check checks the server itself, and check-host.net nodes test reachability from abroad.

Together these checks distinguish **down**, where the server has failed, from **blocked**, where it works abroad but cannot be used from Proxier's network. See [ADR 0005](../../adr/0005-home-is-the-russian-vantage-point.md).

## Checks

| Check | From | Every | Result |
|---|---|---|---|
| **Reference check** | home | 1 min | `online` (a domestic site and a foreign site both answer), `foreign-unreachable` (domestic answers, foreign doesn't), `offline` (domestic doesn't answer). Domestic: `ya.ru`, `vk.com`; foreign: `www.cloudflare.com/cdn-cgi/trace`, `www.google.com/generate_204`. Any one per side is enough. |
| **Self-check** | home, over SSH | 5 min | `ok`, `stack-failed` (SSH works, but a template check failed: which one), or `unreachable` (no SSH: timeout, refused, reset). Also collects stats. |
| **Proxy test** | home, through each endpoint | 5 min, offset from the self-check | `ok` with connect time, time to first byte and throughput, or `fail` with a class: `tcp-timeout`, `tcp-refused`, `tls-failed`, `stalled` (data stopped after N KB), `http-error`, `timeout`. |
| **External check** | check-host.net nodes: 3 in Russia, 3 abroad (Settings) | 30 min, and on demand when the proxy test fails (at most every 10 min) | TCP connect to `IP:443` per node: `ok` (ms) or `fail` (timeout, refused). |

The proxy test downloads a **256 KB** test object (default: Cloudflare's speed endpoint) through the endpoint, with a 15 s overall timeout and 5 s without data counting as a stall. It must be larger than ~20 KB, because some Russian throttling of foreign hosting networks lets the handshake and the first 16–20 KB through and then stalls. A TCP or TLS check alone would call such a server healthy.

The test URL is **configurable**. The global default is in Settings → Servers. A template can override it, for example with an object on the server's own decoy site: that tests the tunnel without depending on the server's own internet access. The override is a manifest field, `proxy_test.url`, which validation checks. Proxier warns when an object is under 64 KB, because a small object can't catch the throttling described above. The URL used is recorded with every result.

## Verdict

After each new result, Proxier evaluates the server using, for each check, the latest result that is no older than two of its intervals (self-check and proxy test 10 min, external 60 min), not marked *inconclusive*, and not from before the server's last IP change ([IP change](./ip-change.md)). An older result counts as missing. The first matching rule gives the **candidate** state. "Pass" means within the thresholds unless it says "any speed". The self-check is `ok`, `stack-failed`, `unreachable`, or **missing** (no fresh result). External data is **none** (no fresh result, check-host.net unavailable, over its budget, or no node abroad configured) or the number of nodes abroad that connected.

| # | Condition | Candidate | Reason shown |
|---|---|---|---|
| 1 | Checks are paused | `paused` (at once) | "Checks paused until 18:00" |
| 2 | The reference check isn't `online` | *(no change: frozen)* | "Home internet is offline / foreign sites are unreachable from home; verdict on hold" |
| 2a | The latest self-check is `host-key-changed` | `unknown` (at once) | "Host key changed: accept it or investigate" |
| 3 | Some endpoint has no fresh proxy test | `unknown` | "Waiting for the first checks" |
| 4 | Every endpoint passes within the thresholds, and the self-check is `ok` or missing | `healthy` | none |
| 5 | At least one endpoint passes (any speed), and one is slow (first byte > 2 s or throughput < 1 Mbit/s), **or** some endpoints fail, **or** the self-check is `stack-failed` | `degraded` | "Slow: 2.4 s to first byte" / "Endpoint backup fails" / "certbot container not running" |
| 5a | Every endpoint passes and the self-check is `unreachable` | `degraded` | "The proxy works, but SSH is unreachable from home" |
| 6 | Every endpoint fails, and the self-check is `stack-failed` | `down` | "Stack broken: xray container not running" |
| 7 | Every endpoint fails, and at least one node abroad connects | `blocked` | "Reachable from Germany and Finland, but the proxy fails from home (stalled: no data for 5s after 16 KB received); 0/3 Russian nodes connect" |
| 8 | Every endpoint fails, the self-check is `ok`, and there is no external data | `blocked` | "The server is healthy, but the proxy fails from home (unconfirmed from abroad)" |
| 8a | Every endpoint fails, the self-check is `ok`, and no node abroad connects | `down` | "The stack runs, but the server is unreachable from home and from 3/3 nodes abroad" |
| 9 | Every endpoint fails, SSH is unreachable, and no node abroad connects | `down` | "Unreachable from home and from 3/3 nodes abroad" |
| 10 | Every endpoint fails, SSH is unreachable, and there is no external data | `down` | "Unreachable from home (unconfirmed from abroad)" |
| 11 | Anything else (every endpoint fails, the self-check is missing, no node abroad connects) | `unknown` | "Not enough data: …" |

Every combination of inputs matches exactly one rule. Rule 5 requires a passing endpoint, so rule 6's case (all fail, stack failed) reaches rule 6.

When a proxy test fails and no external result newer than 10 minutes exists, an external check is started at once and the server is marked as awaiting it. A verdict that leans on external data (rules 7, 8, 8a, 9, 10, 11) **waits** while the mark is younger than 2 minutes and no external result newer than the mark exists: it stores nothing and a delayed `servers.evaluate` looks again after 2 minutes. The external check's own evaluation, which clears the mark and cancels the delayed one, decides otherwise.

The server changes health state after the same candidate appears in 2 consecutive counted evaluations, unless the setting specifies another count. An evaluation counts only when it sees a proxy-test round newer than the last counted one. Self-checks, scheduled external checks and repeated evaluations of the same round update details without increasing the count.

`paused`, a changed host key and the first state after `unknown` apply immediately. A change records `server.health_changed{from, to, reason, summary}` and updates "health since". The server keeps the latest reason and per-check summary for the UI even when the state stays the same.

## Steps: check round

1. The scheduler queues the self-check (now) and the proxy test (150 s later) for every active, non-paused, non-retiring server. The self-check is skipped if the server's resource key is held by a job (a redeploy in progress shouldn't count against health); then the proxy test is not queued either. The proxy test holds no resource key (a delayed job holding it would block the round): when it starts it asks whether a job other than the round's own self-check is running on the server, and if so stores nothing and evaluates nothing.
2. Results are stored as check results with their vantage point.
3. The verdict is evaluated. A candidate is recorded, and the state changes as above.
4. A state change to `blocked` or `down`, or from `blocked`/`down` back to `healthy`, sends a notification (defaults in [events](../../events.md#servers)); `degraded`, `unknown` and `paused` stay quiet. While a server stays `blocked` or `down`, an hourly job sends a reminder when 24 h have passed since the state began or the last reminder. → `server.still_unhealthy`
5. Subscriptions with **hide unhealthy** read the state and "since" on every fetch ([fetch](../subscriptions/subscription-fetch.md)).

## Steps: home connectivity

1. The reference check runs every minute while any server is being checked.
2. The domestic site fails → `offline`. Every server's verdict is frozen, and new results are stored marked *inconclusive*. → `health.home_offline` (no notification, since Telegram is likely unreachable; shown on the dashboard). The job does nothing while no server is being checked.
3. Domestic works, but every foreign reference fails → `foreign-unreachable`, verdicts frozen. → `health.foreign_unreachable` (notifies: this is what a whitelist-only regime looks like)
4. Back to `online` → `health.home_recovered{duration}` (notifies). Every server's candidate run is cleared, so evaluations from before the outage cannot confirm anything; verdicts resume with the next results. Inconclusive results never count toward the 2 consecutive evaluations.

## Steps: pause and run now

1. **Pause checks** (1 h, 6 h, 24 h, until resumed) → state `paused` at once, no checks, no notifications. → `server.checks_paused{until}`
2. At the end, or on **Resume**, the state becomes `unknown` until new results arrive, and a check round is queued at once. → `server.checks_resumed`. The end of a timed pause is a delayed `servers.resume` job without a resource key. It resumes only when the stored end has passed, so the job of an earlier pause, or one after a manual **Resume** (which cancels it), does nothing to a later pause.
3. **Run checks now** queues a full round (self-check, proxy test, external check) right away; the external check is subject to its budget and the page says so when it is refused. The Health tab polls every 2 s for a minute to show the results as they arrive.

## The Health tab

- The verdict, with its reason as one sentence and "since". A healthy verdict omits the reason area. While paused, one note under it says until when and that no notifications are sent (the pause reason isn't repeated above it); a candidate waiting for confirmation is shown there too.
- A matrix of the latest results. Rows: home internet, self-check (with each template check), proxy test per endpoint (connect, first byte, throughput), each Russian node, each node abroad. Columns: result, time, 24 h success strip (48 cells of 30 minutes). Before the first external check (or when check-host.net refused it), one group, "Nodes in Russia and abroad", holds one row saying so; a region the latest external check had no node in shows a row saying that, so no group heading stands empty.
- A timeline of health states (24 h / 7 d / 30 d).
- **Run checks now**, **Pause checks**.

## Prometheus monitoring

The checks above run from Proxier itself. A **monitoring profile** can instead (or also) decide the server from measurements that Prometheus-compatible sources collected elsewhere. The configuration is runtime application configuration: it is stored in Settings and the module's tables, never in a template manifest. The manifest `checks` and `proxy_test.url` are untouched.

A profile has:

- a **type**, `legacy` (the rules above) or `distributed` (this section);
- independent switches for the built-in checks: reference, self-check, proxy test, external check and previous-IP test. A disabled check is never scheduled, queued, run by **Run checks now**, delayed or used as a fallback; its old results stay in history but no longer count. SSH stats have their own switch and follow the self-check's session but not its verdict;
- zero or more **PromQL checks**, each with a data source, a scope (`server` or `endpoint`), a role, an interval, a timeout, a maximum age, a query template, optional observed-at, measurement-identity and metric queries, expected probe labels, a numeric condition, optional metrics and whether it is required or affects the verdict.

The roles are not interchangeable:

| Role | What it says |
|---|---|
| `primary` | Whether a client in that network can use the endpoint. It is the evidence the verdict is drawn from. |
| `reference` | Whether an independent control network sees the same target. It corroborates blocked (it works) and down (it does not), and never votes on its own. |
| `probe-control` | Whether that vantage could measure at all. A failed one excludes its probe's primary observations, because a broken vantage says nothing about the server. It is never a vote for blocked or down. It gates even when it is not marked as a verdict check; it must be endpoint-scoped, and its `probe_labels` must name the same tuple as a primary check in the profile, or the profile is refused when it is saved. |
| `self` | A server-scoped check of the server itself (the built-in self-check). A failure makes a working server degraded and corroborates down. It must be server-scoped: at endpoint scope it would cancel a passing primary probe instead of degrading the server, so the profile is refused when it is saved. |
| `informational` | Shown, never counted. |

A **data source** is a base URL of a Prometheus-compatible server, authenticated with an optional basic user/password or bearer token, an optional custom CA and optional tenancy headers. Credentials and the CA are sealed in the vault. Proxier calls `/api/v1/query` with an instant query, refuses redirects (a redirect is never followed, so a credential cannot travel to another origin), checks every resolved address against SSRF rules on every dial (so a rebinding hostname cannot slip past), and bounds the timeout, the response size and the number of series. At most 2 queries per source and 8 overall run at once; the checks of one round share an answer when they ask the same source the same question. Several sources may be configured; a check names one of them. A source's last success or error is shown on the Health tab. An unreachable source is a source outage, not a server failure.

Query templates see only `{{.Server.Name}}`, `{{.Server.Country}}`, `{{.Server.IP}}`, `{{.Server.ProxyHostname}}`, `{{.Server.ManagementHostname}}`, `{{.Endpoint.Key}}`, `{{.Endpoint.Host}}`, `{{.Endpoint.Port}}`, `{{.Endpoint.TargetIP}}` and `{{.Generation}}`, and the only function is `{{promqlQuote ...}}`, which produces a quoted PromQL string. A template that names another field fails validation when the profile is saved.

The **verdict** of a distributed server is evaluated per endpoint and then over the server:

1. Freshness uses the measurement time (the observed-at query, or the sample's own timestamp when `raw_fresh` is set), not the fetch time. A measurement older than the check's maximum age is unknown.
2. A probe is a label tuple (`probe_labels`); `expected_probes` declare the inventory. One probe is one vote however many checks or sources report it, so HA replicas and overlapping sources cannot inflate a quorum. Two checks that report different statuses for the same probe tuple are in conflict: the probe is unresolved rather than a vote for either side, and it then counts neither as a success nor as a failure. The tuple is therefore also the vote's identity — two primary checks that ask *different* questions about one vantage need different `probe_labels` (add a label such as `check="payload"`), and a profile where two primary checks share a tuple but differ in query, observed-at, identity, raw freshness or condition is refused when it is saved, because such a pair can only ever cancel itself out. A measurement that is missing, stale, or from an older health generation is unknown. A failed query or a source error produces unknown rows, never failures.
3. Each endpoint needs enough primary observations: at least `min_primary_observations` and at least `min_primary_coverage` of the expected probes. Below that its state is unknown. A probe whose `probe-control` check failed is not counted at all. `min_primary_coverage` is a floor in [0,1]; 0 means no coverage requirement, for a profile without an expected-probe inventory.
4. A primary success ratio at or above `healthy_success_ratio` is healthy; below `failure_success_ratio` is a failure; in between is degraded. A failure becomes blocked only when at least `min_control_success` `reference` probes succeed, and down only when at least `min_control_observations` `reference` probes fail and the server's own checks also fail. Reference evidence below `min_reference_observations` counts for nothing, so a lone control probe cannot decide a server.
5. A server with one healthy endpoint and one failing endpoint is degraded. Every endpoint failing is blocked only when the control evidence says the server works abroad, and down only when the server's own checks also fail. Otherwise it is unknown, not down.
6. A profile's policy may require a server-scoped failure before down, and a metric `warn` may make the server degraded without a failed probe.

A candidate becomes the server's state only after the same candidate appears in **distinct rounds** (`confirm_rounds`). Re-evaluating the same measurements does not advance the count: the round must have a newer watermark, and the watermark is the **least-new** measurement the round decided on. A new round therefore needs a new quorum — every deciding probe, and every endpoint, must have moved — so one probe refreshing while the others are re-read is not a new round. A refreshed control or probe-control series never counts. A pause, a changed host key, the first state after unknown and "no check can decide" apply at once, as above. Every state change records `server.health_changed`; a change that does not alter the state records nothing.

When no endpoint has usable evidence — every measurement expired, no source answering — the server becomes **unknown** at once. Expired evidence never preserves a healthy verdict indefinitely, and unknown is never down, so a monitoring outage still cannot lower a verdict.

The built-in checks are adapters into the same evidence when their switch is on: a fresh **self-check** is one server-scoped self observation (a failure turns healthy probes into degraded, and a changed host key makes the server unknown at once), and a fresh **proxy test** is one home primary observation per endpoint. The proxy test is optional evidence on purpose: when home cannot run it, independent Prometheus probes still decide, so a local outage never vetoes remote evidence. The external check and the reference check remain independent evidence types and do not feed the distributed arithmetic unless a PromQL control check names the same network.

The reference check is a probe of home's own internet, and it is the evidence behind the stored home state. A profile that switches it off does not freeze the verdict on a stale value: the stored state is ignored for that server.

For a server on a `distributed` profile the one-minute `servers.dist_round` schedule queues a poll-and-evaluate job, and the ordinary round still queues the built-in checks that are on. Both paths evaluate through the distributed evaluator. A check's `interval` is honoured against its last fetch, so it can be longer than a minute but never shorter: the round is the finest cadence. `Run checks now` queues exactly the enabled pieces (PromQL poll, built-in checks, external check within its budget) and the page says when no source is enabled. The previous-IP test, external check, self-check, proxy test and reference check are not queued, run or waited for when their switch is off; SSH stats keep their own switch.

### The Health tab with a distributed profile

The matrix and timeline above stay. A separate block shows the effective profile (and whether it is set for this server), each source with its state and last answer, the checks with scope and role, and the newest per-probe measurements with their status, measurement age and metric values. The Settings pages are **Settings → Integrations → Monitoring** (sources) and **Settings → Servers → Health monitoring** (profiles and assignment); both are for members with `settings: manage`. Server identity stays behind `servers: view` (ADR 0018): a member who manages Settings without it sees no server names on those pages, and assigning or previewing against a server answers 403. The measurement list is paged. The profile editor's **Preview** runs its checks against the live sources for one chosen server and shows the rendered, normalized rows. A preview stores no observation, source status or verdict, so a draft query cannot change health before it is saved.

## Rules

- Only active servers have health. Provisioning, failed and retired servers show their lifecycle state instead.
- An IP change makes the state `unknown` ("The IP changed: waiting for its first checks") and queues the new IP's checks; its previous IPs get proxy tests of their own, which never touch the verdict ([IP change](./ip-change.md#steps-previous-ips)).
- Health never changes a subscription's configuration. A subscription with **hide unhealthy** only leaves the server out of its output, and only after its grace period.
- A changed host key makes the self-check fail with `host-key-changed`, not `unreachable`. The verdict becomes `unknown` with the reason "Host key changed: accept it or investigate", and the security notification is sent ([ADR 0007](../../adr/0007-agentless-ssh-with-pinned-host-keys.md)).
- External checks respect check-host.net's limits: per server a scheduled check is refused when the last real one is newer than 80 % of the interval (24 min of 30), an on-demand one when it is newer than 10 min, and a global cap per rolling hour (setting) applies. A refused check stores one `skipped` row. When check-host is unavailable (or skipped), there is no external data, rules 8 and 10 apply and the reasons say "unconfirmed".
- Every threshold and interval named here is a setting.

## Edge cases (each is a test)

- New active server, first proxy test passes, self-check ok → `healthy` at once (the first state after `unknown`).
- Healthy server, one failed proxy test, then a passing one → still `healthy` (flap protection).
- Two consecutive evaluations where the proxy stalls after 16 KB, self-check ok, and 2/3 nodes abroad connect → `blocked`, with the stall in the reason, and one notification.
- Proxy fails, self-check ok, check-host disabled → `blocked (unconfirmed)` after two evaluations.
- Proxy fails, self-check ok, no node abroad connects → `down` ("the stack runs, but the server is unreachable").
- Proxy fails and the self-check has no fresh result, no external data → `unknown` ("not enough data").
- Proxy passes but SSH is unreachable → `degraded` ("the proxy works, but SSH is unreachable").
- One failed proxy test followed by the round's self-check (which sees the same result) and then a passing test → still `healthy`; only the first evaluation of a new proxy round counts.
- Ten polls that read the same measurement time → the candidate count does not move; a second new measurement confirms once and a later round does not confirm again.
- A profile editor preview with a broken query → an error or unknown rows in the preview only; the server's stored health, observations and source status stay as they were.
- Proxy fails, SSH times out, 0/3 nodes abroad connect → `down` ("unreachable").
- Proxy fails, SSH works, the xray container is exited → `down` ("stack broken: xray container not running").
- Proxy passes but takes 2.4 s to first byte → `degraded`, with no notification by default.
- Proxy passes, but the certbot container is down → `degraded` ("certbot container not running").
- Certificate has 10 days left, everything else fine → `healthy`, plus one `server.cert_expiring` notification per crossing of the 14-day threshold (not daily; it is raised again only after the certificate was renewed and runs low again). The same goes for `server.disk_low` below 10 % free.
- Home's domestic reference fails → every verdict frozen, `health.home_offline`, and no server changes state or notifies.
- Foreign references fail while domestic ones work → verdicts frozen and one `health.foreign_unreachable` notification. Back to `online` → `health.home_recovered`.
- After home recovers, the first evaluation of a server whose proxy now fails → only a candidate. The state changes on the second.
- A server `blocked` for 25 hours → one `server.still_unhealthy` reminder at 24 h.
- A redeploy running when the check round is due → the round is skipped for that server, and the state is unchanged.
- **Pause checks** for 1 h → `paused` at once, no checks for an hour, then `unknown`, then a verdict from new results.
- The proxy test fails, and the last external result is 25 min old → an on-demand external check starts, and the evaluation waits for it (at most 2 min).
- check-host answers with an error → treated as "no external data", and the reason says "unconfirmed".
- check-host's addresses get no answer from home → the check asks it through a healthy server, the checked server only when no other is healthy, and stores the nodes' answers as usual ([reaching it](../../integrations/check-host.md#reaching-it)).
- check-host gets no answer from home and no server is healthy → one `unavailable` row that says so, and the reason says "unconfirmed".
- A host key changed on the server → `unknown` with "host key changed", plus the security notification. No `down`.
- A server with two endpoints where one fails and one passes → `degraded` ("Endpoint backup fails").
- A healthy server's IP changes → `unknown`; an evaluation that has only the results from before the change stays `unknown`, and the new IP's first passing round → `healthy`.
- A profile disables the external check → no external check is scheduled, queued, run by **Run checks now** or started as a fallback; the verdict stops leaning on it.
- A profile disables SSH stats but keeps the self-check → the self-check still runs on its SSH session, and no stat is collected.
- A PromQL source times out → the check's observations are unknown, the source is shown as unreachable, and the server's state does not become down because of it.
- A probe reports a value older than the check's maximum age, while the source answers now → unknown, not a failure.
- One of two expected probes is missing → coverage is below the minimum, so the endpoint is unknown.
- The same measurement is re-evaluated a minute later → the confirmation count does not grow; a newer measurement is needed.
- One probe of a two-probe quorum reports a new measurement while the other is re-read → not a new round: the watermark is the least-new measurement that decided the candidate.
- Two sources return different values for the same probe tuple → unknown, not a vote for either; the probe counts as neither a success nor a failure, so it does not drag the success ratio down.
- Every probe fails but the server's self check is missing → unknown, not down.
- Reference probes succeed in Russia while primary probes fail → blocked, not down.
- A probe's `probe-control` check fails while its primary check also fails → that probe is excluded and the verdict comes from the other probes; if none is left, unknown, never down.
- A `probe-control` check passes while every primary probe fails → unknown, not blocked: probe control says the vantage worked, not that the server works.
- A profile requires two reference observations and only one reference probe answers → its evidence counts for nothing, so the server stays unknown.
- Two checks of one round ask the same source the same question → the source is asked once and both checks read the same answer.
- A source is busy with other servers' checks → a new query waits for its slot instead of piling onto it.
- An observation older than the 30-day retention → removed by the hourly rollup with the old check results.
- Every measurement expires while the server was healthy → unknown, not a healthy verdict kept forever.
- A profile switches the reference check off while home is recorded offline → the verdict is decided again instead of staying frozen, and recovers through the usual confirmation rounds.
- The proxy test is on but home produced no result (an outage) while a Prometheus primary probe passes → healthy, not unknown: the missing local observation is not a veto.
- A refreshed reference series while the primary measurement is unchanged → the confirmation count does not move; only a new primary measurement is a new round.
- A profile with a query template naming a field outside the context → refused when the profile is saved.
- A probe-control check whose `probe_labels` match no primary check → refused when the profile is saved.
- A server-scoped probe-control check, or an endpoint-scoped `self` check → refused when the profile is saved.
- Two primary checks share a probe tuple but ask different questions (another query or condition) → refused when the profile is saved, with a message to give them different `probe_labels`; the same question from two sources (HA replicas) is accepted and stays one vote.
- Two primary checks of one profile disagree on one probe tuple at poll time → that probe is unresolved, and it counts as neither a success nor a failure, so it cannot drag a partly working server into degraded.
- A source deleted while its older observations are still inside the retention → its own measurements go with it, and the page does not show a foreign-key error.
- The Health tab's measurement list is longer than one page → it is paged, not truncated.
- One endpoint passes and another fails → degraded, with the failing endpoint in the reason.
- A metric crosses its `warn` value while every probe passes → degraded when the profile says so, healthy otherwise.
- A profile assignment or an endpoint replacement bumps the health generation → old observations no longer count and the server becomes unknown until new ones arrive.
- A member without `settings: manage` opens the monitoring settings → 403; without `servers: view` they cannot read the Health tab.
- A member with `settings: manage` but only `servers: view` opens the monitoring settings → the pages open, the server list and the preview are readable, and **Assign a profile** is neither offered nor accepted (403): assigning writes a server's configuration.

## AI services

The Health tab also shows optional [AI IP checks](./ai-ip-checks.md). They have their own manual action and daily schedule. Their scores, reachability and failures never affect the health verdict or the five-minute health round.
