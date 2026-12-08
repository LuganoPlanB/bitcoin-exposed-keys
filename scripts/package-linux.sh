#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
set -euo pipefail

if [[ $# != 2 || ! $1 =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]; then
    printf 'Usage: %s vMAJOR.MINOR.PATCH OUTPUT_DIRECTORY\n' "$0" >&2
    exit 2
fi
version=$1
mkdir -p -- "$2"
output=$(cd -- "$2" && pwd)
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."

stage=$(mktemp -d)
trap 'rm -rf -- "$stage"' EXIT
package=$stage/package
docs=share/doc/bitcoin-exposed-keys
archive=bitcoin-exposed-keys-linux-x86_64.tar.gz
install -d "$package/bin" "$package/share/man/man1" "$package/$docs"
license_musl=${MUSL_LICENSE:-/usr/share/doc/musl/copyright}
license_go=${GO_LICENSE:-$(go env GOROOT)/LICENSE}
if [[ ! -r $license_musl ]]; then
    printf 'Set MUSL_LICENSE to the copyright notice for your musl toolchain.\n' >&2
    exit 1
fi
if [[ ! -r $license_go ]]; then
    printf 'Set GO_LICENSE to the copyright notice for your Go distribution.\n' >&2
    exit 1
fi

export GOOS=linux GOARCH=amd64 GOAMD64=v1 CGO_ENABLED=1
export CC=${CC:-musl-gcc}
go build -trimpath -tags 'netgo,osusergo,sqlite_omit_load_extension' \
    -ldflags "-s -w -linkmode external -extldflags -static -X main.version=$version" \
    -o "$package/bin/bitcoin-exposed-keys" .
readelf -W -h "$package/bin/bitcoin-exposed-keys" >"$stage/elf-header"
readelf -W -l "$package/bin/bitcoin-exposed-keys" >"$stage/elf-segments"
grep -q 'X86-64' "$stage/elf-header"
if grep -q 'INTERP' "$stage/elf-segments"; then
    printf 'The release binary must be statically linked.\n' >&2
    exit 1
fi
test "$("$package/bin/bitcoin-exposed-keys" version)" = "$version"
install -m 644 man/bitcoin-exposed-keys.1 "$package/share/man/man1/"
install -m 644 LICENSE README.md "$package/$docs/"

go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}}{{"\t"}}{{.Dir}}{{end}}{{end}}' . |
    LC_ALL=C sort -u >"$stage/modules"
{
    printf 'Go standard library and runtime\n\n'
    cat "$license_go"
    printf '\n\nmusl libc\n\n'
    cat "$license_musl"
    while IFS=$'\t' read -r module directory; do
        [[ -n $module ]] || continue
        printf '\n\n%s\n\n' "$module"
        cat "$directory/LICENSE"
        if [[ -f $directory/PATENTS ]]; then
            printf '\n'
            cat "$directory/PATENTS"
        fi
    done <"$stage/modules"
} >"$package/$docs/THIRD_PARTY_NOTICES"

epoch=${SOURCE_DATE_EPOCH:-$(git log -1 --format=%ct)}
tar --sort=name --format=ustar --mtime="@$epoch" --owner=0 --group=0 --numeric-owner \
    -C "$package" -cf - bin share | gzip -n >"$stage/$archive"
(
    cd -- "$stage"
    sha256sum "$archive" >"$archive.sha256"
)
install -m 644 "$stage/$archive" "$stage/$archive.sha256" install.sh "$output/"
