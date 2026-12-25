#!/bin/sh
# Regenerates debtest_1.2.3-4_all.deb with dpkg-deb. Run from this directory with:
#   docker run --rm -v "$PWD:/out" debian:stable-slim sh /out/generate-deb.sh
set -eu

work=$(mktemp -d)
pkg="$work/debtest"
mkdir -p "$pkg/DEBIAN" "$pkg/usr/share/debtest/empty"
printf 'hello from deb\n' > "$pkg/usr/share/debtest/hello.txt"
seq 1 1000 > "$pkg/usr/share/debtest/numbers.txt"
ln -s hello.txt "$pkg/usr/share/debtest/link"

cat > "$pkg/DEBIAN/control" <<'CONTROL'
Package: debtest
Version: 1.2.3-4
Architecture: all
Maintainer: Test <test@example.com>
Description: deb reader fixture
 A package for testing the deb reader.
CONTROL
printf '#!/bin/sh\nexit 0\n' > "$pkg/DEBIAN/postinst"
chmod 755 "$pkg/DEBIAN/postinst"

export SOURCE_DATE_EPOCH=1704164645
dpkg-deb --root-owner-group --build "$pkg" /out/debtest_1.2.3-4_all.deb
