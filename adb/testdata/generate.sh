#!/bin/sh
# Regenerates the ADB fixtures. Run from this directory with:
#   docker run --rm -v "$PWD:/out" alpine:3.23 sh /out/generate.sh
set -eu

apk add --no-cache openssl >/dev/null
work=$(mktemp -d)
cd "$work"

openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out test.pem 2>/dev/null

mkdir -p files/usr/share/adbtest/empty
printf 'hello from adb\n' > files/usr/share/adbtest/hello.txt
seq 1 200 > files/usr/share/adbtest/numbers.txt
: > files/usr/share/adbtest/blank
ln -s hello.txt files/usr/share/adbtest/link
find files -exec touch -h -d '2024-01-02 03:04:05' {} +
export SOURCE_DATE_EPOCH=1704164645

for compression in none deflate deflate:9; do
	name=package-$(echo "$compression" | tr : -).apk
	apk mkpkg --sign-key test.pem --compression "$compression" \
		-I name:adbtest -I version:1.2.3-r4 -I arch:noarch -I license:MIT \
		-I "description:ADB reader fixture" -I "depends:busybox so:libc.musl>=1.2" \
		-F files -o "/out/$name"
done
apk mkndx --allow-untrusted --sign-key test.pem --compression deflate \
	--description "adb test index" -o /out/index.adb /out/package-none.apk
apk --version
