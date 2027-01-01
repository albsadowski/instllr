# Test transcript

Recorded on 2027-01-01. All secrets and keys are synthetic and were created for the run.

## Unit and integration tests

`INSTLLR_TEST_TOOLS=... go test -v ./...`: 169 tests and subtests passed, none failed,
none skipped. `gofmt` and `go vet ./...` are clean. They use a fake systemd and GitHub,
real Git, real archives, and real SOPS 3.13.3 and age 1.4.0 in `TestRealSops`. Without
`sops` and `age-keygen`, as in CI, that one test is skipped.

They inject failures into credential and unit file replacement, daemon-reload, enable, worker
start, nginx validation and reload, the state record, the version marker and the commit, and
simulate a killed process at each file step. Every case checks the restored files and services,
the error, and that a retry converges.

## Disposable VM

`test/vm/run.sh` with real systemd, sshd, nginx, SOPS and age. GitHub and the apps are
fixtures. The final reboot has no network device at all.

```
== [09:51:05] booting
== [09:51:34] setup: Debian GNU/Linux 13 (trixie), systemd 257, git version 2.47.3, sops 3.13.3, age v1.4.0, nginx version: nginx/1.26.3
== [09:51:49] doctor
  ok  [09:51:50] reports a missing host key without creating it
  ok  [09:51:51] sync fails closed without a host key
  ok  [09:51:51] passes after bootstrap
== [09:51:51] first deployment
      commit d843d902a7a4a9f00d83394bf0d5b46d410c8407
      host   vps-01

      APP  RELEASE  ACTION  REASON
      api  v1.0.0   deploy  first deployment

      api: restarts api.example.com, mail-api.example.com
      api: validates and reloads nginx
      api: dependency versions, install step and unit validation are checked during sync

  ok  [09:51:52] plan changed nothing and created no user
      commit d843d902a7a4a9f00d83394bf0d5b46d410c8407
      host   vps-01

      APP  RELEASE  ACTION  REASON
      api  v1.0.0   deploy  first deployment

      api: restarts api.example.com, mail-api.example.com
      api: validates and reloads nginx
      api: dependency versions, install step and unit validation are checked during sync

      Staging /opt/instllr/releases/api.example.com/acme-api-v1.0.0-7977847-18f69c7184b21fb2
      Dependency check: rt v1.2.3 OK (/opt/rt/bin/rt)
      Activating api v1.0.0
      api v1.0.0 is active (process status only, not application readiness)
  ok  [09:52:01] main unit has exact bytes of its credential only
  ok  [09:52:01] worker has its credential only
  ok  [09:52:01] public env survives escaping
  ok  [09:52:01] arguments survive escaping
  ok  [09:52:01] nginx proxies both names
  ok  [09:52:01] install step ran as the app user with a minimal environment
== [09:52:01] nothing to do
  ok  [09:52:02] repeated sync and plan keep PIDs and mtimes
== [09:52:02] secret rotation on the same release
      commit 797d0655def9f2c9ebde074dd81f65564a4a5b36
      host   vps-01

      APP  RELEASE  ACTION  REASON
      api  v1.0.0   update  credential MAIL_TOKEN of mail-api.example.com changed

      api: restarts mail-api.example.com

      Activating api v1.0.0
      api v1.0.0 is active (process status only, not application readiness)
  ok  [09:52:08] only the worker restarted
  ok  [09:52:08] worker reads the new value
  ok  [09:52:09] new recipients and unused values change nothing
== [09:52:09] broken inputs leave the running version alone
  ok  [09:52:09] changed SSH host key
  ok  [09:52:09] wrong age identity
  ok  [09:52:09] tampered file
  ok  [09:52:10] unknown field
  ok  [09:52:18] failing install step
  ok  [09:52:18] GitHub unavailable
  ok  [09:52:18] PIDs, files and recorded state are unchanged
== [09:52:18] failed activation
  ok  [09:52:33] crashing worker is rolled back
  ok  [09:52:33] previous release is active
  ok  [09:52:33] previous credentials are in use
== [09:52:33] interrupted activation
Killed
  ok  [09:52:40] plan reports the pending recovery
  ok  [09:52:54] next sync recovers, then converges
== [09:52:54] concurrent runs
  ok  [09:53:13] one run activated, the other found nothing to do
== [09:53:13] systemd timer
  ok  [09:53:14] example units are valid
  ok  [09:53:15] oneshot service succeeds
  ok  [09:53:16] timer can be enabled
== [09:53:16] legacy pilot
  ok  [09:53:35] imperative install still works
  ok  [09:53:44] imperative install refuses a release with secrets
  ok  [09:53:46] sync does not take over silently
  ok  [09:53:54] adopted service reads its credential
  ok  [09:53:54] unrelated service kept its PID
  ok  [09:53:54] stable after adoption
== [09:53:54] manual rollback runbook, then a second cutover
  ok  [09:53:56] uninstall removes unit, credentials and record
  ok  [09:53:58] legacy version serves again without credentials
  ok  [09:54:07] second cutover succeeds
== [09:54:07] leak check
  ok  [09:54:08] canary is absent from units, state, releases, logs, temp files and process environments
== [09:54:15] reboot without a network device, GitHub, Git origin, sops or age key
  interfaces: lo
  host key: 400, sops: absent, github: inactive
  ok  main service reads its credential
  ok  worker was started in this boot and reads its credential
  ok  adopted service reads its credential
== [09:54:37] done
```

## Not covered

* Real GitHub releases and private repositories; the API is a local fixture.
* A real Node.js app. The runtime in `node_path` is a stand-in script.
* Distributions other than Debian 13, and systemd versions other than 257.
* Power loss of the whole machine during an activation. A killed process is tested in the VM,
  a reboot in between only with the fake systemd.
