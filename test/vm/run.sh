#!/bin/sh
# Opt-in end-to-end test on a disposable QEMU VM. Needs Docker and /dev/kvm.
# Nothing on this machine is modified apart from the Docker image and the
# volume "instllr-vmtest", which caches the prepared guest disk.
#
# TOOLS must name a directory with Linux sops, age and age-keygen binaries.
# PREVIOUS may name a commit: the "upgrade" scenario then installs with that
# version first and continues with the current one.
set -eu
cd "$(dirname "$0")/../.."
: "${TOOLS:?set TOOLS to a directory containing sops, age and age-keygen}"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
export CGO_ENABLED=0
go build -ldflags '-X main.githubAPI=http://127.0.0.1:9000' -o "$work/instllr" .
go build -o "$work/fixture" ./test/vm/fixture
if [ -n "${PREVIOUS:-}" ]; then
	mkdir "$work/src" && git archive "$PREVIOUS" | tar -C "$work/src" -x
	(cd "$work/src" && go build -ldflags '-X main.githubAPI=http://127.0.0.1:9000' -o "$work/instllr-previous" .)
	rm -rf "$work/src"
fi
cp "$TOOLS/sops" "$TOOLS/age" "$TOOLS/age-keygen" test/vm/guest.sh "$work/"
cp examples/systemd/instllr-sync.service examples/systemd/instllr-sync.timer "$work/"
docker build -q -t instllr-vmtest test/vm >/dev/null
docker run --rm --device /dev/kvm --memory 1800m --cpus 4 -e PREVIOUS \
	-v instllr-vmtest:/vm -v "$work:/payload:ro" -v "$PWD/test/vm/host.sh:/host.sh:ro" \
	${BASE_IMAGE:+-v "$BASE_IMAGE:/base.qcow2:ro"} instllr-vmtest sh /host.sh
