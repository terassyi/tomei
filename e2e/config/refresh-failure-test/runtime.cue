package tomei

// rf-rt: a mock delegation runtime with an exact version, so update flags
// never hold back the latest tools built by it (#314). Its install command
// writes the current "upstream" version (/tmp/rf-upstream/version) into the
// tool's BinPath, and fails while /tmp/rf-upstream/broken-<package> exists,
// which makes the refresh of that one tool fail deterministically (#313).

rfRuntime: {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind:       "Runtime"
	metadata: name: "rf-rt"
	spec: {
		type:    "delegation"
		version: "1.0.0"
		bootstrap: {
			install: ["mkdir -p /tmp/rf-rt/bin"]
			check: ["test -d /tmp/rf-rt"]
			remove: ["rm -rf /tmp/rf-rt"]
		}
		binaries: []
		toolBinPath: "/tmp/rf-rt/bin"
		commands: {
			install: ["if [ -e /tmp/rf-upstream/broken-{{.Package}} ]; then echo 'mock: upstream of {{.Package}} is unreachable'; exit 1; fi; cp /tmp/rf-upstream/version {{.BinPath}} && chmod +x {{.BinPath}}"]
			remove: ["rm -f {{.BinPath}}"]
		}
	}
}
