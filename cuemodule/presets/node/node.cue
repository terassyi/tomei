package node

import "tomei.terassyi.net/schema"

// #PnpmRuntime declares a Node.js runtime managed via pnpm standalone installer.
// pnpm bootstraps itself and provisions a global Node.js LTS via `pnpm env use`.
//
// Layout: tomei exposes $PNPM_HOME (~/.local/share/pnpm) as binDir and
// toolBinPath for every pnpm major. pnpm 10's installer writes pnpm/pnpx
// there; pnpm 11+'s installer writes them to $PNPM_HOME/bin/, and the
// bootstrap links $PNPM_HOME/pnpm and pnpx into bin/. Global bins
// (`pnpm add -g`) and node always land in $PNPM_HOME
// (pnpm_config_global_bin_dir), so tools keep running across 10 <-> 11+.
//
// Notes:
//   - install and update both re-run install.sh for spec.version, which also
//     runs `pnpm setup` and rewrites the pnpm block of your shell rc file.
//   - pnpm 11+ no longer provides npm/npx through `pnpm env use`; only node.
//   - use a full version ("12.14.0", optional leading v), a bare major
//     ("12") or a dist-tag ("latest", "latest-10"). A version starting with a
//     digit must match what the installed pnpm reports (a major matches any
//     12.x.y); on a mismatch the bootstrap fails and restores the previous
//     pnpm. pnpm's installer rejects a major.minor such as "12.14".
//
// Usage:
//   pnpmRuntime: #PnpmRuntime
//   pnpmRuntime: #PnpmRuntime & {spec: version: "10.29.3"}
#PnpmRuntime: schema.#Runtime & {
	let _pnpmHome = "~/.local/share/pnpm"
	let _pnpm = _pnpmHome + "/pnpm"

	// _bootstrap is both bootstrap.install and bootstrap.update. It keeps
	// P-1': after a successful run $PNPM_HOME/pnpm and pnpx run the target
	// pnpm, node is at $PNPM_HOME/node, the global bin dir is $PNPM_HOME and
	// no pnpm/pn/pnx copy of the other major's layout is left. A failed run
	// before the layout is committed (download, installer, version check)
	// restores the previous entry points and fails. `pnpm
	// self-update` is not used: it keeps the running major's layout, so the
	// result would depend on history instead of the target version. Each
	// element is one complete command (tomei joins them with " && " under
	// `sh -c`).
	let _bootstrap = [
		#"export PNPM_HOME="$HOME/.local/share/pnpm""#,
		#"export pnpm_config_global_bin_dir="$PNPM_HOME""#,
		#"_tomei_pnpm_sh=$(mktemp "${TMPDIR:-/tmp}/tomei-pnpm-install.XXXXXX")"#,
		// The version the installed pnpm must report: the spec without a
		// leading v when it starts with a digit, empty (no check) for a tag.
		#"case "{{.Version}}" in v[0-9]*) _tomei_pnpm_want=$(echo "{{.Version}}" | cut -c2-) ;; [0-9]*) _tomei_pnpm_want="{{.Version}}" ;; *) _tomei_pnpm_want= ;; esac"#,
		// _tomei_pnpm_restore puts the top level back exactly as it was. Once
		// every entry is moved aside (_tomei_pnpm_staged=1) it drops whatever
		// is there now and moves each *.tomei-old back; before that (a failed
		// or interrupted move-aside) it only moves a *.tomei-old back into an
		// empty slot and deletes nothing.
		#"_tomei_pnpm_staged="#,
		#"_tomei_pnpm_restore() { for f in pnpm pnpx pn pnx; do if [ -n "$_tomei_pnpm_staged" ]; then rm -f "$PNPM_HOME/$f"; elif [ -L "$PNPM_HOME/$f" ] || [ -e "$PNPM_HOME/$f" ]; then continue; fi; if [ -L "$PNPM_HOME/$f.tomei-old" ] || [ -e "$PNPM_HOME/$f.tomei-old" ]; then mv -f "$PNPM_HOME/$f.tomei-old" "$PNPM_HOME/$f"; fi; done; rm -f "$_tomei_pnpm_sh"; }"#,
		#"if ! curl -fsSL https://get.pnpm.io/install.sh -o "$_tomei_pnpm_sh"; then rm -f "$_tomei_pnpm_sh"; echo "tomei: failed to download the pnpm installer" >&2; exit 1; fi"#,
		// Move the top-level entry points aside so the installer never writes
		// through a link into bin/ and a leftover copy of the other layout
		// cannot survive. The trap restores them when this shell gets
		// INT/TERM/HUP; tomei currently cancels commands with SIGKILL, so it
		// does not fire under tomei (#328). A killed run is healed by the next
		// one: a leftover *.tomei-old is restored on failure or removed on
		// success, and the 11+ links are recreated.
		#"trap '_tomei_pnpm_restore; exit 1' INT TERM HUP"#,
		#"for f in pnpm pnpx pn pnx; do if [ -L "$PNPM_HOME/$f" ] || [ -f "$PNPM_HOME/$f" ]; then mv -f "$PNPM_HOME/$f" "$PNPM_HOME/$f.tomei-old"; fi || { _tomei_pnpm_restore; exit 1; }; done"#,
		#"_tomei_pnpm_staged=1"#,
		// The 11+ installer honors pnpm_config_global_bin_dir and
		// npm_config_global_bin_dir (it fails, or skips bin/pnpm), so it runs
		// without them.
		#"if ! (unset pnpm_config_global_bin_dir npm_config_global_bin_dir; SHELL=/bin/bash PNPM_VERSION={{.Version}} sh "$_tomei_pnpm_sh"); then _tomei_pnpm_restore; echo "tomei: the pnpm installer failed" >&2; exit 1; fi"#,
		// A regular top-level pnpm means the installer laid out pnpm 10,
		// otherwise pnpm 11+ is in bin/.
		#"if [ -f "$PNPM_HOME/pnpm" ] && [ ! -L "$PNPM_HOME/pnpm" ]; then _tomei_pnpm_new="$PNPM_HOME/pnpm"; elif [ -x "$PNPM_HOME/bin/pnpm" ]; then _tomei_pnpm_new="$PNPM_HOME/bin/pnpm"; else _tomei_pnpm_restore; echo "tomei: the pnpm installer left no pnpm in $PNPM_HOME" >&2; exit 1; fi"#,
		// On a version mismatch drop the new copy where the previous layout
		// is restorable (a previous 10 pnpm; an 11+ bin/ overwritten in place
		// is not), then restore.
		#"if [ -n "$_tomei_pnpm_want" ]; then _tomei_pnpm_v=$("$_tomei_pnpm_new" --version) || _tomei_pnpm_v=; case "$_tomei_pnpm_v" in "$_tomei_pnpm_want" | "$_tomei_pnpm_want".*) ;; *) if [ "$_tomei_pnpm_new" = "$PNPM_HOME/pnpm" ]; then rm -f "$PNPM_HOME/pnpm" "$PNPM_HOME/pnpx"; elif [ -f "$PNPM_HOME/pnpm.tomei-old" ] && [ ! -L "$PNPM_HOME/pnpm.tomei-old" ]; then rm -f "$PNPM_HOME/bin/pnpm" "$PNPM_HOME/bin/pnpx" "$PNPM_HOME/bin/pn" "$PNPM_HOME/bin/pnx"; fi; _tomei_pnpm_restore; echo "tomei: pnpm $_tomei_pnpm_v was installed, which does not match {{.Version}}" >&2; exit 1 ;; esac; fi"#,
		// Commit: 10 drops any 11+ copies, 11+ links the entry points into bin/.
		#"if [ "$_tomei_pnpm_new" = "$PNPM_HOME/pnpm" ]; then rm -f "$PNPM_HOME/bin/pnpm" "$PNPM_HOME/bin/pnpx" "$PNPM_HOME/bin/pn" "$PNPM_HOME/bin/pnx" "$PNPM_HOME/pn" "$PNPM_HOME/pnx"; else ln -sfn bin/pnpm "$PNPM_HOME/pnpm" && ln -sfn bin/pnpx "$PNPM_HOME/pnpx"; fi"#,
		#"for f in pnpm pnpx pn pnx; do rm -f "$PNPM_HOME/$f.tomei-old"; done"#,
		#"rm -f "$_tomei_pnpm_sh""#,
		#"trap - INT TERM HUP"#,
		#"PATH="$PNPM_HOME:$PATH" "$PNPM_HOME/pnpm" env use --global lts"#,
		#"if [ ! -e "$PNPM_HOME/node" ] && [ -e "$PNPM_HOME/bin/node" ]; then ln -sfn bin/node "$PNPM_HOME/node"; fi"#,
		// 11+: link bins that an earlier pnpm put in bin/ (global bin dir left
		// at its default) to $PNPM_HOME, where PATH finds them; best effort.
		#"if [ -L "$PNPM_HOME/pnpm" ]; then for p in "$PNPM_HOME"/bin/*; do n=$(basename "$p"); case "$n" in pnpm | pnpx | pn | pnx | node) ;; *) if [ ! -e "$PNPM_HOME/$n" ] && [ ! -L "$PNPM_HOME/$n" ] && [ -e "$p" ]; then ln -s "bin/$n" "$PNPM_HOME/$n" || echo "tomei: warning: could not link $PNPM_HOME/$n to bin/$n" >&2; fi ;; esac; done; fi"#,
	]

	apiVersion: "tomei.terassyi.net/v1beta1"
	kind:       "Runtime"
	metadata: {
		name:        "pnpm"
		description: string | *"Node.js package manager (standalone, manages Node.js via pnpm env)"
	}
	spec: {
		type:    "delegation"
		version: string | *"latest"
		bootstrap: {
			install: _bootstrap
			update:  _bootstrap
			check: ["\(_pnpm) --version"]
			remove: ["rm -rf \(_pnpmHome)"]
			resolveVersion: ["\(_pnpm) --version 2>/dev/null || echo ''"]
		}
		binaries: ["pnpm", "pnpx"]
		binDir:      _pnpmHome
		toolBinPath: _pnpmHome
		env: {
			PNPM_HOME:                  _pnpmHome
			pnpm_config_global_bin_dir: _pnpmHome
		}
		commands: {
			install: ["\(_pnpm) add -g {{.Package}}{{if .Version}}@{{.Version}}{{end}}"]
			remove: ["\(_pnpm) remove -g {{.Package}}"]
		}
	}
}

// #PnpmTool declares a single tool installed via pnpm add -g.
//
// Usage:
//   prettier: #PnpmTool & {
//       metadata: name: "prettier"
//       spec: {
//           package: "prettier"
//           version: "3.5.3"
//       }
//   }
#PnpmTool: schema.#Tool & {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind:       "Tool"
	metadata: {
		name:         string
		description?: string
	}
	spec: {
		runtimeRef: "pnpm"
		package:    string & !=""
		version:    string & !=""
	}
}

// #PnpmToolSet declares a set of tools installed via pnpm add -g.
//
// Usage:
//   nodeTools: #PnpmToolSet & {
//       metadata: name: "node-tools"
//       spec: tools: {
//           prettier:   {package: "prettier", version: "3.5.3"}
//           typescript: {package: "typescript", version: "5.7.3"}
//       }
//   }
#PnpmToolSet: schema.#ToolSet & {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind:       "ToolSet"
	metadata: {
		name:        string
		description: string | *"Node.js tools installed via pnpm"
	}
	spec: {
		runtimeRef: "pnpm"
		tools: {[string]: {
			package: string & !=""
			version: string & !=""
		}}
	}
}
