#!/usr/bin/env bash
#
# Some dependencies do not support AIX yet. vendor.patch holds what they need,
# because "go mod vendor" drops every change made by hand under vendor/.
#
#   hack/aix/vendor.sh apply    after "go mod vendor" ("make vendor" does this)
#   hack/aix/vendor.sh check    fail if vendor/ is not exactly what "go mod
#                               vendor" creates plus vendor.patch (for CI)
#   hack/aix/vendor.sh update   write vendor.patch again after changing vendor/
#
# If the patch stops applying after a dependency update: run "go mod vendor",
# "git apply --reject hack/aix/vendor.patch", repair what was rejected, and run
# "hack/aix/vendor.sh update". Remove a change once the dependency has it.
set -euo pipefail

cd "$(dirname "$0")/../.."
root=$PWD
patch=$root/hack/aix/vendor.patch

# compare creates a/vendor, as "go mod vendor" makes it, and b/vendor, a copy of
# ours, in $tmp. Neither has the files that .gitignore keeps out of git.
compare() {
	tmp=$(mktemp -d)
	trap 'rm -rf "$tmp"' EXIT
	mkdir "$tmp/a" "$tmp/b"
	go mod vendor -o "$tmp/a/vendor"
	(cd "$tmp/a" && find vendor -type f) | { git check-ignore --stdin || true; } |
		while read -r file; do rm "$tmp/a/$file"; done
	git ls-files --cached --others --exclude-standard vendor | sort -u |
		while read -r file; do if [ -e "$file" ]; then echo "$file"; fi; done |
		tar -cf - -T - | tar -xf - -C "$tmp/b"
}

case ${1:-} in
apply)
	git apply --whitespace=nowarn "$patch"
	;;
check)
	compare
	(cd "$tmp/a" && patch -s -f -p1 <"$patch")
	if ! (cd "$tmp" && diff -r a/vendor b/vendor); then
		echo "vendor/ does not match hack/aix/vendor.patch, see hack/aix/vendor.sh" >&2
		exit 1
	fi
	echo "vendor/ matches hack/aix/vendor.patch"
	;;
update)
	compare
	status=0
	(cd "$tmp" && git diff --no-index --no-color --no-ext-diff --no-prefix a/vendor b/vendor) >"$patch" || status=$?
	[ "$status" -le 1 ] # 1 means that there are differences
	git diff --stat -- "$patch"
	;;
*)
	sed -n '3,/^set /s/^# \{0,1\}//p' "$0" >&2
	exit 2
	;;
esac
