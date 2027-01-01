# Test transcript

Recorded on 2027-01-01. All secrets and keys are synthetic and were created for the run.
Code under test: the commit "Restore whether nginx was running when an activation is rolled back".

## Unit and integration tests

`INSTLLR_TEST_TOOLS=... go test -v ./...`: 252 tests and subtests passed, none failed,
none skipped. `go test -race .`, `gofmt` and `go vet ./...` are clean. They use a fake
systemd and GitHub, real Git, real archives, and real SOPS 3.13.3 and age 1.4.0 in
`TestRealSops`. Without `sops` and `age-keygen`, as in CI, that one test is skipped.

They inject failures into credential and unit file replacement, daemon-reload, enable, worker
start, nginx validation, reload and stop, the state record, the version marker and the commit,
and simulate a killed process at each file step. Every case checks the restored files and
services, the error, and that a retry converges.

## Disposable VMs

`PREVIOUS=6615aa4 test/vm/run.sh` with real systemd, sshd, nginx, SOPS and age. GitHub and the
apps are fixtures. Each scenario has its own VM, and two run at a time. `upgrade` starts with the
binary built from `PREVIOUS`. The final reboot of `scenario` has no network device at all.

```
== [11:44:24] ownership: booting
== [11:45:13] setup: Debian GNU/Linux 13 (trixie), systemd 257, git version 2.47.3, sops 3.13.3, age v1.4.0, nginx version: nginx/1.26.3
== [11:45:34] service accounts
  ok  [11:45:39] plan rejects an unrelated user with a matching home
  ok  [11:45:40] sync rejects it too
  ok  [11:45:43] killed right after useradd
  ok  [11:45:54] the retry recognises its own account and deploys
  ok  [11:45:54] the account has no login shell
  ok  [11:45:54] its identity is recorded
  ok  [11:45:56] a changed primary group blocks a no-op sync
  ok  [11:45:57] and is fine once reverted
== [11:45:57] ownership across commands
  ok  [11:46:18] install over a managed worker
  ok  [11:46:18] install over a managed nginx file
  ok  [11:46:18] uninstall of a managed worker
  ok  [11:46:18] uninstall with another host
  ok  [11:46:19] PIDs, files and users are unchanged
== [11:46:19] adoption at the same tag
      commit a715884c9cdaf99ee1808a9cce0334665a0c57eb
      host   vps-01

      APP    RELEASE  ACTION  REASON
      api    v1.0.0   none    up to date
      pilot  v1.0.0   adopt   adopting legacy installation: reinstalls v1.0.0 from its release asset

      pilot: restarts pilot.example.com, mail-pilot.example.com
      pilot: records service account pilot.example.com (uid 995, gid 987)
      pilot: dependency versions, install step and unit validation are checked during sync

  ok  [11:46:58] plan announces the reinstallation
  ok  [11:47:11] main unit and worker run the released program from the new directory
  ok  [11:47:11] the old tree is untouched
  ok  [11:47:14] the next sync changes nothing
  ok  [11:47:15] services run without the old tree
== [11:47:15] decommissioning and reinstalling
  ok  [11:47:28] the remaining account is accepted again
  ok  [11:47:34] without its record it is not
  ok  [11:47:52] until an operator claims it
  ok  [11:47:54] doctor agrees
== [11:47:59] ownership: exit 0
== [11:47:59] recovery: booting
== [11:48:36] setup: Debian GNU/Linux 13 (trixie), systemd 257, git version 2.47.3, sops 3.13.3, age v1.4.0, nginx version: nginx/1.26.3
== [11:49:12] worker restarted by something else during an activation
  ok  [11:49:14] systemd gives automatic restarts a new invocation ID
  ok  [11:49:20] killed after an independent restart of the worker
  ok  [11:49:20] the worker had loaded the new value
  ok  [11:49:27] the next run recovers in the same boot
  ok  [11:49:28] the running worker uses the old value again
  ok  [11:49:28] main process and nginx, which were unaffected, kept their PIDs
  ok  [11:49:37] then the change is applied
== [11:49:37] nginx was not running before
  ok  [11:49:40] killed after nginx was started
  ok  [11:49:40] nginx had been started
  ok  [11:49:41] the next run recovers
  ok  [11:49:42] nginx is stopped again and has its old configuration
  ok  [11:49:44] then the change is applied
== [11:49:44] host restarted in the middle of an activation
  ok  [11:49:47] killed after both credentials were replaced
  ok  [11:50:16] services booted with the unfinished generation
  ok  [11:50:24] the next run recovers
  ok  [11:50:26] main unit uses the old value
  ok  [11:50:26] worker uses the old value
  ok  [11:50:26] nginx, which was not involved, was left alone
  ok  [11:50:38] then the change is applied
== [11:50:43] recovery: exit 0
== [11:50:44] upgrade: booting
== [11:51:10] setup: Debian GNU/Linux 13 (trixie), systemd 257, git version 2.47.3, sops 3.13.3, age v1.4.0, nginx version: nginx/1.26.3
== [11:51:27] state of the previous version
  ok  [11:52:13] deployed one app and adopted another at the same tag
      commit 4568d1b0770959094e5531cd78ddde1b6c544a25
      host   vps-01

      APP    RELEASE  ACTION  REASON
      api    v1.0.0   none    up to date
      pilot  v1.0.0   update  running code predates its adoption: reinstalls v1.0.0 from its release asset

      api: records service account api.example.com (uid 999, gid 989)
      pilot: restarts pilot.example.com, mail-pilot.example.com
      pilot: records service account pilot.example.com (uid 995, gid 987)
      pilot: dependency versions, install step and unit validation are checked during sync

  ok  [11:52:26] identities are recorded without restarting the deployed app
  ok  [11:52:26] the adopted app is restaged once
  ok  [11:52:27] the next sync changes nothing
  ok  [11:52:27] doctor passes
  ok  [11:52:29] the previous version still accepts the state
== [11:52:29] journal of the previous version
  ok  [11:52:34] previous version killed in mid-activation
  ok  [11:52:41] the new version recovers it
  ok  [11:52:43] main unit uses the old value
  ok  [11:52:43] worker uses the old value
  ok  [11:52:52] then the change is applied
== [11:52:57] upgrade: exit 0
== [11:44:24] scenario: booting
== [11:45:12] setup: Debian GNU/Linux 13 (trixie), systemd 257, git version 2.47.3, sops 3.13.3, age v1.4.0, nginx version: nginx/1.26.3
== [11:45:34] doctor
  ok  [11:45:35] reports a missing host key without creating it
  ok  [11:45:38] sync fails closed without a host key
  ok  [11:45:39] passes after bootstrap
== [11:45:39] first deployment
      commit 9a4d7fae7e90fe3b8d95f7e10f96cbe1ef4ed121
      host   vps-01

      APP  RELEASE  ACTION  REASON
      api  v1.0.0   deploy  first deployment

      api: restarts api.example.com, mail-api.example.com
      api: validates and reloads nginx
      api: dependency versions, install step and unit validation are checked during sync

  ok  [11:45:40] plan changed nothing and created no user
      commit 9a4d7fae7e90fe3b8d95f7e10f96cbe1ef4ed121
      host   vps-01

      APP  RELEASE  ACTION  REASON
      api  v1.0.0   deploy  first deployment

      api: restarts api.example.com, mail-api.example.com
      api: validates and reloads nginx
      api: dependency versions, install step and unit validation are checked during sync

      Staging /opt/instllr/releases/api.example.com/acme-api-v1.0.0-7977847-18f6a2a7af530b81
      Dependency check: rt v1.2.3 OK (/opt/rt/bin/rt)
      Activating api v1.0.0
      api v1.0.0 is active (process status only, not application readiness)
  ok  [11:45:54] main unit has exact bytes of its credential only
  ok  [11:45:54] worker has its credential only
  ok  [11:45:54] public env survives escaping
  ok  [11:45:54] arguments survive escaping
  ok  [11:45:54] nginx proxies both names
  ok  [11:45:54] install step ran as the app user with a minimal environment
== [11:45:54] nothing to do
  ok  [11:45:59] repeated sync and plan keep PIDs and mtimes
== [11:45:59] secret rotation on the same release
      commit 960e157f8742140e5158d14efb89aee601f42a04
      host   vps-01

      APP  RELEASE  ACTION  REASON
      api  v1.0.0   update  credential MAIL_TOKEN of mail-api.example.com changed

      api: restarts mail-api.example.com

      Activating api v1.0.0
      api v1.0.0 is active (process status only, not application readiness)
  ok  [11:46:06] only the worker restarted
  ok  [11:46:07] worker reads the new value
  ok  [11:46:09] new recipients and unused values change nothing
== [11:46:09] broken inputs leave the running version alone
  ok  [11:46:09] changed SSH host key
  ok  [11:46:10] wrong age identity
  ok  [11:46:11] tampered file
  ok  [11:46:13] unknown field
  ok  [11:46:36] failing install step
  ok  [11:46:37] GitHub unavailable
  ok  [11:46:37] PIDs, files and recorded state are unchanged
== [11:46:37] failed activation
  ok  [11:47:14] crashing worker is rolled back
  ok  [11:47:14] previous release is active
  ok  [11:47:14] previous credentials are in use
== [11:47:14] interrupted activation
Killed
  ok  [11:47:31] plan reports the pending recovery
  ok  [11:47:51] next sync recovers, then converges
== [11:47:51] concurrent runs
  ok  [11:48:25] one run activated, the other found nothing to do
== [11:48:25] systemd timer
  ok  [11:48:26] example units are valid
  ok  [11:48:27] oneshot service succeeds
  ok  [11:48:28] timer can be enabled
== [11:48:30] legacy pilot
  ok  [11:48:56] imperative install still works
  ok  [11:49:23] imperative install refuses a release with secrets
  ok  [11:49:26] sync does not take over silently
  ok  [11:49:36] adopted service reads its credential
  ok  [11:49:36] unrelated service kept its PID
  ok  [11:49:37] stable after adoption
== [11:49:37] manual rollback runbook, then a second cutover
  ok  [11:49:40] uninstall removes unit, credentials and record
  ok  [11:49:42] legacy version serves again without credentials
  ok  [11:49:53] second cutover succeeds
== [11:49:53] leak check
  ok  [11:49:55] canary is absent from units, state, releases, logs, temp files and process environments
== [11:50:07] reboot without a network device, GitHub, Git origin, sops or age key
  interfaces: lo
  host key: 400, sops: absent, github: inactive
  ok  main service reads its credential
  ok  worker was started in this boot and reads its credential
  ok  adopted service reads its credential
== [11:50:41] scenario: exit 0
== [11:52:57] done, exit 0
```

## Not covered

* Real GitHub releases and private repositories; the API is a local fixture.
* A real Node.js app. The runtime in `node_path` is a stand-in script.
* Distributions other than Debian 13, and systemd versions other than 257.
* Power loss of the whole machine. In the VM, sync is killed in mid-activation and the guest
  is then restarted in an orderly way.
* `useradd` itself dying halfway. In the VM, instllr is killed right after it finished.
* Independent restarts and nginx states other than the ones above are only tested with the
  fake systemd.
