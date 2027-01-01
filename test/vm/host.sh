#!/bin/sh
# Runs inside the container: prepares the guest disk once, then boots a
# throwaway overlay, runs the scenario and reboots it without any network.
set -eu
cd /vm
say() { echo "== [$(date +%T)] $*"; }
image=https://cloud.debian.org/images/cloud/trixie/latest/debian-13-genericcloud-amd64.qcow2

qemu() { # disk nic serial-file
	qemu-system-x86_64 -enable-kvm -cpu host -smp 2 -m 1024 -nographic -monitor none -serial "file:$3" \
		-drive "file=$1,if=virtio,cache=unsafe" -drive file=seed.iso,if=virtio,format=raw,readonly=on -device virtio-rng-pci $2
}
ssh_guest() {
	ssh -q -i key -p 2222 -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o ConnectTimeout=3 root@127.0.0.1 "$@"
}
wait_ssh() {
	for _ in $(seq 90); do ssh_guest true 2>/dev/null && return; sleep 1; done
	echo "guest did not boot"; tail -50 serial.log; exit 1
}
net='-nic user,model=virtio-net-pci,hostfwd=tcp:127.0.0.1:2222-:22'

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
	qemu building.qcow2 "$net" serial.log &
	wait_ssh
	ssh_guest 'cloud-init status --wait >/dev/null; command -v nginx git curl xz && touch /etc/cloud/cloud-init.disabled && sync && systemctl poweroff' || true
	wait
	mv building.qcow2 prepared.qcow2
fi

say "booting"
rm -f run.qcow2 serial.log offline.log
run=$(cat /proc/sys/kernel/random/uuid) # proves that the offline result is from this run
qemu-img create -q -f qcow2 -b prepared.qcow2 -F qcow2 run.qcow2
qemu run.qcow2 "$net" serial.log &
wait_ssh
tar -C /payload -c . | ssh_guest 'mkdir -p /payload && tar -C /payload -x'
status=0
ssh_guest 'sh /payload/guest.sh scenario' || status=$?
if [ $status = 0 ]; then
	ssh_guest "sh /payload/guest.sh prepare-offline $run; sync; systemctl poweroff" || true
	wait
	say "reboot without a network device, GitHub, Git origin, sops or age key"
	qemu run.qcow2 '-nic none' offline.log &
	for _ in $(seq 90); do grep -q "OFFLINE-RESULT $run" offline.log 2>/dev/null && break; sleep 1; done
	sed -n 's/\r$//; s/^.*OFFLINE: /  /p' offline.log
	grep -q "OFFLINE-RESULT $run pass" offline.log || { echo "offline boot failed"; tail -30 offline.log; status=1; }
fi
say "done"
rm -f run.qcow2
exit $status
