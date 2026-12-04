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
#     The 11+ installer installs the CLI globally and so HONORS
#     pnpm_config_global_bin_dir (B1, real pnpm, R1 and e2e), and, assumed
#     from V4 (pnpm 12 honors it), npm_config_global_bin_dir: set and not on
#     PATH -> exit 1 (ERR_PNPM_GLOBAL_BIN_DIR_NOT_IN_PATH) before touching
#     $PNPM_HOME; set and on PATH -> exit 0 but bin/ gets only pn, pnpx and
#     pnx (no bin/pnpm). The 10 installer ignores the variable.
#
# PNPM_VERSION selects the version: latest = latest-12 = 12 = 12.14.0,
# latest-11 = 11 = 11.29.0, latest-10 = 10 = 10.29.3, or a full X.Y.Z
# (optional leading v); "X.Y" is rejected before touching $PNPM_HOME, as the
# live installer does. Every requested PNPM_VERSION is appended to
# $TOMEI_PNPM_STUB_CTL/install.log.
#
# Controls (files in $TOMEI_PNPM_STUB_CTL):
#   install_fail              exit 1 before touching $PNPM_HOME
#   install_noop              exit 0 without touching $PNPM_HOME
#   install_fail_after_write  write the entry points as on success, then exit 1
#                             (e.g. `pnpm setup --force` failing on a
#                             read-only ~/.bashrc after the binary was placed)
#   install_version_override  install the version in this file instead of
#                             what a valid PNPM_VERSION resolves to
set -eu
ctl="${TOMEI_PNPM_STUB_CTL:?stub install.sh: TOMEI_PNPM_STUB_CTL is not set}"
stubs="${TOMEI_PNPM_STUB_DIR:?stub install.sh: TOMEI_PNPM_STUB_DIR is not set}"
req="${PNPM_VERSION:-latest}"
printf '%s\n' "$req" >>"$ctl/install.log"

if [ -e "$ctl/install_fail" ]; then
	echo "stub install.sh: simulated installer failure" >&2
	exit 1
fi
if [ -e "$ctl/install_noop" ]; then
	# Like `sh file` on an empty or HTML body: exit 0, nothing installed.
	exit 0
fi

# Resolve PNPM_VERSION like the live install.sh (resolve_version + the
# full-version check): a leading v is stripped from a version or a major; a
# spec starting with a digit and holding anything else is a version, which
# must be X.Y.Z ("12.14" -> "Invalid pnpm version", exit 1); all digits is a
# bare major (latest-<major>); anything else is a dist-tag.
case "$req" in
v[0-9]*) spec="${req#v}" ;;
*) spec="$req" ;;
esac
case "$spec" in
[0-9]*[!0-9]*)
	kind=version
	case "$spec" in
	[0-9]*.[0-9]*.[0-9]*) ;;
	*)
		echo "stub install.sh: Invalid pnpm version: $spec" >&2
		exit 1
		;;
	esac
	;;
[0-9]*) kind=major ;;
*) kind=tag ;;
esac
if [ -f "$ctl/install_version_override" ]; then
	v="$(cat "$ctl/install_version_override")"
else
	case "$kind:$spec" in
	version:*) v="$spec" ;;
	major:12 | tag:latest | tag:latest-12) v=12.14.0 ;;
	major:11 | tag:latest-11) v=11.29.0 ;;
	major:10 | tag:latest-10) v=10.29.3 ;;
	*)
		echo "stub install.sh: Sorry! pnpm \"$req\" could not be found." >&2
		exit 1
		;;
	esac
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
	gbd="${pnpm_config_global_bin_dir:-${npm_config_global_bin_dir:-}}"
	copies="pnpm pnpx pn pnx"
	if [ -n "$gbd" ]; then
		case ":$PATH:" in
		*":$gbd:"*) copies="pn pnpx pnx" ;;
		*)
			echo "stub install.sh: ERR_PNPM_GLOBAL_BIN_DIR_NOT_IN_PATH: $gbd is not in PATH" >&2
			exit 1
			;;
		esac
	fi
	mkdir -p "$PNPM_HOME/bin"
	for n in $copies; do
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
if [ -e "$ctl/install_fail_after_write" ]; then
	echo "stub install.sh: simulated failure after placing pnpm $v" >&2
	exit 1
fi
echo "stub install.sh: installed pnpm $v"
