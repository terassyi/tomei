package tomei

// mock-rust: a delegation runtime shaped like rust.#RustRuntime
// (cuemodule/presets/rust/rust.cue), backed by rtup.sh, a mock of
// rustup/rustc/cargo whose resolved version moves when upstream moves.
// See rtup.sh for the behaviours copied from the real tools.

_rtup: "sh $HOME/floating-refresh-test/rtup.sh"

mockRust: {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind:       "Runtime"
	metadata: name: "mock-rust"
	spec: {
		type:    "delegation"
		version: _rtVersion
		bootstrap: {
			// rustup-init -y --default-toolchain {{.Version}}
			install: ["\(_rtup) init {{.Version}}"]
			// Same two steps as the rust preset: update the declared toolchain,
			// then make it the default.
			update: [
				"\(_rtup) update {{.Version}}",
				"\(_rtup) default {{.Version}}",
			]
			check: ["\(_rtup) rustc --version"]
			remove: ["\(_rtup) uninstall"]
			// Same shape as the rust preset: report the default toolchain's
			// version, empty (= resolution failure) before first install.
			resolveVersion: ["\(_rtup) rustc --version 2>/dev/null | grep -o '[0-9][0-9]*\\.[0-9][0-9]*\\.[0-9][0-9]*' || echo ''"]
		}
		binaries: []
		toolBinPath: "~/.floating-refresh-mock/bin"
		commands: {
			install: ["\(_rtup) cargo install {{.Package}}{{if .Version}}@{{.Version}}{{end}} {{.BinPath}}"]
			remove: ["rm -f {{.BinPath}}"]
		}
		taintOnUpgrade: true
	}
}
