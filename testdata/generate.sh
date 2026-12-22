#!/bin/sh
# Regenerates alpine-v2.apk, a signed APK v2 package. Run from this directory with:
#   docker run --rm -v "$PWD:/out" alpine:3.23 sh /out/generate.sh
set -eu

apk add --no-cache abuild >/dev/null
work=$(mktemp -d)
cd "$work"

# A throwaway key, discarded with the container.
openssl genrsa -out test.rsa 2048 2>/dev/null
openssl rsa -in test.rsa -pubout -out test.rsa.pub 2>/dev/null

cat > APKBUILD <<'EOF'
pkgname=apktest
pkgver=1.2.3
pkgrel=4
pkgdesc="APK v2 reader fixture"
url="https://github.com/git-pkgs/archives"
arch="noarch"
license="MIT"
depends="busybox"
install="$pkgname.post-install"
options="!check"

package() {
	mkdir -p "$pkgdir"/usr/share/apktest/empty
	printf 'hello from apk v2\n' > "$pkgdir"/usr/share/apktest/hello.txt
	seq 1 1000 > "$pkgdir"/usr/share/apktest/numbers.txt
	ln -s hello.txt "$pkgdir"/usr/share/apktest/link
}
EOF
printf '#!/bin/sh\nexit 0\n' > apktest.post-install
chmod 755 apktest.post-install

export SOURCE_DATE_EPOCH=1704164645
export PACKAGER="Test <test@example.com>" PACKAGER_PRIVKEY="$work/test.rsa" REPODEST="$work/out"
abuild -F -d rootpkg
cp "$(find out -name 'apktest-1.2.3-r4.apk')" /out/alpine-v2.apk

cp test.rsa.pub /etc/apk/keys/
apk verify /out/alpine-v2.apk
