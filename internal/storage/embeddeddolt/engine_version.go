package embeddeddolt

import doltrelease "github.com/dolthub/dolt/go/cmd/dolt/doltversion"

// EngineVersion returns the Dolt release whose engine is linked into this
// binary (go.mod's github.com/dolthub/dolt/go), the engine embedded mode runs
// whatever dolt CLI is installed.
func EngineVersion() string {
	return doltrelease.Version
}
