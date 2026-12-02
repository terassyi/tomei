package tomei

// Tool with "latest" version on mock-rt, a floating (alias) runtime.
// --update-tools alone does not update runtimes, so this tool is held back
// (left installed as it is, with a notice pointing at --update-all) instead of
// being re-resolved against the runtime that stays put. --update-all updates
// mock-rt first and then re-resolves it.

latestTool: {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind:       "Tool"
	metadata: name: "latest-mock-tool"
	spec: {
		runtimeRef: "mock-rt"
		package:    "latest-mock-package"
	}
}
