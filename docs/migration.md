# Migrating from `install --app-env-file`

Move one app at a time, starting with a low-risk pilot.

> `--app-env` and `--app-env-file` write their values in plain text into unit files
> that every local user can read. Assume that any secret passed that way was exposed.

## 1. Inventory

For each app note the flags, service name, workers, cron entry, release tag and asset.
Split its variables into public env and secrets. Never commit the plaintext env file.

Make a backup that only root can read, for a manual rollback:

```sh
install -d -m 700 /root/instllr-backup
cp -p /etc/systemd/system/*api.example.com.service \
      /etc/nginx/sites-enabled/api.example.com.conf \
      /var/local/instllr/api.example.com /root/instllr-backup/
```

It contains plaintext secrets. Delete it in step 6.

## 2. Prepare the app

Release a version that reads `$CREDENTIALS_DIRECTORY` and declares `secrets.require` for
each unit. During the transition it may read the old variables, but only if
`CREDENTIALS_DIRECTORY` is unset. In managed mode a missing credential must be an error,
not a silent fallback. `install` refuses releases that declare secrets.

## 3. Describe it in the infrastructure repository

Bootstrap the host as described in [sync.md](sync.md). Then reproduce the current host,
service name, server names, port, proxy options and asset, and **pin** the version. Encrypt
the secrets on the laptop and check that the committed file contains only `ENC[...]` values.

## 4. Cut over

```sh
instllr doctor
instllr plan --adopt api
crontab -e                  # disable this app's old entry now
instllr sync --adopt api
```

`--adopt` is needed once. It checks the version marker, units, release directory, file
ownership, source, nginx configuration and the service user with its group, and refuses if
any of them does not match. Nothing is overwritten in that case.

Adoption always reinstalls the release, **even if the tag stays the same**. The old
directory in `/home` belongs to the app's user, so nothing proves that it still is what was
released. Sync unpacks the verified asset below `/opt/instllr/releases/<service>/`, runs the
release's version checks and install step there as the service user, and then restarts the
main unit and all workers from the new directory. `plan` shows this without running anything.

* The install step runs again. If it migrates a database or changes anything outside its
  directory, make sure that this is harmless, or adopt together with a new version.
* Local changes and data inside the old release directory are not copied. Move data to the
  user's home or another place before.

If activation fails, the legacy unit is restored automatically. Until the cutover is
committed, its previous contents are kept encrypted with the host key, never in plain text.

### Manual rollback

Only needed if the message says `ROLLBACK INCOMPLETE` or you want to go back later:

```sh
systemctl disable --now instllr-sync.timer
instllr --name api.example.com uninstall      # removes the managed configuration
cp -p /root/instllr-backup/*api.example.com.service /etc/systemd/system/
cp -p /root/instllr-backup/api.example.com.conf /etc/nginx/sites-enabled/
cp -p /root/instllr-backup/api.example.com /var/local/instllr/
systemctl daemon-reload
systemctl enable --now api.example.com        # and each worker
nginx -t && systemctl reload nginx
```

The old release directory below `/home` is still there and unmodified: sync never deletes it. If an
interrupted run is pending, `uninstall` refuses; run `instllr sync` first. This does not undo
database migrations or other external effects.

## 5. Verify

* `systemctl status` of the main unit and every worker, and a request through nginx.
* `systemctl cat` shows `LoadCredentialEncrypted=` and no secret in `Environment=`.
* Every unit runs from the new directory, and none from `/home`:

  ```sh
  systemctl show -p Id,ActiveState,WorkingDirectory 'api.example.com.service' '*-api.example.com.service'
  ```

* A second `instllr sync` reports `No changes`.
* Change one secret, sync, and check that only its consumers restarted.
* Reboot and check that the services start.

Then enable the timer and, if you like, change the version to `latest`.

## 6. Clean up

Rotate every secret that used to be in a unit file at its issuer, sync the new values,
check them, then revoke the old ones. Delete the old env file, cron entry,
and `/root/instllr-backup`. Old values may also survive in system backups; handle those under
your retention policy.

Delete the old release directory, `/home/<service>/<owner>-<repo>-<tag>`, only after checking
`WorkingDirectory` of **every** active unit as in step 5. Keep the home itself. Without the old
directory the manual rollback above no longer works.

## 7. Next apps and hosts

Repeat for each app. A second host gets its own deploy key, age identity and host key. Add its
age recipient only to the apps it runs, run `sops updatekeys` on them, create
`hosts/<id>.yaml`, and run `plan` there. If a host is compromised, rotate the secrets it could
decrypt and its keys; removing the recipient is not enough. Test once that the offline recovery
identity can decrypt every file, and back up application data separately.
