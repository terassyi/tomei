package tomei

// pnpm runtime from the node preset of THIS checkout: cue.mod/pkg/ is filled at
// test setup with cuemodule/schema/schema.cue and
// cuemodule/presets/node/node.cue (Dockerfile COPY --from=cuemodule in
// container mode, nativeExecutor.copyTestConfigs in native mode), so the spec
// exercises the branch preset, not the published module nor an inline copy.

import "tomei.terassyi.net/presets/node"

pnpmRuntime: node.#PnpmRuntime & {
	spec: version: _pnpmVersion
}
