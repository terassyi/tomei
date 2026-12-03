#!/bin/sh
# lay.sh - mock self-installer for the delegation-layout e2e (#319).
#
# It stands in for a delegated installer that lays a runtime out as a tree of
# files in a directory tomei names, the way a user-written delegation runtime
# installs into ~/.local/share/tomei/runtimes/<name>/<version>. No network.
#
# Every installed binary is a tiny sh script that prints "<binary> <version>",
# so running a link in binDir tells which tree it points to.
#
# The file is copied with mode 0644 in native e2e mode, so always invoke it as
# `sh lay.sh ...`. Keep it POSIX sh (it also runs on macOS).
#
# State (all under $HOME/.dl-mock):
#   upstream/channels/<alias>   upstream version of a channel (written by the test)
#   external/<binary>           targets of symlinks the delegated tool owns
#   tool-installs.log           one line per tool install: "<pkg> rt=<runtime version>"
#   remove-args                 the arguments the last `record-remove` received
#
# Commands:
#   install <dir> <version|alias> <binary>...
#       Write <dir>/bin/<binary> for each binary. An alias installs the
#       upstream version of the channel; an exact version installs itself.
#       Running it again replaces the tree in place (an update).
#   install-mixed <dir> <version> <binDir>
#       Like `install <dir> <version> dlm`, and additionally the tool itself
#       puts two binaries straight into <binDir>: dlm-file (a regular file) and
#       dlm-ext (a symlink to $HOME/.dl-mock/external/dlm-ext, outside
#       runtimesDir). tomei must leave both alone.
#   uninstall <dir>
#       Remove <dir>.
#   record-remove <version> <install-dir>
#       Write "<version> <install-dir>" to remove-args, then remove
#       <install-dir> when it is not empty.
#   tool-install <pkg> <bin-path> <runtime-binary>
#       Install a tool built with the runtime: run <runtime-binary> (a path in
#       binDir) to learn the active runtime version, write <bin-path>, and log
#       "<pkg> rt=<version>".
set -eu

MOCK_HOME="$HOME/.dl-mock"
UPSTREAM="$MOCK_HOME/upstream"

die() {
	echo "lay: $*" >&2
	exit 1
}

is_exact() {
	case "$1" in
	[0-9]*.[0-9]*.[0-9]*) return 0 ;;
	*) return 1 ;;
	esac
}

concrete_version() {
	if is_exact "$1"; then
		echo "$1"
		return
	fi
	f="$UPSTREAM/channels/$1"
	[ -f "$f" ] || die "channel '$1' is not available upstream"
	cat "$f"
}

# write_bin PATH NAME VERSION
write_bin() {
	mkdir -p "$(dirname "$1")"
	rm -f "$1"
	printf '#!/bin/sh\necho "%s %s"\n' "$2" "$3" >"$1"
	chmod +x "$1"
}

install_tree() {
	dir="$1"
	v="$2"
	shift 2
	[ -n "$dir" ] || die "empty install directory"
	rm -rf "$dir"
	for b in "$@"; do
		write_bin "$dir/bin/$b" "$b" "$v"
	done
	echo "lay: installed $* $v into $dir"
}

cmd="${1:-}"
[ $# -gt 0 ] && shift

case "$cmd" in
install)
	[ $# -ge 3 ] || die "usage: install <dir> <version|alias> <binary>..."
	dir="$1"
	v=$(concrete_version "$2")
	shift 2
	install_tree "$dir" "$v" "$@"
	;;
install-mixed)
	[ $# -eq 3 ] || die "usage: install-mixed <dir> <version> <binDir>"
	v=$(concrete_version "$2")
	install_tree "$1" "$v" dlm
	mkdir -p "$3"
	write_bin "$3/dlm-file" dlm-file "$v"
	write_bin "$MOCK_HOME/external/dlm-ext" dlm-ext "$v"
	rm -f "$3/dlm-ext"
	ln -s "$MOCK_HOME/external/dlm-ext" "$3/dlm-ext"
	echo "lay: placed dlm-file and dlm-ext in $3"
	;;
uninstall)
	[ $# -eq 1 ] && [ -n "$1" ] || die "usage: uninstall <dir>"
	rm -rf "$1"
	;;
record-remove)
	[ $# -eq 2 ] || die "usage: record-remove <version> <install-dir>"
	mkdir -p "$MOCK_HOME"
	printf '%s %s\n' "$1" "$2" >"$MOCK_HOME/remove-args"
	if [ -n "$2" ]; then
		rm -rf "$2"
	fi
	;;
tool-install)
	[ $# -eq 3 ] || die "usage: tool-install <pkg> <bin-path> <runtime-binary>"
	out=$("$3") || die "runtime binary $3 is not runnable"
	v="${out##* }"
	write_bin "$2" "$1" "$v"
	mkdir -p "$MOCK_HOME"
	printf '%s rt=%s\n' "$1" "$v" >>"$MOCK_HOME/tool-installs.log"
	echo "lay: installed $1 with runtime $v"
	;;
*)
	die "unknown command: $cmd"
	;;
esac
