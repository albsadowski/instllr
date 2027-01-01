# instllr

Systemd service installer.

## Motivation

Super naive service installer that helps me deploy my side projects.

There are two ways to use it:

* `instllr sync` keeps a host in line with a private Git repository, including
  encrypted secrets. See [Quickstart](#quickstart-sync-from-git).
* `instllr install` installs one release from the command line.

## Quickstart: sync from Git

An infrastructure repository ([sample](examples/infra)) says which apps run where:

```
hosts/vps-01.yaml               apps: [api, blog]
apps/api/deployment.yaml        source, version, host, port, public env
apps/api/secrets.enc.yaml       secrets, encrypted with SOPS
```

After a [one-time bootstrap](docs/sync.md#bootstrap-a-host-once-as-root) of the host:

```sh
instllr doctor   # check prerequisites and access
instllr plan     # preview
instllr sync     # apply
```

Then enable the [example timer](examples/systemd). From now on, `git push` is the
deployment: changing a secret restarts only the processes that read it, and a run
without changes does nothing. Failed activations restore the previous version.

* [Reference and trust boundaries](docs/sync.md)
* [Migration from `install`, with rollback](docs/migration.md)
* [End-to-end test transcript](docs/test-transcript.md)
* [Follow-up: GitHub API use and outages](docs/follow-up-github-api.md)

## How does `install` work?

1. A service you'd like to deploy, is packaged (tar xz) and available as a GitHub Release.
2. The root of the package contains `instllr.json` - a descriptor file containing instructions on how the service should be installed and run.
3. On a target host, run the `instllr`:
```sh
GH_TOKEN=<gh-token> \
NODE_PATH=<path-to-nodejs-bin> \
instllr --host <my-host.domain.com> \
        --port <local-port>
        --app-env <some env; e.g., config file path> \
        install <owner>/<repo>:<tag>
```
4. `instllr` fetches the GitHub release asset and:
* creates a user and a group `<my-host.domain.com>` without a login shell. An existing
  user is only accepted if it belongs to [this service](docs/sync.md#service-accounts),
* untars the asset into `/home/<my-host.domain.com>/...`,
* creates systemd service file `/etc/systemd/system/<my-host.domain.com>.service`,
* creates nginx virtual host config file `/etc/nginx/sites-enabled/<my-host.domain.com>.conf`,
* enables the service `systemctl enable --now <my-host.domain.com>`,
* checks the nginx configuration and reloads nginx,
* restores the previous version if the service does not stay up.

> **Warning:** `--app-env` and `--app-env-file` write their values in plain text into
> the unit file. Do not pass secrets this way; use `instllr sync`. A release that declares
> [`secrets`](docs/sync.md#secrets) cannot be installed with `install`.

The version checks and the `install` command of a release run as the service user, not as
root, and see only `PATH`, `HOME`, `USER`, `LOGNAME` and `LANG`. A runtime in `NODE_PATH` must
therefore be readable by that user. Arguments in `run` and env values are passed literally:
spaces, quotes, `%` and `$` need no escaping, and systemd does not expand variables in them.
One pair of quotes around an env value is removed. `{WD}` in `run` is the release directory.

An non-standard simplification is hostname == app name.

### Multiple hostnames and wildcard subdomains

Use `--server-name` once per nginx server name. When supplied, these names replace
the default `server_name` of `--host` in both the HTTP and HTTPS blocks. HTTP
requests redirect to HTTPS on the requested hostname, preserving paths and query
strings. Without `--server-name`, nginx continues to serve and redirect to `--host`.

```sh
instllr --host api.example.com \
        --server-name example.com \
        --server-name '*.example.com' \
        --port 1323 \
        --ws \
        install owner/repo
```

Quote wildcard names so the shell does not expand them. Literal names and leading
wildcards such as `*.example.com` are supported; nginx regular expressions are not.

`--host` still determines the nginx filename, log directory, certificate directory,
and default service name. The example therefore updates the existing
`api.example.com` installation and `/etc/nginx/sites-enabled/api.example.com.conf`,
using certificates under `/etc/letsencrypt/live/api.example.com/`. `--name` can
override the service name independently. `--server-name` requires `--host`.

The certificate must cover every configured name. A wildcard needs DNS-01
validation, and `*.example.com` does not cover `example.com` itself. Certificate
issuance remains separate from instllr. When updating an existing installation,
Certbot's `--cert-name api.example.com` can keep the existing certificate directory
while changing its domains to `example.com` and `*.example.com`.

As with any install, an already-installed release is skipped. Apply changed server
names when installing a newer application release.

## Pre-requisites

1. Host running linux with systemd.
2. DNS A record pointing to your host.
3. Certbot standalone certificate available under `/etc/letsencrypt/live/$HOST` (generate one with `certbot certonly --standalone`).

## instllr.json

Example:

```json
{
    "require": [
        {
            "app": "node",
            "version": ["node", "--version"],
            "minVersion": "18.15.0"
        }
    ],
    "env": {
        "require": ["NODE_ENV"]
    },
    "install": ["npm", "install", "--omit", "dev"],
    "run": ["node", "main.js"]
}
```

## Cron

If you drop `instllr` command with a `latest` tag into your crontab, you have a poor man's continuous delivery, e.g.:

```
* * * * * NODE_PATH=/opt/node-v18.15.0/bin instllr --app-env NODE_ENV=production --host <app-host> --port <local-port> install <gh-user>/<gh-repo> 2>&1 | logger -t CRON
```

Use the full path if `instllr` is not in cron's `PATH`. Once an app is managed by
`instllr sync`, `install` refuses to touch it: remove its entry here.

## Development

```sh
make test                       # unit and integration tests; needs git and xz
TOOLS=/path/to/bin make test-vm # opt-in, on a disposable VM; see test/vm/run.sh
```

`TestRealSops` needs `sops` and `age-keygen` in `PATH` or in `INSTLLR_TEST_TOOLS`, and is
skipped otherwise.
