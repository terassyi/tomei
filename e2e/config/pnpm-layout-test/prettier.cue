package tomei

import "tomei.terassyi.net/presets/node"

// Tool A: installed under pnpm 10, kept across 10 -> 12, re-added under 12.
prettier: node.#PnpmTool & {
	metadata: name: "prettier"
	spec: {
		package: "prettier"
		version: _prettierVersion
	}
}
