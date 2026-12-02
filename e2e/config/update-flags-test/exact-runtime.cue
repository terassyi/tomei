package tomei

// Mock runtime with an exact version, and a latest tool built by it.
// A floating tool on an exact runtime is re-resolved by --update-tools as
// before: only tools on a floating runtime (like latest-mock-tool on mock-rt)
// are held back until the runtime is updated too. Each tool install appends a
// line to /tmp/mock-exact-rt/installs so tests can count them.

mockExactRuntime: {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind:       "Runtime"
	metadata: name: "mock-exact-rt"
	spec: {
		type:    "delegation"
		version: "1.0.0"
		bootstrap: {
			install: ["mkdir -p /tmp/mock-exact-rt/bin"]
			check: ["test -d /tmp/mock-exact-rt"]
			remove: ["rm -rf /tmp/mock-exact-rt"]
		}
		binaries: []
		toolBinPath: "/tmp/mock-exact-rt/bin"
		commands: {
			install: ["echo '{{.Package}}' >> /tmp/mock-exact-rt/installs"]
			remove: ["echo 'tool {{.Name}} removed'"]
		}
	}
}

latestExactTool: {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind:       "Tool"
	metadata: name: "latest-exact-tool"
	spec: {
		runtimeRef: "mock-exact-rt"
		package:    "latest-exact-package"
	}
}
