#!/bin/sh
# rtup.sh - mock of rustup / rustc / cargo for the floating-refresh e2e
# (milestone "Consistent refresh of floating versions": #308, #309, #310, #314).
#
# It copies the behaviour of the real tools that matters to tomei. Each rule
# below was observed on the real tools (see the issues for the evidence):
#
#   real behaviour                                      | mock
#   ----------------------------------------------------+------------------------------------------
#   `rustup-init --default-toolchain <V>` installs <V>  | `init <V>`: install toolchain <V>, default = <V>
#   and makes it the default                            |
#   `rustup update <alias>` moves the channel to the    | `update <alias>`: toolchain <alias> = upstream
#   latest upstream release                             | version of the channel; default unchanged
#   `rustup update <exact>` only installs toolchain     | `update <exact>`: toolchain <exact> = <exact>;
#   <exact>; it does NOT switch the default             | default unchanged
#   `rustup default <V>` switches the default           | `default <V>`: default = <V> (installs <V> if
#   (installing <V> when missing)                       | missing)
#   `rustc --version` reports the default toolchain     | `rustc --version`: "rustc <default version>"
#   before first install, rustc does not exist          | `rustc --version` fails until `init` ran
#   `cargo install <pkg>` (no version) picks the latest | `cargo install <pkg>`: picks upstream latest;
#   release and fails with exit 101 when the active     | exit 101 when active rustc < its rust-version;
#   rustc is older than its rust-version; it does not   | never falls back to an older release
#   fall back to a compatible older release             |
#
# The file is copied with mode 0644 in native e2e mode, so always invoke it as
# `sh rtup.sh ...`. Keep it POSIX sh (it also runs on macOS).
#
# State layout (all under $HOME/.floating-refresh-mock):
#   upstream/channels/<alias>              upstream version of a channel (written by the test)
#   upstream/crates/<pkg>/latest           latest release of a crate (written by the test; default 1.0.0)
#   upstream/crates/<pkg>/<ver>.rust-version  minimum rustc of that release (absent = no requirement)
#   rt/installed                           marker: the runtime is installed
#   rt/default                             name of the default toolchain
#   rt/toolchains/<name>                   version contained in toolchain <name>
#   cargo-installs.log                     one line per successful `cargo install` (test oracle)
set -eu

MOCK_HOME="$HOME/.floating-refresh-mock"
UPSTREAM="$MOCK_HOME/upstream"
RT="$MOCK_HOME/rt"
TOOLCHAINS="$RT/toolchains"

die() {
	echo "rtup: $*" >&2
	exit 1
}

is_exact() {
	case "$1" in
	[0-9]*.[0-9]*.[0-9]*) return 0 ;;
	*) return 1 ;;
	esac
}

channel_version() {
	f="$UPSTREAM/channels/$1"
	[ -f "$f" ] || die "error: toolchain '$1' is not available upstream"
	cat "$f"
}

install_toolchain() {
	mkdir -p "$TOOLCHAINS"
	if is_exact "$1"; then
		v="$1"
	else
		v=$(channel_version "$1")
	fi
	printf '%s\n' "$v" >"$TOOLCHAINS/$1"
	echo "rtup: toolchain '$1' installed ($v)"
}

require_installed() {
	[ -f "$RT/installed" ] || die "not found: the runtime is not installed"
}

active_version() {
	require_installed
	[ -f "$RT/default" ] || die "error: no default toolchain configured"
	d=$(cat "$RT/default")
	[ -f "$TOOLCHAINS/$d" ] || die "error: toolchain '$d' is not installed"
	cat "$TOOLCHAINS/$d"
}

# version_lt A B: true when dotted numeric version A < B.
version_lt() {
	[ "$1" = "$2" ] && return 1
	lowest=$(printf '%s\n%s\n' "$1" "$2" | sort -t. -k1,1n -k2,2n -k3,3n | head -n 1)
	[ "$lowest" = "$1" ]
}

cmd="${1:-}"
[ $# -gt 0 ] && shift

case "$cmd" in
init)
	[ $# -eq 1 ] || die "usage: init <toolchain>"
	mkdir -p "$RT"
	: >"$RT/installed"
	install_toolchain "$1"
	printf '%s\n' "$1" >"$RT/default"
	;;
update)
	[ $# -eq 1 ] || die "usage: update <toolchain>"
	require_installed
	install_toolchain "$1"
	;;
default)
	[ $# -eq 1 ] || die "usage: default <toolchain>"
	require_installed
	[ -f "$TOOLCHAINS/$1" ] || install_toolchain "$1"
	printf '%s\n' "$1" >"$RT/default"
	echo "rtup: default toolchain set to '$1'"
	;;
rustc)
	[ "${1:-}" = "--version" ] || die "usage: rustc --version"
	v=$(active_version)
	echo "rustc $v (mock)"
	;;
uninstall)
	rm -rf "$RT"
	;;
cargo)
	[ "${1:-}" = "install" ] || die "usage: cargo install <pkg>[@<version>] <bin-path>"
	shift
	[ $# -eq 2 ] || die "usage: cargo install <pkg>[@<version>] <bin-path>"
	spec="$1"
	bin="$2"
	pkg="${spec%%@*}"
	ver=""
	case "$spec" in
	*@*) ver="${spec#*@}" ;;
	esac
	if [ -z "$ver" ]; then
		ver=$(cat "$UPSTREAM/crates/$pkg/latest" 2>/dev/null || echo "1.0.0")
	fi
	active=$(active_version)
	req_file="$UPSTREAM/crates/$pkg/$ver.rust-version"
	if [ -f "$req_file" ]; then
		req=$(cat "$req_file")
		if version_lt "$active" "$req"; then
			echo "error: cannot install package \`$pkg $ver\`, it requires rustc $req or newer, while the currently active rustc version is $active" >&2
			exit 101
		fi
	fi
	mkdir -p "$(dirname "$bin")"
	printf '#!/bin/sh\necho "%s %s"\n' "$pkg" "$ver" >"$bin"
	chmod +x "$bin"
	printf '%s@%s rustc=%s\n' "$pkg" "$ver" "$active" >>"$MOCK_HOME/cargo-installs.log"
	echo "rtup: installed $pkg $ver with rustc $active"
	;;
*)
	die "unknown command: $cmd"
	;;
esac
