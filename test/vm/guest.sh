#!/bin/sh
# Scenarios executed as root inside a disposable guest. All secrets are
# synthetic and all keys are created here.
set -eu
export PATH=/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin HOME=/root
work=/srv/work
infra=$work/infra
api=api.example.com
mail=mail-api.example.com
canary=CANARY-7f3a91

title() { printf '== [%s] %s\n' "$(date +%T)" "$*"; }
ok() { printf '  ok  [%s] %s\n' "$(date +%T)" "$*"; }
fail() { printf '  FAIL %s\n' "$*"; [ ! -f /tmp/out ] || cat /tmp/out; exit 1; }
expect() { d=$1; shift; if "$@" >/tmp/check 2>&1; then ok "$d"; else cat /tmp/check; fail "$d"; fi; }
refuse() { # description, expected message, command...
	d=$1 want=$2; shift 2
	if "$@" >/tmp/out 2>&1; then fail "$d: reported success"; fi
	grep -q -- "$want" /tmp/out || fail "$d: no '$want'"
	ok "$d"
}
sync_offline() { # recovers, then stops because there is no GitHub to plan with
	systemctl stop fake-github
	refuse "$1" "GitHub request failed" instllr sync
	grep -q Recovering /tmp/out || fail "nothing was recovered"
	[ ! -e /var/lib/instllr/pending ] || fail "the journal was kept"
	sleep 1
}
intercept() { # tool, argument pattern, command: run it once in place of the tool, then kill instllr
	rm -f /tmp/intercepted
	cat >/usr/local/sbin/$1 <<EOF
#!/bin/sh
case "\$*" in $2)
	if [ ! -e /tmp/intercepted ]; then : >/tmp/intercepted; $3; kill -9 \$PPID; exit 1; fi;;
esac
exec $(command -v $1) "\$@"
EOF
	chmod 755 /usr/local/sbin/$1
}
killed_sync() { # description, tool
	instllr sync >/tmp/out 2>&1 && fail "sync was not interrupted"
	rm /usr/local/sbin/$2
	[ -e /tmp/intercepted ] || fail "the step was not reached"
	ok "$1"
}
new_secrets() { # database, mail
	printf 'DATABASE_PASSWORD: %s\nMAIL_TOKEN: %s\n' "$1" "$2" | secrets; commit
}
main_uses() { curl -s http://127.0.0.1:8080/ | grep -q "$(sha "$1")"; }
worker_uses() { grep -q "$(sha "$1")" /home/$api/mail.json; }
pilot=pilot.example.com
pilot_manifest='{"run":["{WD}/fixture","serve","127.0.0.1:8090"],"workers":[{"name":"mail","run":["{WD}/fixture","work","/home/pilot.example.com/mail.json"]}]}'
legacy_pilot() { # installs v1.0.0 imperatively and describes it in the infra repository
	release pilot v1.0.0 "$pilot_manifest"
	instllr --host $pilot --port 8090 install acme/pilot >/tmp/out 2>&1 || fail "legacy install"
	mkdir $infra/apps/pilot
	printf 'source: acme/pilot\nversion: v1.0.0\nhost: %s\nport: 8090\n' $pilot >$infra/apps/pilot/deployment.yaml
	echo 'apps: [api, pilot]' >$infra/hosts/vps-01.yaml; commit
}
workdir() { systemctl show -P WorkingDirectory "$1"; }
exe() { sha256sum </proc/$(pid "$1")/exe | cut -d' ' -f1; }
sync_ok() { instllr sync "$@" >/tmp/out 2>&1 || fail "sync"; }
pid() { systemctl show -P MainPID "$1"; }
sha() { printf "$1" | sha256sum | cut -d' ' -f1; }
state() { # files that matter, with mtimes
	find /etc/systemd/system /etc/nginx/sites-enabled /var/lib/instllr/credentials /var/lib/instllr/apps /opt/instllr /var/local/instllr \
		-type f -printf '%p %m %T@ %s\n' 2>/dev/null | sort | sha256sum
}
commit() { git -C $infra add -A; git -C $infra commit -qm change; git -C $infra push -q origin main; }
secrets() { # plaintext on stdin
	(umask 077; cat >$work/plain.yaml)
	sops --encrypt --age "${recipients:-$host_pub,$operator_pub}" $work/plain.yaml >$infra/apps/api/secrets.enc.yaml
	rm $work/plain.yaml
}
release() { # repo tag manifest
	d=/srv/github/acme/$1/$2; mkdir -p "$d" $work/rel
	cp /payload/fixture $work/rel/fixture; printf '%s' "$3" >$work/rel/instllr.json
	tar -C $work/rel -cJf "$d/app.tar.xz" .; echo "$2" >/srv/github/acme/$1/latest
}
manifest='{"require":[{"app":"rt","version":["rt","--version"],"minVersion":"1.2.0"}],
 "install":["rt","install"],"env":{"require":["GREETING"]},"secrets":{"require":["DATABASE_PASSWORD"]},
 "run":["{WD}/fixture","serve","127.0.0.1:8080","$HOME 100% \"q\""],
 "workers":[{"name":"mail","run":["{WD}/fixture","work","/home/api.example.com/mail.json"],"secrets":{"require":["MAIL_TOKEN"]}}]}'

setup() {
	title "setup: $(. /etc/os-release; echo "$PRETTY_NAME"), systemd $(systemctl --version | sed -n '1s/systemd \([0-9]*\).*/\1/p'), $(git --version), $(/payload/sops --version --disable-version-check | head -1), age $(/payload/age --version), $(nginx -v 2>&1)"
	install -m 755 /payload/instllr /payload/sops /payload/age /payload/age-keygen /usr/local/bin/
	mkdir -p $work /etc/instllr /srv/github; chmod 700 /etc/instllr
	git config --global user.name operator; git config --global user.email operator@example.invalid; git config --global init.defaultBranch main

	useradd -m -s /usr/bin/git-shell git
	ssh-keygen -q -t ed25519 -N '' -f /etc/instllr/infra_ed25519
	install -d -o git -g git -m 700 /home/git/.ssh
	echo "restrict $(cat /etc/instllr/infra_ed25519.pub)" >/home/git/.ssh/authorized_keys
	su -s /bin/sh git -c 'git init -q --bare /home/git/infra.git'
	git config --global --add safe.directory '*'
	echo "localhost $(cut -d' ' -f1,2 /etc/ssh/ssh_host_ed25519_key.pub)" >/etc/instllr/known_hosts

	age-keygen -o /etc/instllr/age.keys 2>/dev/null; age-keygen -o $work/operator.keys 2>/dev/null
	host_pub=$(age-keygen -y /etc/instllr/age.keys); operator_pub=$(age-keygen -y $work/operator.keys)
	cat >/etc/instllr/config.yaml <<EOF
host_id: vps-01
repo: git@localhost:infra.git
branch: main
ssh_key_file: /etc/instllr/infra_ed25519
known_hosts_file: /etc/instllr/known_hosts
age_key_file: /etc/instllr/age.keys
node_path: /opt/rt/bin
EOF
	chmod 600 /etc/instllr/*

	# A stand-in for a runtime that lives outside the system PATH.
	mkdir -p /opt/rt/bin
	cat >/opt/rt/bin/rt <<'EOF'
#!/bin/sh
case $1 in --version) echo v1.2.3;; install) { id -u; env; } >install.log;; esac
EOF
	chmod 755 /opt/rt/bin/rt

	rm -f /etc/nginx/sites-enabled/default
	for h in $api pilot.example.com; do
		mkdir -p /etc/letsencrypt/live/$h
		openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 2 -subj "/CN=$h" \
			-keyout /etc/letsencrypt/live/$h/privkey.pem -out /etc/letsencrypt/live/$h/fullchain.pem 2>/dev/null
	done
	systemctl restart nginx
	cp /payload/fixture /usr/local/bin/fixture
	cat >/etc/systemd/system/fake-github.service <<EOF
[Service]
ExecStart=/usr/local/bin/fixture github /srv/github
EOF
	systemctl daemon-reload; systemctl start fake-github

	git init -q $infra; git -C $infra remote add origin /home/git/infra.git
	mkdir -p $infra/hosts $infra/apps/api
	echo 'apps: [api]' >$infra/hosts/vps-01.yaml
	cat >$infra/apps/api/deployment.yaml <<'EOF'
source: acme/api
version: latest
host: api.example.com
port: 8080
server_names: [api.example.com, public.example.com]
ws: true
env:
  GREETING: 'say "hi" 100% = $HOME \ żółć'
EOF
	secret_db='DATABASE_PASSWORD: " pa\"ss=100%$x\\żółć\n"'
	printf '%s\nMAIL_TOKEN: %s\nUNUSED: one\n' "$secret_db" "$canary" | secrets
	commit; chown -R git: /home/git/infra.git
	release api v1.0.0 "$manifest"
}

scenario() {
	setup
	title "doctor"
	rm -f /var/lib/systemd/credential.secret
	refuse "reports a missing host key without creating it" "systemd-creds setup" instllr doctor
	[ ! -e /var/lib/systemd/credential.secret ] || fail "doctor created a key"
	refuse "sync fails closed without a host key" "systemd-creds setup" instllr sync
	systemd-creds setup >/dev/null 2>&1
	expect "passes after bootstrap" instllr doctor

	title "first deployment"
	before=$(state); instllr plan >/tmp/out 2>&1 || fail plan; sed 's/^/      /' /tmp/out
	[ "$before" = "$(state)" ] && ! id $api >/dev/null 2>&1 || fail "plan changed the host"
	ok "plan changed nothing and created no user"
	sync_ok; sed 's/^/      /' /tmp/out
	curl -s http://127.0.0.1:8080/ >/tmp/api.json
	expect "main unit has exact bytes of its credential only" grep -q "\"credentials\":{\"DATABASE_PASSWORD\":\"$(sha ' pa"ss=100%%$x\\żółć\n')\"}" /tmp/api.json
	expect "worker has its credential only" grep -q "\"credentials\":{\"MAIL_TOKEN\":\"$(sha $canary)\"}" /home/$api/mail.json
	expect "public env survives escaping" grep -qF '"greeting":"say \"hi\" 100% = $HOME \\ żółć"' /tmp/api.json
	expect "arguments survive escaping" grep -qF '"$HOME 100% \"q\""' /tmp/api.json
	expect "nginx proxies both names" sh -c "curl -sk --resolve public.example.com:443:127.0.0.1 https://public.example.com/ | grep -q DATABASE_PASSWORD"
	log=$(echo /opt/instllr/releases/$api/*/install.log)
	[ "$(head -1 $log)" = "$(id -u $api)" ] && ! grep -Eq 'TOKEN|SOPS|SSH|INVOCATION' $log || { cat $log; fail "install step context"; }
	ok "install step ran as the app user with a minimal environment"

	title "nothing to do"
	a=$(pid $api) m=$(pid $mail) before=$(state)
	sync_ok; sync_ok; instllr plan >/dev/null
	[ "$a $m $before" = "$(pid $api) $(pid $mail) $(state)" ] || fail "repeated sync changed something"
	ok "repeated sync and plan keep PIDs and mtimes"

	title "secret rotation on the same release"
	printf '%s\nMAIL_TOKEN: %s-2\nUNUSED: one\n' "$secret_db" "$canary" | secrets; commit
	sync_ok; sed 's/^/      /' /tmp/out
	[ "$a" = "$(pid $api)" ] && [ "$m" != "$(pid $mail)" ] || fail "wrong restarts"
	ok "only the worker restarted"
	expect "worker reads the new value" grep -q "$(sha $canary-2)" /home/$api/mail.json
	m=$(pid $mail) before=$(state)
	recipients=$host_pub; printf '%s\nMAIL_TOKEN: %s-2\nUNUSED: two\n' "$secret_db" "$canary" | secrets; recipients=; commit
	sync_ok
	[ "$a $m $before" = "$(pid $api) $(pid $mail) $(state)" ] || fail "re-encryption caused changes"
	ok "new recipients and unused values change nothing"

	title "broken inputs leave the running version alone"
	cp /etc/instllr/known_hosts $work/kh; ssh-keygen -q -t ed25519 -N '' -f $work/other
	echo "localhost $(cut -d' ' -f1,2 $work/other.pub)" >/etc/instllr/known_hosts
	refuse "changed SSH host key" "fetching" instllr sync
	cp $work/kh /etc/instllr/known_hosts
	cp /etc/instllr/age.keys $work/good.keys; cat $work/operator.keys >/etc/instllr/age.keys
	refuse "wrong age identity" "age identity cannot decrypt" instllr sync
	cat $work/good.keys >/etc/instllr/age.keys
	cp $infra/apps/api/secrets.enc.yaml $work/good.yaml
	sed -i '/^UNUSED/d' $infra/apps/api/secrets.enc.yaml; commit
	refuse "tampered file" "integrity verification failed" instllr sync
	cp $work/good.yaml $infra/apps/api/secrets.enc.yaml
	sed -i 's/^ws:/wss:/' $infra/apps/api/deployment.yaml; commit
	refuse "unknown field" "wss not found" instllr sync
	sed -i 's/^wss:/ws:/' $infra/apps/api/deployment.yaml; commit
	release api v1.0.1 "$(echo "$manifest" | sed 's/"install":\["rt","install"\]/"install":["false"]/')"
	refuse "failing install step" "install step" instllr sync
	systemctl stop fake-github
	refuse "GitHub unavailable" "GitHub request failed" instllr sync
	systemctl start fake-github
	[ "$a $m $before" = "$(pid $api) $(pid $mail) $(state)" ] || fail "a failed run changed something"
	ok "PIDs, files and recorded state are unchanged"

	title "failed activation"
	release api v1.0.2 "$(echo "$manifest" | sed 's/"work","[^"]*"/"crash"/')"
	refuse "crashing worker is rolled back" "previous version restored" instllr sync
	expect "previous release is active" sh -c "systemctl is-active $api $mail && systemctl show -P WorkingDirectory $mail | grep -q v1.0.0"
	expect "previous credentials are in use" grep -q "$(sha $canary-2)" /home/$api/mail.json

	title "interrupted activation"
	release api v1.1.0 "$manifest"
	instllr sync >/tmp/out 2>&1 & s=$!
	while [ ! -e /var/lib/instllr/pending ]; do sleep 0.02; done; sleep 1; kill -9 $s; wait $s || true
	[ -e /var/lib/instllr/pending/journal.json ] || fail "no journal"
	expect "plan reports the pending recovery" sh -c 'instllr plan | grep -q "interrupted activation of api is pending"'
	sync_ok; expect "next sync recovers, then converges" sh -c "grep -q Recovering /tmp/out && systemctl show -P WorkingDirectory $api | grep -q v1.1.0"

	title "concurrent runs"
	release api v1.2.0 "$manifest"
	instllr sync >/tmp/c1 2>&1 & p1=$!; instllr sync >/tmp/c2 2>&1 & p2=$!
	wait $p1 || { cat /tmp/c1; fail "first run"; }; wait $p2 || { cat /tmp/c2; fail "second run"; }
	[ "$(cat /tmp/c1 /tmp/c2 | grep -c '^Activating')" = 1 ] || fail "activated twice"
	ok "one run activated, the other found nothing to do"

	title "systemd timer"
	cp /payload/instllr-sync.service /payload/instllr-sync.timer /etc/systemd/system/; systemctl daemon-reload
	expect "example units are valid" systemd-analyze verify /etc/systemd/system/instllr-sync.service /etc/systemd/system/instllr-sync.timer
	expect "oneshot service succeeds" systemctl start instllr-sync.service
	expect "timer can be enabled" systemctl enable --now instllr-sync.timer
	systemctl disable -q --now instllr-sync.timer

	title "legacy pilot"
	release pilot v1.0.0 '{"env":{"require":["TOKEN"]},"run":["{WD}/fixture","serve","127.0.0.1:8090"]}'
	echo "TOKEN=$canary-legacy" >$work/pilot.env
	expect "imperative install still works" instllr --host pilot.example.com --port 8090 --app-env-file $work/pilot.env install acme/pilot
	install -d -m 700 /root/instllr-backup
	cp -p /etc/systemd/system/pilot.example.com.service /etc/nginx/sites-enabled/pilot.example.com.conf /var/local/instllr/pilot.example.com /root/instllr-backup/
	release pilot v1.1.0 '{"secrets":{"require":["TOKEN"]},"run":["{WD}/fixture","serve","127.0.0.1:8090"]}'
	refuse "imperative install refuses a release with secrets" "sync --adopt" instllr --host pilot.example.com --port 8090 --app-env-file $work/pilot.env install acme/pilot
	mkdir $infra/apps/pilot
	printf 'source: acme/pilot\nversion: v1.1.0\nhost: pilot.example.com\nport: 8090\n' >$infra/apps/pilot/deployment.yaml
	(umask 077; echo "TOKEN: $canary-3" >$work/plain.yaml); sops --encrypt --age $host_pub $work/plain.yaml >$infra/apps/pilot/secrets.enc.yaml; rm $work/plain.yaml
	echo 'apps: [api, pilot]' >$infra/hosts/vps-01.yaml; commit
	a=$(pid $api)
	refuse "sync does not take over silently" "sync --adopt pilot" instllr sync
	sync_ok --adopt pilot
	expect "adopted service reads its credential" sh -c "curl -s http://127.0.0.1:8090/ | grep -q $(sha $canary-3)"
	[ "$a" = "$(pid $api)" ] || fail "unrelated service restarted"
	ok "unrelated service kept its PID"
	sync_ok; expect "stable after adoption" grep -q 'No changes' /tmp/out

	title "manual rollback runbook, then a second cutover"
	instllr --name pilot.example.com uninstall >/tmp/out 2>&1 || fail uninstall
	expect "uninstall removes unit, credentials and record" sh -c 'for f in /etc/systemd/system/pilot.example.com.service /etc/nginx/sites-enabled/pilot.example.com.conf /var/lib/instllr/credentials/pilot.example.com/TOKEN /var/lib/instllr/apps/pilot.json; do [ ! -e $f ] || exit 1; done'
	cp -p /root/instllr-backup/*pilot.example.com.service /etc/systemd/system/
	cp -p /root/instllr-backup/pilot.example.com.conf /etc/nginx/sites-enabled/
	cp -p /root/instllr-backup/pilot.example.com /var/local/instllr/
	systemctl daemon-reload; systemctl enable -q --now pilot.example.com; nginx -t 2>/dev/null; systemctl reload nginx; sleep 1
	expect "legacy version serves again without credentials" sh -c "curl -s http://127.0.0.1:8090/ | grep -q '\"credentials\":{}'"
	sync_ok --adopt pilot
	expect "second cutover succeeds" sh -c "curl -s http://127.0.0.1:8090/ | grep -q $(sha $canary-3)"
	rm -r $work/pilot.env /root/instllr-backup

	title "leak check"
	rm -rf $work/rel /tmp/out /tmp/check
	if grep -rlF "$canary" /etc /var/lib/instllr /opt/instllr /var/log /tmp /var/tmp /var/local 2>/dev/null; then fail "canary on disk"; fi
	if journalctl -o cat --no-pager | grep -F "$canary"; then fail "canary in journal"; fi
	for p in $(pid $api) $(pid $mail) $(pid pilot.example.com); do
		if tr '\0' '\n' </proc/$p/environ | grep -F "$canary"; then fail "canary in environment"; fi
	done
	ok "canary is absent from units, state, releases, logs, temp files and process environments"
}

ownership() {
	setup; systemd-creds setup >/dev/null 2>&1
	title "service accounts"
	useradd -m -s /bin/bash $api; entry=$(getent passwd $api)
	refuse "plan rejects an unrelated user with a matching home" "nothing shows that instllr created it" instllr plan
	refuse "sync rejects it too" "nothing shows that instllr created it" instllr sync
	[ "$entry" = "$(getent passwd $api)" ] && [ ! -e /etc/systemd/system/$api.service ] || fail "the host was changed"
	userdel -r $api 2>/dev/null
	intercept useradd '*' '/usr/sbin/useradd "$@"'
	killed_sync "killed right after useradd" useradd
	grep -q creating /var/lib/instllr/accounts/$api.json && id $api >/dev/null || fail "no receipt of the creation"
	sync_ok; expect "the retry recognises its own account and deploys" systemctl is-active $api $mail
	expect "the account has no login shell" sh -c "getent passwd $api | grep -q ':/usr/sbin/nologin$'"
	expect "its identity is recorded" grep -q "\"uid\": $(id -u $api)," /var/lib/instllr/accounts/$api.json
	a=$(pid $api) m=$(pid $mail) before=$(state)
	usermod -g games $api
	refuse "a changed primary group blocks a no-op sync" "was recorded as" instllr sync
	usermod -g $api $api
	sync_ok; expect "and is fine once reverted" grep -q 'No changes' /tmp/out

	title "ownership across commands"
	release other v1.0.0 '{"run":["{WD}/fixture","serve","127.0.0.1:8091"]}'
	refuse "install over a managed worker" "worker of app api" instllr --name $mail --port 8091 install acme/other
	refuse "install over a managed nginx file" "nginx configuration of app api" instllr --name other --host $api --port 8091 install acme/other
	refuse "uninstall of a managed worker" "worker of app api" instllr --name $mail uninstall
	refuse "uninstall with another host" "use only --name" instllr --name $api --host $pilot uninstall
	if id other >/dev/null 2>&1; then fail "a user was created"; fi
	[ "$a $m $before" = "$(pid $api) $(pid $mail) $(state)" ] || fail "a rejected command changed something"
	ok "PIDs, files and users are unchanged"

	title "adoption at the same tag"
	legacy_pilot
	old=$(workdir $pilot)
	cp -p $old/fixture $old/modified; echo local-change >>$old/modified; mv $old/modified $old/fixture; systemctl restart $pilot mail-$pilot; sleep 1
	good=$(sha256sum </payload/fixture | cut -d' ' -f1)
	[ "$(exe $pilot)" != "$good" ] || fail "the modification is not running"
	rm /var/lib/instllr/accounts/$pilot.json # as if an older version had installed it
	instllr plan --adopt pilot >/tmp/out 2>&1 || fail plan; sed 's/^/      /' /tmp/out
	expect "plan announces the reinstallation" grep -q "reinstalls v1.0.0 from its release asset" /tmp/out
	sync_ok --adopt pilot
	for u in $pilot mail-$pilot; do
		case $(workdir $u) in /opt/instllr/releases/$pilot/*) ;; *) fail "$u runs in $(workdir $u)";; esac
		[ "$(exe $u)" = "$good" ] || fail "$u does not run the released program"
	done
	ok "main unit and worker run the released program from the new directory"
	expect "the old tree is untouched" grep -q local-change $old/fixture
	p=$(pid $pilot) w=$(pid mail-$pilot) before=$(state)
	sync_ok; [ "$p $w $before" = "$(pid $pilot) $(pid mail-$pilot) $(state)" ] || fail "not stable"
	ok "the next sync changes nothing"
	rm -r $old; systemctl restart $pilot mail-$pilot; sleep 1
	expect "services run without the old tree" systemctl is-active $pilot mail-$pilot

	title "decommissioning and reinstalling"
	instllr --name $pilot uninstall >/tmp/out 2>&1 || fail uninstall
	sync_ok; expect "the remaining account is accepted again" systemctl is-active $pilot
	instllr --name $pilot uninstall >/tmp/out 2>&1 || fail uninstall
	rm /var/lib/instllr/accounts/$pilot.json
	refuse "without its record it is not" "nothing shows that instllr created it" instllr sync
	# The manual claim from docs/sync.md.
	name=$pilot
	(umask 077; printf '{"version":1,"name":"%s","uid":%d,"gid":%d,"home":"%s"}\n' "$name" \
		"$(id -u "$name")" "$(id -g "$name")" "$(getent passwd "$name" | cut -d: -f6)" \
		>"/var/lib/instllr/accounts/$name.json")
	sync_ok; expect "until an operator claims it" systemctl is-active $pilot
	expect "doctor agrees" instllr doctor
}

recovery() {
	setup; systemd-creds setup >/dev/null 2>&1
	new_secrets old-db old-mail; sync_ok

	title "worker restarted by something else during an activation"
	a=$(pid $api) m=$(pid $mail) n=$(pid nginx)
	id=$(systemctl show -P InvocationID $mail); kill -9 $m; sleep 1
	[ "$(systemctl show -P InvocationID $mail)" != "$id" ] && systemctl is-active -q $mail || fail "automatic restarts keep the invocation ID"
	ok "systemd gives automatic restarts a new invocation ID"
	m=$(pid $mail); new_secrets new-db new-mail
	intercept systemctl "'restart $api.service'" "/usr/bin/systemctl restart $mail; sleep 1; cp /home/$api/mail.json /tmp/during.json"
	killed_sync "killed after an independent restart of the worker" systemctl
	expect "the worker had loaded the new value" grep -q "$(sha new-mail)" /tmp/during.json
	sync_offline "the next run recovers in the same boot"
	expect "the running worker uses the old value again" worker_uses old-mail
	[ "$m" != "$(pid $mail)" ] && [ "$a" = "$(pid $api)" ] && [ "$n" = "$(pid nginx)" ] || fail "wrong restarts"
	ok "main process and nginx, which were unaffected, kept their PIDs"
	systemctl start fake-github; sync_ok
	expect "then the change is applied" worker_uses new-mail

	title "nginx was not running before"
	systemctl stop nginx; conf=$(sha256sum /etc/nginx/sites-enabled/$api.conf)
	sed -i 's/^ws: true/ws: false/' $infra/apps/api/deployment.yaml; commit
	intercept systemctl "'reload-or-restart nginx.service'" "/usr/bin/systemctl reload-or-restart nginx.service; /usr/bin/systemctl is-active nginx >/tmp/during"
	killed_sync "killed after nginx was started" systemctl
	expect "nginx had been started" grep -qx active /tmp/during
	sync_offline "the next run recovers"
	now=$(systemctl is-active nginx || true)
	[ "$now" = inactive ] && [ "$conf" = "$(sha256sum /etc/nginx/sites-enabled/$api.conf)" ] || fail "nginx is $now"
	ok "nginx is stopped again and has its old configuration"
	systemctl start nginx fake-github; sync_ok
	expect "then the change is applied" sh -c "! grep -q Upgrade /etc/nginx/sites-enabled/$api.conf && systemctl is-active nginx"

	title "host restarted in the middle of an activation"
	new_secrets newer-db newer-mail
	intercept systemctl "'restart $api.service'" ":"
	killed_sync "killed after both credentials were replaced" systemctl
	exit 42
}

recovery_rebooted() {
	expect "services booted with the unfinished generation" worker_uses newer-mail
	n=$(pid nginx)
	sync_offline "the next run recovers"
	expect "main unit uses the old value" main_uses new-db
	expect "worker uses the old value" worker_uses new-mail
	[ "$n" = "$(pid nginx)" ] && systemctl is-active -q nginx || fail "nginx was touched"
	ok "nginx, which was not involved, was left alone"
	systemctl start fake-github; sync_ok
	expect "then the change is applied" worker_uses newer-mail
}

upgrade() {
	setup; systemd-creds setup >/dev/null 2>&1
	title "state of the previous version"
	old_version() { install -m 755 /payload/instllr-previous /usr/local/bin/instllr; }
	new_version() { install -m 755 /payload/instllr /usr/local/bin/instllr; }
	old_version
	new_secrets old-db old-mail; sync_ok
	legacy_pilot; sync_ok --adopt pilot
	case $(workdir $pilot) in /home/*) ;; *) fail "the previous version behaves differently";; esac
	[ ! -e /var/lib/instllr/accounts ] || fail "the previous version recorded accounts"
	ok "deployed one app and adopted another at the same tag"
	new_version; a=$(pid $api) m=$(pid $mail)
	instllr plan >/tmp/out 2>&1 || fail plan; sed 's/^/      /' /tmp/out
	sync_ok
	[ "$a $m" = "$(pid $api) $(pid $mail)" ] && [ -e /var/lib/instllr/accounts/$api.json ] && [ -e /var/lib/instllr/accounts/$pilot.json ] || fail "identities"
	ok "identities are recorded without restarting the deployed app"
	case $(workdir $pilot) in /opt/instllr/releases/*) ok "the adopted app is restaged once";; *) fail "not restaged";; esac
	sync_ok; expect "the next sync changes nothing" grep -q 'No changes' /tmp/out
	expect "doctor passes" instllr doctor
	old_version; sync_ok; expect "the previous version still accepts the state" grep -q 'No changes' /tmp/out

	title "journal of the previous version"
	n=$(pid nginx); new_secrets new-db new-mail
	intercept systemctl "'restart $api.service'" "/usr/bin/systemctl restart $mail; sleep 1"
	killed_sync "previous version killed in mid-activation" systemctl
	new_version
	sync_offline "the new version recovers it"
	expect "main unit uses the old value" main_uses old-db
	expect "worker uses the old value" worker_uses old-mail
	[ "$n" = "$(pid nginx)" ] || fail "nginx was touched"
	systemctl start fake-github; sync_ok
	expect "then the change is applied" worker_uses new-mail
}

prepare_offline() {
	systemctl disable -q --now ssh 2>/dev/null || true
	mv /etc/instllr/age.keys /etc/instllr/age.keys.away; mv /usr/local/bin/sops /usr/local/bin/sops.away
	cat >/usr/local/bin/offline-check <<EOF
#!/bin/sh
say() { echo "OFFLINE: \$*" >/dev/ttyS0; }
result=pass
say "interfaces: \$(ls /sys/class/net | tr '\n' ' ')"
say "host key: \$(stat -c %a /var/lib/systemd/credential.secret), sops: \$(command -v sops || echo absent), github: \$(systemctl is-active fake-github)"
check() { if sh -c "\$2"; then say "ok  \$1"; else say "FAIL \$1"; result=fail; fi; }
check "main service reads its credential" "curl -s http://127.0.0.1:8080/ | grep -q $(sha ' pa"ss=100%%$x\\żółć\n')"
check "worker was started in this boot and reads its credential" "test /home/$api/mail.json -nt /proc/1 && grep -q $(sha $canary-2) /home/$api/mail.json"
check "adopted service reads its credential" "curl -s http://127.0.0.1:8090/ | grep -q $(sha $canary-3)"
echo "OFFLINE-RESULT $1 \$result" >/dev/ttyS0
EOF
	chmod 755 /usr/local/bin/offline-check
	cat >/etc/systemd/system/offline-check.service <<EOF
[Unit]
After=$api.service $mail.service pilot.example.com.service
[Service]
Type=oneshot
ExecStartPre=/bin/sleep 3
ExecStart=/usr/local/bin/offline-check
[Install]
WantedBy=multi-user.target
EOF
	systemctl daemon-reload; systemctl enable -q offline-check
}

case $1 in
scenario | ownership | recovery | upgrade) $1 ;;
recovery-rebooted) recovery_rebooted ;;
prepare-offline) prepare_offline "$2" ;;
esac
