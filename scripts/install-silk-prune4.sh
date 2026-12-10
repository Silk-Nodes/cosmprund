#!/usr/bin/env bash
# Upgrade the stock Silk Nodes prune3 snapshot producer using this release.
# Run as the node owner. The publisher, cron and systemd stay idle during setup.
set -Eeuo pipefail
umask 077

fail() { printf '%s\n' "$*" >&2; exit 1; }
digest() { sha256sum < "$1" | cut -d' ' -f1; }
package=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)
home="$HOME/.epixd"
install_dir="$HOME/silk-epix-snapshot"
old=9e25c77da45cc5b33a32734bc10b9726fb83230ae8d9da0815537605b824dc5d
new=a6b06acfc69b1c0c18570833a9d7989eaf12e94c5b6c4c6fba4e8bd0dc7a8d3c
before=db458784688863a9faa1166bfa0c80f33812e1d7055bebd152873a1cca980510
after=634f6e44d4bd2938cf96d7d3308c9d4981e5e4ad317a3b7f30c47f147825c7ef
inspector=a7a03c4e054f3164946c566bfdd3e467d5cf1b3409a3deb167749d51fa53973c
tool=cosmprund-epix-prune4
script=epix-snapshot.sh

[[ $(uname -sm) == 'Linux x86_64' ]] || fail 'This build requires Linux x86-64.'
[[ -d $home && -O $home && -d $install_dir && -O $install_dir ]] ||
    fail 'Run as the owner of an existing Silk Nodes snapshot installation.'
[[ ${EPIX_HOME:-$home} == "$home" && ${EPIX_SNAPSHOT_BIN:-$install_dir/bin} == "$install_dir/bin" ]] ||
    fail 'Custom paths detected. Review the installation manually.'
cd -- "$install_dir"
exec 9>>"$home/.epix-snapshot.lock"
flock -n 9 || fail 'Snapshot job is busy. Retry after it finishes.'
[[ ! -e $home/.snapshot-prune-in-progress ]] || fail 'Resolve the pending prune before upgrading.'
[[ -d bin && ! -L bin && -f $script && ! -L $script && -x $script && -f SHA256SUMS && ! -L SHA256SUMS ]] ||
    fail 'Expected a stock snapshot installation and checksum file.'
[[ -x bin/epix-db-inspect && $(digest bin/epix-db-inspect) == "$inspector" ]] ||
    fail 'The installed database inspector differs from the tested version.'
current=$(digest "$script")
if [[ $current == "$after" ]]; then
    [[ -x bin/$tool && $(digest "bin/$tool") == "$new" ]] || fail 'Check the existing prune4 binary.'
    "bin/$tool" --version
    echo 'Prune4 is already installed.'
    exit 0
fi
[[ $current == "$before" ]] || fail 'Unrecognized publisher. Local edits were left untouched.'
[[ -x bin/cosmprund-epix-prune3 && $(digest bin/cosmprund-epix-prune3) == "$old" ]] ||
    fail 'Check the existing prune3 installation.'
grep -Fxq "$before  $script" SHA256SUMS || fail 'Unexpected publisher checksum entry.'
[[ ! -L bin/$tool && ( ! -e bin/$tool || -f bin/$tool ) ]] || fail 'Unexpected prune4 path.'
if [[ -e bin/$tool && $(digest "bin/$tool") != "$new" ]]; then
    fail 'A different prune4 binary is already installed. Review it first.'
fi

stage=$(mktemp -d .prune4-install.XXXXXXXX)
trap 'rm -rf -- "$stage"' EXIT
install -m 0755 -- "$package/$tool" "$stage/$tool"
[[ $(digest "$stage/$tool") == "$new" ]] || fail 'Prune4 checksum mismatch.'
"$stage/$tool" --version
sed -e 's/cosmprund-epix-prune3/cosmprund-epix-prune4/g' \
    -e "s/$old/$new/g" -e 's/ec_flags/history_flags/g' \
    -e 's/(--prune-expired-extended-commits)/(--prune-expired-extended-commits --prune-expired-headers --prune-expired-consensus-history)/' \
    "$script" > "$stage/$script"
[[ $(digest "$stage/$script") == "$after" ]] || fail 'Updated publisher failed verification.'
bash -n "$stage/$script"
chmod --reference="$script" "$stage/$script"
sed -e "s/^$before  epix-snapshot\.sh$/$after  epix-snapshot.sh/" \
    -e '/  bin\/cosmprund-epix-prune4$/d' SHA256SUMS > "$stage/SHA256SUMS"
printf '%s  bin/%s\n' "$new" "$tool" >> "$stage/SHA256SUMS"
chmod --reference=SHA256SUMS "$stage/SHA256SUMS"

backup=$(mktemp -d "$install_dir/.before-prune4.XXXXXXXX")
cp -p -- "$script" SHA256SUMS "$backup/"
printf 'Previous publisher and checksums saved in %s\n' "$backup"
mv -T -- "$stage/$tool" "bin/$tool"
mv -T -- "$stage/$script" "$script"
mv -T -- "$stage/SHA256SUMS" SHA256SUMS
echo 'Prune4 installed. The next scheduled snapshot will use it. No service was restarted.'
