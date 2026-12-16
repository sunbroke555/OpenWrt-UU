#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"
root=$PWD
version=${1:-$(head -1 versions)}
scripts/prepare "$version"
builder=${UU_CACHE:-$root/work}/$version
overlay=$(mktemp -d)
trap 'rm -rf "$overlay"' EXIT
cp -a files/. "$overlay/"
if [[ -n ${SSH_PUBLIC_KEY:-} ]]; then
    # ssh-keygen -l also accepts private keys. Only allow a single public key line.
    awk 'NR != 1 || $1 !~ /^(ssh-ed25519|ssh-rsa|ecdsa-sha2-nistp(256|384|521))$/ {exit 1}' "$SSH_PUBLIC_KEY"
    ssh-keygen -lf "$SSH_PUBLIC_KEY" >/dev/null
    install -m 600 -D "$SSH_PUBLIC_KEY" "$overlay/etc/dropbear/authorized_keys"
fi
sed -i -e 's/^CONFIG_GRUB_TITLE=.*/CONFIG_GRUB_TITLE="OpenWrt-UU"/' \
    -e 's/^CONFIG_TARGET_ROOTFS_PARTSIZE=.*/CONFIG_TARGET_ROOTFS_PARTSIZE=64/' \
    -e '/^CONFIG_TARGET_ROOTFS_\(SQUASHFS\|TARGZ\)=y/d' "$builder/.config"
# apk can emit multiple space-separated tags on the ABI line.
if grep -q "grep openwrt:abiversion" "$builder/Makefile"; then
    sed -i 's/| grep openwrt:abiversion |/| xargs -n1 | grep "^openwrt:abiversion=" |/' "$builder/Makefile"
fi
packages="qemu-ga kmod-tun kmod-nfnetlink kmod-nf-conntrack-netlink ca-bundle -ppp -ppp-mod-pppoe -odhcp6c -odhcpd-ipv6only"
if [[ ${WEB:-1} == 1 ]]; then
    (cd console && CGO_ENABLED=0 go build -mod=readonly -trimpath -ldflags="-s -w" -o "$overlay/usr/sbin/uu-console" .)
else
    rm "$overlay/etc/init.d/uu-console"
fi
# The two NICs share a trusted LAN. Leave nftables policy to UU, including
# its local listeners and peer traffic. Keep fw4 installed for manual use.
make -C "$builder" image PROFILE=generic FILES="$overlay" PACKAGES="$packages" DISABLED_SERVICES="firewall"
out=$root/dist/$version
mkdir -p "$out"
cp "$builder"/bin/targets/x86/64/*-ext4-combined-efi.img.gz "$builder"/bin/targets/x86/64/*.manifest "$out/"
cd "$out"
image=$(echo ./*.img.gz)
gzip -t "$image" || {
    # OpenWrt 24.10 appends an FWx0 metadata trailer after a valid gzip stream.
    [[ $? == 2 && $(tail -c 16 "$image" | head -c 4) == FWx0 ]] || exit 1
}
sha256sum ./*.img.gz ./*.manifest > SHA256SUMS
