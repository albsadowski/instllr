# Follow-up: GitHub API use and outages

Not implemented. Today every `plan` and `sync` asks GitHub for the release of every app, and
any GitHub error stops the run before services are touched. Keep both properties that follow
from this until the questions below are decided: a replaced asset of an installed tag is
detected, and stale data is never applied.

1. **Conditional requests.** Store the `ETag` of each release response in root-owned state and
   send `If-None-Match`. An authorised `304` does not count against the rate limit. It is as
   fresh as a full answer, so this changes no policy. Key the cache by repository, tag and
   token identity.
2. **Reuse of pinned assets.** An exact tag whose asset ID and digest are recorded needs no
   download to change configuration. The release lookup must stay, because it is what detects a
   replaced asset.
3. **Configuration-only sync during an outage.** Rotating a secret needs Git and SOPS, not
   GitHub. To decide first:
   * Is it only for exact tags that are already installed and recorded, never for `latest`?
   * Which errors count as an outage? `404` and `401` must not: they may mean that a release
     was withdrawn or access was revoked.
   * How long may the last successful check be ago, and who sets that limit?
   * How do `plan` and `sync` show that a replaced asset could not be ruled out?
   * Is it opt-in per host, per app or per run?
