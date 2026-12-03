package tomei

// Shared values for the delegation-layout e2e (#319).
//
// Scenario runtimes live in *.cue.off files; the spec enables one by copying
// it to *.cue and disables it by deleting the copy. versions.cue holds the
// declared versions and is rewritten by the spec.

_lay:    "sh $HOME/delegation-layout-test/lay.sh"
_binDir: "~/.dl-mock/bin"

// dl-anchor keeps the directory non-empty when every scenario is disabled
// (removal is applied by running apply without the scenario file). It has no
// binaries, so tomei never links anything for it.
dlAnchor: {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind:       "Runtime"
	metadata: name: "dl-anchor"
	spec: {
		type:    "delegation"
		version: "1.0.0"
		bootstrap: {
			install: ["mkdir -p $HOME/.dl-mock"]
			check: ["test -d $HOME/.dl-mock"]
			remove: ["true"]
		}
		binaries: []
		toolBinPath: "~/.dl-mock/anchor-bin"
	}
}
