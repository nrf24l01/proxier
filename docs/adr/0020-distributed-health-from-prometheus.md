# Health can be decided from Prometheus probe results

A single vantage point (home) sees a server as either reachable or not. It cannot say whether a server is blocked in Russia while working abroad, nor how many independent places see the same failure. Probe results already live in Prometheus installations: check-host style exporters, synthetic probes and network measurements.

Proxier reads those results with instant PromQL queries and decides a server from them. Several sources, per-source credentials and per-check schedules make the setup operational rather than a fixed list of countries. Monitoring configuration is runtime application configuration (settings and the module's tables), not part of a deployment template: it changes without a redeploy, differs between installations and is not the shape of a server's stack.

## Considered options

- **More built-in checks with hard-coded countries**: simple, but every new network needs a code change, and results cannot come from an existing monitoring system.
- **Probe agents run by Proxier**: full control, but it needs hosts in every country and an agent protocol; Prometheus already collects probe results.
- **A template manifest field for the checks**: it would tie the monitoring shape to a server version and force a redeploy to change a threshold. The existing manifest `checks` (the self-check's shell probes) and `proxy_test.url` stay as they are; the PromQL checks are separate.

## Consequences

- Proxier queries Prometheus with arbitrary PromQL built from a template that exposes only quoted server and endpoint values; a source URL passes the same SSRF rules as other outbound requests, and credentials never travel to a redirected origin. PromQL itself runs on the operator's server.
- A missing, stale, failed or skipped measurement is **unknown**, never a failure. A data source that is down is not a server that is down. Only evidence of a failed probe, corroborated by the profile's policy, can lower a verdict.
- Coverage, quorum, roles and confirmation rounds decide when evidence is enough. A single probe can never flip a server alone unless the profile says so.
- The legacy checks stay available: a profile of type `legacy` runs exactly the old evaluator. The default profile after migration is that legacy profile, so an installation that configures nothing behaves as before.
- The Health tab shows the effective profile, each source's status and measurement age, and the newest per-probe rows; the verdict history is unchanged.
