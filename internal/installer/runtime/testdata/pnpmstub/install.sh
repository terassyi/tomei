#!/bin/sh
# Stub of https://get.pnpm.io/install.sh for the #PnpmRuntime preset tests
# (pnpm_preset_test.go). It models what the real installer was observed to do
# (issues/304 findings, real pnpm on ubuntu:26.04):
#
#   target 10.x (exact or latest-10), E1/E3/E4/V5/W5:
#     writes $PNPM_HOME/pnpm as a regular file, replacing a symlink there
#     (no write-through); writes $PNPM_HOME/pnpx unless it is a symlink, which
#     is left as is; does not touch $PNPM_HOME/bin/ nor top-level pn/pnx.
#   target 11+ (exact, latest, latest-11, latest-12), E2/E5/V1/V5/W4:
#     writes $PNPM_HOME/bin/{pnpm,pnpx,pn,pnx} and removes top-level
#     pnpm/pnpx/pn/pnx (regular files and symlinks); a top-level node stays.
#
# PNPM_VERSION selects the version: latest = 12.14.0, latest-10 = 10.29.3,
# latest-11 = 11.29.0, latest-12 = 12.14.0, otherwise an exact version
# (optional leading v). Every requested PNPM_VERSION is appended to
# $TOMEI_PNPM_STUB_CTL/install.log.
#
# Controls (files in $TOMEI_PNPM_STUB_CTL):
#   install_fail              exit 1 before touching $PNPM_HOME
#   install_version_override  install the version in this file instead
set -eu
ctl="${TOMEI_PNPM_STUB_CTL:?stub install.sh: TOMEI_PNPM_STUB_CTL is not set}"
stubs="${TOMEI_PNPM_STUB_DIR:?stub install.sh: TOMEI_PNPM_STUB_DIR is not set}"
req="${PNPM_VERSION:-latest}"
printf '%s\n' "$req" >>"$ctl/install.log"

if [ -e "$ctl/install_fail" ]; then
	echo "stub install.sh: simulated installer failure" >&2
	exit 1
fi

case "$req" in
latest | latest-12) v=12.14.0 ;;
latest-11) v=11.29.0 ;;
latest-10) v=10.29.3 ;;
v[0-9]*) v="${req#v}" ;;
[0-9]*) v="$req" ;;
*)
	echo "stub install.sh: unknown PNPM_VERSION $req" >&2
	exit 1
	;;
esac
if [ -f "$ctl/install_version_override" ]; then
	v="$(cat "$ctl/install_version_override")"
fi

if [ -z "${PNPM_HOME:-}" ]; then
	case "$(uname -s)" in
	Darwin) PNPM_HOME="$HOME/Library/pnpm" ;;
	*) PNPM_HOME="$HOME/.local/share/pnpm" ;;
	esac
fi
mkdir -p "$PNPM_HOME"

# put writes the stub pnpm of version $v to $1 with a rename, so a symlink at
# $1 is replaced, not written through.
put() {
	sed "s/@VERSION@/$v/g" "$stubs/pnpm.tmpl" >"$1.stub-tmp"
	chmod 755 "$1.stub-tmp"
	mv -f "$1.stub-tmp" "$1"
}

major="${v%%.*}"
if [ "$major" -ge 11 ]; then
	mkdir -p "$PNPM_HOME/bin"
	for n in pnpm pnpx pn pnx; do
		put "$PNPM_HOME/bin/$n"
	done
	for n in pnpm pnpx pn pnx; do
		rm -f "$PNPM_HOME/$n"
	done
else
	put "$PNPM_HOME/pnpm"
	if [ ! -L "$PNPM_HOME/pnpx" ]; then
		put "$PNPM_HOME/pnpx"
	fi
fi
echo "stub install.sh: installed pnpm $v"
