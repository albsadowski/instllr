# Declarative deployments with `instllr sync`

Edit a private infrastructure repository on a laptop, commit and push. Each host
runs `instllr sync` on a timer: it fetches the repository, selects its own apps,
resolves GitHub Releases, decrypts SOPS secrets, installs them as encrypted
systemd credentials and applies only what changed.

Sample files: [`examples/infra`](../examples/infra) and
[`examples/systemd`](../examples/systemd).

## Supported versions

Tested together, see the [transcript](test-transcript.md): Debian 13, systemd 257,
Git 2.47, SOPS 3.13.3, age 1.4.0, nginx 1.26. systemd 250 is the minimum, because
of `LoadCredentialEncrypted=`. Other versions are untested. Recent `age-keygen`
versions create long `age1pq1...` recipients; every tool that touches the file,
including the laptop's, must be new enough to read them.

## Bootstrap a host (once, as root)

These steps are privileged and deliberately not automated.

1. Install `instllr`, `git`, `sops`, `age`, `nginx` and the OpenSSH client into
   system directories. Tools are only looked up in `/usr/local/{s,}bin`,
   `/usr/{s,}bin` and `/{s,}bin`.
2. Create this host's own identities and the systemd host key:

   ```sh
   install -d -m 700 /etc/instllr
   ssh-keygen -t ed25519 -N '' -f /etc/instllr/infra_ed25519   # add the .pub as a read-only deploy key
   age-keygen -o /etc/instllr/age.keys                         # prints the public key for .sops.yaml
   systemd-creds setup                                         # creates the host encryption key
   ```

3. Put the Git server's **verified** host key in `/etc/instllr/known_hosts`.
   `ssh-keyscan` alone does not verify anything: compare with the fingerprints the
   provider publishes.
4. For private releases, put a token with read access in `/root/.instllr.json` as
   `{"ghToken": "..."}`, mode 600. `GH_TOKEN` works too when that file is absent.
5. Write `/etc/instllr/config.yaml`:

   ```yaml
   host_id: vps-01
   repo: git@github.com:albsadowski/infra.git
   branch: main
   ssh_key_file: /etc/instllr/infra_ed25519
   known_hosts_file: /etc/instllr/known_hosts
   age_key_file: /etc/instllr/age.keys
   # Optional: a runtime outside the system PATH. Falls back to $NODE_PATH.
   node_path: /opt/node/bin
   ```

   All files must be owned by root. Private keys must be mode 600. Prefer
   `node_path` over the variable, so that manual and scheduled runs agree.

The private keys never need to leave the host. Recovery uses the separate offline age
identity described below.

## Commands

| Command | Effect |
|---|---|
| `instllr doctor` | Read-only checks of tools, keys, systemd, Git and GitHub access |
| `instllr plan` | Fetches and compares; shows commit, host, app, release, action and reason |
| `instllr sync` | Fetches again, recomputes and applies |
| `instllr sync --adopt APP` | Also takes over an app installed with `instllr install` |

All accept `--config PATH`. They return 0 on success, including "no changes", and
nonzero on any failure. Secret values and diffs are never shown.

A plan is advisory: a later sync may see a newer commit or release. Plan writes only
to its private cache below `/var/lib/instllr`. Dependency versions, the install step
and unit validation run release code or need staged files, so they wait for sync.

Once a manual `sync` has succeeded, schedule it:

```sh
cp examples/systemd/instllr-sync.* /etc/systemd/system/
systemctl daemon-reload
systemctl enable --now instllr-sync.timer
```

Cron works as well: `*/5 * * * * /usr/local/bin/instllr sync 2>&1 | logger -t instllr`.

## Infrastructure repository

`hosts/<host_id>.yaml` lists app IDs. `apps/<id>/deployment.yaml` describes an app:

| Field | Meaning |
|---|---|
| `source` | `owner/repo`, required |
| `version` | exact tag or `latest`, required |
| `host` | nginx host, certificate and log name |
| `name` | service and user name; defaults to `host`, required without it |
| `port` | upstream port, required with `host` |
| `server_names`, `ws`, `upstream_host` | as `--server-name`, `--ws`, `--upstream-host`; need `host` |
| `asset_name` | asset name or unique prefix; needed if a release has several assets |
| `env` | public environment of the app and all its workers |

Unknown or duplicate fields, several documents, aliases, symlinks, submodules, and
apps competing for a name or port are errors. Certificates stay external: they must
exist in `/etc/letsencrypt/live/<host>/` first.

`latest` is resolved on every run. Downgrades are blocked; publish a newer release
instead. If the asset of an installed tag is replaced on GitHub, sync stops for
review.

## Secrets

`apps/<id>/secrets.enc.yaml` is an optional flat map of non-empty strings, encrypted
by SOPS for age recipients only. List the recipients per app in `.sops.yaml`: the
operator, the hosts that run the app, and an offline recovery identity.

```sh
sops edit apps/api/secrets.enc.yaml         # create or change values
sops updatekeys apps/api/secrets.enc.yaml   # after changing recipients in .sops.yaml
```

Listing an app under a host gives that host no access to its secrets. Removing a
recipient cannot retract what is already in Git history; rotate the values.

A release declares what each of its units reads, in `instllr.json`:

```json
{
  "env": {"require": ["NODE_ENV"]},
  "secrets": {"require": ["DATABASE_PASSWORD"]},
  "run": ["node", "main.js"],
  "workers": [
    {"name": "mail", "run": ["node", "mail.js"], "secrets": {"require": ["MAIL_TOKEN"]}}
  ]
}
```

Nothing is inherited or exported to the environment. Undeclared values are ignored
and never cause a restart. Each unit reads its files from `$CREDENTIALS_DIRECTORY`,
byte for byte; nothing trims whitespace or adds a newline.

```js
const { readFileSync } = require("node:fs");
const { join } = require("node:path");
const secret = (name) => readFileSync(join(process.env.CREDENTIALS_DIRECTORY, name), "utf8");
```

```go
func secret(name string) ([]byte, error) {
	return os.ReadFile(filepath.Join(os.Getenv("CREDENTIALS_DIRECTORY"), name))
}
```

For local development, create a gitignored `credentials/` directory with one file per
secret (`printf %s value > credentials/MAIL_TOKEN`) and run the app with
`CREDENTIALS_DIRECTORY=$PWD/credentials`.

On the host each value is encrypted with the systemd host key and stored in
`/var/lib/instllr/credentials/<unit>/<NAME>`. systemd decrypts it when the service
starts, so reboots need neither GitHub nor SOPS nor the age key.

### Trust boundary

* An app and its workers share one Unix user and one code tree. Filtering per unit
  reduces accidental exposure; it does not isolate them from each other.
* Whoever publishes a release can declare any secret in that app's file. Keep
  unrelated secrets in separate apps.
* Write access to the infrastructure repository or to a source repository's releases
  is deployment authority on the host.
* Root on the host can read all of that host's secrets.

## Service accounts

Each app runs as a user named after its service, with the home `/home/<service>` and
`/usr/sbin/nologin` as its shell. Accounts that already exist keep their shell.

Releases run code as that user, so a matching name or home directory is not enough.
`/var/lib/instllr/accounts/<service>.json` records the uid, primary gid and home of each
account that belongs to instllr. `plan`, `sync` and `install` compare it with the system on
every run, also when there is nothing else to do, and refuse if anything differs. `plan`
never creates an account or a record.

Without a record, an existing account is accepted only if files that root owns prove it:

* For a managed app, its installed units must carry the current numeric uid and gid.
* For an imperative installation, the version marker, the unit, its user and group, and
  the owner of the release directory must agree. `sync` also needs `--adopt`.

The identity is then recorded. Running services are not touched.

If a run dies while it creates a user, the next one continues: the record is written
first and holds a random token, which is also the comment of the new user. If the token
does not match or the home is incomplete, the run stops with `creation of user ... was
interrupted`.

### Recovering by hand

Look at `getent passwd NAME`, the files the user owns and its processes first.

* The user is somebody else's: give the app another `name`.
* The user is left over from an interrupted creation and owns nothing of value:
  `userdel -r NAME`, then run sync again.
* A managed user was changed or deleted: restore it with the recorded uid, gid and home.
* You are certain that the user belongs to this service, for example because an older
  version created it and then failed or was uninstalled. Claim it:

  ```sh
  name=api.example.com
  install -d -m 700 /var/lib/instllr/accounts
  (umask 077; printf '{"version":1,"name":"%s","uid":%d,"gid":%d,"home":"%s"}\n' "$name" \
    "$(id -u "$name")" "$(id -g "$name")" "$(getent passwd "$name" | cut -d: -f6)" \
    >"/var/lib/instllr/accounts/$name.json")
  ```

  From then on releases of the app run with everything that this user may do.

## Who owns what

The state records name the units, workers, user and nginx file of every managed app. They
keep that claim when a file is missing, and when the app is no longer assigned to the host.
`sync` refuses an app that needs something another app owns. `install` refuses to touch
anything managed, including through a link in `sites-enabled` or with a worker that the new
release generates. Each message names the app in question.

## What a run does

1. Takes the host lock and rolls back an interrupted previous run.
2. Fetches one commit and validates all of this host's apps. Any problem stops the run
   before services are touched; stale data is never applied.
3. Stages every changed app: unpacks the release into a new directory below
   `/opt/instllr/releases`, then runs its version checks and install step as the app's
   user, with only `PATH`, `HOME`, `USER`, `LOGNAME` and `LANG` set.
4. Activates one app at a time. Previous files are journaled first. nginx
   configuration is tested before anything restarts. Changed units restart once.
5. Requires every restarted unit to keep the same process for five seconds. This
   checks process status, **not** application readiness.
6. Records success, then deletes superseded releases.

If step 4 or 5 fails, the previous files, credentials and services of that app are
restored and the run stops with an error. Apps activated earlier in the run stay.

* A service keeps its process only if systemd's invocation ID proves that it is the one
  from before. If anything else restarted it while the new files were in place, it is
  restarted with the old ones. Services that were stopped before are stopped again.
* nginx is only involved if its configuration was going to change. It is reloaded with the
  old one, or stopped if this activation had started it. After a reboot it is never stopped.

If restoring fails as well, the message contains `ROLLBACK INCOMPLETE`, and the next
sync tries again before doing anything else. A rollback cannot undo database
migrations, revoked keys or other external effects of an install step.

| Change | Action |
|---|---|
| New release | stage, then restart all units of the app |
| `env` or unit definition | rewrite and restart the affected units |
| Credential value | replace it and restart the units that declare it |
| nginx settings only | test and reload nginx |
| Service stopped or disabled by hand | start or enable it |
| Worker removed from the release | stop it and remove its unit and credentials |
| App removed from the host list | report as `unmanaged`; nothing is stopped or deleted |
| `name` changed | refused while the old units run, then reported as orphaned |

To keep a service stopped, remove the app from the host list first.

## Decommissioning an app

1. Remove it from `hosts/<host_id>.yaml` and push. Sync now reports it as unmanaged.
2. On the host: `instllr --name <service> uninstall`. For a managed app this removes
   its units, workers, credentials, nginx configuration and state record, as recorded.
   `--host` is not needed and must match if given. A worker cannot be uninstalled on its
   own: remove it from the release instead.
3. Delete by hand, after a backup if needed: `/opt/instllr/releases/<service>`, logs and
   certificates, and the user with its home (`userdel -r <service>`) together with
   `/var/lib/instllr/accounts/<service>.json`. If you keep the user, keep that file too;
   then the app can be deployed again.
4. Revoke the app's secrets at their issuers.

## Upgrading instllr

Replace the binary while no sync runs. State records and journals keep their format, so
this version reads what the previous one wrote, and the previous one can be put back.

The first sync after upgrading from a version without account records

* recovers an interrupted activation of the old version. Where its journal does not say
  enough, services are restarted to be sure. nginx is left alone if it was not involved;
* records the account of each app. This restarts nothing;
* reinstalls apps that were adopted at the tag they already had, once, which restarts
  them. Their code had been kept in `/home` and never compared with the release.
  `instllr plan` lists them as `running code predates its adoption`.

If sync refuses an account, see [Service accounts](#service-accounts).

## Troubleshooting

| Message | What to do |
|---|---|
| `host encryption key ... does not exist` | `systemd-creds setup` |
| `age identity cannot decrypt the file` | add the host's recipient to `.sops.yaml`, run `sops updatekeys`, push |
| `installed credential X is unreadable` | the host key changed or the file is damaged; remove the named file and sync again |
| `nothing shows that instllr created it`, `was recorded as`, `cannot confirm that user` | see [Service accounts](#service-accounts) |
| `... is the worker of app X`, or another role | change or decommission app X, or choose another name or host |
| `state records contradict each other` | two files in `/var/lib/instllr/apps` claim the same thing; restore the right one from backup |
| `state record ... is damaged` | restore it from backup, or move it away and use `sync --adopt APP` |
| `fetching ...: git failed` | check the deploy key and `known_hosts`; if the cache is corrupt, remove `/var/lib/instllr/git` |
| `interrupted run cannot be recovered automatically` | inspect `/var/lib/instllr/pending`; restore the listed files by hand before removing it |
