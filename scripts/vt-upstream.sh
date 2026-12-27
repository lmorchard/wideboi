#!/usr/bin/env bash
#
# vt-upstream answers issue #324: can the `replace` directive for
# github.com/charmbracelet/x/vt go away yet?
#
# The fork exists for two sets of changes upstream had not shipped:
#
#   1. Scrollback performance (#205): updstream PRs 888 and 822, a ring
#      buffer in place of the `slices.Delete` memmove.
#   2. In-place upgrade state (#299): public accessors for the scroll
#      region and the cursor pen, both held on an unexported Screen.
#
# Item 1 shipped. Item 2 is down to one unexported method, so the review
# that used to mean reading a diff now means checking three facts about
# the newest tag. This script checks those facts against the module the
# Go toolchain would actually download, so the answer cannot drift from
# what a build would get.
#
# It reports and always exits 0 when it can resolve the module: this is a
# review, not a gate, and a newer tag that still lacks the accessor is not
# a build failure. It exits non-zero only when it cannot determine the
# answer at all (no network, no module).

set -euo pipefail

MODULE="github.com/charmbracelet/x/vt"

latest="$(go list -m -f '{{.Version}}' "$MODULE@latest")"

# VT_UPSTREAM_DIR answers the question from an already-downloaded source
# tree. The report is the thing worth checking, and a review that needs
# network access to test its own branches gets tested by nobody.
if [ -n "${VT_UPSTREAM_DIR:-}" ]; then
  dir="$VT_UPSTREAM_DIR"
else
  dir="$(go env GOMODCACHE)/$MODULE@$latest"
  go mod download "$MODULE@$latest"
fi
if [ ! -d "$dir" ]; then
  echo "vt-upstream: module cache has no $MODULE@$latest after download" >&2
  exit 1
fi

# awk rather than sed: the module path contains '/', which is also sed's
# default delimiter, and BSD sed refuses the substitution outright.
required="$(awk -v m="$MODULE" '$1 == m { print $2; exit }' go.mod)"
replace="$(awk -v m="$MODULE" '($1 == "replace" && $2 == m) { sub(/^[^=]*=> /, ""); print; exit }' go.mod)"

# The ring buffer replaces the oldest line in place instead of deleting
# from the front, so `slices.Delete` disappearing from scrollback.go is
# the observable signal that item 1 is upstream.
ring="missing"
if ! grep -q 'slices\.Delete' "$dir/scrollback.go" && grep -q '^[[:space:]]*head[[:space:]]' "$dir/scrollback.go"; then
  ring="ok"
fi

accessor() {
  if grep -q "func (s \*Screen) $1(" "$dir"/*.go; then echo ok; else echo "missing"; fi
}

scroll_region="$(accessor ScrollRegion)"
cursor_pen="$(accessor CursorPen)"

echo "vt-upstream review"
echo "  required:   $required"
echo "  replace:    ${replace:-none}"
echo "  latest tag: $latest"
echo
echo "  scrollback ring (#205):     $ring"
echo "  Screen.ScrollRegion:        $scroll_region"
echo "  Screen.CursorPen:           $cursor_pen"
echo

if [ -n "$replace" ] && [ "$ring" = ok ] && [ "$scroll_region" = ok ] && [ "$cursor_pen" = ok ]; then
  echo "The replace directive can be dropped. Bump the require line to $latest, delete"
  echo "the replace, run make check, and close #324."
elif [ -n "$replace" ]; then
  echo "Keep the replace. Raise the upstream accessor as a small PR rather than a fork:"
  echo "exporting Screen.CursorPen is the remaining prerequisite for #299."
else
  echo "No replace directive in go.mod. Confirm the require line pins a tag with the"
  echo "accessors above, then close #324."
fi
