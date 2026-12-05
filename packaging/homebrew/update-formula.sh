#!/bin/sh
# Write the Homebrew formula for a published release, with the real hashes filled in.
#
#   ./packaging/homebrew/update-formula.sh v0.4.1 ../homebrew-tap/Formula/gflex.rb
#
# Run after the release is published and SHA256SUMS.asc is attached. No formula
# comes out until SHA256SUMS.asc is exactly one good signature by the release
# key over SHA256SUMS and both Linux binaries match their single lines in that
# file. This needs gpg with the release key's public half already in its
# keyring; it imports nothing and fetches no key.
#
# The output is a path rather than stdout on purpose. `> Formula/gflex.rb`
# truncates the formula before this script has run a line, so any failure below
# would leave an empty file. Here the formula is built in a temporary file
# beside the real one and renamed over it only after every check has passed.
#
# It writes the file and stops: the tap commit is made and signed by hand.
set -eu

# The release key, in full: the one key whose signature over SHA256SUMS counts.
FPR=252B901C88853CF9F9392559249738C8641C3359

TAG="${1:-}"
OUT="${2:-}"
[ -n "$TAG" ] && [ -n "$OUT" ] || {
    echo "usage: $0 <tag> <formula>   e.g. $0 v0.4.1 ../homebrew-tap/Formula/gflex.rb" >&2
    exit 1
}
case "$TAG" in v*) ;; *) echo "error: tag should start with v, got '$TAG'" >&2; exit 1 ;; esac
VERSION="${TAG#v}"
case "$VERSION" in
    ''|*[!0-9.]*|.*|*.|*..*) echo "error: version should be X.Y.Z, got '$VERSION'" >&2; exit 1 ;;
esac
OUT_DIR=$(dirname "$OUT")
[ -d "$OUT_DIR" ] || { echo "error: no directory $OUT_DIR to write the formula into" >&2; exit 1; }
TEMPLATE="$(dirname "$0")/gflex.rb"
[ -f "$TEMPLATE" ] || { echo "error: no template at $TEMPLATE" >&2; exit 1; }
command -v curl >/dev/null 2>&1 || { echo "error: curl not found" >&2; exit 1; }
if ! command -v gpg >/dev/null 2>&1; then
    echo "error: gpg not found. No formula is written without checking SHA256SUMS.asc," >&2
    echo "  which needs gpg with key $FPR in its keyring." >&2
    exit 1
fi

ARM64_NAME="gflex-$TAG-linux-arm64"
AMD64_NAME="gflex-$TAG-linux-amd64"
BASE="https://github.com/jzbz/gflex/releases/download/$TAG"

WORK=$(mktemp -d) || exit 1
NEW=""
cleanup() {
    rm -rf "$WORK"
    [ -z "$NEW" ] || rm -f "$NEW"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

fetch() {
    echo "fetching $BASE/$1" >&2
    if ! curl -sSLf --max-time "$2" -o "$WORK/$1" "$BASE/$1"; then
        echo "error: could not download $BASE/$1" >&2
        echo "  Both binaries, SHA256SUMS and SHA256SUMS.asc are required, and a" >&2
        echo "  draft release's assets are not public — publish it first." >&2
        exit 1
    fi
}

fetch SHA256SUMS 60
fetch SHA256SUMS.asc 60

# Verify the signature first, so SHA256SUMS is trusted before reading a line of
# it or downloading the binaries. Require exactly one signature, GOODSIG, no
# refused status, and VALIDSIG naming FPR as the primary key.
RC=0
gpg --batch --no-auto-key-retrieve --no-auto-key-import --status-fd 1 \
    --verify "$WORK/SHA256SUMS.asc" "$WORK/SHA256SUMS" \
    >"$WORK/status" 2>"$WORK/gpg.err" || RC=$?
if [ "$RC" -ne 0 ] || ! awk -v fpr="$FPR" '
        $1 != "[GNUPG:]" { next }
        $2 ~ /^(GOODSIG|BADSIG|ERRSIG|EXPSIG|EXPKEYSIG|REVKEYSIG)$/ { results++ }
        $2 ~ /^(BADSIG|ERRSIG|EXPSIG|EXPKEYSIG|REVKEYSIG)$/ { refused = 1 }
        $2 == "GOODSIG" { goods++; keyid = toupper($3) }
        $2 == "VALIDSIG" {
            valids++
            signer = toupper($3)
            primary = toupper((NF >= 12) ? $12 : $3)
        }
        END {
            if (refused || results != 1 || goods != 1 || valids != 1) exit 1
            if (primary != fpr) exit 1
            n = length(keyid)
            if (n < 16 || substr(signer, length(signer) - n + 1) != keyid) exit 1
            exit 0
        }' "$WORK/status"; then
    echo "error: SHA256SUMS.asc is not exactly one good signature over SHA256SUMS by" >&2
    echo "  $FPR. gpg reported:" >&2
    sed 's/^/  /' "$WORK/gpg.err" >&2
    grep -E '^\[GNUPG:\] (GOODSIG|BADSIG|ERRSIG|EXPSIG|EXPKEYSIG|REVKEYSIG|VALIDSIG) ' \
        "$WORK/status" | sed 's/^/  /' >&2 || true
    if awk -v fpr="$FPR" '$1 == "[GNUPG:]" && $2 == "ERRSIG" && $8 == 9 &&
            toupper($NF) == fpr { found = 1 } END { exit !found }' "$WORK/status"; then
        echo "  The release key is not in this keyring, and this fetches no key:" >&2
        echo "  import it as packaging/homebrew/README.md says under \"The release" >&2
        echo "  key\", check its fingerprint, and run this again." >&2
    fi
    exit 1
fi
echo "  SHA256SUMS signed by $FPR" >&2

hash_file() {
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$1" | awk '{print $1}'
    else
        shasum -a 256 "$1" | awk '{print $1}'
    fi
}

fetch_and_verify() {
    name="$1"
    fetch "$name" 300
    sum=$(hash_file "$WORK/$name")
    echo "  sha256 $sum  $name" >&2

    want=$(awk -v n="$name" '$2 == n || $2 == "*" n { c++; h = $1 }
        END { if (c == 1) print h }' "$WORK/SHA256SUMS")
    if [ -z "$want" ]; then
        echo "error: the signed SHA256SUMS does not list $name exactly once" >&2
        exit 1
    fi
    if [ "$want" != "$sum" ]; then
        echo "error: hash does not match the signed SHA256SUMS for $name" >&2
        echo "  downloaded: $sum" >&2
        echo "  SHA256SUMS: $want" >&2
        exit 1
    fi
    echo "  matches the signed SHA256SUMS" >&2
    printf '%s\n' "$sum"
}

SUM_ARM64=$(fetch_and_verify "$ARM64_NAME")
SUM_AMD64=$(fetch_and_verify "$AMD64_NAME")

NEW=$(mktemp "$OUT_DIR/.$(basename "$OUT").XXXXXX")
sed -e "s/__VERSION__/$VERSION/g" \
    -e "s/__SHA256_ARM64__/$SUM_ARM64/g" \
    -e "s/__SHA256_AMD64__/$SUM_AMD64/g" \
    "$TEMPLATE" >"$NEW"

if grep -q '__[A-Z0-9_]*__' "$NEW" ||
        ! grep -Fqx "  version \"$VERSION\"" "$NEW" ||
        ! grep -Fqx "    sha256 \"$SUM_ARM64\"" "$NEW" ||
        ! grep -Fqx "    sha256 \"$SUM_AMD64\"" "$NEW"; then
    echo "error: the template placeholders were not all rewritten" >&2
    exit 1
fi

chmod 644 "$NEW"
mv -f "$NEW" "$OUT"
NEW=""
echo "wrote $OUT" >&2
