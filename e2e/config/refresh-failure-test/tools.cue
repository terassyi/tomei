package tomei

// Two latest tools on rf-rt (one delegation group). rf-broken is the one whose
// refresh the spec breaks; rf-sibling is refreshed in the same run.

rfBroken: {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind:       "Tool"
	metadata: name: "rf-broken"
	spec: {
		runtimeRef: "rf-rt"
		package:    "rf-broken"
	}
}

rfSibling: {
	apiVersion: "tomei.terassyi.net/v1beta1"
	kind:       "Tool"
	metadata: name: "rf-sibling"
	spec: {
		runtimeRef: "rf-rt"
		package:    "rf-sibling"
	}
}
