#!/bin/sh
# Runs inside the container: prepares the guest disk once, then runs each
# scenario on its own throwaway overlay, two at a time. The main one is rebooted
# without any network at the end.
set -eu
cd /vm
say() { echo "== [$(date +%T)] $*"; }
image=https://cloud.debian.org/images/cloud/trixie/latest/debian-13-genericcloud-amd64.qcow2

qemu() { # disk nic serial-file
	qemu-system-x86_64 -enable-kvm -cpu host -smp 2 -m 512 -nographic -monitor none -serial "file:$3" \
		-drive "file=$1,if=virtio,cache=unsafe" -drive file=seed.iso,if=virtio,format=raw,readonly=on -device virtio-rng-pci $2
}
ssh_guest() { # uses $port
	ssh -q -i key -p $port -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o ConnectTimeout=3 root@127.0.0.1 "$@"
}
wait_ssh() { # serial-file
	for _ in $(seq 90); do ssh_guest true 2>/dev/null && return; sleep 1; done
	echo "guest did not boot"; tail -50 $1; exit 1
}
nic() { echo "-nic user,model=virtio-net-pci,hostfwd=tcp:127.0.0.1:$port-:22"; }
port=2222

if [ ! -f prepared.qcow2 ]; then
	say "preparing the guest disk (first run only)"
	rm -f key key.pub
	ssh-keygen -q -t ed25519 -N '' -f key
	mkdir -p seed
	echo 'instance-id: instllr' >seed/meta-data
	cat >seed/user-data <<EOF
#cloud-config
disable_root: false
users:
  - name: root
    ssh_authorized_keys: ["$(cat key.pub)"]
package_update: true
packages: [nginx-light, git, curl, xz-utils]
EOF
	xorriso -as mkisofs -quiet -V cidata -J -r -o seed.iso seed
	if [ ! -f /base.qcow2 ]; then
		echo "pass BASE_IMAGE=/path/to/$(basename $image), downloaded from $image"; exit 1
	fi
	cp /base.qcow2 building.qcow2
	qemu building.qcow2 "$(nic)" serial.log &
	wait_ssh serial.log
	ssh_guest 'cloud-init status --wait >/dev/null; command -v nginx git curl xz && touch /etc/cloud/cloud-init.disabled && sync && systemctl poweroff' || true
	wait
	mv building.qcow2 prepared.qcow2
fi

vm() { # scenario port
	name=$1 port=$2 disk=run-$1.qcow2 status=0
	rm -f $disk $name.log offline.log
	run=$(cat /proc/sys/kernel/random/uuid) # proves that the offline result is from this run
	qemu-img create -q -f qcow2 -b prepared.qcow2 -F qcow2 $disk
	qemu $disk "$(nic)" $name.log &
	say "$name: booting"
	wait_ssh $name.log
	tar -C /payload -c . | ssh_guest 'mkdir -p /payload && tar -C /payload -x'
	ssh_guest "sh /payload/guest.sh $name" || status=$?
	if [ $status = 42 ]; then # the scenario continues after a restart of the guest
		ssh_guest 'sync; systemctl reboot' || true
		sleep 5
		wait_ssh $name.log
		status=0; ssh_guest "sh /payload/guest.sh $name-rebooted" || status=$?
	fi
	if [ $status != 0 ] || [ $name != scenario ]; then
		ssh_guest 'systemctl poweroff' || true
		wait
	else
		ssh_guest "sh /payload/guest.sh prepare-offline $run; sync; systemctl poweroff" || true
		wait
		say "reboot without a network device, GitHub, Git origin, sops or age key"
		qemu $disk '-nic none' offline.log &
		for _ in $(seq 90); do grep -q "OFFLINE-RESULT $run" offline.log 2>/dev/null && break; sleep 1; done
		sed -n 's/\r$//; s/^.*OFFLINE: /  /p' offline.log
		grep -q "OFFLINE-RESULT $run pass" offline.log || { echo "offline boot failed"; tail -30 offline.log; status=1; }
		kill $!; wait || true
	fi
	rm -f $disk
	say "$name: exit $status"
	return $status
}

# Output is printed per VM, so that the parallel runs stay readable.
( vm scenario 2222 ) >scenario.out 2>&1 & first=$!
second=0
for name in ownership recovery ${PREVIOUS:+upgrade}; do
	( vm $name 2223 ) 2>&1 || second=1
done
result=0
wait $first || result=1
cat scenario.out
[ $second = 0 ] || result=1
say "done, exit $result"
exit $result
