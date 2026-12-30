#!/usr/bin/env bash
# Build the optional, dynamically loaded streaming MP3 encoder. No system install.
set -euo pipefail
export LC_ALL=C TZ=UTC SOURCE_DATE_EPOCH=1508025600
umask 022
script=$(realpath "$0")
archive=$(realpath "${1:?expected lame_3.100.orig.tar.gz}")
out=$(realpath -m "${2:?expected output directory}")
printf '%s  %s\n' ddfe36cab873794038ae2c1210557ad34857a4b6bdc515785d1da9e175b1da1e "$archive" | sha256sum -c -
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
cd "$work"
tar -xzf "$archive" --strip-components=1 --no-same-owner
# Fix upstream 3.100's signed negative left shift in the Xing header mask.
# Retain the original source, notice and exact modification with the library.
sed -i '/^#define SHIFT_IN_BITS_VALUE/s/~(-1 << (n))/((1u << (n)) - 1u)/' libmp3lame/VbrTag.c
grep -Fq '((1u << (n)) - 1u)' libmp3lame/VbrTag.c
export CC=${CC:-clang}
export CFLAGS="-std=gnu11 -O3 -march=x86-64-v3 -mtune=znver3 -ffp-contract=off -fno-fast-math -fstack-protector-strong -fPIC -fno-math-errno -fno-semantic-interposition -ffile-prefix-map=$work=. -Werror=shift-negative-value"
export LDFLAGS='-Wl,-z,relro,-z,now,-z,noexecstack'
./configure --disable-frontend --disable-decoder --disable-static --enable-shared --disable-dependency-tracking
make -j2 -C libmp3lame
# Only glibc's own v3 hardware selection may expose this build. Leave the
# top-level path empty, so older machines resolve their usual system SONAME.
lib="$out/glibc-hwcaps/x86-64-v3/libmp3lame.so.0"
install -D -m 0644 libmp3lame/.libs/libmp3lame.so.0 "$lib"
install -d "$out/source"
install -m 0644 COPYING LICENSE "$archive" "$out/source/"
install -m 0644 "$script" "$out/source/build-lame.sh"
printf '%s\n' 'LAME 3.100 (https://lame.sourceforge.io/), LGPL. Modified Xing mask: see build-lame.sh.' > "$out/source/NOTICE"
sha256sum "$lib"
