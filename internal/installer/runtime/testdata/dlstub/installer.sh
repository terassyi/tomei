#!/bin/sh
# Stub installer script for the download preset tests (download_preset_test.go).
# The stub curl serves this file for every installer URL.
#
# It logs its arguments to $TOMEI_DL_STUB_CTL/install.log, fails (exit 1,
# nothing written) when $TOMEI_DL_STUB_CTL/install_fail is present, and
# otherwise writes each binary listed in $TOMEI_DL_STUB_CTL/bins
# ("<path relative to $HOME> <version line>" per line) as a script that prints
# the version line.
set -eu
ctl="${TOMEI_DL_STUB_CTL:?stub installer: TOMEI_DL_STUB_CTL is not set}"
printf 'args:%s\n' "$*" >>"$ctl/install.log"
if [ -e "$ctl/install_fail" ]; then
	echo "stub installer: failed" >&2
	exit 1
fi
while read -r rel line; do
	[ -n "$rel" ] || continue
	mkdir -p "$(dirname "$HOME/$rel")"
	printf '#!/bin/sh\necho "%s"\n' "$line" >"$HOME/$rel"
	chmod 755 "$HOME/$rel"
done <"$ctl/bins"
