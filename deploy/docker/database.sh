#!/bin/sh
set -eu

umask 077
database="/data/tracks_db.sqlite"
test -s "$database"
temporary="$(mktemp -d)"
trap 'rm -rf -- "$temporary"' EXIT
snapshot="$temporary/tracks_db.sqlite"

case "$1" in
  backup)
    sqlite3 -batch "$database" '.timeout 30000' ".backup '$snapshot'"
    test "$(sqlite3 -batch "$snapshot" 'PRAGMA integrity_check;')" = ok
    cat "$snapshot"
    ;;
  restore)
    cat > "$snapshot"
    test -s "$snapshot"
    test "$(sqlite3 -batch "$snapshot" 'PRAGMA integrity_check;')" = ok
    sqlite3 -batch "$database" ".restore '$snapshot'"
    test "$(sqlite3 -batch "$database" 'PRAGMA integrity_check;')" = ok
    ;;
  *)
    echo 'Usage: esketit-db backup|restore' >&2
    exit 2
    ;;
esac
