package tomei

// mock-crate: a floating (latest) tool delegated to mock-rust, like
// rust.#CargoBinstall. Which release `cargo install` picks, and whether it
// builds, depends on the active mock-rust toolchain.
mockCrate: {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind:       "Tool"
	metadata: name: "mock-crate"
	spec: {
		runtimeRef: "mock-rust"
		package:    "mock-crate"
	}
}

// mock-pinned-crate: an exact-pinned tool on the same runtime. It is never
// selected by update flags, but taintOnUpgrade rebuilds it when the runtime
// version changes.
mockPinnedCrate: {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind:       "Tool"
	metadata: name: "mock-pinned-crate"
	spec: {
		runtimeRef: "mock-rust"
		package:    "mock-pinned-crate"
		version:    "0.1.0"
	}
}
