#!/usr/bin/env bash
# Smoke-tests a built zs-proxy image: docker-smoke.sh <image> [version].
#
# CI runs it on a pull request's image and the release workflow on the tag's
# image before it is pushed, so the two can't check different things. It covers
# what a compile can't show: the image runs as its declared non-root user, /data
# takes a wallet on the encrypted file (the KeyringBackend stamp, not just the
# flag), and the default command serves in the foreground. With a version, it
# also checks the binary was stamped with it, since a dropped build arg still
# builds.
set -euo pipefail

image="${1:?usage: docker-smoke.sh <image> [version]}"
want_version="${2:-}"

fail() {
	echo "::error::$*" >&2
	exit 1
}

volume="zs-smoke-$$"
cleanup() { docker volume rm -f "$volume" >/dev/null 2>&1 || true; }
trap cleanup EXIT

entrypoint="$(docker inspect --format '{{json .Config.Entrypoint}}' "$image")"
cmd="$(docker inspect --format '{{range .Config.Cmd}}{{.}} {{end}}' "$image")"
[[ "$entrypoint" == '["zs-proxy"]' ]] || fail "entrypoint is $entrypoint, want [\"zs-proxy\"]"
[[ "$cmd" == 'proxy start --foreground ' ]] || fail "cmd is '$cmd', want 'proxy start --foreground'"

version="$(docker run --rm "$image" version)"
echo "$version"
if [[ -n "$want_version" ]]; then
	first="${version%%$'\n'*}"
	[[ "$first" == "zs-proxy $want_version ("* ]] || fail "image reports '$first', want version $want_version"
fi

# A named volume on the documented path: Docker seeds it with /data's ownership,
# so a wallet written as uid 10001 proves the image's user and directory line up.
docker volume create "$volume" >/dev/null
docker run --rm -v "$volume:/data" -e ZEROSIGNAL_KEYSTORE_PASSPHRASE=ci "$image" wallet new >/dev/null
addr="$(docker run --rm -v "$volume:/data" -e ZEROSIGNAL_KEYSTORE_PASSPHRASE=ci "$image" wallet address)"
[[ -n "$addr" ]] || fail 'the wallet has no address'

# /data is the whole restart surface, so a second container must find the same
# wallet, on the file backend this image stamps.
again="$(docker run --rm -v "$volume:/data" -e ZEROSIGNAL_KEYSTORE_PASSPHRASE=ci "$image" wallet address)"
[[ "$again" == "$addr" ]] || fail "wallet did not survive a second container ($again != $addr)"
docker run --rm -v "$volume:/data" --entrypoint sh "$image" \
	-c 'grep -q "\"backend\": \"file\"" /data/wallet.json' \
	|| fail 'wallet is not on the encrypted file backend'

# The daemon form forks, leaves nothing running and exits 0, so the no-wallet
# refusal's non-zero exit is what pins the foreground form.
if docker run --rm "$image"; then
	fail 'the default command exited 0 with no wallet: it forked instead of serving in the foreground'
fi

echo "smoke test passed: $image"
